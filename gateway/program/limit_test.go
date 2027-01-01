//go:build linux

package main

import (
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// served reports whether a new connection from the address gets an answer.
func served(t *testing.T, g *program, from string) bool {
	t.Helper()
	c := dial(t, g, from, "127.0.0.1")
	defer c.Close()
	io.WriteString(c, "HEAD /api/hello HTTP/1.1\r\nHost: x\r\n\r\n")
	return !c.cut()
}

// The limits on connections hold for who has no placeholder too.
func TestTheLimitsOnConnections(t *testing.T) {
	// idle opens n connections from the address that send the start of a head and no more.
	idle := func(t *testing.T, g *program, from string, n int) []*conn {
		t.Helper()
		var out []*conn
		for range n {
			c := dial(t, g, from, "127.0.0.1")
			io.WriteString(c, "POST /v1/messages HTTP/1.1\r\n")
			out = append(out, c)
		}
		return out
	}
	held := func(c *conn) bool {
		c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		return !c.cut()
	}
	t.Run("from one address", func(t *testing.T) {
		g := startOn(t, "", "127.0.0.0/8")
		g.ready()
		open := idle(t, g, "127.0.0.2", 64)
		past := idle(t, g, "127.0.0.2", 1)[0]
		if !past.cut() {
			t.Error("the 65th connection of an address is held")
		}
		if !held(open[63]) {
			t.Error("control: the 64th is not held")
		}
		if !served(t, g, "127.0.0.3") {
			t.Error("one address that holds all it may shuts out another")
		}
		open[0].Close()
		time.Sleep(200 * time.Millisecond)
		if !served(t, g, "127.0.0.2") {
			t.Error("a closed connection does not give its place back")
		}
	})
	t.Run("in all", func(t *testing.T) {
		g := startOn(t, "", "127.0.0.0/8")
		g.ready()
		var open []*conn
		for i := range 16 {
			open = append(open, idle(t, g, net.IPv4(127, 0, 1, byte(i+1)).String(), 64)...)
		}
		if served(t, g, "127.0.2.1") {
			t.Error("the 1025th connection is served")
		}
		if !held(open[len(open)-1]) {
			t.Error("control: the 1024th is not held")
		}
	})
	t.Run("the size of a head", func(t *testing.T) {
		g := start(t, "")
		g.ready()
		head := func(n int) reply {
			return g.rawRequest("HEAD /api/hello HTTP/1.1\r\nHost: x\r\nX-Long: " + strings.Repeat("a", n) + "\r\n\r\n")
		}
		if r := head(8 << 10); r.status != 401 {
			t.Errorf("control: a head of 8 KiB: %d %v", r.status, r.err)
		}
		if r := head(16 << 10); r.status != 431 {
			t.Errorf("a head of 16 KiB: %d %v, want 431", r.status, r.err)
		}
	})
	t.Run("the time of a head", func(t *testing.T) {
		if got := shorten("", headerTime); got != 5*time.Second {
			t.Errorf("the time of a head is %s", got)
		}
		g := start(t, " -X main.headerOverride=300ms")
		g.ready()
		c := idle(t, g, "127.0.0.1", 1)[0]
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if !c.cut() {
			t.Error("a head that does not end is waited for")
		}
	})
}

// What nothing of an ended session does: reach the provider.
func TestNothingAfterEnded(t *testing.T) {
	provider := stand(t, okay)
	g := fed(t, "")
	control, p := g.begin("control"), g.begin("a")
	request := func(placeholder, body string) string {
		return fmt.Sprintf("POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", toMessages, placeholder, len(body), body)
	}
	if r := g.rawRequest(request(control, sized(0))); r.status != 200 || len(provider.took()) != 1 {
		t.Fatalf("control: the request of a live session: %d %v", r.status, r.err)
	}
	// The last byte comes alone, once the program has the others. So the check, which takes far longer than the "end"
	// after it, has just begun when the session ends.
	c, large := dial(t, g, "127.0.0.1", "127.0.0.1"), request(p, sized(31<<20))
	io.WriteString(c, large[:len(large)-1])
	time.Sleep(500 * time.Millisecond)
	io.WriteString(c, large[len(large)-1:])
	time.Sleep(20 * time.Millisecond)
	ended, _ := g.finish("a")
	if ended["counts"] == nil || ended["unknown"] != nil {
		t.Errorf("ended %v", ended)
	}
	time.Sleep(3 * time.Second)
	if n := len(provider.took()); n != 1 {
		t.Errorf("%d requests of the ended session reached the provider", n-1)
	}
	// A session that is not known here is said to be so, and has no counts and no last answer to read.
	unknown, _ := g.finish("never-begun")
	if unknown["unknown"] != true || unknown["counts"] != nil {
		t.Errorf("ended %v", unknown)
	}
	if _, ok := unknown["last"]; ok {
		t.Errorf("ended %v holds a last answer", unknown)
	}
	g.noToken()
}

// New addresses come while requests are on their way. The race detector watches the program.
func TestAddressesChangeUnderRequests(t *testing.T) {
	stand(t, okay)
	g := fed(t, "")
	p := g.begin("a")
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				g.raw([]string{`{"addresses":["127.0.0.1"]}`, `{"addresses":["127.0.0.1","127.0.0.1"]}`}[i%2])
			}
		}
	}()
	for range 40 {
		if r := g.post(p, toCount, goodCount); r.status != 200 {
			t.Fatalf("got %+v", r)
		}
	}
}
