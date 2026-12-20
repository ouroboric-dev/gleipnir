package pi

import (
	"bytes"
	"encoding/json"
)

// The two files pi reads from its agent folder, as data. The script writes them from the environment (see script), so
// the adapter builds their text here and a test compares it byte for byte.

// modelsFile is models.json: the providers pi may call, each with the models it serves (spec §3.3).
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
// server that is briefly down is not a failed attempt.
type settingsFile struct {
	Compaction struct {
		Enabled bool `json:"enabled"`
	} `json:"compaction"`
	Retry struct {
		Enabled    bool `json:"enabled"`
		MaxRetries int  `json:"maxRetries"`
	} `json:"retry"`
}

// modelsJSON is the models.json of the agent's model.
func (a *Agent) modelsJSON() (string, error) {
	l := a.cfg.Local
	return marshal(modelsFile{Providers: map[string]providerEntry{LocalProvider: {
		BaseURL: l.BaseURL, API: "openai-completions", APIKey: "none",
		Compat: compatEntry{MaxTokensField: "max_tokens"},
		Models: []modelEntry{{ID: a.model, Name: a.model, Reasoning: true, Input: []string{"text"}, ContextWindow: l.Context, MaxTokens: l.Output}},
	}}})
}

// settingsJSON is the settings.json of every session.
func settingsJSON() (string, error) {
	var s settingsFile
	s.Retry.Enabled, s.Retry.MaxRetries = true, 3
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
