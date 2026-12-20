package session

import (
	"sync"
	"time"
)

// timer is the part of a time.Timer the guard uses, so a test can give it a fake clock.
type timer interface{ Stop() bool }

// afterFunc is time.AfterFunc as a timer.
func afterFunc(d time.Duration, f func()) timer { return time.AfterFunc(d, f) }

// guard is the silence guard (UI-D11): a session that writes nothing for limit is stopped and marked idle. Every write
// restarts the time, so a long step that keeps printing is not cut off. A tool call in flight holds the guard, because
// a harness prints nothing while a tool runs (a whole test suite as one call ran past five minutes); when the last
// tool ends, the guard starts again from the full limit. A limit of 0 is no guard.
type guard struct {
	limit time.Duration
	stop  func()
	after func(time.Duration, func()) timer

	mu       sync.Mutex
	t        timer
	gen      uint64 // which arming of the timer is current: a timer of an older one that fires does nothing
	inflight int    // tool calls begun and not ended, never below 0
	idle     bool   // the guard stopped the session
	ended    bool   // the guard fired or was stopped: it never arms again
}

// newGuard starts a guard that calls stop once when the session has been silent for limit.
func newGuard(limit time.Duration, stop func()) *guard { return newGuardWith(limit, stop, afterFunc) }

// newGuardWith is newGuard on the clock of after.
func newGuardWith(limit time.Duration, stop func(), after func(time.Duration, func()) timer) *guard {
	g := &guard{limit: limit, stop: stop, after: after}
	if limit > 0 {
		g.mu.Lock()
		g.arm()
		g.mu.Unlock()
	}
	return g
}

// arm starts the time again from the full limit. g.mu is held.
func (g *guard) arm() {
	g.disarm()
	gen := g.gen
	g.t = g.after(g.limit, func() { g.fire(gen) })
}

// disarm stops the time, and makes a timer that is already firing count for nothing. g.mu is held.
func (g *guard) disarm() {
	if g.t != nil {
		g.t.Stop()
		g.t = nil
	}
	g.gen++
}

func (g *guard) fire(gen uint64) {
	g.mu.Lock()
	fired := gen == g.gen && !g.ended && g.inflight == 0
	if fired {
		g.idle, g.ended = true, true
	}
	g.mu.Unlock()
	if fired {
		g.stop()
	}
}

// Line says the session wrote something: the time starts again, unless a tool is in flight.
func (g *guard) Line() {
	if g.limit <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.ended && g.inflight == 0 {
		g.arm()
	}
}

// ToolStart says a tool call began: the guard holds while one is in flight.
func (g *guard) ToolStart() {
	if g.limit <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inflight++
	if g.inflight == 1 {
		g.disarm()
	}
}

// ToolEnd says a tool call ended: when it was the last one in flight, the time starts again from the full limit. An
// end with no call in flight changes nothing.
func (g *guard) ToolEnd() {
	if g.limit <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight == 0 {
		return
	}
	g.inflight--
	if g.inflight == 0 && !g.ended {
		g.arm()
	}
}

// Idle says whether the guard stopped the session.
func (g *guard) Idle() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.idle
}

// Stop ends the guard: it fires no more. The session has ended.
func (g *guard) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ended = true
	g.disarm()
}
