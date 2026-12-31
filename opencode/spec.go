package opencode

import (
	sess "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gungnir"
	gagent "github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// Spec describes the opencode adapter.
func Spec() gagent.Spec {
	return gagent.Spec{
		Name:    "opencode",
		API:     schema.APIOpenAI,
		Program: "opencode",
		New: func(s gagent.Settings, p gagent.Place, env gagent.Env) (gungnir.Agent, error) {
			cfg := Config{Privacy: env.Privacy, Getenv: env.Getenv}
			if s.Inactivity != "" {
				d, err := sess.ParseInactivity(s.Inactivity)
				if err != nil {
					return nil, err
				}
				cfg.Inactivity = &d
			}
			return New(p, cfg)
		},
		ReadsImages: func(p gagent.Place) bool { return p.Images },
		SandboxOnly: true,
	}
}
