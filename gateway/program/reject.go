package main

import (
	"context"
	"encoding/json"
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

// ask answers a 401 that a session got: it counts the tokens of one word with the token, unless it did so in the last
// minute. Only a 401 to that confirms, and then the program says "rejected". The session's "ended" waits for it.
func (g *gateway) ask(s *session, model string) {
	g.mu.Lock()
	c := g.confirm
	if c == nil || time.Since(c.at) >= askEvery {
		c = &confirmation{at: time.Now(), done: make(chan struct{})}
		g.confirm = c
		go g.askProvider(c, model)
	}
	g.mu.Unlock()
	s.handlers.Add(1) // while the handler that calls this holds it
	go func() {
		<-c.done
		s.handlers.Done()
	}()
}

func (g *gateway) askProvider(c *confirmation, model string) {
	defer close(c.done)
	ctx, cancel := context.WithTimeout(context.Background(), askTime)
	defer cancel()
	body, err := json.Marshal(map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	if err != nil {
		return
	}
	req, err := g.request(ctx, pathCount+"?beta=true", body)
	if err != nil {
		return
	}
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Anthropic-Beta", g.listsOf("claude-code").oauth(pathCount))
	req.Header.Set("User-Agent", "ygg-gateway")
	res, err := g.transport.RoundTrip(req)
	if err != nil {
		return
	}
	res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		g.report("rejected", struct{}{})
	}
}
