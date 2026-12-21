//go:build sandbox

package sandbox

// Does the Node of the work image's tools stage meet the floor of pi? It needs the engine variables of
// TestSandboxDriverOnARealEngine (see integration_test.go). YGG_NODE_FLOOR replaces the floor, to see the test fail:
//
//	YGG_NODE_FLOOR=99.0 go test -tags sandbox -run '^TestToolsStageNodeMeetsPisFloor$' -count=1 -v ./sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestToolsStageNodeMeetsPisFloor(t *testing.T) {
	socket, tree, engineTree := itEnv(t)
	floor := piNodeFloor
	if v := os.Getenv("YGG_NODE_FLOOR"); v != "" {
		floor = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	work, err := os.MkdirTemp(tree, "node-floor-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(work) })
	d, err := New(socket, Config{Mounts: []PathMap{{Host: tree, Engine: engineTree}}, Images: ImagesFor(itStack), UID: os.Getuid(), GID: os.Getgid()}, work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.run(ctx, d.Podman, "version"); err != nil {
		t.Skipf("podman is not usable: %v", err)
	}
	if err := d.Pull(ctx, NodeImage); err != nil {
		t.Fatalf("Pull(NodeImage) = %v", err)
	}

	dir, err := os.MkdirTemp(work, "build-")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeBuildContext(dir); err != nil {
		t.Fatal(err)
	}
	tag := "localhost/ygg-node-floor-test:" + strings.ToLower(filepath.Base(work))
	t.Cleanup(func() { _, _ = d.run(context.Background(), d.Podman, "rmi", "-f", tag) })
	if _, err := d.run(ctx, d.Podman, buildArgs("tools", tag, dir, itStack)...); err != nil {
		t.Fatalf("building the tools stage: %v", err)
	}
	out, err := d.run(ctx, d.Podman, "run", "--rm", "--pull=never", "--entrypoint", "/opt/ygg/bin/node", tag, "--version")
	if err != nil {
		t.Fatalf("node --version in the tools stage: %v", err)
	}
	version := strings.TrimSpace(string(out))
	below, err := nodeVersionBelow(version, floor)
	if err != nil {
		t.Fatal(err)
	}
	if below {
		t.Fatal(nodeFloorMessage(version, floor))
	}
}
