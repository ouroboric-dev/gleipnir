// Package opencode is the adapter for opencode run with JSON events (spec §5), on OpenRouter
// models. It runs only in a sandbox. Its configuration goes in through the environment, and the
// repository's own opencode configuration, plugins and skills are switched off, because a plugin
// in a hostile repository ran on startup in the sandbox spike's check.
package opencode

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	runner "github.com/ouroboric-dev/gleipnir/session" // as runner: the tests of this package have a session of their own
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

// Run runs one session in the task's sandbox, on the shared session runner, and reports how it ended and what it used.
// Each session has a driver of its own.
func (a *Agent) Run(ctx context.Context, t gungnir.Task) (gungnir.Result, error) {
	return runner.Run(ctx, t, newDriver(a, t), runner.Options{Name: "opencode", Inactivity: a.inactivity(), MaxStream: maxStream})
}
