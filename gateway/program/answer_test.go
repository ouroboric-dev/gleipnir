//go:build linux

package main

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// routed is a gateway before a stand-in for OpenRouter, with a credential that the test makes up, and its session.
func routed(t *testing.T, a behaviour) (*program, *standIn, string) {
	t.Helper()
	made := `made-up/"\` + rand.Text() // with each sign that JSON may write in another way
	server := standAt(t, "127.0.0.1", testAuthority.leaf("openrouter.ai"), a)
	g := chatAt(t, "", `{"endpoint":{"kind":"openrouter","strict":false,"credential":`+quoted(made)+`}}`)
	g.token = made
	return g, server, g.beginChat("a", chatModel)
}

func quoted(s string) string { b, _ := json.Marshal(s); return string(b) }

// escapedAll writes each sign of s as \uXXXX.
func escapedAll(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		fmt.Fprintf(&b, `\u%04X`, c)
	}
	return b.String()
}

const toRouter = "/api/v1/chat/completions"

// chunk is one event of a stream, with a delta written as JSON.
func chunk(delta string) string {
	return `data: {"id":"gen-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":` + delta + `,"finish_reason":null}]}` + "\n\n"
}

const (
	finished = `data: {"id":"gen-1","choices":[{"index":0,"delta":{"content":""},"finish_reason":"stop"}]}` + "\n\n"
	allDone  = "data: [DONE]\n\n"
)

func streamed(w http.ResponseWriter, pieces ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, p := range pieces {
		io.WriteString(w, p)
		http.NewResponseController(w).Flush()
	}
}

// sayer answers with what now is.
type sayer struct {
	mu  sync.Mutex
	now behaviour
}

func (s *sayer) set(b behaviour) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = b
}

func (s *sayer) say(w http.ResponseWriter, r *http.Request, body []byte) {
	s.mu.Lock()
	now := s.now
	s.mu.Unlock()
	now(w, r, body)
}

// partOf reports whether text holds eight signs of the credential in a row.
func partOf(text, credential string) bool {
	for i := 0; i+8 <= len(credential); i++ {
		if strings.Contains(text, credential[i:i+8]) {
			return true
		}
	}
	return false
}

func TestTheCredentialInAnAnswer(t *testing.T) {
	var s sayer
	check := func(t *testing.T, g *program, p, target, body string, ways map[string]behaviour) {
		t.Helper()
		if !partOf("x"+g.token[3:]+"y", g.token) {
			t.Fatal("control: the search does not find a part of a planted credential")
		}
		for what, way := range ways {
			s.set(way)
			r := g.post(p, target, body)
			if r.err == nil && r.status != 502 {
				t.Errorf("%s: the session got a whole answer: %+v", what, r)
			}
			if all := r.body + headerText(r.header); partOf(all, g.token) || strings.Contains(all, `\u00`) {
				t.Errorf("%s: a part of the credential passed: %q", what, all)
			}
			if _, kinds := g.finishAndBegin(&p); kinds[len(kinds)-1] != "cut" {
				t.Errorf("%s: the lines %v; want a cut", what, kinds)
			}
		}
		g.noToken()
	}
	object := func(status int, text string) behaviour {
		return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			w.WriteHeader(status)
			io.WriteString(w, text)
		}
	}
	events := func(pieces ...string) behaviour {
		return func(w http.ResponseWriter, _ *http.Request, _ []byte) { streamed(w, pieces...) }
	}

	t.Run("openai", func(t *testing.T) {
		g, _, p := routed(t, s.say)
		made := g.token
		half := len(made) / 2
		content := func(s string) string { return chunk(`{"role":"assistant","content":` + quoted(s) + `}`) }
		var each []string // one sign in an event, the hardest split
		for _, c := range made {
			each = append(each, content(string(c)))
		}
		call := func(s string) string {
			return chunk(`{"tool_calls":[{"index":1,"function":{"arguments":` + quoted(s) + `}}]}`)
		}
		whole := content("see " + made + ".")
		end := finished + allDone
		check(t, g, p, toRouter, aChat, map[string]behaviour{
			"an object":                   object(200, `{"choices":[{"message":{"content":`+quoted(made)+`}}]}`),
			"an object, all escaped":      object(200, `{"choices":[{"message":{"content":"`+escapedAll(made)+`"}}]}`),
			"an object, as a key":         object(200, `{`+quoted(made)+`:1,"choices":[]}`),
			"an error's body":             object(400, `{"error":{"message":`+quoted("no key "+made)+`}}`),
			"an error's body, no JSON":    object(500, "<p>"+made+"</p>"),
			"an event":                    events(content("a"), whole, end),
			"an event, all escaped":       events(chunk(`{"content":"`+escapedAll(made)+`"}`), end),
			"a comment of a stream":       events(": "+made+"\n\n", end),
			"an event in two pieces":      events(whole[:len(whole)/2], whole[len(whole)/2:], end),
			"two events":                  events(content(made[:half]), content(made[half:]), end),
			"an event for each sign":      events(append(each, end)...),
			"two events, a comment there": events(content(made[:half]), ": wait\n\n", content(made[half:]), end),
			"an error inside a stream":    events(`data: {"error":{"message":`+quoted(made)+`}}`+"\n\n", allDone),
			"a call, JSON inside JSON":    events(call(`{"a":"`+escapedAll(made)+`"}`), end),
			"a call, in two events":       events(call(`{"a":`+quoted(made)[:half]), call(quoted(made)[half:]+"}"), end),
			"the last event has no end":   events(content("a"), strings.TrimSpace(whole)),
			"with ends of lines as CR":    events(strings.ReplaceAll(content(made[:half])+content(made[half:])+end, "\n", "\r")),
		})
	})
	t.Run("claude", func(t *testing.T) {
		stand(t, s.say)
		g := fed(t, "")
		p, made := g.begin("a"), g.token
		half := len(made) / 2
		text := func(s string) string {
			return "event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + quoted(s) + "}}\n\n"
		}
		check(t, g, p, toMessages, good, map[string]behaviour{
			"an object":       object(200, `{"content":[{"type":"text","text":"`+made+`"}]}`),
			"an error's body": object(400, `{"error":{"message":"`+made+`"}}`),
			"an event":        events(text(made)),
			"two events":      events(text(made[:half]), text(made[half:])),
			"two events, with a ping there": events(text(made[:half]), "event: ping\ndata: {\"type\":\"ping\"}\n\n",
				text(made[half:])),
			"all escaped": events(strings.Replace(text("X"), "X", escapedAll(made), 1)),
		})
	})
}

// finishAndBegin ends the session and begins another one, whose placeholder it puts in p.
func (g *program) finishAndBegin(p *string) (map[string]any, []string) {
	g.t.Helper()
	ended, kinds := g.finish(g.now())
	g.sessions++
	name := g.now()
	if g.chat {
		*p = g.beginChat(name, chatModel)
	} else {
		*p = g.begin(name)
	}
	return ended, append([]string{"none"}, kinds...)
}

// toCut reads the lines up to the "cut" of a request.
func (g *program) toCut() map[string]any {
	g.t.Helper()
	for {
		switch e := g.event(); e.kind {
		case "cut":
			return e.fields
		case "answered":
		default:
			g.t.Fatalf("got %q %v, want a cut", e.kind, e.fields)
		}
	}
}

// now is the name of the session that finishAndBegin ends next.
func (g *program) now() string {
	if g.sessions == 0 {
		return "a"
	}
	return "a" + strconv.Itoa(g.sessions)
}

// The credential is found however it is split and written, and a text that only begins as it does is not taken for it.
func TestTheCredentialIsFound(t *testing.T) {
	made := `made-up/"\` + rand.Text()
	inJSON := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(made, `\`, `\\`), `"`, `\"`), "/", `\/`)
	for what, written := range map[string]string{
		"plain": made, "in JSON": inJSON, "all escaped": escapedAll(made), "in small letters": strings.ToLower(escapedAll("m")) + inJSON[1:],
		"twice in JSON": strings.Trim(quoted(inJSON), `"`), "all escaped, in JSON": strings.ReplaceAll(escapedAll(made), `\`, `\\`),
	} {
		for cut := range len(written) + 1 {
			first, rest := "mad "+written[:cut], written[cut:]+" x"
			found, from := seek(made, first)
			if cut < len(written) {
				if found {
					t.Fatalf("%s: a part of %d signs is taken for the whole", what, cut)
				}
				if found, _ = seek(made, first[from:]+rest); !found {
					t.Fatalf("%s, split at %d: not found", what, cut)
				}
			} else if !found {
				t.Fatalf("%s: not found", what)
			}
		}
	}
	for _, text := range []string{"", made[:len(made)-1], made[1:], made[:9] + " " + made[9:], strings.ToLower(made), strings.Repeat(made[:5], 50)} {
		if found, _ := seek(made, text); found {
			t.Errorf("%q is taken for %q", text, made)
		}
	}
	// The time of a search grows with the text alone.
	for _, text := range []string{strings.Repeat(`\`, 8<<20), strings.Repeat(made[:len(made)-1], (8<<20)/len(made))} {
		start := time.Now()
		if found, _ := seek(made, text); found || time.Since(start) > 20*time.Second {
			t.Errorf("found %t after %s", found, time.Since(start))
		}
	}
}

// Events wait until as much text came after them as the credential is long, or their text went on elsewhere. What they
// hold does not change that: else a session could have a guess written, and see by the wait whether it was right.
func TestAStreamIsHeldBackByTheCredentialAlone(t *testing.T) {
	made := "made-up-" + rand.Text()
	content := func(s string) string { return chunk(`{"content":` + quoted(s) + `}`) }
	waits := func(texts ...string) []int {
		var out []int
		e := &events{secret: made}
		for _, s := range texts {
			pass, ok := e.take([]byte(content(s)))
			if !ok {
				t.Fatalf("%q is taken for the credential", s)
			}
			out = append(out, strings.Count(string(pass), "data:"))
		}
		return out
	}
	n := len(made)
	other := strings.Repeat("x", n)
	for _, right := range []int{1, 8, n - 1} {
		guess, wrong := waits("a", made[:right], " b", other, "c"), waits("a", other[:right], " b", other, "c")
		if fmt.Sprint(guess) != fmt.Sprint(wrong) {
			t.Errorf("a right guess of %d signs passes as %v, a wrong one as %v", right, guess, wrong)
		}
	}
	if got := waits("a", other, "b"); fmt.Sprint(got) != "[0 1 0]" {
		t.Errorf("the events pass as %v", got)
	}
	e := &events{secret: made}
	e.take([]byte(content("the end")))
	if pass, _ := e.take([]byte(chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}`))); !strings.Contains(string(pass), "the end") {
		t.Error("a text that ended still waits")
	}
	e = &events{} // an endpoint with no credential
	if pass, _ := e.take([]byte(content("a"))); len(pass) == 0 {
		t.Error("an event waits where there is no credential")
	}
}

// No sign of the credential passes, also when each comes in an event of its own, and when texts take turns.
func TestNoSignOfTheCredentialPasses(t *testing.T) {
	made := "made-up-" + rand.Text()
	content := func(i int, s string) string { return chunk(`{"content":` + quoted(s) + `}`) }
	call := func(n int, s string) string {
		return `{"index":` + strconv.Itoa(n) + `,"function":{"arguments":` + quoted(s) + `}}`
	}
	x := strings.Repeat("x", len(made))
	for what, each := range map[string]func(i int, s string) string{
		"a text": content,
		"a text with its role and a type": func(i int, s string) string {
			return chunk(`{"role":"assistant","type":"text","id":"m","format":"f","content":` + quoted(s) + `}`)
		},
		"a call, and another one in the same event": func(i int, s string) string {
			return chunk(`{"tool_calls":[` + call(0, s) + `,` + call(1, "y") + `]}`)
		},
		"two calls that change places": func(i int, s string) string {
			calls := []string{call(0, s), call(1, "y")}
			return chunk(`{"tool_calls":[` + calls[i%2] + `,` + calls[1-i%2] + `]}`)
		},
		"a comment after each": func(i int, s string) string { return content(i, s) + ": wait\n\n" },
	} {
		e := &events{secret: made}
		var out strings.Builder
		found := false
		for i, sign := range strings.Split(x+made, "") {
			for _, raw := range e.split([]byte(each(i, sign))) {
				pass, ok := e.take(raw)
				found = found || !ok
				out.Write(pass)
			}
			if found {
				if i != len(x+made)-1 {
					t.Errorf("%s: found after %d signs", what, i+1)
				}
				break
			}
		}
		if !found {
			t.Errorf("%s: the credential is not found", what)
		}
		// Control: the text before it did pass, but for its last sign, which waits for the event that is cut.
		texts := map[string]string{}
		for _, raw := range (&events{}).split([]byte(out.String())) {
			v, _ := readObject([]byte(data(raw)))
			textsOf(v, "", texts)
		}
		passed := ""
		for place, text := range texts {
			if strings.HasSuffix(place, ".content") || strings.Contains(place, "#0.function") {
				passed += text
			}
		}
		if passed != x[1:] {
			t.Errorf("%s: %q passed, want %q", what, passed, x[1:])
		}
	}
}

// Comments and pings show that a silent model lives, so they pass while a text waits.
func TestSignsOfLifePassAtOnce(t *testing.T) {
	made := "made-up-" + rand.Text()
	text := chunk(`{"content":"a"}`)
	for what, tc := range map[string]struct {
		event string
		now   bool
	}{
		"a comment":               {": OPENROUTER PROCESSING\n\n", true},
		"a comment, with CR LF":   {": wait\r\n\r\n", true},
		"two comments":            {": wait\n:\n\n", true},
		"a ping":                  {"event: ping\ndata: {\"type\": \"ping\"}\n\n", true},
		"a ping with no name":     {"data: {\"type\":\"ping\"}\n\n", true},
		"a ping with more in it":  {"data: {\"type\":\"ping\",\"text\":\"made\"}\n\n", false},
		"a text under that name":  {"event: ping\n" + text, false},
		"a comment before a text": {": wait\n" + text, false},
		"an id":                   {"id: made\n\n", false},
		"a name alone":            {"event: made\n\n", false},
		"an empty line":           {"\n", false},
		"a comment with no end":   {": wait", false},
		"a ping with no end":      {"event: ping\n", false},
		"the usage":               {usageChunk(`{}`), false},
		"DONE":                    {allDone, false},
	} {
		e := &events{secret: made}
		if pass, ok := e.take([]byte(text)); !ok || len(pass) != 0 {
			t.Fatalf("control: the text passes as %q", pass)
		}
		pass, ok := e.take([]byte(tc.event))
		if want := map[bool]string{true: tc.event}[tc.now]; !ok || string(pass) != want {
			t.Errorf("%s: %q passes, want %q", what, pass, want)
		}
		if want := text + map[bool]string{false: tc.event}[tc.now]; string(e.rest()) != want {
			t.Errorf("%s: what waited is not %q", what, want)
		}
	}
	e := &events{secret: made}
	e.take([]byte(text))
	if _, ok := e.take([]byte(": " + made + "\n\n")); ok {
		t.Error("a comment with the credential passes")
	}

	// A session sees them while the model is silent.
	g, _, p := routed(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		streamed(w, text, ": wait\n\n")
		<-r.Context().Done()
	})
	req, _ := http.NewRequest("POST", "http://"+g.address("127.0.0.1")+toRouter, strings.NewReader(aChat))
	req.Header.Set("Authorization", "Bearer "+p)
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if line, err := bufio.NewReader(res.Body).ReadString('\n'); err != nil || line != ": wait\n" {
		t.Errorf("the session read %q %v", line, err)
	}
}

// A stream comes through byte for byte, however its lines end and wherever a read cuts it. A comment may come before a
// text that waits, and whole.
func TestAStreamKeepsItsBytes(t *testing.T) {
	const name, comment = "event: x", ": wait"
	object := func(delta, reason string) string {
		return `data: {"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + reason + `}]}`
	}
	events := []string{object(`{"role":"assistant"}`, "null"), name + "|" + object(`{"content":"a"}`, "null"), object(`{"content":"b"}`, "null"), object(`{}`, `"stop"`)}
	for ends, end := range map[string][]string{"CR LF": {"\r\n"}, "LF": {"\n"}, "CR": {"\r"}, "a mix": {"\r\n", "\r\n", "\n", "\r\n", "\n", "\n"}, "another mix": {"\n", "\r", "\r\n"}} {
		for _, credential := range []string{"", "made-up-" + rand.Text()} {
			g := &gateway{endpoint: &endpoint{credential: credential}}
			for _, done := range []bool{false, true} {
				for at := -1; at <= len(events); at++ { // where a comment comes, or none
					var in, want strings.Builder // want lacks the comment
					n := 0
					write := func(event string, to ...*strings.Builder) string {
						text := ""
						for _, line := range append(strings.Split(event, "|"), "") {
							text += line + end[n%len(end)]
							n++
						}
						for _, b := range to {
							b.WriteString(text)
						}
						return text
					}
					said := ""
					for i := range len(events) + 1 {
						if i == at {
							said = write(comment, &in)
						}
						if i < len(events) {
							write(events[i], &in, &want)
						}
					}
					if done {
						write("data: "+isDone, &in, &want)
					}
					for cut := range in.Len() {
						res := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(io.MultiReader(
							strings.NewReader(in.String()[:cut]), strings.NewReader(in.String()[cut:])))}
						out := ""
						why, ended := g.relay(res, &account{signed: func() {}}, true, func(b []byte) error { out += string(b); return nil })
						if why != "" || !ended || !strings.Contains(out, said) || strings.Replace(out, said, "", 1) != want.String() {
							t.Fatalf("%s, a credential %t, DONE %t, a comment at %d, cut at %d: %q\n got %q\nfrom %q", ends, credential != "", done, at, cut, why, out, in.String())
						}
					}
				}
			}
		}
	}
}

// After DONE with CR LF the gateway looks for one LF, for a second at most, and sends nothing else on.
func TestTheLookAfterDone(t *testing.T) {
	stream := strings.ReplaceAll(chunk(`{"content":"a"}`)+allDone, "\n", "\r\n")
	stream = stream[:len(stream)-1]
	g, _, p := routed(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		streamed(w, stream)
		<-r.Context().Done()
	})
	start := time.Now()
	if r := g.post(p, toRouter, aChat); r.err != nil || r.body != stream || time.Since(start) > 10*time.Second {
		t.Errorf("a server that stays: %+v after %s", r, time.Since(start))
	}
	g.next("answered")

	alone := &gateway{endpoint: &endpoint{credential: "made-up-" + rand.Text()}}
	for next, want := range map[string]string{"\n": stream + "\n", "\nx": stream + "\n", "x": stream, "\r": stream, ": x\n\n": stream} {
		res := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(io.MultiReader(strings.NewReader(stream), strings.NewReader(next)))}
		out := ""
		why, ended := alone.relay(res, &account{signed: func() {}}, true, func(b []byte) error { out += string(b); return nil })
		if why != "" || !ended || out != want {
			t.Errorf("with %q after DONE: %q %q, want %q", next, why, out, want)
		}
	}
}

// Empty lines that stay behind a text count towards the limit of what is held (TestALargeAnswerIsCut).
func TestEmptyLinesCountAsHeld(t *testing.T) {
	e := &events{secret: "made-up-" + rand.Text()}
	stream := chunk(`{"content":"a"}`) + strings.Repeat("\n", 100) + strings.Repeat("\r", 100)
	for _, raw := range e.split([]byte(stream)) {
		if pass, ok := e.take(raw); !ok || len(pass) != 0 {
			t.Fatalf("%q passes at %q", pass, raw)
		}
	}
	if e.size != len(stream) {
		t.Errorf("%d bytes count as held, want %d", e.size, len(stream))
	}
}

func TestTheCredentialInAHeader(t *testing.T) {
	var s sayer
	for _, kind := range []string{kindClaude, kindOpenRouter} {
		t.Run(kind, func(t *testing.T) {
			var g *program
			var p string
			target, body := toMessages, good
			if kind == kindClaude {
				stand(t, s.say)
				g = fed(t, "")
				p = g.begin("a")
			} else {
				g, _, p = routed(t, s.say)
				target, body = toRouter, aChat
			}
			made := g.token
			answers := func(status int, name string, values ...string) behaviour {
				return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
					w.Header()[name] = append([]string{"x"}, values...)
					w.WriteHeader(status)
					io.WriteString(w, `{"choices":[]}`)
				}
			}
			for what, way := range map[string]behaviour{
				"a header":              answers(200, "X-Echo", "Bearer "+made),
				"a header of an error":  answers(400, "X-Echo", made),
				"a header, escaped":     answers(200, "X-Echo", escapedAll(made)),
				"the kind of a content": answers(200, "Content-Type", made),
				"two lines of a header": answers(200, "X-Echo", made[:9], made[9:]),
				"a folded line": func(w http.ResponseWriter, _ *http.Request, _ []byte) {
					if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
						io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nX-Echo: "+made[:9]+"\r\n\t "+made[9:]+"\r\nContent-Length: 0\r\n\r\n")
						c.Close()
					}
				},
			} {
				s.set(way)
				r := g.post(p, target, body)
				if r.status != 502 || r.header.Get("X-Echo") != "" || partOf(r.body+headerText(r.header), made) {
					t.Errorf("%s, %s: got %+v", kind, what, r)
				}
				g.toCut()
			}
			if kind == kindClaude { // whose made-up token is a name of a header too
				s.set(answers(200, http.CanonicalHeaderKey(made), "x"))
				if r := g.post(p, target, body); r.status != 502 || strings.Contains(strings.ToLower(headerText(r.header)), strings.ToLower(made)) {
					t.Errorf("a header's name: got %+v", r)
				}
				g.toCut()
			}
			s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				w.Header().Set("Trailer", "X-Echo")
				streamed(w, finished, allDone)
				w.Header().Set("X-Echo", made)
				w.Header().Set(http.TrailerPrefix+"X-Late", made)
			})
			req, _ := http.NewRequest("POST", "http://"+g.address("127.0.0.1")+target, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+p)
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || string(b) != finished+allDone || len(res.Trailer) != 0 || res.Header.Get("Trailer") != "" {
				t.Errorf("%s, a trailer: %q %v %v %v", kind, b, err, res.Header, res.Trailer)
			}
			g.noToken()
		})
	}
}

func TestAnAnswerIsWhole(t *testing.T) {
	var s sayer
	g, _, p := gate(t, "", s.say)
	hi := chunk(`{"content":"hi"}`)
	for what, tc := range map[string]struct {
		stream bool
		status int
		body   string
		whole  bool
	}{
		"DONE":                                {true, 200, hi + allDone, true},
		"a reason and DONE":                   {true, 200, hi + finished + allDone, true},
		"a reason and the end":                {true, 200, hi + finished, true},
		"a reason, the usage and the end":     {true, 200, hi + finished + "data: {\"choices\":[],\"usage\":{}}\n\n", true},
		"with CR LF":                          {true, 200, strings.ReplaceAll(hi+finished, "\n", "\r\n"), true},
		"DONE with no empty line":             {true, 200, hi + "data: [DONE]", true},
		"DONE with no space":                  {true, 200, hi + "data:[DONE]\n\n", true},
		"an error, then DONE":                 {true, 200, `data: {"error":{"code":502}}` + "\n\n" + allDone, true},
		"nothing":                             {true, 200, "", false},
		"no reason and no DONE":               {true, 200, hi, false},
		"half an event":                       {true, 200, hi + finished[:len(finished)/2], false},
		"a reason, then half an event":        {true, 200, hi + finished + hi[:len(hi)/2], false},
		"an error alone":                      {true, 200, `data: {"error":{"code":502}}` + "\n\n", false},
		"DONE as a text":                      {true, 200, chunk(`{"content":"data: [DONE]\n\n"}`), false},
		"DONE in a comment":                   {true, 200, ": [DONE]\n\n", false},
		"a reason in a text":                  {true, 200, chunk(`{"finish_reason":"stop"}`), false},
		"a reason that is null":               {true, 200, hi + hi, false},
		"an object for a stream":              {true, 200, `{"choices":[]}`, false},
		"an object":                           {false, 200, `{"choices":[]}`, true},
		"an object and a line's end":          {false, 200, " {\"choices\":[]}\n", true},
		"half an object":                      {false, 200, `{"choices":[`, false},
		"two objects":                         {false, 200, `{}{}`, false},
		"a list":                              {false, 200, `[]`, false},
		"no body":                             {false, 200, ``, false},
		"a page":                              {false, 200, `<html></html>`, false},
		"a stream that does not say it":       {false, 200, hi + allDone, false},
		"an error that is a text":             {false, 404, `404 page not found`, true},
		"an error with no body":               {false, 503, ``, true},
		"an error's stream with no known end": {true, 500, hi, true},
	} {
		s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			if tc.stream {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(tc.body))) // with it a client takes this many bytes for whole
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		})
		r := g.post(p, toChat, aChat)
		if tc.whole && (r.err != nil || r.status != tc.status || r.body != tc.body) {
			t.Errorf("%s: got %+v, want it whole", what, r)
		}
		if !tc.whole && r.err == nil && r.status != 502 {
			t.Errorf("%s: the session took %+v for whole", what, r)
		}
		_, kinds := g.finishAndBegin(&p)
		if got := kinds[len(kinds)-1] != "cut"; got != tc.whole {
			t.Errorf("%s: the lines %v", what, kinds)
		}
	}

	// The end of a stream is its DONE: a server that then keeps the connection open keeps no session.
	s.set(func(w http.ResponseWriter, r *http.Request, _ []byte) {
		streamed(w, hi, allDone, "data: late\n\n")
		<-r.Context().Done()
	})
	start := time.Now()
	if r := g.post(p, toChat, aChat); r.err != nil || r.body != hi+allDone || time.Since(start) > 10*time.Second {
		t.Errorf("a server that stays: %+v after %s", r, time.Since(start))
	}
	g.next("answered")
	// What comes after DONE does not pass, and the length that the server gave is not that of what does.
	s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(hi+allDone+hi)))
		io.WriteString(w, hi+allDone+hi)
	})
	if r := g.post(p, toChat, aChat); r.err != nil || r.body != hi+allDone {
		t.Errorf("more after DONE: %+v", r)
	}
	g.next("answered")
	// A connection that breaks in the middle breaks the session's too.
	s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		streamed(w, hi)
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			c.Close()
		}
	})
	if r := g.post(p, toChat, aChat); r.err == nil {
		t.Errorf("a connection that broke: %+v", r)
	}
}

func TestNoCompressedAnswer(t *testing.T) {
	var s sayer
	stand(t, s.say)
	g := fed(t, "")
	own, _, q := gate(t, "", s.say)
	for _, tc := range []struct {
		g               *program
		p, target, body string
	}{{g, g.begin("a"), toMessages, good}, {own, q, toChat, aChat}} {
		asked := make(chan string, 1)
		s.set(func(w http.ResponseWriter, r *http.Request, body []byte) {
			asked <- strings.Join(r.Header.Values("Accept-Encoding"), "|")
			w.Header().Set("Content-Encoding", "identity")
			io.WriteString(w, `{"choices":[]}`)
		})
		if r := tc.g.post(tc.p, tc.target, tc.body, "Accept-Encoding", "gzip, br"); r.status != 200 {
			t.Errorf("not compressed: %+v", r)
		}
		if a := <-asked; a != "identity" {
			t.Errorf("the server is asked for %q", a)
		}
		tc.g.next("answered")
		for _, encoding := range []string{"gzip", "GZIP", "br", "zstd", "identity, gzip", "made-up"} {
			for _, status := range []int{200, 429} {
				s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
					w.Header()["Content-Encoding"] = strings.Split(encoding, ", ")
					w.WriteHeader(status)
					io.WriteString(w, gzipped(`{"choices":[]}`))
				})
				r := tc.g.post(tc.p, tc.target, tc.body)
				if r.status != 502 || !strings.Contains(r.body, "compressed") || r.header.Get("Content-Encoding") != "" {
					t.Errorf("%s, %d: got %+v", encoding, status, r)
				}
				tc.g.toCut()
			}
		}
	}
}

// The credential is searched in text alone, so an answer that is none does not pass, whatever its headers say.
func TestAnAnswerIsText(t *testing.T) {
	var s sayer
	check := func(t *testing.T, g *program, p, target, body string, statuses ...int) {
		t.Helper()
		said := `{"error":{"message":` + quoted(g.token) + `}}`
		wide := strings.Join(strings.Split(said, ""), "\x00") + "\x00"
		for what, answer := range map[string]string{"compressed": gzipped(said), "UTF-16": wide, "UTF-16 with its mark": "\xff\xfe" + wide, "one byte that is no UTF-8": "<p>f\xfcr</p>"} {
			for _, kind := range []string{"application/json", "text/event-stream"} {
				for _, status := range statuses {
					s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
						w.Header().Set("Content-Type", kind)
						w.WriteHeader(status)
						io.WriteString(w, answer)
					})
					if r := g.post(p, target, body); r.status != 502 || !strings.Contains(r.body, "was no text") {
						t.Errorf("%s, %s, %d: got %d and %d bytes", what, kind, status, r.status, len(r.body))
					}
					g.toCut()
				}
			}
		}
		s.set(says(500, "é \u00e9 \ufeff"))
		if r := g.post(p, target, body); r.status != 500 {
			t.Errorf("a text with other letters: %+v", r)
		}
		g.next("answered")
	}
	t.Run("claude", func(t *testing.T) {
		stand(t, s.say)
		g := fed(t, "")
		check(t, g, g.begin("a"), toMessages, good, 200, 500)
	})
	t.Run("no credential", func(t *testing.T) { // nothing to search for
		g, _, p := gate(t, "", s.say)
		const odd = "<p>f\xfcr\x00</p>"
		s.set(says(500, odd))
		if r := g.post(p, toChat, aChat); r.status != 500 || r.body != odd {
			t.Errorf("got %+v", r)
		}
		g.next("answered")
	})
	t.Run("openrouter", func(t *testing.T) {
		g, _, p := routed(t, s.say)
		check(t, g, p, toRouter, aChat, 400, 500)
	})
}

// An object takes many times its size in memory, and all sessions share the program's.
func TestALargeAnswerIsCut(t *testing.T) {
	var s sayer
	g, _, p := routed(t, s.say)
	const most = 4 << 20
	object := func(size int) string {
		const head, end = `{"choices":[],"x":"`, `"}`
		return head + strings.Repeat("y", size-len(head)-len(end)) + end
	}
	text := chunk(`{"content":"a"}`)
	usage := usageChunk(`{"x":"` + strings.Repeat("y", 64<<10) + `"}`)
	for what, tc := range map[string]struct {
		pieces []string // of a stream, or one object
		whole  bool
	}{
		"the largest object":         {[]string{object(most)}, true},
		"a larger one":               {[]string{object(most + 1)}, false},
		"the largest event":          {[]string{"data: " + object(most-100) + "\n\n", allDone}, true},
		"an event with no end":       {[]string{"data: " + strings.Repeat("y", most+1)}, false},
		"much that waits":            {append([]string{text}, slices.Repeat([]string{usage}, most/len(usage)+1)...), false},
		"as much that does not wait": {append(slices.Repeat([]string{usage}, most/len(usage)+1), allDone), true},
	} {
		s.set(func(w http.ResponseWriter, r *http.Request, _ []byte) {
			if len(tc.pieces) == 1 && tc.pieces[0][0] == '{' {
				io.WriteString(w, tc.pieces[0])
				return
			}
			streamed(w, tc.pieces...)
			if !tc.whole {
				<-r.Context().Done()
			}
		})
		r := g.post(p, toRouter, aChat)
		if tc.whole && (r.status != 200 || r.body != strings.Join(tc.pieces, "")) || !tc.whole && (r.status != 502 || !strings.Contains(r.body, aLargeReply)) {
			t.Errorf("%s: got %d and %d bytes %v", what, r.status, len(r.body), r.err)
		}
		if _, kinds := g.finishAndBegin(&p); (kinds[len(kinds)-1] == "answered") != tc.whole {
			t.Errorf("%s: the lines %v", what, kinds)
		}
	}
}

// What a session reads of a broken connection says nothing of where the endpoint is.
func TestTheErrorNamesNoHost(t *testing.T) {
	var s sayer
	g, server, p := gate(t, "", s.say)
	_, port, _ := strings.Cut(server.address, ":")
	hang := func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			c.Close()
		}
	}
	check := func(what string, r reply) {
		t.Helper()
		var said struct{ Error struct{ Message string } }
		json.Unmarshal([]byte(r.body), &said)
		all := r.body + headerText(r.header)
		if r.status != 502 || said.Error.Message != "ygg-gateway: "+aBreak || strings.Contains(all, port) || strings.Contains(all, "127.0.0") || strings.Contains(all, "models.example") {
			t.Errorf("%s: got %+v", what, r)
		}
		g.next("cut")
	}
	s.set(hang)
	check("no answer", g.post(p, toChat, aChat))
	s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		c, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			io.WriteString(c, "no HTTP from "+server.address+"\r\n\r\n")
			c.Close()
		}
	})
	check("an answer that is no HTTP", g.post(p, toChat, aChat))
	s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		for _, name := range []string{"Location", "Content-Location", "Refresh", "Alt-Svc"} {
			w.Header().Set(name, "http://"+server.address+"/x")
		}
		w.WriteHeader(307)
	})
	if r := g.post(p, toChat, aChat); r.status != 307 || strings.Contains(headerText(r.header), port) {
		t.Errorf("a redirect: %+v", r)
	}
	g.next("answered")
	g.send("addresses", []string{"127.0.0.9"}) // where nothing listens
	q := g.beginChat("b", chatModel)
	check("no connection", g.post(q, toChat, aChat))
}

// A long stream comes as it is written, but for what is as long as the credential.
func TestALongStreamGoesOn(t *testing.T) {
	read := make(chan struct{})
	g, _, p := routed(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		for i := range 20 {
			streamed(w, chunk(`{"content":"`+strings.Repeat("y", 50)+`"}`))
			if i > 0 { // the event before this one is through
				select {
				case <-read:
				case <-r.Context().Done():
					return
				}
			}
		}
		streamed(w, finished, allDone)
	})
	req, _ := http.NewRequest("POST", "http://"+g.address("127.0.0.1")+toRouter, strings.NewReader(aChat))
	req.Header.Set("Authorization", "Bearer "+p)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := bufio.NewReader(res.Body)
	for i := range 19 {
		for range 2 {
			if _, err := lines.ReadString('\n'); err != nil {
				t.Fatalf("event %d: %v", i, err)
			}
		}
		read <- struct{}{}
	}
	if rest, err := io.ReadAll(lines); err != nil || !strings.HasSuffix(string(rest), finished+allDone) {
		t.Errorf("the rest: %q %v", rest, err)
	}
}

// Go names the path that a socket was bound to in the error of a write or a read, and that is a path of the host. None
// of it comes to a session or into a report, wherever in a request the connection breaks.
func TestABrokenSocketNamesNoPath(t *testing.T) {
	folder, err := os.MkdirTemp("", "gw") // the path of a socket is short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(folder)
	bound, reached := filepath.Join(folder, "madeuprelay", "new"), filepath.Join(folder, "s")
	if err := os.Mkdir(filepath.Dir(bound), 0o700); err != nil {
		t.Fatal(err)
	}
	l := listen(t, "unix", bound)
	defer l.Close()
	if err := os.Symlink(bound, reached); err != nil {
		t.Fatal(err)
	}
	const head = "HTTP/1.1 200 OK\r\nContent-Type: "
	ways := map[string]struct {
		read   int    // of the request, before the server goes; -1 for the whole of it
		answer string // what it says before
	}{
		"in the body of the request": {4096, ""},
		"before an answer":           {-1, ""},
		"in a head":                  {-1, head},
		"in an object":               {-1, head + "application/json\r\nContent-Length: 100\r\n\r\n{"},
		"in a stream":                {-1, head + "text/event-stream\r\nContent-Length: 1000\r\n\r\n" + chunk(`{"content":"hi"}`)},
	}
	next := make(chan string, 1)
	large := strings.Replace(aChat, "Say OK.", strings.Repeat("a", 8<<20), 1)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			way := ways[<-next]
			if way.read > 0 {
				io.CopyN(io.Discard, c, int64(way.read))
			} else if req, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
				io.Copy(io.Discard, req.Body)
			}
			io.WriteString(c, way.answer)
			c.Close()
		}
	}()

	// Control: such an error does name the path.
	next <- "in the body of the request"
	c, err := net.Dial("unix", reached)
	if err != nil {
		t.Fatal(err)
	}
	for err == nil {
		_, err = c.Write(make([]byte, 64<<10))
	}
	c.Close()
	if !strings.Contains(err.Error(), "madeuprelay") {
		t.Fatalf("control: the error of a write is %q, and does not name the path", err)
	}

	g := chatOn(t, " -X main.socketOverride="+reached, own("null", "socket", `{"path":"/v1"}`), false)
	p := g.beginChat("a", chatModel)
	for what := range ways {
		next <- what
		r := g.post(p, toChat, large)
		if stream := what == "in a stream"; stream != (r.err != nil) || !stream && (r.status != 502 || !strings.Contains(r.body, "ygg-gateway: "+aBreak)) {
			t.Errorf("%s: got %d %q %v", what, r.status, r.body, r.err)
		}
		if e := g.next("cut"); e["size"] != float64(len(large)) {
			t.Errorf("%s: cut %v", what, e)
		}
	}
	os.Remove(reached) // and a dial that fails
	g.post(p, toChat, aChat)
	g.next("cut")
	if all := g.stdout.String() + g.stderr.String() + g.answers.String(); strings.Contains(all, "madeuprelay") || strings.Contains(all, folder) {
		t.Errorf("the path of the host is in an output or an answer: %q", all)
	}
}
