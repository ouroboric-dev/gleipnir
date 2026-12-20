package pi

import (
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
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

const localModel = "local/qwen3.8-27b"

func localConfig() Config {
	return Config{
		Price:  &Price{Input: 0.10, Output: 0.40},
		Local:  &Local{BaseURL: "http://ygg-models:8089/v1", Context: 102400, Output: 32768},
		Getenv: func(string) string { return "" },
	}
}

func localAgent(t *testing.T) *Agent {
	t.Helper()
	a, err := New(localModel, localConfig())
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func task(f *fake, t *testing.T) gungnir.Task {
	t.Helper()
	return gungnir.Task{Node: "review", Attempt: 1, Prompt: "Review it.", Model: localModel, Sandbox: f, TranscriptDir: t.TempDir()}
}

func dur(d time.Duration) *time.Duration { return &d }

func TestTheAgentIsWhatTheTaskAsksOf(t *testing.T) {
	a := localAgent(t)
	if a.Name() != "pi" || !a.Submits() || a.ReadsImages() {
		t.Errorf("Name = %q, Submits = %v, ReadsImages = %v; want pi, true, false", a.Name(), a.Submits(), a.ReadsImages())
	}
}

func TestNewRefuses(t *testing.T) {
	mod := func(f func(*Config)) Config { c := localConfig(); f(&c); return c }
	for _, c := range []struct {
		name  string
		model string
		cfg   Config
		want  string
	}{
		{"a model of neither kind", "sonnet", localConfig(), `model "sonnet" must be openrouter/<id> or local/<name>`},
		{"an empty OpenRouter id", "openrouter/", localConfig(), "must be openrouter/<id> or local/<name>"},
		{"a bad local name", "local/Bad Name", localConfig(), "is not local/<name> with a name of 1 to 64 characters"},
		{"a negative inactivity", localModel, mod(func(c *Config) { c.Inactivity = dur(-time.Second) }), "inactivity -1s is negative"},
		{"an unknown privacy on a local model", localModel, mod(func(c *Config) { c.Privacy = "private" }), `privacy "private" is neither standard nor strict`},
		{"an unknown privacy on OpenRouter", "openrouter/x/y", Config{Privacy: "private"}, `privacy "private" is neither standard nor strict`},
		{"a bad reasoning value on OpenRouter", "openrouter/x/y", Config{Reasoning: "ultra"}, `reasoning "ultra" is not one of low, medium, high or off`},
		{"reasoning on a local model", localModel, mod(func(c *Config) { c.Reasoning = "high" }), "a local model sets no reasoning effort: the model list sets it"},
		{"no model server", localModel, mod(func(c *Config) { c.Local = nil }), "needs the model server's base URL"},
		{"no context size", localModel, mod(func(c *Config) { c.Local = &Local{BaseURL: "http://m:1/v1", Output: 10} }), "needs a context size and an output limit"},
		{"no output limit", localModel, mod(func(c *Config) { c.Local = &Local{BaseURL: "http://m:1/v1", Context: 10} }), "needs a context size and an output limit"},
		{"no price", localModel, mod(func(c *Config) { c.Price = nil }), "needs a price above 0 for input and output"},
		{"an input price of 0", localModel, mod(func(c *Config) { c.Price = &Price{Output: 1} }), "needs a price above 0 for input and output"},
		{"a NaN output price", localModel, mod(func(c *Config) { c.Price = &Price{Input: 1, Output: math.NaN()} }), "the output price is NaN"},
		{"an infinite cache read price", localModel, mod(func(c *Config) { c.Price = &Price{Input: 1, Output: 1, CacheRead: math.Inf(1)} }), "the cache read price is +Inf"},
		{"a negative cache write price", localModel, mod(func(c *Config) { c.Price = &Price{Input: 1, Output: 1, CacheWrite: -1} }), "the cache write price is -1"},
		{"a negative price on OpenRouter", "openrouter/x/y", Config{Price: &Price{Input: -1}}, "the input price is -1"},
	} {
		_, err := New(c.model, c.cfg)
		if err == nil || !strings.HasPrefix(err.Error(), "pi: ") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: New() error = %v, want the prefix %q and %q", c.name, err, "pi: ", c.want)
		}
	}
}

// What a later task adds is refused by name until it arrives, so a role never gets a session that ignores a setting.
func TestWhatLaterTasksAddIsRefusedByName(t *testing.T) {
	for name, c := range map[string]struct {
		model string
		cfg   Config
	}{
		"an OpenRouter model": {"openrouter/x/y", Config{Getenv: func(string) string { return "k" }}},
		"images":              {localModel, func() Config { c := localConfig(); c.Images = true; return c }()},
	} {
		if _, err := New(c.model, c.cfg); err == nil || !strings.HasPrefix(err.Error(), "pi: ") || !strings.Contains(err.Error(), "not yet supported") {
			t.Errorf("%s: New() error = %v, want pi: ... not yet supported", name, err)
		}
	}
	tk := task(&fake{}, t)
	tk.ReadOnly = true
	if _, err := localAgent(t).Run(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "pi: read-only roles are not yet supported") {
		t.Errorf("a read-only task: Run() error = %v", err)
	}
	tk = task(&fake{}, t)
	tk.Images = []string{"a.png"}
	if _, err := localAgent(t).Run(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "pi: ") {
		t.Errorf("a task with images: Run() error = %v", err)
	}
}

func TestACacheAndAPriceAreAcceptedForALocalModel(t *testing.T) {
	cfg := localConfig()
	cfg.Privacy = "strict" // a local model sends nothing outside the machine, so strict is met as it is
	cfg.Price = &Price{Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 1.25}
	if _, err := New(localModel, cfg); err != nil {
		t.Errorf("New() = %v, want a local model with privacy strict and every price field accepted", err)
	}
}

func TestTheTaskAskingForAnotherModelIsRefused(t *testing.T) {
	tk := task(&fake{}, t)
	tk.Model = "local/other"
	if _, err := localAgent(t).Run(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "pi: the task's model") {
		t.Errorf("Run() error = %v, want the task's model refused", err)
	}
}

// The command as data (spec §3.2, §3.3): the argv, the names of the environment (never its values) and the bytes of
// the two files the script writes.
func TestCommandForALocalModel(t *testing.T) {
	const wantScript = `set -eu
dir=$(mktemp -d "${HOME:-/tmp}/pi.XXXXXX")
trap 'rm -rf "$dir"' EXIT
umask 077
printf '%s' "$YGG_PI_MODELS" > "$dir/models.json"
printf '%s' "$YGG_PI_SETTINGS" > "$dir/settings.json"
PI_CODING_AGENT_DIR="$dir" PI_OFFLINE=1 exec pi "$@"
`
	const wantModels = `{"providers":{"local":{"baseUrl":"http://ygg-models:8089/v1","api":"openai-completions","apiKey":"none","compat":{"supportsDeveloperRole":false,"supportsReasoningEffort":false,"maxTokensField":"max_tokens"},"models":[{"id":"qwen3.8-27b","name":"qwen3.8-27b","reasoning":true,"input":["text"],"contextWindow":102400,"maxTokens":32768}]}}}`
	const wantSettings = `{"compaction":{"enabled":false},"retry":{"enabled":true,"maxRetries":3}}`
	flags := []string{"--mode", "json", "--no-session", "--no-context-files", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-mcp", "--no-approve",
		"--model", "local/qwen3.8-27b", "--thinking", "off", "--tools"}
	a := localAgent(t)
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
	a := localAgent(t)
	tk := task(&fake{}, t)
	tk.Prompt = "SECRET-PROMPT"
	cmd, err := newDriver(a, tk).Command(tk)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"qwen", "ygg-models", "SECRET-PROMPT", "8089"} {
		if strings.Contains(cmd.Argv[2], bad) {
			t.Errorf("the script holds %q", bad)
		}
	}
	if cmd.Argv[2] != script {
		t.Error("the script of the command is not the package's constant")
	}
}

func TestTheAllowlistReachesPiExceptWhatTheAdapterOwns(t *testing.T) {
	host := map[string]string{"HTTP_PROXY": "http://proxy:3128", "EMPTY": ""}
	cfg := localConfig()
	cfg.Getenv = func(k string) string { return host[k] }
	a, err := New(localModel, cfg)
	if err != nil {
		t.Fatal(err)
	}
	tk := task(&fake{}, t)
	tk.EnvAllowlist = []string{"HTTP_PROXY", "EMPTY", "NOT_SET"}
	cmd, err := newDriver(a, tk).Command(tk)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env["HTTP_PROXY"] != "http://proxy:3128" {
		t.Errorf("HTTP_PROXY = %q, want the host's value", cmd.Env["HTTP_PROXY"])
	}
	for _, k := range []string{"EMPTY", "NOT_SET"} {
		if _, has := cmd.Env[k]; has {
			t.Errorf("%s is in the environment though the host has no value for it", k)
		}
	}
	for _, k := range []string{KeyVar, "PI_CODING_AGENT_DIR", "PI_OFFLINE", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "YGG_PI_MODELS", "YGG_OUTPUT_CONTRACT"} {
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
		cmd, err := newDriver(localAgent(t), tk).Command(tk)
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
	if _, err := localAgent(t).Run(context.Background(), task(f, t)); err != nil {
		t.Fatal(err)
	}
	if f.prompt != "Review it." {
		t.Errorf("the prompt the session read on stdin = %q", f.prompt)
	}
}

func TestTheVersionIsAskedOnceInTheSandbox(t *testing.T) {
	f := &fake{stdout: fixture(t, "stream-text.jsonl")}
	r, err := localAgent(t).Run(context.Background(), task(f, t))
	if err != nil {
		t.Fatal(err)
	}
	if r.CLIVersion != "1.10.0" || r.Provider != "local" {
		t.Errorf("CLIVersion = %q, Provider = %q; want 1.10.0 and local", r.CLIVersion, r.Provider)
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
	if got := localAgent(t).inactivity(); got != 5*time.Minute || DefaultInactivity != 5*time.Minute {
		t.Errorf("default = %v, want 5m", got)
	}
	cfg := localConfig()
	cfg.Inactivity = dur(0)
	a, _ := New(localModel, cfg)
	if got := a.inactivity(); got != 0 {
		t.Errorf("explicit 0 = %v, want 0", got)
	}
	cfg.Inactivity = dur(90 * time.Second)
	a, _ = New(localModel, cfg)
	if got := a.inactivity(); got != 90*time.Second {
		t.Errorf("set = %v, want 90s", got)
	}
}
