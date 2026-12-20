// Package session runs one agent session in its sandbox (agent adapters spec §3): the process, the transcript, the
// silence guard, the token and turn caps and the failure kinds, which every adapter shares. An adapter is a Driver: it
// builds the command and reads its own events. Two sessions share nothing.
package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/ouroboric-dev/gleipnir/bounded"
	"github.com/ouroboric-dev/gungnir"
)

// Driver is what an adapter supplies for one session. A Driver value serves one session; an adapter makes a new one for
// each Run.
type Driver interface {
	// Command is what the sandbox runs. The runner adds nothing to Env. An error refuses the task before anything
	// starts, and is returned as it is.
	Command(t gungnir.Task) (Command, error)
	// Observe is called once for each line of the session's standard output, in order, without its newline. A line
	// longer than the stream limit, and an unfinished last line, are never observed. The slice is valid only during the
	// call: a driver that keeps the line must copy it.
	Observe(line []byte) Signal
	// Usage reads what a stream used so far; it is called on a stream that may end mid-line, and on failures.
	Usage(stream []byte) gungnir.Usage
	// Finish turns a whole stream into the result. ctx is the session's context, bounded by the task's timeout and
	// never ended by the runner, so Finish can still read from the sandbox. On failure it returns a
	// *gungnir.SessionError with its Kind and Usage; the runner returns it as it is.
	Finish(ctx context.Context, t gungnir.Task, stream []byte, exit int, stderr string) (gungnir.Result, error)
}

// Starter is the optional interface of a driver that does something in the sandbox before the session, such as asking
// the tool for its version. Run calls Start once, after the transcript is open and before the session's command, with
// the session's context.
type Starter interface {
	Start(ctx context.Context, t gungnir.Task)
}

// Command is one session's command line, environment and input.
type Command struct {
	Argv  []string
	Env   map[string]string
	Stdin io.Reader
}

// Signal is what one output line meant. The zero Signal means nothing.
type Signal struct {
	Tokens    int64 // input plus output tokens this line adds, for the token cap
	Turn      bool  // the line ends one turn of the work, for the turn cap
	ToolStart bool  // a tool call began
	ToolEnd   bool  // a tool call ended
	// TurnCap says the driver's own reading of its events puts the session at its turn cap now, for a tool whose cap
	// is not a plain count of turns.
	TurnCap bool
}

// Options are the adapter's settings for its sessions.
type Options struct {
	Name       string        // the adapter's name, the prefix of every error text
	Inactivity time.Duration // 0 turns the silence guard off
	MaxStream  int           // bytes of output kept and written; 0 means 16 MiB
}

// defaultMaxStream is MaxStream when Options leaves it at 0. A chatty session is an agent failure, not a host that runs
// out of memory (backlog B-021).
const defaultMaxStream = 16 << 20

// hooks are what a test changes in run: the clock of the guard, and a record of the stops. The zero hooks are Run's.
type hooks struct {
	after  func(time.Duration, func()) timer // nil: the real clock
	halted func(why string)                  // nil: nothing records the stops
}

// Run runs one session of d in the task's sandbox and reports how it ended and what it used.
func Run(ctx context.Context, t gungnir.Task, d Driver, o Options) (gungnir.Result, error) {
	return run(ctx, t, d, o, hooks{})
}

func run(ctx context.Context, t gungnir.Task, d Driver, o Options, h hooks) (gungnir.Result, error) {
	if t.Sandbox == nil {
		return gungnir.Result{}, gungnir.ErrNoSandbox
	}
	if t.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.Timeout)
		defer cancel()
	}
	// The command first: a task the driver refuses leaves no transcript.
	cmd, err := d.Command(t)
	if err != nil {
		return gungnir.Result{}, err
	}
	maxStream := o.MaxStream
	if maxStream <= 0 {
		maxStream = defaultMaxStream
	}
	transcript, closeT, err := openTranscript(t)
	if err != nil {
		return gungnir.Result{}, err
	}
	defer closeT()
	if s, ok := d.(Starter); ok {
		s.Start(ctx, t)
	}
	// The session's own context, which the runner ends at a cap or a silence; ctx stays live for what is read
	// afterwards.
	live, cancelLive := context.WithCancel(ctx)
	defer cancelLive()
	halt := func(why string) {
		if h.halted != nil {
			h.halted(why)
		}
		cancelLive()
	}
	out, errOut := bounded.NewBuffer(maxStream), bounded.NewBuffer(maxStream)
	tw := bounded.NewWriter(transcript, int64(maxStream))
	var g *guard
	if h.after != nil {
		g = newGuardWith(o.Inactivity, func() { halt("idle") }, h.after)
	} else {
		g = newGuard(o.Inactivity, func() { halt("idle") })
	}
	defer g.Stop()
	// The session's tokens are added up and its turns counted as it prints them. The first line that takes the tokens
	// over their limit, or the session past its turn cap, ends the session, as a timeout does: its context is
	// cancelled and the sandbox kills the command.
	var tokens int64
	turns := 0
	var over, capped atomic.Bool
	watch := bounded.NewLineWriter(func(line []byte) {
		s := d.Observe(line)
		tokens += s.Tokens
		if t.MaxTokens > 0 && tokens > int64(t.MaxTokens) && !over.Swap(true) {
			halt("token cap")
		}
		if s.Turn {
			turns++
		}
		if (s.TurnCap || t.MaxTurns > 0 && turns > t.MaxTurns) && !capped.Swap(true) {
			halt("turn cap")
		}
		if s.ToolStart {
			g.ToolStart()
		}
		if s.ToolEnd {
			g.ToolEnd()
		}
	}, maxStream)
	res, err := t.Sandbox.Run(live, gungnir.Cmd{Argv: cmd.Argv, Env: cmd.Env, Stdin: cmd.Stdin,
		Stdout: io.MultiWriter(out, tw, watch, pulse{g}), Stderr: errOut})
	g.Stop()
	// What the session used before it ended was spent, whatever way it ended (backlog B-020).
	stream := out.Bytes()
	used := d.Usage(stream)
	fail := func(kind gungnir.FailureKind, err error) (gungnir.Result, error) {
		return gungnir.Result{}, &gungnir.SessionError{Kind: kind, Usage: used, Err: err}
	}
	if over.Load() {
		return fail(gungnir.FailureTokenLimit, fmt.Errorf("%s: the session used %d tokens (input plus output, not cache reads), over its limit of %d",
			o.Name, used.InTok+used.OutTok, t.MaxTokens))
	}
	if g.Idle() && ctx.Err() == nil {
		return fail(gungnir.FailureAgent, fmt.Errorf("%s: no output for %v: the session was ended as stalled", o.Name, o.Inactivity))
	}
	// A command the runner ended at the turn cap is read as one that ended by itself there. Any other failure, and a
	// session the timeout or the operator ended too, stays what it is.
	if capped.Load() && ctx.Err() == nil && errors.Is(err, context.Canceled) {
		res, err = gungnir.ExecResult{}, nil
	}
	if err != nil {
		// A session the timeout or the operator ended is the agent's; any other failure to run the command is the
		// sandbox's (spec §12).
		kind := gungnir.FailureInfra
		if ctx.Err() != nil {
			kind = gungnir.FailureAgent
		}
		return fail(kind, fmt.Errorf("%s: %w", o.Name, err))
	}
	if out.Truncated() || tw.Truncated() {
		return fail(gungnir.FailureAgent, fmt.Errorf("%s: the session wrote more than %d MiB of output", o.Name, maxStream>>20))
	}
	r, err := d.Finish(ctx, t, stream, res.ExitCode, string(errOut.Bytes()))
	if err != nil {
		return gungnir.Result{}, err
	}
	r.TranscriptPath = transcriptPath(t)
	return r, nil
}

// pulse tells the guard of every write to standard output, and discards the bytes.
type pulse struct{ g *guard }

func (p pulse) Write(b []byte) (int, error) {
	p.g.Line()
	return len(b), nil
}

// transcriptPath is where a session's transcript goes: <TranscriptDir>/<node>-<attempt>.jsonl, or "" for none.
func transcriptPath(t gungnir.Task) string {
	if t.TranscriptDir == "" {
		return ""
	}
	return filepath.Join(t.TranscriptDir, fmt.Sprintf("%s-%d.jsonl", t.Node, t.Attempt))
}

func openTranscript(t gungnir.Task) (io.Writer, func(), error) {
	p := transcriptPath(t)
	if p == "" {
		return io.Discard, func() {}, nil
	}
	// The folder is the run's and only its owner's: a transcript holds all the session said and read.
	if err := os.MkdirAll(t.TranscriptDir, 0o750); err != nil {
		return nil, nil, err
	}
	f, err := os.Create(filepath.Clean(p))
	if err != nil {
		return nil, nil, err
	}
	// A transcript is kept as far as it could be written, as each write is (bounded.Writer): a failed close fails no
	// session.
	return f, func() { _ = f.Close() }, nil
}
