package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// maxLine is the longest line of the input. The longest that ygg writes is far below it.
const maxLine = 1 << 20

// feed reads the lines, each an object with one key that says what it is: endpoint, addresses, begin, end,
// small or beat. It returns the exit code and the reason when the program has to end. The program listens once it has the endpoint
// and its addresses and a beat comes, so a gateway that was started again takes the live sessions before it says ready.
func (g *gateway) feed(in io.Reader, window time.Duration) (int, string) {
	// The watch runs by itself, so that the program ends also while a write to standard output waits.
	quiet := time.AfterFunc(window, func() { end(1, silent) })
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 64<<10), maxLine)
	for lines.Scan() {
		quiet.Reset(window)
		if reason := g.line(lines.Bytes()); reason != "" {
			return 1, reason
		}
	}
	switch err := lines.Err(); {
	case errors.Is(err, bufio.ErrTooLong) && g.endpoint == nil:
		return 1, badFirst
	case errors.Is(err, bufio.ErrTooLong):
		return 1, badLine
	case err != nil:
		return 1, inputClosed
	}
	return 0, inputClosed
}

// line does what one line says, and returns the reason to end, or "".
func (g *gateway) line(line []byte) string {
	var key string
	var value any
	v, err := strict(line)
	if m, ok := v.(map[string]any); err == nil && ok && len(m) == 1 {
		for key, value = range m {
		}
	}
	if g.endpoint == nil {
		if key != "endpoint" {
			return badFirst
		}
		e, reason := readEndpoint(value)
		if reason == "" && !g.hasLists(e.kind) {
			reason = noKind
		}
		if reason == "" {
			g.endpoint, g.transport = e, e.transport(nil)
		}
		return reason
	}
	switch key {
	case "endpoint":
		return secondFirst
	case "beat":
		if value != true {
			return badLine
		}
		return g.beat()
	case "addresses":
		return g.setAddresses(value)
	case "begin":
		return g.begin(value)
	case "small":
		return g.askSmall(value)
	case "end":
		m, err := keyed(value, "end", "name")
		name, ok := m["name"].(string)
		if err != nil || !ok || !isName(name) {
			return badLine
		}
		g.endSession(name)
		return ""
	}
	return badLine
}

func isToken(s string) bool {
	return len(s) >= 20 && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' })
}

func isName(s string) bool { return s != "" && len(s) <= 200 }

// isPlaceholder reports whether s can hold 128 random bits and stand in a header: 22 or more characters of base64url,
// which holds base32 and hex too.
func isPlaceholder(s string) bool {
	return len(s) >= 22 && len(s) <= 256 && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	})
}

// texts reads a list of one or more strings that each pass ok.
func texts(v any, ok func(string) bool) ([]string, bool) {
	list, is := v.([]any)
	if !is || len(list) == 0 {
		return nil, false
	}
	out := make([]string, len(list))
	for i, e := range list {
		if out[i], is = e.(string); !is || !ok(out[i]) {
			return nil, false
		}
	}
	return out, true
}

func (g *gateway) setAddresses(v any) string {
	list, ok := texts(v, func(s string) bool { a, err := netip.ParseAddr(s); return err == nil && a.Is4() })
	if !ok || g.endpoint.socket { // which is the only way of an endpoint that has one
		return badLine
	}
	addresses := make([]netip.Addr, len(list))
	for i, s := range list {
		addresses[i] = netip.MustParseAddr(s)
	}
	g.setProvider(addresses)
	return ""
}

func (g *gateway) begin(v any) string {
	m, err := keyed(v, "begin", "placeholder", "name", "program", "models")
	if err != nil {
		return badLine
	}
	placeholder, ok1 := m["placeholder"].(string)
	name, ok2 := m["name"].(string)
	program, _ := m["program"].(string)
	models, ok3 := texts(m["models"], isName)
	if !ok1 || !ok2 || !ok3 || !slices.Contains(programs[g.endpoint.kind], program) ||
		g.endpoint.kind != kindClaude && len(models) != 1 || !isPlaceholder(placeholder) || !isName(name) {
		return badLine
	}
	return g.beginSession(name, placeholder, program, models)
}

// report writes one line of the output.
func (g *gateway) report(kind string, value any) {
	b, err := json.Marshal(map[string]any{kind: value})
	if err == nil {
		g.outMu.Lock()
		defer g.outMu.Unlock()
		g.out.Write(append(b, '\n')) // who reads it is gone when this fails, and then standard input closes
	}
}
