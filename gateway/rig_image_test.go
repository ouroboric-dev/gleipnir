//go:build sandbox

package gateway

import (
	"context"
	"strings"
	"testing"
)

// rig.image builds under the image's real tag even when that tag is already there, giving the tag to a
// new copy and leaving the image an installed ygg uses nameless. The tag is a hash of every input, so
// an image that is there is the image of these inputs: leave it alone, and build only when it is not.
func TestRigImageLeavesAnImageThatIsThere(t *testing.T) {
	e, ran := fake(t, `if [ "$1" = image ]; then exit 0; fi; exit 0`)
	r := &rig{t: t, ctx: context.Background(), engine: e}
	// Registered first, so it runs last: the cleanup of rig.image, if any, has run by then.
	t.Cleanup(func() {
		if strings.Contains(ran(), "rmi") {
			t.Error("removed an image that was there before the test")
		}
	})
	if got := r.image(""); got != Image() {
		t.Errorf("rig.image() = %s, want %s", got, Image())
	}
	if strings.Contains(ran(), "build") {
		t.Error("built over an image that was there")
	}
}

func TestRigImageBuildsAnImageThatIsNotThere(t *testing.T) {
	e, ran := fake(t, `if [ "$1" = image ]; then exit 1; fi; exit 0`)
	r := &rig{t: t, ctx: context.Background(), engine: e}
	t.Cleanup(func() {
		if !strings.Contains(ran(), "rmi") {
			t.Error("no cleanup removes the image the test built")
		}
	})
	if got := r.image(""); got != built().tag() {
		t.Errorf("rig.image() = %s, want %s", got, built().tag())
	}
	if !strings.Contains(ran(), "build") {
		t.Error("did not build an image that was not there")
	}
}
