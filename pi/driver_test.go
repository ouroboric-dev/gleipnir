package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	runner "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gungnir"
)

// The lines below are the shapes pi 1.10.0 printed in the recorded streams (testdata/stream-*.jsonl), cut to the fields
// the adapter reads.

func line(v map[string]any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// assistant is the message_end of one assistant message: its text, how it stopped and what it used.
func assistant(stop, text string, in, out, cacheRead, cacheWrite int64) string {
	content := []any{map[string]any{"type": "thinking", "thinking": "private thoughts"}}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	return line(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "content": content, "stopReason": stop,
		"usage": map[string]any{"input": in, "output": out, "cacheRead": cacheRead, "cacheWrite": cacheWrite, "reasoning": 0,
			"totalTokens": in + out + cacheRead + cacheWrite, "cost": map[string]any{"total": 0.5}}}})
}

func assistantError(msg string) string {
	return line(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "content": []any{}, "stopReason": "error", "errorMessage": msg,
		"usage": map[string]any{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "totalTokens": 0, "cost": map[string]any{"total": 0}}}})
}

func turnEnd(tools int) string {
	results := []any{}
	for i := 0; i < tools; i++ {
		results = append(results, map[string]any{"role": "toolResult", "toolCallId": fmt.Sprintf("c%d", i)})
	}
	return line(map[string]any{"type": "turn_end", "toolResults": results})
}

func toolStart(id, name string, args any) string {
	return line(map[string]any{"type": "tool_execution_start", "toolCallId": id, "toolName": name, "args": args})
}

func toolEnd(id, name, text string, isErr bool) string {
	return line(map[string]any{"type": "tool_execution_end", "toolCallId": id, "toolName": name, "isError": isErr,
		"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}})
}

const (
	settled = `{"type":"agent_settled","aborted":false}`
	header  = `{"type":"session","version":3,"id":"x","timestamp":"t","cwd":"/work"}`
)

func lines(ls ...string) string { return strings.Join(ls, "\n") + "\n" }

func submitDoc(id string) []string {
	return []string{toolStart(id, "ygg_submit", map[string]any{"output": map[string]any{"findings": []any{}}}),
		toolEnd(id, "ygg_submit", "accepted: the document is a valid ygg.review/v1", false)}
}

func TestObserveSignals(t *testing.T) {
	for _, c := range []struct {
		name string
		line string
		want runner.Signal
	}{
		{"an assistant message counts input, output and cache writes", assistant("stop", "x", 100, 20, 500, 7), runner.Signal{Tokens: 127}},
		{"reasoning is not added: pi's output holds it", strings.Replace(assistant("stop", "x", 100, 20, 0, 0), `"reasoning":0`, `"reasoning":12`, 1), runner.Signal{Tokens: 120}},
		{"an assistant message without usage", `{"type":"message_end","message":{"role":"assistant","stopReason":"stop"}}`, runner.Signal{}},
		{"a tool result message", `{"type":"message_end","message":{"role":"toolResult","usage":{"input":5,"output":5}}}`, runner.Signal{}},
		{"the system message", `{"type":"message_end","message":{"role":"system","content":""}}`, runner.Signal{}},
		{"a turn end", turnEnd(0), runner.Signal{Turn: true}},
		{"a turn end that ran tools", turnEnd(2), runner.Signal{Turn: true}},
		{"a tool start", toolStart("c1", "bash", map[string]any{"command": "ls"}), runner.Signal{ToolStart: true}},
		{"a tool end", toolEnd("c1", "bash", "x", false), runner.Signal{ToolEnd: true}},
		{"a tool update", `{"type":"tool_execution_update","toolCallId":"c1","partialResult":{"content":[]}}`, runner.Signal{}},
		{"a message update", `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hi"}}`, runner.Signal{}},
		{"the settled record", settled, runner.Signal{}},
		{"the session header", header, runner.Signal{}},
		{"a line that is not JSON", "Error: something on stdout", runner.Signal{}},
		{"an empty line", "", runner.Signal{}},
		{"a JSON value that is not an object", "[1,2]", runner.Signal{}},
		{"a message end with a text for usage", `{"type":"message_end","message":{"role":"assistant","usage":"x"}}`, runner.Signal{}},
	} {
		d := newDriver(localAgent(t), gungnir.Task{})
		if got := d.Observe([]byte(c.line)); got != c.want {
			t.Errorf("%s: Observe = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestObserveReadsTheRecordedStreams(t *testing.T) {
	d := newDriver(localAgent(t), gungnir.Task{})
	var tokens int64
	var turns, starts, ends int
	for _, l := range strings.Split(strings.TrimSpace(fixture(t, "stream-tool.jsonl")), "\n") {
		s := d.Observe([]byte(l))
		tokens += s.Tokens
		if s.Turn {
			turns++
		}
		if s.ToolStart {
			starts++
		}
		if s.ToolEnd {
			ends++
		}
	}
	// 150 + 15 for the tool call, 90 + 9 for the answer: the 100 cached tokens are not counted.
	if tokens != 264 || turns != 2 || starts != 1 || ends != 1 {
		t.Errorf("tokens = %d, turns = %d, tool starts = %d, tool ends = %d; want 264, 2, 1, 1", tokens, turns, starts, ends)
	}
}

// Review focus 4: pi has no turn cap, so the driver counts the turn ends. The turn that reaches the cap ends the session
// when it called a tool; a closing answer has called none and is left to run.
func TestTurnCapRule(t *testing.T) {
	tools, closing := turnEnd(1), turnEnd(0)
	for _, c := range []struct {
		name  string
		max   int
		turns []string
		want  []bool
	}{
		{"a tool turn at the cap", 2, []string{tools, tools}, []bool{false, true}},
		{"a closing answer at the cap", 2, []string{tools, closing}, []bool{false, false}},
		{"a tool turn past the cap", 2, []string{tools, closing, tools}, []bool{false, false, true}},
		{"no cap", 0, []string{tools, tools, tools}, []bool{false, false, false}},
		{"a cap of one", 1, []string{tools}, []bool{true}},
	} {
		d := newDriver(localAgent(t), gungnir.Task{MaxTurns: c.max})
		var got []bool
		for _, l := range c.turns {
			s := d.Observe([]byte(l))
			if !s.Turn {
				t.Errorf("%s: a turn end did not say Turn", c.name)
			}
			got = append(got, s.TurnCap)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: TurnCap = %v, want %v", c.name, got, c.want)
		}
	}
}

// finish runs Finish on a stream with the task of a session.
func finish(t *testing.T, stream string, exit int, stderr string, mod func(*gungnir.Task)) (gungnir.Result, error) {
	t.Helper()
	tk := task(&fake{}, t)
	if mod != nil {
		mod(&tk)
	}
	d := newDriver(localAgent(t), tk)
	return d.Finish(context.Background(), tk, []byte(stream), exit, stderr)
}

// Spec §3.5: the first rule that fails is the failure.
func TestFinishFailureOrder(t *testing.T) {
	ok := assistant("stop", "All good.", 10, 5, 0, 0)
	for _, c := range []struct {
		name    string
		stream  string
		exit    int
		stderr  string
		isError bool // a SessionError; otherwise a failed Result
		kind    gungnir.FailureKind
		text    string // in the result's summary, or the error's text
	}{
		{"the session never settled", lines(header, ok), 0, "", true, gungnir.FailureAgent, "the session did not settle"},
		{"nothing printed and pi exited non-zero", "", 127, "pi: command not found", true, gungnir.FailureTransient, "exit 127"},
		{"nothing printed, a quota in stderr", "", 1, "HTTP 402 insufficient credits", true, gungnir.FailureQuota, "exit 1"},
		{"printed, no settle, non-zero exit", lines(header, ok), 1, "", true, gungnir.FailureAgent, "the session did not settle"},
		{"an error stop reason with a status", lines(header, assistantError(`500: {"message":"out of order"}`), settled), 0, "", false, gungnir.FailureTransient, "out of order"},
		{"an error stop reason that is a quota", lines(header, assistantError("402: Insufficient credits"), settled), 0, "", false, gungnir.FailureQuota, "Insufficient credits"},
		{"an error stop reason, a rate limit", lines(header, assistantError("429 Too Many Requests"), settled), 0, "", false, gungnir.FailureTransient, "Too Many Requests"},
		{"an error stop reason, a refused connection", lines(header, assistantError("Connection error.: connect ECONNREFUSED 10.0.0.1:8080"), settled), 0, "", false, gungnir.FailureTransient, "ECONNREFUSED"},
		{"an error stop reason, a bad request", lines(header, assistantError("400: bad request"), settled), 0, "", false, gungnir.FailureAgent, "bad request"},
		{"an aborted stop reason", lines(header, assistant("aborted", "", 10, 0, 0, 0), settled), 0, "", false, gungnir.FailureAgent, "aborted"},
		{"a length stop reason", lines(header, assistant("length", "half a th", 10, 4096, 0, 0), settled), 0, "", false, gungnir.FailureAgent, "length"},
		{"a retry that gave up after a good last message", lines(header, ok, `{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"429: rate limit"}`, settled), 0, "", false, gungnir.FailureTransient, "rate limit"},
		{"a retry that gave up on a quota", lines(header, ok, `{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"402: out of credits"}`, settled), 0, "", false, gungnir.FailureQuota, "out of credits"},
		{"the stop reason before the retry, before the exit code", lines(header, assistantError("402: Insufficient credits"), `{"type":"auto_retry_end","success":false,"finalError":"429: rate limit"}`, settled), 3, "", false, gungnir.FailureQuota, "Insufficient credits"},
		{"the retry before the exit code", lines(header, ok, `{"type":"auto_retry_end","success":false,"finalError":"bad gateway"}`, settled), 3, "", false, gungnir.FailureTransient, "bad gateway"},
		{"pi crashed after a good stream", lines(header, ok, settled), 3, "boom", false, gungnir.FailureAgent, "pi exited 3"},
		{"settled with no assistant message", lines(header, settled), 0, "", true, gungnir.FailureAgent, "without an assistant message"},
	} {
		r, err := finish(t, c.stream, c.exit, c.stderr, nil)
		if c.isError {
			var se *gungnir.SessionError
			if !errors.As(err, &se) || se.Kind != c.kind || !strings.Contains(err.Error(), c.text) || !strings.HasPrefix(err.Error(), "pi: ") {
				t.Errorf("%s: Finish = %+v, %v; want a SessionError of kind %s that says %q", c.name, r, err, c.kind, c.text)
			}
			continue
		}
		if err != nil || r.Status != gungnir.StatusFailed || r.Failure != c.kind || !strings.Contains(r.Summary, c.text) {
			t.Errorf("%s: Finish = %+v, %v; want a failed result of kind %s that says %q", c.name, r, err, c.kind, c.text)
		}
	}
	r, err := finish(t, lines(header, ok, settled), 0, "", nil)
	if err != nil || r.Status != gungnir.StatusOK || r.Failure != "" || r.Summary != "All good." || r.Output != "All good." {
		t.Errorf("a good stream: Finish = %+v, %v", r, err)
	}
}

// Review focus 1: every failure the recorded streams hold is a failure of the right kind, never ok.
func TestRecordedFailuresAreFailures(t *testing.T) {
	for _, c := range []struct {
		file string
		kind gungnir.FailureKind
		text string
	}{
		{"stream-error.jsonl", gungnir.FailureTransient, "stand-in server is out of order"},
		{"stream-quota.jsonl", gungnir.FailureQuota, "Insufficient credits"},
		{"stream-length.jsonl", gungnir.FailureAgent, "length"},
	} {
		r, err := finish(t, fixture(t, c.file), 0, "", nil)
		if err != nil || r.Status != gungnir.StatusFailed || r.Failure != c.kind || !strings.Contains(r.Summary, c.text) {
			t.Errorf("%s: Finish = %+v, %v; want failed, %s, %q", c.file, r, err, c.kind, c.text)
		}
	}
	// pi prints no settle record when it is killed: the same stream cut short is no success.
	cut := fixture(t, "stream-text.jsonl")
	cut = cut[:strings.Index(cut, `{"type":"agent_settled"`)]
	if r, err := finish(t, cut, 0, "", nil); err == nil || !strings.Contains(err.Error(), "did not settle") {
		t.Errorf("a stream without agent_settled: Finish = %+v, %v", r, err)
	}
	// The same stream with its stop reason changed is what pi prints when a run is aborted.
	aborted := strings.Replace(fixture(t, "stream-text.jsonl"), `"stopReason":"stop"`, `"stopReason":"aborted"`, 1)
	if r, err := finish(t, aborted, 0, "", nil); err != nil || r.Status != gungnir.StatusFailed || !strings.Contains(r.Summary, "aborted") {
		t.Errorf("an aborted stream: Finish = %+v, %v", r, err)
	}
}

func TestFinishSubmitted(t *testing.T) {
	withOutput := func(tk *gungnir.Task) { tk.Output = "ygg.review/v1" }
	refused := lines(toolStart("c1", "ygg_submit", map[string]any{"output": map[string]any{"findings": "none"}}),
		toolEnd("c1", "ygg_submit", "refused: findings must be an array", true))
	accepted := lines(submitDoc("c2")...)
	call := func(body string) string {
		return lines(header, assistant("toolUse", "", 10, 5, 0, 0)) + body + lines(turnEnd(1), assistant("stop", "Done.", 10, 5, 0, 0), turnEnd(0), settled)
	}
	for _, c := range []struct {
		name   string
		stream string
		want   *string
	}{
		{"an accepted call", call(accepted), ptr(`{"findings":[]}`)},
		{"a refused call, then a fixed one", call(refused + accepted), ptr(`{"findings":[]}`)},
		{"an accepted call, then a refused one", call(accepted + refused), ptr(`{"findings":[]}`)},
		{"a refused call only", call(refused), nil},
		{"no call", lines(header, assistant("stop", "Done.", 10, 5, 0, 0), settled), nil},
		{"the recorded refused then fixed", fixture(t, "stream-submit.jsonl"), ptr(`{"findings":[]}`)},
		{"a result that is an error with the acceptance text", call(toolStart("c1", "ygg_submit", map[string]any{"output": map[string]any{}}) + "\n" +
			toolEnd("c1", "ygg_submit", "accepted: the document is a valid ygg.review/v1", true) + "\n"), nil},
		{"another tool of the same name shape", call(lines(toolStart("c1", "submit", map[string]any{"output": map[string]any{}}),
			toolEnd("c1", "submit", "accepted: the document is a valid ygg.review/v1", false))), nil},
	} {
		r, err := finish(t, c.stream, 0, "", withOutput)
		if err != nil {
			t.Errorf("%s: Finish = %v", c.name, err)
			continue
		}
		switch {
		case c.want == nil && r.Submitted != nil:
			t.Errorf("%s: Submitted = %s, want none", c.name, r.Submitted)
		case c.want != nil && string(r.Submitted) != *c.want:
			t.Errorf("%s: Submitted = %q, want %q", c.name, r.Submitted, *c.want)
		}
	}
	// A task with no output reads no submit, whatever the stream holds.
	if r, err := finish(t, call(accepted), 0, "", nil); err != nil || r.Submitted != nil {
		t.Errorf("no output: Submitted = %q, %v", r.Submitted, err)
	}
}

func ptr(s string) *string { return &s }

func TestASessionAtItsTurnCapWithoutAnAcceptedSubmitIsATurnLimit(t *testing.T) {
	stream := lines(header, assistant("toolUse", "", 10, 5, 0, 0), turnEnd(1), assistant("stop", "Closing.", 10, 5, 0, 0), turnEnd(0), settled)
	capped := func(tk *gungnir.Task) { tk.Output, tk.MaxTurns = "ygg.review/v1", 2 }
	r, err := finish(t, stream, 0, "", capped)
	want := "the session reached its turn cap (2 turns) without handing back its output"
	if err != nil || r.Status != gungnir.StatusFailed || r.Failure != gungnir.FailureTurnLimit || r.Summary != want || r.Output != "Closing." {
		t.Errorf("Finish = %+v, %v; want failed, turn-limit, %q and the last text kept as the notes", r, err, want)
	}
	for name, mod := range map[string]func(*gungnir.Task){
		"under the cap": func(tk *gungnir.Task) { tk.Output, tk.MaxTurns = "ygg.review/v1", 3 },
		"no cap":        func(tk *gungnir.Task) { tk.Output = "ygg.review/v1" },
		"no output":     func(tk *gungnir.Task) { tk.MaxTurns = 2 },
	} {
		if r, err := finish(t, stream, 0, "", mod); err != nil || r.Status != gungnir.StatusOK {
			t.Errorf("%s: Finish = %+v, %v; want ok", name, r, err)
		}
	}
	withSubmit := lines(header, assistant("toolUse", "", 10, 5, 0, 0)) + lines(submitDoc("c1")...) + lines(turnEnd(1), assistant("stop", "Done.", 10, 5, 0, 0), turnEnd(0), settled)
	if r, err := finish(t, withSubmit, 0, "", capped); err != nil || r.Status != gungnir.StatusOK || string(r.Submitted) != `{"findings":[]}` {
		t.Errorf("an accepted submit at the cap: Finish = %+v, %v; want ok with the document", r, err)
	}
}

// sameUsage compares two usages, the cost to a millionth of a millionth of a dollar: it is a sum of products of floats.
func sameUsage(t *testing.T, what string, got, want gungnir.Usage) {
	t.Helper()
	if math.Abs(got.CostUSD-want.CostUSD) > 1e-12 {
		t.Errorf("%s: cost = %v, want %v", what, got.CostUSD, want.CostUSD)
	}
	got.CostUSD, want.CostUSD = 0, 0
	if got != want {
		t.Errorf("%s = %+v, want %+v", what, got, want)
	}
}

func TestUsage(t *testing.T) {
	d := newDriver(localAgent(t), gungnir.Task{})
	got := d.Usage([]byte(fixture(t, "stream-tool.jsonl")))
	// Two assistant messages: 150 in, 15 out; 90 in, 9 out, 100 cache reads. Priced at 0.10 in and 0.40 out per million.
	want := gungnir.Usage{InTok: 240, OutTok: 24, CacheTok: 100, Turns: 2, CostUSD: (240*0.10 + 24*0.40) / 1e6, CostEstimated: true}
	sameUsage(t, "Usage", got, want)
	cfg := localConfig()
	cfg.Price = &Price{Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 1.25}
	a, _ := New(localModel, cfg)
	stream := lines(assistant("stop", "x", 10, 4, 100, 20), assistant("stop", "y", 5, 1, 0, 0))
	got = newDriver(a, gungnir.Task{}).Usage([]byte(stream))
	want = gungnir.Usage{InTok: 15 + 20, OutTok: 5, CacheTok: 100, Turns: 2, CostUSD: (15*1 + 5*2 + 100*0.1 + 20*1.25) / 1e6, CostEstimated: true}
	sameUsage(t, "Usage with every price", got, want)
	// A stream that ends mid-line, as one cut by a cap does, counts the whole lines.
	cut := lines(assistant("stop", "x", 10, 4, 0, 0)) + `{"type":"message_end","message":{"role":"assistant","usage":{"input":9`
	if got := newDriver(localAgent(t), gungnir.Task{}).Usage([]byte(cut)); got.InTok != 10 || got.Turns != 1 {
		t.Errorf("Usage of a cut stream = %+v", got)
	}
}

// Spec §3.4, §7 (the first open point): the stand-in server reported 20 completion tokens of which 12 were reasoning
// (stream-text.jsonl), and pi printed output 20 and reasoning 12: reasoning is inside output, so adding it would count
// it twice.
func TestReasoningTokensAreInsideOutput(t *testing.T) {
	stream := fixture(t, "stream-text.jsonl")
	if !strings.Contains(stream, `"output":20,"cacheRead":0,"cacheWrite":0,"reasoning":12`) {
		t.Fatal("the recorded stream does not hold the 20 output and 12 reasoning tokens this test is about")
	}
	if got := newDriver(localAgent(t), gungnir.Task{}).Usage([]byte(stream)); got.OutTok != 20 {
		t.Errorf("OutTok = %d, want 20: the reasoning tokens are in it", got.OutTok)
	}
}

// Without a price the cost is the sum of pi's own figure for each message, and is marked estimated.
func TestCostWithoutAPriceIsPisOwnTotal(t *testing.T) {
	d := newDriver(&Agent{cfg: Config{}, model: "x/y"}, gungnir.Task{})
	got := d.Usage([]byte(lines(assistant("stop", "x", 10, 4, 0, 0), assistant("stop", "y", 5, 1, 0, 0))))
	if got.CostUSD != 1.0 || !got.CostEstimated || got.InTok != 15 {
		t.Errorf("Usage = %+v, want cost 1.0 (0.5 for each message) and estimated", got)
	}
}

// Messages inside a compaction are the harness's own call, not a turn of the work. Compaction is off in settings.json, so
// this is what the driver does if pi compacts anyway.
func TestACompactionIsNoTurn(t *testing.T) {
	stream := lines(assistant("toolUse", "", 10, 4, 0, 0), `{"type":"compaction_start","reason":"threshold"}`,
		assistant("stop", "a summary", 50, 8, 0, 0), `{"type":"compaction_end","aborted":false,"willRetry":false}`, assistant("stop", "Done.", 10, 4, 0, 0))
	got := newDriver(localAgent(t), gungnir.Task{}).Usage([]byte(stream))
	if got.Turns != 2 || got.Compactions != 1 || got.InTok != 70 || got.OutTok != 16 {
		t.Errorf("Usage = %+v, want 2 turns, 1 compaction and the tokens of all 3 messages", got)
	}
}

// ---- sessions through the shared runner ----

// paced is a sandbox that prints its lines, each after its pause, as a live session does, and stops at the first line
// after its context ends, as the sandbox kills a command.
type paced struct {
	steps   []pace
	hold    time.Duration // after the last line, until the end of the command
	printed int
}

type pace struct {
	pause time.Duration
	line  string
}

func (p *paced) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if c.Argv[0] == "pi" {
		_, _ = c.Stdout.Write([]byte("1.10.0\n"))
		return gungnir.ExecResult{}, nil
	}
	for _, s := range p.steps {
		select {
		case <-time.After(s.pause):
		case <-ctx.Done():
			return gungnir.ExecResult{ExitCode: 137}, ctx.Err()
		}
		_, _ = c.Stdout.Write([]byte(s.line + "\n"))
		p.printed++
	}
	select {
	case <-ctx.Done():
		return gungnir.ExecResult{ExitCode: 137}, ctx.Err()
	case <-time.After(p.hold):
		return gungnir.ExecResult{}, nil
	}
}

func agentWith(t *testing.T, inactivity *time.Duration) *Agent {
	t.Helper()
	cfg := localConfig()
	cfg.Inactivity = inactivity
	a, err := New(localModel, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func runPaced(t *testing.T, a *Agent, p *paced) (gungnir.Result, error) {
	t.Helper()
	tk := gungnir.Task{Node: "build", Attempt: 1, Prompt: "Build it.", Model: localModel, Sandbox: p, TranscriptDir: t.TempDir(), Timeout: time.Minute}
	return a.Run(context.Background(), tk)
}

func TestASessionThatGoesSilentIsEnded(t *testing.T) {
	p := &paced{steps: []pace{{0, header}}, hold: 10 * time.Second}
	start := time.Now()
	_, err := runPaced(t, agentWith(t, dur(150*time.Millisecond)), p)
	if err == nil || !strings.Contains(err.Error(), "no output for 150ms") || gungnir.FailureOf(err) != gungnir.FailureAgent {
		t.Fatalf("err = %v, want an agent failure that says how long the session was silent", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the session ran %v: the guard did not end it", took)
	}
}

// Review focus 3: a tool call in flight holds the guard past the limit, and its end restarts it from the full limit.
func TestToolInFlightHoldsTheGuard(t *testing.T) {
	limit := 150 * time.Millisecond
	a := agentWith(t, &limit)
	tool := toolStart("c1", "bash", map[string]any{"command": "make test"})
	end := toolEnd("c1", "bash", "ok", false)
	tail := []pace{{0, assistant("stop", "Done.", 10, 5, 0, 0)}, {0, turnEnd(0)}, {0, settled}}

	// The tool runs 4 times the limit in silence, and the session goes on after it.
	p := &paced{steps: append([]pace{{0, header}, {0, tool}, {4 * limit, end}, {limit / 3, turnEnd(1)}}, tail...)}
	if r, err := runPaced(t, a, p); err != nil || r.Status != gungnir.StatusOK {
		t.Fatalf("a long tool call: Run = %+v, %v; want the session to go on while the tool runs", r, err)
	}

	// After the end the full limit runs again: two pauses of 2/3 of it each are two restarts, not one.
	p = &paced{steps: append([]pace{{0, header}, {0, tool}, {2 * limit, end}, {limit * 2 / 3, turnEnd(1)}, {limit * 2 / 3, toolStart("c2", "bash", nil)}, {limit * 2 / 3, toolEnd("c2", "bash", "ok", false)}}, tail...)}
	if r, err := runPaced(t, a, p); err != nil || r.Status != gungnir.StatusOK {
		t.Fatalf("pauses under the limit after a tool end: Run = %+v, %v", r, err)
	}

	// After the end the guard is armed again: a session silent for the limit is ended.
	p = &paced{steps: []pace{{0, header}, {0, tool}, {limit, end}}, hold: 10 * time.Second}
	start := time.Now()
	_, err := runPaced(t, a, p)
	if err == nil || !strings.Contains(err.Error(), "no output for 150ms") {
		t.Fatalf("a session silent after a tool end: err = %v, want it ended as stalled", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("ended after %v", took)
	}

	// A tool that never ends holds the guard for as long as the task's timeout lets it: the timeout is the bound.
	p = &paced{steps: []pace{{0, header}, {0, tool}}, hold: 10 * time.Second}
	tk := gungnir.Task{Node: "build", Attempt: 1, Prompt: "Build it.", Model: localModel, Sandbox: p, TranscriptDir: t.TempDir(), Timeout: 8 * limit}
	_, err = a.Run(context.Background(), tk)
	if err == nil || strings.Contains(err.Error(), "no output for") {
		t.Errorf("a tool in flight at the limit: err = %v, want the timeout's error, not the guard's", err)
	}
}

// live prints one turn after another until its script ends or its context does, as the sandbox kills a command.
type live struct {
	turn  func(n int) []string // the lines of turn n, from 1; nil ends the session
	asked int                  // the turns started
}

func (l *live) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if c.Argv[0] == "pi" {
		_, _ = c.Stdout.Write([]byte("1.10.0\n"))
		return gungnir.ExecResult{}, nil
	}
	_, _ = c.Stdout.Write([]byte(header + "\n"))
	for n := 1; ; n++ {
		ls := l.turn(n)
		if ls == nil {
			return gungnir.ExecResult{}, nil
		}
		for i, ln := range ls {
			if ctx.Err() != nil {
				return gungnir.ExecResult{ExitCode: 137}, ctx.Err()
			}
			if i == 0 {
				l.asked++
			}
			_, _ = c.Stdout.Write([]byte(ln + "\n"))
		}
	}
}

func toolTurn() []string {
	return []string{assistant("toolUse", "", 100, 7, 0, 0), toolStart("r", "read", map[string]any{"path": "x"}), toolEnd("r", "read", "no such file", true), turnEnd(1)}
}

func closingTurn() []string {
	return []string{assistant("stop", "Closing answer.", 100, 7, 0, 0), turnEnd(0), settled}
}

func stubborn(n int) []string {
	if n > 751 {
		return nil
	}
	return toolTurn()
}

func playing(turns ...[]string) func(int) []string {
	return func(n int) []string {
		if n > len(turns) {
			return nil
		}
		return turns[n-1]
	}
}

func runLive(t *testing.T, l *live, mod func(*gungnir.Task)) (gungnir.Result, error) {
	t.Helper()
	tk := gungnir.Task{Node: "build", Attempt: 1, Prompt: "Build it.", Model: localModel, Output: "ygg.review/v1", MaxTurns: 2, Sandbox: l, TranscriptDir: t.TempDir()}
	if mod != nil {
		mod(&tk)
	}
	return localAgent(t).Run(context.Background(), tk)
}

// Review focus 4, through the runner: a model that goes on calling tools past the cap is ended at the turn that reached
// it, and the result is a turn limit when it handed nothing back.
func TestASessionThatCallsToolsPastItsTurnCapIsEnded(t *testing.T) {
	l := &live{turn: stubborn}
	r, err := runLive(t, l, nil)
	want := "the session reached its turn cap (2 turns) without handing back its output"
	if err != nil || l.asked != 2 || r.Status != gungnir.StatusFailed || r.Failure != gungnir.FailureTurnLimit || r.Summary != want {
		t.Errorf("Run = %+v, %v after %d turns; want a turn limit after 2", r, err, l.asked)
	}
	if r.Usage.Turns != 2 || r.Usage.InTok != 200 || r.Usage.OutTok != 14 || r.Provider != "local" || r.TranscriptPath == "" {
		t.Errorf("Usage = %+v, Provider = %q; want the 2 turns used", r.Usage, r.Provider)
	}
	// Without a contract the same session is reported as it ended: ok.
	l = &live{turn: stubborn}
	r, err = runLive(t, l, func(tk *gungnir.Task) { tk.Output = "" })
	if err != nil || r.Status != gungnir.StatusOK || l.asked != 2 || r.Usage.Turns != 2 {
		t.Errorf("no contract: Run = %+v, %v after %d turns; want ok after 2", r, err, l.asked)
	}
}

func TestAClosingAnswerAtTheCapIsLeftToRun(t *testing.T) {
	l := &live{turn: playing(toolTurn(), closingTurn())}
	r, err := runLive(t, l, func(tk *gungnir.Task) { tk.Output = "" })
	if err != nil || r.Status != gungnir.StatusOK || r.Summary != "Closing answer." || r.Usage.Turns != 2 {
		t.Errorf("Run = %+v, %v; want the closing answer at the cap to finish", r, err)
	}
	// The cap is not read as a plain count: a session that stops by itself at 3 turns of a cap of 5 is untouched.
	l = &live{turn: playing(toolTurn(), toolTurn(), closingTurn())}
	r, err = runLive(t, l, func(tk *gungnir.Task) { tk.Output, tk.MaxTurns = "", 5 })
	if err != nil || r.Status != gungnir.StatusOK || l.asked != 3 {
		t.Errorf("under the cap: Run = %+v, %v", r, err)
	}
}

func TestAnAcceptedSubmitAtTheCapSurvivesTheEnd(t *testing.T) {
	submit := append(append([]string{assistant("toolUse", "", 100, 7, 0, 0)}, submitDoc("s1")...), turnEnd(1))
	l := &live{turn: playing(toolTurn(), submit, toolTurn())}
	r, err := runLive(t, l, nil)
	if err != nil || r.Status != gungnir.StatusOK || string(r.Submitted) != `{"findings":[]}` || l.asked != 2 {
		t.Errorf("Run = %+v, %v after %d turns; want ok with the document, ended at the cap", r, err, l.asked)
	}
}

func TestASessionWithoutACapIsNotEndedByTheAdapter(t *testing.T) {
	l := &live{turn: func(n int) []string {
		switch {
		case n <= 5:
			return toolTurn()
		case n == 6:
			return closingTurn()
		}
		return nil
	}}
	r, err := runLive(t, l, func(tk *gungnir.Task) { tk.Output, tk.MaxTurns = "", 0 })
	if err != nil || r.Status != gungnir.StatusOK || l.asked != 6 || r.Usage.Turns != 6 {
		t.Errorf("Run = %+v, %v after %d turns", r, err, l.asked)
	}
}

// A session that the token cap ended reports the token cap, and the usage up to it.
func TestTheTokenLimitEndsASession(t *testing.T) {
	l := &live{turn: stubborn}
	_, err := runLive(t, l, func(tk *gungnir.Task) { tk.MaxTurns, tk.MaxTokens = 0, 300 })
	if gungnir.FailureOf(err) != gungnir.FailureTokenLimit {
		t.Fatalf("err = %v, want a token limit", err)
	}
	var se *gungnir.SessionError
	if !errors.As(err, &se) || se.Usage.InTok != 300 || se.Usage.OutTok != 21 {
		t.Errorf("Usage = %+v, want the 3 messages that went over 300 tokens", se)
	}
}

// Each Run has a driver of its own: two sessions of one Agent at once each get their own answer.
func TestTwoSessionsOfOneAgentAtOnceShareNothing(t *testing.T) {
	a := localAgent(t)
	var wg sync.WaitGroup
	answers := []string{"first", "second"}
	results := make([]gungnir.Result, 2)
	errs := make([]error, 2)
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stream := lines(header, assistant("stop", answers[i], 10, int64(5+i), 0, 0), turnEnd(0), settled)
			tk := gungnir.Task{Node: "review", Attempt: i + 1, Prompt: "x", Model: localModel, Sandbox: &fake{stdout: stream}, TranscriptDir: t.TempDir(), MaxTurns: 5}
			results[i], errs[i] = a.Run(context.Background(), tk)
		}()
	}
	wg.Wait()
	for i := range answers {
		if errs[i] != nil || results[i].Output != answers[i] || results[i].Usage.OutTok != int64(5+i) {
			t.Errorf("session %d: %+v, %v", i, results[i], errs[i])
		}
	}
}

func TestOutputOfAFailedStartIsTheSandboxsFailure(t *testing.T) {
	f := &fake{err: errors.New("podman exec: no such container")}
	_, err := localAgent(t).Run(context.Background(), task(f, t))
	if err == nil || gungnir.FailureOf(err) != gungnir.FailureInfra || !strings.Contains(err.Error(), "pi: ") {
		t.Errorf("err = %v (kind %s), want an infra failure", err, gungnir.FailureOf(err))
	}
}

// turnEndError is the turn_end pi prints for an attempt that failed: its message has the stop reason "error".
func turnEndError() string {
	return line(map[string]any{"type": "turn_end", "message": map[string]any{"role": "assistant", "stopReason": "error"}, "toolResults": []any{}})
}

// A retried error is no turn: pi prints a turn_end for each failed attempt, and the retries must not use up the cap.
func TestARetriedErrorIsNoTurn(t *testing.T) {
	d := newDriver(localAgent(t), gungnir.Task{MaxTurns: 2})
	if s := d.Observe([]byte(turnEndError())); s.Turn || s.TurnCap {
		t.Errorf("an errored turn end said %+v, want no turn", s)
	}
	if s := d.Observe([]byte(turnEnd(1))); !s.Turn {
		t.Errorf("a turn end without an error said %+v, want a turn", s)
	}
	retry := []string{assistantError("500: server_error"), turnEndError(), `{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":1,"errorMessage":"500"}`}
	l := &live{turn: playing(toolTurn(), retry, closingTurn())}
	r, err := runLive(t, l, func(tk *gungnir.Task) { tk.Output = "" })
	if err != nil || r.Status != gungnir.StatusOK || r.Usage.Turns != 2 || r.Summary != "Closing answer." || l.asked != 3 {
		t.Errorf("Run = %+v, %v after %d turns; want ok with 2 turns, the retry not halted", r, err, l.asked)
	}
	// The stream is counted the same way after the session: Usage and the turn limit of Finish.
	stream := lines(append(append(toolTurn(), retry...), closingTurn()...)...)
	if got := newDriver(localAgent(t), gungnir.Task{}).Usage([]byte(stream)); got.Turns != 2 {
		t.Errorf("Usage.Turns = %d, want 2", got.Turns)
	}
}
