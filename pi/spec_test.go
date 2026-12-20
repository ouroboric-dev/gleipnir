package pi

import (
	"slices"
	"testing"

	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// Spec §3.1, field by field.
func TestSpecFields(t *testing.T) {
	s := Spec()
	if s.Name != "pi" || !s.RunsLocal || !s.SandboxOnly || s.Options != nil || s.New == nil {
		t.Errorf("Spec = %+v", s)
	}
	for _, c := range []struct {
		role  schema.Role
		reads bool
	}{{schema.Role{Agent: "pi"}, false}, {schema.Role{Agent: "pi", Images: true}, true}} {
		if got := s.ReadsImages(c.role); got != c.reads {
			t.Errorf("ReadsImages(%+v) = %v, want %v", c.role, got, c.reads)
		}
	}
	if !s.Paid(schema.Role{Agent: "pi", Model: "openrouter/x/y"}) {
		t.Error("an OpenRouter role is not paid")
	}
	// A local role: Paid says yes as opencode's does, and the schema's PaidModel, which callers with a model ask, says no.
	reg := agent.Registry{s}
	if schema.PaidModel(reg, "pi", "local/qwen") {
		t.Error("PaidModel says a local pi model is paid")
	}
	if got := s.Hosts(schema.Role{Agent: "pi", Model: "openrouter/x/y"}); !slices.Equal(got, []string{"openrouter.ai"}) {
		t.Errorf("Hosts = %v", got)
	}
}

func TestDoctorWarnsOfAClaudeModelWithoutAPrice(t *testing.T) {
	want := "price: role {role} uses openrouter/anthropic/claude-x, which OpenRouter reports at cost 0; set roles.{role}.price in factory.yaml or its sessions are refused and the dollar caps cannot count them"
	if got := Spec().Doctor(schema.Role{Agent: "pi", Model: "openrouter/anthropic/claude-x"}, agent.Env{}); !slices.Equal(got, []string{want}) {
		t.Errorf("Doctor = %q", got)
	}
	for _, r := range []schema.Role{
		{Agent: "pi", Model: "openrouter/anthropic/claude-x", Price: &schema.Price{Input: 1}},
		{Agent: "pi", Model: "openrouter/other/y"},
		{Agent: "pi", Model: "local/qwen"},
	} {
		if got := Spec().Doctor(r, agent.Env{}); len(got) != 0 {
			t.Errorf("Doctor(%+v) = %q, want none", r, got)
		}
	}
}
