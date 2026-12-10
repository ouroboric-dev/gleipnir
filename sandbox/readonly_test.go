package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// readOnlySpec is the sandbox of a loop's reviewer on the leaf of spec (change reviewers-side-by-side).
func readOnlySpec(t *testing.T) (Generated, Config) {
	t.Helper()
	tmp := t.TempDir()
	c := cfg()
	c.Mounts = append(c.Mounts, PathMap{Host: tmp, Engine: "/mnt/wsl/cfg"})
	s := spec("/home/ana/ygg/proj")
	s.ReadOnly = true
	g, err := Generate(filepath.Join(tmp, "sandbox"), s, c)
	if err != nil {
		t.Fatal(err)
	}
	return g, c
}

// A read-only spec mounts the leaf read-only, as the git dir is. Neither mount relabels: the leaf's own sandbox keeps
// its private label (:Z), which a second relabel would take from it on a host where SELinux enforces.
func TestAReadOnlySandboxMountsItsLeafReadOnly(t *testing.T) {
	g, _ := readOnlySpec(t)
	var cf composeFile
	raw, _ := os.ReadFile(g.Compose)
	if err := yaml.Unmarshal(raw, &cf); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/mnt/wsl/ygg-bind/proj/repos/app:/u/repos/app:ro",
		"/mnt/wsl/ygg-bind/proj/.git/modules/repos/app:/u/.git/modules/repos/app:ro",
	}
	if got := cf.Services["work"].Volumes; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("work volumes = %q, want %q", got, want)
	}
}

// Validate refuses a read-only sandbox whose work container would mount the leaf read-write, whatever else matches.
func TestValidateRefusesAReadOnlySandboxThatMountsItsLeafReadWrite(t *testing.T) {
	g, c := readOnlySpec(t)
	s := spec("/home/ana/ygg/proj")
	s.ReadOnly = true
	if err := Validate(g, s, c); err != nil {
		t.Fatalf("Validate() of what Generate wrote = %v", err)
	}
	mutate(t, g.Compose, func(m map[string]any) {
		v := svc(m, "work")["volumes"].([]any)
		v[0] = strings.TrimSuffix(v[0].(string), ":ro")
	})
	err := Validate(g, s, c)
	var pe *PolicyError
	if !errors.As(err, &pe) || !strings.Contains(err.Error(), "mounts the leaf read-write") {
		t.Errorf("Validate() = %v, want a *PolicyError saying the read-only sandbox mounts the leaf read-write", err)
	}
}
