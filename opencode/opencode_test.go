package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

type fake struct {
	stdout map[string]string // by the program's first argument: run or --version
	stderr string
	err    error // what the run command returns, beside its output
	exit   int
	calls  []gungnir.Cmd
	prompt string
}

func (f *fake) Run(_ context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	f.calls = append(f.calls, c)
	if c.Argv[1] == "--version" {
		c.Stdout.Write([]byte("1.18.32\n"))
		return gungnir.ExecResult{}, nil
	}
	if c.Stdin != nil {
		b, _ := io.ReadAll(c.Stdin)
		f.prompt = string(b)
	}
	c.Stdout.Write([]byte(f.stdout["run"]))
	if c.Stderr != nil {
		c.Stderr.Write([]byte(f.stderr))
	}
	return gungnir.ExecResult{ExitCode: f.exit}, f.err
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newAgent(t *testing.T, privacy string, price *Price) *Agent {
	t.Helper()
	a, err := New("openrouter/openai/gpt-4o-mini", Config{Privacy: privacy, Price: price,
		Getenv: func(k string) string { return map[string]string{KeyVar: "or-key-secret"}[k] }})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func task(f *fake, t *testing.T) gungnir.Task {
	return gungnir.Task{Node: "review", Attempt: 1, Prompt: "Review it.", Model: "openrouter/openai/gpt-4o-mini", Sandbox: f, TranscriptDir: t.TempDir()}
}

// success.jsonl and auth-error.jsonl are what opencode 1.18.32 printed against a local stand-in for
// OpenRouter: one step of 7 input, 5 output and 80 cache-read tokens, and a 401.
func TestUsageKeepsCachedTokensSeparate(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	r, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t))
	if err != nil {
		t.Fatal(err)
	}
	want := gungnir.Usage{InTok: 7, OutTok: 5, CacheTok: 80, Turns: 1, CostUSD: 0.00001005, CostEstimated: true}
	if r.Status != gungnir.StatusOK || r.Usage != want || r.Summary != "Hello from the fake." || r.Provider != "openrouter" || r.CLIVersion != "1.18.32" {
		t.Errorf("Result = %+v, want usage %+v", r, want)
	}
	if f.prompt != "Review it." {
		t.Errorf("the prompt on stdin = %q", f.prompt)
	}
}

func TestAPriceFromTheOperatorReplacesTheToolsCost(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	r, err := newAgent(t, "standard", &Price{Input: 1, Output: 2, CacheRead: 0.1}).Run(context.Background(), task(f, t))
	if err != nil {
		t.Fatal(err)
	}
	if want := (7*1.0 + 5*2.0 + 80*0.1) / 1e6; r.Usage.CostUSD != want || !r.Usage.CostEstimated {
		t.Errorf("cost = %v (estimated %v), want %v", r.Usage.CostUSD, r.Usage.CostEstimated, want)
	}
	noCost := strings.Replace(fixture(t, "success.jsonl"), `"cost":0.00001005`, `"cost":0`, 1)
	f2 := &fake{stdout: map[string]string{"run": noCost}}
	if _, err := newAgent(t, "standard", nil).Run(context.Background(), task(f2, t)); err == nil || !strings.Contains(err.Error(), "price") {
		t.Errorf("a session with tokens and no cost: %v; the caps need dollars", err)
	}
}

func TestAnAPIErrorIsAFailedResultWithItsReason(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "auth-error.jsonl")}, exit: 1}
	r, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t))
	if err != nil || r.Status != gungnir.StatusFailed || r.Summary != "APIError: No auth credentials found (API status 401)" {
		t.Errorf("Run() = %+v, %v; want a failed result that says why", r, err)
	}
	for name, out := range map[string]string{"no events": "", "garbage": "panic: boom\n"} {
		f := &fake{stdout: map[string]string{"run": out}, exit: 2}
		if _, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t)); err == nil {
			t.Errorf("%s: Run() = nil, want an error", name)
		}
	}
	missing := strings.Replace(fixture(t, "success.jsonl"), `"cache":{"write":0,"read":80}`, `"cache":{}`, 1)
	f2 := &fake{stdout: map[string]string{"run": missing}}
	if _, err := newAgent(t, "standard", nil).Run(context.Background(), task(f2, t)); err == nil {
		t.Error("a step_finish without cache counts was read as zero")
	}
}

func TestStrictPrivacyIsSetOnEveryModelTheToolMayCall(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	a := newAgent(t, "strict", nil)
	conf, err := a.ConfigJSON(task(f, t))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Small    string `json:"small_model"`
		Provider map[string]struct {
			Options map[string]string `json:"options"`
			Models  map[string]struct {
				Options struct{ Provider map[string]any } `json:"options"`
			} `json:"models"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(conf), &c); err != nil {
		t.Fatal(err)
	}
	m := c.Provider["openrouter"].Models["openai/gpt-4o-mini"].Options.Provider
	if m["data_collection"] != "deny" || m["zdr"] != true || m["allow_fallbacks"] != false {
		t.Errorf("the model's provider settings = %v", m)
	}
	if c.Small != "openrouter/openai/gpt-4o-mini" {
		t.Errorf("small_model = %q: it must be a model that carries the settings, or titles go out unfiltered", c.Small)
	}
	if strings.Contains(conf, "or-key-secret") || !strings.Contains(conf, "{env:"+KeyVar+"}") {
		t.Errorf("the config holds the key instead of a reference: %s", conf)
	}
	if _, err := a.Run(context.Background(), task(f, t)); err != nil {
		t.Fatal(err)
	}
	standard, _ := newAgent(t, "standard", nil).ConfigJSON(task(f, t))
	if strings.Contains(standard, "data_collection") {
		t.Error("standard privacy sets provider restrictions")
	}
}

// A real reviewer, deepseek-v4-flash, answered "What would you like help with?" to its whole prompt in about
// half its sessions when the request named no reasoning effort: its thinking decided that the message held no
// request (the real-agent smoke, v0-H17). With an effort named, it started the review every time (16 of 16 calls
// to OpenRouter; 9 of 10 sessions gave a report).
func TestEverySessionNamesAReasoningEffort(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	for _, privacy := range []string{"standard", "strict"} {
		conf, err := newAgent(t, privacy, nil).ConfigJSON(task(f, t))
		if err != nil {
			t.Fatal(err)
		}
		var c struct {
			Provider map[string]struct {
				Models map[string]struct {
					Options struct{ Reasoning map[string]string } `json:"options"`
				} `json:"models"`
			} `json:"provider"`
		}
		if err := json.Unmarshal([]byte(conf), &c); err != nil {
			t.Fatal(err)
		}
		if got := c.Provider["openrouter"].Models["openai/gpt-4o-mini"].Options.Reasoning["effort"]; got != "high" {
			t.Errorf("privacy %s: reasoning effort = %q, want high", privacy, got)
		}
	}
}

// effortOf reads the reasoning option of the session's model from a config; ok is false when the option is absent.
func effortOf(t *testing.T, conf string) (effort string, ok bool) {
	t.Helper()
	var c struct {
		Provider map[string]struct {
			Models map[string]struct {
				Options map[string]json.RawMessage `json:"options"`
			} `json:"models"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(conf), &c); err != nil {
		t.Fatal(err)
	}
	raw, ok := c.Provider["openrouter"].Models["openai/gpt-4o-mini"].Options["reasoning"]
	if !ok {
		return "", false
	}
	var r map[string]string
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r["effort"], true
}

func TestReasoningSetting(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	for _, tc := range []struct{ in, want string }{{"", "high"}, {"low", "low"}, {"medium", "medium"}, {"high", "high"}} {
		for _, privacy := range []string{"standard", "strict"} {
			a, err := New("openrouter/openai/gpt-4o-mini", Config{Privacy: privacy, Reasoning: tc.in})
			if err != nil {
				t.Fatal(err)
			}
			conf, err := a.ConfigJSON(task(f, t))
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := effortOf(t, conf); !ok || got != tc.want {
				t.Errorf("reasoning %q, privacy %s: effort = %q (present %v), want %q", tc.in, privacy, got, ok, tc.want)
			}
		}
	}
}

func TestReasoningOffOmitsTheOption(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	a, err := New("openrouter/openai/gpt-4o-mini", Config{Privacy: "strict", Reasoning: "off"})
	if err != nil {
		t.Fatal(err)
	}
	conf, err := a.ConfigJSON(task(f, t))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := effortOf(t, conf); ok {
		t.Error("reasoning off still names a reasoning option")
	}
	if strings.Contains(conf, "effort") {
		t.Error("reasoning off still names an effort")
	}
	if !strings.Contains(conf, "data_collection") {
		t.Error("reasoning off dropped the strict provider settings")
	}
}

func TestInvalidReasoningIsAnError(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	for _, bad := range []string{"High", "max", "none", "on", "xhigh"} {
		if _, err := New("openrouter/openai/gpt-4o-mini", Config{Reasoning: bad}); err == nil || !strings.Contains(err.Error(), "low, medium, high or off") {
			t.Errorf("New with reasoning %q: err = %v, want one listing the allowed values", bad, err)
		}
		a := &Agent{cfg: Config{Reasoning: bad}, model: "openai/gpt-4o-mini"}
		if _, err := a.ConfigJSON(task(f, t)); err == nil || !strings.Contains(err.Error(), "low, medium, high or off") {
			t.Errorf("ConfigJSON with reasoning %q: err = %v, want one listing the allowed values", bad, err)
		}
	}
}

func TestStrictRefusesAModelItCannotTighten(t *testing.T) {
	for _, model := range []string{"anthropic/claude-sonnet", "openrouter/", "gpt-4o"} {
		if _, err := New(model, Config{Privacy: "strict"}); err == nil {
			t.Errorf("New(%q) = nil, want a refusal", model)
		}
	}
	if _, err := New("openrouter/x/y", Config{Privacy: "paranoid"}); err == nil {
		t.Error("an unknown privacy level was accepted")
	}
}

func TestTheSessionRunsLockedDownInTheSandbox(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	tk := task(f, t)
	if _, err := newAgent(t, "standard", nil).Run(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	run := f.calls[len(f.calls)-1]
	argv := strings.Join(run.Argv, " ")
	if argv != "opencode run --format json -m openrouter/openai/gpt-4o-mini --auto" {
		t.Errorf("argv = %q", argv)
	}
	for _, k := range []string{"OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_DISABLE_CLAUDE_CODE", "OPENCODE_DISABLE_EXTERNAL_SKILLS", "OPENCODE_DISABLE_AUTOUPDATE", "OPENCODE_DISABLE_SHARE"} {
		if run.Env[k] == "" {
			t.Errorf("%s isn't set: the repository's own opencode configuration could run code", k)
		}
	}
	if run.Env[KeyVar] != "or-key-secret" || strings.Contains(argv, "or-key-secret") {
		t.Error("the key is missing from the environment, or on the command line")
	}
	tk.ReadOnly = true
	if _, err := newAgent(t, "standard", nil).Run(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	run = f.calls[len(f.calls)-1]
	if strings.Contains(strings.Join(run.Argv, " "), "--auto") || !strings.Contains(run.Env["OPENCODE_CONFIG_CONTENT"], `"edit":"deny"`) {
		t.Errorf("a read-only role's session = %v", run)
	}
}

// Without --auto a permission that is set to "ask" is rejected on the spot, and the session ends with no
// answer (the real-agent smoke, v0-H17: a reviewer read /app, outside its folder). Denied, the call is an
// error the model reads, and it goes on to answer.
// A sub-agent (task) ran past the reviewer's timeout in the same smoke, and a question has nobody to answer it.
func TestAReadOnlySessionDeniesTheFoldersOutsideItsOwn(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	tk := task(f, t)
	tk.ReadOnly = true
	conf, err := newAgent(t, "standard", nil).ConfigJSON(tk)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Permission map[string]string `json:"permission"`
	}
	if err := json.Unmarshal([]byte(conf), &c); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"edit", "bash", "webfetch", "external_directory", "task", "question"} {
		if c.Permission[k] != "deny" {
			t.Errorf("permission %q = %q in a read-only session, want deny", k, c.Permission[k])
		}
	}
}

func TestRefusals(t *testing.T) {
	if _, err := newAgent(t, "standard", nil).Run(context.Background(), gungnir.Task{Node: "n", Attempt: 1}); !errors.Is(err, gungnir.ErrNoSandbox) {
		t.Errorf("no sandbox: %v", err)
	}
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
	tk := task(f, t)
	tk.EnvAllowlist = []string{"ANTHROPIC_API_KEY"}
	if _, err := newAgent(t, "standard", nil).Run(context.Background(), tk); err == nil {
		t.Error("an Anthropic credential on the allowlist was accepted")
	}
	tk.EnvAllowlist = nil
	a, _ := New("openrouter/openai/gpt-4o-mini", Config{Getenv: func(string) string { return "" }})
	if _, err := a.Run(context.Background(), tk); err == nil || !strings.Contains(err.Error(), KeyVar) {
		t.Errorf("no key: %v", err)
	}
	tk.Model = "openrouter/other/model"
	if _, err := newAgent(t, "standard", nil).Run(context.Background(), tk); err == nil {
		t.Error("a task for another model ran")
	}
}

func apiError(status int, message string) string {
	return fmt.Sprintf(`{"type":"error","error":{"name":"APIError","data":{"message":%q,"statusCode":%d}}}`, message, status) + "\n"
}

func TestAnAPIErrorSaysHowItFailed(t *testing.T) {
	cases := map[string]struct {
		status  int
		message string
		want    gungnir.FailureKind
	}{
		"a rate limit":         {429, "Rate limit exceeded: free-models-per-min", gungnir.FailureTransient},
		"a server error":       {502, "Bad gateway", gungnir.FailureTransient},
		"credits used up":      {402, "Insufficient credits. Add more using https://openrouter.ai/credits", gungnir.FailureQuota},
		"a key over its limit": {403, "Key limit exceeded (monthly limit)", gungnir.FailureQuota},
		"a quota in the words": {429, "You exceeded your current quota", gungnir.FailureQuota},
		"a rejected key":       {401, "No auth credentials found", gungnir.FailureAgent},
		"a bad request":        {400, "invalid model", gungnir.FailureAgent},
	}
	for name, c := range cases {
		f := &fake{stdout: map[string]string{"run": apiError(c.status, c.message)}, exit: 1}
		r, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t))
		if err != nil || r.Status != gungnir.StatusFailed || r.Failure != c.want {
			t.Errorf("%s: %+v, %v; want a failed result of kind %q", name, r, err, c.want)
		}
	}
}

func TestTheFinalAnswerIsTheTextOfTheLastStepThatSaidAnything(t *testing.T) {
	step := func(text string, cost string) string {
		out := `{"type":"step_start","part":{"type":"step-start"}}` + "\n"
		for _, part := range text {
			out += fmt.Sprintf(`{"type":"text","part":{"type":"text","text":%q}}`, string(part)) + "\n"
		}
		return out + `{"type":"step_finish","part":{"type":"step-finish","reason":"stop","tokens":{"input":1,"output":1,"reasoning":0,"cache":{"write":0,"read":0}},"cost":` + cost + `}}` + "\n"
	}
	// The second step's text comes in two parts; the third step, a tool call, says nothing.
	two := `{"type":"step_start","part":{"type":"step-start"}}` + "\n" +
		`{"type":"text","part":{"type":"text","text":"{\"findings\":"}}` + "\n" +
		`{"type":"text","part":{"type":"text","text":"[]}\n"}}` + "\n" +
		`{"type":"step_finish","part":{"type":"step-finish","tokens":{"input":1,"output":1,"reasoning":0,"cache":{"write":0,"read":0}},"cost":0.001}}` + "\n"
	f := &fake{stdout: map[string]string{"run": step("x", "0.001") + two + step("", "0.001")}}
	r, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t))
	if err != nil || r.Output != `{"findings":[]}` || r.Usage.Turns != 3 {
		t.Errorf("Run() = %+v, %v; want the output {\"findings\":[]}", r, err)
	}
}

// Backlog B-019: a session that failed after it spent tokens, with no dollar figure, is refused like
// one that succeeded, and the tokens it spent still count.
func TestAFailedSessionWithTokensAndNoCostIsRefused(t *testing.T) {
	stream := strings.Replace(fixture(t, "success.jsonl"), `"cost":0.00001005`, `"cost":0`, 1) + apiError(500, "upstream died")
	f := &fake{stdout: map[string]string{"run": stream}, exit: 1}
	_, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t))
	var se *gungnir.SessionError
	if !errors.As(err, &se) || !strings.Contains(err.Error(), "price") {
		t.Fatalf("Run() = %v, want a refusal that names the price", err)
	}
	if se.Usage.InTok != 7 || se.Usage.OutTok != 5 || se.Usage.CacheTok != 80 || se.Usage.Turns != 1 {
		t.Errorf("the refusal's usage = %+v; the tokens must still be counted", se.Usage)
	}
}

func TestASessionThatEndedWithoutAnyStepSaysHowItFailed(t *testing.T) {
	cases := map[string]struct {
		stdout, stderr string
		exit           int
		want           gungnir.FailureKind
	}{
		"a tool that crashed at start": {"", "bun: command not found", 127, gungnir.FailureTransient},
		"garbage and a bad exit":       {"panic: boom\n", "", 2, gungnir.FailureTransient},
		"a quota said on stderr":       {"", "insufficient credits", 1, gungnir.FailureQuota},
		"a clean exit and no events":   {"", "", 0, gungnir.FailureAgent},
		"a step with a number missing": {strings.Replace(fixture(t, "success.jsonl"), `"cache":{"write":0,"read":80}`, `"cache":{}`, 1), "", 0, gungnir.FailureAgent},
	}
	for name, c := range cases {
		f := &fake{stdout: map[string]string{"run": c.stdout}, stderr: c.stderr, exit: c.exit}
		_, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t))
		if err == nil || gungnir.FailureOf(err) != c.want {
			t.Errorf("%s: Run() = %v (kind %q), want an error of kind %q", name, err, gungnir.FailureOf(err), c.want)
		}
	}
}

func TestACommandThatCouldNotRunIsTheSandboxsFailure(t *testing.T) {
	f := &fake{err: errors.New("podman exec: no such container")}
	if _, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t)); gungnir.FailureOf(err) != gungnir.FailureInfra {
		t.Errorf("Run() = %v (kind %q), want an infra failure", err, gungnir.FailureOf(err))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f = &fake{err: ctx.Err()}
	if _, err := newAgent(t, "standard", nil).Run(ctx, task(f, t)); gungnir.FailureOf(err) != gungnir.FailureAgent {
		t.Errorf("a session the context ended: Run() = %v (kind %q), want an agent failure", err, gungnir.FailureOf(err))
	}
}

// Backlog B-020: a session the timeout killed still spent the steps that finished.
func TestATimedOutSessionStillCountsItsUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cut := fixture(t, "success.jsonl") + `{"type":"step_start","part":{"type":"step-start"}}` + "\n" + `{"type":"text","part":{"type":"text","text":"half a th`
	f := &fake{stdout: map[string]string{"run": cut}, err: ctx.Err()}
	_, err := newAgent(t, "standard", nil).Run(ctx, task(f, t))
	var se *gungnir.SessionError
	if !errors.As(err, &se) || se.Kind != gungnir.FailureAgent {
		t.Fatalf("Run() = %v, want an agent failure", err)
	}
	want := gungnir.Usage{InTok: 7, OutTok: 5, CacheTok: 80, Turns: 1, CostUSD: 0.00001005, CostEstimated: true}
	if se.Usage != want {
		t.Errorf("usage = %+v, want %+v", se.Usage, want)
	}
}

// Backlog B-021: a chatty session is stopped by the bound, and the host never holds it all.
func TestSessionOutputIsBounded(t *testing.T) {
	old := maxStream
	maxStream = 300
	defer func() { maxStream = old }()
	f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl") + strings.Repeat("noise\n", 200)}}
	tk := task(f, t)
	_, err := newAgent(t, "standard", nil).Run(context.Background(), tk)
	if err == nil || gungnir.FailureOf(err) != gungnir.FailureAgent || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("Run() = %v; want an agent failure that says the output was too long", err)
	}
	if fi, err := os.Stat(tk.TranscriptDir + "/review-1.jsonl"); err != nil || fi.Size() > 300 {
		t.Errorf("the transcript = %v, %v; want at most 300 bytes", fi, err)
	}
}

// streamer is a tool that prints its lines one by one, as a live session does, and stops at the first
// line after its context ends, as the sandbox kills a command.
type streamer struct {
	lines   []string
	printed int
}

func (s *streamer) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if c.Argv[1] == "--version" {
		c.Stdout.Write([]byte("1.18.32\n"))
		return gungnir.ExecResult{}, nil
	}
	for _, l := range s.lines {
		if ctx.Err() != nil {
			return gungnir.ExecResult{ExitCode: -1}, ctx.Err()
		}
		c.Stdout.Write([]byte(l + "\n"))
		s.printed++
	}
	return gungnir.ExecResult{}, nil
}

func step(in, out, reasoning, cacheWrite, cacheRead int) string {
	return fmt.Sprintf(`{"type":"step_finish","part":{"type":"step-finish","reason":"stop","tokens":{"input":%d,"output":%d,"reasoning":%d,"cache":{"write":%d,"read":%d}},"cost":0.001}}`,
		in, out, reasoning, cacheWrite, cacheRead)
}

// Backlog B-080: a session that passes Task.MaxTokens is stopped, and counts what it used.
func TestASessionOverItsTokenLimitIsStopped(t *testing.T) {
	lines := []string{`{"type":"step_start","part":{"type":"step-start"}}`,
		step(100, 50, 0, 0, 5000),    // 150; cache reads do not count
		step(200, 60, 40, 100, 9000), // 550
		step(400, 100, 0, 0, 0),      // 1050: over 1000
		step(1, 1, 0, 0, 0), step(1, 1, 0, 0, 0)}
	s := &streamer{lines: lines}
	tk := task(&fake{}, t)
	tk.Sandbox, tk.MaxTokens = s, 1000
	_, err := newAgent(t, "standard", nil).Run(context.Background(), tk)
	var se *gungnir.SessionError
	if !errors.As(err, &se) || se.Kind != gungnir.FailureTokenLimit {
		t.Fatalf("Run() = %v, want a token-limit failure", err)
	}
	if !strings.Contains(err.Error(), "1000") || !strings.Contains(err.Error(), "1050") {
		t.Errorf("the error %q should name the limit 1000 and the tokens used, 1050", err)
	}
	if se.Usage.InTok != 800 || se.Usage.OutTok != 50+60+40+100 || se.Usage.CacheTok != 14000 || se.Usage.Turns != 3 {
		t.Errorf("usage = %+v, want 3 steps: 700 in (cache writes included), 250 out (reasoning included), 14000 cached", se.Usage)
	}
	if s.printed != 4 {
		t.Errorf("the tool printed %d lines, want it stopped after the 4th, the one that passed the limit", s.printed)
	}
	if b, err := os.ReadFile(tk.TranscriptDir + "/review-1.jsonl"); err != nil || strings.Count(string(b), "step_finish") != 3 {
		t.Errorf("the transcript = %q, %v; want the 3 steps the session printed", b, err)
	}
}

func TestASessionUnderItsTokenLimitOrWithNoneEndsOK(t *testing.T) {
	lines := []string{`{"type":"step_start","part":{"type":"step-start"}}`, `{"type":"text","part":{"type":"text","text":"done"}}`, step(7, 5, 0, 0, 80)}
	for name, limit := range map[string]int{"under": 12, "none": 0} {
		s := &streamer{lines: lines}
		tk := task(&fake{}, t)
		tk.Sandbox, tk.MaxTokens = s, limit
		r, err := newAgent(t, "standard", nil).Run(context.Background(), tk)
		if err != nil || r.Status != gungnir.StatusOK || s.printed != len(lines) {
			t.Errorf("%s: Run() = %+v, %v after %d lines; want ok and the whole stream", name, r, err, s.printed)
		}
	}
}

// Reasoning events (a local model's thinking, printed with --thinking) are in the transcript and nothing else:
// the answer is the text part and the usage is the step's.
func TestReasoningEventsAreNeitherTheAnswerNorUsage(t *testing.T) {
	f := &fake{stdout: map[string]string{"run": fixture(t, "stream-reasoning.jsonl")}}
	r, err := newAgent(t, "standard", nil).Run(context.Background(), task(f, t))
	if err != nil {
		t.Fatal(err)
	}
	want := gungnir.Usage{InTok: 7, OutTok: 5, CacheTok: 80, Turns: 1, CostUSD: 0.00001005, CostEstimated: true}
	if r.Status != gungnir.StatusOK || r.Summary != "Hello from the fake." || r.Usage != want {
		t.Errorf("Result = %+v, want summary %q and usage %+v", r, "Hello from the fake.", want)
	}
}

// An OpenRouter model id that starts with local/ is still an OpenRouter model: the reference is openrouter/local/x
// and the command line has no --thinking.
func TestAnOpenRouterModelNamedLocalHasNoThinkingFlag(t *testing.T) {
	for _, ro := range []bool{false, true} {
		tk := task(&fake{}, t)
		tk.ReadOnly = ro
		argv := Args(tk, "local/x")
		if got := strings.Join(argv, " "); !strings.Contains(got, " -m openrouter/local/x") {
			t.Errorf("argv = %q, want the reference openrouter/local/x", got)
		}
		for _, a := range argv {
			if a == "--thinking" {
				t.Errorf("--thinking in an OpenRouter command line (read-only %v)", ro)
			}
		}
	}
}

func imageAgent(t *testing.T, model string, images bool) *Agent {
	t.Helper()
	cfg := Config{Images: images, Getenv: func(k string) string { return map[string]string{KeyVar: "or-key-secret"}[k] }}
	if strings.HasPrefix(model, "local/") {
		cfg.Price = &Price{Input: 0.1, Output: 0.4}
		cfg.Local = &Local{BaseURL: "http://ygg-models:8089/v1", Context: 102400, Output: 32768}
	}
	a, err := New(model, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// A task with images gets one --file for each, in order, and the session's configuration declares image input
// for the model; with images and the role's images false the session does not start (change reviewer-screenshots,
// delta §5).
func TestImagesAreAttachedOrTheSessionIsRefused(t *testing.T) {
	for _, model := range []string{"openrouter/qwen/qwen3.8-27b", "local/qwen3.8-27b"} {
		t.Run(model, func(t *testing.T) {
			f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
			tk := task(f, t)
			tk.Model = model
			tk.Images = []string{"in/b.png", "in/a.png", "in/c.png"}

			a := imageAgent(t, model, true)
			if !a.ReadsImages() {
				t.Error("ReadsImages is false for a role with images: true")
			}
			if _, err := a.Run(context.Background(), tk); err != nil {
				t.Fatal(err)
			}
			run := f.calls[len(f.calls)-1]
			var files []string
			for i, s := range run.Argv {
				if s == "--file" {
					files = append(files, run.Argv[i+1])
				}
			}
			if strings.Join(files, ",") != "in/b.png,in/a.png,in/c.png" {
				t.Errorf("--file arguments = %v, argv = %v", files, run.Argv)
			}
			var c struct {
				Provider map[string]struct {
					Models map[string]struct {
						Attachment bool `json:"attachment"`
						Modalities struct {
							Input  []string `json:"input"`
							Output []string `json:"output"`
						} `json:"modalities"`
					} `json:"models"`
				} `json:"provider"`
			}
			if err := json.Unmarshal([]byte(run.Env["OPENCODE_CONFIG_CONTENT"]), &c); err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, p := range c.Provider {
				for _, m := range p.Models {
					n++
					if !m.Attachment || strings.Join(m.Modalities.Input, ",") != "text,image" || strings.Join(m.Modalities.Output, ",") != "text" {
						t.Errorf("the model declares %+v, want attachment and text+image in", m)
					}
				}
			}
			if n != 1 {
				t.Errorf("%d models in the configuration, want 1", n)
			}

			// A task with no images runs as before.
			tk.Images = nil
			if _, err := a.Run(context.Background(), tk); err != nil {
				t.Fatal(err)
			}
			if run = f.calls[len(f.calls)-1]; strings.Contains(strings.Join(run.Argv, " "), "--file") {
				t.Errorf("a task with no images has --file: %v", run.Argv)
			}

			// A role without images: true is refused before the session starts, and its model is not asked.
			tk.Images = []string{"in/a.png"}
			b := imageAgent(t, model, false)
			if b.ReadsImages() {
				t.Error("ReadsImages is true for a role with images false")
			}
			before := len(f.calls)
			_, err := b.Run(context.Background(), tk)
			if err == nil || !strings.Contains(err.Error(), "images") || !strings.Contains(err.Error(), model) {
				t.Errorf("err = %v, want one that names images and the model", err)
			}
			if len(f.calls) != before {
				t.Errorf("a command ran for a refused session: %v", f.calls[before:])
			}

			// An image outside the folder is refused too.
			tk.Images = []string{"../a.png"}
			if _, err := a.Run(context.Background(), tk); err == nil {
				t.Error("an image outside the working folder was accepted")
			}
		})
	}
}
