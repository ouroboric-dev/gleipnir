package main

import (
	"encoding/json"
	"math"
	"strconv"
)

// tokens are those that the endpoint counted. Input holds the cached ones and those that were written to its cache.
type tokens struct {
	Input      int64 `json:"input"`
	Cached     int64 `json:"cached"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
}

// spent is what an answer of openai cost, as the endpoint reported it. What it did not say, or said in no form that is
// known, is null, and never 0.
type spent struct {
	Tokens *tokens  `json:"tokens"`
	Cost   *float64 `json:"cost"` // in dollars
}

func (s *spent) add(o *spent) {
	if o == nil {
		return
	}
	if o.Tokens != nil {
		if s.Tokens == nil {
			s.Tokens = &tokens{}
		}
		s.Tokens.Input += o.Tokens.Input
		s.Tokens.Cached += o.Tokens.Cached
		s.Tokens.CacheWrite += o.Tokens.CacheWrite
		s.Tokens.Output += o.Tokens.Output
	}
	if o.Cost != nil {
		if s.Cost == nil {
			s.Cost = new(float64)
		}
		*s.Cost += *o.Cost
	}
}

// failure is an error inside an answer that began well. Code is null when it holds none.
type failure struct {
	Code *int `json:"code"`
}

// account reads the figures and the errors of an answer of openai, and whether it holds signed reasoning. It keeps
// nothing else of it. It looks at the fields of the protocol alone: what a model writes is a text in them.
type account struct {
	signed  func() // called when signed reasoning is there
	reason  bool   // a finish_reason came
	answers bool   // a choice came
	spent   spent
	badCost bool // a cost came that is none
	failed  *failure
}

// read takes an object of the answer: the whole of it, or a piece of a stream.
func (a *account) read(v map[string]any) {
	if usage, ok := v["usage"].(map[string]any); ok {
		a.usage(usage)
	}
	if isError(v["error"]) {
		a.fail(v["error"])
	}
	choices, _ := v["choices"].([]any)
	for _, c := range choices {
		m, ok := c.(map[string]any)
		a.answers = a.answers || ok
		reason, _ := m["finish_reason"].(string)
		a.reason = a.reason || reason != ""
		if isError(m["error"]) || reason == "error" {
			a.fail(m["error"])
		}
	}
	if isSigned(v) {
		a.signed()
	}
}

// isError says whether v, the value of a field error, is one: some servers write an empty one into each good piece.
func isError(v any) bool { return v != nil && v != "" && v != false }

// usage takes a usage. Some servers send one with each piece, which counts all so far: the largest is the answer's.
func (a *account) usage(u map[string]any) {
	in, okIn := tokenCount(u["prompt_tokens"])
	out, okOut := tokenCount(u["completion_tokens"])
	if t := a.spent.Tokens; okIn && okOut && (t == nil || in+out >= t.Input+t.Output) {
		details, _ := u["prompt_tokens_details"].(map[string]any)
		cached, _ := tokenCount(details["cached_tokens"])
		written, _ := tokenCount(details["cache_write_tokens"])
		if cached+written > in {
			cached, written = 0, 0 // so that all of them have the full price
		}
		a.spent.Tokens = &tokens{Input: in, Cached: cached, CacheWrite: written, Output: out}
	}
	if u["cost"] == nil {
		return
	}
	cost, ok := amount(u["cost"])
	details, _ := u["cost_details"].(map[string]any)
	upstream, there := amount(details["upstream_inference_cost"])
	switch own := u["is_byok"]; own {
	case false:
	case nil: // a cost of 0 may then be the fee alone
		ok = ok && (cost > 0 || upstream == 0)
	case true: // with a key of the operator's own there, cost is the fee alone
		cost, ok = cost+upstream, ok && there
	default:
		ok = false
	}
	a.badCost = a.badCost || !ok
	if a.badCost {
		a.spent.Cost = nil
	} else if a.spent.Cost == nil || cost > *a.spent.Cost {
		a.spent.Cost = &cost
	}
}

// fail keeps the first code of an error.
func (a *account) fail(v any) {
	if a.failed == nil {
		a.failed = &failure{}
	}
	m, _ := v.(map[string]any)
	var text string
	switch c := m["code"].(type) {
	case json.Number:
		text = c.String()
	case string:
		text = c
	}
	if n, err := strconv.Atoi(text); a.failed.Code == nil && err == nil && n >= 400 && n <= 599 {
		a.failed.Code = &n
	}
}

// What no answer can cost or hold. A number above it is none.
const (
	maxCost   = 1e6
	maxTokens = 1e12
)

// amount reads a number of dollars.
func amount(v any) (dollars float64, ok bool) { return number(v, maxCost) }

// number reads a number from 0 to most. It is 0 for what is none.
func number(v any, most float64) (f float64, ok bool) {
	if n, is := v.(json.Number); is {
		if f, err := n.Float64(); err == nil && f >= 0 && f <= most {
			return math.Abs(f), true // since -0 is a number too
		}
	}
	return f, ok
}

// tokenCount reads a number of tokens. It is 0 for what is none.
func tokenCount(v any) (n int64, ok bool) {
	if f, is := number(v, maxTokens); is && f == math.Trunc(f) {
		n, ok = int64(f), true
	}
	return n, ok
}

// isSigned says whether v holds signed reasoning: an entry of reasoning_details with a signature or with data,
// which is encrypted.
func isSigned(v any) bool {
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			if isSigned(item) {
				return true
			}
		}
	case map[string]any:
		for name, item := range v {
			if name == "reasoning_details" {
				entries, ok := item.([]any)
				if !ok {
					entries = []any{item}
				}
				for _, e := range entries {
					m, _ := e.(map[string]any)
					s, d := m["signature"], m["data"]
					if s != nil && s != "" || d != nil && d != "" || m["type"] == "reasoning.encrypted" {
						return true
					}
				}
			}
			if isSigned(item) {
				return true
			}
		}
	}
	return false
}
