package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync/atomic"
	"time"
)

// The small request is the gateway's own (R20). ygg asks for it before a run's first session, over the pipe, and a 401 to
// a session is confirmed by it (reject.go). Nothing of it comes from a session but the name of the session's model.

const (
	smallTime  = 5 * time.Minute // for one that ygg asks for: a server may load a model first
	againAfter = 5 * time.Second // between two tries
)

const aRouter = "a model's name that lets the provider choose"

// small is what a small request came to, and the line that says it.
type small struct {
	Model   string   `json:"model"`
	Program string   `json:"program"`
	Effort  string   `json:"effort"`
	Passed  bool     `json:"passed"`           // a 200 came, with one whole answer that holds no error
	Status  int      `json:"status,omitempty"` // none when no answer came
	Failed  *failure `json:"error,omitempty"`  // inside an answer with a 2xx
	// Size and Spent are of openai alone, and only when a request was sent. Spent is the sum of all tries.
	Size     int    `json:"size,omitempty"`
	Spent    *spent `json:"spent,omitempty"`
	Signed   bool   `json:"signed_reasoning,omitempty"` // which the program would not send back
	Confirms bool   `json:"confirms,omitempty"`         // a 401 to a session, and no line asked for it
	Refused  string `json:"refused,omitempty"`          // why nothing was sent
}

// askSmall takes the line that asks for a small request. They go one after the other, beside the reader of the input.
func (g *gateway) askSmall(v any) string {
	m, err := keyed(v, "small", "model", "program", "effort")
	model, _ := m["model"].(string)
	program, _ := m["program"].(string)
	effort, ok := m["effort"].(string)
	if err != nil || !isName(model) || !slices.Contains(programs[g.endpoint.kind], program) || !ok || effort != "" && !word(effort, 32) {
		return badLine
	}
	go func() {
		g.asking.Lock()
		defer g.asking.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), shorten(smallOverride, smallTime))
		defer cancel()
		all, last := &spent{}, small{}
		for {
			a := g.small(ctx, model, program, effort)
			all.add(a.Spent)
			if a.Spent != nil && a.Status < 400 && *a.Spent == (spent{}) {
				all = &spent{} // the figures of the tries before are none of one that may have cost more
			}
			if a.Status == http.StatusTooManyRequests || a.Status == http.StatusServiceUnavailable {
				last = a
				select {
				case <-time.After(shorten(againOverride, againAfter)):
					if ctx.Err() == nil {
						continue
					}
				case <-ctx.Done():
				}
			}
			if a.Status == 0 && last.Status != 0 {
				a = last // the time cut this try, or the server is gone: what it said before is the reason
			}
			if a.Spent != nil {
				a.Spent = all
			}
			g.report("small", a)
			return
		}
	}()
	return ""
}

// small sends one small request. For claude it counts the tokens of one word, which costs nothing. For openai it is one
// word and one tool, since every session has tools, and the least answer that the endpoint gives.
func (g *gateway) small(ctx context.Context, model, program, effort string) small {
	a := small{Model: model, Program: program, Effort: effort}
	if g.endpoint.kind != kindClaude && choosesModel(g.endpoint.kind, model) { // as the check of each session's requests
		a.Refused = aRouter
		return a
	}
	claude, lists, target := g.endpoint.kind == kindClaude, g.listsOf(program), pathChat
	body := map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "hi"}}}
	if claude {
		target = pathCount + "?beta=true"
	} else {
		body["tools"] = json.RawMessage(`[{"type":"function","function":{"name":"note","description":"Write a note.",` +
			`"parameters":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}}]`)
		body["max_tokens"] = 1
		if effort != "" {
			body["reasoning_effort"] = effort
		}
	}
	if g.endpoint.kind == kindOpenRouter {
		body["max_tokens"] = 16 // some models there take no less
		body["usage"] = map[string]bool{"include": true}
		if delete(body, "reasoning_effort"); effort != "" {
			body["reasoning"] = map[string]string{"effort": effort}
		}
		if g.endpoint.strict {
			body["provider"] = map[string]any{"data_collection": "deny", "zdr": true, "allow_fallbacks": false}
		}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return a
	}
	var sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Store(true) }})
	req, err := g.request(ctx, target, b)
	if err != nil {
		return a
	}
	req.Header.Set("User-Agent", "ygg-gateway")
	if claude {
		req.Header.Set("Anthropic-Version", "2023-06-01")
		req.Header.Set("Anthropic-Beta", lists.oauth(pathCount))
	}
	res, err := g.way().RoundTrip(req)
	if !claude && sent.Load() {
		a.Size, a.Spent = len(b), &spent{}
	}
	if err != nil {
		return a
	}
	defer res.Body.Close()
	a.Status = res.StatusCode
	if badHeader(g.endpoint.credential, res.Header) != "" {
		return a
	}
	figures := &account{signed: func() { a.Signed = !claude && (lists == nil || !lists.signed) }}
	well := a.Status/100 == 2
	why, ended := g.relay(res, figures, well, func([]byte) error { return nil })
	if well {
		a.Failed = figures.failed
	}
	if why == "" && ended {
		a.Passed = a.Status == http.StatusOK && a.Failed == nil && (claude || figures.answers)
		if !claude {
			a.Spent = &figures.spent
		}
	}
	return a
}
