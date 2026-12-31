// Package opencode is the adapter for opencode run with JSON events (spec §5). It has one path for every endpoint:
// the session reaches its gateway, which holds the credential. It runs only in a sandbox. Its configuration goes in
// through the environment, and the repository's own opencode configuration, plugins and skills are switched off,
// because a plugin in a hostile repository ran on startup in the sandbox spike's check.
package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/ouroboric-dev/gleipnir/modelfacts"
	runner "github.com/ouroboric-dev/gleipnir/session" // as runner: the tests of this package have a session of their own
	"github.com/ouroboric-dev/gleipnir/submit"
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
)

// provider is the one name under which opencode knows every endpoint. opencode adds fields to a request by the name of
// the provider, so this is a name that it does not know, and never the endpoint's.
const provider = "endpoint"

// maxStream is the most bytes of a session's output the adapter keeps in memory, and the most it
// writes to the transcript. A chatty session is an agent failure, not a host that runs out of memory
// (backlog B-021). A variable so a test can lower it.
var maxStream = 32 << 20

// Config is what the adapter needs beside the place.
type Config struct {
	Privacy string              // "standard" or "strict"
	Getenv  func(string) string // the host's environment; os.Getenv by default

	// Inactivity is how long a session may print no event before the adapter ends it (UI-D11). Nil means
	// DefaultInactivity; a pointer to 0 turns the guard off; a negative time is an error.
	Inactivity *time.Duration
}

// DefaultInactivity is the time without an event after which a session is ended, when Config.Inactivity is unset.
const DefaultInactivity = 5 * time.Minute

// inactivity is the time without output that ends a session; 0 means no guard.
func (a *Agent) inactivity() time.Duration {
	if a.cfg.Inactivity == nil {
		return DefaultInactivity
	}
	return *a.cfg.Inactivity
}

// Agent is the opencode adapter for one place.
type Agent struct {
	cfg   Config
	place agent.Place
	pkg   string // the package through which opencode reaches the place
}

var _ gungnir.Agent = (*Agent)(nil)

// strictProvider is what privacy: strict means on OpenRouter (sandbox spike C, decided 2026-10-14):
// providers that keep no data and don't train, and no fallback to another one.
var strictProvider = map[string]any{"data_collection": "deny", "zdr": true, "allow_fallbacks": false}

// New returns the adapter for one place.
func New(place agent.Place, cfg Config) (*Agent, error) {
	if cfg.Inactivity != nil && *cfg.Inactivity < 0 {
		return nil, fmt.Errorf("opencode: inactivity %v is negative; use 0 to turn the guard off", *cfg.Inactivity)
	}
	if !slices.Contains([]string{"", "standard", "strict"}, cfg.Privacy) {
		return nil, fmt.Errorf("opencode: privacy %q is neither standard nor strict", cfg.Privacy)
	}
	a := &Agent{cfg: cfg, place: place}
	switch place.Kind {
	case schema.EndpointOpenRouter:
		a.pkg = modelfacts.OpenRouterPackage
	case agent.OwnEndpoint:
		a.pkg = modelfacts.GeneralPackage
	default:
		return nil, fmt.Errorf("opencode: an endpoint of the kind %q can't serve it", place.Kind)
	}
	// The effort is "" only at a place whose entry lists none.
	if place.Effort == "" && modelfacts.AddedEffort(a.pkg, place.Model) != "" {
		return nil, fmt.Errorf("opencode: it would choose a reasoning effort for %s by itself: list the efforts that the model takes in its entry, such as efforts: [low, medium, high]", place.Model)
	}
	return a, nil
}

func (a *Agent) Name() string { return "opencode" }

// Submits says that the adapter hands a session's typed output back through ygg-submit (gungnir.Submitter).
func (a *Agent) Submits() bool { return true }

var _ gungnir.Submitter = (*Agent)(nil)

// ReadsImages says whether the model reads images at the place (gungnir.ImageReader).
func (a *Agent) ReadsImages() bool { return a.place.Images }

var _ gungnir.ImageReader = (*Agent)(nil)

func (a *Agent) getenv(k string) string {
	if a.cfg.Getenv != nil {
		return a.cfg.Getenv(k)
	}
	return os.Getenv(k)
}

// options are what every request of the session's model holds beside the messages: one word of effort, or none, in
// the spelling of the endpoint, and the strict settings, which are OpenRouter's own.
func (a *Agent) options() map[string]any {
	o := map[string]any{}
	word := a.place.Effort
	if word == "off" {
		word = "none"
	}
	openRouter := a.pkg == modelfacts.OpenRouterPackage
	switch {
	case word == "":
	case openRouter:
		o["reasoning"] = map[string]any{"effort": word}
		// For some models opencode sends a second effort in this field, unless it is set.
		if modelfacts.AddedEffort(a.pkg, a.place.Model) == "reasoningEffort" {
			o["reasoningEffort"] = word
		}
	default:
		o["reasoningEffort"] = word // the package sends it as reasoning_effort
	}
	if openRouter && a.cfg.Privacy == "strict" {
		o["provider"] = strictProvider
	}
	return o
}

// variantsOff turns off, by its name, each variant that opencode 1.18.32 makes for a model: an effort that nobody
// chose. The names are those of packages/opencode/src/provider/transform.ts, function variants.
func variantsOff() map[string]any {
	off := map[string]any{}
	for _, name := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "thinking"} {
		off[name] = map[string]any{"disabled": true}
	}
	return off
}

// ConfigJSON is the configuration of a session, which reaches opencode as OPENCODE_CONFIG_CONTENT. It names the
// session's gateway with its placeholder, and one model with the facts of its place, since opencode's own catalogue
// knows nothing under a provider name of ours. small_model, for opencode's small requests, is the same model: another
// one would have none of the strict settings (spike C), and the gateway passes no other.
func (a *Agent) ConfigJSON(t gungnir.Task) (string, error) {
	if t.Gateway == nil || t.Gateway.URL == "" || t.Gateway.Placeholder == "" {
		return "", errors.New("opencode: the task has no gateway: a session reaches its endpoint through one, and gets no key")
	}
	model := map[string]any{
		"tool_call": true, "reasoning": true,
		"limit":   map[string]any{"context": a.place.Context, "output": a.place.Output},
		"options": a.options(), "variants": variantsOff(),
	}
	if a.place.Images {
		// opencode attaches a file to a model that declares attachments, and sends an image to one that lists image
		// among its inputs.
		model["attachment"] = true
		model["modalities"] = map[string]any{"input": []string{"text", "image"}, "output": []string{"text"}}
	}
	agents := map[string]any{"title": map[string]any{"disable": true}} // no request for a title
	if t.MaxTurns > 0 {
		agents["build"] = map[string]any{"steps": t.MaxTurns} // bounds nothing by itself, see turnCap
	}
	c := map[string]any{
		"$schema": "https://opencode.ai/config.json", "autoupdate": false, "share": "disabled",
		"provider": map[string]any{provider: map[string]any{
			"npm": a.pkg,
			// By itself opencode waits 300000 ms for the first byte and between two pieces of an answer, and then sends the
			// request again, so a slow server would do its work twice. The adapter's guard alone ends a silent session
			// (Config.Inactivity). opencode takes both options out before it makes the client: no request has them.
			"options": map[string]any{"baseURL": t.Gateway.URL, "apiKey": t.Gateway.Placeholder, "headerTimeout": false, "chunkTimeout": false},
			"models":  map[string]any{a.place.Model: model},
		}},
		"small_model": a.ref(), "agent": agents,
	}
	if t.Output != "" {
		// The one MCP server of the session: ygg-submit by its command, with no arguments, and the contract in its
		// environment. Project configuration is switched off (OPENCODE_DISABLE_PROJECT_CONFIG), so no other server
		// can be named. MCP tools are allowed by opencode's default, so a read-only role needs no permission key.
		c["mcp"] = map[string]any{submit.Server: map[string]any{"type": "local", "command": []string{submit.Command},
			"environment": map[string]string{submit.ContractVar: t.Output}}}
	}
	if t.ReadOnly {
		c["permission"] = map[string]any{"edit": "deny", "bash": "deny", "webfetch": "deny", "external_directory": "deny", "task": "deny", "question": "deny"}
	} else if t.MaxTurns > 0 || t.MaxTokens > 0 {
		// A subagent is a session of its own, of which opencode run prints neither the steps nor the tokens: no limit
		// of this adapter would see it, and steps does not bound it either (137 requests in 12 seconds at steps: 2
		// against a stand-in model, backlog B-228).
		c["permission"] = map[string]any{"task": "deny"}
	}
	b, err := json.Marshal(c)
	return string(b), err
}

// ref is the model as opencode knows it.
func (a *Agent) ref() string { return provider + "/" + a.place.Model }

// args is the command line of a session, apart from its prompt, which goes on stdin.
func (a *Agent) args(t gungnir.Task) []string {
	// opencode prints reasoning events only with --thinking: the model's thinking then lands in the transcript.
	args := []string{"opencode", "run", "--format", "json", "-m", a.ref(), "--thinking"}
	if !t.ReadOnly {
		args = append(args, "--auto")
	}
	// One --file for each image, in order: they reach the model in the session's first message.
	for _, p := range t.Images {
		args = append(args, "--file", p)
	}
	return args
}

// Run runs one session in the task's sandbox, on the shared session runner, and reports how it ended and what it used.
// Each session has a driver of its own.
func (a *Agent) Run(ctx context.Context, t gungnir.Task) (gungnir.Result, error) {
	return runner.Run(ctx, t, newDriver(a, t), runner.Options{Name: "opencode", Inactivity: a.inactivity(), MaxStream: maxStream})
}
