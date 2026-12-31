package modelfacts

import "testing"

func TestTheMaker(t *testing.T) {
	deepSeek := Facts{ReasoningInEveryAnswer: true}
	claude := Facts{CacheMarks: true}
	for _, c := range []struct {
		name  string
		want  Facts
		shown bool
	}{
		// The part before the "/" is the maker, whatever the rest says.
		{"deepseek/deepseek-v4.1-flash-1017", deepSeek, true},
		{"anthropic/claude-haiku-5.5", claude, true},
		{"z-ai/glm-5.3-flash", Facts{}, true},
		{"someone/deepseek-v4-tuned", Facts{}, true},
		{"someone/claude-like-7b", Facts{}, true},
		{"deepseek-ai/DeepSeek-V4", Facts{}, true},
		// OpenRouter's "~" marks a name that moves on to newer models, not another maker.
		{"~anthropic/claude-haiku-latest", claude, true},
		{"~deepseek/deepseek-v4-flash-latest", deepSeek, true},
		// With no "/", the start of the name says it, in capitals too.
		{"deepseek-v4-pro", deepSeek, true},
		{"DeepSeek-V4", deepSeek, true},
		{"claude-haiku-5-5", claude, true},
		// No maker shows, so no fact is given.
		{"glimmer-1.5-30b", Facts{}, false},
		{"my-deepseek-v4", Facts{}, false},
		{"/models/deepseek-v4.gguf", Facts{}, false},
		{"", Facts{}, false},
	} {
		if got, shown := ByMaker(c.name); got != c.want || shown != c.shown {
			t.Errorf("ByMaker(%q) = %+v, %v; want %+v, %v", c.name, got, shown, c.want, c.shown)
		}
	}
}

func TestWhereOpenCodeAddsAnEffort(t *testing.T) {
	for _, c := range []struct{ name, openRouter, general string }{
		// The names of the proof's sessions (the proposal, "What the proofs showed").
		{"openai/gpt-5-mini", "reasoningEffort", "reasoning_effort"},
		{"google/gemini-3.1-flash-lite", "reasoning.effort", ""},
		{"anthropic/claude-haiku-5.5", "", ""},
		{"z-ai/glm-5.3-flash", "", ""},
		// The edges of the conditions in OpenCode's source.
		{"google/gemini-3-flash-preview", "reasoning.effort", ""},
		{"gpt-5.2-codex", "reasoningEffort", "reasoning_effort"},
		{"openai/gpt-5-nano", "reasoningEffort", "reasoning_effort"},
		{"openai/gpt-5.2-chat", "reasoningEffort", "reasoning_effort"},
		{"my-gpt-5", "reasoningEffort", "reasoning_effort"},
		{"openai/gpt-5-chat", "", ""},
		{"openai/gpt-5-pro", "", ""},
		{"openai/gpt-5.2-pro", "reasoningEffort", "reasoning_effort"},
		{"openai/gpt-4.1", "", ""},
		{"openai/GPT-5", "", ""},
		{"google/gemini-2.5-pro", "", ""},
		{"glimmer-1.5-30b", "", ""},
	} {
		for pkg, want := range map[string]string{OpenRouterPackage: c.openRouter, GeneralPackage: c.general} {
			if got := AddedEffort(pkg, c.name); got != want {
				t.Errorf("AddedEffort(%q, %q) = %q, want %q", pkg, c.name, got, want)
			}
		}
	}
	for _, r := range addedEfforts {
		if r.shownBy == "" {
			t.Errorf("the row of %s for %q names no recording or proof", r.pkg, r.has)
		}
	}
}
