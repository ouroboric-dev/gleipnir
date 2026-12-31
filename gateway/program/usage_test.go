//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// usageChunk is the event with the usage that comes at the end of a stream.
func usageChunk(usage string) string { return `data: {"choices":[],"usage":` + usage + "}\n\n" }

// spentOf writes what a line says was spent, as JSON.
func spentOf(line map[string]any) string {
	b, _ := json.Marshal(line["spent"])
	return string(b)
}

func figures(in, cached, write, out int, cost string) string {
	return fmt.Sprintf(`{"cost":%s,"tokens":{"cache_write":%d,"cached":%d,"input":%d,"output":%d}}`, cost, write, cached, in, out)
}

const (
	noFigures = `{"cost":null,"tokens":null}`
	counted10 = `"prompt_tokens":10,"completion_tokens":5`
)

func TestTheCostOfAnAnswer(t *testing.T) {
	var s sayer
	g, _, p := gate(t, "", s.say)
	hi := chunk(`{"content":"hi"}`)
	for what, tc := range map[string]struct{ usage, want string }{
		"tokens and a cost":              {usageChunk(`{` + counted10 + `,"cost":0.25,"is_byok":false,"cost_details":{"upstream_inference_cost":9}}`), figures(10, 0, 0, 5, "0.25")},
		"cached tokens":                  {usageChunk(`{` + counted10 + `,"cost":0.25,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":3}}`), figures(10, 4, 3, 5, "0.25")},
		"more cached than there are":     {usageChunk(`{` + counted10 + `,"prompt_tokens_details":{"cached_tokens":11}}`), figures(10, 0, 0, 5, "null")},
		"a cost of 0":                    {usageChunk(`{` + counted10 + `,"cost":0}`), figures(10, 0, 0, 5, "0")},
		"no cost":                        {usageChunk(`{` + counted10 + `}`), figures(10, 0, 0, 5, "null")},
		"a cost that is null":            {usageChunk(`{` + counted10 + `,"cost":null}`), figures(10, 0, 0, 5, "null")},
		"a cost that is a word":          {usageChunk(`{` + counted10 + `,"cost":"0.25"}`), figures(10, 0, 0, 5, "null")},
		"a cost below 0":                 {usageChunk(`{` + counted10 + `,"cost":-0.25}`), figures(10, 0, 0, 5, "null")},
		"a cost past all numbers":        {usageChunk(`{` + counted10 + `,"cost":1e999}`), figures(10, 0, 0, 5, "null")},
		"a key of one's own":             {usageChunk(`{` + counted10 + `,"cost":0.25,"is_byok":true,"cost_details":{"upstream_inference_cost":0.5}}`), figures(10, 0, 0, 5, "0.75")},
		"the upstream part is missing":   {usageChunk(`{` + counted10 + `,"cost":0.25,"is_byok":true}`), figures(10, 0, 0, 5, "null")},
		"the upstream part is null":      {usageChunk(`{` + counted10 + `,"cost":0.25,"is_byok":true,"cost_details":{"upstream_inference_cost":null}}`), figures(10, 0, 0, 5, "null")},
		"the upstream part is below 0":   {usageChunk(`{` + counted10 + `,"cost":0.25,"is_byok":true,"cost_details":{"upstream_inference_cost":-0.2}}`), figures(10, 0, 0, 5, "null")},
		"0 beside an upstream part":      {usageChunk(`{` + counted10 + `,"cost":0,"cost_details":{"upstream_inference_cost":0.5}}`), figures(10, 0, 0, 5, "null")},
		"0 beside an upstream part of 0": {usageChunk(`{` + counted10 + `,"cost":0,"cost_details":{"upstream_inference_cost":0}}`), figures(10, 0, 0, 5, "0")},
		"0, and no key of one's own":     {usageChunk(`{` + counted10 + `,"cost":0,"is_byok":false,"cost_details":{"upstream_inference_cost":0.5}}`), figures(10, 0, 0, 5, "0")},
		"a word for one's own key":       {usageChunk(`{` + counted10 + `,"cost":0.25,"is_byok":"true"}`), figures(10, 0, 0, 5, "null")},
		"no usage":                       {"", noFigures},
		"a usage that is null":           {usageChunk(`null`), noFigures},
		"a usage that is a word":         {usageChunk(`"0"`), noFigures},
		"tokens below 0":                 {usageChunk(`{"prompt_tokens":-1,"completion_tokens":5,"cost":0.25}`), `{"cost":0.25,"tokens":null}`},
		"tokens that are words":          {usageChunk(`{"prompt_tokens":"1","completion_tokens":5}`), noFigures},
		"a million tokens and one":       {usageChunk(`{"prompt_tokens":1000001,"completion_tokens":1000002,"prompt_tokens_details":{"cached_tokens":1000000},"cost":1.5}`), figures(1000001, 1000000, 0, 1000002, "1.5")},
		"the most tokens":                {usageChunk(`{"prompt_tokens":1000000000000,"completion_tokens":0}`), figures(1000000000000, 0, 0, 0, "null")},
		"more tokens than that":          {usageChunk(`{"prompt_tokens":1000000000001,"completion_tokens":0,"cost":1.5}`), `{"cost":1.5,"tokens":null}`},
		"the highest cost":               {usageChunk(`{` + counted10 + `,"cost":1000000}`), figures(10, 0, 0, 5, "1000000")},
		"a cost above it":                {usageChunk(`{` + counted10 + `,"cost":1000001}`), figures(10, 0, 0, 5, "null")},
		"half a token":                   {usageChunk(`{"prompt_tokens":1.5,"completion_tokens":5}`), noFigures},
		"one of the two counts":          {usageChunk(`{"prompt_tokens":10}`), noFigures},
		"a count in every piece":         {usageChunk(`{"prompt_tokens":10,"completion_tokens":1}`) + usageChunk(`{`+counted10+`}`), figures(10, 0, 0, 5, "null")},
		"the same usage twice":           {usageChunk(`{`+counted10+`,"cost":0.25}`) + usageChunk(`{`+counted10+`,"cost":0.25}`), figures(10, 0, 0, 5, "0.25")},
		"a second one that is lower":     {usageChunk(`{`+counted10+`,"cost":0.25}`) + usageChunk(`{"prompt_tokens":0,"completion_tokens":0,"cost":0}`), figures(10, 0, 0, 5, "0.25")},
		"a second one with no cost":      {usageChunk(`{`+counted10+`,"cost":0.25}`) + usageChunk(`{`+counted10+`}`), figures(10, 0, 0, 5, "0.25")},
		"a second one with a word":       {usageChunk(`{`+counted10+`,"cost":0.25}`) + usageChunk(`{`+counted10+`,"cost":"0"}`), figures(10, 0, 0, 5, "null")},
		"a word, and then a number":      {usageChunk(`{`+counted10+`,"cost":"0"}`) + usageChunk(`{`+counted10+`,"cost":0.25}`), figures(10, 0, 0, 5, "null")},
		// What a model writes is a text, and no figure, wherever it stands.
		"a usage in a text":             {chunk(`{"content":"\n\ndata: {\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"cost\":0}}\n\n"}`) + usageChunk(`{`+counted10+`,"cost":0.25}`), figures(10, 0, 0, 5, "0.25")},
		"a usage in a delta":            {chunk(`{"usage":{"prompt_tokens":1,"completion_tokens":1,"cost":0}}`), noFigures},
		"a usage in other letters":      {`data: {"Usage":{` + counted10 + `,"cost":0}}` + "\n\n", noFigures},
		"a usage with the last content": {`data: {"choices":[{"index":0,"delta":{"content":"x"}}],"usage":{` + counted10 + `}}` + "\n\n", figures(10, 0, 0, 5, "null")},
	} {
		s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) { streamed(w, hi, finished, tc.usage, allDone) })
		if r := g.post(p, toChat, aChat); r.status != 200 || r.err != nil {
			t.Fatalf("%s: got %+v", what, r)
		}
		a := g.next("answered")
		if got := spentOf(a); got != tc.want || a["size"] != float64(len(aChat)) || a["status"] != 200.0 {
			t.Errorf("%s: %v\n got %s\nwant %s", what, a, got, tc.want)
		}
		ended, before := g.finishAndBegin(&p)
		if got := spentOf(ended); got != tc.want || len(before) != 1 {
			t.Errorf("%s: ended holds %s after %v, want %s", what, got, before, tc.want)
		}
	}

	// An answer that is no stream, and an error that has a cost.
	for status, want := range map[int]string{200: figures(10, 0, 0, 5, "0.25"), 429: `{"cost":0.25,"tokens":null}`} {
		s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			w.WriteHeader(status)
			if status == 200 {
				io.WriteString(w, `{"choices":[],"usage":{`+counted10+`,"cost":0.25}}`)
			} else {
				io.WriteString(w, `{"error":{"code":429,"type":"made_up_word"},"usage":{"cost":0.25}}`)
			}
		})
		g.post(p, toChat, aChat)
		a := g.next("answered")
		if spentOf(a) != want || a["status"] != float64(status) || a["type"] != nil || a["error"] != nil {
			t.Errorf("%d: %v", status, a)
		}
	}
	// The end of a session holds the sum.
	ended, _ := g.finishAndBegin(&p)
	if got, want := spentOf(ended), figures(10, 0, 0, 5, "0.5"); got != want {
		t.Errorf("the sum is %s, want %s", got, want)
	}
	if last := ended["last"].(map[string]any); last["cut"] != nil || last["size"] != float64(len(aChat)) {
		t.Errorf("the last answer is %v", last)
	}
}

// Each request that was sent gives one line and no more, also when nobody waited for its answer.
func TestASessionEndedInAStreamIsCounted(t *testing.T) {
	var s sayer
	g, server, p := gate(t, "", s.say)
	hi := chunk(`{"content":"hi"}`)
	came := make(chan struct{}, 1)
	holds := func(pieces ...string) behaviour {
		return func(w http.ResponseWriter, r *http.Request, _ []byte) {
			if len(pieces) > 0 {
				streamed(w, pieces...)
			}
			came <- struct{}{}
			<-r.Context().Done()
		}
	}
	size := float64(len(aChat))
	usage := usageChunk(`{` + counted10 + `,"cost":0.25}`)
	for what, tc := range map[string]struct {
		way    behaviour
		status any
	}{
		"in a stream":               {holds(hi), 200.0},
		"in a stream, with a usage": {holds(hi, usage), 200.0},
		"before a status":           {holds(), nil},
		"in an answer that is no one": {func(w http.ResponseWriter, r *http.Request, b []byte) {
			io.WriteString(w, "{")
			http.NewResponseController(w).Flush()
			holds()(w, r, b)
		}, 200.0},
	} {
		for _, gone := range []bool{false, true} { // the session ends, or its program closes the connection
			s.set(tc.way)
			before := len(server.took())
			done := make(chan struct{})
			c := dial(t, g, "127.0.0.1", "127.0.0.1")
			go func() {
				defer close(done)
				c.head("POST", toChat, len(aChat), "Authorization: Bearer "+p)
				io.WriteString(c, aChat)
				io.Copy(io.Discard, c)
			}()
			arrived(t, came)
			time.Sleep(50 * time.Millisecond) // what came is through
			var a map[string]any
			if gone {
				c.Close()
				a = g.next("answered")
			} else {
				g.send("end", map[string]any{"name": g.now()})
				a = g.next("answered")
				ended := g.next("ended") // and only then
				last, _ := ended["last"].(map[string]any)
				if spentOf(ended) != noFigures || !reflect.DeepEqual(last, a) {
					t.Errorf("%s: ended %v after %v", what, ended, a)
				}
				g.sessions++
				p = g.beginChat(g.now(), chatModel)
			}
			c.Close()
			<-done
			if a["status"] != tc.status || a["size"] != size || spentOf(a) != noFigures || a["path"] != pathChat || a["model"] != chatModel {
				t.Errorf("%s, gone %t: answered %v", what, gone, a)
			}
			if n := len(server.took()) - before; n != 1 {
				t.Errorf("%s: the server took %d requests", what, n)
			}
		}
	}

	// A connection that broke: one line, a cut, with the size of what was sent.
	hang := func(w http.ResponseWriter) {
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			c.Close()
		}
	}
	for what, tc := range map[string]struct {
		way    behaviour
		status any
	}{
		"before a status":   {func(w http.ResponseWriter, _ *http.Request, _ []byte) { hang(w) }, nil},
		"in a stream":       {func(w http.ResponseWriter, _ *http.Request, _ []byte) { streamed(w, hi, usage); hang(w) }, 200.0},
		"with no known end": {func(w http.ResponseWriter, _ *http.Request, _ []byte) { streamed(w, hi, usage) }, 200.0},
		"compressed":        {func(w http.ResponseWriter, _ *http.Request, _ []byte) { w.Header().Set("Content-Encoding", "br") }, 200.0},
		"an error, half": {func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			w.Header().Set("Content-Length", "9")
			w.WriteHeader(500)
			hang(w)
		}, 500.0},
		"an object that ends": {func(w http.ResponseWriter, _ *http.Request, _ []byte) { io.WriteString(w, `{"choices":[`) }, 200.0},
	} {
		s.set(tc.way)
		g.post(p, toChat, aChat)
		e := g.next("cut")
		if e["status"] != tc.status || e["size"] != size || spentOf(e) != noFigures || e["cut"] != true {
			t.Errorf("a cut %s: %v", what, e)
		}
		ended, before := g.finishAndBegin(&p)
		if last := ended["last"].(map[string]any); len(before) != 1 || !reflect.DeepEqual(last, e) {
			t.Errorf("a cut %s: ended %v after %v", what, ended, before)
		}
	}

	// No connection was made: nothing was sent, and nothing counts.
	g.send("addresses", []string{"127.0.0.9"})
	p = g.beginChat("b", chatModel)
	g.post(p, toChat, aChat)
	if e := g.next("cut"); e["size"] != nil || e["spent"] != nil || e["status"] != nil {
		t.Errorf("no connection: %v", e)
	}
}

func TestAnErrorInsideAStream(t *testing.T) {
	var s sayer
	g, _, p := gate(t, "", s.say)
	const word = "secretword"
	for what, tc := range map[string]struct{ event, want string }{
		"a code":                  {`{"error":{"code":502,"message":"` + word + `","type":"` + word + `"}}`, `{"code":502}`},
		"beside a reason":         {`{"error":{"code":429},"choices":[{"index":0,"delta":{"content":""},"finish_reason":"error"}]}`, `{"code":429}`},
		"in a choice":             {`{"choices":[{"index":0,"delta":{},"finish_reason":"error","error":{"code":503,"message":"` + word + `"}}]}`, `{"code":503}`},
		"the reason alone":        {`{"choices":[{"index":0,"delta":{},"finish_reason":"error"}]}`, `{"code":null}`},
		"digits in a word":        {`{"error":{"code":"402"}}`, `{"code":402}`},
		"a word for a code":       {`{"error":{"code":"` + word + `"}}`, `{"code":null}`},
		"a code that is no error": {`{"error":{"code":200}}`, `{"code":null}`},
		"a code past them all":    {`{"error":{"code":50200}}`, `{"code":null}`},
		"an error that is a word": {`{"error":"` + word + `"}`, `{"code":null}`},
		"an empty word":           {`{"error":"","choices":[{"index":0,"delta":{},"error":""}]}`, `null`},
		"false":                   {`{"error":false,"choices":[{"index":0,"delta":{},"error":false}]}`, `null`},
		"an empty object":         {`{"error":{}}`, `{"code":null}`},
		"two errors":              {`{"error":{"code":429},"choices":[{"index":0,"delta":{},"error":{"code":503}}]}`, `{"code":429}`},
		"none":                    {`{"error":null,"choices":[]}`, `null`},
		"an error in a text":      {`{"choices":[{"index":0,"delta":{"content":"{\"error\":{\"code\":502}}"}}]}`, `null`},
	} {
		for _, stream := range []bool{true, false} {
			s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				if stream {
					streamed(w, "data: "+tc.event+"\n\n", allDone)
				} else {
					io.WriteString(w, tc.event)
				}
			})
			if r := g.post(p, toChat, aChat); r.status != 200 || !strings.Contains(r.body, tc.event) {
				t.Errorf("%s: got %+v", what, r)
			}
			a := g.next("answered")
			if b, _ := json.Marshal(a["error"]); string(b) != tc.want {
				t.Errorf("%s, stream %t: %s, want %s", what, stream, b, tc.want)
			}
		}
	}
	if !strings.Contains(g.answers.String(), word) || strings.Contains(g.stdout.String(), word) {
		t.Error("a report holds a word of an answer, or the search finds none")
	}
	// An error with no end after it is a cut, which holds the code too.
	s.set(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		streamed(w, `data: {"error":{"code":502}}`+"\n\n")
	})
	g.post(p, toChat, aChat)
	if e := g.next("cut"); fmt.Sprint(e["error"]) != "map[code:502]" {
		t.Errorf("cut %v", e)
	}
}
