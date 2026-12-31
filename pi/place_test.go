package pi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// started is what pi is given for one session.
type started struct {
	argv     []string
	env      map[string]string
	provider providerEntry
	compat   compatEntry
	model    modelEntry
}

// sessionAt runs one session at the place, on a host whose every variable has a value. It fails unless models.json holds
// one provider, by our name for it, and one model.
func sessionAt(t *testing.T, place agent.Place, privacy string) started {
	t.Helper()
	f := &fake{stdout: fixture(t, "stream-text.jsonl")}
	tk := task(f, t)
	tk.Model = place.Model
	r, err := agentAt(t, place, agent.Env{Privacy: privacy, Getenv: func(string) string { return "of-the-host" }}).Run(context.Background(), tk)
	if err != nil {
		t.Fatal(err)
	}
	if u := r.Usage; u.OutTok == 0 || u.CostUSD != 0 || u.CostEstimated {
		t.Errorf("usage = %+v, want tokens, and no cost of pi's own", u)
	}
	run := f.calls[len(f.calls)-1]
	var m modelsFile
	if err := json.Unmarshal([]byte(run.Env[modelsVar]), &m); err != nil {
		t.Fatal(err)
	}
	p, ok := m.Providers["endpoint"]
	if !ok || len(m.Providers) != 1 || len(p.Models) != 1 {
		t.Fatalf("models.json = %s, want one provider, endpoint, with one model", run.Env[modelsVar])
	}
	return started{argv: run.Argv, env: run.Env, provider: p, compat: p.Compat, model: p.Models[0]}
}

func TestOnePathForEveryEndpoint(t *testing.T) {
	for _, place := range []agent.Place{own, atOpenRouter} {
		for _, privacy := range []string{"standard", "strict"} {
			t.Run(place.Kind+"/"+privacy, func(t *testing.T) {
				s := sessionAt(t, place, privacy)
				if p := s.provider; p.API != "openai-completions" || p.BaseURL != madeUpGateway.URL || p.APIKey != madeUpGateway.Placeholder {
					t.Errorf("provider = %+v, want the general one with the gateway's address and the placeholder", p)
				}
				if m := s.model; m.ID != place.Model || !m.Reasoning || m.ContextWindow != place.Context || m.MaxTokens != place.Output {
					t.Errorf("model = %+v, want the facts of %+v", m, place)
				}
				if c := s.compat; c.SupportsDeveloperRole || c.SupportsStore || c.MaxTokensField != "max_tokens" {
					t.Errorf("compat = %+v", c)
				}
				if got, want := flagValue(s.argv, "--model"), "endpoint/"+place.Model; got != want {
					t.Errorf("--model = %q, want %q", got, want)
				}
				for k, v := range s.env {
					if strings.Contains(v, "of-the-host") {
						t.Errorf("%s holds a value of the host", k)
					}
				}
			})
		}
	}
}

func TestNoTaskWithoutAGateway(t *testing.T) {
	for name, g := range map[string]*gungnir.SessionGateway{
		"no gateway": nil, "no address": {Placeholder: "p"}, "no placeholder": {URL: "http://ygg-gateway:8443"},
	} {
		f := &fake{stdout: fixture(t, "stream-text.jsonl")}
		tk := task(f, t)
		tk.Gateway = g
		if _, err := ownAgent(t).Run(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "gateway") {
			t.Errorf("%s: err = %v, want one that names the gateway", name, err)
		}
		if len(f.calls) != 0 {
			t.Errorf("%s: %d commands ran", name, len(f.calls))
		}
	}
}

func TestTheFactsOfTheMaker(t *testing.T) {
	for _, c := range []struct {
		model     string
		reasoning bool
		cache     string
		shown     bool
	}{
		{"deepseek/deepseek-v4-flash", true, "", true},
		{"anthropic/claude-sonnet-5", false, "anthropic", true},
		{"claude-sonnet-5", false, "anthropic", true},
		{"qwen/qwen3.8-27b", false, "", true},
		{"qwen3.8-27b", false, "", false},
	} {
		for _, kind := range []string{schema.EndpointOpenRouter, agent.OwnEndpoint} {
			place := agent.Place{Kind: kind, Model: c.model, Context: 100000, Output: 8000}
			got := sessionAt(t, place, "").compat
			if got.ReasoningInEveryAnswer != c.reasoning || got.CacheControlFormat != c.cache {
				t.Errorf("%s at %s: compat = %+v, want reasoning %v and cache marks %q", c.model, kind, got, c.reasoning, c.cache)
			}
			remarks := Spec().Remarks(place)
			if c.shown && len(remarks) != 0 || !c.shown && (len(remarks) != 1 || !strings.Contains(remarks[0], c.model+" shows no maker")) {
				t.Errorf("%s at %s: remarks = %q", c.model, kind, remarks)
			}
		}
	}
}

// TestOneEffort holds what pi is told of the effort: the level, the format, whether an effort is sent at all, and the
// word for the level off.
func TestOneEffort(t *testing.T) {
	for _, c := range []struct {
		kind, effort  string
		level, format string
		sent          bool
		off           string
	}{
		{schema.EndpointOpenRouter, "low", "low", "openrouter", true, ""},
		{schema.EndpointOpenRouter, "off", "off", "openrouter", true, "none"},
		{schema.EndpointOpenRouter, "", "off", "openai", false, ""},
		{agent.OwnEndpoint, "high", "high", "openai", true, ""},
		{agent.OwnEndpoint, "off", "off", "openai", true, "none"},
		{agent.OwnEndpoint, "", "off", "openai", false, ""},
	} {
		place := agent.Place{Kind: c.kind, Model: "m", Context: 100000, Output: 8000, Effort: c.effort}
		if c.effort != "" {
			place.Efforts = []string{c.effort}
		}
		s := sessionAt(t, place, "")
		if level := flagValue(s.argv, "--thinking"); level != c.level || s.compat.ThinkingFormat != c.format || s.compat.SupportsReasoningEffort != c.sent || s.model.ThinkingLevelMap["off"] != c.off {
			t.Errorf("effort %q at %s: --thinking %q, compat %+v, levels %v; want %+v", c.effort, c.kind, level, s.compat, s.model.ThinkingLevelMap, c)
		}
	}
}
