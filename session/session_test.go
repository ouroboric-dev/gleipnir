package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

// fakeClock is a clock that moves only when a test says so. Its timers fire inside Advance, on the goroutine that
// calls it, in the order of their times, so no test sleeps for a limit.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Duration
	timers []*fakeTimer
}

type fakeTimer struct {
	c    *fakeClock
	at   time.Duration
	f    func()
	done bool
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now + d, f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.done
	t.done = true
	return was
}

// Advance moves the clock by d and fires each timer that falls due on the way, without its lock held.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	end := c.now + d
	for {
		var next *fakeTimer
		for _, t := range c.timers {
			if !t.done && t.at <= end && (next == nil || t.at < next.at) {
				next = t
			}
		}
		if next == nil {
			break
		}
		next.done, c.now = true, next.at
		c.mu.Unlock()
		next.f()
		c.mu.Lock()
	}
	c.now = end
	c.mu.Unlock()
}

// step is one thing the fake session does: write to standard output or standard error, move the clock, or anything
// else, such as a check of its context.
type step struct {
	out     string
	err     string
	advance time.Duration
	do      func(ctx context.Context)
}

// fakeRunner is a sandbox that plays a script. Once its context ends it stops, as the sandbox kills the command, unless
// deaf: then it plays on, as a tool whose output is still in the pipe. A set fail is returned whatever happened. With
// selfExit it ends by itself, with no error, even when its context ended: a command that finished as it was stopped.
type fakeRunner struct {
	clock *fakeClock
	steps []step
	exit  int
	fail  error
	deaf  bool
	// selfExit: the command ends by itself, with its exit code and no error, whatever its context
	selfExit bool

	calls int
	got   gungnir.Cmd
	ctx   context.Context
}

func (r *fakeRunner) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	r.calls++
	r.got, r.ctx = c, ctx
	for _, s := range r.steps {
		if ctx.Err() != nil && !r.deaf {
			break
		}
		if s.out != "" {
			if _, err := c.Stdout.Write([]byte(s.out)); err != nil {
				return gungnir.ExecResult{}, err
			}
		}
		if s.err != "" {
			if _, err := c.Stderr.Write([]byte(s.err)); err != nil {
				return gungnir.ExecResult{}, err
			}
		}
		if s.advance > 0 {
			r.clock.Advance(s.advance)
		}
		if s.do != nil {
			s.do(ctx)
		}
	}
	if r.fail != nil {
		return gungnir.ExecResult{ExitCode: r.exit}, r.fail
	}
	if r.selfExit {
		return gungnir.ExecResult{ExitCode: r.exit}, nil
	}
	if ctx.Err() != nil {
		return gungnir.ExecResult{ExitCode: 137}, ctx.Err()
	}
	return gungnir.ExecResult{ExitCode: r.exit}, nil
}

// fakeDriver reads lines of words: "tok=N" adds N tokens, "turn" ends a turn, "start" and "end" begin and end a tool
// call, "cap" says the session is at its turn cap. Anything else means nothing.
type fakeDriver struct {
	cmd    Command
	cmdErr error
	result gungnir.Result
	err    error

	observed   []string
	usageCalls int
	finished   bool
	finishCtx  context.Context
	finishLive bool // finishCtx was live when Finish was called
	finishExit int
	finishErr  string
	finishOut  []byte
}

func (d *fakeDriver) Command(gungnir.Task) (Command, error) {
	if d.cmdErr != nil {
		return Command{}, d.cmdErr
	}
	if d.cmd.Argv == nil {
		return Command{Argv: []string{"fake", "run"}}, nil
	}
	return d.cmd, nil
}

func (d *fakeDriver) Observe(line []byte) Signal {
	d.observed = append(d.observed, string(line))
	var s Signal
	for _, w := range strings.Fields(string(line)) {
		switch {
		case strings.HasPrefix(w, "tok="):
			n, _ := strconv.ParseInt(w[4:], 10, 64)
			s.Tokens += n
		case w == "turn":
			s.Turn = true
		case w == "start":
			s.ToolStart = true
		case w == "end":
			s.ToolEnd = true
		case w == "cap":
			s.TurnCap = true
		}
	}
	return s
}

// usageOf is the fake's usage of a stream: its tokens are input tokens, and its turns are counted, a partial last
// line included.
func usageOf(stream []byte) gungnir.Usage {
	var u gungnir.Usage
	for _, w := range strings.Fields(string(stream)) {
		switch {
		case strings.HasPrefix(w, "tok="):
			n, _ := strconv.ParseInt(w[4:], 10, 64)
			u.InTok += n
		case w == "turn":
			u.Turns++
		}
	}
	return u
}

func (d *fakeDriver) Usage(stream []byte) gungnir.Usage {
	d.usageCalls++
	return usageOf(stream)
}

func (d *fakeDriver) Finish(ctx context.Context, _ gungnir.Task, stream []byte, exit int, stderr string) (gungnir.Result, error) {
	d.finished, d.finishCtx, d.finishExit, d.finishErr = true, ctx, exit, stderr
	d.finishLive = ctx.Err() == nil
	d.finishOut = append([]byte(nil), stream...)
	if d.err != nil {
		return gungnir.Result{}, d.err
	}
	r := d.result
	if r.Status == "" {
		r = gungnir.Result{Status: gungnir.StatusOK, Summary: "done", Usage: usageOf(stream), Provider: "fake-provider", CLIVersion: "1.0"}
	}
	return r, nil
}

// halts counts the stops of a session by their reason.
type halts struct {
	mu sync.Mutex
	n  map[string]int
}

func (h *halts) add(why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.n == nil {
		h.n = map[string]int{}
	}
	h.n[why]++
}

func (h *halts) count(why string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n[why]
}

// fixture is one session of the fake driver in the fake sandbox.
type fixture struct {
	clock  *fakeClock
	runner *fakeRunner
	driver *fakeDriver
	halts  *halts
	task   gungnir.Task
	opts   Options
}

func newFixture(t *testing.T, steps ...step) *fixture {
	t.Helper()
	f := &fixture{clock: &fakeClock{}, driver: &fakeDriver{}, halts: &halts{}}
	f.runner = &fakeRunner{clock: f.clock, steps: steps}
	f.task = gungnir.Task{Node: "build", Attempt: 1, Prompt: "Build it.", Sandbox: f.runner, TranscriptDir: t.TempDir()}
	f.opts = Options{Name: "fake", Inactivity: 5 * time.Minute, MaxStream: 1 << 20}
	return f
}

func (f *fixture) run(ctx context.Context, d Driver) (gungnir.Result, error) {
	return run(ctx, f.task, d, f.opts, hooks{after: f.clock.AfterFunc, halted: f.halts.add})
}

func (f *fixture) runDefault() (gungnir.Result, error) { return f.run(context.Background(), f.driver) }

// sessionError is err as a *gungnir.SessionError, or a test failure.
func sessionError(t *testing.T, err error) *gungnir.SessionError {
	t.Helper()
	var se *gungnir.SessionError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want a *gungnir.SessionError", err, err)
	}
	return se
}

// sameError says err is want as it is: want itself, not wrapped in more text.
func sameError(err, want error) bool {
	return errors.Is(err, want) && err.Error() == want.Error()
}

// live is a step that records whether the session's context is still live.
func live(at *bool) step { return step{do: func(ctx context.Context) { *at = ctx.Err() == nil }} }

const idleText = "fake: no output for 5m0s: the session was ended as stalled"

func TestGuardFiresAfterLimit(t *testing.T) {
	var before, after bool
	f := newFixture(t, step{out: "hello\n"}, step{advance: 5*time.Minute - time.Nanosecond}, live(&before),
		step{advance: time.Nanosecond}, live(&after))
	f.runner.deaf = true
	_, err := f.runDefault()
	if !before {
		t.Error("the guard fired before the limit")
	}
	if after {
		t.Error("the guard did not end the session at the limit")
	}
	se := sessionError(t, err)
	if se.Kind != gungnir.FailureAgent || se.Error() != idleText {
		t.Errorf("got %q (%s), want %q (%s)", se.Error(), se.Kind, idleText, gungnir.FailureAgent)
	}
	if se.Usage != usageOf([]byte("hello\n")) {
		t.Errorf("usage %+v, want the driver's usage of the stream", se.Usage)
	}
	if f.driver.finished {
		t.Error("Finish was called on an idle session")
	}
	if n := f.halts.count("idle"); n != 1 {
		t.Errorf("idle stops = %d, want 1", n)
	}
}

func TestASessionThatNeverPrintsIsEnded(t *testing.T) {
	f := newFixture(t, step{advance: 5 * time.Minute})
	_, err := f.runDefault()
	if se := sessionError(t, err); se.Error() != idleText {
		t.Errorf("err = %q, want %q", se.Error(), idleText)
	}
}

func TestAnOutputLineResetsTheGuard(t *testing.T) {
	f := newFixture(t, step{out: "a\n"}, step{advance: 4 * time.Minute}, step{out: "b\n"}, step{advance: 4 * time.Minute},
		step{out: "c\n"}, step{advance: 4 * time.Minute})
	if _, err := f.runDefault(); err != nil {
		t.Fatalf("a session that printed every 4 minutes was ended: %v", err)
	}
	if f.halts.count("idle") != 0 {
		t.Error("the guard fired")
	}
}

func TestAWriteWithoutANewlineResetsTheGuard(t *testing.T) {
	// Today's guard restarts on every write to standard output, not on each whole line.
	f := newFixture(t, step{out: "a long li"}, step{advance: 4 * time.Minute}, step{out: "ne in two writes"},
		step{advance: 4 * time.Minute}, step{out: "\n"})
	if _, err := f.runDefault(); err != nil {
		t.Fatalf("a session whose line came in two writes was ended: %v", err)
	}
}

func TestZeroInactivityTurnsTheGuardOff(t *testing.T) {
	f := newFixture(t, step{out: "a\n"}, step{advance: 24 * time.Hour})
	f.opts.Inactivity = 0
	if _, err := f.runDefault(); err != nil {
		t.Fatalf("the guard ran with 0: %v", err)
	}
}

func TestAToolInFlightHoldsTheGuard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"one tool", []step{{out: "start\n"}, {advance: 30 * time.Minute}, {out: "end\n"}, {advance: 4 * time.Minute}}},
		{"output while the tool runs", []step{{out: "start\n"}, {advance: 3 * time.Minute}, {out: "progress\n"},
			{advance: 30 * time.Minute}, {out: "end\n"}}},
		{"two tools, one ends", []step{{out: "start\n"}, {out: "start\n"}, {out: "end\n"}, {advance: 30 * time.Minute},
			{out: "end\n"}}},
		{"a start and an end on one line", []step{{out: "start end\n"}, {advance: 4 * time.Minute}, {out: "x\n"}}},
		{"an end with no start does not go below zero", []step{{out: "end\n"}, {out: "end\n"}, {out: "start\n"},
			{advance: 30 * time.Minute}, {out: "end\n"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.steps...)
			if _, err := f.runDefault(); err != nil {
				t.Fatalf("a session with a tool in flight was ended: %v", err)
			}
		})
	}
}

func TestTheGuardRestartsFromTheFullLimitWhenTheToolEnds(t *testing.T) {
	var before, after bool
	f := newFixture(t, step{out: "hello\n"}, step{advance: 4 * time.Minute}, step{out: "start\n"},
		step{advance: 10 * time.Minute}, step{out: "end\n"}, step{advance: 5*time.Minute - time.Nanosecond}, live(&before),
		step{advance: time.Nanosecond}, live(&after))
	_, err := f.runDefault()
	if !before {
		t.Error("the guard fired before the full limit after the tool ended")
	}
	if after {
		t.Error("the guard did not fire a full limit after the tool ended")
	}
	if se := sessionError(t, err); se.Error() != idleText {
		t.Errorf("err = %q, want %q", se.Error(), idleText)
	}
}

func TestTheGuardIsHeldOnlyWhileTheLastToolRuns(t *testing.T) {
	// Two tools in flight: the end of the first holds the guard still; the end of the second starts it again.
	var held, fired bool
	f := newFixture(t, step{out: "start\n"}, step{out: "start\n"}, step{out: "end\n"}, step{advance: time.Hour},
		live(&held), step{out: "end\n"}, step{advance: 5 * time.Minute}, live(&fired))
	_, err := f.runDefault()
	if !held {
		t.Error("the guard fired while a tool was still in flight")
	}
	if fired {
		t.Error("the guard did not fire a full limit after the last tool ended")
	}
	if se := sessionError(t, err); se.Error() != idleText {
		t.Errorf("err = %q, want %q", se.Error(), idleText)
	}
}

// guardOn is a guard on a fake clock that counts its stops.
func guardOn(limit time.Duration) (*guard, *fakeClock, *int) {
	c, stops := &fakeClock{}, new(int)
	return newGuardWith(limit, func() { *stops++ }, c.AfterFunc), c, stops
}

func TestTheGuardAlone(t *testing.T) {
	const limit = time.Minute
	for _, tc := range []struct {
		name  string
		steps func(g *guard, c *fakeClock)
		stops int
	}{
		{"fires once at the limit", func(g *guard, c *fakeClock) { c.Advance(limit); c.Advance(10 * limit) }, 1},
		{"not before it", func(g *guard, c *fakeClock) { c.Advance(limit - 1) }, 0},
		{"Line restarts it", func(g *guard, c *fakeClock) { c.Advance(limit - 1); g.Line(); c.Advance(limit - 1) }, 0},
		{"a tool holds it", func(g *guard, c *fakeClock) { g.ToolStart(); c.Advance(10 * limit) }, 0},
		{"Line does not end the hold", func(g *guard, c *fakeClock) { g.ToolStart(); g.Line(); c.Advance(10 * limit) }, 0},
		{"ToolEnd restarts it from the full limit", func(g *guard, c *fakeClock) {
			c.Advance(limit - 1)
			g.ToolStart()
			c.Advance(limit)
			g.ToolEnd()
			c.Advance(limit - 1)
		}, 0},
		{"and it fires a full limit after the end", func(g *guard, c *fakeClock) {
			g.ToolStart()
			c.Advance(limit)
			g.ToolEnd()
			c.Advance(limit)
		}, 1},
		{"an end with nothing in flight does not go below zero", func(g *guard, c *fakeClock) {
			g.ToolEnd()
			g.ToolEnd()
			g.ToolStart()
			g.ToolEnd()
			c.Advance(limit)
		}, 1},
		{"Stop ends it", func(g *guard, c *fakeClock) { g.Stop(); g.Line(); g.ToolStart(); g.ToolEnd(); c.Advance(10 * limit) }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, c, stops := guardOn(limit)
			tc.steps(g, c)
			if *stops != tc.stops {
				t.Errorf("stops = %d, want %d", *stops, tc.stops)
			}
			if g.Idle() != (tc.stops > 0) {
				t.Errorf("Idle() = %v after %d stops", g.Idle(), *stops)
			}
		})
	}
	t.Run("a timer already firing when the time restarts does nothing", func(t *testing.T) {
		// A real timer's function may already be running when Line stops it: Stop then returns false, and the
		// function goes on. The guard must not count that stale fire.
		g, c, stops := guardOn(limit)
		c.mu.Lock()
		stale := c.timers[0].f
		c.mu.Unlock()
		g.Line()
		stale()
		if *stops != 0 || g.Idle() {
			t.Error("a stale fire stopped the session")
		}
		c.Advance(limit)
		if *stops != 1 {
			t.Errorf("stops = %d, want 1 from the current timer", *stops)
		}
	})
	t.Run("a limit of 0 is no guard", func(t *testing.T) {
		g, c, stops := guardOn(0)
		g.Line()
		g.ToolStart()
		g.ToolEnd()
		c.Advance(time.Hour)
		if *stops != 0 || g.Idle() {
			t.Error("a guard of limit 0 fired")
		}
		g.Stop()
	})
}

func TestTokenCapStopsOnce(t *testing.T) {
	var atLimit, over bool
	f := newFixture(t, step{out: "tok=6\n"}, step{out: "tok=4\n"}, live(&atLimit), step{out: "tok=2\n"}, live(&over),
		step{out: "tok=5\n"}, step{out: "tok=5\n"})
	f.runner.deaf = true
	f.task.MaxTokens = 10
	_, err := f.runDefault()
	if !atLimit {
		t.Error("the session was stopped at its limit, not over it")
	}
	if over {
		t.Error("the session was not stopped over its limit")
	}
	if n := f.halts.count("token cap"); n != 1 {
		t.Errorf("token-cap stops = %d, want 1", n)
	}
	se := sessionError(t, err)
	want := "fake: the session used 22 tokens (input plus output, not cache reads), over its limit of 10"
	if se.Kind != gungnir.FailureTokenLimit || se.Error() != want {
		t.Errorf("got %q (%s), want %q (%s)", se.Error(), se.Kind, want, gungnir.FailureTokenLimit)
	}
	if se.Usage.InTok != 22 {
		t.Errorf("usage %+v, want the driver's usage of the whole stream", se.Usage)
	}
	if f.driver.finished {
		t.Error("Finish was called on a session over its token cap")
	}
}

func TestNoTokenCapWithoutMaxTokens(t *testing.T) {
	f := newFixture(t, step{out: "tok=1000000\n"})
	if _, err := f.runDefault(); err != nil {
		t.Fatalf("a session with no token limit was stopped: %v", err)
	}
}

func TestTurnCapStopsOnce(t *testing.T) {
	t.Run("counted turns", func(t *testing.T) {
		var atCap, past bool
		f := newFixture(t, step{out: "turn\n"}, step{out: "turn\n"}, live(&atCap), step{out: "turn\n"}, live(&past),
			step{out: "turn\n"})
		f.runner.deaf = true
		f.task.MaxTurns = 2
		r, err := f.runDefault()
		if err != nil {
			t.Fatalf("a session at its turn cap is read as one that ended there, got %v", err)
		}
		if !atCap || past {
			t.Errorf("live at the cap=%v, live past it=%v: want stopped only when the count passes the cap", atCap, past)
		}
		if n := f.halts.count("turn cap"); n != 1 {
			t.Errorf("turn-cap stops = %d, want 1", n)
		}
		if !f.driver.finished || f.driver.finishExit != 0 {
			t.Errorf("Finish called=%v with exit %d, want called with exit 0", f.driver.finished, f.driver.finishExit)
		}
		if r.Status != gungnir.StatusOK {
			t.Errorf("status %q, want the driver's result", r.Status)
		}
	})
	t.Run("the driver says the cap", func(t *testing.T) {
		f := newFixture(t, step{out: "cap\n"}, step{out: "cap\n"})
		f.runner.deaf = true
		if _, err := f.runDefault(); err != nil {
			t.Fatal(err)
		}
		if n := f.halts.count("turn cap"); n != 1 {
			t.Errorf("turn-cap stops = %d, want 1", n)
		}
	})
	t.Run("no cap without MaxTurns", func(t *testing.T) {
		f := newFixture(t, step{out: "turn\nturn\nturn\n"})
		if _, err := f.runDefault(); err != nil || f.halts.count("turn cap") != 0 {
			t.Fatalf("err=%v stops=%d, want no stop", err, f.halts.count("turn cap"))
		}
	})
}

func TestFailureOrder(t *testing.T) {
	finishErr := &gungnir.SessionError{Kind: gungnir.FailureQuota, Err: errors.New("fake: the quota is used up")}
	engine := errors.New("the engine went away")
	big := strings.Repeat("x", 1<<20) + "\n"
	for _, tc := range []struct {
		name   string
		steps  []step
		setup  func(f *fixture)
		parent bool // the parent context ends during the session
		kind   gungnir.FailureKind
		text   string
		ok     bool   // the driver's result comes back
		halted string // a stop the session must have had once
	}{
		{name: "token cap", steps: []step{{out: "tok=11\n"}},
			kind: gungnir.FailureTokenLimit, text: "fake: the session used 11 tokens (input plus output, not cache reads), over its limit of 10"},
		{name: "token cap and turn cap on one line", steps: []step{{out: "tok=11 cap\n"}},
			kind: gungnir.FailureTokenLimit, text: "fake: the session used 11 tokens (input plus output, not cache reads), over its limit of 10"},
		{name: "token cap before idle", steps: []step{{out: "tok=11\n"}, {advance: time.Hour}},
			setup: func(f *fixture) { f.runner.deaf = true },
			kind:  gungnir.FailureTokenLimit, text: "fake: the session used 11 tokens (input plus output, not cache reads), over its limit of 10"},
		{name: "token cap with the parent done", steps: []step{{out: "tok=11\n"}}, parent: true,
			setup: func(f *fixture) { f.runner.deaf = true },
			kind:  gungnir.FailureTokenLimit, text: "fake: the session used 11 tokens (input plus output, not cache reads), over its limit of 10"},
		{name: "idle", steps: []step{{advance: 5 * time.Minute}},
			kind: gungnir.FailureAgent, text: idleText},
		{name: "idle before the turn cap", steps: []step{{out: "cap\n"}, {advance: 5 * time.Minute}},
			setup: func(f *fixture) { f.runner.deaf = true },
			kind:  gungnir.FailureAgent, text: idleText},
		{name: "idle with the parent done", steps: []step{{advance: 5 * time.Minute}}, parent: true,
			setup: func(f *fixture) { f.runner.deaf = true },
			kind:  gungnir.FailureAgent, text: "fake: context canceled"},
		{name: "turn cap", steps: []step{{out: "cap\n"}}, ok: true},
		{name: "turn cap on the last line, then the command exits by itself", steps: []step{{out: "a\n"}, {out: "cap\n"}},
			setup: func(f *fixture) { f.runner.selfExit = true }, ok: true, halted: "turn cap"},
		{name: "turn cap with the parent done", steps: []step{{out: "cap\n"}}, parent: true,
			kind: gungnir.FailureAgent, text: "fake: context canceled"},
		{name: "turn cap with another sandbox error", steps: []step{{out: "cap\n"}},
			setup: func(f *fixture) { f.runner.fail = engine },
			kind:  gungnir.FailureInfra, text: "fake: the engine went away"},
		{name: "sandbox error", setup: func(f *fixture) { f.runner.fail = engine },
			kind: gungnir.FailureInfra, text: "fake: the engine went away"},
		{name: "sandbox error with the parent done", parent: true, setup: func(f *fixture) { f.runner.fail = engine },
			kind: gungnir.FailureAgent, text: "fake: the engine went away"},
		{name: "sandbox error before truncated output", steps: []step{{out: big}},
			setup: func(f *fixture) { f.runner.fail = engine },
			kind:  gungnir.FailureInfra, text: "fake: the engine went away"},
		{name: "truncated output", steps: []step{{out: big}},
			kind: gungnir.FailureAgent, text: "fake: the session wrote more than 1 MiB of output"},
		{name: "truncated output after a turn cap", steps: []step{{out: "cap\n"}, {out: big}},
			setup: func(f *fixture) { f.runner.deaf = true },
			kind:  gungnir.FailureAgent, text: "fake: the session wrote more than 1 MiB of output"},
		{name: "Finish error", steps: []step{{out: "tok=3\n"}}, setup: func(f *fixture) { f.driver.err = finishErr },
			kind: gungnir.FailureQuota, text: "fake: the quota is used up"},
		{name: "a non-zero exit goes to Finish", setup: func(f *fixture) { f.runner.exit = 3 }, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			steps := tc.steps
			if tc.parent {
				steps = append([]step{{do: func(context.Context) { cancel() }}}, steps...)
			}
			f := newFixture(t, steps...)
			f.task.MaxTokens = 10
			if tc.setup != nil {
				tc.setup(f)
			}
			r, err := f.run(ctx, f.driver)
			stream := []byte(nil)
			for _, s := range steps {
				stream = append(stream, s.out...)
			}
			if tc.halted != "" && f.halts.count(tc.halted) != 1 {
				t.Errorf("%s stops = %d, want 1", tc.halted, f.halts.count(tc.halted))
			}
			if tc.ok {
				if err != nil {
					t.Fatalf("err = %v, want the driver's result", err)
				}
				if !f.driver.finished || f.driver.finishExit != f.runner.exit {
					t.Errorf("Finish called=%v, exit %d; want called with exit %d", f.driver.finished, f.driver.finishExit, f.runner.exit)
				}
				if r.Provider != "fake-provider" || r.CLIVersion != "1.0" {
					t.Errorf("result %+v lost the driver's fields", r)
				}
				return
			}
			if tc.name == "Finish error" {
				if !sameError(err, finishErr) {
					t.Fatalf("err = %v, want Finish's error as is", err)
				}
				if !reflect.DeepEqual(r, gungnir.Result{}) {
					t.Errorf("result %+v, want empty with an error", r)
				}
				return
			}
			se := sessionError(t, err)
			if se.Kind != tc.kind || se.Error() != tc.text {
				t.Errorf("got %q (%s), want %q (%s)", se.Error(), se.Kind, tc.text, tc.kind)
			}
			want := usageOf(stream)
			if len(stream) > f.opts.MaxStream {
				want = usageOf(stream[:f.opts.MaxStream])
			}
			if se.Usage != want {
				t.Errorf("usage %+v, want %+v", se.Usage, want)
			}
			if f.driver.finished {
				t.Error("Finish was called on a session that failed before it")
			}
			if f.driver.usageCalls != 1 {
				t.Errorf("Usage called %d times, want once", f.driver.usageCalls)
			}
			if !reflect.DeepEqual(r, gungnir.Result{}) {
				t.Errorf("result %+v, want empty with an error", r)
			}
		})
	}
}

func TestTheTranscriptHoldsTheStream(t *testing.T) {
	f := newFixture(t, step{out: "one\n"}, step{out: "two\nthree, unfinished"})
	f.task.Node, f.task.Attempt = "plan", 2
	r, err := f.runDefault()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(f.task.TranscriptDir, "plan-2.jsonl")
	if r.TranscriptPath != want {
		t.Errorf("TranscriptPath %q, want %q", r.TranscriptPath, want)
	}
	b, err := os.ReadFile(filepath.Join(f.task.TranscriptDir, "plan-2.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "one\ntwo\nthree, unfinished" {
		t.Errorf("transcript %q, want the whole stream", b)
	}
	if string(f.driver.finishOut) != string(b) {
		t.Errorf("Finish got %q, want the whole stream", f.driver.finishOut)
	}
	if got := strings.Join(f.driver.observed, "|"); got != "one|two" {
		t.Errorf("observed %q, want the whole lines only", got)
	}
}

func TestTheTranscriptIsBoundedToo(t *testing.T) {
	f := newFixture(t, step{out: strings.Repeat("y", 40) + "\n"})
	f.opts.MaxStream = 16
	_, err := f.runDefault()
	if se := sessionError(t, err); !strings.Contains(se.Error(), "the session wrote more than 0 MiB of output") {
		t.Errorf("err = %v", err)
	}
	b, err := os.ReadFile(filepath.Join(f.task.TranscriptDir, "build-1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 16 {
		t.Errorf("transcript holds %d bytes, want the first 16", len(b))
	}
	if len(f.driver.observed) != 0 {
		t.Errorf("a line over the limit was observed: %q", f.driver.observed)
	}
}

func TestMaxStreamDefaultsTo16MiB(t *testing.T) {
	f := newFixture(t, step{out: strings.Repeat("z", 16<<20)}, step{out: "!"})
	f.opts.MaxStream = 0
	_, err := f.runDefault()
	if se := sessionError(t, err); se.Error() != "fake: the session wrote more than 16 MiB of output" {
		t.Errorf("err = %v", err)
	}
}

func TestNoTranscriptDirWritesNone(t *testing.T) {
	f := newFixture(t, step{out: "a\n"})
	f.task.TranscriptDir = ""
	r, err := f.runDefault()
	if err != nil || r.TranscriptPath != "" {
		t.Fatalf("result %+v, err %v: want no transcript path", r, err)
	}
}

func TestATaskWithoutASandboxIsRefused(t *testing.T) {
	f := newFixture(t)
	f.task.Sandbox = nil
	if _, err := f.runDefault(); !sameError(err, gungnir.ErrNoSandbox) {
		t.Fatalf("err = %v, want ErrNoSandbox", err)
	}
}

func TestACommandErrorLeavesNoTranscript(t *testing.T) {
	refused := errors.New("fake: the task's model is not the adapter's")
	f := newFixture(t)
	f.driver.cmdErr = refused
	if _, err := f.runDefault(); !sameError(err, refused) {
		t.Fatalf("err = %v, want Command's error as is", err)
	}
	if f.runner.calls != 0 {
		t.Error("the sandbox ran a refused command")
	}
	if entries, _ := os.ReadDir(f.task.TranscriptDir); len(entries) != 0 {
		t.Errorf("a refused task left %d files in the transcript folder", len(entries))
	}
}

func TestATranscriptErrorIsReturnedAsIs(t *testing.T) {
	f := newFixture(t)
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.task.TranscriptDir = filepath.Join(file, "transcripts")
	_, err := f.runDefault()
	var se *gungnir.SessionError
	if err == nil || errors.As(err, &se) {
		t.Fatalf("err = %v, want the plain error of the folder", err)
	}
	if f.runner.calls != 0 {
		t.Error("the session ran with no transcript")
	}
}

func TestTheCommandReachesTheSandboxAsItIs(t *testing.T) {
	f := newFixture(t, step{out: "a\n", err: "a warning\n"})
	f.driver.cmd = Command{Argv: []string{"tool", "-p"}, Env: map[string]string{"K": "v"}, Stdin: strings.NewReader("the prompt")}
	if _, err := f.runDefault(); err != nil {
		t.Fatal(err)
	}
	got := f.runner.got
	if strings.Join(got.Argv, " ") != "tool -p" || len(got.Env) != 1 || got.Env["K"] != "v" || got.Stdin != f.driver.cmd.Stdin || got.Dir != "" {
		t.Errorf("the sandbox got %+v, want the driver's command and nothing more", got)
	}
	if f.driver.finishErr != "a warning\n" {
		t.Errorf("Finish got stderr %q", f.driver.finishErr)
	}
}

func TestStandardErrorIsBounded(t *testing.T) {
	f := newFixture(t, step{err: strings.Repeat("e", 40)})
	f.opts.MaxStream = 16
	if _, err := f.runDefault(); err != nil {
		t.Fatal(err)
	}
	if len(f.driver.finishErr) != 16 {
		t.Errorf("Finish got %d bytes of stderr, want 16", len(f.driver.finishErr))
	}
}

// startingDriver is the fake driver with a Start that records what it saw.
type startingDriver struct {
	*fakeDriver
	transcript string
	starts     int
	ctx        context.Context
	ranBefore  bool
	sawFile    bool
}

func (d *startingDriver) Start(ctx context.Context, t gungnir.Task) {
	d.starts++
	d.ctx = ctx
	_, err := os.Stat(d.transcript)
	d.sawFile = err == nil
	d.ranBefore = t.Sandbox.(*fakeRunner).calls > 0
}

func TestStartRunsOnceBetweenTheTranscriptAndTheSession(t *testing.T) {
	f := newFixture(t, step{out: "a\n"})
	f.task.Timeout = time.Hour
	d := &startingDriver{fakeDriver: f.driver, transcript: filepath.Join(f.task.TranscriptDir, "build-1.jsonl")}
	if _, err := f.run(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if d.starts != 1 || !d.sawFile || d.ranBefore {
		t.Errorf("starts=%d, transcript open=%v, session ran before=%v: want once, after the transcript, before the session",
			d.starts, d.sawFile, d.ranBefore)
	}
	if _, ok := d.ctx.Deadline(); !ok {
		t.Error("Start did not get the timeout's context")
	}
}

func TestTheTimeoutBoundsTheSessionAndFinish(t *testing.T) {
	f := newFixture(t, step{out: "cap\n"})
	f.task.Timeout = time.Hour
	if _, err := f.runDefault(); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.runner.ctx.Deadline(); !ok {
		t.Error("the session's context has no deadline")
	}
	if f.runner.ctx.Err() == nil {
		t.Error("the session's context was not ended at the turn cap")
	}
	if _, ok := f.driver.finishCtx.Deadline(); !ok {
		t.Error("Finish did not get the timeout's context")
	}
	if !f.driver.finishLive {
		t.Error("Finish got the context the runner ended: it could not read the draft")
	}
}

func TestRunsAreIndependent(t *testing.T) {
	// Two sessions at once, each over half the token limit and one of them silent past its guard: shared state
	// would stop the busy one at the token cap, or end it as idle.
	var barrier sync.WaitGroup
	barrier.Add(2)
	wait := step{do: func(context.Context) { barrier.Done(); barrier.Wait() }}
	idle := newFixture(t, step{out: "tok=6\n"}, wait, step{advance: 5 * time.Minute})
	busy := newFixture(t, step{out: "tok=6\n"}, wait, step{out: "tok=1\n"})
	for _, f := range []*fixture{idle, busy} {
		f.task.MaxTokens = 10
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, f := range []*fixture{idle, busy} {
		wg.Go(func() { _, errs[i] = f.runDefault() })
	}
	wg.Wait()
	if se := sessionError(t, errs[0]); se.Error() != idleText {
		t.Errorf("the silent session: %v, want idle", errs[0])
	}
	if errs[1] != nil {
		t.Errorf("the busy session: %v, want done", errs[1])
	}
}

func TestRunUsesTheRealClock(t *testing.T) {
	// Run, not run: the guard is on a real timer, and a session that never prints is ended.
	r := &fakeRunner{steps: []step{{do: func(ctx context.Context) {
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}}}}
	tk := gungnir.Task{Node: "build", Attempt: 1, Sandbox: r}
	start := time.Now()
	_, err := Run(context.Background(), tk, &fakeDriver{}, Options{Name: "fake", Inactivity: 50 * time.Millisecond})
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the session ran %v", took)
	}
	if se := sessionError(t, err); se.Error() != "fake: no output for 50ms: the session was ended as stalled" {
		t.Errorf("err = %v", err)
	}
}
