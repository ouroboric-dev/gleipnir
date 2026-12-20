package pi

import (
	"bytes"
	"encoding/json"
	"time"
)

// The two files pi reads from its agent folder, as data. The script writes them from the environment (see script), so
// the adapter builds their text here and a test compares it byte for byte.

// modelsFile is models.json: the providers pi may call, each with the models it serves (spec §3.3).
type modelsFile struct {
	Providers map[string]any `json:"providers"`
}

// orEntry changes pi's built-in openrouter provider (a built-in provider's id changes that provider, and its models stay
// pi's own). Both parts are left out when the role needs neither.
type orEntry struct {
	Compat         *orCompat                `json:"compat,omitempty"`
	ModelOverrides map[string]orModelChange `json:"modelOverrides,omitempty"`
}

// orCompat holds the routing OpenRouter is asked for: pi sends it as the provider field of each request.
type orCompat struct {
	Routing orRouting `json:"openRouterRouting"`
}

// orRouting is what privacy: strict means on OpenRouter, the same three settings as opencode's strictProvider.
type orRouting struct {
	DataCollection string `json:"data_collection"`
	ZDR            bool   `json:"zdr"`
	AllowFallbacks bool   `json:"allow_fallbacks"`
}

// orModelChange changes one model of pi's catalogue, merged field by field: its cost, in dollars per million tokens, and
// its input kinds. A models entry would instead reset the catalogue's reasoning flag and limits.
type orModelChange struct {
	Cost  *orCost  `json:"cost,omitempty"`
	Input []string `json:"input,omitempty"` // ["text","image"] when the role reads images, else left to the catalogue
}

type orCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

type providerEntry struct {
	BaseURL string       `json:"baseUrl"`
	API     string       `json:"api"`
	APIKey  string       `json:"apiKey"`
	Compat  compatEntry  `json:"compat"`
	Models  []modelEntry `json:"models"`
}

// compatEntry says how the server differs from OpenAI's: it has no developer role and no reasoning effort field, and
// it reads the output limit as max_tokens (the server decides the thinking: PI-T09 checks what llama-server accepts).
type compatEntry struct {
	SupportsDeveloperRole   bool   `json:"supportsDeveloperRole"`
	SupportsReasoningEffort bool   `json:"supportsReasoningEffort"`
	MaxTokensField          string `json:"maxTokensField"`
}

type modelEntry struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Reasoning     bool     `json:"reasoning"`
	Input         []string `json:"input"`
	ContextWindow int      `json:"contextWindow"`
	MaxTokens     int      `json:"maxTokens"`
}

// settingsFile is settings.json. Compaction is off: it runs a model call of its own that a small model does badly, and
// the adapter bounds the session by its turn and token caps instead (research §5). Retries stay on, three at most, so a
// server that is briefly down is not a failed attempt. HTTPIdleTimeoutMs is there because pi gives up on a silent model
// request after 300000 ms whatever the role's inactivity says: a role that waits longer must say so to pi too.
type settingsFile struct {
	Compaction struct {
		Enabled bool `json:"enabled"`
	} `json:"compaction"`
	Retry struct {
		Enabled    bool `json:"enabled"`
		MaxRetries int  `json:"maxRetries"`
	} `json:"retry"`
	HTTPIdleTimeoutMs int `json:"httpIdleTimeoutMs,omitempty"`
}

// modelsJSON is the models.json of the agent's model.
func (a *Agent) modelsJSON() (string, error) {
	if !a.local {
		return a.openRouterModelsJSON()
	}
	l := a.cfg.Local
	return marshal(modelsFile{Providers: map[string]any{LocalProvider: providerEntry{
		BaseURL: l.BaseURL, API: "openai-completions", APIKey: "none",
		Compat: compatEntry{MaxTokensField: "max_tokens"},
		Models: []modelEntry{{ID: a.model, Name: a.model, Reasoning: true, Input: a.inputKinds(), ContextWindow: l.Context, MaxTokens: l.Output}},
	}}})
}

// openRouterModelsJSON is the models.json of an OpenRouter model (spec §3.3). The model comes from pi's catalogue, or from
// pi's fallback for an id it does not list; the file adds the strict routing and the role's price, and nothing else, so
// the model keeps its own context window, output limit and reasoning flag. The price is a modelOverrides entry: pi merges
// it into the catalogue's cost and ignores it for an id that is not listed, where the adapter's own estimate still holds.
func (a *Agent) openRouterModelsJSON() (string, error) {
	var e orEntry
	if a.cfg.Privacy == "strict" {
		e.Compat = &orCompat{Routing: orRouting{DataCollection: "deny", ZDR: true}}
	}
	var change orModelChange
	if p := a.cfg.Price; p != nil {
		change.Cost = &orCost{Input: p.Input, Output: p.Output, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite}
	}
	if a.cfg.Images {
		change.Input = a.inputKinds()
	}
	if change.Cost != nil || change.Input != nil {
		e.ModelOverrides = map[string]orModelChange{a.model: change}
	}
	f := modelsFile{Providers: map[string]any{}}
	if e.Compat != nil || e.ModelOverrides != nil {
		f.Providers[a.provider()] = e
	}
	return marshal(f)
}

// inputKinds is what the model reads: text, and images when the role says so (spec §3.3).
func (a *Agent) inputKinds() []string {
	if a.cfg.Images {
		return []string{"text", "image"}
	}
	return []string{"text"}
}

// settingsJSON is the settings.json of every session. A role's inactivity above 0 sets pi's idle timeout to the same
// time, never below DefaultInactivity; 0 leaves pi's own default.
func settingsJSON(inactivity time.Duration) (string, error) {
	var s settingsFile
	s.Retry.Enabled, s.Retry.MaxRetries = true, 3
	if inactivity > 0 {
		s.HTTPIdleTimeoutMs = int(max(inactivity, DefaultInactivity).Milliseconds())
	}
	return marshal(s)
}

// marshal is json.Marshal without the HTML escapes: the text is a file's, not a page's.
func marshal(v any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return string(bytes.TrimSuffix(b.Bytes(), []byte("\n"))), nil
}
