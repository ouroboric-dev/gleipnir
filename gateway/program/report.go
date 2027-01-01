package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// answer is what one request of a session came to: the fields of "answered", "refused" and "cut".
type answer struct {
	Name      string `json:"name"` // the session; "" for a request with no live placeholder
	Path      string `json:"path"`
	Model     string `json:"model,omitempty"`
	Status    int    `json:"status,omitempty"` // none when the connection to the provider broke
	Type      string `json:"type,omitempty"`   // of the provider's error
	Ratelimit string `json:"ratelimit,omitempty"`
	// The next four are of openai alone, and only when the request was sent.
	Size    int      `json:"size,omitempty"`    // of its body, in bytes
	Spent   *spent   `json:"spent,omitempty"`   // nothing for an answer that the session or the gateway did not take whole
	Failed  *failure `json:"error,omitempty"`   // inside an answer with a 2xx
	Cut     bool     `json:"cut,omitempty"`     // it was not whole, or could not pass
	Kind    string   `json:"kind,omitempty"`    // of a refusal
	Refused string   `json:"refused,omitempty"` // and what was refused
}

// tally is one line of a session's counts.
type tally struct {
	Path   string `json:"path"`
	Model  string `json:"model"`
	Status int    `json:"status"`
	N      int    `json:"n"`
}

const (
	maxCounts = 100        // lines of counts of a session: a session chooses the paths that are refused
	others    = "(others)" // and the path under which the rest is counted
)

// note counts a, and keeps it as the session's last answer when it is one (R19): HEAD /api/hello and a count of
// tokens never are. The caller holds no lock.
func (g *gateway) note(s *session, a answer, last bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if a.Status != 0 {
		k := tally{Path: a.Path, Model: a.Model, Status: a.Status}
		if _, ok := s.counts[k]; !ok && len(s.counts) >= maxCounts {
			k = tally{Path: others, Status: a.Status}
		}
		s.counts[k]++
	}
	s.spent.add(a.Spent)
	if last && a.Path != pathCount {
		s.last = &a
	}
}

// sawSigned reports, once for a session, that an answer to it held signed reasoning that its program would not send back.
// It returns before the answer passes, so no later request of the session is taken.
func (g *gateway) sawSigned(s *session) {
	g.mu.Lock()
	before := s.signed
	s.signed = true
	g.mu.Unlock()
	if !before {
		g.report("signed-reasoning", map[string]string{"name": s.name})
	}
}

func (g *gateway) hadSigned(s *session) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return s.signed
}

// counted returns the counts in a fixed order. The caller holds g.mu.
func (s *session) counted() []tally {
	out := []tally{}
	for k, n := range s.counts {
		k.N = n
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b tally) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Model, b.Model), cmp.Compare(a.Status, b.Status))
	})
	return out
}

const (
	maxShown = 80      // characters of a name that came from a session
	window   = 4 << 10 // of its bytes are looked at: 80 characters shown never need more
)

// shown makes a name that came from a session fit to be written: each placeholder that was given is replaced, then it
// is cut, and what could change a terminal or the direction of writing is made visible.
func (g *gateway) shown(name string) string {
	if len(name) > window {
		name = name[:window]
	}
	g.mu.Lock()
	for _, p := range g.given {
		name = strings.ReplaceAll(name, p, "[placeholder]")
	}
	g.mu.Unlock()
	var b strings.Builder
	n := 0
	for _, r := range name {
		if n++; n > maxShown {
			break
		}
		if r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
