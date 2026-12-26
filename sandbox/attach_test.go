package sandbox

// Tests of everything TestAnAttachedImageReachesTheModel does without a model: the pictures, the gate, the
// requests it builds, its spending bound, its request guard and the fixtures it writes. None needs an engine,
// a network or a credential.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gleipnir/claudecode"
	"github.com/ouroboric-dev/gleipnir/opencode"
	"github.com/ouroboric-dev/gungnir"
)

func getenvOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestPaidSessionsRunOnlyWhenTheOperatorAsks(t *testing.T) {
	for _, v := range []string{"", "1", "true", "YES", "yes ", "no"} {
		if paidSkip(getenvOf(map[string]string{paidVar: v})) == "" {
			t.Errorf("%s=%q would spend money; only the exact word yes may", paidVar, v)
		}
	}
	if why := paidSkip(getenvOf(map[string]string{"OPENROUTER_API_KEY": "k", "YGG_SANDBOX_ENGINE": "e"})); !strings.Contains(why, paidVar+"=yes") {
		t.Errorf("with a key and an engine but no ask: skip reason %q, want it to name %s=yes", why, paidVar)
	}
	if why := paidSkip(getenvOf(map[string]string{paidVar: "yes"})); why != "" {
		t.Errorf("%s=yes: skipped with %q", paidVar, why)
	}
}

func TestTheCredentialIsNamedBeforeAnythingStarts(t *testing.T) {
	// The proof asks for the key of the sessions that it pays for, and for no other: the claude session is left out.
	got := missingCredentials(getenvOf(nil))
	if !slices.Equal(got, []string{opencode.KeyVar}) {
		t.Errorf("missing = %v", got)
	}
	if got := missingCredentials(getenvOf(map[string]string{opencode.KeyVar: "a"})); len(got) != 0 {
		t.Errorf("missing with it set = %v", got)
	}
}

func TestAProofWordIsRandomAndReadable(t *testing.T) {
	seen := map[string]bool{}
	for range 50 {
		w, err := proofWord(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if len(w) != 6 {
			t.Fatalf("word %q is not 6 letters", w)
		}
		for i, c := range w {
			set := consonants
			if i%2 == 1 {
				set = vowels
			}
			if !strings.ContainsRune(set, c) {
				t.Fatalf("word %q: letter %d is not of %q", w, i, set)
			}
		}
		seen[w] = true
	}
	if len(seen) < 45 {
		t.Errorf("50 words held only %d different ones", len(seen))
	}
}

func decode(t *testing.T, b []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("not a PNG: %v", err)
	}
	return img
}

func inked(img image.Image) (n int) {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if r, g, bl, _ := img.At(x, y).RGBA(); r == 0 && g == 0 && bl == 0 {
				n++
			}
		}
	}
	return n
}

// greyed counts the pixels between black and white: the smoothed edges of a font, which a screenshot has.
func greyed(img image.Image) (n int) {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if r, g, bl, _ := img.At(x, y).RGBA(); r == g && g == bl && r > 0 && r < 0xffff {
				n++
			}
		}
	}
	return n
}

// inkBox is the smallest rectangle that holds every pixel that is not white.
func inkBox(img image.Image) (box image.Rectangle) {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if r, g, bl, _ := img.At(x, y).RGBA(); r != 0xffff || g != 0xffff || bl != 0xffff {
				box = box.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	return box
}

func TestAWordPictureDrawsItsLettersLargeInASmoothFont(t *testing.T) {
	for _, w := range []int{390, 820, 1280} {
		b, err := wordPicture(w, 1632, "BAKEMU", 0)
		if err != nil {
			t.Fatal(err)
		}
		img := decode(t, b)
		if s := img.Bounds().Size(); s.X != w || s.Y != 1632 {
			t.Fatalf("size %v", s)
		}
		if inked(img) == 0 || greyed(img) == 0 {
			t.Errorf("width %d: %d black and %d grey pixels, want a smooth font", w, inked(img), greyed(img))
		}
		box, cap := inkBox(img), 7*(w/50)
		if box.Dx() < w/2 || box.Dx() >= w || box.Dy() < cap-2 || box.Dy() > cap+cap/8 {
			t.Errorf("width %d: the word covers %v, want over half the width and capitals of %d pixels", w, box, cap)
		}
		if c := (box.Min.X + box.Max.X) / 2; c < w/2-w/20 || c > w/2+w/20 {
			t.Errorf("width %d: the word %v is not in the middle", w, box)
		}
		other, err := wordPicture(w, 1632, "BAKEMA", 0)
		if err != nil || bytes.Equal(b, other) {
			t.Errorf("two words gave the same picture (%v)", err)
		}
	}
	plain, err := wordPicture(390, 1632, "", 0)
	if err != nil || inked(decode(t, plain)) != 0 {
		t.Errorf("a plain picture holds black pixels (%v)", err)
	}
	if _, err := wordPicture(390, 400, "BA?", 0); err == nil {
		t.Error("a sign that is no capital letter was drawn")
	}
	if _, err := wordPicture(390, 400, "BAKEMUBAKEMU", 0); err == nil {
		t.Error("a word wider than its picture was cut off without a word")
	}
}

func TestThirtySixPicturesHoldAWordFirstAndLast(t *testing.T) {
	pictures, words, err := pictureSet(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if len(pictures) != 36 || len(words) != 2 || words[0] == words[1] {
		t.Fatalf("%d pictures, words %v", len(pictures), words)
	}
	widths := map[int]int{}
	for i, p := range pictures {
		img := decode(t, p)
		widths[img.Bounds().Dx()]++
		if img.Bounds().Dy() != 1632 {
			t.Errorf("picture %d is %d high", i+1, img.Bounds().Dy())
		}
		if has := inked(img) > 0; has != (i == 0 || i == 35) {
			t.Errorf("picture %d: holds a word = %v", i+1, has)
		}
		for j := range i {
			if bytes.Equal(p, pictures[j]) {
				t.Errorf("pictures %d and %d are the same", j+1, i+1)
			}
		}
	}
	if widths[390] != 12 || widths[820] != 12 || widths[1280] != 12 {
		t.Errorf("widths %v, want 12 of each of the capture rung's three", widths)
	}
}

func TestThePlantedPairDiffersInOneButtonOnly(t *testing.T) {
	p, err := plantedPair(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a, b := decode(t, p.Before), decode(t, p.After)
	if a.Bounds() != b.Bounds() {
		t.Fatalf("sizes %v and %v", a.Bounds(), b.Bounds())
	}
	diff := image.Rectangle{}
	for y := range a.Bounds().Dy() {
		for x := range a.Bounds().Dx() {
			if a.At(x, y) != b.At(x, y) {
				diff = diff.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	if diff != buttonOf(p.Row) {
		t.Errorf("the pictures differ in %v, want the button of row %d, %v", diff, p.Row, buttonOf(p.Row))
	}
	if len(p.Words) != 4 || p.Word != p.Words[p.Row] {
		t.Errorf("words %v, row %d, word %q", p.Words, p.Row, p.Word)
	}
}

func TestAnAnswerNamesTheDifferenceByRowAndColour(t *testing.T) {
	for answer, want := range map[string]bool{
		"The button in the BAKEMU row is red in the second picture, blue in the first.": true,
		"bakemu: its button turned RED.":                                                true,
		"The button in the DUSAFE row changed from blue to red":                         false,
		"The BAKEMU row moved.":                                                         false,
		"I see no difference; BAKEMU is rendered the same.":                             false,
		"": false,
	} {
		if got := namesTheDifference(answer, "BAKEMU"); got != want {
			t.Errorf("%q: named = %v, want %v", answer, got, want)
		}
	}
}

func TestAnAnswerSaysTheWordsInOrder(t *testing.T) {
	words := []string{"BAKEMU", "DUSAFE"}
	for answer, want := range map[string]bool{
		"BAKEMU DUSAFE": true, "1. bakemu\n2. dusafe": true,
		"DUSAFE BAKEMU": false, "BAKEMU": false, "": false, "BAKEMUDUSAF": false,
	} {
		if got := saysWords(answer, words); got != want {
			t.Errorf("%q: %v, want %v", answer, got, want)
		}
	}
}

func TestTheWorstCaseOfThePaidPlanIsWithinTenCents(t *testing.T) {
	plan := paidPlan()
	var names []string
	var sum float64
	for _, s := range plan {
		names = append(names, s.Name+" "+s.Model)
		if s.OutputCap <= 0 || s.InputCeiling <= 0 || s.MaxRequests < 3 || s.MaxPrompt < s.List.Input || s.MaxCompletion < s.List.Output || s.List.Input <= 0 {
			t.Errorf("%s: a bound is missing: %+v", s.Name, s)
		}
		sum += s.worstUSD()
	}
	want := []string{"word qwen/qwen3.8-27b", "word-qwen4-35b-a3b qwen/qwen4-35b-a3b", "difference-qwen4-35b-a3b qwen/qwen4-35b-a3b",
		"difference-qwen3.8-27b qwen/qwen3.8-27b"}
	if !slices.Equal(names, want) {
		t.Fatalf("the OpenRouter sessions = %v, want %v", names, want)
	}
	if sum+spentUSD > budgetUSD || budgetUSD != 0.10 || spentUSD < 0.0044 {
		t.Errorf("worst case $%.4f and $%.4f spent before, budget $%.2f; Q5 allows under $0.10", sum, spentUSD, budgetUSD)
	}
	one := paidSession{InputCeiling: 100_000, OutputCap: 1000, MaxRequests: 3, MaxPrompt: 1, MaxCompletion: 10}
	if got := one.worstUSD(); got < 0.3299 || got > 0.3301 {
		t.Errorf("worstUSD = %v, want 3 requests of $0.11", got)
	}
}

// The input ceiling is arithmetic on what is sent, at one token for each 512 pixels: about one and a half times what a
// 28 by 28 patch count gives, and twice the 50,787 input tokens that qwen3.8-27b counted for the whole request on
// 2026-12-06. The test reports a session that goes over it.
func TestTheWordSessionsPicturesFitItsInputCeiling(t *testing.T) {
	pictures, _, err := pictureSet(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := plantedPair(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const rest = 6000 // the system prompt, the prompt and a line of text for each file
	for i, sent := range [][][]byte{pictures, pictures, {pair.Before, pair.After}, {pair.Before, pair.After}} {
		px := 0
		for _, p := range sent {
			s := decode(t, p).Bounds().Size()
			px += s.X * s.Y
		}
		if s := paidPlan()[i]; px/512+rest > s.InputCeiling {
			t.Errorf("%s: %d pixels may be %d tokens, over the ceiling %d", s.Name, px, px/512+rest, s.InputCeiling)
		}
	}
}

func TestTheOpenCodeCommandAttachesEveryFileAndHoldsTheCaps(t *testing.T) {
	s := paidPlan()[2]
	agent, err := opencode.New("openrouter/"+s.Model, opencode.Config{Reasoning: "low", Price: &s.List})
	if err != nil {
		t.Fatal(err)
	}
	task := gungnir.Task{ReadOnly: true, MaxTurns: sessionSteps}
	conf, err := agent.ConfigJSON(task)
	if err != nil {
		t.Fatal(err)
	}
	base := gungnir.Cmd{Argv: opencode.Args(task, s.Model), Env: map[string]string{"OPENCODE_CONFIG_CONTENT": conf, opencode.KeyVar: "k"}, Stdin: strings.NewReader("the prompt")}
	got, err := opencodeCommand(base, s, []string{"in/a.png", "in/b.png"})
	if err != nil {
		t.Fatal(err)
	}
	want := append(opencode.Args(task, s.Model), "--title", "rs-t01", "--file", "in/a.png", "--file", "in/b.png")
	if !slices.Equal(got.Argv, want) {
		t.Errorf("argv = %q\nwant %q", got.Argv, want)
	}
	if in, _ := io.ReadAll(got.Stdin); string(in) != "the prompt" {
		t.Errorf("stdin = %q", in)
	}
	var c struct {
		Provider map[string]struct {
			Options map[string]any
			Models  map[string]struct {
				Attachment bool
				Modalities struct{ Input, Output []string }
				Limit      struct{ Context, Output int }
				Options    struct {
					Reasoning struct{ Effort string }
					Provider  struct {
						MaxPrice struct{ Prompt, Completion float64 } `json:"max_price"`
					}
				}
			}
		}
		Permission map[string]string
		Agent      struct{ Build struct{ Steps int } }
		SmallModel string `json:"small_model"`
	}
	if err := json.Unmarshal([]byte(got.Env["OPENCODE_CONFIG_CONTENT"]), &c); err != nil {
		t.Fatal(err)
	}
	m := c.Provider["openrouter"].Models[s.Model]
	if !m.Attachment || !slices.Equal(m.Modalities.Input, []string{"text", "image"}) || !slices.Equal(m.Modalities.Output, []string{"text"}) {
		t.Errorf("image input is not declared: %+v", m)
	}
	if m.Limit.Output != s.OutputCap || m.Limit.Context < 2*s.InputCeiling {
		t.Errorf("limit = %+v, want output %d and room for the input", m.Limit, s.OutputCap)
	}
	if m.Options.Reasoning.Effort != "low" || m.Options.Provider.MaxPrice.Prompt != s.MaxPrompt || m.Options.Provider.MaxPrice.Completion != s.MaxCompletion {
		t.Errorf("options = %+v", m.Options)
	}
	if len(c.Permission) != 1 || c.Permission["*"] != "deny" {
		t.Errorf("permission = %v: a session with a read tool could read the picture from disk", c.Permission)
	}
	if c.Agent.Build.Steps != sessionSteps || c.SmallModel != "openrouter/"+s.Model {
		t.Errorf("steps %d, small model %q", c.Agent.Build.Steps, c.SmallModel)
	}
	if c.Provider["openrouter"].Options["apiKey"] != "{env:"+opencode.KeyVar+"}" {
		t.Errorf("the key is not a reference: %v", c.Provider["openrouter"].Options)
	}
	if base.Env["OPENCODE_CONFIG_CONTENT"] != conf {
		t.Error("the adapter's own environment was changed")
	}
	if _, err := opencodeCommand(gungnir.Cmd{Argv: base.Argv, Env: map[string]string{}}, s, nil); err == nil {
		t.Error("a command with no configuration was accepted")
	}
}

func TestTheClaudeCommandSendsOneMessageWithEveryPicture(t *testing.T) {
	task := gungnir.Task{ReadOnly: true, MaxTurns: 1, Model: "sonnet"}
	pictures := [][]byte{[]byte("first"), []byte("second")}
	got, err := claudeCommand(gungnir.Cmd{Argv: claudecode.Args(task), Stdin: strings.NewReader("read them")}, pictures)
	if err != nil {
		t.Fatal(err)
	}
	if want := append(claudecode.Args(task), "--input-format", "stream-json"); !slices.Equal(got.Argv, want) {
		t.Errorf("argv = %q\nwant %q", got.Argv, want)
	}
	in, err := io.ReadAll(got.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(in, []byte("\n")) != 1 || !bytes.HasSuffix(in, []byte("\n")) {
		t.Fatalf("stdin is not one line: %q", in)
	}
	want := `{"type":"user","message":{"role":"user","content":[` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + base64.StdEncoding.EncodeToString(pictures[0]) + `"}},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + base64.StdEncoding.EncodeToString(pictures[1]) + `"}},` +
		`{"type":"text","text":"read them"}]}}` + "\n"
	if string(in) != want {
		t.Errorf("stdin = %s\nwant    %s", in, want)
	}
}

// scriptedRunner prints lines, one write each, and stops when its context ends.
type scriptedRunner struct {
	lines   []string
	printed int
	got     []gungnir.Cmd
}

func (r *scriptedRunner) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	r.got = append(r.got, c)
	if c.Stdin != nil {
		if _, err := io.ReadAll(c.Stdin); err != nil {
			return gungnir.ExecResult{}, err
		}
	}
	for _, l := range r.lines {
		if ctx.Err() != nil {
			return gungnir.ExecResult{}, ctx.Err()
		}
		io.WriteString(c.Stdout, l+"\n")
		r.printed++
	}
	return gungnir.ExecResult{}, nil
}

const (
	evStart = `{"type":"step_start","part":{"type":"step-start"}}`
	evTools = `{"type":"step_finish","part":{"type":"step-finish","reason":"tool-calls"}}`
	evStop  = `{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}`
	evText  = `{"type":"text","part":{"type":"text","text":"a \"type\":\"step_start\" in the answer"}}`
)

func TestTheRequestGuardEndsASessionThatAsksAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		lines   []string
		printed int
		tripped bool
	}{
		"one step that stops":      {[]string{evStart, evText, evStop}, 3, false},
		"a step cut at its cap":    {[]string{evStart, strings.Replace(evStop, "stop\"}", "length\"}", 1)}, 2, false},
		"a step that calls a tool": {[]string{evStart, evTools, evStart, evText}, 2, true},
		"a second step, no reason": {[]string{evStart, evText, evStart, evText}, 3, true},
	} {
		inner := &scriptedRunner{lines: tc.lines}
		r := &attachRunner{inner: inner, isSession: opencodeSession, guard: true,
			rewrite: func(c gungnir.Cmd) (gungnir.Cmd, error) { return c, nil }}
		var out bytes.Buffer
		_, err := r.Run(context.Background(), gungnir.Cmd{Argv: []string{"opencode", "run"}, Stdout: &out})
		if inner.printed != tc.printed || r.tripped != tc.tripped || (err != nil) != tc.tripped {
			t.Errorf("%s: printed %d, tripped %v, error %v; want %d and %v", name, inner.printed, r.tripped, err, tc.printed, tc.tripped)
		}
		if out.String() != string(r.stdout.Bytes()) {
			t.Errorf("%s: the recorded stream differs from what the adapter read", name)
		}
	}
}

func TestTheRunnerRewritesAndRecordsTheSessionAlone(t *testing.T) {
	inner := &scriptedRunner{lines: []string{"x"}}
	r := &attachRunner{inner: inner, isSession: opencodeSession, rewrite: func(c gungnir.Cmd) (gungnir.Cmd, error) {
		c.Argv = append(slices.Clone(c.Argv), "--extra")
		return c, nil
	}}
	var out bytes.Buffer
	if _, err := r.Run(context.Background(), gungnir.Cmd{Argv: []string{"opencode", "--version"}, Stdout: &out}); err != nil {
		t.Fatal(err)
	}
	if r.argv != nil || !slices.Equal(inner.got[0].Argv, []string{"opencode", "--version"}) {
		t.Errorf("the version command was rewritten or recorded: %q, %q", inner.got[0].Argv, r.argv)
	}
	if _, err := r.Run(context.Background(), gungnir.Cmd{Argv: []string{"opencode", "run"}, Env: map[string]string{"A": "b"}, Stdin: strings.NewReader("in"), Stdout: &out}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.argv, []string{"opencode", "run", "--extra"}) || r.env["A"] != "b" || string(r.stdin) != "in" || r.stdout.String() != "x\n" {
		t.Errorf("recorded argv %q, env %v, stdin %q, stdout %q", r.argv, r.env, r.stdin, r.stdout.String())
	}
	if !claudeSession([]string{"claude", "-p", "--verbose"}) || claudeSession([]string{"claude", "--version"}) {
		t.Error("claudeSession does not tell a session from another command")
	}
}

func TestAFixtureHoldsTheCommandAndEventsAndNoCredentialOrImage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "claudecode", "testdata", "images", "word")
	picture := bytes.Repeat([]byte("PNGDATA"), 40)
	data := base64.StdEncoding.EncodeToString(picture)
	const key, token = "stand-in-key-value", "stand-in-token-value"
	f := imageFixture{
		Argv:     []string{"claude", "-p", "--input-format", "stream-json"},
		Env:      map[string]string{opencode.KeyVar: key, claudecode.TokenVar: token, "OPENCODE_CONFIG_CONTENT": `{"a":1}`},
		Stdin:    []byte(`{"data":"` + data + `"}` + "\n"),
		Stream:   []byte(`{"type":"system","note":"` + token + " " + key + `"}` + "\n" + `{"type":"user","data":"` + data + `"}` + "\n"),
		Pictures: map[string][]byte{"picture-01.png": picture},
		Sent:     [][]byte{picture},
		Result:   map[string]any{"answer": "echo " + token, "named": true},
	}
	if err := saveFixture(dir, f); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, name := range []string{"command.json", "stdin.jsonl", "stream.jsonl", "result.json"} {
		got := read(name)
		for what, secret := range map[string]string{"the key": key, "the token": token, "the image's bytes": data} {
			if strings.Contains(got, secret) {
				t.Errorf("%s holds %s", name, what)
			}
		}
		if !strings.HasSuffix(got, "\n") {
			t.Errorf("%s ends without a newline", name)
		}
	}
	var cmd struct {
		Argv []string
		Env  map[string]string
	}
	if err := json.Unmarshal([]byte(read("command.json")), &cmd); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cmd.Argv, f.Argv) || cmd.Env["OPENCODE_CONFIG_CONTENT"] != `{"a":1}` || cmd.Env[claudecode.TokenVar] != redacted {
		t.Errorf("command.json = %+v", cmd)
	}
	if !strings.Contains(read("stdin.jsonl"), "<picture 1: 280 bytes, sha256 ") {
		t.Errorf("stdin.jsonl does not say which picture stood there: %s", read("stdin.jsonl"))
	}
	if strings.Count(read("stream.jsonl"), "\n") != 2 {
		t.Errorf("the stream's lines were not kept: %s", read("stream.jsonl"))
	}
	if read("picture-01.png") != string(picture) {
		t.Error("the picture was not kept")
	}
}
