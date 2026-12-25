//go:build linux

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// refusing answers 401 to the sessions, which send the header x-app, and own to the gateway's own request. An own
// status of 0 is no answer.
func refusing(own *atomic.Int32, wait *atomic.Int64) behaviour {
	return func(w http.ResponseWriter, r *http.Request, _ []byte) {
		status := 401
		if r.Header.Get("X-App") == "" {
			time.Sleep(time.Duration(wait.Load()))
			status = int(own.Load())
		}
		if status == 0 {
			if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
				c.Close()
			}
			return
		}
		w.WriteHeader(status)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"made up"}}`)
	}
}

func TestA401IsConfirmed(t *testing.T) {
	var own atomic.Int32
	var wait atomic.Int64
	provider := stand(t, refusing(&own, &wait))
	ownRequests := func() []got {
		return slices.DeleteFunc(provider.took(), func(q got) bool { return q.header.Get("X-App") != "" })
	}
	ask := func(g *program, p string) {
		t.Helper()
		if r := g.post(p, toMessages, good, "X-App", "cli"); r.status != 401 {
			t.Fatalf("the session got %+v, want the provider's 401", r)
		}
	}
	// lines ends the sessions and returns the kinds of every line. "ended" waits for the gateway's own request.
	lines := func(g *program, names ...string) []string {
		var all []string
		for _, n := range names {
			_, before := g.finish(n)
			all = append(all, before...)
		}
		return all
	}
	check := func(name string, status int, rejected bool, run func(g *program) []string) {
		t.Run(name, func(t *testing.T) {
			own.Store(int32(status))
			before := len(ownRequests())
			g := fed(t, "")
			kinds := run(g)
			if got := slices.Contains(kinds, "rejected"); got != rejected {
				t.Errorf("lines %v; rejected: %t, want %t", kinds, got, rejected)
			}
			if n := len(ownRequests()) - before; n != 1 {
				t.Errorf("%d requests of the gateway's own, want 1", n)
			}
			g.noToken()
		})
	}
	one := func(g *program) []string {
		ask(g, g.begin("a"))
		return lines(g, "a")
	}
	check("two 401s of one session", 200, false, func(g *program) []string {
		p := g.begin("a")
		ask(g, p)
		ask(g, p)
		return lines(g, "a")
	})
	check("one 401 of each of two sessions", 200, false, func(g *program) []string {
		p, q := g.begin("a"), g.begin("b")
		ask(g, p)
		ask(g, q)
		return lines(g, "a", "b")
	})
	for _, status := range []int{403, 429, 500, 0} {
		check("its own request gets "+strconv.Itoa(status), status, false, one)
	}
	check("its own request gets 401", 401, true, one)
	check("ten 401s, and the token is rejected", 401, true, func(g *program) []string {
		p := g.begin("a")
		for range 10 {
			ask(g, p)
		}
		kinds := lines(g, "a")
		if n := len(slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return k != "rejected" })); n != 1 {
			t.Errorf("%d lines say rejected, want 1", n)
		}
		return kinds
	})

	t.Run("the request", func(t *testing.T) {
		own.Store(401)
		g := fed(t, "")
		ask(g, g.begin("a"))
		lines(g, "a")
		q := ownRequests()[len(ownRequests())-1]
		var body struct {
			Model    string
			Messages []struct{ Role, Content string }
		}
		if err := json.Unmarshal(q.body, &body); err != nil || body.Model != sonnet || len(body.Messages) != 1 || body.Messages[0].Content != "hi" {
			t.Errorf("the body %q", q.body)
		}
		if q.method != "POST" || q.uri != toCount || q.host != "api.anthropic.com" || q.header.Get("Authorization") != "Bearer "+g.token ||
			q.header.Get("Content-Type") != "application/json" || q.header.Get("Anthropic-Version") == "" || q.header.Get("Anthropic-Beta") != "oauth-2025-04-20" {
			t.Errorf("%s %s with %v", q.method, q.uri, q.header)
		}
	})
	// The reader of the input goes on while the program waits for its own answer, and "ended" comes after it.
	t.Run("a slow answer of its own", func(t *testing.T) {
		own.Store(401)
		wait.Store(int64(2 * time.Second))
		defer wait.Store(0)
		g := start(t, " -X main.silenceOverride=700ms")
		g.ready()
		g.beats(100 * time.Millisecond)
		ask(g, g.begin("a"))
		g.send("end", map[string]any{"name": "a"})
		_, before := g.ended("a")
		if !slices.Equal(before, []string{"answered", "rejected"}) {
			t.Errorf("before ended: %v, want answered and rejected", before)
		}
	})
}
