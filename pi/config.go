package pi

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/ouroboric-dev/gleipnir/modelfacts"
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/schema"
)

// The two files pi reads from its agent folder, as data. The script writes them from the environment (see script), so
// the adapter builds their text here and a test compares it byte for byte.

// modelsFile is models.json: one provider with one model (spec §3.3). pi's own catalogue knows nothing under a provider
// name of ours, so every fact of the model stands here. No price does: the gateway counts the money.
type modelsFile struct {
	Providers map[string]providerEntry `json:"providers"`
}

type providerEntry struct {
	BaseURL string       `json:"baseUrl"`
	API     string       `json:"api"`
	APIKey  string       `json:"apiKey"`
	Compat  compatEntry  `json:"compat"`
	Models  []modelEntry `json:"models"`
}

// compatEntry says what the server takes. pi 1.10.0 guesses each field that is missing (detectCompat in
// dist/api/openai-completions.js of @earendil-works/pi-ai). The first six are the ones that matter here, so they are
// written out for every place.
type compatEntry struct {
	SupportsDeveloperRole      bool   `json:"supportsDeveloperRole"`
	SupportsStore              bool   `json:"supportsStore"`
	MaxTokensField             string `json:"maxTokensField"`
	ThinkingFormat             string `json:"thinkingFormat"`
	SupportsReasoningEffort    bool   `json:"supportsReasoningEffort"`
	SendSessionAffinityHeaders bool   `json:"sendSessionAffinityHeaders"`

	SessionAffinityFormat  string     `json:"sessionAffinityFormat,omitempty"`
	ReasoningInEveryAnswer bool       `json:"requiresReasoningContentOnAssistantMessages,omitempty"`
	CacheControlFormat     string     `json:"cacheControlFormat,omitempty"`
	Routing                *orRouting `json:"openRouterRouting,omitempty"`
}

// orRouting is the routing that OpenRouter is asked for: pi sends it as the provider field of each request. It is what
// privacy: strict means there, the same three settings as opencode's strictProvider.
type orRouting struct {
	DataCollection string `json:"data_collection"`
	ZDR            bool   `json:"zdr"`
	AllowFallbacks bool   `json:"allow_fallbacks"`
}

type modelEntry struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Reasoning     bool     `json:"reasoning"`
	Input         []string `json:"input"`
	ContextWindow int      `json:"contextWindow"`
	MaxTokens     int      `json:"maxTokens"`
	// ThinkingLevelMap gives the word that pi sends for one of its levels.
	ThinkingLevelMap map[string]string `json:"thinkingLevelMap,omitempty"`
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

// compat is what the server of the place takes, with the facts that the maker's name gives.
func (a *Agent) compat() compatEntry {
	facts, _ := modelfacts.ByMaker(a.place.Model)
	// pi sends the effort as reasoning_effort in the format openai, and as reasoning.effort in the format openrouter.
	// The second sends none for the level off, so a place with no effort has the first, with no effort supported.
	c := compatEntry{MaxTokensField: "max_tokens", ThinkingFormat: "openai", SupportsReasoningEffort: a.place.Effort != "",
		ReasoningInEveryAnswer: facts.ReasoningInEveryAnswer}
	if facts.CacheMarks {
		c.CacheControlFormat = "anthropic"
	}
	if a.place.Kind == schema.EndpointOpenRouter {
		c.SendSessionAffinityHeaders, c.SessionAffinityFormat = true, "openrouter" // keeps a session at one provider, and so its cache
		if a.place.Effort != "" {
			c.ThinkingFormat = "openrouter"
		}
		if a.cfg.Privacy == "strict" {
			c.Routing = &orRouting{DataCollection: "deny", ZDR: true}
		}
	}
	return c
}

// modelsJSON is the models.json of a session, which reaches its endpoint through g.
func (a *Agent) modelsJSON(g gungnir.SessionGateway) (string, error) {
	input := []string{"text"}
	if a.place.Images {
		input = append(input, "image")
	}
	m := modelEntry{ID: a.place.Model, Name: a.place.Model, Reasoning: true, Input: input, ContextWindow: a.place.Context, MaxTokens: a.place.Output}
	if a.place.Effort == "off" {
		m.ThinkingLevelMap = map[string]string{"off": "none"} // else the format openai sends nothing
	}
	return marshal(modelsFile{Providers: map[string]providerEntry{provider: {
		BaseURL: g.URL, API: "openai-completions", APIKey: g.Placeholder, Compat: a.compat(), Models: []modelEntry{m},
	}}})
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
