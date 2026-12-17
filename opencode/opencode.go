// Package opencode is the adapter for opencode run with JSON events (spec §5), on OpenRouter
// models. It runs only in a sandbox. Its configuration goes in through the environment, and the
// repository's own opencode configuration, plugins and skills are switched off, because a plugin
// in a hostile repository ran on startup in the sandbox spike's check.
package opencode

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/ouroboric-dev/gleipnir/bounded"
	"github.com/ouroboric-dev/gleipnir/failure"
	"github.com/ouroboric-dev/gleipnir/submit"
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/schema"
)

// KeyVar is the one credential the adapter passes: a dedicated OpenRouter key with a hard credit
// limit (spec §6.3).
const KeyVar = "OPENROUTER_API_KEY"

// LocalProvider is the provider name of a local model, in the session's configuration and in Result.Provider.
const LocalProvider = "local"

// openRouterProvider is the provider name of an OpenRouter model.
const openRouterProvider = "openrouter"

// maxStream is the most bytes of a session's output the adapter keeps in memory, and the most it
// writes to the transcript. A chatty session is an agent failure, not a host that runs out of memory
// (backlog B-021). A variable so a test can lower it.
var maxStream = 32 << 20

// Hosts are what the sandbox's firewall must open for a session.
var Hosts = []string{"openrouter.ai"}

// Price is a model's price in dollars per million tokens. An operator sets it in factory.yaml when
// the tool's own cost figure is missing or wrong.
type Price struct{ Input, Output, CacheRead, CacheWrite float64 }

// Local is the model server a local model (local/<name>) is served by, and the model's limits.
type Local struct {
	BaseURL         string // http://<name>:<port>/v1, on the model network
	Context, Output int    // the model's context size and the most output tokens a request asks for
}

// Config holds what one role's adapter needs.
type Config struct {
	Privacy string              // "standard" or "strict"
	Price   *Price              // optional: cost is then computed from tokens, and marked estimated; required for a local model
	Local   *Local              // required for a local model, ignored for an OpenRouter one
	Getenv  func(string) string // the host's environment; os.Getenv by default

	// Reasoning is the reasoning effort named on every request of the role: "low", "medium" or "high". Unset ("")
	// means "high". "off" names none, which leaves the model on its own default effort. That is the state in which
	// deepseek-v4-flash took its prompt for an empty message and asked what to do (v0-H17, see
	// TestEverySessionNamesAReasoningEffort), so "off" trades that reliability for the model's default, and
	// whether OpenRouter rejects low or medium for a model that does not support them is unverified.
	// Any other value is an error (see CheckReasoning).
	Reasoning string

	// Images says the role's model reads images (roles.<role>.images in factory.yaml; false by default). Only then
	// does the adapter attach a task's images, and it declares the image input of the model in the session's
	// configuration. A model's own list does not say, and a model that cannot read a picture would drop it.
	Images bool

	// Inactivity is how long a session may print no event before the adapter ends it (UI-D11). Nil means
	// DefaultInactivity; a pointer to 0 turns the guard off; a negative time is an error.
	Inactivity *time.Duration
}

// DefaultInactivity is the time without an event after which a session is ended, when Config.Inactivity is unset.
const DefaultInactivity = 5 * time.Minute

// inactivity is the time without output that ends a session; 0 means no guard.
func (a *Agent) inactivity() time.Duration {
	if a.cfg.Inactivity == nil {
		return DefaultInactivity
	}
	return *a.cfg.Inactivity
}

// ReasoningValues are the values of Config.Reasoning, besides unset.
var ReasoningValues = []string{"low", "medium", "high", "off"}

// CheckReasoning refuses a Config.Reasoning that is neither unset nor one of ReasoningValues.
func CheckReasoning(v string) error {
	if v == "" || slices.Contains(ReasoningValues, v) {
		return nil
	}
	return fmt.Errorf("opencode: reasoning %q is not one of low, medium, high or off", v)
}

// Agent is the opencode adapter for one role's model.
type Agent struct {
	cfg   Config
	model string // the id on OpenRouter without the openrouter/ prefix, or the local model's name
	local bool   // a local model: model is a name on the model server
}

// provider is the prefix of the model reference the adapter was built with.
func (a *Agent) provider() string {
	if a.local {
		return LocalProvider
	}
	return openRouterProvider
}

var _ gungnir.Agent = (*Agent)(nil)

// strictProvider is what privacy: strict means on OpenRouter (sandbox spike C, decided 2026-10-14):
// providers that keep no data and don't train, and no fallback to another one.
var strictProvider = map[string]any{"data_collection": "deny", "zdr": true, "allow_fallbacks": false}

// New returns the adapter for model, such as openrouter/deepseek/deepseek-v4-flash. It refuses
// privacy: strict for a model it can't tighten: the setting is made on OpenRouter's requests, so
// it can't cover a model served any other way.
func New(model string, cfg Config) (*Agent, error) {
	if cfg.Inactivity != nil && *cfg.Inactivity < 0 {
		return nil, fmt.Errorf("opencode: inactivity %v is negative; use 0 to turn the guard off", *cfg.Inactivity)
	}
	if name, ok := schema.LocalModel(model); ok {
		return newLocal(name, cfg)
	}
	if strings.HasPrefix(model, "local/") {
		return nil, fmt.Errorf("opencode: model %q is not local/<name> with a name of 1 to 64 characters from a-z, 0-9, '.', '_' and '-', starting with a letter or digit", model)
	}
	id, ok := strings.CutPrefix(model, "openrouter/")
	if !ok || id == "" {
		return nil, fmt.Errorf("opencode: model %q must be openrouter/<model>: v0 runs opencode on OpenRouter only", model)
	}
	switch cfg.Privacy {
	case "", "standard", "strict":
	default:
		return nil, fmt.Errorf("opencode: privacy %q is neither standard nor strict", cfg.Privacy)
	}
	if err := CheckReasoning(cfg.Reasoning); err != nil {
		return nil, err
	}
	if err := checkPrice("openrouter/"+id, cfg.Price, false); err != nil {
		return nil, err
	}
	return &Agent{cfg: cfg, model: id}, nil
}

// newLocal checks a local model's configuration: the server and its limits, and a price, because the model's own
// cost figure is zero and the caps count dollars.
func newLocal(name string, cfg Config) (*Agent, error) {
	switch {
	case cfg.Local == nil || cfg.Local.BaseURL == "":
		return nil, fmt.Errorf("opencode: model local/%s needs the model server's base URL", name)
	case cfg.Local.Context <= 0 || cfg.Local.Output <= 0:
		return nil, fmt.Errorf("opencode: model local/%s needs a context size and an output limit", name)
	case cfg.Price == nil || cfg.Price.Input <= 0 || cfg.Price.Output <= 0:
		return nil, fmt.Errorf("opencode: model local/%s needs a price above 0 for input and output, so the caps can count dollars", name)
	}
	if err := checkPrice("local/"+name, cfg.Price, true); err != nil {
		return nil, err
	}
	// A local model sends nothing outside the machine, so it meets privacy: strict with the same configuration.
	switch cfg.Privacy {
	case "", "standard", "strict":
	default:
		return nil, fmt.Errorf("opencode: privacy %q is neither standard nor strict", cfg.Privacy)
	}
	if cfg.Reasoning != "" {
		return nil, fmt.Errorf("opencode: a local model sets no reasoning effort: the model list sets it")
	}
	return &Agent{cfg: cfg, model: name, local: true}, nil
}

// checkPrice refuses a price with a field that is NaN, infinite or negative: such a figure makes a session's cost
// NaN or infinite, and gungnir then refuses every session of the role. A local model's input and output must also be
// above 0 (the caller checks that a local price exists and says so).
func checkPrice(model string, p *Price, local bool) error {
	if p == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		v    float64
		pos  bool
	}{{"input", p.Input, local}, {"output", p.Output, local}, {"cache read", p.CacheRead, false}, {"cache write", p.CacheWrite, false}} {
		if math.IsNaN(f.v) || math.IsInf(f.v, 0) || f.v < 0 || (f.pos && f.v == 0) {
			want := "finite and not negative"
			if f.pos {
				want = "finite and above 0"
			}
			return fmt.Errorf("opencode: model %s: the %s price is %v, want a number that is %s", model, f.name, f.v, want)
		}
	}
	return nil
}

func (a *Agent) Name() string { return "opencode" }

// Submits says that the adapter hands a session's typed output back through ygg-submit (gungnir.Submitter).
func (a *Agent) Submits() bool { return true }

var _ gungnir.Submitter = (*Agent)(nil)

// ReadsImages says whether the role's model reads images: the role's images setting (gungnir.ImageReader).
func (a *Agent) ReadsImages() bool { return a.cfg.Images }

var _ gungnir.ImageReader = (*Agent)(nil)

// declareImages adds the image input of a model to its configuration when the role reads images: opencode attaches
// a file to a model that declares attachments, and sends an image to one that lists image among its inputs.
func (a *Agent) declareImages(model map[string]any) {
	if a.cfg.Images {
		model["attachment"] = true
		model["modalities"] = map[string]any{"input": []string{"text", "image"}, "output": []string{"text"}}
	}
}

func (a *Agent) getenv(k string) string {
	if a.cfg.Getenv != nil {
		return a.cfg.Getenv(k)
	}
	return os.Getenv(k)
}

// ConfigJSON is the configuration of a session, which reaches opencode as OPENCODE_CONFIG_CONTENT.
// The key is a reference to the environment, never a value. Under strict privacy the provider
// settings sit on the model, and small_model, which opencode uses for titles, is the same model: a
// second model without them would send the prompt to a provider chosen with no filter (spike C).
func (a *Agent) ConfigJSON(t gungnir.Task) (string, error) {
	if a.local {
		return a.localConfigJSON(t)
	}
	if err := CheckReasoning(a.cfg.Reasoning); err != nil {
		return "", err
	}
	// A reasoning effort is named on every request unless the role says off: a model left to its default effort
	// sometimes thinks that its prompt holds no request and asks what to do (see TestEverySessionNamesAReasoningEffort).
	options := map[string]any{}
	if effort := cmp.Or(a.cfg.Reasoning, "high"); effort != "off" {
		options["reasoning"] = map[string]any{"effort": effort}
	}
	if a.cfg.Privacy == "strict" {
		options["provider"] = strictProvider
	}
	model := map[string]any{"options": options}
	a.declareImages(model)
	c := map[string]any{
		"$schema": "https://opencode.ai/config.json", "autoupdate": false, "share": "disabled",
		"provider": map[string]any{"openrouter": map[string]any{
			"options": map[string]any{"apiKey": "{env:" + KeyVar + "}"},
			"models":  map[string]any{a.model: model},
		}},
		"small_model": "openrouter/" + a.model,
	}
	return a.finishConfig(c, t)
}

// localConfigJSON is the configuration of a session on a local model (spec §3.8): one provider, local, that speaks
// the OpenAI-compatible protocol to the model server. It names no key and no reasoning effort.
func (a *Agent) localConfigJSON(t gungnir.Task) (string, error) {
	model := map[string]any{
		"tool_call": true, "reasoning": true,
		"limit": map[string]any{"context": a.cfg.Local.Context, "output": a.cfg.Local.Output},
	}
	a.declareImages(model)
	c := map[string]any{
		"$schema": "https://opencode.ai/config.json", "autoupdate": false, "share": "disabled",
		"provider": map[string]any{LocalProvider: map[string]any{
			"npm":     "@ai-sdk/openai-compatible",
			"options": map[string]any{"baseURL": a.cfg.Local.BaseURL},
			"models":  map[string]any{a.model: model},
		}},
		"small_model": LocalProvider + "/" + a.model,
	}
	return a.finishConfig(c, t)
}

// finishConfig adds what every session's configuration shares: the turn limit (opencode's own setting, which the
// adapter enforces itself, see turnCap), the submit server and the read-only
// permissions.
func (a *Agent) finishConfig(c map[string]any, t gungnir.Task) (string, error) {
	if t.MaxTurns > 0 {
		c["agent"] = map[string]any{"build": map[string]any{"steps": t.MaxTurns}}
	}
	if t.Output != "" {
		// The one MCP server of the session: ygg-submit by its command, with no arguments, and the contract in its
		// environment. Project configuration is switched off (OPENCODE_DISABLE_PROJECT_CONFIG), so no other server
		// can be named. MCP tools are allowed by opencode's default, so a read-only role needs no permission key.
		c["mcp"] = map[string]any{submit.Server: map[string]any{"type": "local", "command": []string{submit.Command},
			"environment": map[string]string{submit.ContractVar: t.Output}}}
	}
	if t.ReadOnly {
		c["permission"] = map[string]any{"edit": "deny", "bash": "deny", "webfetch": "deny", "external_directory": "deny", "task": "deny", "question": "deny"}
	} else if t.MaxTurns > 0 || t.MaxTokens > 0 {
		// A subagent is a session of its own, of which opencode run prints neither the steps nor the tokens: no limit
		// of this adapter would see it, and steps does not bound it either (137 requests in 12 seconds at steps: 2
		// against a stand-in model, backlog B-228).
		c["permission"] = map[string]any{"task": "deny"}
	}
	b, err := json.Marshal(c)
	return string(b), err
}

// Args returns the command line of a session, apart from its prompt, which goes on stdin.
func Args(t gungnir.Task, model string) []string {
	return args(t, openRouterProvider+"/"+model)
}

// args is Args for a model reference with its provider prefix.
func args(t gungnir.Task, ref string) []string {
	args := []string{"opencode", "run", "--format", "json", "-m", ref}
	if strings.HasPrefix(ref, LocalProvider+"/") {
		// opencode prints reasoning events only with --thinking: a local model's thinking then lands in the transcript.
		args = append(args, "--thinking")
	}
	if !t.ReadOnly {
		args = append(args, "--auto")
	}
	// One --file for each image, in order: they reach the model in the session's first message.
	for _, p := range t.Images {
		args = append(args, "--file", p)
	}
	return args
}

// Run runs one session in the task's sandbox and reports how it ended and what it used.
func (a *Agent) Run(ctx context.Context, t gungnir.Task) (gungnir.Result, error) {
	if t.Sandbox == nil {
		return gungnir.Result{}, gungnir.ErrNoSandbox
	}
	ref := a.provider() + "/" + a.model
	if t.Model != "" && t.Model != ref {
		return gungnir.Result{}, fmt.Errorf("opencode: the task's model %q isn't the adapter's %q", t.Model, ref)
	}
	if len(t.Images) > 0 {
		if err := t.CheckImages(); err != nil {
			return gungnir.Result{}, fmt.Errorf("opencode: %w", err)
		}
		if !a.cfg.Images {
			return gungnir.Result{}, fmt.Errorf("opencode: the task has images and the role's model %s does not read images: set images: true on the role, or choose a model that does", ref)
		}
	}
	env := map[string]string{}
	if !a.local {
		key := a.getenv(KeyVar)
		if key == "" {
			return gungnir.Result{}, fmt.Errorf("opencode: %s is not set; use a dedicated OpenRouter key with a credit limit", KeyVar)
		}
		env[KeyVar] = key
	}
	conf, err := a.ConfigJSON(t)
	if err != nil {
		return gungnir.Result{}, err
	}
	for k, v := range map[string]string{
		"OPENCODE_CONFIG_CONTENT":         conf,
		"OPENCODE_DISABLE_PROJECT_CONFIG": "1", "OPENCODE_DISABLE_CLAUDE_CODE": "1", "OPENCODE_DISABLE_EXTERNAL_SKILLS": "1",
		"OPENCODE_DISABLE_AUTOUPDATE": "true", "OPENCODE_DISABLE_SHARE": "true", "OPENCODE_DISABLE_MODELS_FETCH": "true",
	} {
		env[k] = v
	}
	for _, k := range t.EnvAllowlist {
		if k == KeyVar || strings.HasPrefix(k, "OPENCODE_") || slices.Contains([]string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"}, k) {
			return gungnir.Result{}, fmt.Errorf("opencode: %s may not be on a task's allowlist: the adapter sets its own variables, and holds no Anthropic credential", k)
		}
		if v := a.getenv(k); v != "" {
			env[k] = v
		}
	}
	if t.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.Timeout)
		defer cancel()
	}
	// The session's own context, which the adapter ends at a limit; ctx stays live for what is read afterwards.
	live, stop := context.WithCancel(ctx)
	defer stop()
	transcript, closeT, err := openTranscript(t)
	if err != nil {
		return gungnir.Result{}, err
	}
	defer closeT()
	version := a.version(ctx, t, env)
	out, errOut := bounded.NewBuffer(maxStream), bounded.NewBuffer(maxStream)
	tw := bounded.NewWriter(transcript, int64(maxStream))
	// The session's tokens are added up and its steps watched as it prints them. The first step that takes the
	// tokens over their limit, or the session past its turn cap, ends the session, as a timeout does: its context
	// is cancelled and the sandbox kills the command.
	var tokens int64
	var over, capped, idle atomic.Bool
	turns := turnCap{max: t.MaxTurns}
	watch := bounded.NewLineWriter(func(line []byte) {
		tokens += stepTokens(line)
		if t.MaxTokens > 0 && tokens > int64(t.MaxTokens) && !over.Swap(true) {
			stop()
		}
		if turns.passed(line) && !capped.Swap(true) {
			stop()
		}
	}, maxStream)
	// The inactivity guard (UI-D11): a session that prints nothing for the configured time is ended as at a limit.
	// Any output restarts the time, so a long step that keeps printing is not cut off.
	var pulse func()
	if limit := a.inactivity(); limit > 0 {
		timer := time.AfterFunc(limit, func() {
			idle.Store(true)
			stop()
		})
		defer timer.Stop()
		pulse = func() { timer.Reset(limit) }
	}
	res, err := t.Sandbox.Run(live, gungnir.Cmd{Argv: args(t, ref), Env: env, Stdin: strings.NewReader(t.Prompt),
		Stdout: io.MultiWriter(out, tw, watch, pulseWriter(pulse)), Stderr: errOut})
	// The steps that finished before the session ended were spent, whatever way it ended (backlog B-020).
	_, spent, _, _ := a.parse(bytes.NewReader(out.Bytes()), 0)
	if over.Load() {
		return gungnir.Result{}, &gungnir.SessionError{Kind: gungnir.FailureTokenLimit, Usage: spent,
			Err: fmt.Errorf("opencode: the session used %d tokens (input plus output, not cache reads), over its limit of %d", spent.InTok+spent.OutTok, t.MaxTokens)}
	}
	if idle.Load() && ctx.Err() == nil {
		return gungnir.Result{}, &gungnir.SessionError{Kind: gungnir.FailureAgent, Usage: spent,
			Err: fmt.Errorf("opencode: no output for %v: the session was ended as stalled", a.inactivity())}
	}
	// A command the adapter ended at the turn cap is read as one that ended by itself there. Any other failure,
	// and a session the timeout or the operator ended too, stays what it is.
	if capped.Load() && ctx.Err() == nil && errors.Is(err, context.Canceled) {
		res, err = gungnir.ExecResult{}, nil
	}
	if err != nil {
		// A session the timeout or the operator ended is the agent's; any other failure to run the
		// command is the sandbox's (spec §12).
		kind := gungnir.FailureInfra
		if ctx.Err() != nil {
			kind = gungnir.FailureAgent
		}
		return gungnir.Result{}, &gungnir.SessionError{Kind: kind, Err: fmt.Errorf("opencode: %w", err), Usage: spent}
	}
	if out.Truncated() || tw.Truncated() {
		return gungnir.Result{}, &gungnir.SessionError{Kind: gungnir.FailureAgent, Usage: spent,
			Err: fmt.Errorf("opencode: the session wrote more than %d MiB of output", maxStream>>20)}
	}
	r, used, seen, err := a.parse(bytes.NewReader(out.Bytes()), res.ExitCode)
	if err != nil {
		kind := gungnir.FailureAgent
		if k := failure.Classify(0, string(errOut.Bytes())); k == gungnir.FailureQuota {
			kind = k
		} else if !seen && res.ExitCode != 0 {
			kind = gungnir.FailureTransient // the tool crashed before it printed an event (spec §12)
		}
		return gungnir.Result{}, &gungnir.SessionError{Kind: kind, Usage: used,
			Err: fmt.Errorf("opencode: %w (exit %d; stderr: %s)", err, res.ExitCode, tail(string(errOut.Bytes())))}
	}
	r.TranscriptPath, r.Provider, r.CLIVersion = transcriptPath(t), a.provider(), version
	if t.Output != "" {
		// A read failure is an error, not a nil Submitted: Result has no field to say why, and Odin would repair
		// blind. The session's usage goes with it.
		if r.Submitted, err = lastSubmit(ctx, t, out.Bytes()); err != nil {
			return gungnir.Result{}, &gungnir.SessionError{Kind: gungnir.FailureAgent, Usage: used, Err: fmt.Errorf("opencode: %w", err)}
		}
		// A session at its cap has had its closing step, or was ended there (see turnCap), so it cannot submit any
		// more. A compaction of the context prints a step of its own and counts against the steps; one at the cap is
		// followed by one more step, so the count can pass the cap (proof run 1 had 21 and 22 steps at 20). A count at
		// or over the cap therefore means the session reached it. Compactions are added back to the turns: the cap counts
		// every step.
		if r.Status == gungnir.StatusOK && r.Submitted == nil && t.MaxTurns > 0 && r.Usage.Turns+r.Usage.Compactions >= int64(t.MaxTurns) {
			r = failure.TurnLimit(r, t.MaxTurns)
		}
	}
	return r, nil
}

// lastSubmit is the output document of the last call of the ygg_submit tool whose result accepted it, or nil.
// opencode prints a tool call as one tool_use event whose part holds the call's input and its output.
func lastSubmit(ctx context.Context, t gungnir.Task, stream []byte) ([]byte, error) {
	tr := submit.NewTracker(t.Output)
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' || !bytes.Contains(line, []byte(submit.Server+"_submit")) {
			continue
		}
		var e struct {
			Type string `json:"type"`
			Part struct {
				Type   string `json:"type"`
				CallID string `json:"callID"`
				Tool   string `json:"tool"`
				State  struct {
					Status string          `json:"status"`
					Input  json.RawMessage `json:"input"`
					Output string          `json:"output"`
				} `json:"state"`
			} `json:"part"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "tool_use" || e.Part.Tool != submit.Server+"_submit" {
			continue
		}
		tr.Call(e.Part.CallID, e.Part.State.Input)
		tr.Result(e.Part.CallID, e.Part.State.Output, e.Part.State.Status != "completed")
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	input := tr.Last()
	if input == nil {
		return nil, nil
	}
	return submit.Document(ctx, t.Sandbox, input)
}

// version asks the tool for its version in the sandbox. A session that can't say is still a
// session; the version is for the ledger.
func (a *Agent) version(ctx context.Context, t gungnir.Task, env map[string]string) string {
	var out bytes.Buffer
	res, err := t.Sandbox.Run(ctx, gungnir.Cmd{Argv: []string{"opencode", "--version"}, Env: map[string]string{"OPENCODE_DISABLE_PROJECT_CONFIG": "1"}, Stdout: &out})
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	return strings.TrimSpace(out.String())
}

func transcriptPath(t gungnir.Task) string {
	if t.TranscriptDir == "" {
		return ""
	}
	return filepath.Join(t.TranscriptDir, fmt.Sprintf("%s-%d.jsonl", t.Node, t.Attempt))
}

func openTranscript(t gungnir.Task) (io.Writer, func(), error) {
	p := transcriptPath(t)
	if p == "" {
		return io.Discard, func() {}, nil
	}
	if err := os.MkdirAll(t.TranscriptDir, 0o755); err != nil {
		return nil, nil, err
	}
	f, err := os.Create(p)
	if err != nil {
		return nil, nil, err
	}
	return f, func() { f.Close() }, nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		return "…" + s[len(s)-300:]
	}
	return s
}

type event struct {
	Type string `json:"type"`
	Part struct {
		Type   string `json:"type"`
		Text   string `json:"text"`
		Reason string `json:"reason"`
		// Synthetic and Metadata mark the text the harness wrote itself. After a compaction opencode 1.18.32 prints
		// one text event with synthetic true and metadata.compaction_continue true (spike LX-T16).
		Synthetic bool `json:"synthetic"`
		Metadata  *struct {
			CompactionContinue bool `json:"compaction_continue"`
		} `json:"metadata"`
		Tokens *struct {
			Input     *int64 `json:"input"`
			Output    *int64 `json:"output"`
			Reasoning *int64 `json:"reasoning"`
			Cache     *struct {
				Write *int64 `json:"write"`
				Read  *int64 `json:"read"`
			} `json:"cache"`
		} `json:"tokens"`
		Cost *float64 `json:"cost"`
	} `json:"part"`
	Error *struct {
		Name string `json:"name"`
		Data struct {
			Message    string `json:"message"`
			StatusCode int    `json:"statusCode"`
		} `json:"data"`
	} `json:"error"`
}

// stepTokens is the input and output tokens (reasoning and cache writes included, cache reads not) of one
// line of the stream, as parse counts them: zero for any line but a step_finish that holds all its numbers.
func stepTokens(line []byte) int64 {
	var e event
	if json.Unmarshal(bytes.TrimSpace(line), &e) != nil || e.Type != "step_finish" {
		return 0
	}
	tk := e.Part.Tokens
	if tk == nil || tk.Input == nil || tk.Output == nil || tk.Cache == nil || tk.Cache.Read == nil || tk.Cache.Write == nil || e.Part.Cost == nil {
		return 0
	}
	n := *tk.Input + *tk.Output + *tk.Cache.Write
	if tk.Reasoning != nil {
		n += *tk.Reasoning
	}
	return n
}

// turnCap watches a session's events for the end of its turn cap, max steps; 0 is no cap. The cap is also given to
// opencode as the agent's steps setting, but that bounds nothing by itself: from the step that reaches it opencode
// 1.18.32 only adds a "maximum steps reached" notice to the request. The tools are still offered and still run, and
// opencode asks again for as long as the model calls them (751 requests in a minute at steps: 2, backlog B-228). So
// the adapter ends the session: at a step at or over the cap that opencode will follow with another one because the
// model called a tool (or gave a finish reason opencode does not know). opencode may already have sent that next
// request: it is the one step past the cap. A closing answer, and a compaction of the context with the step after it,
// call no tool and are left to run; should steps without a tool go on, the one that starts after max+2 have finished
// ends the session too.
type turnCap struct {
	max      int
	finished int  // steps
	called   bool // the current step called a tool
}

// passed reads one line of the stream and says whether the session must be ended now.
func (c *turnCap) passed(line []byte) bool {
	var e event
	if c.max <= 0 || json.Unmarshal(bytes.TrimSpace(line), &e) != nil {
		return false
	}
	switch e.Type {
	case "step_start":
		c.called = false
		return c.finished-2 >= c.max
	case "tool_use":
		c.called = true
	case "step_finish":
		c.finished++
		return c.finished >= c.max && (c.called || e.Part.Reason == "tool-calls" || e.Part.Reason == "unknown")
	}
	return false
}

// compactionMarker says whether the event is the one text event that follows the summary step of a compaction.
func (e event) compactionMarker() bool {
	return e.Type == "text" && e.Part.Synthetic && e.Part.Metadata != nil && e.Part.Metadata.CompactionContinue
}

// parse reads a session's events. Each step_finish carries one step's tokens, and the session's
// usage is their sum: cache reads stay separate from other input tokens, because they bill at
// another rate (spike C). The cost is the tool's own figure, or the price's, and is marked
// estimated either way: the provider's real bill isn't in the events. used is what the events
// reported, whether or not the session is usable, and seen says whether there was any event at all.
// The final answer is the text of the last step that said anything.
//
// A compaction is told by its marker, which comes right after the step_finish of the summary step. That step looks
// like a closing answer (text, no tool call, reason stop), so the marker takes it back: the step is no turn of the
// work and its text is no answer. Its tokens and cost stay, they were spent. A closing answer has no marker after it.
func (a *Agent) parse(r io.Reader, exit int) (res gungnir.Result, used gungnir.Usage, seen bool, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var text, answer, failed string
	status := 0
	steps, compactions := 0, 0
	var prevAnswer string // the answer before the last step finished
	justFinished := false // the last event was a step_finish that counted
	var cost float64
	var in, out, reason, cw, cacheRead int64
	broken := false // a step_finish lacked a number
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e event
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		seen = true
		if e.compactionMarker() {
			compactions++
			if justFinished {
				steps--
				answer = prevAnswer
			}
			justFinished = false
			continue
		}
		justFinished = false
		switch e.Type {
		case "step_start":
			text = ""
		case "text":
			text += e.Part.Text
		case "error":
			failed = "error"
			if e.Error != nil {
				failed = fmt.Sprintf("%s: %s", e.Error.Name, e.Error.Data.Message)
				status = e.Error.Data.StatusCode
				if status != 0 {
					failed += fmt.Sprintf(" (API status %d)", status)
				}
			}
		case "step_finish":
			tk := e.Part.Tokens
			if tk == nil || tk.Input == nil || tk.Output == nil || tk.Cache == nil || tk.Cache.Read == nil || tk.Cache.Write == nil || e.Part.Cost == nil {
				broken = true
				continue
			}
			steps++
			in += *tk.Input
			out += *tk.Output
			cw += *tk.Cache.Write
			cacheRead += *tk.Cache.Read
			if tk.Reasoning != nil {
				reason += *tk.Reasoning
			}
			cost += *e.Part.Cost
			prevAnswer = answer
			justFinished = true
			if strings.TrimSpace(text) != "" {
				answer = text
			}
		}
	}
	if err := sc.Err(); err != nil {
		return gungnir.Result{}, used, seen, err
	}
	used = gungnir.Usage{InTok: in + cw, OutTok: out + reason, CacheTok: cacheRead, Turns: int64(steps), Compactions: int64(compactions)}
	if a.cfg.Price != nil {
		p := *a.cfg.Price
		cost = (float64(in)*p.Input + float64(out+reason)*p.Output + float64(cacheRead)*p.CacheRead + float64(cw)*p.CacheWrite) / 1e6
	}
	used.CostUSD, used.CostEstimated = cost, true
	switch {
	case broken:
		return gungnir.Result{}, used, seen, errors.New("a step_finish event lacks tokens or cost; refusing to read missing numbers as zero")
	case failed == "" && steps == 0:
		return gungnir.Result{}, used, seen, errors.New("the session ended without a single step")
	case cost == 0 && used.InTok+used.OutTok+used.CacheTok > 0:
		// Whether the session succeeded or not: tokens with no dollars leave the dollar cap blind.
		return gungnir.Result{}, used, seen, errors.New("opencode reported tokens but no cost for this model; set roles.<role>.price in factory.yaml so the caps can count dollars")
	}
	res = gungnir.Result{Status: gungnir.StatusOK, Summary: clip(answer), Output: strings.TrimSpace(answer), Usage: used}
	switch {
	case failed != "":
		res.Status, res.Summary, res.Failure = gungnir.StatusFailed, failed, failure.Classify(status, failed)
	case exit != 0:
		res.Status, res.Summary, res.Failure = gungnir.StatusFailed, fmt.Sprintf("opencode exited %d: %s", exit, res.Summary), gungnir.FailureAgent
	}
	return res, used, seen, res.Validate()
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= 1000 {
		return s
	}
	return string([]rune(s)[:1000]) + "…"
}

// pulseWriter calls f on every write and discards the bytes; a nil f makes it a no-op.
type pulseWriter func()

func (f pulseWriter) Write(p []byte) (int, error) {
	if f != nil {
		f()
	}
	return len(p), nil
}
