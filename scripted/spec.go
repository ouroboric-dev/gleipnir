package scripted

import (
	"path/filepath"

	"github.com/ouroboric-dev/gungnir"
	gagent "github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// Spec describes the scripted adapter. It is the one adapter that runs outside a sandbox.
func Spec() gagent.Spec {
	return gagent.Spec{
		Name: "scripted",
		New: func(role schema.Role, env gagent.Env) (gungnir.Agent, error) {
			p := role.Script
			if !filepath.IsAbs(p) {
				p = filepath.Join(env.ConfigDir, p)
			}
			return Load(p)
		},
		ReadsImages: func(schema.Role) bool { return false },
	}
}
