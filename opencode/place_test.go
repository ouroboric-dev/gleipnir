package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// own is a place at an endpoint of the operator's own.
var own = agent.Place{Kind: agent.OwnEndpoint, Model: "qwen3.8-27b", Context: 102400, Output: 32768, Efforts: []string{"low", "off"}, Effort: "low"}

// config is what a test reads of a session's configuration.
type config struct {
	Small    string `json:"small_model"`
	Provider map[string]struct {
		NPM     string         `json:"npm"`
		Options map[string]any `json:"options"`
		Models  map[string]struct {
			ToolCall  bool                          `json:"tool_call"`
			Reasoning bool                          `json:"reasoning"`
			Limit     struct{ Context, Output int } `json:"limit"`
			Options   map[string]any                `json:"options"`
			Variants  map[string]map[string]bool    `json:"variants"`
		} `json:"models"`
	} `json:"provider"`
	Agent map[string]map[string]any `json:"agent"`
}

// sessionAt runs one session at the place, on a host whose every variable has a value, and returns its command.
func sessionAt(t *testing.T, place agent.Place, privacy string) (gungnir.Cmd, config) {
	t.Helper()
	a := agentAt(t, place, agent.Env{Privacy: privacy, Getenv: func(string) string { return "of-the-host" }})
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	tk := task(f, t)
	tk.Model = place.Model
	r, err := a.Run(context.Background(), tk)
	if err != nil {
		t.Fatal(err)
	}
	if want := (gungnir.Usage{InTok: 7, OutTok: 5, CacheTok: 80, Turns: 1}); r.Usage != want {
		t.Errorf("usage = %+v, want %+v: the tokens, and no cost of opencode's own", r.Usage, want)
	}
	run := f.calls[len(f.calls)-1]
	var c config
	if err := json.Unmarshal([]byte(run.Env["OPENCODE_CONFIG_CONTENT"]), &c); err != nil {
		t.Fatal(err)
	}
	return run, c
}

func TestOnePathForEveryEndpoint(t *testing.T) {
	for _, place := range []agent.Place{gpt, own} {
		for _, privacy := range []string{"standard", "strict"} {
			t.Run(place.Kind+"/"+privacy, func(t *testing.T) {
				run, c := sessionAt(t, place, privacy)
				p, ok := c.Provider["endpoint"]
				if !ok || len(c.Provider) != 1 || len(p.Models) != 1 {
					t.Fatalf("providers = %+v, want one, endpoint, with one model", c.Provider)
				}
				if want := map[string]string{schema.EndpointOpenRouter: "@openrouter/ai-sdk-provider", agent.OwnEndpoint: "@ai-sdk/openai-compatible"}[place.Kind]; p.NPM != want {
					t.Errorf("package = %q, want %q", p.NPM, want)
				}
				if want := map[string]any{"baseURL": madeUpGateway.URL, "apiKey": madeUpGateway.Placeholder,
					// opencode waits as long as the session may be silent, and sends no request twice.
					"headerTimeout": false, "chunkTimeout": false}; !reflect.DeepEqual(p.Options, want) {
					t.Errorf("options = %v, want %v", p.Options, want)
				}
				m, ok := p.Models[place.Model]
				if !ok || !m.ToolCall || !m.Reasoning || m.Limit.Context != place.Context || m.Limit.Output != place.Output {
					t.Errorf("models = %+v, want the facts of %+v", p.Models, place)
				}
				ref := "endpoint/" + place.Model
				if got := run.Argv[slices.Index(run.Argv, "-m")+1]; got != ref || c.Small != ref {
					t.Errorf("-m %q, small_model %q; want %q for both", got, c.Small, ref)
				}
				// The strict settings are OpenRouter's own.
				var strict any
				if place.Kind == schema.EndpointOpenRouter && privacy == "strict" {
					strict = map[string]any{"data_collection": "deny", "zdr": true, "allow_fallbacks": false}
				}
				if got := m.Options["provider"]; !reflect.DeepEqual(got, strict) {
					t.Errorf("options.provider = %v, want %v", got, strict)
				}
				for k, v := range run.Env {
					if strings.Contains(v, "of-the-host") {
						t.Errorf("%s holds a value of the host", k)
					}
				}
			})
		}
	}
}

func TestAPlaceThatOpenCodeCannotUse(t *testing.T) {
	for _, kind := range []string{schema.EndpointClaude, "", "another"} {
		p := own
		p.Kind = kind
		if _, err := Spec().Make(agent.Settings{}, p, agent.Env{}); err == nil {
			t.Errorf("an endpoint of the kind %q was accepted", kind)
		}
	}
	if _, err := Spec().Make(agent.Settings{}, gpt, agent.Env{Privacy: "paranoid"}); err == nil {
		t.Error("an unknown privacy level was accepted")
	}
}

func TestNoTaskWithoutAGateway(t *testing.T) {
	refused := func(name string, change func(*gungnir.Task), says string) {
		t.Helper()
		f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
		tk := task(f, t)
		change(&tk)
		_, err := newAgent(t, "standard").Run(context.Background(), tk)
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: err = %v, want one that says %q", name, err, says)
		}
		if len(f.calls) != 0 {
			t.Errorf("%s: %d commands ran", name, len(f.calls))
		}
	}
	refused("no gateway", func(tk *gungnir.Task) { tk.Gateway = nil }, "gateway")
	refused("no address", func(tk *gungnir.Task) { tk.Gateway = &gungnir.SessionGateway{Placeholder: "p"} }, "gateway")
	refused("no placeholder", func(tk *gungnir.Task) { tk.Gateway = &gungnir.SessionGateway{URL: "http://ygg-gateway:8443"} }, "gateway")
	for _, name := range []string{"OPENROUTER_API_KEY", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"} {
		refused(name, func(tk *gungnir.Task) { tk.EnvAllowlist = []string{name} }, name)
	}
}

// TestOneEffort holds what the configuration says of the effort.
func TestOneEffort(t *testing.T) {
	const added = "openai/gpt-5.4" // a model for which opencode adds an effort of its own
	reasoning := func(word string) map[string]any { return map[string]any{"effort": word} }
	for _, c := range []struct {
		kind, model, effort string
		want                map[string]any // the options of the model
	}{
		{schema.EndpointOpenRouter, "qwen/qwen3.8-27b", "low", map[string]any{"reasoning": reasoning("low")}},
		{schema.EndpointOpenRouter, "qwen/qwen3.8-27b", "off", map[string]any{"reasoning": reasoning("none")}},
		{schema.EndpointOpenRouter, "qwen/qwen3.8-27b", "", nil},
		{schema.EndpointOpenRouter, added, "low", map[string]any{"reasoning": reasoning("low"), "reasoningEffort": "low"}},
		{schema.EndpointOpenRouter, added, "off", map[string]any{"reasoning": reasoning("none"), "reasoningEffort": "none"}},
		{schema.EndpointOpenRouter, "google/gemini-3-flash", "low", map[string]any{"reasoning": reasoning("low")}},
		{agent.OwnEndpoint, "qwen3.8-27b", "medium", map[string]any{"reasoningEffort": "medium"}},
		{agent.OwnEndpoint, "qwen3.8-27b", "off", map[string]any{"reasoningEffort": "none"}},
		{agent.OwnEndpoint, "qwen3.8-27b", "", nil},
		{agent.OwnEndpoint, added, "high", map[string]any{"reasoningEffort": "high"}},
	} {
		t.Run(fmt.Sprintf("%s/%s/%q", c.kind, c.model, c.effort), func(t *testing.T) {
			place := agent.Place{Kind: c.kind, Model: c.model, Context: 100000, Output: 8000, Effort: c.effort}
			if c.effort != "" {
				place.Efforts = []string{c.effort}
			}
			_, conf := sessionAt(t, place, "standard")
			m := conf.Provider["endpoint"].Models[c.model]
			if len(m.Options)+len(c.want) > 0 && !reflect.DeepEqual(m.Options, c.want) {
				t.Errorf("options = %v, want %v", m.Options, c.want)
			}
			off := map[string]map[string]bool{}
			for _, v := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "thinking"} {
				off[v] = map[string]bool{"disabled": true}
			}
			if !maps.EqualFunc(m.Variants, off, maps.Equal) {
				t.Errorf("variants = %v, want each off", m.Variants)
			}
			if conf.Agent["title"]["disable"] != true {
				t.Errorf("agent = %v: the request for a title is not off", conf.Agent)
			}
		})
	}
	for _, p := range []agent.Place{
		{Kind: schema.EndpointOpenRouter, Model: added},
		{Kind: schema.EndpointOpenRouter, Model: "google/gemini-3-flash"},
		{Kind: agent.OwnEndpoint, Model: added},
	} {
		p.Context, p.Output = 100000, 8000
		if _, err := Spec().Make(agent.Settings{}, p, agent.Env{}); err == nil || !strings.Contains(err.Error(), "efforts") || !strings.Contains(err.Error(), p.Model) {
			t.Errorf("%s at %s with no efforts: err = %v, want one that asks for them", p.Model, p.Kind, err)
		}
	}
}

// The turn cap and the title are both settings of agents: neither takes the other's place.
func TestTheTitleIsOffInASessionWithATurnCap(t *testing.T) {
	tk := task(&fake{}, t)
	tk.MaxTurns = 20
	raw, err := newAgent(t, "standard").ConfigJSON(tk)
	if err != nil {
		t.Fatal(err)
	}
	var c config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if c.Agent["build"]["steps"] != 20.0 || c.Agent["title"]["disable"] != true {
		t.Errorf("agent = %v", c.Agent)
	}
}
