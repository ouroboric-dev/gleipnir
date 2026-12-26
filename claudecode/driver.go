package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/ouroboric-dev/gleipnir/failure"
	runner "github.com/ouroboric-dev/gleipnir/session" // as runner: the tests of this package have a session of their own
	"github.com/ouroboric-dev/gungnir"
)

// driver is the adapter's part of one session on the shared runner (package session): the command, the reading of
// Claude Code's events and the result. It serves one session, because it keeps that session's token tally.
//
// claude -p --output-format stream-json prints a message one content block per event: a tool_use block in an assistant
// event when a tool starts, and a tool_result block in a user event when it ends. Observe says so to the silence guard,
// so a tool that runs long is not read as a silent session.
type driver struct {
	a     *Agent
	live  tally // what the session's assistant messages reported so far
	total int64 // live's input plus output tokens at the last line
}

var _ runner.Driver = (*driver)(nil)

// newDriver is the driver of one session of a.
func newDriver(a *Agent) *driver { return &driver{a: a} }

// Command checks the task against the adapter and builds the session's command: its input, the allowed variables, and
// the gateway's address and placeholder.
func (d *driver) Command(t gungnir.Task) (runner.Command, error) {
	if t.Gateway == nil || t.Gateway.URL == "" || t.Gateway.Placeholder == "" {
		return runner.Command{}, errors.New("claude-code: a session needs the gateway, and this task has none")
	}
	var stdin io.Reader = strings.NewReader(t.Prompt)
	if len(t.Images) > 0 {
		msg, err := firstMessage(t)
		if err != nil {
			return runner.Command{}, err
		}
		stdin = bytes.NewReader(append(msg, '\n'))
	}
	env := map[string]string{}
	for _, k := range t.EnvAllowlist {
		if slices.Contains(refused, k) {
			return runner.Command{}, fmt.Errorf("claude-code: %s is never passed to a session: it would bill per token, change who is billed or hand the session a credential", k)
		}
		if v := d.a.getenv(k); v != "" {
			env[k] = v
		}
	}
	env[addressVar], env[TokenVar] = t.Gateway.URL, t.Gateway.Placeholder
	return runner.Command{Argv: Args(t), Env: env, Stdin: stdin}, nil
}

// Observe adds the line to the session's tally and says what it meant: the change in input plus output tokens (a
// message the stream repeats counts once, at its largest figures), and whether a tool call began or ended. The session
// stops at its turn cap through --max-turns, so no line is a turn for the runner.
func (d *driver) Observe(line []byte) runner.Signal {
	var s runner.Signal
	d.live.add(line)
	u := d.live.usage()
	now := u.InTok + u.OutTok
	s.Tokens, d.total = now-d.total, now
	// Only a line that holds a tool block is read again.
	if !bytes.Contains(line, []byte(`"tool_use"`)) && !bytes.Contains(line, []byte(`"tool_result"`)) {
		return s
	}
	var e struct {
		Type    string `json:"type"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(bytes.TrimSpace(line), &e) != nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return s
	}
	for _, b := range blocks {
		switch {
		case e.Type == "assistant" && b.Type == "tool_use":
			s.ToolStart = true
		case e.Type == "user" && b.Type == "tool_result":
			s.ToolEnd = true
		}
	}
	return s
}

// Usage is what the stream's assistant messages reported, for a session that left no result event.
func (d *driver) Usage(stream []byte) gungnir.Usage { return partialUsage(stream) }

// Finish reads the stream's result event and, for a session with a contract, the output it submitted.
func (d *driver) Finish(ctx context.Context, t gungnir.Task, stream []byte, exit int, stderr string) (gungnir.Result, error) {
	used := partialUsage(stream)
	r, end, seen, err := parse(bytes.NewReader(stream))
	if err != nil {
		return gungnir.Result{}, &gungnir.SessionError{Kind: unfinished(seen, exit, stderr), Usage: used,
			Err: fmt.Errorf("claude-code: %w (exit %d; stderr: %s)", err, exit, tail(stderr))}
	}
	r.Provider = "anthropic"
	if t.Output != "" {
		// A read failure is an error, not a nil Submitted: Result has no field to say why, and Odin would repair
		// blind. The session's usage goes with it.
		if r.Submitted, err = lastSubmit(ctx, t, stream); err != nil {
			return gungnir.Result{}, &gungnir.SessionError{Kind: gungnir.FailureAgent, Usage: r.Usage, Err: fmt.Errorf("claude-code: %w", err)}
		}
		// A session stopped at its cap handed its output back if it submitted a valid one before, and is a success, as
		// in opencode; without one it is a turn limit. The result event of error_max_turns holds no text, so the last
		// thing the session said is its output, or its notes.
		if end.maxTurns && t.MaxTurns > 0 {
			r.Output = strings.TrimSpace(end.last)
			if r.Submitted != nil {
				r.Status, r.Failure, r.Summary = gungnir.StatusOK, "", clip(end.last)
			} else {
				r = failure.TurnLimit(r, t.MaxTurns)
			}
			if err := r.Validate(); err != nil {
				return gungnir.Result{}, &gungnir.SessionError{Kind: gungnir.FailureAgent, Usage: r.Usage, Err: fmt.Errorf("claude-code: %w", err)}
			}
		}
	}
	return r, nil
}
