//go:build sandbox

package sandbox

// The prompt of an OpenCode session goes on stdin, through the driver's exec. A real
// reviewer session answered "Ready to help. What would you like to do?", which is what OpenCode says to an
// empty message (the real-agent smoke, v0-H17). This test finds out whether the prompt reaches OpenCode
// through the sandbox. It costs nothing: a stand-in provider runs inside the same command, on the loopback
// interface, and records the requests. Set the same variables as for TestSandboxDriverOnARealEngine, then run:
//
//	go test -tags sandbox -run TestAnOpenCodePromptOnStdinReachesTheProvider -v -timeout 40m ./sandbox

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/opencode"
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// A provider that records every request body in the file named by its first argument and answers 500.
const recordingProvider = `import http.server, sys
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("content-length", 0))).decode("utf8", "replace")
        open(sys.argv[1], "a").write(body + "\n")
        self.send_response(500); self.end_headers(); self.wfile.write(b'{"error":{"message":"stand-in"}}')
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", int(sys.argv[2])), H).serve_forever()
`

// oneCommand is a sandbox that keeps the session's command and runs nothing.
type oneCommand struct{ gungnir.Cmd }

func (o *oneCommand) Run(_ context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if c.Stdin != nil {
		o.Cmd = c
	}
	return gungnir.ExecResult{}, nil
}

func TestAnOpenCodePromptOnStdinReachesTheProvider(t *testing.T) {
	socket, tree, engineTree := itEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	cfg := Config{Mounts: []PathMap{{Host: tree, Engine: engineTree}}, Images: ImagesFor(itStack), UID: os.Getuid(), GID: os.Getgid()}
	work, err := os.MkdirTemp(tree, "work-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(work) })
	d, err := New(socket, cfg, work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.run(ctx, d.Podman, "image", "exists", cfg.Images.Work); err != nil {
		t.Logf("building the images (a few minutes)")
		if _, err := d.Build(ctx, itStack); err != nil {
			t.Fatalf("Build() = %v", err)
		}
	}
	env, err := d.Up(ctx, itTree(t, tree))
	if err != nil {
		t.Fatalf("Up() = %v", err)
	}
	t.Cleanup(func() { d.Down(context.Background(), env) })

	// The adapter makes the command, as a reviewer gets it (read only, strict privacy). Its gateway is the stand-in.
	adapter, err := opencode.New(agent.Place{Kind: schema.EndpointOpenRouter, Model: "deepseek/deepseek-v4-flash", Context: 100000, Output: 8000},
		opencode.Config{Privacy: "strict"})
	if err != nil {
		t.Fatal(err)
	}
	const marker = "STDIN-MARKER-7f3a9c"
	command := &oneCommand{}
	adapter.Run(ctx, gungnir.Task{Node: "review", Attempt: 1, ReadOnly: true, MaxTurns: 10, Sandbox: command, TranscriptDir: t.TempDir(),
		Prompt:  "Review the work in this repository against the brief.\n\n" + marker + "\n",
		Gateway: &gungnir.SessionGateway{URL: "http://127.0.0.1:18080/v1", Placeholder: "stand-in-key"}})
	if len(command.Argv) == 0 {
		t.Fatal("the adapter ran no session")
	}
	script := `d=$(mktemp -d); printf '%s' "$PROVIDER" > "$d/provider.py"; ` +
		`python3 "$d/provider.py" "$d/requests" 18080 & sleep 1; ` +
		`timeout 90 "$@" >/dev/null 2>&1; ` +
		`grep -c ` + marker + ` "$d/requests"`
	argv := append([]string{"sh", "-c", script, "sh"}, command.Argv...)
	command.Env["PROVIDER"] = recordingProvider
	var out bytes.Buffer
	res, err := d.Exec(ctx, env, gungnir.Cmd{Argv: argv, Stdin: command.Stdin, Stdout: &out, Stderr: &out, Env: command.Env})
	if err != nil {
		t.Fatalf("Exec() = %v", err)
	}
	got := strings.TrimSpace(out.String())
	if res.ExitCode != 0 || got == "" || got == "0" {
		t.Errorf("the provider saw the prompt %q times (exit %d): the prompt on stdin did not reach OpenCode through the sandbox", got, res.ExitCode)
	}
}
