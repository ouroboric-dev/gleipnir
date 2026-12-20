package adapters

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/claudecode"
	"github.com/ouroboric-dev/gleipnir/opencode"
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

func TestAllIsInTheOrderOfTheSpec(t *testing.T) {
	if got, want := All.Names(), []string{"claude-code", "opencode", "scripted"}; !slices.Equal(got, want) {
		t.Errorf("Names() = %v, want %v", got, want)
	}
}

// TestCapabilityTable asserts each cell of the spec's table (§4.1).
func TestCapabilityTable(t *testing.T) {
	cases := []struct {
		name        string
		role        schema.Role
		reads, paid bool
		local, only bool
	}{
		{"claude-code", schema.Role{Agent: "claude-code"}, true, false, false, true},
		{"opencode", schema.Role{Agent: "opencode"}, false, true, true, true},
		{"opencode", schema.Role{Agent: "opencode", Images: true}, true, true, true, true},
		{"scripted", schema.Role{Agent: "scripted"}, false, false, false, false},
	}
	for _, c := range cases {
		s, ok := All.Find(c.name)
		if !ok {
			t.Fatalf("%s is not in the list", c.name)
		}
		if got := s.ReadsImages(c.role); got != c.reads {
			t.Errorf("%s %+v: ReadsImages = %v, want %v", c.name, c.role, got, c.reads)
		}
		if got := All.Paid(c.role); got != c.paid {
			t.Errorf("%s: Paid = %v, want %v", c.name, got, c.paid)
		}
		if got := All.RunsLocal(c.name); got != c.local {
			t.Errorf("%s: RunsLocal = %v, want %v", c.name, got, c.local)
		}
		if got := All.SandboxOnly(c.name); got != c.only {
			t.Errorf("%s: SandboxOnly = %v, want %v", c.name, got, c.only)
		}
		if (s.Options != nil) != (c.name == "scripted") {
			t.Errorf("%s: Options = %v, want one only for scripted", c.name, s.Options)
		}
	}
}

func TestHostsOfEachAdapter(t *testing.T) {
	for _, c := range []struct {
		role schema.Role
		want []string
	}{
		{schema.Role{Agent: "claude-code", Model: "sonnet"}, []string{"api.anthropic.com"}},
		{schema.Role{Agent: "opencode", Model: "openrouter/x/y"}, []string{"openrouter.ai"}},
		{schema.Role{Agent: "opencode", Model: "local/qwen"}, nil},
		{schema.Role{Agent: "scripted"}, nil},
		{schema.Role{Agent: "claude-code", Model: "local/qwen"}, nil},
	} {
		if got := agent.Hosts(All, c.role); !slices.Equal(got, c.want) {
			t.Errorf("Hosts(%+v) = %v, want %v", c.role, got, c.want)
		}
	}
}

func localList() *schema.ModelList {
	return &schema.ModelList{
		Server: schema.ModelServerConfig{Name: "llama", Network: "ygg-models", Port: 8080},
		Models: map[string]schema.LocalModelConfig{
			"qwen": {File: "q.gguf", Context: 32768, Output: 4096, Price: schema.Price{Input: 0.1, Output: 0.2}},
		},
	}
}

func spec(t *testing.T, name string) agent.Spec {
	t.Helper()
	s, ok := All.Find(name)
	if !ok {
		t.Fatalf("%s is not in the list", name)
	}
	return s
}

func TestNewBuildsEachAdapter(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte("steps:\n  n:\n    - result: { status: ok, summary: done }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	roles := []schema.Role{
		{Agent: "claude-code", Model: "sonnet"},
		{Agent: "opencode", Model: "openrouter/x/y"},
		{Agent: "scripted", Options: map[string]any{"script": "s.yaml"}},
		{Agent: "scripted", Options: map[string]any{"script": filepath.Join(dir, "s.yaml")}},
	}
	for _, r := range roles {
		a, err := spec(t, r.Agent).New(r, agent.Env{ConfigDir: dir})
		if err != nil {
			t.Fatalf("New(%+v) = %v", r, err)
		}
		if a.Name() != r.Agent {
			t.Errorf("Name() = %q, want %q", a.Name(), r.Agent)
		}
	}
	if _, err := spec(t, "scripted").New(schema.Role{Agent: "scripted", Options: map[string]any{"script": "missing.yaml"}}, agent.Env{ConfigDir: dir}); err == nil {
		t.Error("a missing script was accepted")
	}
}

func TestClaudeCodeTakesTheRolesInactivity(t *testing.T) {
	s := spec(t, "claude-code")
	a, err := s.New(schema.Role{Agent: "claude-code", Inactivity: "2m"}, agent.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if in := a.(*claudecode.Agent).Inactivity; in == nil || *in != 2*time.Minute {
		t.Errorf("Inactivity = %v, want 2m", in)
	}
	a, _ = s.New(schema.Role{Agent: "claude-code"}, agent.Env{})
	if in := a.(*claudecode.Agent).Inactivity; in != nil {
		t.Errorf("Inactivity = %v, want nil", in)
	}
	_, err = s.New(schema.Role{Agent: "claude-code", Inactivity: "1s"}, agent.Env{})
	if err == nil || err.Error() != `inactivity "1s" must be a duration from 30s to 1h0m0s, such as 5m` {
		t.Errorf("error = %v", err)
	}
}

func TestOpencodeRefusesABadInactivity(t *testing.T) {
	_, err := spec(t, "opencode").New(schema.Role{Agent: "opencode", Model: "openrouter/x/y", Inactivity: "5"}, agent.Env{})
	if err == nil || !strings.Contains(err.Error(), `inactivity "5" must be a duration`) {
		t.Errorf("error = %v", err)
	}
}

// fakeRunner stands in for the sandbox: a version probe, then one step of a million tokens in and out at cost zero.
type fakeRunner struct{}

func (fakeRunner) Run(_ context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if c.Argv[1] == "--version" {
		_, _ = c.Stdout.Write([]byte("1.18.32\n"))
		return gungnir.ExecResult{}, nil
	}
	_, _ = c.Stdout.Write([]byte(`{"type":"text","sessionID":"s","part":{"type":"text","text":"ok"}}` + "\n" +
		`{"type":"step_finish","sessionID":"s","part":{"type":"step-finish","reason":"stop","tokens":{"total":2000000,"input":1000000,"output":1000000,"reasoning":0,"cache":{"write":0,"read":0}},"cost":0}}` + "\n"))
	return gungnir.ExecResult{}, nil
}

// session builds the role's opencode adapter and runs one fake session; it returns the config and the cost.
func session(t *testing.T, role schema.Role, list *schema.ModelList) (conf string, cost float64) {
	t.Helper()
	a, err := spec(t, "opencode").New(role, agent.Env{Models: list, Getenv: func(string) string { return "k" }})
	if err != nil {
		t.Fatal(err)
	}
	tk := gungnir.Task{Node: "n", Attempt: 1, Prompt: "p", Model: role.Model, Sandbox: fakeRunner{}, TranscriptDir: t.TempDir()}
	conf, err = a.(*opencode.Agent).ConfigJSON(tk)
	if err != nil {
		t.Fatal(err)
	}
	res, err := a.Run(context.Background(), tk)
	if err != nil {
		t.Fatal(err)
	}
	return conf, res.Usage.CostUSD
}

// The same checks odin made of fillLocal.
func TestOpencodeLocalModelGetsWhatFillLocalGave(t *testing.T) {
	conf, cost := session(t, schema.Role{Agent: "opencode", Model: "local/qwen"}, localList())
	for _, want := range []string{"http://llama:8080/v1", "32768", "4096"} {
		if !strings.Contains(conf, want) {
			t.Errorf("the config lacks %q:\n%s", want, conf)
		}
	}
	if math.Abs(cost-0.3) > 1e-9 {
		t.Errorf("cost = %v, want the list's price: 0.1 + 0.2", cost)
	}
	_, cost = session(t, schema.Role{Agent: "opencode", Model: "local/qwen", Price: &schema.Price{Input: 3, Output: 4}}, localList())
	if math.Abs(cost-7) > 1e-9 {
		t.Errorf("cost = %v, want the role's price: 3 + 4", cost)
	}
	s := spec(t, "opencode")
	_, err := s.New(schema.Role{Agent: "opencode", Model: "local/qwen"}, agent.Env{})
	if err == nil || err.Error() != "model local/qwen needs the model list, and factory.yaml names none (models: file:)" {
		t.Errorf("no list: %v", err)
	}
	_, err = s.New(schema.Role{Agent: "opencode", Model: "local/other"}, agent.Env{Models: localList()})
	if err == nil || err.Error() != "model local/other isn't in the model list" {
		t.Errorf("not in list: %v", err)
	}
}

func TestOpencodeRolePriceOnAnOpenRouterModel(t *testing.T) {
	_, cost := session(t, schema.Role{Agent: "opencode", Model: "openrouter/x/y", Price: &schema.Price{Input: 1, Output: 2}}, nil)
	if math.Abs(cost-3) > 1e-9 {
		t.Errorf("cost = %v, want 3", cost)
	}
}

func TestDoctorWarnings(t *testing.T) {
	cc := spec(t, "claude-code")
	env := func(k, v string) agent.Env {
		return agent.Env{Getenv: func(n string) string { return map[string]string{k: v}[n] }}
	}
	if got := cc.Doctor(schema.Role{Agent: "claude-code"}, env("ANTHROPIC_API_KEY", "x")); !slices.Equal(got, []string{"env: ANTHROPIC_API_KEY is set in this shell; claude-code sessions never receive it, and bill the subscription"}) {
		t.Errorf("claude-code doctor = %q", got)
	}
	if got := cc.Doctor(schema.Role{Agent: "claude-code"}, env("ANTHROPIC_API_KEY", "")); len(got) != 0 {
		t.Errorf("no key: %q", got)
	}
	t.Setenv("ANTHROPIC_API_KEY", "x")
	if got := cc.Doctor(schema.Role{Agent: "claude-code"}, agent.Env{}); len(got) != 1 {
		t.Errorf("nil Getenv falls back to os.Getenv: %q", got)
	}

	oc := spec(t, "opencode")
	want := "price: role {role} uses openrouter/anthropic/claude-x, which OpenRouter reports at cost 0; set roles.{role}.price in factory.yaml or its sessions are refused and the dollar caps cannot count them"
	if got := oc.Doctor(schema.Role{Agent: "opencode", Model: "openrouter/anthropic/claude-x"}, agent.Env{}); !slices.Equal(got, []string{want}) {
		t.Errorf("opencode doctor = %q", got)
	}
	for _, r := range []schema.Role{
		{Agent: "opencode", Model: "openrouter/anthropic/claude-x", Price: &schema.Price{Input: 1}},
		{Agent: "opencode", Model: "openrouter/other/y"},
	} {
		if got := oc.Doctor(r, agent.Env{}); len(got) != 0 {
			t.Errorf("Doctor(%+v) = %q, want none", r, got)
		}
	}
	if spec(t, "scripted").Doctor != nil {
		t.Error("scripted has a Doctor")
	}
}

func TestAScriptedRoleTakesItsScriptFromOptions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte("steps:\n  n:\n    - result: { status: ok, summary: done }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := schema.Role{Agent: "scripted", Options: map[string]any{"script": "s.yaml"}}
	a, err := spec(t, "scripted").New(r, agent.Env{ConfigDir: dir})
	if err != nil {
		t.Fatalf("New = %v", err)
	}
	if a.Name() != "scripted" {
		t.Errorf("Name() = %q", a.Name())
	}
	for _, bad := range []schema.Role{{Agent: "scripted"}, {Agent: "scripted", Options: map[string]any{"script": 3}}} {
		_, err := spec(t, "scripted").New(bad, agent.Env{ConfigDir: dir})
		if err == nil || !strings.Contains(err.Error(), "options.script") {
			t.Errorf("New(%+v) error = %v, want one naming options.script", bad.Options, err)
		}
	}
}

func TestCheckOptionsHoldsEachRoleToItsAdapter(t *testing.T) {
	for _, c := range []struct {
		name string
		role schema.Role
		want string
	}{
		{"fine", schema.Role{Agent: "scripted", Options: map[string]any{"script": "s.yaml"}}, ""},
		{"no script", schema.Role{Agent: "scripted"}, "options: missing script"},
		{"unknown key", schema.Role{Agent: "scripted", Options: map[string]any{"script": "s.yaml", "x": 1}}, `options: unknown key "x"`},
		{"claude-code", schema.Role{Agent: "claude-code", Options: map[string]any{"x": 1}}, `claude-code takes no options (got "x")`},
		{"opencode", schema.Role{Agent: "opencode", Options: map[string]any{"x": 1}}, `opencode takes no options (got "x")`},
		{"none needed", schema.Role{Agent: "opencode"}, ""},
	} {
		err := All.CheckOptions(c.role)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: error = %v, want %q", c.name, err, c.want)
		}
	}
}
