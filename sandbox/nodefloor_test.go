package sandbox

import (
	"strings"
	"testing"
)

func TestNodeFloorMessageNamesThePinnedImage(t *testing.T) {
	for _, c := range []struct {
		version string
		below   bool
	}{{"v22.18.0", true}, {"v22.19.0", false}, {"v24.1.2", false}, {"v21.99.9\n", true}} {
		got, err := nodeVersionBelow(c.version, "22.19")
		if err != nil || got != c.below {
			t.Errorf("nodeVersionBelow(%q, 22.19) = %v, %v; want %v", c.version, got, err, c.below)
		}
	}
	for _, bad := range []string{"", "node", "v22", "v22.x.0", "v-1.2.3"} {
		if _, err := nodeVersionBelow(bad, "22.19"); err == nil {
			t.Errorf("nodeVersionBelow(%q) has no error", bad)
		}
	}
	if _, err := nodeVersionBelow("v22.19.0", "x"); err == nil {
		t.Error("a floor that is no version has no error")
	}
	msg := nodeFloorMessage("v22.18.0", piNodeFloor)
	for _, want := range []string{NodeImage, "v22.18.0", piNodeFloor} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
}
