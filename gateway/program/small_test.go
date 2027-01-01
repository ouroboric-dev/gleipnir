//go:build linux

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// smallAnswerOf is a whole answer of the protocol, with a usage.
const smallAnswerOf = `{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"cost":0.25}}`

// small asks for a small request and returns its answer.
func (g *program) small(model, program, effort string) map[string]any {
	g.t.Helper()
	g.send("small", map[string]any{"model": model, "program": program, "effort": effort})
	a := g.next("small")
	if a["model"] != model || a["program"] != program || a["effort"] != effort {
		g.t.Errorf("small %v is no answer for %s, %s and %q", a, model, program, effort)
	}
	return a
}

func says(status int, body string) behaviour {
	return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func TestTheSmallRequest(t *testing.T) {
	var s sayer
	s.set(says(200, smallAnswerOf))
	const tool = `"tools":[{"type":"function","function":{"name":"note","description":"Write a note.","parameters":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}}]`
	const hi = `"model":"maker/model-7b","messages":[{"role":"user","content":"hi"}],` + tool
	check := func(t *testing.T, g *program, server *standIn, effort, uri, want string) {
		t.Helper()
		a := g.small(chatModel, "pi", effort)
		q := server.took()[len(server.took())-1]
		if q.method != "POST" || q.uri != uri || q.header.Get("Accept-Encoding") != "identity" || q.header.Get("User-Agent") != "ygg-gateway" || q.header.Get("Content-Type") != "application/json" {
			t.Errorf("the server got %s %s %v", q.method, q.uri, q.header)
		}
		if got := decode(t, string(q.body)); !reflect.DeepEqual(got, decode(t, want)) {
			t.Errorf("the body %s\nwant %s", q.body, want)
		}
		if a["passed"] != true || a["status"] != 200.0 || a["size"] != float64(len(q.body)) || spentOf(a) != figures(10, 0, 0, 5, "0.25") || a["error"] != nil || a["signed_reasoning"] != nil || a["confirms"] != nil {
			t.Errorf("small %v", a)
		}
	}
	t.Run("own", func(t *testing.T) {
		g, server, _ := gate(t, "", s.say)
		check(t, g, server, "", toChat, `{`+hi+`,"max_tokens":1}`)
		check(t, g, server, "xhigh", toChat, `{`+hi+`,"max_tokens":1,"reasoning_effort":"xhigh"}`)
		if q := server.took()[0]; q.header.Get("Authorization") != "" {
			t.Error("an authorization where there is no credential")
		}

		for what, tc := range map[string]struct {
			way    behaviour
			status any
			spent  string
		}{
			"an effort that is refused": {says(400, `{"error":{"message":"made up"}}`), 400.0, noFigures},
			"a 500":                     {says(500, "made up"), 500.0, noFigures},
			"a 402":                     {says(402, `{}`), 402.0, noFigures},
			"a 201":                     {says(201, smallAnswerOf), 201.0, figures(10, 0, 0, 5, "0.25")},
			"no object":                 {says(200, `[]`), 200.0, noFigures},
			"half an answer":            {says(200, smallAnswerOf[:40]), 200.0, noFigures},
			"an object, no answer":      {says(200, `{"ok":true}`), 200.0, noFigures},
			"an error inside":           {says(200, `{"error":{"code":502},"choices":[{}]}`), 200.0, noFigures},
			"a page":                    {says(200, `<html>`), 200.0, noFigures},
			"compressed": {func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				w.Header().Set("Content-Encoding", "gzip")
				io.WriteString(w, gzipped(smallAnswerOf))
			}, 200.0, noFigures},
			"a connection that broke": {func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
					c.Close()
				}
			}, nil, noFigures},
		} {
			s.set(tc.way)
			before := len(server.took())
			a := g.small(chatModel, "opencode", "low")
			if a["passed"] != false || a["status"] != tc.status || spentOf(a) != tc.spent {
				t.Errorf("%s: small %v", what, a)
			}
			if n := len(server.took()) - before; n != 1 {
				t.Errorf("%s: %d requests, want 1", what, n)
			}
			if what == "an error inside" && a["error"].(map[string]any)["code"] != 502.0 {
				t.Errorf("%s: small %v", what, a)
			}
		}
		// Signed reasoning is told where the program would not send it back.
		s.set(says(200, `{"choices":[{"message":{"content":"","reasoning_details":[`+aSignature+`]}}]}`))
		for program, want := range map[string]any{"opencode": true, "pi": nil} {
			if a := g.small(chatModel, program, ""); a["passed"] != true || a["signed_reasoning"] != want {
				t.Errorf("%s: small %v", program, a)
			}
		}
		if strings.Contains(g.stdout.String(), "madeup") {
			t.Error("a report holds a word of an answer")
		}
		g.send("addresses", []string{"127.0.0.9"}) // where nothing listens
		if a := g.small(chatModel, "pi", ""); a["passed"] != false || a["status"] != nil || a["size"] != nil || a["spent"] != nil {
			t.Errorf("no connection: small %v", a)
		}
	})
	t.Run("openrouter", func(t *testing.T) {
		s.set(says(200, smallAnswerOf))
		server := standAt(t, "127.0.0.1", testAuthority.leaf("openrouter.ai"), s.say)
		for strict, settings := range map[string]string{"false": "", "true": `,"provider":` + strictSettings} {
			g := chatAt(t, "", `{"endpoint":{"kind":"openrouter","credential":"made-up-credential-00000","strict":`+strict+`}}`)
			check(t, g, server, "high", toRouter, `{`+hi+`,"max_tokens":16,"usage":{"include":true},"reasoning":{"effort":"high"}`+settings+`}`)
			check(t, g, server, "", toRouter, `{`+hi+`,"max_tokens":16,"usage":{"include":true}`+settings+`}`)
		}
		if q := server.took()[0]; q.header.Get("Authorization") != "Bearer made-up-credential-00000" {
			t.Error("the request has not the credential")
		}
	})
	t.Run("claude", func(t *testing.T) {
		s.set(says(200, `{"input_tokens":8}`))
		provider := stand(t, s.say)
		g := fed(t, "")
		a := g.small(sonnet, "claude-code", "high")
		if a["passed"] != true || a["status"] != 200.0 || a["spent"] != nil || a["size"] != nil {
			t.Errorf("small %v", a)
		}
		q := provider.took()[0]
		if want := `{"model":"` + sonnet + `","messages":[{"role":"user","content":"hi"}]}`; q.uri != toCount || !reflect.DeepEqual(decode(t, string(q.body)), decode(t, want)) {
			t.Errorf("the provider got %s %s", q.uri, q.body)
		}
		g.noToken()
	})
	t.Run("lines that are none", func(t *testing.T) {
		first := own("null", "address", atHome)
		for _, line := range []string{`1`, `{}`, `{"model":"m","program":"pi"}`, `{"model":"","program":"pi","effort":""}`, `{"model":"m","program":"claude-code","effort":""}`,
			`{"model":"m","program":"pi","effort":null}`, `{"model":"m","program":"pi","effort":"a b"}`, `{"model":"m","program":"pi","effort":"","n":1}`} {
			endsWith(t, []string{first, `{"small":` + line + `}`}, "a line that is not one of the protocol's", func(string) bool { return false })
		}
	})
}

// quick makes the waits of the small request short.
const quick = " -X main.smallOverride=1500ms -X main.againOverride=100ms"

func TestAServerThatLoads(t *testing.T) {
	var s sayer
	g, server, _ := gate(t, quick, s.say)
	// after answers with each of the statuses, and then with a whole answer.
	after := func(statuses ...int) {
		left := make(chan int, len(statuses))
		for _, n := range statuses {
			left <- n
		}
		s.set(func(w http.ResponseWriter, r *http.Request, b []byte) {
			select {
			case n := <-left:
				says(n, `{"usage":{"cost":0.5}}`)(w, r, b)
			default:
				says(200, smallAnswerOf)(w, r, b)
			}
		})
	}
	after(503, 429, 503)
	if a := g.small(chatModel, "pi", ""); a["passed"] != true || a["status"] != 200.0 || len(server.took()) != 4 || spentOf(a) != figures(10, 0, 0, 5, "1.75") {
		t.Errorf("a server that loads: small %v after %d requests", a, len(server.took()))
	}
	after(503, 500, 503)
	if a := g.small(chatModel, "pi", ""); a["passed"] != false || a["status"] != 500.0 || len(server.took()) != 6 {
		t.Errorf("a 500 is final: small %v after %d requests", a, len(server.took()))
	}
	for _, status := range []int{429, 503} {
		s.set(says(status, `{}`))
		start, before := time.Now(), len(server.took())
		a := g.small(chatModel, "pi", "")
		if took := time.Since(start); a["passed"] != false || a["status"] != float64(status) || took < time.Second || took > 8*time.Second || len(server.took())-before < 3 {
			t.Errorf("a %d that stays: small %v after %s and %d requests", status, a, took, len(server.took())-before)
		}
	}
	// The last answer that had a status is the one that counts, also when a try after it got none.
	hangs := func(_ http.ResponseWriter, r *http.Request, _ []byte) { <-r.Context().Done() }
	gone := func(w http.ResponseWriter, r *http.Request, b []byte) {
		g.send("addresses", []string{"127.0.0.9"}) // where nothing listens
		says(429, `{"usage":{"cost":0.5}}`)(w, r, b)
	}
	for what, tc := range map[string]struct {
		third behaviour
		sent  int
		spent string
	}{
		"the time cuts the last try":       {hangs, 3, noFigures}, // which may have cost something
		"the last try finds no connection": {nil, 2, `{"cost":1,"tokens":null}`},
	} {
		tries := make(chan int, 9)
		s.set(func(w http.ResponseWriter, r *http.Request, b []byte) {
			switch tries <- 1; {
			case len(tries) == 3:
				tc.third(w, r, b)
			case len(tries) == 2 && tc.third == nil:
				gone(w, r, b)
			default:
				says(429, `{"usage":{"cost":0.5}}`)(w, r, b)
			}
		})
		before := len(server.took())
		a := g.small(chatModel, "pi", "")
		if n := len(server.took()) - before; a["passed"] != false || a["status"] != 429.0 || a["size"] == nil || spentOf(a) != tc.spent || n != tc.sent {
			t.Errorf("%s: small %v after %d requests", what, a, n)
		}
		g.send("addresses", []string{"127.0.0.1"})
	}
	// No answer: the wait has an end, and the program takes its lines meanwhile.
	s.set(hangs)
	g.send("small", map[string]any{"model": chatModel, "program": "pi", "effort": ""})
	g.beginChat("beside", chatModel)
	if a := g.next("small"); a["passed"] != false || a["status"] != nil || a["size"] == nil || spentOf(a) != noFigures {
		t.Errorf("no answer: small %v", a)
	}
	// Two go one after the other.
	open, most := make(chan struct{}, 9), make(chan int, 9)
	s.set(func(w http.ResponseWriter, r *http.Request, b []byte) {
		open <- struct{}{}
		time.Sleep(200 * time.Millisecond)
		most <- len(open)
		<-open
		says(200, smallAnswerOf)(w, r, b)
	})
	for range 2 {
		g.send("small", map[string]any{"model": chatModel, "program": "pi", "effort": ""})
	}
	g.next("small")
	g.next("small")
	if a, b := <-most, <-most; a != 1 || b != 1 {
		t.Errorf("%d and %d requests at once", a, b)
	}
}

// A name that no session may ask for fails at once, with a reason of its own, and nothing is sent.
func TestNoSmallRequestToARouter(t *testing.T) {
	var s sayer
	s.set(says(200, smallAnswerOf))
	g, server, _ := gate(t, "", s.say)
	r, router, _ := routed(t, s.say)
	for _, tc := range []struct {
		g      *program
		server *standIn
		names  []string
	}{
		{g, server, []string{"openrouter/auto", "maker/model:online", "maker/model:Online:free", "@preset/mine", "maker/model@preset/mine"}},
		{r, router, []string{"openrouter/auto", "~openrouter/any", "OpenRouter/free", "maker/model:online", "@preset/mine"}},
	} {
		for _, name := range tc.names {
			a := tc.g.small(name, "pi", "")
			if a["passed"] != false || a["refused"] != "a model's name that lets the provider choose" || a["status"] != nil || a["size"] != nil || a["spent"] != nil {
				t.Errorf("%s: small %v", name, a)
			}
		}
		if n := len(tc.server.took()); n != 0 {
			t.Errorf("the server took %d requests", n)
		}
		if a := tc.g.small("maker/online", "pi", ""); a["passed"] != true || a["refused"] != nil {
			t.Errorf("an ordinary name: small %v", a)
		}
	}
	if a := g.small("openrouter/other", "pi", ""); a["passed"] != true { // is an ordinary name at an own endpoint
		t.Errorf("small %v", a)
	}
}

func TestNoSessionCanCauseIt(t *testing.T) {
	var s sayer
	s.set(says(200, smallAnswerOf))
	g, server, p := gate(t, "", s.say)
	line := `{"small":{"model":"maker/model-7b","program":"pi","effort":""}}`
	sent := 0
	for _, body := range []string{line, strings.Replace(aChat, "{", `{"small":{"model":"x"},`, 1), strings.Replace(aChat, "Say OK.", `x\n`+strings.Trim(quoted(line), `"`)+`\n`, 1)} {
		for _, target := range []string{toChat, "/small", "/v1/small"} {
			if r := g.post(p, target, body, "X-Small", line); r.status == 200 {
				sent++
			}
		}
	}
	// Nor does any answer but a 401.
	for _, status := range []int{400, 402, 403, 404, 429, 500, 503} {
		s.set(says(status, `{"error":{"code":401,"message":"401"}}`))
		g.post(p, toChat, aChat)
		sent++
	}
	s.set(says(200, `{"error":{"code":401},"choices":[]}`))
	g.post(p, toChat, aChat)
	sent++
	time.Sleep(300 * time.Millisecond)
	if n := len(server.took()); n != sent || sent != 9 {
		t.Errorf("the server took %d requests, and the sessions sent %d, want 9", n, sent)
	}
	if _, kinds := g.finish("a"); slices.Contains(kinds, "small") {
		t.Errorf("the lines %v", kinds)
	}
}

// A 401 to a session of openai is confirmed by the small request.
func TestA401OfOpenAIIsConfirmed(t *testing.T) {
	var s sayer
	g, server, p := gate(t, "", s.say)
	own := func(q got) bool { return q.header.Get("User-Agent") == "ygg-gateway" }
	s.set(func(w http.ResponseWriter, r *http.Request, b []byte) { // the session's own request is at fault
		if own(got{header: r.Header}) {
			says(200, smallAnswerOf)(w, r, b)
			return
		}
		says(401, `{}`)(w, r, b)
	})
	for range 10 {
		if r := g.post(p, toChat, aChat); r.status != 401 {
			t.Fatalf("got %+v", r)
		}
	}
	g.send("end", map[string]any{"name": "a"})
	var small []map[string]any
	for {
		e := g.event()
		if e.kind == "small" {
			small = append(small, e.fields)
		}
		if e.kind == "rejected" {
			t.Error("rejected, and the credential is good")
		}
		if e.kind == "ended" {
			break
		}
	}
	// It costs, so it is reported. It is one, however many 401s a session causes.
	if len(small) != 1 || small[0]["confirms"] != true || small[0]["passed"] != true || spentOf(small[0]) != figures(10, 0, 0, 5, "0.25") {
		t.Errorf("small %v, want one that confirms", small)
	}
	if n := len(slices.DeleteFunc(server.took(), func(q got) bool { return !own(q) })); n != 1 {
		t.Errorf("%d requests of the gateway's own, want 1", n)
	}

	s.set(says(401, `{}`))
	h, _, q := gate(t, "", s.say)
	h.post(q, toChat, aChat)
	h.send("end", map[string]any{"name": "a"})
	var kinds []string
	for len(kinds) == 0 || kinds[len(kinds)-1] != "ended" {
		kinds = append(kinds, h.event().kind)
	}
	if !slices.Equal(kinds, []string{"answered", "small", "rejected", "ended"}) {
		t.Errorf("the lines %v", kinds)
	}
}

// ygg waits 20 seconds for the end of a session, so the confirmation has one try and little time.
func TestAConfirmationIsShort(t *testing.T) {
	if askTime != 15*time.Second || smallTime != 5*time.Minute {
		t.Errorf("a confirmation may take %s, and a request of ygg's %s", askTime, smallTime)
	}
	var s sayer
	for what, tc := range map[string]struct {
		way    behaviour
		status any
	}{
		"a 503":     {says(503, `{}`), 503.0},
		"no answer": {func(_ http.ResponseWriter, r *http.Request, _ []byte) { <-r.Context().Done() }, nil},
	} {
		g, server, p := gate(t, " -X main.askOverride=700ms -X main.againOverride=50ms", func(w http.ResponseWriter, r *http.Request, b []byte) {
			if r.Header.Get("User-Agent") == "ygg-gateway" {
				s.say(w, r, b)
				return
			}
			says(401, `{}`)(w, r, b)
		})
		s.set(tc.way)
		start := time.Now()
		g.post(p, toChat, aChat)
		g.next("answered")
		g.send("end", map[string]any{"name": "a"})
		a := g.next("small")
		g.next("ended")
		if b, _ := json.Marshal(a["status"]); a["status"] != tc.status || a["passed"] != false || len(server.took()) != 2 || time.Since(start) > 5*time.Second {
			t.Errorf("%s: small %v with %s after %s and %d requests", what, a, b, time.Since(start), len(server.took()))
		}
	}
}
