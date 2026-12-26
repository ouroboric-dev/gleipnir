//go:build sandbox

package sandbox

// Task RS-T01 of the change reviewer-screenshots: does an attached picture reach a headless session in the
// sandbox? IT STARTS PAID SESSIONS: one turn of the Claude subscription and four sessions on OpenRouter, whose
// worst case paidPlan keeps, with what the first run spent, under $0.10. It is skipped unless the operator asks with YGG_PAID_SESSIONS=yes.
//
// It needs the engine variables of TestSandboxDriverOnARealEngine (see integration_test.go) and, in its own
// environment, OPENROUTER_API_KEY and CLAUDE_CODE_OAUTH_TOKEN, which the adapters hand to the one command of a
// session. It builds the images on the first run. Then run:
//
//	YGG_PAID_SESSIONS=yes go test -tags sandbox -run '^TestAnAttachedImageReachesTheModel$' -count=1 -v -timeout 40m ./sandbox
//
// The sessions, in order; when neither word session on opencode passes, the ones after them do not start, because
// the proposal then changes:
//
//	word                 opencode, qwen3.8-27b, 36 pictures with --file and the prompt on stdin: the first and the
//	                     last hold a word each, and the answer must say both
//	word-qwen4-35b-a3b   the same, asked of qwen4-35b-a3b
//	claude      claude with --input-format stream-json, two pictures in one message: the answer must say both words
//	difference  opencode, qwen4-35b-a3b and then qwen3.8-27b, two pictures with one planted difference: the answer
//	            is recorded, whatever it is
//
// Each session writes its command line, its input, its events and its result to <adapter>/testdata/images/<name>/,
// whether it passed or not. Read them before they are committed.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/claudecode"
	"github.com/ouroboric-dev/gleipnir/opencode"
	"github.com/ouroboric-dev/gungnir"
)

const (
	wordPrompt = "Some of the attached pictures show one large word in capital letters. " +
		"Reply with every such word, in the order of the pictures, and nothing else."
	differencePrompt = "The two attached pictures show the same screen: the first is the design, the second is what was built. " +
		"They differ in exactly one thing. Name it in one or two sentences: say which row, by the word written in it, and what changed."
	sessionTimeout = 5 * time.Minute
	// claudeModel is the model of the one subscription turn, and claudeTokens its token cap (input plus output).
	claudeModel  = "sonnet"
	claudeTokens = 60_000
	// claudeNeedsAGateway leaves the claude session out: its answer is in the change's records, and a new one needs a
	// gateway.
	claudeNeedsAGateway = true
)

// outcome is the result.json of a session.
type outcome struct {
	Session       string              `json:"session"`
	Model         string              `json:"model"`
	CLIVersion    string              `json:"cli_version"`
	Status        gungnir.Status      `json:"status,omitempty"`
	FailureKind   gungnir.FailureKind `json:"failure_kind,omitempty"`
	Error         string              `json:"error,omitempty"`
	Answer        string              `json:"answer"`
	FinishReasons []string            `json:"finish_reasons"`
	GuardTripped  bool                `json:"request_guard_tripped"`
	Usage         gungnir.Usage       `json:"usage"`
	WorstUSD      float64             `json:"worst_case_usd,omitempty"`
	AtMaxPriceUSD float64             `json:"counted_tokens_at_max_price_usd,omitempty"`
	Pictures      int                 `json:"pictures"`
	Words         []string            `json:"words,omitempty"`
	SaidTheWords  *bool               `json:"said_the_words,omitempty"`
	Difference    *recordedDifference `json:"planted_difference,omitempty"`
}

type recordedDifference struct {
	Row   int    `json:"row"`
	Word  string `json:"row_word"`
	What  string `json:"what"`
	Named bool   `json:"named_row_and_colour"` // a hint: a person reads the answer
}

// session runs one session through its adapter and returns what happened.
func session(ctx context.Context, agent gungnir.Agent, task gungnir.Task, runner *attachRunner) outcome {
	task.Sandbox, task.Attempt, task.ReadOnly, task.Timeout = runner, 1, true, sessionTimeout
	r, err := agent.Run(ctx, task)
	o := outcome{Session: task.Node, Model: task.Model, CLIVersion: r.CLIVersion, Status: r.Status, FailureKind: r.Failure,
		Answer: r.Output, Usage: r.Usage, GuardTripped: runner.tripped, FinishReasons: finishReasons(runner.stdout.Bytes())}
	if err != nil {
		o.Error, o.FailureKind = err.Error(), gungnir.FailureOf(err)
		var se *gungnir.SessionError
		if errors.As(err, &se) {
			o.Usage = se.Usage
		}
		if runner.tripped {
			o.FailureKind, o.Error = gungnir.FailureAgent, errRequestGuard.Error()
		}
	} else if r.Status != gungnir.StatusOK {
		o.Error = r.Summary
	}
	return o
}

func keep(t *testing.T, adapter, name string, runner *attachRunner, o outcome, sent [][]byte, kept map[string]int) {
	t.Helper()
	pictures := map[string][]byte{}
	for file, i := range kept {
		pictures[file] = sent[i]
	}
	dir := filepath.Join("..", adapter, "testdata", "images", name)
	if err := saveFixture(dir, imageFixture{Argv: runner.argv, Env: runner.env, Stdin: runner.stdin, Stream: runner.stdout.Bytes(),
		Pictures: pictures, Sent: sent, Result: o}); err != nil {
		t.Errorf("saving the fixture in %s: %v", dir, err)
	}
	t.Logf("%s: model %s, status %q %s, answer %q, usage %+v; saved in %s", name, o.Model, o.Status, o.Error, o.Answer, o.Usage, dir)
}

func TestAnAttachedImageReachesTheModel(t *testing.T) {
	if why := paidSkip(os.Getenv); why != "" {
		t.Skip(why)
	}
	socket, tree, engineTree := itEnv(t)
	if missing := missingCredentials(os.Getenv); len(missing) > 0 {
		t.Fatalf("not set: %v; nothing was started", missing)
	}
	plan := paidPlan()
	worst := 0.0
	for _, s := range plan {
		worst += s.worstUSD()
	}
	if worst > budgetUSD {
		t.Fatalf("the worst case $%.4f is over $%.2f; nothing was started", worst, budgetUSD)
	}
	t.Logf("worst case on OpenRouter $%.4f, and one turn of the Claude subscription", worst)

	pictures, words, err := pictureSet(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	claudeWords, err := differentWords(rand.Reader, 2)
	if err != nil {
		t.Fatal(err)
	}
	var claudePictures [][]byte
	for i, w := range claudeWords {
		p, err := wordPicture([]int{390, 820}[i], 600, w, 0)
		if err != nil {
			t.Fatal(err)
		}
		claudePictures = append(claudePictures, p)
	}
	pair, err := plantedPair(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	cfg := Config{Mounts: []PathMap{{Host: tree, Engine: engineTree}}, Images: ImagesFor(itStack), UID: os.Getuid(), GID: os.Getgid()}
	// A fresh folder for each run, left in place.
	work, err := os.MkdirTemp(tree, "work-")
	if err != nil {
		t.Fatal(err)
	}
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
	id := make([]byte, 4)
	rand.Read(id)
	spec := itTree(t, tree)
	spec.Run = "rs-t01-" + hex.EncodeToString(id)
	spec.Egress = append([]string{}, opencode.Hosts...)
	env, err := d.Up(ctx, spec)
	if err != nil {
		t.Fatalf("Up() = %v", err)
	}
	t.Cleanup(func() { d.Down(context.Background(), env) })
	sandbox := gungnir.Bind(d, env)

	// attach writes a session's pictures into the leaf under names that say nothing about them.
	attach := func(t *testing.T, name string, sent [][]byte) []string {
		t.Helper()
		folder := "in-" + name
		if err := os.Mkdir(filepath.Join(spec.Leaf, folder), 0o755); err != nil {
			t.Fatal(err)
		}
		var files []string
		for i, p := range sent {
			file := folder + "/" + fmt.Sprintf("pic-%02d.png", i+1)
			if err := os.WriteFile(filepath.Join(spec.Leaf, file), p, 0o644); err != nil {
				t.Fatal(err)
			}
			files = append(files, file)
		}
		return files
	}
	openCode := func(t *testing.T, s paidSession, prompt string, sent [][]byte) (outcome, *attachRunner) {
		t.Helper()
		files := attach(t, s.Name, sent)
		ref := "openrouter/" + s.Model
		agent, err := opencode.New(ref, opencode.Config{Privacy: "standard", Reasoning: "low", Price: &s.List})
		if err != nil {
			t.Fatal(err)
		}
		runner := &attachRunner{inner: sandbox, isSession: opencodeSession, guard: true,
			rewrite: func(c gungnir.Cmd) (gungnir.Cmd, error) { return opencodeCommand(c, s, files) }}
		o := session(ctx, agent, gungnir.Task{Role: "reviewer", Node: s.Name, Model: ref, Prompt: prompt,
			MaxTurns: sessionSteps, MaxTokens: s.InputCeiling + s.OutputCap}, runner)
		o.Pictures, o.WorstUSD, o.AtMaxPriceUSD = len(sent), s.worstUSD(), s.atMaxPrice(o.Usage)
		return o, runner
	}
	// within stops the test when a session used more input than the bound counted on: the sum no longer holds.
	within := func(t *testing.T, s paidSession, o outcome) bool {
		t.Helper()
		if used := o.Usage.InTok + o.Usage.CacheTok; used > int64(s.InputCeiling) {
			t.Errorf("%s used %d input tokens, over the ceiling %d of the spending bound: no further session starts", s.Name, used, s.InputCeiling)
			return false
		}
		return true
	}
	judge := func(t *testing.T, o outcome, version string) {
		t.Helper()
		if o.Error != "" || o.Status != gungnir.StatusOK {
			t.Fatalf("the session failed (%s): %s", o.FailureKind, o.Error)
		}
		if o.CLIVersion != version {
			t.Errorf("the tool's version is %q, want %s", o.CLIVersion, version)
		}
		if !*o.SaidTheWords {
			t.Errorf("the answer %q does not say %v: the pictures did not reach the model, or it can't read them", o.Answer, o.Words)
		}
	}

	// Both models are asked for the words, with the same pictures. Work stops when neither answers.
	read := 0
	for _, s := range plan[:2] {
		carryOn := false
		if t.Run(s.Name, func(t *testing.T) {
			o, runner := openCode(t, s, wordPrompt, pictures)
			said := saysWords(o.Answer, words)
			o.Words, o.SaidTheWords = words, &said
			keep(t, "opencode", s.Name, runner, o, pictures, map[string]int{"picture-01.png": 0, "picture-36.png": 35})
			carryOn = within(t, s, o)
			judge(t, o, OpenCode)
		}) {
			read++
		}
		if !carryOn {
			t.Fatalf("no further session starts after %s", s.Name)
		}
	}
	if read == 0 {
		t.Fatal("work stops: opencode did not answer from attached pictures with either model")
	}

	if !t.Run("claude", func(t *testing.T) {
		if claudeNeedsAGateway {
			t.Skip("the claude-code adapter takes no token since the credential gateway, and this proof starts no gateway")
		}
		agent := &claudecode.Agent{}
		runner := &attachRunner{inner: sandbox, isSession: claudeSession,
			rewrite: func(c gungnir.Cmd) (gungnir.Cmd, error) { return claudeCommand(c, claudePictures) }}
		o := session(ctx, agent, gungnir.Task{Role: "reviewer", Node: "word", Model: claudeModel, Prompt: wordPrompt,
			MaxTurns: 1, MaxTokens: claudeTokens}, runner)
		said := saysWords(o.Answer, claudeWords)
		o.Pictures, o.Words, o.SaidTheWords = len(claudePictures), claudeWords, &said
		keep(t, "claudecode", "word", runner, o, claudePictures, map[string]int{"picture-01.png": 0, "picture-02.png": 1})
		judge(t, o, ClaudeCode)
	}) {
		t.Fatal("work stops: claude did not answer from attached pictures")
	}

	for _, s := range plan[2:] {
		var carryOn bool
		t.Run(s.Name, func(t *testing.T) {
			sent := [][]byte{pair.Before, pair.After}
			o, runner := openCode(t, s, differencePrompt, sent)
			o.Difference = &recordedDifference{Row: pair.Row + 1, Word: pair.Word, What: "the button of this row is blue in the first picture and red in the second",
				Named: o.Error == "" && namesTheDifference(o.Answer, pair.Word)}
			keep(t, "opencode", s.Name, runner, o, sent, map[string]int{"picture-01.png": 0, "picture-02.png": 1})
			// A model that does not run or does not see the difference is a result. An engine or a quota that
			// failed is not one.
			if o.FailureKind == gungnir.FailureInfra || o.FailureKind == gungnir.FailureQuota {
				t.Errorf("%s was not asked (%s): %s", s.Model, o.FailureKind, o.Error)
			}
			carryOn = within(t, s, o)
		})
		if !carryOn && t.Failed() {
			break
		}
	}
}
