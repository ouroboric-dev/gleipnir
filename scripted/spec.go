package scripted

import (
	"path/filepath"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// Spec describes the scripted adapter. It is the one adapter that runs outside a sandbox.
func Spec() agent.Spec {
	return agent.Spec{
		Name: "scripted",
		New: func(role schema.Role, env agent.Env) (gungnir.Agent, error) {
			p := role.Script
			if !filepath.IsAbs(p) {
				p = filepath.Join(env.ConfigDir, p)
			}
			return Load(p)
		},
		ReadsImages: func(schema.Role) bool { return false },
	}
}
