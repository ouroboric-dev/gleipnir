package pi

import (
	"slices"
	"testing"

	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// atOpenRouter is a place at openrouter.
var atOpenRouter = agent.Place{Kind: schema.EndpointOpenRouter, Model: "openai/gpt-4o-mini", Context: 128000, Output: 16384, Efforts: []string{"high"}, Effort: "high"}

func flagValue(argv []string, flag string) string {
	i := slices.Index(argv, flag)
	if i < 0 || i+1 >= len(argv) {
		return ""
	}
	return argv[i+1]
}

// The strict settings are OpenRouter's own, so an own endpoint is sent none.
func TestStrictPrivacyRouting(t *testing.T) {
	for _, place := range []agent.Place{own, atOpenRouter} {
		for _, privacy := range []string{"", "standard", "strict"} {
			got := sessionAt(t, place, privacy).compat.Routing
			if place.Kind != schema.EndpointOpenRouter || privacy != "strict" {
				if got != nil {
					t.Errorf("%s, privacy %q: routing = %+v, want none", place.Kind, privacy, got)
				}
				continue
			}
			if got == nil || *got != (orRouting{DataCollection: "deny", ZDR: true, AllowFallbacks: false}) {
				t.Errorf("strict: routing = %+v", got)
			}
		}
	}
}

// OpenRouter keeps the requests of one session at one provider by this header.
func TestTheSessionIsNamedToOpenRouterAlone(t *testing.T) {
	for _, place := range []agent.Place{own, atOpenRouter} {
		c := sessionAt(t, place, "").compat
		if at := place.Kind == schema.EndpointOpenRouter; c.SendSessionAffinityHeaders != at || (c.SessionAffinityFormat == "openrouter") != at {
			t.Errorf("%s: compat = %+v", place.Kind, c)
		}
	}
}
