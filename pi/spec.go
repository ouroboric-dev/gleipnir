package pi

import (
	"fmt"

	"github.com/ouroboric-dev/gleipnir/modelfacts"
	sess "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gungnir"
	gagent "github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// Spec describes the pi adapter.
func Spec() gagent.Spec {
	return gagent.Spec{
		Name:    "pi",
		API:     schema.APIOpenAI,
		Program: "pi",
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
		Remarks:     remarks,
	}
}

// remarks says when the name of the model shows no maker: pi then gets none of the maker's facts (R12).
func remarks(p gagent.Place) []string {
	if _, shown := modelfacts.ByMaker(p.Model); shown {
		return nil
	}
	return []string{fmt.Sprintf("the name %s shows no maker, so pi is not told whether the model wants its reasoning back in every earlier answer, or marks for its cache", p.Model)}
}
