package pi

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// fake is a sandbox that answers pi --version and prints one canned stream for the session.
type fake struct {
	stdout string
	stderr string
	err    error // what the session command returns, beside its output
	exit   int
	calls  []gungnir.Cmd
	prompt string
}

func (f *fake) Run(_ context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	f.calls = append(f.calls, c)
	if c.Argv[0] == "pi" && len(c.Argv) > 1 && c.Argv[1] == "--version" {
		_, _ = c.Stdout.Write([]byte("1.10.0\n"))
		return gungnir.ExecResult{}, nil
	}
	if c.Stdin != nil {
		b, _ := io.ReadAll(c.Stdin)
		f.prompt = string(b)
	}
	_, _ = c.Stdout.Write([]byte(f.stdout))
	if c.Stderr != nil {
		_, _ = c.Stderr.Write([]byte(f.stderr))
	}
	return gungnir.ExecResult{ExitCode: f.exit}, f.err
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join("testdata", name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// own is a place at an endpoint of the operator's own, where the model takes no effort. The gateway of a test is made up.
var (
	own           = agent.Place{Kind: agent.OwnEndpoint, Model: "qwen3.8-27b", Context: 102400, Output: 32768}
	madeUpGateway = &gungnir.SessionGateway{URL: "http://ygg-gateway:8443", Placeholder: "made-up-placeholder"}
)

// agentAt makes the adapter as the engine does.
func agentAt(t *testing.T, place agent.Place, env agent.Env) *Agent {
	t.Helper()
	a, err := Spec().Make(agent.Settings{}, place, env)
	if err != nil {
		t.Fatal(err)
	}
	return a.(*Agent)
}

func ownAgent(t *testing.T) *Agent {
	t.Helper()
	return agentAt(t, own, agent.Env{Getenv: func(string) string { return "" }})
}

func task(f *fake, t *testing.T) gungnir.Task {
	t.Helper()
	return gungnir.Task{Node: "review", Attempt: 1, Prompt: "Review it.", Model: own.Model, Gateway: madeUpGateway, Sandbox: f, TranscriptDir: t.TempDir()}
}

func dur(d time.Duration) *time.Duration { return &d }

func TestTheAgentIsWhatTheTaskAsksOf(t *testing.T) {
	a := ownAgent(t)
	if a.Name() != "pi" || !a.Submits() || a.ReadsImages() {
		t.Errorf("Name = %q, Submits = %v, ReadsImages = %v; want pi, true, false", a.Name(), a.Submits(), a.ReadsImages())
	}
}

func TestNewRefuses(t *testing.T) {
	kind := func(k string) agent.Place { p := own; p.Kind = k; return p }
	for _, c := range []struct {
		name  string
		place agent.Place
		cfg   Config
		want  string
	}{
		{"the endpoint of Claude Code", kind(schema.EndpointClaude), Config{}, `an endpoint of the kind "claude" can't serve it`},
		{"an unknown kind", kind("another"), Config{}, `an endpoint of the kind "another" can't serve it`},
		{"no kind", kind(""), Config{}, `an endpoint of the kind "" can't serve it`},
		{"a negative inactivity", own, Config{Inactivity: dur(-time.Second)}, "inactivity -1s is negative"},
		{"an unknown privacy", own, Config{Privacy: "private"}, `privacy "private" is neither standard nor strict`},
	} {
		_, err := New(c.place, c.cfg)
		if err == nil || !strings.HasPrefix(err.Error(), "pi: ") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: New() error = %v, want the prefix %q and %q", c.name, err, "pi: ", c.want)
		}
	}
}

func TestTheTaskAskingForAnotherModelIsRefused(t *testing.T) {
	tk := task(&fake{}, t)
	tk.Model = "other"
	if _, err := ownAgent(t).Run(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "pi: the task's model") {
		t.Errorf("Run() error = %v, want the task's model refused", err)
	}
}

// The command as data (spec §3.2, §3.3): the argv, the names of the environment (never its values) and the bytes of
// the two files the script writes.
func TestCommandAtAnOwnEndpoint(t *testing.T) {
	const wantScript = `set -eu
dir=$(mktemp -d "${HOME:-/tmp}/pi.XXXXXX")
trap 'rm -rf "$dir"' EXIT
umask 077
printf '%s' "$YGG_PI_MODELS" > "$dir/models.json"
printf '%s' "$YGG_PI_SETTINGS" > "$dir/settings.json"
PI_CODING_AGENT_DIR="$dir" PI_OFFLINE=1 exec pi "$@"
`
	const wantModels = `{"providers":{"endpoint":{"baseUrl":"http://ygg-gateway:8443","api":"openai-completions","apiKey":"made-up-placeholder","compat":{"supportsDeveloperRole":false,"supportsStore":false,"maxTokensField":"max_tokens","thinkingFormat":"openai","supportsReasoningEffort":false,"sendSessionAffinityHeaders":false},"models":[{"id":"qwen3.8-27b","name":"qwen3.8-27b","reasoning":true,"input":["text"],"contextWindow":102400,"maxTokens":32768}]}}}`
	const wantSettings = `{"compaction":{"enabled":false},"retry":{"enabled":true,"maxRetries":3},"httpIdleTimeoutMs":0}`
	flags := []string{"--mode", "json", "--no-session", "--no-context-files", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-mcp", "--no-approve",
		"--model", "endpoint/qwen3.8-27b", "--thinking", "off", "--tools"}
	a := ownAgent(t)
	for _, c := range []struct {
		name     string
		mod      func(*gungnir.Task)
		tail     []string
		envNames []string
	}{
		{"no output", func(*gungnir.Task) {}, []string{"read,bash,edit,write,grep,find,ls"}, []string{"YGG_PI_MODELS", "YGG_PI_SETTINGS"}},
		{"an output", func(tk *gungnir.Task) { tk.Output = "ygg.review/v1" },
			[]string{"read,bash,edit,write,grep,find,ls,ygg_submit,ygg_check", "-e", "/opt/ygg/lib/pi/pi-bridge.js"},
			[]string{"YGG_OUTPUT_CONTRACT", "YGG_PI_MODELS", "YGG_PI_SETTINGS"}},
	} {
		tk := task(&fake{}, t)
		c.mod(&tk)
		cmd, err := newDriver(a, tk).Command(tk)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		want := append(append([]string{"sh", "-c", wantScript, "pi-session"}, flags...), c.tail...)
		if !slices.Equal(cmd.Argv, want) {
			t.Errorf("%s: argv =\n%q\nwant\n%q", c.name, cmd.Argv, want)
		}
		var names []string
		for k := range cmd.Env {
			names = append(names, k)
		}
		slices.Sort(names)
		if !slices.Equal(names, c.envNames) {
			t.Errorf("%s: env names = %v, want %v", c.name, names, c.envNames)
		}
		if cmd.Env["YGG_PI_MODELS"] != wantModels {
			t.Errorf("%s: models.json =\n%s\nwant\n%s", c.name, cmd.Env["YGG_PI_MODELS"], wantModels)
		}
		if cmd.Env["YGG_PI_SETTINGS"] != wantSettings {
			t.Errorf("%s: settings.json = %s, want %s", c.name, cmd.Env["YGG_PI_SETTINGS"], wantSettings)
		}
		if tk.Output != "" && cmd.Env["YGG_OUTPUT_CONTRACT"] != "ygg.review/v1" {
			t.Errorf("%s: YGG_OUTPUT_CONTRACT = %q", c.name, cmd.Env["YGG_OUTPUT_CONTRACT"])
		}
	}
}

// The script is a constant: no model data, no key and no task text is in it.
func TestTheScriptHoldsNoDataOfTheSession(t *testing.T) {
	a := ownAgent(t)
	tk := task(&fake{}, t)
	tk.Prompt = "SECRET-PROMPT"
	cmd, err := newDriver(a, tk).Command(tk)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"qwen", "ygg-gateway", "SECRET-PROMPT", "8443", "made-up"} {
		if strings.Contains(cmd.Argv[2], bad) {
			t.Errorf("the script holds %q", bad)
		}
	}
	if cmd.Argv[2] != script {
		t.Error("the script of the command is not the package's constant")
	}
}

func TestTheAllowlistReachesPiExceptWhatTheAdapterOwns(t *testing.T) {
	host := map[string]string{"A_MADE_UP_NAME": "of-the-host", "EMPTY": ""}
	a := agentAt(t, own, agent.Env{Getenv: func(k string) string { return host[k] }})
	tk := task(&fake{}, t)
	tk.EnvAllowlist = []string{"A_MADE_UP_NAME", "EMPTY", "NOT_SET"}
	cmd, err := newDriver(a, tk).Command(tk)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env["A_MADE_UP_NAME"] != "of-the-host" {
		t.Errorf("A_MADE_UP_NAME = %q, want the host's value", cmd.Env["A_MADE_UP_NAME"])
	}
	for _, k := range []string{"EMPTY", "NOT_SET"} {
		if _, has := cmd.Env[k]; has {
			t.Errorf("%s is in the environment though the host has no value for it", k)
		}
	}
	for _, k := range []string{"PI_CODING_AGENT_DIR", "PI_OFFLINE", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "YGG_PI_MODELS", "YGG_OUTPUT_CONTRACT",
		"OPENROUTER_API_KEY", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"} {
		tk.EnvAllowlist = []string{k}
		if _, err := newDriver(a, tk).Command(tk); err == nil || !strings.HasPrefix(err.Error(), "pi: "+k) {
			t.Errorf("allowlist %s: error = %v, want a refusal that names it", k, err)
		}
	}
}

// Review focus 5: pi reads all of stdin before it starts, and hangs when stdin never ends (pi#10415), so the prompt is
// on stdin, which ends, for every command, an empty prompt included.
func TestPromptIsOnStdinAndStdinCloses(t *testing.T) {
	for _, prompt := range []string{"Review it.", ""} {
		tk := task(&fake{}, t)
		tk.Prompt = prompt
		cmd, err := newDriver(ownAgent(t), tk).Command(tk)
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Stdin == nil {
			t.Fatalf("prompt %q: Stdin is nil: the session would inherit a stdin that may never end", prompt)
		}
		done := make(chan string, 1)
		go func() { b, _ := io.ReadAll(cmd.Stdin); done <- string(b) }()
		select {
		case got := <-done:
			if got != prompt {
				t.Errorf("stdin = %q, want %q", got, prompt)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("prompt %q: stdin does not end", prompt)
		}
	}
	f := &fake{stdout: fixture(t, "stream-text.jsonl")}
	if _, err := ownAgent(t).Run(context.Background(), task(f, t)); err != nil {
		t.Fatal(err)
	}
	if f.prompt != "Review it." {
		t.Errorf("the prompt the session read on stdin = %q", f.prompt)
	}
}

func TestTheVersionIsAskedOnceInTheSandbox(t *testing.T) {
	f := &fake{stdout: fixture(t, "stream-text.jsonl")}
	r, err := ownAgent(t).Run(context.Background(), task(f, t))
	if err != nil {
		t.Fatal(err)
	}
	if r.CLIVersion != "1.10.0" {
		t.Errorf("CLIVersion = %q; want 1.10.0", r.CLIVersion)
	}
	var probes int
	for _, c := range f.calls {
		if c.Argv[0] == "pi" {
			probes++
			if !slices.Equal(c.Argv, []string{"pi", "--version"}) || c.Env["PI_OFFLINE"] != "1" {
				t.Errorf("version probe = %q with %v", c.Argv, c.Env)
			}
		}
	}
	if probes != 1 {
		t.Errorf("%d version probes, want 1", probes)
	}
}

func TestInactivityDefaultsToFiveMinutes(t *testing.T) {
	if got := ownAgent(t).inactivity(); got != 5*time.Minute || DefaultInactivity != 5*time.Minute {
		t.Errorf("default = %v, want 5m", got)
	}
	a := agentWith(t, dur(0))
	if got := a.inactivity(); got != 0 {
		t.Errorf("explicit 0 = %v, want 0", got)
	}
	a = agentWith(t, dur(90*time.Second))
	if got := a.inactivity(); got != 90*time.Second {
		t.Errorf("set = %v, want 90s", got)
	}
}

// The adapter's guard alone ends a silent session. A limit of pi's own, also one of the same length, can end a request
// first, and pi then sends it again.
func TestPiHasNoLimitOfItsOwnForASilentServer(t *testing.T) {
	const want = `{"compaction":{"enabled":false},"retry":{"enabled":true,"maxRetries":3},"httpIdleTimeoutMs":0}`
	for name, inactivity := range map[string]*time.Duration{"nil": nil, "zero": dur(0), "2m": dur(2 * time.Minute), "30m": dur(30 * time.Minute)} {
		t.Run(name, func(t *testing.T) {
			tk := task(&fake{}, t)
			cmd, err := newDriver(agentWith(t, inactivity), tk).Command(tk)
			if err != nil {
				t.Fatal(err)
			}
			if got := cmd.Env["YGG_PI_SETTINGS"]; got != want {
				t.Errorf("settings.json = %s, want %s", got, want)
			}
		})
	}
}

func TestTheInactivityOfTheSettingsReachesTheSession(t *testing.T) {
	a, err := Spec().Make(agent.Settings{Inactivity: "90s"}, own, agent.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if got := a.(*Agent).inactivity(); got != 90*time.Second {
		t.Errorf("inactivity = %v, want 90s", got)
	}
}
