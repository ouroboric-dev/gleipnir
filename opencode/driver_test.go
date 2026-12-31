package opencode

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	runner "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gungnir"
)

// recordedLines are the first step_start, the first completed tool_use and the first step_finish of a recorded
// opencode transcript.
func recordedLines(t *testing.T) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, l := range strings.Split(fixture(t, "stream-compactions.jsonl"), "\n") {
		var e struct {
			Type string `json:"type"`
			Part struct {
				State struct {
					Status string `json:"status"`
				} `json:"state"`
			} `json:"part"`
		}
		if json.Unmarshal([]byte(l), &e) != nil || got[e.Type] != "" {
			continue
		}
		if e.Type == "tool_use" && e.Part.State.Status != "completed" {
			continue
		}
		got[e.Type] = l
	}
	for _, k := range []string{"step_start", "tool_use", "step_finish"} {
		if got[k] == "" {
			t.Fatalf("the recorded transcript has no %s line", k)
		}
	}
	return got
}

// opencode prints a tool call once, when it has ended: the silence guard never learns that a tool began, and it keeps
// counting the silence while a tool runs.
func TestObserveNeverSignalsAToolStart(t *testing.T) {
	lines := recordedLines(t)
	d := newDriver(newAgent(t, "standard"), gungnir.Task{})
	for _, k := range []string{"step_start", "tool_use", "step_finish"} {
		s := d.Observe([]byte(lines[k]))
		if s.ToolStart || s.ToolEnd || s.Turn {
			t.Errorf("%s: Observe = %+v, want no tool start, no tool end and no turn", k, s)
		}
	}
	if s := d.Observe([]byte(lines["step_finish"])); s.Tokens != stepTokens([]byte(lines["step_finish"])) || s.Tokens == 0 {
		t.Errorf("step_finish: Tokens = %d, want the step's own %d", s.Tokens, stepTokens([]byte(lines["step_finish"])))
	}
}

// The turn cap is the driver's own reading of the steps (see turnCap): a step at the cap that called a tool.
func TestObserveSaysTheTurnCapFromTheSteps(t *testing.T) {
	lines := recordedLines(t)
	d := newDriver(newAgent(t, "standard"), gungnir.Task{MaxTurns: 1})
	var capped []bool
	for _, k := range []string{"step_start", "tool_use", "step_finish"} {
		capped = append(capped, d.Observe([]byte(lines[k])).TurnCap)
	}
	if want := []bool{false, false, true}; !slices.Equal(capped, want) {
		t.Errorf("TurnCap = %v, want %v", capped, want)
	}
}

// paired is a sandbox whose session waits until the other run's version probe has run too, so the two sessions of
// one Agent overlap.
type paired struct {
	version, stream string
	probed          *sync.WaitGroup
}

func (p *paired) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if c.Argv[1] == "--version" {
		_, _ = c.Stdout.Write([]byte(p.version + "\n"))
		p.probed.Done()
		return gungnir.ExecResult{}, nil
	}
	done := make(chan struct{})
	go func() { p.probed.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		return gungnir.ExecResult{}, context.DeadlineExceeded
	case <-ctx.Done():
		return gungnir.ExecResult{}, ctx.Err()
	}
	_, _ = c.Stdout.Write([]byte(p.stream))
	return gungnir.ExecResult{}, nil
}

// Each Run has a driver of its own: two sessions of one Agent at once each get their own version and answer.
func TestTwoSessionsOfOneAgentAtOnceShareNothing(t *testing.T) {
	stream := fixture(t, "success.jsonl")
	a := newAgent(t, "standard")
	var probed sync.WaitGroup
	probed.Add(2)
	answers := []string{"first", "second"}
	boxes := []*paired{
		{version: "1.0.1", stream: strings.ReplaceAll(stream, "Hello from the fake.", answers[0]), probed: &probed},
		{version: "1.0.2", stream: strings.ReplaceAll(stream, "Hello from the fake.", answers[1]), probed: &probed},
	}
	results := make([]gungnir.Result, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, b := range boxes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tk := gungnir.Task{Gateway: madeUpGateway, Node: "review", Attempt: i + 1, Prompt: "Review it.", Sandbox: b, TranscriptDir: t.TempDir(), MaxTurns: 5}
			results[i], errs[i] = a.Run(context.Background(), tk)
		}()
	}
	wg.Wait()
	for i, b := range boxes {
		if errs[i] != nil {
			t.Fatalf("session %d: %v", i, errs[i])
		}
		if r := results[i]; r.CLIVersion != b.version || r.Output != answers[i] || r.Usage.Turns != 1 {
			t.Errorf("session %d: version %q, output %q, turns %d; want %q, %q, 1", i, r.CLIVersion, r.Output, r.Usage.Turns, b.version, answers[i])
		}
	}
}

var _ runner.Driver = (*driver)(nil)
var _ runner.Starter = (*driver)(nil)
