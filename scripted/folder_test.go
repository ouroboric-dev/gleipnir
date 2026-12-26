package scripted

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The registry of the adapters calls Spec when a program starts, so what fails in it fails every command, in whichever folder a person
// stands. This test's own program is started again, and calls Spec, in folders whose names a URL would read in another way.
func TestSpecInAnyFolder(t *testing.T) {
	t.Parallel()
	const inside = "GLEIPNIR_TEST_SPEC_IN_A_FOLDER"
	if os.Getenv(inside) != "" {
		if Spec().Options == nil {
			t.Fatal("no options schema")
		}
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"plain", "Example Studio 100% real", "a b", "a#b", "a?b", "a b#c?d%"} {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestSpecInAnyFolder$")
		cmd.Dir, cmd.Env = dir, append(os.Environ(), inside+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("in a folder named %q: %v\n%.300s", name, err, out)
		}
	}
}
