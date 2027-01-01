package pi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
)

// The golden files in testdata/golden hold what a session of the adapter gives back for the recorded streams of
// testdata. They were written once from the code of PI-T03, read by eye, and are compared after: a change to one is a
// change of behaviour. GOLDEN_RECORD=1 writes them; a normal run compares.

// goldenResult is a gungnir.Result with nothing in it that differs between runs.
type goldenResult struct {
	Status     string        `json:"status"`
	Summary    string        `json:"summary"`
	Usage      gungnir.Usage `json:"usage"`
	Transcript string        `json:"transcript_file"` // the base name of TranscriptPath
	CLIVersion string        `json:"cli_version"`
	Failure    string        `json:"failure"`
	Output     string        `json:"output"`
	Submitted  *string       `json:"submitted"` // null for none
}

// goldenOutcome is everything a caller can see of one session.
type goldenOutcome struct {
	Result     *goldenResult  `json:"result"`
	Error      string         `json:"error"`
	ErrorKind  string         `json:"error_kind"`
	ErrorUsage *gungnir.Usage `json:"error_usage"` // the usage of a SessionError; null when the error has none
	Transcript *goldenFile    `json:"transcript"`  // the transcript file; null when the session left none
	Commands   []goldenCmd    `json:"commands"`    // every command handed the sandbox, in order
}

// goldenFile is a file by its size, its lines and its digest: a pi stream holds the system prompt three times over, and
// the recorded streams themselves are in testdata, so the golden holds what proves the transcript is the stream.
type goldenFile struct {
	Bytes  int    `json:"bytes"`
	Lines  int    `json:"lines"`
	SHA256 string `json:"sha256"`
}

// goldenCmd is one command the adapter handed the sandbox.
type goldenCmd struct {
	Argv        []string       `json:"argv"`
	Dir         string         `json:"dir"`
	Env         map[string]any `json:"env"` // a value that is a JSON object is parsed, so the file stays readable
	Stdin       *string        `json:"stdin"`
	HasDeadline bool           `json:"has_deadline"` // whether the command's context had a deadline
}

// recorder passes every command to the sandbox the case built and keeps what it was given.
type recorder struct {
	inner gungnir.Runner
	dir   string // the task's TranscriptDir, replaced in what is recorded
	cmds  []goldenCmd
}

func (r *recorder) clean(s string) string { return strings.ReplaceAll(s, r.dir, "<transcript-dir>") }

func (r *recorder) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	g := goldenCmd{Dir: r.clean(c.Dir), Env: map[string]any{}}
	_, g.HasDeadline = ctx.Deadline()
	for _, a := range c.Argv {
		g.Argv = append(g.Argv, r.clean(a))
	}
	for k, v := range c.Env {
		var raw json.RawMessage
		if strings.HasPrefix(v, "{") && json.Unmarshal([]byte(v), &raw) == nil {
			g.Env[k] = json.RawMessage(r.clean(v))
		} else {
			g.Env[k] = r.clean(v)
		}
	}
	if c.Stdin != nil {
		b, _ := io.ReadAll(c.Stdin)
		s := r.clean(string(b))
		g.Stdin = &s
		c.Stdin = bytes.NewReader(b)
	}
	r.cmds = append(r.cmds, g)
	return r.inner.Run(ctx, c)
}

func golden(t *testing.T, name string, got any) {
	t.Helper()
	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	path := filepath.Join("testdata", "golden", name+".json")
	if os.Getenv("GOLDEN_RECORD") == "1" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("%v (record it with GOLDEN_RECORD=1)", err)
	}
	if !bytes.Equal(want, b) {
		t.Errorf("%s differs from its golden file %s:\n--- got\n%s--- want\n%s", name, path, b, want)
	}
}

// outcomeOf runs the session and collects what the caller sees.
func outcomeOf(ctx context.Context, a *Agent, tk gungnir.Task) goldenOutcome {
	var rec *recorder
	if tk.Sandbox != nil {
		rec = &recorder{inner: tk.Sandbox, dir: tk.TranscriptDir}
		tk.Sandbox = rec
	}
	r, err := a.Run(ctx, tk)
	var o goldenOutcome
	if rec != nil {
		o.Commands = rec.cmds
	}
	if err != nil {
		o.Error = err.Error()
		o.ErrorKind = string(gungnir.FailureOf(err))
		var se *gungnir.SessionError
		if errors.As(err, &se) {
			u := se.Usage
			o.ErrorUsage = &u
		}
	} else {
		g := goldenResult{Status: string(r.Status), Summary: r.Summary, Usage: r.Usage,
			CLIVersion: r.CLIVersion, Failure: string(r.Failure), Output: r.Output}
		if r.TranscriptPath != "" {
			g.Transcript = filepath.Base(r.TranscriptPath)
		}
		if r.Submitted != nil {
			s := string(r.Submitted)
			g.Submitted = &s
		}
		o.Result = &g
	}
	if b, rerr := os.ReadFile(filepath.Join(tk.TranscriptDir, fmt.Sprintf("%s-%d.jsonl", tk.Node, tk.Attempt))); rerr == nil {
		sum := sha256.Sum256(b)
		o.Transcript = &goldenFile{Bytes: len(b), Lines: bytes.Count(b, []byte("\n")), SHA256: hex.EncodeToString(sum[:])}
	}
	return o
}

// goldenAt is one plain session at the place.
func goldenAt(t *testing.T, p agent.Place) (context.Context, *Agent, gungnir.Task) {
	tk := task(&fake{stdout: fixture(t, "stream-text.jsonl")}, t)
	tk.Model = p.Model
	return context.Background(), agentAt(t, p, agent.Env{}), tk
}

func TestGoldenOutcomes(t *testing.T) {
	withOutput := func(tk gungnir.Task) gungnir.Task { tk.Output = "ygg.review/v1"; return tk }
	cases := []struct {
		name string
		mk   func(t *testing.T) (context.Context, *Agent, gungnir.Task)
	}{
		{"success", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: fixture(t, "stream-text.jsonl")}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"tool-call", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: fixture(t, "stream-tool.jsonl")}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"submit", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: fixture(t, "stream-submit.jsonl")}
			return context.Background(), ownAgent(t), withOutput(task(f, t))
		}},
		{"submit-never-called", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: fixture(t, "stream-text.jsonl")}
			return context.Background(), ownAgent(t), withOutput(task(f, t))
		}},
		{"token-cap", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			tk := task(&fake{}, t)
			tk.Sandbox, tk.MaxTokens = &live{turn: stubborn}, 300
			return context.Background(), ownAgent(t), tk
		}},
		{"turn-cap", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			tk := withOutput(task(&fake{}, t))
			tk.Sandbox, tk.MaxTurns = &live{turn: stubborn}, 2
			return context.Background(), ownAgent(t), tk
		}},
		{"quota", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: fixture(t, "stream-quota.jsonl")}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"error-stop-reason", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: fixture(t, "stream-error.jsonl")}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"aborted-stop-reason", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			// pi 1.10.0 prints this when a run is aborted; the stream is the recorded answer with its stop reason changed.
			f := &fake{stdout: strings.Replace(fixture(t, "stream-text.jsonl"), `"stopReason":"stop"`, `"stopReason":"aborted"`, 1)}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"length-stop-reason", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: fixture(t, "stream-length.jsonl")}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"never-settles", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			s := fixture(t, "stream-text.jsonl")
			f := &fake{stdout: s[:strings.Index(s, `{"type":"agent_settled"`)]}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"transient-crash", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stderr: "sh: 1: pi: not found", exit: 127}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"infra-error", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{err: errors.New("podman exec: no such container")}
			return context.Background(), ownAgent(t), task(f, t)
		}},
		{"truncated-output", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			cut := fixture(t, "stream-tool.jsonl") + `{"type":"message_start","message":{"role":"assistant"}}` + "\n" + `{"type":"message_update","assistantMessageEvent":{"delta":"half a th`
			f := &fake{stdout: cut, err: ctx.Err()}
			return ctx, ownAgent(t), task(f, t)
		}},
		{"no-sandbox", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			return context.Background(), ownAgent(t), gungnir.Task{Node: "review", Attempt: 1, TranscriptDir: t.TempDir()}
		}},
		{"openrouter-strict", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			tk := task(&fake{stdout: fixture(t, "stream-text.jsonl")}, t)
			tk.Model = atOpenRouter.Model
			return context.Background(), agentAt(t, atOpenRouter, agent.Env{Privacy: "strict"}), tk
		}},
		// These two hold the names of the fields that pi reads for a maker's facts and for off: pi ignores a name that it
		// does not know, without a word.
		{"claude-off", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			return goldenAt(t, agent.Place{Kind: agent.OwnEndpoint, Model: "anthropic/claude-sonnet-5", Context: 100000, Output: 8000, Efforts: []string{"off"}, Effort: "off"})
		}},
		{"deepseek", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			return goldenAt(t, agent.Place{Kind: agent.OwnEndpoint, Model: "deepseek/deepseek-v4-flash", Context: 100000, Output: 8000})
		}},
		{"inactivity", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			p := &paced{steps: []pace{{0, header}}, hold: 10 * time.Second}
			tk := gungnir.Task{Node: "design", Attempt: 1, Prompt: "Design it.", Model: own.Model, Gateway: madeUpGateway, Sandbox: p, TranscriptDir: t.TempDir(), Timeout: time.Minute}
			return context.Background(), agentWith(t, dur(150*time.Millisecond)), tk
		}},
		{"inactivity-30m", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: fixture(t, "stream-text.jsonl")}
			return context.Background(), agentWith(t, dur(30*time.Minute)), task(f, t)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, a, tk := c.mk(t)
			golden(t, c.name, outcomeOf(ctx, a, tk))
		})
	}

	// The bound on the stream is a package variable the test lowers for its own run.
	t.Run("stream-bound", func(t *testing.T) {
		old := maxStream
		maxStream = 300
		defer func() { maxStream = old }()
		f := &fake{stdout: fixture(t, "stream-text.jsonl") + strings.Repeat("noise\n", 200)}
		golden(t, "stream-bound", outcomeOf(context.Background(), ownAgent(t), task(f, t)))
	})
}

func TestEveryGoldenFileHasACase(t *testing.T) {
	// A golden file no case writes is stale: a case was renamed or dropped and its file left behind.
	entries, err := os.ReadDir(filepath.Join("testdata", "golden"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 21 {
		t.Errorf("%d golden files, want 21: one for each case of TestGoldenOutcomes", len(entries))
	}
}
