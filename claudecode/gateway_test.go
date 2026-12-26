package claudecode

import (
	"context"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	gagent "github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"

	"github.com/ouroboric-dev/gungnir"
)

// The token and the gateway of a test are made up here.
const madeUpToken = "made-up-token-0123456789abcdef" //nolint:gosec // no credential: the tests plant it and look for it

var madeUpGateway = gungnir.SessionGateway{URL: "http://ygg-gateway:8443", Placeholder: "made-up-placeholder"}

// everything is a sandbox that keeps all that it is handed: the arguments, the folder, the environment and the
// standard input of every command. A command of the adapter has no other way into the sandbox.
type everything struct {
	stream string
	seen   []string
	envs   []map[string]string
}

func (e *everything) Run(_ context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	e.seen = append(e.seen, c.Argv...)
	e.seen = append(e.seen, c.Dir)
	for k, v := range c.Env {
		e.seen = append(e.seen, k+"="+v)
	}
	e.envs = append(e.envs, maps.Clone(c.Env))
	if c.Stdin != nil {
		b, err := io.ReadAll(c.Stdin)
		if err != nil {
			return gungnir.ExecResult{}, err
		}
		e.seen = append(e.seen, string(b))
	}
	_, err := c.Stdout.Write([]byte(e.stream))
	return gungnir.ExecResult{}, err
}

// hostWithAToken is an adapter on a host that holds the token under every name that a session could be given it by,
// and the names that the adapter asked for.
func hostWithAToken(read *[]string) *Agent {
	return &Agent{Getenv: func(k string) string {
		*read = append(*read, k)
		if k == "LANG" {
			return "C.UTF-8"
		}
		return madeUpToken
	}}
}

// filesIn is the contents of every file under dir.
func filesIn(t *testing.T, dir string) (out []string) {
	t.Helper()
	files := os.DirFS(dir)
	err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(files, p)
		out = append(out, p, string(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestASessionGetsAPlaceholder(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "one.png"), []byte("\x89PNG\r\n\x1a\nmade up"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, task := range map[string]gungnir.Task{
		"plain":           {},
		"with a contract": {Output: "ygg.review/v1", ReadOnly: true},
		"with a picture":  {Images: []string{"one.png"}, Workdir: work},
	} {
		t.Run(name, func(t *testing.T) {
			sb := &everything{stream: okResult + "\n"}
			task.Node, task.Attempt, task.Prompt, task.Model = "build", 1, "Build it.", "sonnet"
			task.Sandbox, task.TranscriptDir, task.EnvAllowlist = sb, t.TempDir(), []string{"LANG"}
			gw := madeUpGateway
			task.Gateway = &gw
			var read []string
			if _, err := hostWithAToken(&read).Run(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"ANTHROPIC_BASE_URL": gw.URL, "CLAUDE_CODE_OAUTH_TOKEN": gw.Placeholder, "LANG": "C.UTF-8"}
			if len(sb.envs) == 0 || !maps.Equal(sb.envs[0], want) {
				t.Errorf("the session's environment %v, want %v", sb.envs, want)
			}
			holds := func(s string) bool { return strings.Contains(s, madeUpToken) }
			found := func() bool {
				return slices.ContainsFunc(append(slices.Clone(sb.seen), filesIn(t, task.TranscriptDir)...), holds)
			}
			if found() {
				t.Errorf("the token is in what the adapter built")
			}
			// Planted in a transcript and looked for again, so that a search that finds nothing means something.
			if err := os.WriteFile(filepath.Join(task.TranscriptDir, "planted.jsonl"), []byte(`{"said":"`+madeUpToken+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if !found() {
				t.Fatal("the search does not find a token that is in a transcript")
			}
			if !slices.Equal(read, []string{"LANG"}) {
				t.Errorf("the adapter asked the host for %v: only the allowed names, and no token", read)
			}
		})
	}
}

func TestNoGatewayNoSession(t *testing.T) {
	const want = "claude-code: a session needs the gateway, and this task has none"
	for name, gw := range map[string]*gungnir.SessionGateway{
		"none":           nil,
		"no address":     {Placeholder: madeUpGateway.Placeholder},
		"no placeholder": {URL: madeUpGateway.URL},
	} {
		t.Run(name, func(t *testing.T) {
			sb := &everything{stream: okResult + "\n"}
			dir := t.TempDir()
			var read []string
			_, err := hostWithAToken(&read).Run(context.Background(), gungnir.Task{Node: "build", Attempt: 1, Prompt: "x", Model: "sonnet",
				Sandbox: sb, TranscriptDir: dir, Gateway: gw})
			if err == nil || err.Error() != want {
				t.Errorf("Run() = %v, want %q", err, want)
			}
			if len(sb.seen) != 0 || len(sb.envs) != 0 || len(filesIn(t, dir)) != 0 || len(read) != 0 {
				t.Errorf("something started: commands %v, files %v, read %v", sb.seen, filesIn(t, dir), read)
			}
		})
	}
}

func TestTheTokenVariableIsRefused(t *testing.T) {
	// By the start of a name, so that a name that a later version of the program reads is refused too.
	refuse := []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY", "ANTHROPIC_MODEL",
		"ANTHROPIC_A_NAME_OF_LATER", "CLAUDE_CONFIG_DIR", "CLAUDE_A_NAME_OF_LATER", "OPENROUTER_API_KEY",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"}
	for _, name := range refuse {
		sb := &everything{stream: okResult + "\n"}
		gw := madeUpGateway
		var read []string
		_, err := hostWithAToken(&read).Run(context.Background(), gungnir.Task{Node: "build", Attempt: 1, Prompt: "x", Model: "sonnet",
			Sandbox: sb, TranscriptDir: t.TempDir(), Gateway: &gw, EnvAllowlist: []string{name}})
		if err == nil || !strings.Contains(err.Error(), name) || len(sb.seen) != 0 || len(read) != 0 {
			t.Errorf("an allowlist with %s: %v; ran %v, read %v", name, err, sb.seen, read)
		}
	}
	// A name that only holds one of those words is passed.
	for _, name := range []string{"LANG", "MY_ANTHROPIC_KEY", "CLAUDEX", "PROXY_MODE"} {
		sb := &everything{stream: okResult + "\n"}
		gw := madeUpGateway
		var read []string
		if _, err := hostWithAToken(&read).Run(context.Background(), gungnir.Task{Node: "build", Attempt: 1, Prompt: "x", Model: "sonnet",
			Sandbox: sb, TranscriptDir: t.TempDir(), Gateway: &gw, EnvAllowlist: []string{name}}); err != nil {
			t.Errorf("an allowlist with %s: %v", name, err)
		}
	}
}

func TestTheModelsOfARole(t *testing.T) {
	spec := Spec()
	if got := spec.Hosts(schema.Role{Agent: "claude-code", Model: "sonnet"}); len(got) != 0 {
		t.Errorf("Hosts = %v: the session reaches the gateway, and no host", got)
	}
	if spec.Gateway == nil {
		t.Fatal("the adapter names no gateway")
	}
	for model, full := range map[string]string{"sonnet": "claude-sonnet-5-5", "opus": "claude-opus-5-5",
		"claude-sonnet-5": "claude-sonnet-5", "claude-sonnet-5-5": "claude-sonnet-5-5", "claude-opus-5-5": "claude-opus-5-5"} {
		need, err := gagent.Registry{spec}.Gateway(schema.Role{Agent: "claude-code", Model: model})
		if err != nil || need == nil || need.Provider != "anthropic" || !slices.Equal(need.Models, []string{full}) {
			t.Errorf("%s: %+v, %v; want anthropic and %s", model, need, err, full)
		}
	}
	need, err := spec.Gateway(schema.Role{Agent: "claude-code", Model: "haiku"})
	if need != nil || err == nil {
		t.Fatalf("haiku: %+v, %v; want a refusal", need, err)
	}
	for _, name := range []string{"haiku", "sonnet", "opus", "claude-sonnet-5", "claude-sonnet-5-5", "claude-opus-5-5"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the refusal %q does not name %s", err, name)
		}
	}
}
