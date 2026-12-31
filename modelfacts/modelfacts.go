// Package modelfacts holds what a program's own catalogue would know about a model, and what the pinned OpenCode does by
// itself for some model names (change model-endpoints, R11 and R12). Every endpoint is given to a program under a name of
// ours, so the program's catalogue does not answer there. Both tables go by the endpoint's own name for the model.
package modelfacts

import (
	"slices"
	"strings"
)

// Facts are what a program has to know about a model to send its earlier answers and its cache marks right.
type Facts struct {
	ReasoningInEveryAnswer bool // every earlier answer has to hold the reasoning field, an empty one too
	CacheMarks             bool // the parts to cache have to be marked with cache_control
}

// makers is the first table. maker is the part of a name before its "/", start is how a name without one starts.
// The facts come from the source of the two pinned programs. Here the maker alone decides, as the delta says (R12), also
// where a program goes by something else.
//   - DeepSeek: OpenCode 1.18.32, packages/opencode/src/provider/transform.ts, function normalizeMessages, for every name
//     that holds "deepseek". pi 1.10.0 has it in its catalogue, dist/providers/data/openrouter.json of
//     @earendil-works/pi-ai, as requiresReasoningContentOnAssistantMessages, for DeepSeek's V4 models and one of Moonshot.
//   - Claude: pi's dist/api/openai-completions.js, cacheControlFormat, for every name at OpenRouter that starts with
//     "anthropic/".
var makers = []struct {
	maker, start string
	facts        Facts
}{
	{"deepseek", "deepseek", Facts{ReasoningInEveryAnswer: true}},
	{"anthropic", "claude", Facts{CacheMarks: true}},
}

// ByMaker gives the facts of the model that the endpoint calls name. shown says whether the name shows a maker: false
// means that no fact is known, which is not the same as a maker that needs none.
func ByMaker(name string) (facts Facts, shown bool) {
	name = strings.TrimPrefix(strings.ToLower(name), "~") // OpenRouter's mark of a name that moves, such as ~anthropic/claude-haiku-latest
	maker, _, slash := strings.Cut(name, "/")
	for _, m := range makers {
		if slash && maker == m.maker || !slash && strings.HasPrefix(name, m.start) {
			return m.facts, true
		}
	}
	return Facts{}, slash && maker != ""
}

// The two packages through which OpenCode reaches an endpoint: OpenRouter's own, and the general one for every other.
const (
	OpenRouterPackage = "@openrouter/ai-sdk-provider"
	GeneralPackage    = "@ai-sdk/openai-compatible"
)

// addedEfforts is the second table: the names for which OpenCode 1.18.32 puts an effort into a request that nobody
// chose, also with its variants off. The proof showed that each row happens, for one name. Which other names it holds for
// is in OpenCode's source at that version, packages/opencode/src/provider/transform.ts, function options: it looks for
// these words anywhere in the name, and minds capitals. Read that function again when the pin moves.
var addedEfforts = []struct {
	pkg     string
	has     string   // the name holds this
	hasNot  []string // and none of these
	field   string
	shownBy string
}{
	{OpenRouterPackage, "gpt-5", notGPT5, "reasoningEffort", proof + "the package sent medium for GPT"},
	{OpenRouterPackage, "gemini-3", nil, "reasoning.effort", proof + "the package sent high for Gemini"},
	{GeneralPackage, "gpt-5", notGPT5, "reasoning_effort", proof + "the general provider sent medium for GPT"},
}

var notGPT5 = []string{"gpt-5-chat", "gpt-5-pro"}

// proof is where the yggdrasil repository says what was tried.
const proof = "docs/2-engineering/changes/2026-12-29-model-endpoints/proposal.md, " +
	"\"OpenRouter works, with its own package in OpenCode\": "

// AddedEffort gives the field of the request in which OpenCode, with the package pkg, puts an effort of its own for the
// model that the endpoint calls name. It is "" when OpenCode adds none.
func AddedEffort(pkg, name string) string {
	for _, r := range addedEfforts {
		if r.pkg == pkg && strings.Contains(name, r.has) &&
			!slices.ContainsFunc(r.hasNot, func(s string) bool { return strings.Contains(name, s) }) {
			return r.field
		}
	}
	return ""
}
