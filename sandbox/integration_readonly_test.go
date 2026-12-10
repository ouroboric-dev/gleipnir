//go:build sandbox

package sandbox

// The sandbox of a loop's reviewer on a real engine (change reviewers-side-by-side): run as the other integration
// tests are (integration_test.go), go test -tags sandbox -run TestAReadOnlySandbox -v -timeout 40m ./sandbox

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A reviewer's sandbox reads the leaf and can't write it. Two of them on one leaf run side by side: a command that
// ends in one leaves the other's running.
func TestAReadOnlySandboxReadsTheLeafAndWritesNothing(t *testing.T) {
	socket, tree, engineTree := itEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	cfg := Config{Mounts: []PathMap{{Host: tree, Engine: engineTree}}, Images: FactoryImages(), UID: os.Getuid(), GID: os.Getgid()}
	work, err := os.MkdirTemp(tree, "work-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(work) })
	d, err := New(socket, cfg, work)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("building the factory stack and layer (a few minutes)")
	if _, err := d.BuildFactory(ctx); err != nil {
		t.Fatalf("BuildFactory() = %v", err)
	}
	leaf := itTree(t, tree)
	leaf.Egress = []string{"api.anthropic.com"}
	up := func(name string) func(argv ...string) (int, string) {
		s := leaf
		s.Name, s.ReadOnly = "review/repos/app/"+name, true
		env, err := d.Up(ctx, s)
		if err != nil {
			t.Fatalf("Up(%s) = %v", s.Name, err)
		}
		t.Cleanup(func() { d.Down(context.Background(), env) })
		return func(argv ...string) (int, string) { return inSandbox(t, ctx, d, env, argv...) }
	}
	a, b := up("spec-compliance"), up("simplicity")
	if code, out := a("cat", "README.md"); code != 0 || out != "the app" {
		t.Errorf("reading the leaf: exit %d, %q", code, out)
	}
	if code, _ := a("sh", "-c", "echo x > written.txt"); code == 0 {
		t.Error("a read-only sandbox wrote a file in the leaf")
	}
	if _, err := os.Stat(filepath.Join(leaf.Leaf, "written.txt")); err == nil {
		t.Error("the file reached the leaf")
	}
	var wg sync.WaitGroup
	var slow int
	wg.Add(1)
	go func() {
		defer wg.Done()
		slow, _ = a("sh", "-c", "sleep 5 && cat README.md")
	}()
	time.Sleep(time.Second)
	if code, _ := b("true"); code != 0 {
		t.Errorf("a short command beside a long one: exit %d", code)
	}
	wg.Wait()
	if slow != 0 {
		t.Errorf("the long command in the other reviewer's sandbox: exit %d, want 0 (it was not killed)", slow)
	}
}
