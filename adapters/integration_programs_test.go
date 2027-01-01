//go:build sandbox

package adapters

// What the pinned OpenCode and pi really send, for the settings that the adapters give them (change model-endpoints, R10
// to R12). Each adapter runs whole sessions of its program in the sandbox's work image. The endpoint is a stand-in in the
// same container (testdata/standin.js), which has no network at all. It costs nothing. The container has at most one CPU
// and 1 GB, is named for this run alone and is removed by name.
//
// Run it whenever the pin of OpenCode or of pi moves. YGG_SANDBOX_ENGINE is the engine's socket, as for the tests of
// package sandbox. YGG_SANDBOX_IMAGE names another work image than the one of this code; the versions in it must be the
// pinned ones all the same. From the yggdrasil repository:
//
//	scripts/ygg-engine.sh run -- sh -c 'cd GLEIPNIR && YGG_SANDBOX_ENGINE=$CONTAINER_HOST go test -tags sandbox -count=1 -v ./adapters'

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/sandbox"
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// box is the container with the stand-in, as the sandbox of a session.
type box struct {
	engine, name string
	sessions     []string // the placeholders of the sessions that ran here
}

func (b *box) podman(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "podman", append([]string{"--url", b.engine}, args...)...) //nolint:gosec // the test's own arguments
}

func newBox(t *testing.T) *box {
	t.Helper()
	engine := os.Getenv("YGG_SANDBOX_ENGINE")
	if engine == "" {
		t.Skip("set YGG_SANDBOX_ENGINE to run the integration tests")
	}
	image := cmp.Or(os.Getenv("YGG_SANDBOX_IMAGE"), sandbox.FactoryImages().Work)
	b := &box{engine: engine, name: "ygg-programs-it-" + random(4)}
	if out, err := b.podman(t.Context(), "image", "exists", image).CombinedOutput(); err != nil {
		t.Fatalf("the work image %s is not there (%v %s); build it with `ygg sandbox build`, or name one in YGG_SANDBOX_IMAGE", image, err, out)
	}
	standin, err := os.ReadFile("testdata/standin.js")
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
			break
		}
		if i == 100 {
			t.Fatalf("the stand-in did not start: %v %s", err, out)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// A request with another key than its session's is in a file of its own.
	t.Cleanup(func() {
		out, err := b.podman(context.Background(), "exec", b.name, "ls", "/tmp/requests").Output()
		slices.Sort(b.sessions)
		if got := strings.Fields(string(out)); err != nil || !slices.Equal(got, b.sessions) {
			t.Errorf("the stand-in has requests of %v, %v; want those of the sessions alone, %v", got, err, b.sessions)
		}
	})
	return b
}

func (b *box) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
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

// pins are the adapters under test, with the version of their program.
var pins = map[string]string{"opencode": sandbox.OpenCode, "pi": sandbox.Pi}

func place(kind, model, effort string) agent.Place {
	p := agent.Place{Kind: kind, Model: model, Context: 100000, Output: 8000, Effort: effort}
	if effort != "" {
		p.Efforts = []string{effort}
	}
	return p
}

// fields are the names at the top of a request that these tests know. Another one may say something of the effort, or of
// where the request goes: look at it before it comes here.
var fields = []string{"model", "messages", "tools", "tool_choice", "max_tokens", "stream", "stream_options", "usage", "provider",
	"reasoning", "reasoningEffort", "reasoning_effort",
	"top_p", "top_k"} // how opencode samples a Gemini model, by its name

// strict is what a strict run asks of OpenRouter.
var strict = map[string]any{"data_collection": "deny", "zdr": true, "allow_fallbacks": false}

// requests runs one session of the adapter in a strict run, with these images, and returns the bodies of all its
// requests.
func (b *box) requests(t *testing.T, adapter string, p agent.Place, images ...string) []map[string]any {
	t.Helper()
	a, err := spec(t, adapter).Make(agent.Settings{}, p, agent.Env{Privacy: "strict", Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	placeholder := "made-up-" + random(8)
	b.sessions = append(b.sessions, placeholder)
	r, err := a.Run(t.Context(), gungnir.Task{Node: "n", Attempt: 1, Model: p.Model, Prompt: "Read a.txt.", Images: images, MaxTurns: 10, Timeout: 3 * time.Minute,
		Sandbox: b, TranscriptDir: t.TempDir(), Gateway: &gungnir.SessionGateway{URL: "http://127.0.0.1:8080", Placeholder: placeholder}})
	if err != nil || r.Status != gungnir.StatusOK || r.Output != "ok" {
		t.Fatalf("the session: %+v, %v", r, err)
	}
	if r.CLIVersion != pins[adapter] {
		t.Fatalf("the image has %s %s, and the pin is %s", adapter, r.CLIVersion, pins[adapter])
	}
	out, err := b.podman(t.Context(), "exec", b.name, "cat", "/tmp/requests/"+placeholder).Output()
	if err != nil {
		t.Fatalf("the stand-in has no request with the placeholder: %v", err)
	}
	var bodies []map[string]any
	for line := range bytes.Lines(out) {
		var r struct {
			Path string
			Body map[string]any
		}
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		if r.Path != "/chat/completions" || r.Body["model"] != p.Model {
			t.Errorf("a request to %s for the model %v", r.Path, r.Body["model"])
		}
		for name := range r.Body {
			if !slices.Contains(fields, name) {
				t.Errorf("a request has the field %s, which the test does not know: %v", name, r.Body[name])
			}
		}
		provider, has := r.Body["provider"]
		if p.Kind == schema.EndpointOpenRouter && !reflect.DeepEqual(provider, any(strict)) || p.Kind != schema.EndpointOpenRouter && has {
			t.Errorf("a request to %s has the provider settings %v; want %v at openrouter, and none elsewhere", p.Kind, provider, strict)
		}
		bodies = append(bodies, r.Body)
	}
	// Three answers ask for a tool and the fourth ends the session. One more is a small request of the program's own,
	// such as the one for a title.
	if len(bodies) != 4 {
		t.Errorf("%d requests, want 4", len(bodies))
	}
	return bodies
}

var effortKey = regexp.MustCompile(`(?i)effort|reason|think|budget`)

// efforts lists what the request says of the effort, in any spelling, as path=value.
func efforts(body map[string]any) []string {
	var found []string
	var walk func(path string, v any)
	walk = func(path string, v any) {
		if m, ok := v.(map[string]any); ok {
			for k, v := range m {
				walk(path+"."+k, v)
			}
		} else if effortKey.MatchString(path) {
			found = append(found, fmt.Sprintf("%s=%v", strings.TrimPrefix(path, "."), v))
		}
	}
	for k, v := range body {
		if k != "messages" && k != "tools" {
			walk("."+k, v)
		}
	}
	slices.Sort(found)
	return found
}

var kinds = []string{schema.EndpointOpenRouter, agent.OwnEndpoint}

func TestBothPackagesAreInTheImage(t *testing.T) {
	b := newBox(t)
	for _, kind := range kinds {
		b.requests(t, "opencode", place(kind, "qwen/qwen3.8-27b", ""))
	}
}

func TestTheEffortOfEveryRequest(t *testing.T) {
	const gpt, gemini, claude = "openai/gpt-5.4", "google/gemini-3-flash", "anthropic/claude-sonnet-5"
	// With no effort opencode would choose one by itself here, so the adapter refuses the place.
	refused := []string{"opencode/openrouter/" + gpt, "opencode/openrouter/" + gemini, "opencode/own/" + gpt}
	b := newBox(t)
	for adapter := range pins {
		for _, kind := range kinds {
			for _, model := range []string{gpt, gemini, claude} {
				for effort, word := range map[string]string{"low": "low", "off": "none", "": ""} {
					at := adapter + "/" + kind + "/" + model
					t.Run(at+"/"+cmp.Or(effort, "no effort"), func(t *testing.T) {
						p := place(kind, model, effort)
						if effort == "" && slices.Contains(refused, at) {
							if _, err := spec(t, adapter).Make(agent.Settings{}, p, agent.Env{}); err == nil || !strings.Contains(err.Error(), "efforts") {
								t.Errorf("Make() = %v, want a refusal that asks for the efforts", err)
							}
							return
						}
						var want []string
						switch {
						case word == "":
						case kind == agent.OwnEndpoint:
							want = []string{"reasoning_effort=" + word}
						case adapter == "opencode" && model == gpt: // opencode fills a second field, which holds the same word
							want = []string{"reasoning.effort=" + word, "reasoningEffort=" + word}
						default:
							want = []string{"reasoning.effort=" + word}
						}
						for i, body := range b.requests(t, adapter, p) {
							if got := efforts(body); !slices.Equal(got, want) {
								t.Errorf("request %d says %v, want %v", i, got, want)
							}
						}
					})
				}
			}
		}
	}
}

func TestSignedReasoningComesBack(t *testing.T) {
	b := newBox(t)
	want := []any{
		map[string]any{"type": "reasoning.text", "text": "made up", "signature": "bWFkZSB1cCBzaWduYXR1cmU=", "format": "anthropic-claude-v1", "index": 0.0},
		map[string]any{"type": "reasoning.encrypted", "data": "bWFkZSB1cCBkYXRh", "id": "rs_made_up", "format": "openai-responses-v1", "index": 0.0},
	}
	for _, c := range []struct{ adapter, kind string }{{"opencode", schema.EndpointOpenRouter}, {"pi", schema.EndpointOpenRouter}, {"pi", agent.OwnEndpoint}} {
		for _, model := range []string{"openai/gpt-5.4", "anthropic/claude-sonnet-5"} {
			t.Run(c.adapter+"/"+c.kind+"/"+model, func(t *testing.T) {
				for i, body := range b.requests(t, c.adapter, place(c.kind, model, "low")) {
					var got []any
					for _, m := range body["messages"].([]any) {
						if details, ok := m.(map[string]any)["reasoning_details"].([]any); ok {
							got = append(got, details...)
						}
					}
					if n := min(i, len(want)); len(got) != n || n > 0 && !reflect.DeepEqual(got, want[:n]) {
						t.Errorf("request %d holds the reasoning\n%v\nwant\n%v", i, got, want[:n])
					}
				}
			})
		}
	}
}

// TestAPictureIsSent: the bytes of the picture are in each request of the session, as data and not as a path.
func TestAPictureIsSent(t *testing.T) {
	b := newBox(t)
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 32, 32))); err != nil {
		t.Fatal(err)
	}
	put := b.podman(t.Context(), "exec", "-i", b.name, "sh", "-c", "cat > /tmp/w/one.png")
	put.Stdin = bytes.NewReader(picture.Bytes())
	if out, err := put.CombinedOutput(); err != nil {
		t.Fatalf("putting the picture there: %v %s", err, out)
	}
	want := []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(picture.Bytes())}
	for adapter := range pins {
		for _, kind := range kinds {
			t.Run(adapter+"/"+kind, func(t *testing.T) {
				p := place(kind, "qwen/qwen3.8-27b", "")
				p.Images = true
				for i, body := range b.requests(t, adapter, p, "one.png") {
					var got []string
					for _, m := range body["messages"].([]any) {
						parts, _ := m.(map[string]any)["content"].([]any)
						for _, part := range parts {
							if u, ok := part.(map[string]any)["image_url"].(map[string]any); ok {
								got = append(got, fmt.Sprint(u["url"]))
							}
						}
					}
					if !slices.Equal(got, want) {
						t.Errorf("request %d holds the pictures %.200q, want %.200q", i, got, want)
					}
				}
			})
		}
	}
}
