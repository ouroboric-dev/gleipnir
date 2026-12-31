package main

import (
	"context"
	"net/http"
	"time"
)

const (
	askEvery = time.Minute      // at most one request of the gateway's own in this time
	askTime  = 15 * time.Second // for its answer: ygg waits 20 seconds for "ended" at most
)

// confirmation is one request of the gateway's own, which asks whether the credential itself is rejected (R12).
type confirmation struct {
	at   time.Time
	done chan struct{}
}

// ask answers a 401 that a session got: it sends the small request (small.go), once, unless it did so in the last
// minute, so that a session can cause no more of them. Only a 401 to that confirms, and then the program says
// "rejected". The session's "ended" waits for it.
func (g *gateway) ask(s *session, model string) {
	g.mu.Lock()
	c := g.confirm
	if c == nil || time.Since(c.at) >= askEvery {
		c = &confirmation{at: time.Now(), done: make(chan struct{})}
		g.confirm = c
		go g.askProvider(c, s.program, model)
	}
	g.mu.Unlock()
	s.handlers.Add(1) // while the handler that calls this holds it
	go func() {
		<-c.done
		s.handlers.Done()
	}()
}

func (g *gateway) askProvider(c *confirmation, program, model string) {
	defer close(c.done)
	ctx, cancel := context.WithTimeout(context.Background(), shorten(askOverride, askTime))
	defer cancel()
	a := g.small(ctx, model, program, "")
	if a.Size > 0 { // it was sent, and may have cost something
		a.Confirms = true
		g.report("small", a)
	}
	if a.Status == http.StatusUnauthorized {
		g.report("rejected", struct{}{})
	}
}
