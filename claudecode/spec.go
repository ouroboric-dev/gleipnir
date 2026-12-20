package claudecode

import (
	"os"

	sess "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gungnir"
	gagent "github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// Spec describes the claude-code adapter.
func Spec() gagent.Spec {
	return gagent.Spec{
		Name: "claude-code",
		New: func(role schema.Role, env gagent.Env) (gungnir.Agent, error) {
			a := &Agent{Getenv: env.Getenv}
			if role.Inactivity != "" {
				d, err := sess.ParseInactivity(role.Inactivity)
				if err != nil {
					return nil, err
				}
				a.Inactivity = &d
			}
			return a, nil
		},
		ReadsImages: func(schema.Role) bool { return true },
		SandboxOnly: true,
		Hosts:       func(schema.Role) []string { return Hosts },
		// Doctor's warnings are "<what>: <message>"; odin prints each at the step that owns <what>.
		Doctor: func(_ schema.Role, env gagent.Env) []string {
			get := env.Getenv
			if get == nil {
				get = os.Getenv
			}
			if get("ANTHROPIC_API_KEY") == "" {
				return nil
			}
			return []string{"env: ANTHROPIC_API_KEY is set in this shell; claude-code sessions never receive it, and bill the subscription"}
		},
	}
}
