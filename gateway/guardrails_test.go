package gateway

import (
	"testing"

	"github.com/ouroboric-dev/gungnir/schema"
)

func TestTheGatewayIsGuarded(t *testing.T) {
	g, err := schema.LoadGuardrails("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"gateway/program/check.go", "gateway/lists/claude-code.json", "gateway/lists.go", "gateway/guardrails_test.go"} {
		got, ok := g.Match(path)
		if !ok || got.Why != "what holds the token, and what a session may send" {
			t.Errorf("Match(%s) = %+v, %v; want it guarded", path, got, ok)
		}
	}
}
