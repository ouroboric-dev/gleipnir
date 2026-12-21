package pi

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

const orModel = "openrouter/openai/gpt-4o-mini"

// orKey is a fake value: no test needs a real key.
const orKey = "or-key-secret"

func orConfig() Config {
	return Config{Getenv: func(k string) string { return map[string]string{KeyVar: orKey}[k] }}
}

func orAgent(t *testing.T, cfg Config) *Agent {
	t.Helper()
	a, err := New(orModel, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func orCommand(t *testing.T, a *Agent, mod func(*gungnir.Task)) (gungnir.Task, string, map[string]string, []string) {
	t.Helper()
	tk := task(&fake{}, t)
	tk.Model = orModel
	if mod != nil {
		mod(&tk)
	}
	cmd, err := newDriver(a, tk).Command(tk)
	if err != nil {
		t.Fatal(err)
	}
	return tk, cmd.Env[modelsVar], cmd.Env, cmd.Argv
}

func flagValue(argv []string, flag string) string {
	i := slices.Index(argv, flag)
	if i < 0 || i+1 >= len(argv) {
		return ""
	}
	return argv[i+1]
}

func TestOpenRouterCommand(t *testing.T) {
	for _, c := range []struct{ reasoning, thinking string }{{"", "high"}, {"low", "low"}, {"medium", "medium"}, {"high", "high"}, {"off", "off"}} {
		cfg := orConfig()
		cfg.Reasoning = c.reasoning
		_, _, _, argv := orCommand(t, orAgent(t, cfg), nil)
		if got := flagValue(argv, "--model"); got != orModel {
			t.Errorf("reasoning %q: --model = %q, want %q", c.reasoning, got, orModel)
		}
		if got := flagValue(argv, "--thinking"); got != c.thinking {
			t.Errorf("reasoning %q: --thinking = %q, want %q", c.reasoning, got, c.thinking)
		}
		if got := flagValue(argv, "--tools"); got != "read,bash,edit,write,grep,find,ls" {
			t.Errorf("--tools = %q", got)
		}
	}
	a := orAgent(t, orConfig())
	if a.provider() != "openrouter" || a.Name() != "pi" {
		t.Errorf("provider = %q", a.provider())
	}
}

// Without a reason to name the provider, pi's own catalogue serves the model: models.json has no openrouter entry.
func TestAPlainOpenRouterRoleNeedsNoProviderEntry(t *testing.T) {
	_, models, _, _ := orCommand(t, orAgent(t, orConfig()), nil)
	if models != `{"providers":{}}` {
		t.Errorf("models.json = %s", models)
	}
}

func TestStrictPrivacyRouting(t *testing.T) {
	cfg := orConfig()
	cfg.Privacy = "strict"
	_, models, _, _ := orCommand(t, orAgent(t, cfg), nil)
	const want = `{"providers":{"openrouter":{"compat":{"openRouterRouting":{"data_collection":"deny","zdr":true,"allow_fallbacks":false}}}}}`
	if models != want {
		t.Errorf("models.json =\n%s\nwant\n%s", models, want)
	}
	cfg.Privacy = "standard"
	if _, models, _, _ = orCommand(t, orAgent(t, cfg), nil); strings.Contains(models, "openRouterRouting") {
		t.Errorf("standard privacy sets routing: %s", models)
	}
}

func TestKeyIsInTheEnvironmentOnly(t *testing.T) {
	cfg := orConfig()
	cfg.Privacy = "strict"
	cfg.Price = &Price{Input: 1, Output: 2}
	tk, models, env, argv := orCommand(t, orAgent(t, cfg), func(tk *gungnir.Task) { tk.Output = "ygg.review/v1" })
	if env[KeyVar] != orKey {
		t.Errorf("%s in Env = %q, want the host's value", KeyVar, env[KeyVar])
	}
	settings, _ := settingsJSON(0)
	for name, text := range map[string]string{"models.json": models, "settings.json": settings, "the script": script, "the argv": strings.Join(argv, "\x00"), "the prompt": tk.Prompt} {
		if strings.Contains(text, orKey) {
			t.Errorf("%s holds the key", name)
		}
	}
	for k, v := range env {
		if k != KeyVar && strings.Contains(v, orKey) {
			t.Errorf("%s holds the key", k)
		}
	}
	if strings.Contains(models, "apiKey") {
		t.Errorf("models.json names an apiKey: %s", models)
	}
	// A local model never gets the key.
	if _, _, env, _ = orCommand(t, localAgent(t), func(tk *gungnir.Task) { tk.Model = localModel }); env[KeyVar] != "" {
		t.Error("a local session got the key")
	}
}

func TestMissingKeyIsRefused(t *testing.T) {
	a := orAgent(t, Config{Getenv: func(string) string { return "" }})
	tk := task(&fake{}, t)
	tk.Model = orModel
	_, err := newDriver(a, tk).Command(tk)
	const want = "pi: OPENROUTER_API_KEY is not set; use a dedicated OpenRouter key with a credit limit"
	if err == nil || err.Error() != want {
		t.Errorf("Command() error = %v, want %q", err, want)
	}
	if _, err := a.Run(context.Background(), tk); err == nil || err.Error() != want {
		t.Errorf("Run() error = %v, want %q", err, want)
	}
}

func TestThePriceIsInModelsJSONPerMillionTokens(t *testing.T) {
	cfg := orConfig()
	cfg.Price = &Price{Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 1.25}
	_, models, _, _ := orCommand(t, orAgent(t, cfg), nil)
	const want = `{"providers":{"openrouter":{"modelOverrides":{"openai/gpt-4o-mini":{"cost":{"input":1,"output":2,"cacheRead":0.1,"cacheWrite":1.25}}}}}}`
	if models != want {
		t.Errorf("models.json =\n%s\nwant\n%s", models, want)
	}
	cfg.Privacy = "strict"
	_, models, _, _ = orCommand(t, orAgent(t, cfg), nil)
	var f struct {
		Providers map[string]struct {
			Compat         map[string]json.RawMessage
			ModelOverrides map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(models), &f); err != nil {
		t.Fatal(err)
	}
	if p := f.Providers["openrouter"]; p.Compat["openRouterRouting"] == nil || p.ModelOverrides["openai/gpt-4o-mini"] == nil {
		t.Errorf("strict with a price lost one of them: %s", models)
	}
}

func orStream(t *testing.T) string { return fixture(t, "stream-text.jsonl") }

func TestEstimatedCostFromThePrice(t *testing.T) {
	cfg := orConfig()
	cfg.Price = &Price{Input: 1, Output: 2, CacheRead: 0.5, CacheWrite: 4}
	a := orAgent(t, cfg)
	p, err := parse([]byte(orStream(t)))
	if err != nil {
		t.Fatal(err)
	}
	u := a.driverUsage(t, orStream(t))
	want := (float64(p.in)*1 + float64(p.out)*2 + float64(p.cacheRead)*0.5 + float64(p.cacheWrite)*4) / 1e6
	if u.CostUSD != want || !u.CostEstimated || want == 0 {
		t.Errorf("cost = %v (estimated %v), want %v estimated", u.CostUSD, u.CostEstimated, want)
	}
}

func TestCostWithoutAPriceIsPiTotal(t *testing.T) {
	stream := strings.ReplaceAll(orStream(t), `"cacheWrite":0,"total":0`, `"cacheWrite":0,"total":0.5`)
	a := orAgent(t, orConfig())
	p, _ := parse([]byte(stream))
	u := a.driverUsage(t, stream)
	if u.CostUSD != p.cost || p.cost == 0 || !u.CostEstimated {
		t.Errorf("cost = %v (estimated %v), want pi's own total %v, estimated", u.CostUSD, u.CostEstimated, p.cost)
	}
}

func (a *Agent) driverUsage(t *testing.T, stream string) gungnir.Usage {
	t.Helper()
	return newDriver(a, task(&fake{}, t)).Usage([]byte(stream))
}

func TestAnOpenRouterRunReportsItsProvider(t *testing.T) {
	f := &fake{stdout: orStream(t)}
	tk := task(f, t)
	tk.Model = orModel
	r, err := orAgent(t, orConfig()).Run(context.Background(), tk)
	if err != nil {
		t.Fatal(err)
	}
	if r.Provider != "openrouter" {
		t.Errorf("Provider = %q", r.Provider)
	}
	var env map[string]string
	for _, c := range f.calls {
		if c.Argv[0] == "sh" {
			env = c.Env
		}
	}
	if env[KeyVar] != orKey {
		t.Error("the session did not get the key")
	}
}

func TestHostsForAnOpenRouterRole(t *testing.T) {
	s := Spec()
	for _, r := range []schema.Role{{Agent: "pi", Model: orModel}, {Agent: "pi", Model: "openrouter/anthropic/claude-x"}} {
		if got := s.Hosts(r); !slices.Equal(got, []string{"openrouter.ai"}) {
			t.Errorf("Hosts(%v) = %v", r.Model, got)
		}
	}
	// The registry's own answer for a local model is none.
	if got := agent.Hosts(agent.Registry{s}, schema.Role{Agent: "pi", Model: "local/qwen"}); len(got) != 0 {
		t.Errorf("Hosts of a local role = %v", got)
	}
}

func TestAnOpenRouterRoleSetsNoLocal(t *testing.T) {
	role := schema.Role{Agent: "pi", Model: orModel, Price: &schema.Price{Input: 1, Output: 2}}
	g, err := Spec().New(role, agent.Env{Getenv: func(string) string { return orKey }})
	if err != nil {
		t.Fatal(err)
	}
	a := g.(*Agent)
	if a.cfg.Local != nil || a.local {
		t.Errorf("an OpenRouter role has Local = %+v, local = %v", a.cfg.Local, a.local)
	}
	if a.cfg.Price == nil || a.cfg.Price.Output != 2 {
		t.Errorf("Price = %+v, want the role's", a.cfg.Price)
	}
	// A role with no price has none: pi's own cost is used.
	g, err = Spec().New(schema.Role{Agent: "pi", Model: orModel}, agent.Env{Getenv: func(string) string { return orKey }})
	if err != nil || g.(*Agent).cfg.Price != nil {
		t.Errorf("New without a price = %v, %v", g, err)
	}
}
