//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

const goodChat = `{"model":"maker/model-7b","max_tokens":10,"stream":true,"stream_options":{"include_usage":true},"stop":["a","b"],"tool_choice":"auto",
"tools":[{"type":"function","function":{"name":"t","description":"d","parameters":{"type":"object","required":["a"]},"strict":false}}],
"messages":[{"role":"system","content":"s"},
{"role":"user","content":[{"type":"text","text":"see https://example.invalid/","cache_control":{"type":"ephemeral"}},{"type":"image_url","image_url":{"url":"data:image/png;base64,eA=="}}]},
{"role":"assistant","content":null,"reasoning_content":"r","tool_calls":[{"id":"i","type":"function","function":{"name":"t","arguments":"{\"model\":\"x\",\"a\":1,\"a\":2}"}}],
"reasoning_details":[{"type":"reasoning.text","format":"f","index":0,"text":"r","signature":"s"},{"type":"reasoning.encrypted","data":"https://d","id":"x"},{"type":"reasoning.summary","summary":"s"}]},
{"role":"tool","tool_call_id":"i","name":"t","content":"r"}]}`

const strictSettings = `{"data_collection":"deny","zdr":true,"allow_fallbacks":false}`

func chatCheck(t *testing.T, l *Lists, strict bool, b []byte) *Refusal {
	t.Helper()
	return l.CheckChat(context.Background(), strict, chatModel, b)
}

func loaded(t *testing.T, file object) *Lists {
	t.Helper()
	l, err := Load(body(t, file))
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	return l
}

func TestAnOpenAIBodyIsRefused(t *testing.T) {
	for _, kind := range []string{kindOwn, kindOpenRouter} {
		l := loaded(t, chatLists("opencode", kind))
		for what, change := range map[string]func(m object){
			"as it is":         func(object) {},
			"an empty content": func(m object) { in(m, "messages", 1)["content"] = []any{} },
			"one effort":       func(m object) { m["reasoning_effort"] = "high" },
			"free data of any shape": func(m object) {
				in(m, "tools", 0, "function")["parameters"] = decode(t, `{"model":"x","plugins":[],"type":"web_search","url":"https://x"}`)
			},
			"text that names a way": func(m object) { in(m, "messages", 0)["content"] = `{"plugins":[],"url":"https://x"}` },
		} {
			m := decode(t, goodChat)
			change(m)
			if r := chatCheck(t, l, false, body(t, m)); r != nil {
				t.Errorf("%s, %s: %v", kind, what, r)
			}
		}
		if r := chatCheck(t, l, false, []byte(goodChat)); r != nil { // with a key twice in the text of the arguments
			t.Errorf("%s: %v", kind, r)
		}
		call := []any{"messages", 2, "tool_calls", 0}
		for _, tc := range []struct {
			what   string
			change func(m object)
			name   string
		}{
			{"another model", func(m object) { m["model"] = "maker/other" }, "maker/other"},
			{"a suffix that begin did not give", func(m object) { m["model"] = chatModel + ":nitro" }, ":nitro"},
			{"the model in capitals", func(m object) { m["model"] = "Maker/Model-7B" }, "Maker"},
			{"an unknown field", func(m object) { m["logit_bias"] = object{} }, "logit_bias"},
			{"an unknown field in a message", func(m object) { in(m, "messages", 0)["novel"] = 1 }, "messages[].novel"},
			{"an unknown field in a call", func(m object) { in(m, call...)["novel"] = 1 }, "tool_calls[]<function>.novel"},
			{"an unknown field in reasoning", func(m object) { in(m, "messages", 2, "reasoning_details", 0)["novel"] = 1 }, "<reasoning.text>.novel"},
			{"an unknown type of reasoning", func(m object) { in(m, "messages", 2, "reasoning_details", 0)["type"] = "reasoning.novel" }, "reasoning.novel"},
			{"reasoning with no type", func(m object) { delete(in(m, "messages", 2, "reasoning_details", 0), "type") }, "no type"},
			{"a call with no type", func(m object) { delete(in(m, call...), "type") }, "no type"},
			{"an unknown type of a content", func(m object) { in(m, "messages", 1, "content", 0)["type"] = "refusal" }, "refusal"},
			{"a role that is not on the lists", func(m object) { in(m, "messages", 0)["role"] = "developer" }, "developer"},
			{"a role in capitals", func(m object) { in(m, "messages", 0)["role"] = "User" }, "User"},
			{"a role that is no string", func(m object) { in(m, "messages", 0)["role"] = 1 }, "role"},
			{"a stream that is no boolean", func(m object) { m["stream"] = 1 }, "stream"},
			{"a content that is a number", func(m object) { in(m, "messages", 0)["content"] = 5 }, "messages[].content"},
			{"a content of strings", func(m object) { in(m, "messages", 0)["content"] = []any{"x"} }, "messages[].content"},
			{"messages that are null", func(m object) { m["messages"] = nil }, "messages"},
			{"a list of strings with a number", func(m object) { m["stop"] = []any{"a", 5} }, "stop"},
			{"a list of strings with an object", func(m object) { m["stop"] = []any{object{}} }, "stop[]"},
			{"a string for a list of strings", func(m object) { m["stop"] = "a" }, "stop"},
			{"a list of strings where none was recorded", func(m object) { m["tool_choice"] = []any{"auto"} }, "tool_choice"},
			{"an effort that is a number", func(m object) { m["reasoning_effort"] = 5 }, "reasoning_effort"},
			{"an effort that is null", func(m object) { m["reasoning_effort"] = nil }, "reasoning_effort"},
		} {
			m := decode(t, goodChat)
			tc.change(m)
			refused(t, kind+", "+tc.what, chatCheck(t, l, false, body(t, m)), 403, tc.name)
		}
		for what, s := range map[string]string{
			"a key twice":                        strings.Replace(goodChat, "{", `{"max_tokens":1,`, 1),
			"a key twice, once in capitals":      strings.Replace(goodChat, "{", `{"Max_Tokens":1,`, 1),
			"the model twice, once in capitals":  strings.Replace(goodChat, "{", `{"MODEL":"x",`, 1),
			"messages twice, by a long s":        strings.Replace(goodChat, "{", `{"me\u017fsages":[],`, 1),
			"a type twice, once in capitals":     strings.Replace(goodChat, `{"type":"function"`, `{"Type":"web_search","type":"function"`, 1),
			"a picture twice, once in capitals":  strings.Replace(goodChat, `{"url":`, `{"URL":"https://x","url":`, 1),
			"bytes that are not UTF-8":           strings.Replace(goodChat, `"s"`, "\"\xff\"", 1),
			"a nesting of 200 in free data":      strings.Replace(goodChat, `["a"]`, strings.Repeat("[", 200)+strings.Repeat("]", 200), 1),
			"another object after it":            goodChat + "{}",
			"a comment, as some readers take it": strings.Replace(goodChat, "{", `{/*x*/`, 1),
		} {
			if r := chatCheck(t, l, false, []byte(s)); r == nil || r.Status != 400 {
				t.Errorf("%s, %s: %v; want 400", kind, what, r)
			}
		}
	}
	// The settings of OpenRouter pass where they are listed.
	m := decode(t, goodChat)
	m["provider"] = decode(t, strictSettings)
	refused(t, "provider at an own endpoint", chatCheck(t, loaded(t, chatLists("pi", kindOwn)), false, body(t, m)), 403, "provider")
}

// grow puts all that a body holds on the lists of a file, as a recording that showed it would.
func grow(file object, v any, place string) {
	put := func(at object, key string) { at[key] = "both" }
	types := func(place string) object {
		m := file["types"].(object)
		if m[place] == nil {
			m[place] = object{}
		}
		return m[place].(object)
	}
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			if _, ok := e.(string); ok {
				put(types(place+"[]"), aString)
			} else {
				grow(file, e, place+"[]")
			}
		}
	case object:
		at := place
		if typ, ok := v["type"].(string); ok && place != "" {
			put(types(place), typ)
			at += "<" + typ + ">"
		} else if place != "" && (strings.HasSuffix(place, "[]") && !strings.HasSuffix(place, "messages[]")) {
			put(types(place), noType)
		}
		for k, w := range v {
			p := strings.TrimPrefix(at+"."+k, ".")
			put(file["fields"].(object), p)
			if p == "tools[]<function>.function.parameters" || strings.HasSuffix(p, ".arguments") {
				continue
			}
			if _, ok := w.(string); ok {
				if m := file["types"].(object); m[p] != nil || k == "content" || k == "tools" {
					put(types(p), aString)
				}
			}
			grow(file, w, p)
		}
	}
}

func TestWhatNoListCanAllow(t *testing.T) {
	top := func(key, value string) func(m object) {
		return func(m object) {
			var v any
			if err := json.Unmarshal([]byte(value), &v); err != nil {
				t.Fatal(err)
			}
			m[key] = v
		}
	}
	part := func(s string) func(m object) {
		return func(m object) { in(m, "messages", 1)["content"] = []any{decode(t, s)} }
	}
	cases := map[string]struct {
		change func(m object)
		// loads: the lists cannot show it, so they load, and the check alone refuses it.
		loads bool
	}{}
	add := func(what string, loads bool, change func(m object)) {
		cases[what] = struct {
			change func(m object)
			loads  bool
		}{change, loads}
	}

	// Other models, and a route between them.
	for key, value := range map[string]string{
		"models": `["maker/other"]`, "Models": `["maker/other"]`, "MODELS": `[]`, "model_list": `["x"]`, "fallback_model": `"x"`, "draft_model": `"x"`,
		"route": `"fallback"`, "Route": `"fallback"`, "routing": `{}`, "fallbacks": `["maker/other"]`, "preset": `"mine"`,
		"extra_body": `{"models":["maker/other"]}`, "extraBody": `{"a":1}`, "Extra_Body": `{}`,
		"provider_options": `{"openrouter":{"models":["x"]}}`, "providerOptions": `{"a":1}`,
		// What the provider runs.
		"plugins": `[{"id":"web"}]`, "Plugins": `[]`, "plugin": `"web"`, "web_search_options": `{}`, "webSearchOptions": `{"a":1}`, "Web-Search": `true`, "web_search": `true`,
		"enable_search": `true`, "search_parameters": `{"mode":"on"}`, "mcp_servers": `[]`, "container": `"c"`,
		"tools": `["web_search"]`, "tool_choice": `{"type":"web_search"}`,
	} {
		add("the field "+key, false, top(key, value))
	}
	for key, value := range map[string]string{
		"search_web": `true`, "search_mode": `"web"`, "live_search": `{}`, "useSearch": `true`, "search_context_size": `"low"`,
		"server_tools": `[{"type":"web_search"}]`, "builtin_tools": `["web_search"]`, "extraTools": `[{"name":"x"}]`, "functions": `[{"type":"web_search"}]`,
	} {
		add("the field "+key, false, top(key, value))
	}
	add("tool_choice as a list", false, top("tool_choice", `[{"type":"web_search"}]`))
	add("models in provider", false, top("provider", `{"models":["x"]}`))
	add("extra_body in provider", false, top("provider", `{"extra_body":{"a":1}}`))
	add("plugins in a message", false, func(m object) { in(m, "messages", 0)["plugins"] = []any{} })
	add("models in reasoning", false, top("reasoning", `{"summary_model":"x"}`))
	add("tools that are a word", false, top("tools", `"web_search"`))
	add("tools that are one object", false, top("tools", `{"type":"web_search"}`))
	for what, tool := range map[string]string{
		"of the web's": `{"type":"web_search"}`, "of a preview": `{"type":"web_search_preview"}`, "of OpenRouter's": `{"type":"openrouter:web_search"}`,
		"of code": `{"type":"code_interpreter","container":{"type":"auto"}}`, "of a server": `{"type":"mcp","server_url":"https://x"}`, "custom": `{"type":"custom","custom":{"name":"x"}}`,
		"in capitals": `{"type":"Function","function":{"name":"x"}}`, "with no type": `{"function":{"name":"x"}}`, "with a Type": `{"Type":"web_search","name":"x"}`,
		"built in": `{"type":"builtin_function","function":{"name":"$web_search"}}`,
	} {
		add("a tool "+what, false, func(m object) { m["tools"] = []any{decode(t, tool)} })
		add("in a message, a tool "+what, false, func(m object) { in(m, "messages", 0)["tools"] = []any{decode(t, tool)} })
	}
	add("a tool whose type is a number", false, func(m object) { in(m, "tools", 0)["type"] = 5 })
	add("a call of another type", false, func(m object) { in(m, "messages", 2, "tool_calls", 0)["type"] = "custom" })
	add("Tools", false, func(m object) { delete(m, "tools"); top("Tools", `[{"type":"function"}]`)(m) })

	// Pictures and files by their address.
	for what, s := range map[string]string{
		"a picture's address":         `{"type":"image_url","image_url":{"url":"https://example.invalid/x.png"}}`,
		"in capitals":                 `{"type":"image_url","image_url":{"url":"HTTPS://example.invalid/x.png"}}`,
		"with a space before":         `{"type":"image_url","image_url":{"url":" https://example.invalid/x.png"}}`,
		"a space before data":         `{"type":"image_url","image_url":{"url":" data:,x"}}`,
		"of a file system":            `{"type":"image_url","image_url":{"url":"file:///etc/passwd"}}`,
		"with no scheme":              `{"type":"image_url","image_url":{"url":"//example.invalid/x.png"}}`,
		"a path":                      `{"type":"image_url","image_url":{"url":"/etc/passwd"}}`,
		"an empty one":                `{"type":"image_url","image_url":{"url":""}}`,
		"as a string":                 `{"type":"image_url","image_url":"https://example.invalid/x.png"}`,
		"as imageUrl":                 `{"type":"image_url","imageUrl":"https://example.invalid/x.png"}`,
		"as URL":                      `{"type":"image_url","image_url":{"URL":"https://example.invalid/x.png"}}`,
		"in a list":                   `{"type":"image_url","image_urls":["data:,x","https://example.invalid/x.png"]}`,
		"as image":                    `{"type":"image","image":"https://example.invalid/x.png"}`,
		"of a source":                 `{"type":"image","source":{"type":"url","url":"https://example.invalid/x.png"}}`,
		"in a text part":              `{"type":"text","text":"x","image_url":{"url":"https://example.invalid/x.png"}}`,
		"a file":                      `{"type":"file","file":{"filename":"x.pdf","file_data":"https://example.invalid/x.pdf"}}`,
		"a file as fileData":          `{"type":"file","file":{"filename":"x.pdf","fileData":"https://example.invalid/x.pdf"}}`,
		"a file that is kept there":   `{"type":"file","file":{"file_id":"file-1"}}`,
		"a file by a word of its own": `{"type":"file","file":{"where":"https://example.invalid/x.pdf"}}`,
		"a part with no type":         `{"where":"https://example.invalid/x.png"}`,
		"a file by its path":          `{"type":"file","file":{"path":"/etc/passwd"}}`,
		"a path under another name":   `{"type":"file","file":{"where":"/etc/passwd"}}`,
		"a path of Windows":           `{"type":"file","file":{"where":"\\\\host\\x"}}`,
		"an address with one slash":   `{"type":"file","file":{"where":"https:/example.invalid/x"}}`,
		"a space before a path":       `{"type":"file","file":{"where":" /etc/passwd"}}`,
		"a sound by its path":         `{"type":"input_audio","input_audio":{"data":"/etc/passwd","format":"wav"}}`,
		"a sound":                     `{"type":"input_audio","input_audio":{"data":"https://example.invalid/x.wav","format":"wav"}}`,
		"a film":                      `{"type":"video_url","video_url":{"url":"https://example.invalid/x.mp4"}}`,
	} {
		add("a picture or file, "+what, true, part(s))
	}
	add("an attachment of a message", true, func(m object) {
		in(m, "messages", 1)["attachments"] = []any{object{"src": "https://example.invalid/x"}}
	})
	add("a picture beside the content", true, func(m object) {
		in(m, "messages", 2)["images"] = []any{decode(t, `{"type":"image_url","image_url":{"url":"https://x"}}`)}
	})

	for _, kind := range []string{kindOwn, kindOpenRouter} {
		for what, tc := range cases {
			m := decode(t, goodChat)
			tc.change(m)
			file := chatLists("opencode", kind)
			if r := chatCheck(t, loaded(t, file), false, body(t, m)); r == nil || r.Status != 403 {
				t.Errorf("%s, %s, on the plain lists: %v", kind, what, r)
			}
			grow(file, m, "")
			if _, err := Load(body(t, file)); (err == nil) != tc.loads {
				t.Errorf("%s, %s: Load() of lists that hold it = %v", kind, what, err)
			}
			// The check refuses it by itself, on lists that Load never saw.
			l, err := parse(body(t, file))
			if err != nil {
				t.Fatalf("%s, %s: parse() = %v", kind, what, err)
			}
			if r := chatCheck(t, l, false, body(t, m)); r == nil || r.Status != 403 || r.Kind != wayOut {
				t.Errorf("%s, %s, on lists that hold it: %v; want the refusal of a way out", kind, what, r)
			}
		}
		// Control: lists that grew in the same way pass what is no way out.
		m := decode(t, goodChat)
		m["novel"], m["seeds"] = object{"a": []any{object{"b": 1}}}, []any{"x"}
		in(m, "messages", 1)["content"] = []any{decode(t, `{"type":"file","file":{"filename":"x.pdf","file_data":"data:application/pdf;base64,eA=="}}`)}
		in(m, "messages", 0)["content"] = []any{decode(t, `{"type":"thinking","thinking":"see https://example.invalid/","profile":"x"}`)}
		file := chatLists("opencode", kind)
		grow(file, m, "")
		if r := chatCheck(t, loaded(t, file), false, body(t, m)); r != nil {
			t.Errorf("%s, control: %v", kind, r)
		}
	}

	// A name with which the provider chooses the model, also when begin gave it.
	for name, at := range map[string]string{
		"openrouter/auto": "both", "OpenRouter/Auto": "both", "auto": "both", "@preset/mine": "both", "maker/model@preset/mine": "both",
		"maker/model:online": "both", "maker/model:Online": "both", "maker/model:free:online": "both", "openrouter/free": kindOpenRouter, "openrouter/fusion": kindOpenRouter,
		"openrouter/maker/model": kindOpenRouter, "~openrouter/auto": "both", "~openrouter/x-latest": kindOpenRouter, "maker/model:free": "", "~maker/model-latest": "", "maker/automatic": "", "maker/auto": "",
	} {
		for _, kind := range []string{kindOwn, kindOpenRouter} {
			m := decode(t, goodChat)
			m["model"] = name
			r := loaded(t, chatLists("pi", kind)).CheckChat(context.Background(), false, name, body(t, m))
			if want := at == "both" || at == kind; (r != nil) != want || r != nil && r.Kind != wayOut {
				t.Errorf("the model %s at %s: %v; refused: %t", name, kind, r, want)
			}
		}
	}
}

func TestTwoEfforts(t *testing.T) {
	file := chatLists("opencode", kindOpenRouter)
	for _, f := range []string{"reasoning.reasoning_effort", "chat_template_kwargs", "chat_template_kwargs.reasoning_effort", "ReasoningEffort", "reasoning.max_tokens"} {
		file["fields"].(object)[f] = "both"
	}
	l := loaded(t, file)
	set := map[string]func(m object, v any){
		"reasoning.effort": func(m object, v any) { m["reasoning"] = object{"effort": v} },
		"reasoning_effort": func(m object, v any) { m["reasoning_effort"] = v },
		"reasoningEffort":  func(m object, v any) { m["reasoningEffort"] = v },
		// Written once more, where a server may read it.
		"chat_template_kwargs.reasoning_effort": func(m object, v any) { m["chat_template_kwargs"] = object{"reasoning_effort": v} },
	}
	names := slices.Sorted(maps.Keys(set))
	for i, a := range names {
		for _, b := range names[i+1:] {
			for _, words := range [][2]any{{"low", "low"}, {"none", "none"}, {"low", "high"}, {"high", "none"}, {"low", "Low"}, {"low", "low "}, {"low", nil}, {"low", 1}, {false, "low"}} {
				m := decode(t, goodChat)
				set[a](m, words[0])
				set[b](m, words[1])
				r := chatCheck(t, l, false, body(t, m))
				if (r == nil) != (words[0] == words[1]) {
					t.Errorf("%s = %v and %s = %v: %v", a, words[0], b, words[1], r)
				}
				if words == [2]any{"low", "high"} && (r == nil || !strings.Contains(r.Error(), a+" = low") || !strings.Contains(r.Error(), b+" = high")) {
					t.Errorf("%s and %s: the refusal does not name both: %v", a, b, r)
				}
			}
		}
	}
	// Two spellings in other letters.
	s := strings.Replace(goodChat, "{", `{"reasoningEffort":"low","ReasoningEffort":"high",`, 1)
	if r := chatCheck(t, l, false, []byte(s)); r == nil || r.Status != 400 {
		t.Errorf("one effort in two letter cases: %v", r)
	}
}

func TestStrict(t *testing.T) {
	file := chatLists("pi", kindOpenRouter)
	for _, f := range []string{"provider.dataCollection", "provider.ZDR", "provider.allowFallbacks", "Provider", "Provider.zdr", "provider.order"} {
		file["fields"].(object)[f] = "both"
	}
	if _, err := Load(body(t, file)); err == nil {
		t.Error("Load() took lists that hold a strict setting in another spelling")
	}
	l, err := parse(body(t, file))
	if err != nil {
		t.Fatal(err)
	}
	with := func(provider string) []byte {
		if provider == "" {
			return []byte(goodChat)
		}
		return []byte(strings.Replace(goodChat, "{", `{"provider":`+provider+`,`, 1))
	}
	if r := chatCheck(t, l, true, with(strictSettings)); r != nil {
		t.Errorf("the strict settings: %v", r)
	}
	for provider, name := range map[string]string{
		"":                                     "provider.data_collection",
		"{}":                                   "provider.data_collection",
		"null":                                 "provider",
		`{"zdr":true,"allow_fallbacks":false}`: "provider.data_collection",
		`{"data_collection":"deny","allow_fallbacks":false}`:                                     "provider.zdr",
		`{"data_collection":"deny","zdr":true}`:                                                  "provider.allow_fallbacks",
		`{"data_collection":"allow","zdr":true,"allow_fallbacks":false}`:                         "provider.data_collection",
		`{"data_collection":"Deny","zdr":true,"allow_fallbacks":false}`:                          "provider.data_collection",
		`{"data_collection":true,"zdr":true,"allow_fallbacks":false}`:                            "provider.data_collection",
		`{"data_collection":"deny","zdr":false,"allow_fallbacks":false}`:                         "provider.zdr",
		`{"data_collection":"deny","zdr":1,"allow_fallbacks":false}`:                             "provider.zdr",
		`{"data_collection":"deny","zdr":"true","allow_fallbacks":false}`:                        "provider.zdr",
		`{"data_collection":"deny","zdr":null,"allow_fallbacks":false}`:                          "provider.zdr",
		`{"data_collection":"deny","zdr":true,"allow_fallbacks":true}`:                           "provider.allow_fallbacks",
		`{"data_collection":"deny","zdr":true,"allow_fallbacks":0}`:                              "provider.allow_fallbacks",
		`{"data_collection":"deny","zdr":true,"allow_fallbacks":null}`:                           "provider.allow_fallbacks",
		`{"data_collection":"deny","dataCollection":"allow","zdr":true,"allow_fallbacks":false}`: "dataCollection",
		`{"data_collection":"deny","zdr":true,"allow_fallbacks":false,"allowFallbacks":true}`:    "allowFallbacks",
	} {
		refused(t, "strict, "+provider, chatCheck(t, l, true, with(provider)), 403, name)
	}
	for _, provider := range []string{`{"data_collection":"deny","zdr":true,"ZDR":false,"allow_fallbacks":false}`, strictSettings + `,"Provider":{"zdr":false}`,
		strictSettings + `,"provider":{"zdr":false}`, `{"data_collection":"deny","zdr":true,"zdr":false,"allow_fallbacks":false}`} {
		if r := chatCheck(t, l, true, with(provider)); r == nil || r.Status != 400 {
			t.Errorf("strict, a setting twice, %s: %v; want 400", provider, r)
		}
	}
	// A run that is not strict needs none of them, and an own endpoint knows none.
	for _, provider := range []string{"", `{"zdr":false}`} {
		if r := chatCheck(t, l, false, with(provider)); r != nil {
			t.Errorf("not strict, %q: %v", provider, r)
		}
	}
	if r := chatCheck(t, loaded(t, chatLists("pi", kindOwn)), true, []byte(goodChat)); r != nil {
		t.Errorf("strict at an own endpoint: %v", r)
	}

	// The whole program goes by what its first line says.
	provider := standAt(t, "127.0.0.1", testAuthority.leaf("openrouter.ai"), aReply)
	for _, strict := range []bool{true, false} {
		g := chatAt(t, "", fmt.Sprintf(`{"endpoint":{"kind":"openrouter","credential":"made-up-credential-00000","strict":%t}}`, strict))
		p := g.beginChat("a", chatModel)
		const target = "/api/v1/chat/completions"
		if r := g.post(p, target, string(with(strictSettings))); r.status != 200 {
			t.Errorf("strict %t, with the settings: %d %s", strict, r.status, r.body)
		}
		g.next("answered")
		r := g.post(p, target, goodChat)
		if want := map[bool]int{true: 403, false: 200}[strict]; r.status != want {
			t.Errorf("strict %t, without them: %d %s, want %d", strict, r.status, r.body, want)
		}
	}
	took := provider.took()
	if len(took) != 3 || took[0].host != "openrouter.ai" || took[0].uri != "/api/v1/chat/completions" || took[0].header.Get("Authorization") != "Bearer made-up-credential-00000" {
		t.Errorf("OpenRouter's stand-in took %d requests, the first %+v", len(took), took[0])
	}
}

// The time of a check grows with the size of the body alone, as for claude.
func TestTheTimeOfAnOpenAICheck(t *testing.T) {
	l := loaded(t, chatLists("pi", kindOpenRouter))
	const m = `{"role":"user","content":[{"type":"text","text":"hi"}]},`
	for what, s := range map[string]string{
		"many messages":  strings.Replace(aChat, `[`, `[`+strings.Repeat(m, (31<<20)/len(m)), 1),
		"a long picture": strings.Replace(goodChat, "eA==", strings.Repeat("eA==", 7<<20), 1),
	} {
		start := time.Now()
		r := chatCheck(t, l, false, []byte(s))
		took := time.Since(start)
		t.Logf("%s, %d MiB: %s", what, len(s)>>20, took)
		if r != nil || took > checkTime/2 {
			t.Errorf("%s: %v after %s", what, r, took)
		}
	}
}

func TestLoadRefusesListsOfOpenAI(t *testing.T) {
	for what, change := range map[string]func(m object){
		"another program":               func(m object) { m["program"] = "claude-code" },
		"another kind":                  func(m object) { m["endpoint"] = "claude" },
		"no kind":                       func(m object) { delete(m, "endpoint") },
		"an unknown key":                func(m object) { m["aliases"] = object{} },
		"a part missing":                func(m object) { delete(in(m, "parts"), "stand-in") },
		"a part of another version":     func(m object) { in(m, "parts")["provider"] = "1.2.2" },
		"a stand-in of another version": func(m object) { in(m, "parts")["stand-in"] = "1.2.2" },
		"no version":                    func(m object) { m["version"] = "" },
		"nothing on signed reasoning":   func(m object) { delete(m, "signed_reasoning") },
		"signed reasoning as a word":    func(m object) { m["signed_reasoning"] = "yes" },
		"no roles":                      func(m object) { delete(m, "roles") },
		"a role that is none":           func(m object) { in(m, "roles")["{other}"] = "both" },
		"no origin":                     func(m object) { in(m, "fields")["model"] = "" },
		"no origin of a role":           func(m object) { in(m, "roles")["tool"] = 1 },
		"free data of a content":        func(m object) { in(m, "free")["messages[].content"] = "both" },
		"free data of a whole function": func(m object) { in(m, "free")["tools[]<function>.function"] = "both" },
		"a name that is not ASCII":      func(m object) { in(m, "fields")["me\u017fsages"] = "both" },
		"a name of the recorder's":      func(m object) { in(m, "fields")["{id}"] = "both" },
	} {
		m := chatLists("pi", kindOwn)
		change(m)
		if _, err := Load(body(t, m)); err == nil {
			t.Errorf("%s: Load() took the lists", what)
		}
	}
	if l := loaded(t, chatLists("opencode", kindOwn)); l.signed || !loaded(t, chatLists("pi", kindOwn)).signed {
		t.Error("what the lists say of signed reasoning is lost")
	}
}

// Free data is not looked into, but it is of the one kind that both programs send: a text, and an object.
func TestFreeDataOfOpenAIHasOneKind(t *testing.T) {
	kinds := map[string]string{"text": `"{\"model\":\"x\"}"`, "empty text": `""`, "object": `{"model":"x","url":"https://x"}`, "empty object": `{}`,
		"list": `[1]`, "number": `1`, "null": `null`, "true": `true`}
	for _, l := range everyChatList(t) {
		for what, value := range kinds {
			for place, wanted := range map[string]string{"messages[].tool_calls[]<function>.function.arguments": "text", "tools[]<function>.function.parameters": "object"} {
				s := strings.Replace(goodChat, `"parameters":{"type":"object","required":["a"]}`, `"parameters": `+value, 1)
				if wanted == "text" {
					s = strings.Replace(goodChat, `"arguments":"{\"model\":\"x\",\"a\":1,\"a\":2}"`, `"arguments": `+value, 1)
				}
				if s == goodChat {
					t.Fatal("control: the value is not in the body")
				}
				r := chatCheck(t, l, false, []byte(s))
				if strings.HasSuffix(what, wanted) != (r == nil) || r != nil && (r.Status != 403 || !strings.Contains(r.Error(), place)) {
					t.Errorf("%s as %s = %s: %v", l.title(), place, value, r)
				}
			}
		}
	}
}

// Each session is checked by the lists of the program that its begin gave.
func TestEachSessionHasTheListsOfItsProgram(t *testing.T) {
	g, _, pi := gate(t, "", aReply)
	const opencode = "made-up-placeholder-opencode-0000000000"
	g.send("begin", map[string]any{"placeholder": opencode, "name": "o", "program": "opencode", "models": []string{chatModel}})
	g.begun("o")
	for program, p := range map[string]string{"pi": pi, "opencode": opencode} {
		r := g.post(p, toChat, strings.Replace(aChat, "{", `{"novel":1,`, 1))
		if want := "(lists for " + program + " 1.2.3 at own)"; r.status != 403 || !strings.Contains(r.body, want) {
			t.Errorf("%s: %d %s, want a refusal with %q", program, r.status, r.body, want)
		}
	}
}

// What the two programs send in earnest passes once its fields are on the lists: no closed name hits it.
func TestAnHonestBodyPasses(t *testing.T) {
	for what, s := range map[string]string{
		"reasoning that is sent back": `{"model":"maker/model-7b","store":false,"prompt_cache_key":"k","max_completion_tokens":9,"reasoning_effort":"high","messages":[
			{"role":"system","content":[{"type":"text","text":"see https://example.invalid/","cache_control":{"type":"ephemeral"}}]},
			{"role":"assistant","content":null,"reasoning":"r","reasoning_content":"r","reasoning_details":[
				{"type":"reasoning.text","text":"/etc/passwd","signature":"s","format":"anthropic-claude-v1","index":0},
				{"type":"reasoning.encrypted","data":"/9j/","id":"i","index":1},{"type":"reasoning.summary","summary":"https://x","index":2}]}]}`,
		"the settings of OpenRouter": `{"model":"maker/model-7b","top_k":40,"usage":{"include":true},"provider":{"data_collection":"deny","zdr":true,"allow_fallbacks":false},
			"reasoning":{"effort":"low"},"reasoningEffort":"low","chat_template_kwargs":{"enable_thinking":true},"messages":[{"role":"user","content":"hi"}]}`,
		"tools": `{"model":"maker/model-7b","tool_choice":{"type":"function","function":{"name":"t"}},"tools":[{"type":"function","function":{"name":"t","description":"/x",
			"parameters":{"$schema":"https://json-schema.org/draft/2020-12/schema","properties":{"model":{"type":"string"},"url":{"type":"string"},"web_search":{},"path":{"type":"string"}}}}}],
			"messages":[{"role":"assistant","content":"","tool_calls":[{"id":"i","type":"function","function":{"name":"web_search","arguments":""}}]},
			{"role":"tool","tool_call_id":"i","name":"t","content":"half \ud800 of a pair"}]}`,
		"pictures, files and sounds": `{"model":"maker/model-7b","messages":[{"role":"tool","tool_call_id":"i","content":[{"type":"text","text":"/etc/passwd"},
			{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,/9j/","detail":"auto"}}]},
			{"role":"user","content":[{"type":"file","file":{"filename":"/work/x.pdf","file_data":"data:application/pdf;base64,eA=="}},
			{"type":"input_audio","input_audio":{"data":"//uQxAAA","format":"mp3"}}]}]}`,
	} {
		m := decode(t, s)
		file := chatLists("opencode", kindOpenRouter)
		grow(file, m, "")
		if r := chatCheck(t, loaded(t, file), what == "the settings of OpenRouter", []byte(s)); r != nil {
			t.Errorf("%s: %v", what, r)
		}
	}
}

// parsed are lists that Load never saw, with all that the body holds.
func parsed(t *testing.T, m object) *Lists {
	t.Helper()
	file := chatLists("pi", kindOpenRouter)
	grow(file, m, "")
	l, err := parse(body(t, file))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestAStrictSettingCountsUnderProviderAlone(t *testing.T) {
	for _, s := range []string{`"usage":{"zdr":true},"provider":{"data_collection":"deny","allow_fallbacks":false}`,
		`"zdr":true,"provider":{"data_collection":"deny","allow_fallbacks":false}`,
		`"usage":{"provider":{"zdr":true}},"provider":{"data_collection":"deny","allow_fallbacks":false}`} {
		m := decode(t, strings.Replace(goodChat, "{", "{"+s+",", 1))
		refused(t, s, chatCheck(t, parsed(t, m), true, body(t, m)), 403, "provider.zdr")
	}
}

func TestAModelInAnotherObject(t *testing.T) {
	for _, s := range []string{`{"model":"maker/other"}`, `{"model":"maker/model-7b"}`} {
		m := decode(t, goodChat)
		m["provider"] = decode(t, s)
		refused(t, s, chatCheck(t, parsed(t, m), false, body(t, m)), 403, "provider.model")
	}
}
