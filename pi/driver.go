package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/ouroboric-dev/gleipnir/failure"
	runner "github.com/ouroboric-dev/gleipnir/session" // as runner: the tests of this package have a session of their own
	"github.com/ouroboric-dev/gleipnir/submit"
	"github.com/ouroboric-dev/gungnir"
)

// bridge is the pi extension of the work image that gives the session its ygg_submit and ygg_check tools (spec §3.6).
const bridge = "/opt/ygg/lib/pi/pi-bridge.js"

// submitTool is the name of the tool the session submits its output with: the name opencode shows its model for the
// same server.
const submitTool = submit.Server + "_submit"

// The reasoning-tokens question (spec §3.4, §7): does pi's usage.output already hold the reasoning tokens?
//
// ANSWER: yes. In testdata/stream-text.jsonl the stand-in server's last chunk said completion_tokens 20 with
// completion_tokens_details.reasoning_tokens 12, and pi printed the assistant message_end's usage as output 20 and
// reasoning 12: pi's reasoning is a part of its output, not a third number beside it. So the driver never adds
// usage.reasoning: output alone is the output tokens, and adding reasoning would count the thinking twice. The same
// holds when a server reports no reasoning tokens (llama-server may not): reasoning is then 0 and output is what it was.
// Measured against a stand-in, not the real llama-server (PI-T09 checks that one).

// driver is the adapter's part of one session on the shared runner (package session): the command, the reading of pi's
// events and the result. It serves one session, because it keeps that session's turn count and version.
//
// pi --mode json prints a tool's start and its end as two events, so Observe says both and the silence guard holds while
// a tool runs (a build that prints nothing for ten minutes is not a stalled session). pi has no turn cap, so the driver
// counts the turn_end events itself.
type driver struct {
	a        *Agent
	maxTurns int
	turnEnds int         // the turn_end events seen; Observe is called from one goroutine
	capped   atomic.Bool // Observe said that the session is at its turn cap, so the runner ended it
	version  string      // what pi --version said, or ""
}

var (
	_ runner.Driver  = (*driver)(nil)
	_ runner.Starter = (*driver)(nil)
)

// newDriver is the driver of one session of a for t.
func newDriver(a *Agent, t gungnir.Task) *driver { return &driver{a: a, maxTurns: t.MaxTurns} }

// Command checks the task against the adapter and builds the session's command: the constant script, pi's flags as its
// arguments, and the two files and the contract in the environment. The prompt goes on stdin, which ends with it: pi
// reads all of stdin before it starts, and hangs when stdin is an open pipe that never ends (pi#10415).
func (d *driver) Command(t gungnir.Task) (runner.Command, error) {
	a := d.a
	ref := a.provider() + "/" + a.model
	if t.Model != "" && t.Model != ref {
		return runner.Command{}, fmt.Errorf("pi: the task's model %q isn't the adapter's %q", t.Model, ref)
	}
	if len(t.Images) > 0 {
		if err := t.CheckImages(); err != nil {
			return runner.Command{}, fmt.Errorf("pi: %w", err)
		}
		if !a.cfg.Images {
			return runner.Command{}, fmt.Errorf("pi: the task has images and the role's model %s does not read images: set images: true on the role, or choose a model that does", ref)
		}
	}
	models, err := a.modelsJSON()
	if err != nil {
		return runner.Command{}, fmt.Errorf("pi: %w", err)
	}
	var inactivity time.Duration
	if a.cfg.Inactivity != nil && *a.cfg.Inactivity > 0 {
		inactivity = *a.cfg.Inactivity
	}
	settings, err := settingsJSON(inactivity)
	if err != nil {
		return runner.Command{}, fmt.Errorf("pi: %w", err)
	}
	env := map[string]string{modelsVar: models, settingsVar: settings}
	if !a.local {
		// The key reaches pi through the environment only: models.json names no key, and pi reads this variable for its
		// openrouter provider.
		key := a.getenv(KeyVar)
		if key == "" {
			return runner.Command{}, fmt.Errorf("pi: %s is not set; use a dedicated OpenRouter key with a credit limit", KeyVar)
		}
		env[KeyVar] = key
	}
	if t.Output != "" {
		env[submit.ContractVar] = t.Output
	}
	for _, k := range t.EnvAllowlist {
		if k == KeyVar || k == submit.ContractVar || strings.HasPrefix(k, "PI_") || strings.HasPrefix(k, "YGG_PI_") ||
			k == "ANTHROPIC_API_KEY" || k == "CLAUDE_CODE_OAUTH_TOKEN" {
			return runner.Command{}, fmt.Errorf("pi: %s may not be on a task's allowlist: the adapter sets its own variables, and holds no Anthropic credential", k)
		}
		if v := a.getenv(k); v != "" {
			env[k] = v
		}
	}
	return runner.Command{Argv: args(t, ref, a.thinking()), Env: env, Stdin: strings.NewReader(t.Prompt)}, nil
}

// thinking is pi's --thinking level. A local model gets off: the server decides, and pi then sends no thinking field. An
// OpenRouter model gets the role's reasoning, high when unset (spec §3.2).
func (a *Agent) thinking() string {
	switch {
	case a.local:
		return "off"
	case a.cfg.Reasoning == "":
		return "high"
	}
	return a.cfg.Reasoning
}

// args is the argv of a session: the script, its name and pi's flags (spec §3.2).
func args(t gungnir.Task, ref, thinking string) []string {
	tools := "read,bash,edit,write,grep,find,ls"
	if t.ReadOnly {
		tools = "read,grep,find,ls"
	}
	if t.Output != "" {
		tools += ",ygg_submit,ygg_check"
	}
	argv := []string{"sh", "-c", script, scriptName,
		"--mode", "json", "--no-session", "--no-context-files", "--no-extensions", "--no-skills", "--no-prompt-templates",
		"--no-mcp", "--no-approve", "--model", ref, "--thinking", thinking, "--tools", tools}
	if t.Output != "" {
		argv = append(argv, "-e", bridge)
	}
	// One @file for each image, in order, after the flags: pi resolves each from its working folder (the session's) and
	// puts the picture in the first message. A path that CheckImages passed never starts with a dash.
	for _, p := range t.Images {
		argv = append(argv, "@"+p)
	}
	return argv
}

// Start asks the tool for its version in the sandbox. A session that can't say is still a session; the version is for the
// ledger.
func (d *driver) Start(ctx context.Context, t gungnir.Task) {
	var out bytes.Buffer
	res, err := t.Sandbox.Run(ctx, gungnir.Cmd{Argv: []string{"pi", "--version"}, Env: map[string]string{"PI_OFFLINE": "1"}, Stdout: &out})
	if err != nil || res.ExitCode != 0 {
		return
	}
	d.version = strings.TrimSpace(out.String())
}

// event is the part of one JSON line of pi's stream that the adapter reads.
type event struct {
	Type    string `json:"type"`
	Message *struct {
		Role         string `json:"role"`
		StopReason   string `json:"stopReason"`
		ErrorMessage string `json:"errorMessage"`
		Content      []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage *struct {
			Input      int64 `json:"input"`
			Output     int64 `json:"output"`
			CacheRead  int64 `json:"cacheRead"`
			CacheWrite int64 `json:"cacheWrite"`
			Cost       struct {
				Total float64 `json:"total"`
			} `json:"cost"`
		} `json:"usage"`
	} `json:"message"`
	ToolResults []json.RawMessage `json:"toolResults"`
	ToolCallID  string            `json:"toolCallId"`
	ToolName    string            `json:"toolName"`
	Args        json.RawMessage   `json:"args"`
	IsError     bool              `json:"isError"`
	Result      *struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Success    *bool  `json:"success"`
	FinalError string `json:"finalError"`
}

// errored says that the event holds an assistant message that ended in an error. Observe reads line by line and cannot
// see the auto_retry_start that follows, so no errored turn is counted: a retried one is no turn of the work, and one
// that ends the session (its retries used up) fails the session whatever its turn count.
func (e event) errored() bool { return e.Message != nil && e.Message.StopReason == "error" }

// decode reads one line as an event; ok is false for anything that is not a JSON object.
func decode(line []byte) (e event, ok bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &e) != nil {
		return event{}, false
	}
	return e, true
}

func (e event) assistantEnd() bool {
	return e.Type == "message_end" && e.Message != nil && e.Message.Role == "assistant"
}

// text is the text of an assistant message: its text blocks, not its thinking.
func (e event) text() string {
	var b strings.Builder
	for _, c := range e.Message.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// resultText is the text of a tool's result.
func (e event) resultText() string {
	if e.Result == nil {
		return ""
	}
	var parts []string
	for _, c := range e.Result.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Observe reads one event (spec §3.4): the tokens of a finished message, a turn's end and whether it puts the session at
// its turn cap, and a tool call's start and end.
func (d *driver) Observe(line []byte) runner.Signal {
	e, ok := decode(line)
	if !ok {
		return runner.Signal{}
	}
	switch {
	case e.assistantEnd():
		if u := e.Message.Usage; u != nil {
			// Reasoning is part of Output (see the answer above), and cache reads are not input tokens.
			return runner.Signal{Tokens: u.Input + u.Output + u.CacheWrite}
		}
	case e.Type == "turn_end":
		if e.errored() {
			return runner.Signal{} // a failed attempt: pi retries it, and a retry is no turn of the work
		}
		d.turnEnds++
		s := runner.Signal{Turn: true}
		// A turn at or over the cap that called a tool is followed by another one: pi asks again for as long as the model
		// calls tools. A closing answer called none and is left to run.
		if d.maxTurns > 0 && d.turnEnds >= d.maxTurns && len(e.ToolResults) > 0 {
			s.TurnCap = true
			d.capped.Store(true)
		}
		return s
	case e.Type == "tool_execution_start":
		return runner.Signal{ToolStart: true}
	case e.Type == "tool_execution_end":
		return runner.Signal{ToolEnd: true}
	}
	return runner.Signal{}
}

// parsed is what a whole stream holds.
type parsed struct {
	seen        bool   // any event at all
	settled     bool   // pi printed agent_settled: it has no automatic work left
	last        *event // the last assistant message_end outside a compaction
	answer      string // the text of the last such message that has any
	retryFailed string // the finalError of an auto_retry_end that failed; retryDone says there was one
	retryDone   bool
	turnEnds    int
	in, out     int64 // summed over the assistant messages
	cacheRead   int64
	cacheWrite  int64
	cost        float64 // the sum of pi's own cost figures
	turns       int64
	compactions int64
}

// parse reads a stream: whole lines only, so a stream that ends mid-line counts what was complete.
func parse(stream []byte) (p parsed, err error) {
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	inCompaction := false
	for sc.Scan() {
		e, ok := decode(sc.Bytes())
		if !ok {
			continue
		}
		p.seen = true
		switch {
		case e.Type == "agent_settled":
			p.settled = true
		case e.Type == "turn_end":
			if !e.errored() {
				p.turnEnds++
			}
		case e.Type == "compaction_start":
			inCompaction = true
			p.compactions++
		case e.Type == "compaction_end":
			inCompaction = false
		case e.Type == "auto_retry_end" && e.Success != nil && !*e.Success:
			p.retryDone, p.retryFailed = true, e.FinalError
		case e.assistantEnd():
			if u := e.Message.Usage; u != nil {
				p.in += u.Input
				p.out += u.Output
				p.cacheRead += u.CacheRead
				p.cacheWrite += u.CacheWrite
				p.cost += u.Cost.Total
			}
			if inCompaction {
				continue // the harness's own call: its tokens were spent, but it is no turn and no answer
			}
			if !e.errored() {
				p.turns++
			}
			ev := e
			p.last = &ev
			if txt := e.text(); strings.TrimSpace(txt) != "" {
				p.answer = txt
			}
		}
	}
	return p, sc.Err()
}

// usage is the session's usage (spec §3.5): cache reads stay apart from the other input, because they bill at another
// rate. The cost is the price's when the role has one (a local model always), computed as opencode computes it, or the
// sum of pi's own figures; either way it is an estimate, the provider's real bill is not in the events.
func (d *driver) usage(p parsed) gungnir.Usage {
	u := gungnir.Usage{InTok: p.in + p.cacheWrite, OutTok: p.out, CacheTok: p.cacheRead, Turns: p.turns, Compactions: p.compactions, CostEstimated: true}
	if pr := d.a.cfg.Price; pr != nil {
		u.CostUSD = (float64(p.in)*pr.Input + float64(p.out)*pr.Output + float64(p.cacheRead)*pr.CacheRead + float64(p.cacheWrite)*pr.CacheWrite) / 1e6
	} else {
		u.CostUSD = p.cost
	}
	return u
}

// Usage is what the messages that finished in stream used.
func (d *driver) Usage(stream []byte) gungnir.Usage {
	p, _ := parse(stream)
	return d.usage(p)
}

// status is the HTTP status that pi prints at the start of an API error's text ("500: {...}", "429 Too Many Requests"),
// or 0.
var status = regexp.MustCompile(`^\s*([1-5][0-9]{2})\b`)

// classify says how a failure that pi reported in words failed. pi prints the provider's status at the start of the text
// when it has one, which failure.Classify wants separately.
func classify(msg string) gungnir.FailureKind {
	code := 0
	if m := status.FindStringSubmatch(msg); m != nil {
		code, _ = strconv.Atoi(m[1]) // three digits by the pattern
	}
	return failure.Classify(code, msg)
}

// Finish reads the whole stream into the result, then the submitted output and the turn limit (spec §3.5). pi exits 0
// after a run that failed, so the events decide: the first rule that does not hold is the failure.
func (d *driver) Finish(ctx context.Context, t gungnir.Task, stream []byte, exit int, stderr string) (gungnir.Result, error) {
	p, err := parse(stream)
	used := d.usage(p)
	sessionErr := func(kind gungnir.FailureKind, format string, a ...any) (gungnir.Result, error) {
		return gungnir.Result{}, &gungnir.SessionError{Kind: kind, Usage: used, Err: fmt.Errorf("pi: "+format, a...)}
	}
	if err != nil {
		return sessionErr(gungnir.FailureAgent, "reading the session's events: %v", err)
	}
	// A session the adapter ended at its turn cap has no agent_settled: the runner killed pi at the turn.
	capped := d.capped.Load() || t.MaxTurns > 0 && p.turnEnds > t.MaxTurns
	if !p.settled && !capped {
		kind := gungnir.FailureAgent
		if k := failure.Classify(0, stderr); k == gungnir.FailureQuota {
			kind = k
		} else if !p.seen && exit != 0 {
			kind = gungnir.FailureTransient // the tool crashed before it printed an event (spec §12)
		}
		return sessionErr(kind, "the session did not settle (exit %d; stderr: %s)", exit, tail(stderr))
	}
	if p.last == nil {
		return sessionErr(gungnir.FailureAgent, "the session ended without an assistant message (exit %d; stderr: %s)", exit, tail(stderr))
	}
	res := gungnir.Result{Status: gungnir.StatusFailed, Usage: used, Provider: d.a.provider(), CLIVersion: d.version, Output: strings.TrimSpace(p.answer)}
	failed := func(kind gungnir.FailureKind, summary string) (gungnir.Result, error) {
		res.Failure, res.Summary = kind, clip(summary)
		return res, res.Validate()
	}
	switch m := p.last.Message; {
	case m.StopReason == "error":
		msg := m.ErrorMessage
		if msg == "" {
			msg = "the model's response ended with an error"
		}
		return failed(classify(msg), msg)
	case m.StopReason == "aborted" || m.StopReason == "length":
		return failed(gungnir.FailureAgent, fmt.Sprintf("the model's last response ended with stop reason %q", m.StopReason))
	case p.retryDone:
		return failed(classify(p.retryFailed), p.retryFailed)
	case exit != 0:
		return failed(gungnir.FailureAgent, fmt.Sprintf("pi exited %d: %s", exit, tail(stderr)))
	}
	res.Status, res.Summary = gungnir.StatusOK, clip(p.answer)
	if t.Output != "" {
		// A read failure is an error, not a nil Submitted: Result has no field to say why, and Odin would repair blind.
		if res.Submitted, err = lastSubmit(ctx, t, stream); err != nil {
			return sessionErr(gungnir.FailureAgent, "%v", err)
		}
		// A session at its cap has had its closing turn, or was ended there (see Observe), so it cannot submit any more.
		if res.Submitted == nil && t.MaxTurns > 0 && (capped || used.Turns >= int64(t.MaxTurns)) {
			res = failure.TurnLimit(res, t.MaxTurns)
		}
	}
	if err := res.Validate(); err != nil {
		return sessionErr(gungnir.FailureAgent, "%v", err)
	}
	return res, nil
}

// lastSubmit is the output document of the last call of the ygg_submit tool whose result accepted it, or nil. pi prints a
// tool call as a tool_execution_start with its arguments and a tool_execution_end with its result text and whether it was
// an error; submit.Tracker pairs them by the call's id and applies ygg-submit's rule for an acceptance.
func lastSubmit(ctx context.Context, t gungnir.Task, stream []byte) ([]byte, error) {
	tr := submit.NewTracker(t.Output)
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' || !bytes.Contains(line, []byte(submitTool)) {
			continue
		}
		e, ok := decode(line)
		if !ok || e.ToolName != submitTool {
			continue
		}
		switch e.Type {
		case "tool_execution_start":
			tr.Call(e.ToolCallID, e.Args)
		case "tool_execution_end":
			tr.Result(e.ToolCallID, e.resultText(), e.IsError || e.Result != nil && e.Result.IsError)
		}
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

func clip(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= 1000 {
		return s
	}
	return string([]rune(s)[:1000]) + "…"
}
