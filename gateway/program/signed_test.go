//go:build linux

package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func reasoned(entry string) string {
	return chunk(`{"content":"","reasoning_details":[` + entry + `]}`)
}

const (
	aSignature = `{"type":"reasoning.text","text":"madeupthought","signature":"madeupsign","index":0}`
	encrypted  = `{"type":"reasoning.encrypted","data":"madeupdata","index":0}`
)

// program begins a session of the program.
func (g *program) beginAs(program, name string) string {
	g.t.Helper()
	p := "made-up-placeholder-" + name + strings.Repeat("0", 20)
	g.send("begin", map[string]any{"placeholder": p, "name": name, "program": program, "models": []string{chatModel}})
	g.begun(name)
	return p
}

func TestSignedReasoningIsReportedOnce(t *testing.T) {
	var s sayer
	g, server, beside := gate(t, "", s.say)
	for what, way := range map[string]behaviour{
		"a signature": func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			streamed(w, reasoned(aSignature), reasoned(encrypted), finished, allDone)
		},
		"encrypted": func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			streamed(w, reasoned(encrypted), finished, allDone)
		},
		"data with no type": func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			streamed(w, reasoned(`{"data":"madeupdata","index":0}`), finished, allDone)
		},
		"an object for the list": func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			streamed(w, chunk(`{"reasoning_details":`+aSignature+`}`), finished, allDone)
		},
		"after plain text": func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			streamed(w, reasoned(`{"type":"reasoning.text","text":"madeupthought","index":0}`), reasoned(`{"type":"reasoning.text","signature":"madeupsign","index":0}`), finished, allDone)
		},
		"no stream": func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			io.WriteString(w, `{"choices":[{"message":{"content":"x","reasoning_details":[`+aSignature+`]}}]}`)
		},
	} {
		s.set(way)
		name := strings.ReplaceAll("signed-"+what, " ", "-")
		p := g.beginAs("opencode", name)
		if r := g.post(p, toChat, aChat); r.err != nil || r.status != 200 || !strings.Contains(r.body, "madeup") {
			t.Errorf("%s: got %+v; want the answer as it came", what, r)
		}
		if e := g.next("signed-reasoning"); len(e) != 1 || e["name"] != name {
			t.Errorf("%s: signed-reasoning %v", what, e)
		}
		g.next("answered")
		before := len(server.took())
		for range 2 {
			r := g.post(p, toChat, aChat)
			if r.status != 403 || !strings.Contains(openAIRefusal(t, r), signedBefore) {
				t.Errorf("%s: a further request: %+v", what, r)
			}
			g.next("refused")
		}
		if n := len(server.took()) - before; n != 0 {
			t.Errorf("%s: %d further requests reached the server", what, n)
		}
		// The session beside it goes on. It is one of pi, which sends the reasoning back.
		if r := g.post(beside, toChat, aChat); r.status != 200 {
			t.Errorf("%s: the session beside it: %+v", what, r)
		}
		g.next("answered")
		if _, kinds := g.finish(name); len(kinds) != 0 {
			t.Errorf("%s: %v before ended", what, kinds)
		}
	}
	if strings.Contains(g.stdout.String(), "madeup") {
		t.Error("a report holds a word of an answer")
	}
}

func TestPlainReasoningIsNot(t *testing.T) {
	var s sayer
	s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		streamed(w, chunk(`{"reasoning":"r","reasoning_content":"\"signature\":\"x\""}`),
			reasoned(`{"type":"reasoning.text","text":"r","format":"unknown","index":0}`),
			reasoned(`{"type":"reasoning.text","text":"r","signature":"","index":0}`),
			reasoned(`{"type":"reasoning.text","text":"r","signature":null,"index":0}`),
			reasoned(`{"type":"reasoning.text","text":"r","data":"","index":0}`),
			reasoned(`{"type":"reasoning.summary","summary":"signature","index":0}`),
			chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"reasoning_details\":[{\"signature\":\"x\"}]}"}}]}`), finished, allDone)
	})
	g, _, _ := gate(t, "", s.say)
	p := g.beginAs("opencode", "plain")
	for range 2 {
		if r := g.post(p, toChat, aChat); r.status != 200 {
			t.Errorf("got %+v", r)
		}
		g.next("answered")
	}
	// At openrouter both programs send it back.
	s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		streamed(w, reasoned(aSignature), reasoned(encrypted), finished, allDone)
	})
	r, _, _ := routed(t, s.say)
	for _, program := range []string{"opencode", "pi"} {
		p := r.beginAs(program, program)
		for range 2 {
			if a := r.post(p, toRouter, aChat); a.status != 200 {
				t.Errorf("%s: got %+v", program, a)
			}
			r.next("answered")
		}
	}
}
