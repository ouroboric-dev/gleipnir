package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

// The golden files in testdata/golden hold what a session of the adapter gives back, recorded from the code as it
// was before the shared session runner (AA-T01). A later step that changes one is a change of behaviour, not of
// structure. GOLDEN_RECORD=1 writes the files; a normal run compares with them.

// goldenResult is a gungnir.Result with nothing in it that differs between runs.
type goldenResult struct {
	Status     string        `json:"status"`
	Summary    string        `json:"summary"`
	Usage      gungnir.Usage `json:"usage"`
	Transcript string        `json:"transcript_file"` // the base name of TranscriptPath
	Provider   string        `json:"provider"`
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
	Transcript *string        `json:"transcript"`  // the file's content; null when the session left no file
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
	r, err := a.Run(ctx, tk)
	var o goldenOutcome
	if err != nil {
		o.Error = err.Error()
		o.ErrorKind = string(gungnir.FailureOf(err))
		var se *gungnir.SessionError
		if errors.As(err, &se) {
			u := se.Usage
			o.ErrorUsage = &u
		}
	} else {
		g := goldenResult{Status: string(r.Status), Summary: r.Summary, Usage: r.Usage, Provider: r.Provider,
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
		s := string(b)
		o.Transcript = &s
	}
	return o
}

func TestGoldenOpencode(t *testing.T) {
	price := &Price{Input: 1, Output: 1}
	cases := []struct {
		name string
		mk   func(t *testing.T) (context.Context, *Agent, gungnir.Task)
	}{
		{"success", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
			return context.Background(), newAgent(t, "standard", nil), task(f, t)
		}},
		{"submit", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			s := &session{stream: fixture(t, "stream-submit-review.jsonl")}
			tk := gungnir.Task{Node: "review", Attempt: 1, Prompt: "Review it.", Model: "openrouter/openai/gpt-4o-mini",
				Output: "ygg.review/v1", Sandbox: s, TranscriptDir: t.TempDir()}
			return context.Background(), newAgent(t, "standard", price), tk
		}},
		{"submit-file", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			s := &session{stream: fixture(t, "stream-submit-file.jsonl"), files: map[string]string{"out/review.json": `{"findings": []}` + "\n"}}
			tk := gungnir.Task{Node: "review", Attempt: 1, Prompt: "Review it.", Model: "openrouter/openai/gpt-4o-mini",
				Output: "ygg.review/v1", Sandbox: s, TranscriptDir: t.TempDir()}
			return context.Background(), newAgent(t, "standard", price), tk
		}},
		{"token-cap", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			s := &streamer{lines: []string{`{"type":"step_start","part":{"type":"step-start"}}`,
				step(100, 50, 0, 0, 5000), step(200, 60, 40, 100, 9000), step(400, 100, 0, 0, 0),
				step(1, 1, 0, 0, 0), step(1, 1, 0, 0, 0)}}
			tk := task(&fake{}, t)
			tk.Sandbox, tk.MaxTokens = s, 1000
			return context.Background(), newAgent(t, "standard", nil), tk
		}},
		{"turn-cap", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			tk := gungnir.Task{Node: "review", Attempt: 1, Prompt: "Review it.", Model: "openrouter/openai/gpt-4o-mini",
				Output: "ygg.review/v1", ReadOnly: true, MaxTurns: 2, Sandbox: &live{step: stubborn("tool-calls")}, TranscriptDir: t.TempDir()}
			return context.Background(), newAgent(t, "standard", nil), tk
		}},
		{"turn-cap-submit-refused", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			s := &session{stream: fixture(t, "stream-submit-capped.jsonl")}
			tk := gungnir.Task{Node: "review", Attempt: 1, Prompt: "Review it.", Model: "openrouter/openai/gpt-4o-mini",
				Output: "ygg.review/v1", MaxTurns: 20, Sandbox: s, TranscriptDir: t.TempDir()}
			return context.Background(), newAgent(t, "standard", price), tk
		}},
		{"quota", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: map[string]string{"run": apiError(402, "Insufficient credits. Add more using https://openrouter.ai/credits")}, exit: 1}
			return context.Background(), newAgent(t, "standard", nil), task(f, t)
		}},
		{"api-error", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: map[string]string{"run": fixture(t, "auth-error.jsonl")}, exit: 1}
			return context.Background(), newAgent(t, "standard", nil), task(f, t)
		}},
		{"transient-crash", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: map[string]string{"run": ""}, stderr: "bun: command not found", exit: 127}
			return context.Background(), newAgent(t, "standard", nil), task(f, t)
		}},
		{"infra-error", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{err: errors.New("podman exec: no such container")}
			return context.Background(), newAgent(t, "standard", nil), task(f, t)
		}},
		{"truncated-output", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			cut := fixture(t, "success.jsonl") + `{"type":"step_start","part":{"type":"step-start"}}` + "\n" + `{"type":"text","part":{"type":"text","text":"half a th`
			f := &fake{stdout: map[string]string{"run": cut}, err: ctx.Err()}
			return ctx, newAgent(t, "standard", nil), task(f, t)
		}},
		{"compaction", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: map[string]string{"run": fixture(t, "stream-compactions.jsonl")}}
			return context.Background(), newAgent(t, "standard", compactionPrice), task(f, t)
		}},
		{"local-model", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl")}}
			return context.Background(), localAgent(t, func(string) string { return "" }), localTask(f, t)
		}},
		{"no-sandbox", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			return context.Background(), newAgent(t, "standard", nil), gungnir.Task{Node: "review", Attempt: 1, TranscriptDir: t.TempDir()}
		}},
		{"inactivity", func(t *testing.T) (context.Context, *Agent, gungnir.Task) {
			s := &silent{lines: []string{stepStart, textStep("thinking")[1]}, hold: 10 * time.Second}
			tk := gungnir.Task{Node: "design", Attempt: 1, Prompt: "Design it.", Model: "openrouter/openai/gpt-4o-mini",
				Sandbox: s, TranscriptDir: t.TempDir(), Timeout: time.Minute}
			return context.Background(), agentWith(t, dur(150*time.Millisecond)), tk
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
		f := &fake{stdout: map[string]string{"run": fixture(t, "success.jsonl") + strings.Repeat("noise\n", 200)}}
		golden(t, "stream-bound", outcomeOf(context.Background(), newAgent(t, "standard", nil), task(f, t)))
	})
}
