package opencode

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
)

// silent is a tool that prints the lines given, each after its pause, then waits for its end: a stand-in model server
// that goes silent leaves opencode so, printing nothing until the node's timeout (UI-D11, the failed dry run of the
// design stage). It ends by itself after hold, or as the sandbox kills the command.
type silent struct {
	lines []string
	pause time.Duration
	hold  time.Duration
}

func (s *silent) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if c.Argv[1] == "--version" {
		c.Stdout.Write([]byte("1.18.32\n"))
		return gungnir.ExecResult{}, nil
	}
	for _, l := range s.lines {
		time.Sleep(s.pause)
		c.Stdout.Write([]byte(l + "\n"))
	}
	select {
	case <-ctx.Done():
		return gungnir.ExecResult{ExitCode: 137}, ctx.Err()
	case <-time.After(s.hold):
		return gungnir.ExecResult{}, nil
	}
}

// agentWith calls New itself: its times are shorter than a config may ask for, so Spec.Make has no way to give them.
func agentWith(t *testing.T, inactivity *time.Duration) *Agent {
	t.Helper()
	a, err := New(gpt, Config{Privacy: "standard", Inactivity: inactivity})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func dur(d time.Duration) *time.Duration { return &d }

func runSilent(t *testing.T, a *Agent, s *silent, timeout time.Duration) (gungnir.Result, error) {
	t.Helper()
	tk := gungnir.Task{Node: "design", Attempt: 1, Prompt: "Design it.", Model: gpt.Model, Gateway: madeUpGateway,
		Sandbox: s, TranscriptDir: t.TempDir(), Timeout: timeout}
	return a.Run(context.Background(), tk)
}

func TestASessionThatGoesSilentIsEndedAndFailsTheAttempt(t *testing.T) {
	s := &silent{lines: []string{stepStart}, hold: 10 * time.Second}
	start := time.Now()
	_, err := runSilent(t, agentWith(t, dur(150*time.Millisecond)), s, time.Minute)
	if err == nil {
		t.Fatal("a silent session was reported as done")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the session ran %v: the guard did not end it", took)
	}
	if !strings.Contains(err.Error(), "no output for 150ms") {
		t.Errorf("the error does not say how long the session was silent: %v", err)
	}
	if k := gungnir.FailureOf(err); k != gungnir.FailureAgent {
		t.Errorf("failure kind %q, want %q: the caller counts it as a failed attempt", k, gungnir.FailureAgent)
	}
	var se *gungnir.SessionError
	if !errors.As(err, &se) {
		t.Errorf("the error is not a SessionError: %v", err)
	}
}

func TestASessionThatNeverPrintsIsEndedToo(t *testing.T) {
	_, err := runSilent(t, agentWith(t, dur(100*time.Millisecond)), &silent{hold: 10 * time.Second}, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "no output for") {
		t.Fatalf("err = %v, want one that says no output", err)
	}
}

func TestEachEventRestartsTheInactivityTime(t *testing.T) {
	// Six events 80ms apart run 480ms, well over the 250ms limit, yet no gap does.
	s := &silent{lines: toolStep("tool-calls"), pause: 80 * time.Millisecond}
	s.lines = append(s.lines, toolStep("tool-calls")...)
	s.hold = 0
	if _, err := runSilent(t, agentWith(t, dur(250*time.Millisecond)), s, time.Minute); err != nil &&
		strings.Contains(err.Error(), "no output for") {
		t.Fatalf("a session that printed all along was ended: %v", err)
	}
}

func TestZeroInactivityDisablesTheGuard(t *testing.T) {
	s := &silent{lines: []string{stepStart}, hold: 400 * time.Millisecond}
	_, err := runSilent(t, agentWith(t, dur(0)), s, time.Minute)
	if err != nil && strings.Contains(err.Error(), "no output for") {
		t.Fatalf("the guard ran with 0: %v", err)
	}
}

func TestInactivityDefaultsToFiveMinutes(t *testing.T) {
	if got := agentWith(t, nil).inactivity(); got != 5*time.Minute {
		t.Errorf("default = %v, want 5m", got)
	}
	if got := agentWith(t, dur(0)).inactivity(); got != 0 {
		t.Errorf("explicit 0 = %v, want 0", got)
	}
}

func TestANegativeInactivityIsRefused(t *testing.T) {
	_, err := New(gpt, Config{Privacy: "standard", Inactivity: dur(-time.Second)})
	if err == nil {
		t.Fatal("a negative inactivity time was accepted")
	}
}

func TestTheInactivityOfTheSettingsReachesTheSession(t *testing.T) {
	a, err := Spec().Make(agent.Settings{Inactivity: "90s"}, gpt, agent.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if got := a.(*Agent).inactivity(); got != 90*time.Second {
		t.Errorf("inactivity = %v, want 90s", got)
	}
}
