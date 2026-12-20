package pi

import (
	"strings"

	sess "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gungnir"
	gagent "github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// Hosts are what the sandbox's firewall must open for an OpenRouter model. A local model needs none: the sandbox reaches
// the model server over its own network (agent.Hosts asks for none of a local model).
var Hosts = []string{"openrouter.ai"}

// Spec describes the pi adapter (spec §3.1). It takes no options: pi's own settings are fixed by the adapter.
func Spec() gagent.Spec {
	return gagent.Spec{
		Name:        "pi",
		New:         newFromRole,
		ReadsImages: func(role schema.Role) bool { return role.Images },
		// Paid is true for every model, as opencode's is: schema.PaidModel answers false for a local one, so the dollar
		// caps count only sessions that bill an API, and this answers like the stand-in of gungnir/schema/schematest.
		Paid:        func(schema.Role) bool { return true },
		RunsLocal:   true,
		SandboxOnly: true,
		Hosts:       func(schema.Role) []string { return Hosts },
		// Doctor's warnings are "<what>: <message>"; odin prints each at the step that owns <what>. Doctor is not given
		// the role's name, so the message holds {role} where the name goes, and odin puts it in. It reads no model list
		// yet: PI-T02 gives it one for the checks pi will need.
		Doctor: func(role schema.Role, _ gagent.Env) []string {
			if role.Price == nil && strings.HasPrefix(role.Model, "openrouter/anthropic/") {
				return []string{"price: role {role} uses " + role.Model + ", which OpenRouter reports at cost 0; set roles.{role}.price in factory.yaml or its sessions are refused and the dollar caps cannot count them"}
			}
			return nil
		},
	}
}

func newFromRole(role schema.Role, env gagent.Env) (gungnir.Agent, error) {
	// The schema checks Reasoning when factory.yaml loads and New checks it again, so a bad value does not pass here
	// unseen.
	cfg := Config{Privacy: env.Privacy, Reasoning: role.Reasoning, Images: role.Images, Getenv: env.Getenv}
	if role.Inactivity != "" {
		d, err := sess.ParseInactivity(role.Inactivity)
		if err != nil {
			return nil, err
		}
		cfg.Inactivity = &d
	}
	if p := role.Price; p != nil {
		cfg.Price = &Price{Input: p.Input, Output: p.Output, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite}
	}
	if _, local := schema.LocalModel(role.Model); local {
		l, err := gagent.ResolveLocal(role, env.Models)
		if err != nil {
			return nil, err
		}
		cfg.Local = &Local{BaseURL: l.BaseURL, Context: l.Context, Output: l.Output}
		cfg.Price = &Price{Input: l.Price.Input, Output: l.Price.Output, CacheRead: l.Price.CacheRead, CacheWrite: l.Price.CacheWrite}
	}
	return New(role.Model, cfg)
}
