package claudecode

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	runner "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gungnir"
)

// slow is a tool that prints the lines given, each after its pause, then ends by itself after hold, or as the sandbox
// kills the command.
type slow struct {
	lines []string
	pause time.Duration
	hold  time.Duration
}

func (s *slow) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	for _, l := range s.lines {
		select {
		case <-ctx.Done():
			return gungnir.ExecResult{ExitCode: 137}, ctx.Err()
		case <-time.After(s.pause):
		}
		_, _ = c.Stdout.Write([]byte(l + "\n"))
	}
	select {
	case <-ctx.Done():
		return gungnir.ExecResult{ExitCode: 137}, ctx.Err()
	case <-time.After(s.hold):
		return gungnir.ExecResult{}, nil
	}
}

func dur(d time.Duration) *time.Duration { return &d }

func agentWith(inactivity *time.Duration) *Agent {
	a := agent()
	a.Inactivity = inactivity
	return a
}

func slowTask(t *testing.T, s gungnir.Runner, timeout time.Duration) gungnir.Task {
	t.Helper()
	return gungnir.Task{Role: "implementer", Node: "build", Attempt: 1, Prompt: "Build it.", Model: "sonnet",
		Sandbox: s, Gateway: gw(), TranscriptDir: t.TempDir(), Timeout: timeout}
}

const toolUseLine = `{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test ./..."}}],"usage":{"input_tokens":4}}}`
const toolResultLine = `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok","is_error":false}]}}`

func TestClaudeCodeHasNoGuardByDefault(t *testing.T) {
	limit := 30 * time.Millisecond
	for name, in := range map[string]*time.Duration{"nil": nil, "zero": dur(0)} {
		t.Run(name, func(t *testing.T) {
			s := &slow{lines: []string{initLine}, hold: 10 * limit}
			s.lines = append(s.lines, okResult)
			r, err := agentWith(in).Run(context.Background(), slowTask(t, s, time.Minute))
			if err != nil {
				t.Fatalf("a session silent for ten times a short limit failed: %v", err)
			}
			if r.Status != gungnir.StatusOK {
				t.Errorf("status = %q, want ok", r.Status)
			}
		})
	}
}

func TestClaudeCodeGuardEndsASilentSession(t *testing.T) {
	s := &slow{lines: []string{initLine}, hold: 10 * time.Second}
	start := time.Now()
	_, err := agentWith(dur(150*time.Millisecond)).Run(context.Background(), slowTask(t, s, time.Minute))
	if err == nil {
		t.Fatal("a silent session was reported as done")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the session ran %v: the guard did not end it", took)
	}
	if want := "claude-code: no output for 150ms: the session was ended as stalled"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want it to say %q", err, want)
	}
	if k := gungnir.FailureOf(err); k != gungnir.FailureAgent {
		t.Errorf("kind = %q, want agent", k)
	}
}

func TestClaudeCodeNegativeInactivityIsRefused(t *testing.T) {
	_, err := agentWith(dur(-time.Second)).Run(context.Background(), slowTask(t, &slow{}, time.Minute))
	want := "claude-code: inactivity -1s is negative; use 0 to turn the guard off"
	if err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
}

func TestClaudeCodeToolInFlightHoldsTheGuard(t *testing.T) {
	// 100ms limit, a tool that runs 300ms without a line: the session is not ended; then it ends by itself.
	s := &slow{lines: []string{initLine, toolUseLine}, pause: time.Millisecond}
	s.hold = 0
	sb := &toolSandbox{slow: s, silence: 300 * time.Millisecond, rest: []string{toolResultLine, okResult}}
	r, err := agentWith(dur(100*time.Millisecond)).Run(context.Background(), slowTask(t, sb, time.Minute))
	if err != nil {
		t.Fatalf("a tool in flight did not hold the guard: %v", err)
	}
	if r.Status != gungnir.StatusOK {
		t.Errorf("status = %q, want ok", r.Status)
	}
}

// toolSandbox prints the lines of slow, stays silent, then prints rest.
type toolSandbox struct {
	*slow
	silence time.Duration
	rest    []string
}

func (s *toolSandbox) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	for _, l := range s.lines {
		_, _ = c.Stdout.Write([]byte(l + "\n"))
	}
	select {
	case <-ctx.Done():
		return gungnir.ExecResult{ExitCode: 137}, ctx.Err()
	case <-time.After(s.silence):
	}
	for _, l := range s.rest {
		_, _ = c.Stdout.Write([]byte(l + "\n"))
	}
	return gungnir.ExecResult{}, nil
}

func TestClaudeCodeObserveSignalsTools(t *testing.T) {
	d := newDriver(agent())
	cases := []struct {
		name, line string
		want       runner.Signal
	}{
		{"init", initLine, runner.Signal{}},
		{"text", assistantLine, runner.Signal{Tokens: 4}},
		{"tool use", toolUseLine, runner.Signal{Tokens: 4, ToolStart: true}},
		{"tool result", toolResultLine, runner.Signal{ToolEnd: true}},
		{"not json", "noise", runner.Signal{}},
		{"result", okResult, runner.Signal{}},
	}
	for _, c := range cases {
		if got := d.Observe([]byte(c.line)); got != c.want {
			t.Errorf("%s: Observe = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestClaudeCodeObserveReturnsTheChangeOfTheTally(t *testing.T) {
	d := newDriver(agent())
	var sum int64
	// One message repeated per content block counts once, at its largest figures: 10 then 10 then 25 sum to 25.
	for _, l := range []string{assistant("m1", 6, 4, 0, 0), assistant("m1", 6, 4, 0, 0), assistant("m1", 6, 19, 0, 0), assistant("m2", 1, 1, 0, 9)} {
		sum += d.Observe([]byte(l)).Tokens
	}
	if sum != 27 {
		t.Errorf("tokens summed = %d, want 27", sum)
	}
}

func TestTwoSessionsOfOneAgentShareNothing(t *testing.T) {
	a := agent()
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f := &fake{stdout: initLine + "\n" + assistantLine + "\n" + toolUseLine + "\n" + toolResultLine + "\n" + okResult + "\n"}
			tk := slowTask(t, f, time.Minute)
			tk.MaxTokens = 1000
			r, err := a.Run(context.Background(), tk)
			if err != nil || r.Usage.InTok != 3138 {
				t.Errorf("Run() = %+v, %v", r.Usage, err)
			}
		}()
	}
	wg.Wait()
}

// The streams are what Claude Code 2.1.284 printed against a stand-in provider, cut to the fields that say how the
// session went: a used-up five-hour quota pauses the run, and a busy server is tried again.
func TestARecordedLimitSaysHowTheSessionFailed(t *testing.T) {
	for name, want := range map[string]gungnir.FailureKind{
		"stream-session-limit.jsonl": gungnir.FailureQuota,
		"stream-busy-server.jsonl":   gungnir.FailureTransient,
	} {
		r, err := newDriver(&Agent{}).Finish(context.Background(), gungnir.Task{}, []byte(fixture(t, name)), 1, "")
		if err != nil || r.Status != gungnir.StatusFailed || r.Failure != want {
			t.Errorf("%s: Finish() = %+v, %v; want a failed result of kind %q", name, r, err, want)
		}
	}
}
