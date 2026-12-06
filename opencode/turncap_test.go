package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

// requests is how many requests the stand-in model of the observation (backlog B-228) got from opencode 1.18.32 in
// about a minute, on a session with steps: 2.
const requests = 751

// live is a tool that makes one request after another and prints each one's step, until its script ends or, as the
// sandbox kills a command, its context does.
type live struct {
	step    func(n int) []string // the lines of step n, from 1; nil ends the session
	asked   int                  // the requests made: the steps started
	endErr  error                // returned instead of the context's error when the command is killed
	onKill  func()               // runs as the command is killed
	files   map[string]string
	readCtx error // the context's error at the last read of a file
}

func (l *live) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if c.Argv[0] != "opencode" {
		l.readCtx = ctx.Err()
		body, ok := l.files[c.Argv[len(c.Argv)-1]]
		if !ok || ctx.Err() != nil {
			return gungnir.ExecResult{ExitCode: 1}, ctx.Err()
		}
		c.Stdout.Write([]byte(body))
		return gungnir.ExecResult{}, nil
	}
	if c.Argv[1] == "--version" {
		c.Stdout.Write([]byte("1.18.32\n"))
		return gungnir.ExecResult{}, nil
	}
	for n := 1; ; n++ {
		lines := l.step(n)
		if lines == nil {
			return gungnir.ExecResult{}, nil
		}
		for i, line := range lines {
			if ctx.Err() != nil {
				if l.onKill != nil {
					l.onKill()
				}
				if l.endErr != nil {
					return gungnir.ExecResult{}, l.endErr
				}
				return gungnir.ExecResult{}, ctx.Err()
			}
			if i == 0 {
				l.asked++
			}
			c.Stdout.Write([]byte(line + "\n"))
		}
	}
}

const stepStart = `{"type":"step_start","part":{"type":"step-start"}}`

func stepEnd(reason string) string {
	return fmt.Sprintf(`{"type":"step_finish","part":{"type":"step-finish","reason":%q,"tokens":{"input":100,"output":7,"reasoning":0,"cache":{"write":0,"read":0}},"cost":0.001}}`, reason)
}

const readCall = `{"type":"tool_use","part":{"type":"tool","tool":"read","callID":"c1","state":{"status":"error","input":{"filePath":"x"},"error":"File not found"}}}`

func toolStep(reason string) []string { return []string{stepStart, readCall, stepEnd(reason)} }

func textStep(text string) []string {
	return []string{stepStart, fmt.Sprintf(`{"type":"text","part":{"type":"text","text":%q}}`, text), stepEnd("stop")}
}

// stubborn is the observed session: every request is answered with a tool call, and opencode asks again.
func stubborn(reason string) func(int) []string {
	return func(n int) []string {
		if n > requests {
			return nil
		}
		return toolStep(reason)
	}
}

// script plays the steps given, then ends.
func script(steps ...[]string) func(int) []string {
	return func(n int) []string {
		if n > len(steps) {
			return nil
		}
		return steps[n-1]
	}
}

func runLive(t *testing.T, ctx context.Context, l *live, mod func(*gungnir.Task)) (gungnir.Result, error) {
	t.Helper()
	tk := gungnir.Task{Node: "review", Attempt: 1, Prompt: "Review it.", Model: "openrouter/openai/gpt-4o-mini", Output: "ygg.review/v1",
		ReadOnly: true, MaxTurns: 2, Sandbox: l, TranscriptDir: t.TempDir()}
	if mod != nil {
		mod(&tk)
	}
	return newAgent(t, "standard", nil).Run(ctx, tk)
}

// Backlog B-228: opencode's steps setting does not turn the tools off, so a model that goes on calling them goes on
// being asked. The adapter ends the session at the step that reached the cap and still called a tool; the request
// opencode may already have in flight then is the one extra step.
func TestASessionThatCallsToolsPastItsTurnCapIsEnded(t *testing.T) {
	for _, c := range []struct {
		name string
		step func(int) []string
	}{
		{"the steps end to call a tool", stubborn("tool-calls")},
		// opencode goes on after any step that held a tool call, whatever finish reason the provider gave.
		{"the steps hold a tool call and say stop", stubborn("stop")},
		// opencode also goes on after a step whose finish reason it does not know, with or without a tool call.
		{"the steps end with no known reason", func(n int) []string {
			if n > requests {
				return nil
			}
			return []string{stepStart, stepEnd("unknown")}
		}},
	} {
		l := &live{step: c.step}
		r, err := runLive(t, context.Background(), l, nil)
		if err != nil {
			t.Errorf("%s: Run() = %v, want a failed result", c.name, err)
			continue
		}
		if l.asked != 2 {
			t.Errorf("%s: the tool made %d requests against a cap of 2, want it ended at the 2nd step", c.name, l.asked)
		}
		want := "the session reached its turn cap (2 turns) without handing back its output"
		if r.Status != gungnir.StatusFailed || r.Failure != gungnir.FailureTurnLimit || r.Summary != want || r.Submitted != nil {
			t.Errorf("%s: Result = %+v, want failed, turn-limit, summary %q", c.name, r, want)
		}
		if r.Usage.Turns != 2 || r.Usage.InTok != 200 || r.Usage.OutTok != 14 || r.Provider != "openrouter" || r.TranscriptPath == "" {
			t.Errorf("%s: Result = %+v, want the usage of the 2 steps, the provider and the transcript", c.name, r)
		}
	}
}

// A session without a contract is reported as a session at its cap always was: ok.
func TestAStubbornSessionWithoutAContractIsEndedAndReportedAsAtItsCap(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		l := &live{step: stubborn("tool-calls")}
		r, err := runLive(t, context.Background(), l, func(tk *gungnir.Task) { tk.Output, tk.ReadOnly = "", readOnly })
		if err != nil || r.Status != gungnir.StatusOK || r.Failure != "" || r.Usage.Turns != 2 || l.asked != 2 {
			t.Errorf("read-only %v: Run() = %+v, %v after %d requests; want ok after 2", readOnly, r, err, l.asked)
		}
	}
}

// What opencode itself prints at and after the cap is left alone: a closing answer, and a compaction of the context,
// which is a step of its own and is followed by one more (proof run 1 had 21 and 22 steps at a cap of 20). None of
// those calls a tool.
func TestTheClosingStepAndACompactionAreNotCut(t *testing.T) {
	for name, s := range map[string][][]string{
		"under the cap":                  {textStep("done")},
		"the closing step":               {toolStep("tool-calls"), textStep("done")},
		"a compaction, then the closing": {toolStep("tool-calls"), textStep("summary"), textStep("done")},
		"a closing, a compaction, again": {toolStep("tool-calls"), textStep("done"), textStep("summary"), textStep("done")},
	} {
		l := &live{step: script(s...)}
		r, err := runLive(t, context.Background(), l, func(tk *gungnir.Task) { tk.Output = "" })
		if err != nil || r.Status != gungnir.StatusOK || l.asked != len(s) || r.Usage.Turns != int64(len(s)) || r.Output != "done" {
			t.Errorf("%s: Run() = %+v, %v after %d requests; want the whole session of %d", name, r, err, l.asked, len(s))
		}
	}
}

// A session that goes on printing steps without a tool call, such as a context compacted over and over, gets the
// closing step and the compaction step past its cap, and no more: the next step to start ends it.
func TestStepsWithoutToolsCannotRunOnPastTheCap(t *testing.T) {
	l := &live{step: func(n int) []string {
		if n > requests {
			return nil
		}
		return textStep("again")
	}}
	r, err := runLive(t, context.Background(), l, nil)
	if err != nil || r.Failure != gungnir.FailureTurnLimit {
		t.Fatalf("Run() = %+v, %v; want a turn limit", r, err)
	}
	// Steps 1 to 4 finish (the cap of 2, a compaction and the step after it); the 5th ends the session as it starts.
	if l.asked != 5 || r.Usage.Turns != 4 {
		t.Errorf("%d requests, %d finished steps; want 5 and 4", l.asked, r.Usage.Turns)
	}
}

func TestASessionWithoutACapIsNotEndedByTheAdapter(t *testing.T) {
	l := &live{step: stubborn("tool-calls")}
	r, err := runLive(t, context.Background(), l, func(tk *gungnir.Task) { tk.MaxTurns = 0 })
	if err != nil || r.Status != gungnir.StatusOK || l.asked != requests {
		t.Errorf("Run() = %+v, %v after %d requests; want all %d", r, err, l.asked, requests)
	}
}

// A model can ignore the notice at the cap and submit. The session is ended there all the same, and the accepted
// submit counts, also one that names a draft, which is read from the sandbox after the session has been ended.
func TestAValidSubmitAtTheCapSurvivesTheEnd(t *testing.T) {
	const draft = `{"schema":"ygg.review/v1","findings":[]}`
	submitted := `{"type":"tool_use","part":{"type":"tool","tool":"ygg_submit","callID":"s1","state":{"status":"completed","input":{"file":"out/review.json"},"output":"accepted: the document is a valid ygg.review/v1"}}}`
	l := &live{files: map[string]string{"out/review.json": draft}, step: func(n int) []string {
		if n == 2 {
			return []string{stepStart, submitted, stepEnd("tool-calls")}
		}
		return stubborn("tool-calls")(n)
	}}
	r, err := runLive(t, context.Background(), l, nil)
	if err != nil || r.Status != gungnir.StatusOK || r.Failure != "" || len(r.Submitted) == 0 {
		t.Fatalf("Run() = %+v, %v; want ok with the submitted document", r, err)
	}
	if l.asked != 2 || l.readCtx != nil {
		t.Errorf("%d requests, the draft read under a context with error %v; want 2 and a live context", l.asked, l.readCtx)
	}
}

// Only the end the adapter asked for is read as the cap. A command that then fails for another reason, and a session
// the operator or the timeout ended at the same moment, stay what they were.
func TestAnotherFailureAtTheCapIsNotReadAsTheCap(t *testing.T) {
	l := &live{step: stubborn("tool-calls"), endErr: errors.New("podman is gone")}
	// stubborn is stopped by the adapter at its 2nd step; the sandbox then reports its own trouble.
	_, err := runLive(t, context.Background(), l, nil)
	if gungnir.FailureOf(err) != gungnir.FailureInfra || !strings.Contains(fmt.Sprint(err), "podman is gone") {
		t.Errorf("a sandbox failure: Run() = %v, want an infrastructure failure", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l = &live{step: stubborn("tool-calls"), onKill: cancel}
	_, err = runLive(t, ctx, l, nil)
	if gungnir.FailureOf(err) != gungnir.FailureAgent || l.asked != 2 {
		t.Errorf("an ended context: Run() = %v after %d requests, want an agent failure after 2", err, l.asked)
	}
}

// The token limit is the stronger end: a step that passes both is reported as over its tokens.
func TestTheTokenLimitWinsOverTheTurnCap(t *testing.T) {
	l := &live{step: stubborn("tool-calls")}
	_, err := runLive(t, context.Background(), l, func(tk *gungnir.Task) { tk.MaxTokens = 200 })
	if gungnir.FailureOf(err) != gungnir.FailureTokenLimit || l.asked != 2 {
		t.Errorf("Run() = %v after %d requests, want a token limit at the 2nd step", err, l.asked)
	}
}

// opencode prints nothing of a subagent's session: neither its steps nor its tokens reach the adapter, and against a
// stand-in model that calls tools without end it made 137 requests at steps: 2 (backlog B-228). So a session with a
// cap on its turns or its tokens may not start one. A read-only session never may.
func TestACappedSessionMayNotStartASubagent(t *testing.T) {
	for _, c := range []struct {
		name          string
		readOnly      bool
		turns, tokens int
		denied        bool
	}{
		{"turn cap", false, 2, 0, true},
		{"token cap", false, 0, 1000, true},
		{"read-only", true, 0, 0, true},
		{"read-only with caps", true, 2, 1000, true},
		{"no cap", false, 0, 0, false},
	} {
		conf, err := newAgent(t, "standard", nil).ConfigJSON(gungnir.Task{ReadOnly: c.readOnly, MaxTurns: c.turns, MaxTokens: c.tokens})
		if err != nil {
			t.Fatal(err)
		}
		var got struct{ Permission map[string]string }
		if err := json.Unmarshal([]byte(conf), &got); err != nil {
			t.Fatal(err)
		}
		if (got.Permission["task"] == "deny") != c.denied {
			t.Errorf("%s: permission = %v, want task denied: %v", c.name, got.Permission, c.denied)
		}
		// Nothing else changes for a session that may write.
		if !c.readOnly && c.denied && len(got.Permission) != 1 {
			t.Errorf("%s: permission = %v, want task alone", c.name, got.Permission)
		}
		if c.readOnly && len(got.Permission) != 6 {
			t.Errorf("%s: permission = %v, want the six denials of a read-only session", c.name, got.Permission)
		}
	}
}
