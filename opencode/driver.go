package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ouroboric-dev/gleipnir/failure"
	runner "github.com/ouroboric-dev/gleipnir/session" // as runner: the tests of this package have a session of their own
	"github.com/ouroboric-dev/gleipnir/submit"
	"github.com/ouroboric-dev/gungnir"
)

// driver is the adapter's part of one session on the shared runner (package session): the command, the reading of
// opencode's events and the result. It serves one session, because it keeps that session's turn count and version.
//
// opencode run --format json names a tool call only once it has ended: one tool_use event, with the call's input and
// its output, and a status of completed or error. Nothing is printed when a tool starts. In 58 opencode transcripts of
// lab runs, 1644 tool_use events were 1599 completed and 45 error, none running or pending, each printed 1 to 3 ms after
// its own part.state.time.end. So Observe never says that a tool started or ended: the silence guard counts the time a
// tool runs as silence, and a role whose tools run long sets its inactivity to match.
type driver struct {
	a       *Agent
	turns   turnCap
	version string // what opencode --version said, or ""
}

var (
	_ runner.Driver  = (*driver)(nil)
	_ runner.Starter = (*driver)(nil)
)

// newDriver is the driver of one session of a for t.
func newDriver(a *Agent, t gungnir.Task) *driver {
	return &driver{a: a, turns: turnCap{max: t.MaxTurns}}
}

// Command checks the task against the adapter and builds the session's command: the model, the images, the key, the
// configuration and the environment. The prompt goes on stdin.
func (d *driver) Command(t gungnir.Task) (runner.Command, error) {
	a := d.a
	ref := a.provider() + "/" + a.model
	if t.Model != "" && t.Model != ref {
		return runner.Command{}, fmt.Errorf("opencode: the task's model %q isn't the adapter's %q", t.Model, ref)
	}
	if len(t.Images) > 0 {
		if err := t.CheckImages(); err != nil {
			return runner.Command{}, fmt.Errorf("opencode: %w", err)
		}
		if !a.cfg.Images {
			return runner.Command{}, fmt.Errorf("opencode: the task has images and the role's model %s does not read images: set images: true on the role, or choose a model that does", ref)
		}
	}
	env := map[string]string{}
	if !a.local {
		key := a.getenv(KeyVar)
		if key == "" {
			return runner.Command{}, fmt.Errorf("opencode: %s is not set; use a dedicated OpenRouter key with a credit limit", KeyVar)
		}
		env[KeyVar] = key
	}
	conf, err := a.ConfigJSON(t)
	if err != nil {
		return runner.Command{}, err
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
			return runner.Command{}, fmt.Errorf("opencode: %s may not be on a task's allowlist: the adapter sets its own variables, and holds no Anthropic credential", k)
		}
		if v := a.getenv(k); v != "" {
			env[k] = v
		}
	}
	return runner.Command{Argv: args(t, ref), Env: env, Stdin: strings.NewReader(t.Prompt)}, nil
}

// Start asks the tool for its version in the sandbox. A session that can't say is still a session; the version is for
// the ledger.
func (d *driver) Start(ctx context.Context, t gungnir.Task) {
	var out bytes.Buffer
	res, err := t.Sandbox.Run(ctx, gungnir.Cmd{Argv: []string{"opencode", "--version"}, Env: map[string]string{"OPENCODE_DISABLE_PROJECT_CONFIG": "1"}, Stdout: &out})
	if err != nil || res.ExitCode != 0 {
		return
	}
	d.version = strings.TrimSpace(out.String())
}

// Observe reads one event: the tokens of a finished step, and whether the session is at its turn cap now (see turnCap).
// It never counts a turn itself, and never sees a tool start (see driver).
func (d *driver) Observe(line []byte) runner.Signal {
	return runner.Signal{Tokens: stepTokens(line), TurnCap: d.turns.passed(line)}
}

// Usage is what the steps that finished in stream used.
func (d *driver) Usage(stream []byte) gungnir.Usage {
	_, used, _, _ := d.parse(bytes.NewReader(stream), 0)
	return used
}

// Finish reads the whole stream into the result, then the submitted output and the turn limit.
func (d *driver) Finish(ctx context.Context, t gungnir.Task, stream []byte, exit int, stderr string) (gungnir.Result, error) {
	r, used, seen, err := d.parse(bytes.NewReader(stream), exit)
	if err != nil {
		kind := gungnir.FailureAgent
		if k := failure.Classify(0, stderr); k == gungnir.FailureQuota {
			kind = k
		} else if !seen && exit != 0 {
			kind = gungnir.FailureTransient // the tool crashed before it printed an event (spec §12)
		}
		return gungnir.Result{}, &gungnir.SessionError{Kind: kind, Usage: used,
			Err: fmt.Errorf("opencode: %w (exit %d; stderr: %s)", err, exit, tail(stderr))}
	}
	r.Provider, r.CLIVersion = d.a.provider(), d.version
	if t.Output != "" {
		// A read failure is an error, not a nil Submitted: Result has no field to say why, and Odin would repair
		// blind. The session's usage goes with it.
		if r.Submitted, err = lastSubmit(ctx, t, stream); err != nil {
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

// tail is the end of a tool's standard error, for an error text.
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
func (d *driver) parse(r io.Reader, exit int) (res gungnir.Result, used gungnir.Usage, seen bool, err error) {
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
	if d.a.cfg.Price != nil {
		p := *d.a.cfg.Price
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
