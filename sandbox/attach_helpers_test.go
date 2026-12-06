package sandbox

// What TestAnAttachedImageReachesTheModel (integration_images_test.go) is made of, apart from the engine and the
// models (task RS-T01 of the change reviewer-screenshots). It is test code with no build tag, so CI builds and
// tests it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"

	"github.com/ouroboric-dev/gleipnir/claudecode"
	"github.com/ouroboric-dev/gleipnir/opencode"
	"github.com/ouroboric-dev/gungnir"
)

// paidVar is how the operator asks for paid sessions: paidVar=yes, and no other value.
const paidVar = "YGG_PAID_SESSIONS"

// paidSkip says why the paid test is skipped, or "" when the operator asked for it.
func paidSkip(getenv func(string) string) string {
	if getenv(paidVar) == "yes" {
		return ""
	}
	return "it starts paid model sessions: set " + paidVar + "=yes to ask for them"
}

// missingCredentials names the credential variables that are not set. It never returns a value.
func missingCredentials(getenv func(string) string) []string {
	var missing []string
	for _, name := range []string{opencode.KeyVar, claudecode.TokenVar} {
		if getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	return missing
}

// ---- the pictures ----

const (
	consonants = "BDFGKLMNPRSTVZ"
	vowels     = "AEU"
)

func pick(r io.Reader, n int) (int, error) {
	v, err := rand.Int(r, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(v.Int64()), nil
}

// proofWord is six letters that no model can guess: consonant and vowel in turn.
func proofWord(r io.Reader) (string, error) {
	var w []byte
	for i := range 6 {
		set := consonants
		if i%2 == 1 {
			set = vowels
		}
		n, err := pick(r, len(set))
		if err != nil {
			return "", err
		}
		w = append(w, set[n])
	}
	return string(w), nil
}

func canvas(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	fill(img, img.Bounds(), color.White)
	return img
}

func fill(img *image.RGBA, r image.Rectangle, c color.Color) {
	draw.Draw(img, r, image.NewUniform(c), image.Point{}, draw.Src)
}

// proofFont is Go's own bold face: letters with smoothed edges, as in a screenshot. A first run drew them in blocks,
// and the model misread some.
var proofFont = sync.OnceValues(func() (*opentype.Font, error) { return opentype.Parse(gobold.TTF) })

var capitals = regexp.MustCompile(`^[A-Z]+$`)

// lettering is word in capitals of the given height in pixels, ready to draw, with its width.
func lettering(height int, word string) (font.Face, int, error) {
	if !capitals.MatchString(word) {
		return nil, 0, fmt.Errorf("%q is not a word in capital letters", word)
	}
	f, err := proofFont()
	if err != nil {
		return nil, 0, err
	}
	// The size of a face is its em square; measure a capital to get the size that gives the height asked for.
	const probe = 1000
	face, err := opentype.NewFace(f, &opentype.FaceOptions{Size: probe, DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		return nil, 0, err
	}
	bounds, _, _ := face.GlyphBounds('H')
	size := float64(probe) * float64(height) / (float64(bounds.Max.Y-bounds.Min.Y) / 64)
	face, err = opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		return nil, 0, err
	}
	return face, font.MeasureString(face, word).Ceil(), nil
}

// write draws word in black capitals of the given height, its top left corner at (x, y).
func write(img *image.RGBA, x, y, height int, word string) error {
	face, width, err := lettering(height, word)
	if err != nil {
		return err
	}
	if x < 0 || x+width > img.Bounds().Dx() {
		return fmt.Errorf("%q is %d pixels wide and does not fit the picture", word, width)
	}
	d := font.Drawer{Dst: img, Src: image.Black, Face: face, Dot: fixed.P(x, y+height)}
	d.DrawString(word)
	return nil
}

func encode(img image.Image) ([]byte, error) {
	var b bytes.Buffer
	err := png.Encode(&b, img)
	return b.Bytes(), err
}

// wordPicture is a white picture with word large in its middle. With no word it is a plain screen of coloured
// blocks, none black, which seed makes different from the others.
func wordPicture(w, h int, word string, seed int) ([]byte, error) {
	img := canvas(w, h)
	if word == "" {
		fill(img, image.Rect(0, 0, w, 64), color.RGBA{40, 60, uint8(100 + seed*3%150), 255})
		for i := 0; 100+i*180+120 < h; i++ {
			fill(img, image.Rect(24, 100+i*180, w-24-(seed*7+i*31)%(w/3), 100+i*180+120), color.RGBA{uint8(200 + (seed+i)%50), uint8(210 + seed%40), 235, 255})
		}
		return encode(img)
	}
	height := 7 * (w / 50)
	_, width, err := lettering(height, word)
	if err != nil {
		return nil, err
	}
	if err := write(img, (w-width)/2, (h-height)/2, height, word); err != nil {
		return nil, err
	}
	return encode(img)
}

// differentWords returns n proof words, no two the same.
func differentWords(r io.Reader, n int) ([]string, error) {
	var words []string
	for len(words) < n {
		w, err := proofWord(r)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(words, w) {
			words = append(words, w)
		}
	}
	return words, nil
}

// pictureSet is the 36 pictures of the opencode word session: the capture rung's three widths, 12 of each, at its
// greatest height (1600 pixels and a caption of 32). The first and the last hold a word each, so an answer with both
// shows that the whole list arrived, in order.
func pictureSet(r io.Reader) ([][]byte, []string, error) {
	words, err := differentWords(r, 2)
	if err != nil {
		return nil, nil, err
	}
	var pictures [][]byte
	for i := range 36 {
		word := ""
		switch i {
		case 0:
			word = words[0]
		case 35:
			word = words[1]
		}
		p, err := wordPicture([]int{390, 820, 1280}[i%3], 1632, word, i)
		if err != nil {
			return nil, nil, err
		}
		pictures = append(pictures, p)
	}
	return pictures, words, nil
}

// planted is two pictures of one made-up screen of four rows, each with a word and a blue button. In After the
// button of one row is red.
type planted struct {
	Before, After []byte
	Words         []string
	Row           int
	Word          string // the word of that row
}

// buttonOf is where the button of a row is.
func buttonOf(row int) image.Rectangle { return image.Rect(270, 150+row*150, 360, 200+row*150) }

func plantedPair(r io.Reader) (planted, error) {
	words, err := differentWords(r, 4)
	if err != nil {
		return planted{}, err
	}
	row, err := pick(r, 4)
	if err != nil {
		return planted{}, err
	}
	p := planted{Words: words, Row: row, Word: words[row]}
	blue, red := color.RGBA{30, 90, 220, 255}, color.RGBA{220, 40, 40, 255}
	for _, after := range []bool{false, true} {
		img := canvas(390, 800)
		fill(img, image.Rect(0, 0, 390, 80), color.RGBA{40, 60, 90, 255})
		for i, w := range words {
			fill(img, image.Rect(16, 120+i*150, 374, 230+i*150), color.RGBA{232, 234, 240, 255})
			if err := write(img, 36, 161+i*150, 28, w); err != nil {
				return planted{}, err
			}
			c := blue
			if after && i == row {
				c = red
			}
			fill(img, buttonOf(i), c)
		}
		b, err := encode(img)
		if err != nil {
			return planted{}, err
		}
		if after {
			p.After = b
		} else {
			p.Before = b
		}
	}
	return p, nil
}

// ---- reading an answer ----

var redWord = regexp.MustCompile(`\bred\b`)

// namesTheDifference is a hint beside the recorded answer, which a person reads: it names the row by its word and
// says the colour red.
func namesTheDifference(answer, rowWord string) bool {
	a := strings.ToLower(answer)
	return strings.Contains(a, strings.ToLower(rowWord)) && redWord.MatchString(a)
}

// saysWords reports whether the answer holds every word, in order.
func saysWords(answer string, words []string) bool {
	rest := strings.ToUpper(answer)
	for _, w := range words {
		i := strings.Index(rest, w)
		if i < 0 {
			return false
		}
		rest = rest[i+len(w):]
	}
	return true
}

// ---- the spending bound ----

// budgetUSD is what the founder allowed on OpenRouter (Q5: under $0.10).
const budgetUSD = 0.10

// spentUSD is what the first run of 2026-12-06 may have cost: its one session counted at the dearest price it allowed.
const spentUSD = 0.0045

// sessionSteps is the opencode step cap of a session. A right answer takes one step. The cap does not bound the
// requests of a model that keeps calling tools: opencode 1.18.32 then goes on asking, with a message that the
// steps are used up (seen against a stand-in provider). The request guard of attachRunner bounds them.
const sessionSteps = 2

// paidSession is one OpenRouter session and its bounds.
type paidSession struct {
	Name, Model string
	// InputCeiling is the most input tokens one request is counted as. It rests on arithmetic over what is sent
	// (one token for each 256 pixels), not on a cap the provider enforces; the test fails when a session goes over.
	InputCeiling int
	OutputCap    int // limit.output of the model, which opencode sends as max_tokens
	// MaxRequests is the requests counted: the one that answers, one that the guard cuts off, and one more that
	// may start while the sandbox kills the command.
	MaxRequests              int
	MaxPrompt, MaxCompletion float64        // dollars per million tokens: provider.max_price, so no dearer provider is used
	List                     opencode.Price // the list price of 2026-12-05 (proposal, "Reviewer model"), for the estimate
}

func (s paidSession) worstUSD() float64 {
	return float64(s.MaxRequests) * (float64(s.InputCeiling)*s.MaxPrompt + float64(s.OutputCap)*s.MaxCompletion) / 1e6
}

// atMaxPrice is what a session's counted tokens cost at the dearest price it allows.
func (s paidSession) atMaxPrice(u gungnir.Usage) float64 {
	return (float64(u.InTok+u.CacheTok)*s.MaxPrompt + float64(u.OutTok)*s.MaxCompletion) / 1e6
}

const (
	qwen4 = "qwen/qwen4-35b-a3b"
	qwen3 = "qwen/qwen3.8-27b"
)

// paidPlan is every OpenRouter session of the test, in order: the word in 36 pictures asked of each model, then the
// planted difference asked of each. Each max_price is 1.25 times the list price. The bounds of the word sessions
// were tightened after the first run (50,787 input and 247 output tokens), so that both fit what is left of Q5's sum.
func paidPlan() []paidSession {
	list3 := opencode.Price{Input: 0.06, Output: 1.96, CacheRead: 0.059, CacheWrite: 0.06}
	list4 := opencode.Price{Input: 0.06, Output: 0.36, CacheRead: 0.003, CacheWrite: 0.06}
	return []paidSession{
		{Name: "word", Model: qwen3, InputCeiling: 104_000, OutputCap: 2000, MaxRequests: 3, MaxPrompt: 0.075, MaxCompletion: 2.45, List: list3},
		{Name: "word-qwen4-35b-a3b", Model: qwen4, InputCeiling: 104_000, OutputCap: 2000, MaxRequests: 3, MaxPrompt: 0.075, MaxCompletion: 0.45, List: list4},
		{Name: "difference-qwen4-35b-a3b", Model: qwen4, InputCeiling: 20_000, OutputCap: 2500, MaxRequests: 3, MaxPrompt: 0.075, MaxCompletion: 0.45, List: list4},
		{Name: "difference-qwen3.8-27b", Model: qwen3, InputCeiling: 20_000, OutputCap: 2500, MaxRequests: 3, MaxPrompt: 0.075, MaxCompletion: 2.45, List: list3},
	}
}

// ---- the requests ----

// opencodeCommand is the adapter's session command with the pictures attached: one --file each, in order, and a
// title, without which opencode asks the model for one in a second request that carries the pictures again and is
// not in the session's usage. The configuration is the adapter's, plus what this proof needs: image input declared
// for the model, the output cap, the price ceiling, and every tool denied, so the model can see a picture only as
// an attachment.
func opencodeCommand(c gungnir.Cmd, s paidSession, files []string) (gungnir.Cmd, error) {
	var conf map[string]any
	if err := json.Unmarshal([]byte(c.Env["OPENCODE_CONFIG_CONTENT"]), &conf); err != nil {
		return c, fmt.Errorf("the session's configuration: %w", err)
	}
	object := func(m map[string]any, key string) map[string]any {
		v, _ := m[key].(map[string]any)
		return v
	}
	model := object(object(object(object(conf, "provider"), "openrouter"), "models"), s.Model)
	if model == nil {
		return c, fmt.Errorf("the session's configuration names no openrouter model %s", s.Model)
	}
	options := object(model, "options")
	if options == nil {
		options = map[string]any{}
		model["options"] = options
	}
	routing := map[string]any{}
	maps.Copy(routing, object(options, "provider"))
	routing["max_price"] = map[string]any{"prompt": s.MaxPrompt, "completion": s.MaxCompletion}
	options["provider"] = routing
	model["attachment"], model["tool_call"] = true, true
	model["modalities"] = map[string]any{"input": []string{"text", "image"}, "output": []string{"text"}}
	// A context far over what is sent: opencode must not compact the session, which would drop pictures.
	model["limit"] = map[string]any{"context": 1_000_000, "output": s.OutputCap}
	conf["permission"] = map[string]any{"*": "deny"}
	raw, err := json.Marshal(conf)
	if err != nil {
		return c, err
	}
	c.Env = maps.Clone(c.Env)
	c.Env["OPENCODE_CONFIG_CONTENT"] = string(raw)
	c.Argv = append(slices.Clone(c.Argv), "--title", "rs-t01")
	for _, f := range files {
		c.Argv = append(c.Argv, "--file", f)
	}
	return c, nil
}

type imageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type contentBlock struct {
	Type   string       `json:"type"`
	Source *imageSource `json:"source,omitempty"`
	Text   string       `json:"text,omitempty"`
}

type userMessage struct {
	Type    string `json:"type"`
	Message struct {
		Role    string         `json:"role"`
		Content []contentBlock `json:"content"`
	} `json:"message"`
}

// claudeCommand is the adapter's session command reading stream-json: one user message with an image block for
// each picture, in order, then the prompt.
func claudeCommand(c gungnir.Cmd, pictures [][]byte) (gungnir.Cmd, error) {
	prompt, err := io.ReadAll(c.Stdin)
	if err != nil {
		return c, err
	}
	m := userMessage{Type: "user"}
	m.Message.Role = "user"
	for _, p := range pictures {
		m.Message.Content = append(m.Message.Content, contentBlock{Type: "image", Source: &imageSource{"base64", "image/png", base64.StdEncoding.EncodeToString(p)}})
	}
	m.Message.Content = append(m.Message.Content, contentBlock{Type: "text", Text: string(prompt)})
	line, err := json.Marshal(m)
	if err != nil {
		return c, err
	}
	c.Argv = append(slices.Clone(c.Argv), "--input-format", "stream-json")
	c.Stdin = bytes.NewReader(append(line, '\n'))
	return c, nil
}

func opencodeSession(argv []string) bool {
	return len(argv) > 1 && argv[0] == "opencode" && argv[1] == "run"
}

func claudeSession(argv []string) bool {
	return len(argv) > 1 && argv[0] == "claude" && slices.Contains(argv, "-p")
}

// attachRunner stands between an adapter and its sandbox. It rewrites the session's command, keeps what was sent
// and what came back, and, with guard, ends an opencode session as soon as it is about to make a second request.
// Any other command, such as the adapter's version question, passes as it is.
type attachRunner struct {
	inner     gungnir.Runner
	isSession func([]string) bool
	rewrite   func(gungnir.Cmd) (gungnir.Cmd, error)
	guard     bool

	tripped bool
	argv    []string
	env     map[string]string
	stdin   []byte
	stdout  bytes.Buffer
}

var errRequestGuard = errors.New("the request guard ended the session: it was about to make a second request")

func (r *attachRunner) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	if !r.isSession(c.Argv) {
		return r.inner.Run(ctx, c)
	}
	if r.argv != nil {
		return gungnir.ExecResult{}, errors.New("a second session on one runner")
	}
	c, err := r.rewrite(c)
	if err != nil {
		return gungnir.ExecResult{}, err
	}
	r.argv, r.env = c.Argv, maps.Clone(c.Env)
	if c.Stdin != nil {
		if r.stdin, err = io.ReadAll(c.Stdin); err != nil {
			return gungnir.ExecResult{}, err
		}
		c.Stdin = bytes.NewReader(r.stdin)
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	out := []io.Writer{&r.stdout}
	if c.Stdout != nil {
		out = append(out, c.Stdout)
	}
	if r.guard {
		out = append(out, &requestGuard{trip: func() { r.tripped = true; stop() }})
	}
	c.Stdout = io.MultiWriter(out...)
	res, err := r.inner.Run(ctx, c)
	if r.tripped {
		return res, errors.Join(errRequestGuard, err)
	}
	return res, err
}

// requestGuard reads opencode's events: a step that ended to call a tool, or a second step, means another request.
type requestGuard struct {
	rest  []byte
	steps int
	trip  func()
}

func (g *requestGuard) Write(p []byte) (int, error) {
	g.rest = append(g.rest, p...)
	for {
		line, rest, ok := bytes.Cut(g.rest, []byte("\n"))
		if !ok {
			return len(p), nil
		}
		g.rest = rest
		var e struct {
			Type string `json:"type"`
			Part struct {
				Reason string `json:"reason"`
			} `json:"part"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.Type == "step_start" {
			g.steps++
		}
		if g.steps > 1 || e.Type == "step_finish" && e.Part.Reason == "tool-calls" {
			g.trip()
		}
	}
}

// finishReasons lists why each step of an opencode stream, or the claude session, ended.
func finishReasons(stream []byte) []string {
	var reasons []string
	for _, line := range bytes.Split(stream, []byte("\n")) {
		var e struct {
			Type       string `json:"type"`
			StopReason string `json:"stop_reason"`
			Part       struct {
				Reason string `json:"reason"`
			} `json:"part"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "step_finish":
			reasons = append(reasons, e.Part.Reason)
		case "result":
			reasons = append(reasons, e.StopReason)
		}
	}
	return reasons
}

// ---- the fixtures ----

const redacted = "[redacted]"

// imageFixture is what one session leaves behind.
type imageFixture struct {
	Argv          []string
	Env           map[string]string
	Stdin, Stream []byte
	Pictures      map[string][]byte // the pictures kept beside the fixture, by file name
	Sent          [][]byte          // every picture sent, in order: their base64 text is replaced wherever it stands
	Result        any
}

// saveFixture writes dir/command.json (the command line and the environment the adapter set), stdin.jsonl or
// stdin.txt, stream.jsonl (the events), result.json and the kept pictures. A credential's value never reaches a
// file, whether the tool printed it or not, and an image's base64 text is replaced by its size and hash.
func saveFixture(dir string, f imageFixture) error {
	var swaps []string
	env := maps.Clone(f.Env)
	for _, name := range []string{opencode.KeyVar, claudecode.TokenVar} {
		if v := f.Env[name]; v != "" {
			swaps = append(swaps, v, redacted)
			env[name] = redacted
		}
	}
	for i, p := range f.Sent {
		swaps = append(swaps, base64.StdEncoding.EncodeToString(p), fmt.Sprintf("<picture %d: %d bytes, sha256 %x>", i+1, len(p), sha256.Sum256(p)))
	}
	clean := strings.NewReplacer(swaps...)
	indented := func(v any) ([]byte, error) {
		var b bytes.Buffer
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		e.SetIndent("", "  ")
		err := e.Encode(v)
		return b.Bytes(), err
	}
	command, err := indented(map[string]any{"argv": f.Argv, "env": env})
	if err != nil {
		return err
	}
	result, err := indented(f.Result)
	if err != nil {
		return err
	}
	stdin := "stdin.txt"
	if bytes.HasPrefix(f.Stdin, []byte("{")) {
		stdin = "stdin.jsonl"
	}
	line := func(b []byte) []byte { return append(bytes.TrimRight(b, "\n"), '\n') }
	files := map[string][]byte{"command.json": command, "result.json": result, stdin: line(f.Stdin), "stream.jsonl": line(f.Stream)}
	for name, b := range files {
		files[name] = []byte(clean.Replace(string(b)))
	}
	maps.Copy(files, f.Pictures)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}
