package opencode

import (
	"errors"
	"regexp"
	"strings"

	sess "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gungnir"
	gagent "github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// Spec describes the opencode adapter.
func Spec() gagent.Spec {
	return gagent.Spec{
		Name:        "opencode",
		API:         schema.APIOpenAI,
		Program:     "opencode",
		New:         newForPlace,
		ReadsImages: func(p gagent.Place) bool { return p.Images },
		SandboxOnly: true,
	}
}

// newForPlace serves openrouter alone, as before, until the adapter has one path for every place (ou-0mo.16.8).
func newForPlace(s gagent.Settings, p gagent.Place, env gagent.Env) (gungnir.Agent, error) {
	if p.Kind != schema.EndpointOpenRouter {
		return nil, errors.New("opencode: only openrouter is served yet")
	}
	cfg := Config{Privacy: env.Privacy, Reasoning: p.Effort, Images: p.Images, Getenv: env.Getenv}
	if s.Inactivity != "" {
		d, err := sess.ParseInactivity(s.Inactivity)
		if err != nil {
			return nil, err
		}
		cfg.Inactivity = &d
	}
	return New("openrouter/"+p.Model, cfg)
}

var localName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// localModelName returns the name of a local/<name> model. It goes with the path to the model server.
func localModelName(model string) (string, bool) {
	name, ok := strings.CutPrefix(model, "local/")
	return name, ok && localName.MatchString(name)
}
