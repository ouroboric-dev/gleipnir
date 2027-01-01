// Package pi is the adapter for the pi coding agent (pi.dev, @earendil-works/pi-coding-agent) in its JSON mode: a peer of
// opencode and claude-code (pi adapter spec, docs/2-engineering/specs/2026-12-20-pi-adapter.md). It runs only in a
// sandbox. Everything pi reads is made for the session: the script that starts it writes its two configuration files
// from the environment and points pi at them, and pi is started with its project files, extensions, skills, prompt
// templates and MCP servers switched off, so a hostile repository finds nothing of its own to load.
//
// It has one path for every endpoint: the session reaches its gateway, which holds the credential.
package pi

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	runner "github.com/ouroboric-dev/gleipnir/session" // as runner: the tests of this package have a session of their own
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// provider is the one name under which pi knows every endpoint. pi guesses what a server wants from the provider's name
// and address, so this is a name that it does not know, and never the endpoint's.
const provider = "endpoint"

// DefaultInactivity is the time without an event after which a session is ended, when Config.Inactivity is unset.
const DefaultInactivity = 5 * time.Minute

// maxStream is the most bytes of a session's output the adapter keeps in memory and writes to the transcript. A
// variable so a test can lower it.
var maxStream = 32 << 20

// Config is what the adapter needs beside the place.
type Config struct {
	Privacy string              // "standard" or "strict"
	Getenv  func(string) string // the host's environment; os.Getenv by default
	// Inactivity is how long a session may print no event before the adapter ends it. Nil means DefaultInactivity; a
	// pointer to 0 turns the guard off; a negative time is an error.
	Inactivity *time.Duration
}

// Agent is the pi adapter for one place.
type Agent struct {
	cfg   Config
	place agent.Place
}

var (
	_ gungnir.Agent       = (*Agent)(nil)
	_ gungnir.Submitter   = (*Agent)(nil)
	_ gungnir.ImageReader = (*Agent)(nil)
)

// New returns the adapter for one place.
func New(place agent.Place, cfg Config) (*Agent, error) {
	if cfg.Inactivity != nil && *cfg.Inactivity < 0 {
		return nil, fmt.Errorf("pi: inactivity %v is negative; use 0 to turn the guard off", *cfg.Inactivity)
	}
	if !slices.Contains([]string{"", "standard", "strict"}, cfg.Privacy) {
		return nil, fmt.Errorf("pi: privacy %q is neither standard nor strict", cfg.Privacy)
	}
	if place.Kind != schema.EndpointOpenRouter && place.Kind != agent.OwnEndpoint {
		return nil, fmt.Errorf("pi: an endpoint of the kind %q can't serve it", place.Kind)
	}
	return &Agent{cfg: cfg, place: place}, nil
}

// Name is "pi".
func (a *Agent) Name() string { return "pi" }

// Submits says that the adapter hands a session's typed output back through ygg-submit (gungnir.Submitter).
func (a *Agent) Submits() bool { return true }

// ReadsImages says whether the model reads images at the place (gungnir.ImageReader).
func (a *Agent) ReadsImages() bool { return a.place.Images }

// ref is the model as pi knows it.
func (a *Agent) ref() string { return provider + "/" + a.place.Model }

func (a *Agent) getenv(k string) string {
	if a.cfg.Getenv != nil {
		return a.cfg.Getenv(k)
	}
	return os.Getenv(k)
}

// inactivity is the time without output that ends a session; 0 means no guard.
func (a *Agent) inactivity() time.Duration {
	if a.cfg.Inactivity == nil {
		return DefaultInactivity
	}
	return *a.cfg.Inactivity
}

// Run runs one session in the task's sandbox, on the shared session runner, and reports how it ended and what it used.
// Each session has a driver of its own.
func (a *Agent) Run(ctx context.Context, t gungnir.Task) (gungnir.Result, error) {
	return runner.Run(ctx, t, newDriver(a, t), runner.Options{Name: "pi", Inactivity: a.inactivity(), MaxStream: maxStream})
}
