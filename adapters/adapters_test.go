package adapters

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/claudecode"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
	"github.com/ouroboric-dev/gungnir/schema/schematest"
)

func TestAllIsInTheOrderOfTheSpec(t *testing.T) {
	if got, want := All.Names(), []string{"claude-code", "opencode", "pi", "scripted"}; !slices.Equal(got, want) {
		t.Errorf("Names() = %v, want %v", got, want)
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

// placeOf is a place that the adapter called name can use.
func placeOf(name string) agent.Place {
	switch name {
	case "claude-code":
		return agent.Place{Kind: schema.EndpointClaude, Model: "sonnet"}
	case "scripted":
		return agent.Place{}
	}
	return agent.Place{Kind: schema.EndpointOpenRouter, Model: "x/y", Context: 100000, Output: 8000}
}

// TestCapabilityTable asserts what each adapter says of itself.
func TestCapabilityTable(t *testing.T) {
	for _, c := range []struct {
		name, api, program  string
		reads, readsWithout bool // at a place that reads images, and at one that does not
	}{
		{"claude-code", schema.APIAnthropic, "claude-code", true, true},
		{"opencode", schema.APIOpenAI, "opencode", true, false},
		{"pi", schema.APIOpenAI, "pi", true, false},
		{"scripted", "", "", false, false},
	} {
		s := spec(t, c.name)
		if s.API != c.api || s.Program != c.program || s.SandboxOnly != (c.name != "scripted") {
			t.Errorf("%s: API %q, Program %q, SandboxOnly %v", c.name, s.API, s.Program, s.SandboxOnly)
		}
		for images, want := range map[bool]bool{true: c.reads, false: c.readsWithout} {
			if got := s.ReadsImages != nil && s.ReadsImages(agent.Place{Images: images}); got != want {
				t.Errorf("%s: ReadsImages of a place that reads images %v = %v, want %v", c.name, images, got, want)
			}
		}
		if (s.Options != nil) != (c.name == "scripted") {
			t.Errorf("%s: Options = %v, want one only for scripted", c.name, s.Options)
		}
	}
}

func TestMakeBuildsEachAdapter(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "s.yaml")
	if err := os.WriteFile(script, []byte("steps:\n  n:\n    - result: { status: ok, summary: done }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		set  agent.Settings
	}{
		{"claude-code", agent.Settings{}},
		{"opencode", agent.Settings{}},
		{"pi", agent.Settings{}},
		{"scripted", agent.Settings{Options: map[string]any{"script": "s.yaml"}}},
		{"scripted", agent.Settings{Options: map[string]any{"script": script}}},
	} {
		a, err := spec(t, c.name).Make(c.set, placeOf(c.name), agent.Env{ConfigDir: dir})
		if err != nil {
			t.Fatalf("%s: Make(%+v) = %v", c.name, c.set, err)
		}
		if a.Name() != c.name {
			t.Errorf("Name() = %q, want %q", a.Name(), c.name)
		}
	}
	for _, options := range []map[string]any{nil, {"script": 3}, {"script": "missing.yaml"}} {
		_, err := spec(t, "scripted").Make(agent.Settings{Options: options}, agent.Place{}, agent.Env{ConfigDir: dir})
		if err == nil || options["script"] != "missing.yaml" && !strings.Contains(err.Error(), "options.script") {
			t.Errorf("Make with options %v = %v, want an error that names what is wrong", options, err)
		}
	}
}

func TestClaudeCodeTakesTheInactivityOfItsSettings(t *testing.T) {
	s := spec(t, "claude-code")
	a, err := s.Make(agent.Settings{Inactivity: "2m"}, placeOf("claude-code"), agent.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if in := a.(*claudecode.Agent).Inactivity; in == nil || *in != 2*time.Minute {
		t.Errorf("Inactivity = %v, want 2m", in)
	}
	a, _ = s.Make(agent.Settings{}, placeOf("claude-code"), agent.Env{})
	if in := a.(*claudecode.Agent).Inactivity; in != nil {
		t.Errorf("Inactivity = %v, want nil", in)
	}
}

func TestABadInactivityIsRefused(t *testing.T) {
	for _, name := range []string{"claude-code", "opencode", "pi"} {
		_, err := spec(t, name).Make(agent.Settings{Inactivity: "1s"}, placeOf(name), agent.Env{})
		if err == nil || err.Error() != `inactivity "1s" must be a duration from 30s to 1h0m0s, such as 5m` {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}

func TestDoctorWarnings(t *testing.T) {
	cc := spec(t, "claude-code")
	env := func(k, v string) agent.Env {
		return agent.Env{Getenv: func(n string) string { return map[string]string{k: v}[n] }}
	}
	if got := cc.Doctor(env("ANTHROPIC_API_KEY", "x")); !slices.Equal(got, []string{"env: ANTHROPIC_API_KEY is set in this shell; claude-code sessions never receive it, and bill the subscription"}) {
		t.Errorf("claude-code doctor = %q", got)
	}
	if got := cc.Doctor(env("ANTHROPIC_API_KEY", "")); len(got) != 0 {
		t.Errorf("no key: %q", got)
	}
	t.Setenv("ANTHROPIC_API_KEY", "x")
	if got := cc.Doctor(agent.Env{}); len(got) != 1 {
		t.Errorf("nil Getenv falls back to os.Getenv: %q", got)
	}
	for _, name := range []string{"opencode", "pi", "scripted"} {
		if spec(t, name).Doctor != nil {
			t.Errorf("%s has a Doctor", name)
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

// The gungnir stand-in for the registry (schematest.Adapters) is what loaders and tests use when they cannot import
// the adapters, so it must answer like the registry. An adapter added to one and not the other fails here.
func TestStandInMatchesTheRegistry(t *testing.T) {
	standIn := schematest.Adapters{}
	if got, want := standIn.Names(), All.Names(); !slices.Equal(got, want) {
		t.Fatalf("the stand-in lists %v, the registry %v", got, want)
	}
	for _, name := range append(All.Names(), "codex") {
		if got, want := standIn.Known(name), All.Known(name); got != want {
			t.Errorf("%s: Known = %v in the stand-in, %v in the registry", name, got, want)
		}
		if got, want := standIn.SandboxOnly(name), All.SandboxOnly(name); got != want {
			t.Errorf("%s: SandboxOnly = %v in the stand-in, %v in the registry", name, got, want)
		}
		if !All.Known(name) {
			continue // the registry leaves an unknown agent to the unknown-agent check; the stand-in refuses its options
		}
		for _, options := range []map[string]any{nil, {"x": 1}, {"script": "s.yaml"}} {
			r := schema.Role{Agent: name, Options: options}
			ge, we := standIn.CheckOptions(r), All.CheckOptions(r)
			if (ge == nil) != (we == nil) || ge != nil && ge.Error() != we.Error() {
				t.Errorf("%+v: CheckOptions = %v in the stand-in, %v in the registry", r, ge, we)
			}
		}
	}
}
