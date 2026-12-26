// Package claudecode is the adapter for Claude Code's headless mode, claude -p with stream-json
// output (spec §5). It runs only in a sandbox. It holds no credential: a session reaches its provider
// through the run's gateway with a placeholder (change credential-gateway-claude-code). It starts
// every session with --setting-sources user --strict-mcp-config, never --bare, which can't use a
// subscription's OAuth token, the kind that the gateway holds (sandbox spike B, decided 2026-10-14).
package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ouroboric-dev/gleipnir/failure"
	runner "github.com/ouroboric-dev/gleipnir/session"
	"github.com/ouroboric-dev/gleipnir/submit"
	"github.com/ouroboric-dev/gungnir"
)

// TokenVar is the variable in which Claude Code takes its token. A session gets its gateway's placeholder in it, and
// ygg takes the token for the gateway from the host's variable of this name; the adapter never reads it.
const TokenVar = "CLAUDE_CODE_OAUTH_TOKEN"

// addressVar is the variable that gives the session its gateway's address.
const addressVar = "ANTHROPIC_BASE_URL"

// refused says whether a variable is one that no session is passed, and that a task's list may not name: one that
// begins with ANTHROPIC_ or CLAUDE_, which the program reads for what it is billed to, where it goes and what it sends;
// the key of OpenRouter; and a proxy's variable (spec §6.3; sandbox spike B). The names are taken by their start, not
// from a list, which a move of the program's version would leave behind.
func refused(name string) bool {
	switch strings.ToUpper(name) {
	case "OPENROUTER_API_KEY", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
		return true
	}
	return strings.HasPrefix(name, "ANTHROPIC_") || strings.HasPrefix(name, "CLAUDE_")
}

// maxStream is the most bytes of a session's output the adapter keeps in memory, and the most it
// writes to the transcript. A chatty session is an agent failure, not a host that runs out of memory
// (backlog B-021). A variable so a test can lower it.
var maxStream = 32 << 20

// Agent is the claude-code adapter.
type Agent struct {
	// Getenv reads the host's environment; os.Getenv by default. Tests set it.
	Getenv func(string) string

	// Inactivity is how long a session may print no event before the adapter ends it. Nil, or a pointer to 0, means
	// no guard; a negative time is refused by Run.
	Inactivity *time.Duration
}

var _ gungnir.Agent = (*Agent)(nil)

func (a *Agent) Name() string { return "claude-code" }

func (a *Agent) getenv(k string) string {
	if a.Getenv != nil {
		return a.Getenv(k)
	}
	return os.Getenv(k)
}

// Submits says that the adapter hands a session's typed output back through ygg-submit (gungnir.Submitter).
func (a *Agent) Submits() bool { return true }

var _ gungnir.Submitter = (*Agent)(nil)

// ReadsImages says that the model behind claude-code reads images (gungnir.ImageReader).
func (a *Agent) ReadsImages() bool { return true }

var _ gungnir.ImageReader = (*Agent)(nil)

// maxImage is the most bytes of one picture the adapter sends. Odin keeps no picture over 2 MiB; the adapter holds the
// same line so that a file of any other origin cannot fill its memory.
const maxImage = 2 << 20

// firstMessage is the session's input when the task has images: one stream-json line, a user message with an image
// block for each file in the order of t.Images and then the prompt as text, as the fixture of the image proof holds it.
// It fails, before anything starts, for an image that is not a regular PNG file of the working folder.
func firstMessage(t gungnir.Task) ([]byte, error) {
	if err := t.CheckImages(); err != nil {
		return nil, fmt.Errorf("claude-code: %w", err)
	}
	if t.Workdir == "" {
		return nil, errors.New("claude-code: a task with images needs a working folder")
	}
	type block struct {
		Type   string `json:"type"`
		Source any    `json:"source,omitempty"`
		Text   string `json:"text,omitempty"`
	}
	content := make([]block, 0, len(t.Images)+1)
	for _, rel := range t.Images {
		p := filepath.Join(t.Workdir, filepath.FromSlash(rel))
		fi, err := os.Lstat(p)
		switch {
		case err != nil:
			return nil, fmt.Errorf("claude-code: image %q: %w", rel, err)
		case !fi.Mode().IsRegular():
			return nil, fmt.Errorf("claude-code: image %q is not a regular file", rel)
		case fi.Size() > maxImage:
			return nil, fmt.Errorf("claude-code: image %q is over %d MiB", rel, maxImage>>20)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("claude-code: image %q: %w", rel, err)
		}
		if !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
			return nil, fmt.Errorf("claude-code: image %q is not a PNG file", rel)
		}
		content = append(content, block{Type: "image", Source: map[string]string{
			"type": "base64", "media_type": "image/png", "data": base64.StdEncoding.EncodeToString(b)}})
	}
	content = append(content, block{Type: "text", Text: t.Prompt})
	return json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}})
}

// submitTools are the two tools of ygg-submit, as Claude Code names the tools of an MCP server.
const submitTools = "mcp__" + submit.Server + "__submit,mcp__" + submit.Server + "__check"

// mcpConfig is the one MCP server of a session that returns contract: ygg-submit by its command, with no
// arguments, and the contract in its environment. The managed settings allow exactly that command.
func mcpConfig(contract string) string {
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{submit.Server: map[string]any{
		"command": submit.Command, "env": map[string]string{submit.ContractVar: contract}}}})
	return string(b)
}

// Args returns the command line of one session, apart from its prompt, which goes on stdin. A
// read-only role gets read and search tools and nothing else; the others get the file and shell
// tools, which the sandbox contains. A session that returns a contract (t.Output) also gets the
// two tools of ygg-submit, from the one server --mcp-config names; --strict-mcp-config stays, so a
// server in the leaf's own .mcp.json is never read.
func Args(t gungnir.Task) []string {
	args := []string{"claude", "-p", "--output-format", "stream-json", "--verbose", "--no-session-persistence",
		"--setting-sources", "user", "--strict-mcp-config"}
	tools := "Bash,Edit,Write,Read,Grep,Glob"
	if t.ReadOnly {
		tools = "Read,Grep,Glob"
	}
	if t.Output != "" {
		args = append(args, "--mcp-config", mcpConfig(t.Output))
		tools += "," + submitTools
	}
	if t.Model != "" {
		args = append(args, "--model", t.Model)
	}
	if t.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(t.MaxTurns))
	}
	mode := "acceptEdits"
	if t.ReadOnly {
		mode = "dontAsk"
	}
	args = append(args, "--tools", tools, "--allowedTools", tools, "--permission-mode", mode)
	if len(t.Images) > 0 {
		// The first message holds the pictures, so the prompt goes in as a stream-json message.
		args = append(args, "--input-format", "stream-json")
	}
	return args
}

// Run runs one session in the task's sandbox, on the shared session runner, and reports how it ended and what it used.
// Each session has a driver of its own.
func (a *Agent) Run(ctx context.Context, t gungnir.Task) (gungnir.Result, error) {
	var limit time.Duration
	if a.Inactivity != nil {
		if limit = *a.Inactivity; limit < 0 {
			return gungnir.Result{}, fmt.Errorf("claude-code: inactivity %v is negative; use 0 to turn the guard off", limit)
		}
	}
	return runner.Run(ctx, t, newDriver(a), runner.Options{Name: "claude-code", Inactivity: limit, MaxStream: maxStream})
}

// lastSubmit is the output document of the last submit call of the stream that its tool result accepted, or nil.
// A call is an assistant message's tool_use block; its result is a tool_result block of a later user message,
// with the same id. A stream that held no such pair, or only refused calls, gives nil.
func lastSubmit(ctx context.Context, t gungnir.Task, stream []byte) ([]byte, error) {
	tr := submit.NewTracker(t.Output)
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' || !bytes.Contains(line, []byte("submit")) && !bytes.Contains(line, []byte(`"tool_result"`)) {
			continue
		}
		var e struct {
			Message struct {
				Content []struct {
					Type      string          `json:"type"`
					ID        string          `json:"id"`
					Name      string          `json:"name"`
					Input     json.RawMessage `json:"input"`
					ToolUseID string          `json:"tool_use_id"`
					Content   json.RawMessage `json:"content"`
					IsError   bool            `json:"is_error"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		for _, b := range e.Message.Content {
			switch {
			case b.Type == "tool_use" && b.Name == "mcp__"+submit.Server+"__submit":
				tr.Call(b.ID, b.Input)
			case b.Type == "tool_result":
				tr.Result(b.ToolUseID, resultText(b.Content), b.IsError)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	input := tr.Last()
	if input == nil {
		return nil, nil
	}
	return submit.Document(ctx, t.Sandbox, input)
}

// resultText is the text of a tool result's content, which is a string or a list of blocks.
func resultText(c json.RawMessage) string {
	var s string
	if json.Unmarshal(c, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(c, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// unfinished says how a session failed that ended without a usable result. A tool that crashed before
// it printed a single event is the transient failure of spec §12, unless its stderr says the quota is
// used up; one that got going and then died, or printed numbers we can't read, failed as an agent does.
func unfinished(seen bool, exit int, stderr string) gungnir.FailureKind {
	if k := failure.Classify(0, stderr); k == gungnir.FailureQuota {
		return k
	}
	if !seen && exit != 0 {
		return gungnir.FailureTransient
	}
	return gungnir.FailureAgent
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		return "…" + s[len(s)-300:]
	}
	return s
}

type event struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Version string `json:"claude_code_version"`

	// Message is read only for an assistant event: a message of another shape, such as a user message whose
	// content is a string, must not make the whole line unreadable.
	Message json.RawMessage `json:"message"`

	IsError      *bool           `json:"is_error"`
	Result       string          `json:"result"`
	NumTurns     *int64          `json:"num_turns"`
	TotalCost    *float64        `json:"total_cost_usd"`
	APIErrStatus json.RawMessage `json:"api_error_status"`
	Usage        *struct {
		Input         *int64 `json:"input_tokens"`
		Output        *int64 `json:"output_tokens"`
		CacheCreation *int64 `json:"cache_creation_input_tokens"`
		CacheRead     *int64 `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

// ending is what a stream says of its session's end beside the result: whether the session stopped at its turn
// limit, and the text of its last assistant message that said anything.
type ending struct {
	maxTurns bool
	last     string
}

// parse reads a session's stream and returns what its result event says; seen reports whether the
// stream held any event at all. Anything the result event should hold and doesn't is an error:
// missing usage is never read as zero (spec §4.6).
func parse(r io.Reader) (res gungnir.Result, end ending, seen bool, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var version, lastID string
	var final *event
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e event
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		seen = true
		switch e.Type {
		case "system":
			if e.Subtype == "init" && e.Version != "" {
				version = e.Version
			}
		case "assistant":
			// The stream prints a message one content block per event, all with the message's id.
			var m struct {
				ID      string `json:"id"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}
			if json.Unmarshal(e.Message, &m) != nil {
				continue
			}
			var said string
			for _, b := range m.Content {
				if b.Type == "text" {
					said += b.Text
				}
			}
			if strings.TrimSpace(said) == "" {
				continue
			}
			if m.ID == "" || m.ID != lastID {
				end.last = ""
			}
			end.last, lastID = end.last+said, m.ID
		case "result":
			ev := e
			final = &ev
		}
	}
	if err := sc.Err(); err != nil {
		return gungnir.Result{}, end, seen, err
	}
	if final == nil {
		return gungnir.Result{}, end, seen, errors.New("the session ended without a result event")
	}
	end.maxTurns = final.Subtype == "error_max_turns"
	u := final.Usage
	if u == nil || u.Input == nil || u.Output == nil || u.CacheRead == nil || u.CacheCreation == nil || final.NumTurns == nil || final.TotalCost == nil || final.IsError == nil {
		return gungnir.Result{}, end, seen, errors.New("the result event lacks usage, turns, cost or is_error; refusing to read missing numbers as zero")
	}
	r2 := gungnir.Result{
		Status:     gungnir.StatusOK,
		Summary:    clip(final.Result),
		Output:     strings.TrimSpace(final.Result),
		CLIVersion: version,
		Usage: gungnir.Usage{
			InTok: *u.Input + *u.CacheCreation, OutTok: *u.Output, CacheTok: *u.CacheRead,
			Turns: *final.NumTurns, CostUSD: *final.TotalCost,
		},
	}
	if *final.IsError || final.Subtype != "success" {
		r2.Status, r2.Failure = gungnir.StatusFailed, gungnir.FailureAgent
		if r2.Summary == "" {
			r2.Summary = final.Subtype
		}
		status := 0
		if s := strings.Trim(string(final.APIErrStatus), "\" "); s != "" && s != "null" {
			r2.Summary += " (API status " + s + ")"
			status, _ = strconv.Atoi(s)
		}
		// A turn limit or a crash inside the session is the agent's; only what the API said can be
		// transient or a used-up quota. Run reports the turn limit of a session with a contract and a cap as turn-limit.
		if final.Subtype == "success" {
			r2.Failure = failure.Classify(status, final.Result)
		}
	}
	return r2, end, seen, r2.Validate()
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= 1000 {
		return s
	}
	return string([]rune(s)[:1000]) + "…"
}

// partialUsage adds up what a session's assistant messages reported before it ended, for a session
// that left no result event (a timeout, a crash). The numbers are a lower bound: the last message may be
// cut off, and the cost isn't known (it is zero, marked estimated). A message the stream repeats, one
// event per content block, counts once, at its largest figures; one with no id counts on its own, which
// can only overcount, and a cap should err that way.
func partialUsage(stream []byte) gungnir.Usage {
	var t tally
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		t.add(sc.Bytes())
	}
	return t.usage()
}

// tally adds up the usage of a stream's assistant messages, line by line, by the rules of partialUsage.
type tally struct {
	byID map[string]tokens
	anon []tokens
}

type tokens struct{ in, out, cacheNew, cacheRead int64 }

// add reads one line of the stream; a line that is not an assistant message changes nothing.
func (t *tally) add(line []byte) {
	var e struct {
		Type    string `json:"type"`
		Message struct {
			ID  string `json:"id"`
			Raw struct {
				Input     int64 `json:"input_tokens"`
				Output    int64 `json:"output_tokens"`
				CacheNew  int64 `json:"cache_creation_input_tokens"`
				CacheRead int64 `json:"cache_read_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &e) != nil || e.Type != "assistant" {
		return
	}
	u := tokens{e.Message.Raw.Input, e.Message.Raw.Output, e.Message.Raw.CacheNew, e.Message.Raw.CacheRead}
	if e.Message.ID == "" {
		t.anon = append(t.anon, u)
		return
	}
	if t.byID == nil {
		t.byID = map[string]tokens{}
	}
	old := t.byID[e.Message.ID]
	t.byID[e.Message.ID] = tokens{max(old.in, u.in), max(old.out, u.out), max(old.cacheNew, u.cacheNew), max(old.cacheRead, u.cacheRead)}
}

func (t *tally) usage() gungnir.Usage {
	var sum gungnir.Usage
	add := func(t tokens) {
		sum.InTok += t.in + t.cacheNew
		sum.OutTok += t.out
		sum.CacheTok += t.cacheRead
		sum.Turns++
	}
	for _, m := range t.byID {
		add(m)
	}
	for _, m := range t.anon {
		add(m)
	}
	sum.CostEstimated = sum.Turns > 0
	return sum
}
