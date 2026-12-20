package claudecode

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

func TestGoldenClaudeCode(t *testing.T) {
	// Claude Code has no counterpart of opencode's compaction cases in today's code, and no silence guard: both
	// are left out here.
	reviewTask := func(t *testing.T, s gungnir.Runner, mod func(*gungnir.Task)) gungnir.Task {
		tk := gungnir.Task{Role: "reviewer", Node: "review", Attempt: 1, Prompt: "Review it.", Model: "sonnet", Output: "ygg.review/v1",
			Sandbox: s, TranscriptDir: t.TempDir()}
		if mod != nil {
			mod(&tk)
		}
		return tk
	}
	buildTask := func(t *testing.T, f *fake) gungnir.Task {
		tk := task(f)
		tk.TranscriptDir = t.TempDir()
		return tk
	}
	cases := []struct {
		name string
		mk   func(t *testing.T) (context.Context, gungnir.Task)
	}{
		{"success", func(t *testing.T) (context.Context, gungnir.Task) {
			return context.Background(), buildTask(t, &fake{stdout: strings.Join([]string{initLine, assistantLine, okResult}, "\n") + "\n"})
		}},
		{"submit", func(t *testing.T) (context.Context, gungnir.Task) {
			return context.Background(), reviewTask(t, &session{stream: fixture(t, "stream-submit-review.jsonl")}, nil)
		}},
		{"submit-file", func(t *testing.T) (context.Context, gungnir.Task) {
			s := &session{stream: fixture(t, "stream-submit-file.jsonl"), files: map[string]string{"out/review.json": `{"findings": []}` + "\n"}}
			return context.Background(), reviewTask(t, s, nil)
		}},
		{"token-cap", func(t *testing.T) (context.Context, gungnir.Task) {
			s := &streamer{lines: []string{initLine,
				assistant("m1", 10, 20, 90, 5000), assistant("m1", 10, 50, 90, 5000),
				assistant("m2", 200, 100, 0, 9000), assistant("m3", 500, 100, 0, 0),
				assistant("m4", 1, 1, 0, 0), okResult}}
			tk := task(&fake{})
			tk.Sandbox, tk.MaxTokens, tk.TranscriptDir = s, 1000, t.TempDir()
			return context.Background(), tk
		}},
		{"turn-cap", func(t *testing.T) (context.Context, gungnir.Task) {
			s := &session{stream: fixture(t, "stream-submit-capped.jsonl")}
			return context.Background(), reviewTask(t, s, func(tk *gungnir.Task) { tk.MaxTurns = 20 })
		}},
		{"turn-cap-no-contract", func(t *testing.T) (context.Context, gungnir.Task) {
			s := &session{stream: fixture(t, "stream-submit-capped.jsonl")}
			return context.Background(), reviewTask(t, s, func(tk *gungnir.Task) { tk.MaxTurns, tk.Output = 20, "" })
		}},
		{"quota", func(t *testing.T) (context.Context, gungnir.Task) {
			f := &fake{stdout: initLine + "\n" + resultLine("success", true, "429", "Claude usage limit reached. Your limit will reset at 3pm."), exit: 1}
			return context.Background(), buildTask(t, f)
		}},
		{"rejected-token", func(t *testing.T) (context.Context, gungnir.Task) {
			f := &fake{stdout: initLine + "\n" + resultLine("success", true, "401", "Invalid bearer token"), exit: 1}
			return context.Background(), buildTask(t, f)
		}},
		{"transient-result", func(t *testing.T) (context.Context, gungnir.Task) {
			f := &fake{stdout: initLine + "\n" + resultLine("success", true, "529", "Overloaded"), exit: 1}
			return context.Background(), buildTask(t, f)
		}},
		{"transient-crash", func(t *testing.T) (context.Context, gungnir.Task) {
			return context.Background(), buildTask(t, &fake{stderr: "node: command not found", exit: 127})
		}},
		{"infra-error", func(t *testing.T) (context.Context, gungnir.Task) {
			return context.Background(), buildTask(t, &fake{err: errors.New("podman exec: no such container")})
		}},
		{"truncated-output", func(t *testing.T) (context.Context, gungnir.Task) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			stream := initLine + "\n" + assistant("m1", 3, 10, 100, 1000) + assistant("m1", 3, 40, 100, 1000) +
				assistant("m2", 5, 20, 0, 2000) + `{"type":"assistant","message":{"id":"m3","role":"assista`
			return ctx, buildTask(t, &fake{stdout: stream, err: ctx.Err()})
		}},
		{"no-result-event", func(t *testing.T) (context.Context, gungnir.Task) {
			return context.Background(), buildTask(t, &fake{stdout: initLine + "\n" + assistant("m1", 7, 9, 0, 11) + "not json at all\n", exit: 137})
		}},
		{"no-sandbox", func(t *testing.T) (context.Context, gungnir.Task) {
			return context.Background(), gungnir.Task{Node: "build", Attempt: 1, TranscriptDir: t.TempDir()}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, tk := c.mk(t)
			golden(t, c.name, outcomeOf(ctx, agent(), tk))
		})
	}

	// The bound on the stream is a package variable the test lowers for its own run.
	t.Run("stream-bound", func(t *testing.T) {
		old := maxStream
		maxStream = 200
		defer func() { maxStream = old }()
		f := &fake{stdout: initLine + "\n" + assistant("m1", 1, 2, 0, 0) + strings.Repeat("noise\n", 100) + okResult + "\n"}
		golden(t, "stream-bound", outcomeOf(context.Background(), agent(), buildTask(t, f)))
	})
}
