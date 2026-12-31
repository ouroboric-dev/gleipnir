//go:build sandbox

package adapters

// The search tools of OpenCode and pi run rg and fd, which the sandbox's work image has to hold: a session can't fetch
// them. Each adapter runs whole sessions of its program in the work image, in a container with no network. The model is a
// stand-in in the same container (testdata/search-standin.js), so it costs nothing. The container has at most one CPU and
// 1 GB, is named for this run alone and is removed by name.
//
// YGG_SANDBOX_ENGINE is the engine's socket, as for the tests of package sandbox. YGG_SANDBOX_IMAGE names another work
// image than the one of this code. From the yggdrasil repository:
//
//	scripts/ygg-engine.sh run -- sh -c 'cd GLEIPNIR && YGG_SANDBOX_ENGINE=$CONTAINER_HOST go test -tags sandbox -run TestTheSearchTools -count=1 -v ./adapters'

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/pi"
	"github.com/ouroboric-dev/gleipnir/sandbox"
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
)

// searchBox is the container of the stand-in, as the sandbox of a session.
type searchBox struct{ engine, name string }

func (b searchBox) podman(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "podman", append([]string{"--url", b.engine}, args...)...) //nolint:gosec // the test's own arguments
}

func (b searchBox) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	args := []string{"exec", "-i", "-w", "/tmp/w"}
	for k, v := range c.Env {
		args = append(args, "-e", k+"="+v)
	}
	// Each command has a home of its own: no session finds what another one left.
	args = append(args, b.name, "sh", "-c", `HOME=$(mktemp -d) && export HOME && exec "$@"`, "sh")
	p := b.podman(ctx, append(args, c.Argv...)...)
	p.Stdin, p.Stdout, p.Stderr = c.Stdin, c.Stdout, c.Stderr
	err := p.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return gungnir.ExecResult{ExitCode: exit.ExitCode()}, nil
	}
	return gungnir.ExecResult{}, err
}

func newSearchBox(t *testing.T) searchBox {
	t.Helper()
	engine := os.Getenv("YGG_SANDBOX_ENGINE")
	if engine == "" {
		t.Skip("set YGG_SANDBOX_ENGINE to run the integration tests")
	}
	image := cmp.Or(os.Getenv("YGG_SANDBOX_IMAGE"), sandbox.FactoryImages().Work)
	b := searchBox{engine: engine, name: "ygg-search-it-" + strings.ToLower(rand.Text()[:8])}
	if out, err := b.podman(t.Context(), "image", "exists", image).CombinedOutput(); err != nil {
		t.Fatalf("the work image %s is not there (%v %s); build it with `ygg sandbox build`, or name one in YGG_SANDBOX_IMAGE", image, err, out)
	}
	standin, err := os.ReadFile("testdata/search-standin.js")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if out, err := b.podman(context.Background(), "rm", "-f", "-i", "-t", "0", b.name).CombinedOutput(); err != nil {
			t.Errorf("removing %s: %v %s", b.name, err, out)
		}
	})
	// The log is a file: the system's journal, which podman may use, drops lines when the machine is busy.
	if out, err := b.podman(t.Context(), "run", "-d", "--pull=never", "--log-driver", "k8s-file", "--name", b.name, "--network", "none", "--cpus", "1", "--memory", "1g",
		"--cap-drop", "all", "--user", "1000:1000", "--entrypoint", "node", image, "-e", string(standin)).CombinedOutput(); err != nil {
		t.Fatalf("starting the stand-in: %v %s", err, out)
	}
	for i := 0; ; i++ {
		out, err := b.podman(t.Context(), "logs", b.name).CombinedOutput()
		if strings.Contains(string(out), "ready") {
			return b
		}
		if i == 100 {
			t.Fatalf("the stand-in did not start: %v %s", err, out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestTheSearchToolsOfOpenCodeAndPiWorkWithNoNetwork(t *testing.T) {
	b := newSearchBox(t)
	const url = "http://127.0.0.1:8080/v1"
	for name, make := range map[string]func(model string) (gungnir.Agent, error){
		"opencode": func(model string) (gungnir.Agent, error) {
			return spec(t, "opencode").Make(agent.Settings{}, agent.Place{Kind: agent.OwnEndpoint, Model: model, Context: 100000, Output: 8000}, agent.Env{})
		},
		"pi": func(model string) (gungnir.Agent, error) {
			return pi.New("local/"+model, pi.Config{Price: &pi.Price{Input: 1, Output: 1}, Local: &pi.Local{BaseURL: url, Context: 100000, Output: 8000}})
		},
	} {
		// A read-only role has no shell, so these tools are all it can search with.
		for role, readOnly := range map[string]bool{"reads": true, "writes": false} {
			t.Run(name+" "+role, func(t *testing.T) {
				id := name + "-" + role
				a, err := make(id)
				if err != nil {
					t.Fatal(err)
				}
				r, err := a.Run(t.Context(), gungnir.Task{Node: "n", Attempt: 1, Prompt: "Search.", ReadOnly: readOnly, MaxTurns: 10,
					Timeout: 3 * time.Minute, Sandbox: b, TranscriptDir: t.TempDir(), Gateway: &gungnir.SessionGateway{URL: url, Placeholder: "made-up"}})
				if err != nil || r.Status != gungnir.StatusOK || r.Output != "ok" {
					t.Fatalf("the session: %+v, %v", r, err)
				}
				out, err := b.podman(t.Context(), "exec", b.name, "cat", "/tmp/results/"+id).Output()
				var results []string
				if err != nil || json.Unmarshal(out, &results) != nil || len(results) != 2 {
					t.Fatalf("the stand-in has the results %q, %v; want two", out, err)
				}
				if !strings.Contains(results[0], "deep/down/one.lost") {
					t.Errorf("a search for the name *.lost gave %q", results[0])
				}
				if !strings.Contains(results[1], "deep/two.txt") || !strings.Contains(results[1], "the marmalade is here") {
					t.Errorf("a search for the word marmalade gave %q", results[1])
				}
			})
		}
	}
}
