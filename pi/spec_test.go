package pi

import (
	"testing"

	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

func TestSpecFields(t *testing.T) {
	s := Spec()
	if s.Name != "pi" || s.API != schema.APIOpenAI || s.Program != "pi" || !s.SandboxOnly || s.Options != nil || s.New == nil {
		t.Errorf("Spec = %+v", s)
	}
	for _, images := range []bool{false, true} {
		if got := s.ReadsImages(agent.Place{Images: images}); got != images {
			t.Errorf("ReadsImages of a place that reads images %v = %v", images, got)
		}
	}
}
