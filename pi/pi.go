// Package pi is the adapter for the pi coding agent (pi.dev, @earendil-works/pi-coding-agent) in its JSON mode: a peer of
// opencode and claude-code (pi adapter spec, docs/2-engineering/specs/2026-12-20-pi-adapter.md). It runs only in a
// sandbox. Everything pi reads is made for the session: the script that starts it writes its two configuration files
// from the environment and points pi at them, and pi is started with its project files, extensions, skills, prompt
// templates and MCP servers switched off, so a hostile repository finds nothing of its own to load.
//
// This package serves a local model (local/<name>) and an OpenRouter model (openrouter/<id>); read-only roles and images
// are the next task of the plan and are refused by name until they arrive.
package pi

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	runner "github.com/ouroboric-dev/gleipnir/session" // as runner: the tests of this package have a session of their own
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/schema"
)

// KeyVar is the one credential the adapter passes, for an OpenRouter model: a dedicated key with a hard credit limit.
const KeyVar = "OPENROUTER_API_KEY"

// LocalProvider is the provider name of a local model, in models.json, in pi's --model and in Result.Provider.
const LocalProvider = "local"

// DefaultInactivity is the time without an event after which a session is ended, when Config.Inactivity is unset.
const DefaultInactivity = 5 * time.Minute

// maxStream is the most bytes of a session's output the adapter keeps in memory and writes to the transcript. A
// variable so a test can lower it.
var maxStream = 32 << 20

// Price is a model's price in dollars per million tokens.
type Price struct{ Input, Output, CacheRead, CacheWrite float64 }

// Local is the model server a local model (local/<name>) is served by, and the model's limits.
type Local struct {
	BaseURL         string // http://<name>:<port>/v1, on the model network
	Context, Output int    // the model's context size and the most output tokens a request asks for
}

// Config holds what one role's adapter needs.
type Config struct {
	Privacy string // "standard" or "strict"; a local model meets both as it is
	// Reasoning is the reasoning effort of an OpenRouter model: low, medium, high or off. A local model sets none: the
	// model list and the server decide.
	Reasoning string
	// Images says the role's model reads images (roles.<role>.images in factory.yaml).
	Images bool
	Price  *Price              // required for a local model: its own cost figure is zero and the caps count dollars
	Local  *Local              // required for a local model
	Getenv func(string) string // the host's environment; os.Getenv by default
	// Inactivity is how long a session may print no event before the adapter ends it. Nil means DefaultInactivity; a
	// pointer to 0 turns the guard off; a negative time is an error.
	Inactivity *time.Duration
}

// ReasoningValues are the values of Config.Reasoning, besides unset.
var ReasoningValues = []string{"low", "medium", "high", "off"}

// CheckReasoning refuses a Config.Reasoning that is neither unset nor one of ReasoningValues.
func CheckReasoning(v string) error {
	if v == "" || slices.Contains(ReasoningValues, v) {
		return nil
	}
	return fmt.Errorf("pi: reasoning %q is not one of low, medium, high or off", v)
}

// Agent is the pi adapter for one role's model.
type Agent struct {
	cfg   Config
	model string // the id on OpenRouter without the openrouter/ prefix, or the local model's name
	local bool   // a local model: model is a name on the model server
}

var (
	_ gungnir.Agent       = (*Agent)(nil)
	_ gungnir.Submitter   = (*Agent)(nil)
	_ gungnir.ImageReader = (*Agent)(nil)
)

// New returns the adapter for model: local/<name>, or openrouter/<id>.
func New(model string, cfg Config) (*Agent, error) {
	if cfg.Inactivity != nil && *cfg.Inactivity < 0 {
		return nil, fmt.Errorf("pi: inactivity %v is negative; use 0 to turn the guard off", *cfg.Inactivity)
	}
	if name, ok := schema.LocalModel(model); ok {
		return newLocal(name, cfg)
	}
	if strings.HasPrefix(model, "local/") {
		return nil, fmt.Errorf("pi: model %q is not local/<name> with a name of 1 to 64 characters from a-z, 0-9, '.', '_' and '-', starting with a letter or digit", model)
	}
	if id, ok := strings.CutPrefix(model, "openrouter/"); !ok || id == "" {
		return nil, fmt.Errorf("pi: model %q must be openrouter/<id> or local/<name>", model)
	}
	if err := checkPrivacy(cfg.Privacy); err != nil {
		return nil, err
	}
	if err := CheckReasoning(cfg.Reasoning); err != nil {
		return nil, err
	}
	if err := checkPrice(model, cfg.Price, false); err != nil {
		return nil, err
	}
	if cfg.Images {
		return nil, fmt.Errorf("pi: images are not yet supported")
	}
	return &Agent{cfg: cfg, model: strings.TrimPrefix(model, "openrouter/")}, nil
}

// newLocal checks a local model's configuration: the server and its limits, and a price, because the model's own cost
// figure is zero and the caps count dollars.
func newLocal(name string, cfg Config) (*Agent, error) {
	switch {
	case cfg.Local == nil || cfg.Local.BaseURL == "":
		return nil, fmt.Errorf("pi: model local/%s needs the model server's base URL", name)
	case cfg.Local.Context <= 0 || cfg.Local.Output <= 0:
		return nil, fmt.Errorf("pi: model local/%s needs a context size and an output limit", name)
	case cfg.Price == nil || cfg.Price.Input <= 0 || cfg.Price.Output <= 0:
		return nil, fmt.Errorf("pi: model local/%s needs a price above 0 for input and output, so the caps can count dollars", name)
	}
	if err := checkPrice("local/"+name, cfg.Price, true); err != nil {
		return nil, err
	}
	// A local model sends nothing outside the machine, so it meets privacy: strict with the same configuration.
	if err := checkPrivacy(cfg.Privacy); err != nil {
		return nil, err
	}
	if cfg.Reasoning != "" {
		return nil, fmt.Errorf("pi: a local model sets no reasoning effort: the model list sets it")
	}
	if cfg.Images {
		return nil, fmt.Errorf("pi: images are not yet supported")
	}
	return &Agent{cfg: cfg, model: name, local: true}, nil
}

func checkPrivacy(p string) error {
	switch p {
	case "", "standard", "strict":
		return nil
	}
	return fmt.Errorf("pi: privacy %q is neither standard nor strict", p)
}

// checkPrice refuses a price with a field that is NaN, infinite or negative: such a figure makes a session's cost NaN or
// infinite, and gungnir then refuses every session of the role. A local model's input and output must also be above 0
// (the caller checks that a local price exists and says so).
func checkPrice(model string, p *Price, local bool) error {
	if p == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		v    float64
		pos  bool
	}{{"input", p.Input, local}, {"output", p.Output, local}, {"cache read", p.CacheRead, false}, {"cache write", p.CacheWrite, false}} {
		if math.IsNaN(f.v) || math.IsInf(f.v, 0) || f.v < 0 || (f.pos && f.v == 0) {
			want := "finite and not negative"
			if f.pos {
				want = "finite and above 0"
			}
			return fmt.Errorf("pi: model %s: the %s price is %v, want a number that is %s", model, f.name, f.v, want)
		}
	}
	return nil
}

// Name is "pi".
func (a *Agent) Name() string { return "pi" }

// Submits says that the adapter hands a session's typed output back through ygg-submit (gungnir.Submitter).
func (a *Agent) Submits() bool { return true }

// ReadsImages says whether the role's model reads images: the role's images setting (gungnir.ImageReader).
func (a *Agent) ReadsImages() bool { return a.cfg.Images }

// provider is the provider part of the model reference pi is given and of Result.Provider.
func (a *Agent) provider() string {
	if a.local {
		return LocalProvider
	}
	return "openrouter"
}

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
