package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	messages = "/v1/messages"
	count    = "/v1/messages/count_tokens"
	sonnet   = "claude-sonnet-5-5"
)

func listsBytes(t testing.TB) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "lists", "claude-code.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func lists(t testing.TB) *Lists {
	t.Helper()
	l, err := Load(listsBytes(t))
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	return l
}

// betas returns every value of anthropic-beta that the lists hold for path, as a file says it.
func betas(t testing.TB, path string) []string {
	t.Helper()
	var f struct {
		Paths map[string]struct{ Beta map[string]string }
	}
	if err := json.Unmarshal(listsBytes(t), &f); err != nil {
		t.Fatal(err)
	}
	var out []string
	for v := range f.Paths[path].Beta {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

type object = map[string]any

func decode(t testing.TB, s string) object {
	t.Helper()
	var m object
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const (
	good = `{"model":"claude-sonnet-5-5","max_tokens":10,"stream":true,"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral","ttl":"1h"}}],
"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"metadata":{"user_id":"u"},
"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},
"tools":[{"name":"t","description":"d","input_schema":{"type":"object"}}],
"messages":[{"role":"user","content":"hi"},
{"role":"assistant","content":[{"type":"tool_use","id":"i","name":"t","input":{"a":1}}]},
{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","is_error":false,"content":[{"type":"text","text":"r"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"x"}}]}]},
{"role":"system","content":"s","output_config":{"effort":"low"}}]}`
	goodCount = `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}],"tools":[]}`
)

func body(t testing.TB, m object) []byte {
	t.Helper()
	b, err := json.Marshal(m) // keys sorted: a "type" comes after most of its block
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func check(t testing.TB, path string, b []byte) *Refusal {
	t.Helper()
	return lists(t).Check(context.Background(), path, betas(t, path), []string{sonnet}, b)
}

// in returns the object that the steps lead to: a string is a key, an int an index.
func in(m any, steps ...any) object {
	for _, s := range steps {
		switch s := s.(type) {
		case string:
			m = m.(object)[s]
		case int:
			m = m.([]any)[s]
		}
	}
	return m.(object)
}

func refused(t *testing.T, what string, r *Refusal, status int, name string) {
	t.Helper()
	if r == nil {
		t.Errorf("%s: passed; want a refusal that names %q", what, name)
		return
	}
	if r.Status != status || !strings.Contains(r.Error(), name) {
		t.Errorf("%s: %d %v; want %d and a reason that names %q", what, r.Status, r, status, name)
	}
}

func TestABodyIsRefused(t *testing.T) {
	for path, s := range map[string]string{messages: good, count: goodCount} {
		if r := check(t, path, []byte(s)); r != nil {
			t.Fatalf("control: the good body of %s is refused: %v", path, r)
		}
		if r := check(t, path, body(t, decode(t, s))); r != nil {
			t.Fatalf("control: the good body of %s, written again, is refused: %v", path, r)
		}
	}
	result := []any{"messages", 2, "content", 0}
	for _, tc := range []struct {
		what   string
		change func(m object)
		name   string
	}{
		{"another model", func(m object) { m["model"] = "claude-opus-5-5" }, "claude-opus-5-5"},
		{"no model", func(m object) { delete(m, "model") }, "model"},
		{"a model that is no string", func(m object) { m["model"] = 5 }, "model"},
		{"fallbacks", func(m object) { m["fallbacks"] = []any{object{"model": "claude-opus-4-1"}} }, "fallbacks"},
		{"a tool with a model", func(m object) { in(m, "tools", 0)["model"] = "claude-opus-4-1" }, "tools[].model"},
		{"speed", func(m object) { m["speed"] = "fast" }, "speed"},
		{"service_tier", func(m object) { m["service_tier"] = "priority" }, "service_tier"},
		{"an unknown field at the top", func(m object) { m["novel"] = 1 }, "novel"},
		{"an unknown field in a message", func(m object) { in(m, "messages", 0)["novel"] = 1 }, "messages[].novel"},
		{"an unknown field in a content", func(m object) { in(m, result...)["novel"] = 1 }, "novel"},
		{"an unknown field in a source", func(m object) { in(m, append(result, "content", 1, "source")...)["novel"] = 1 }, "novel"},
		{"an unknown field in a tool", func(m object) { in(m, "tools", 0)["novel"] = 1 }, "tools[].novel"},
		{"an unknown field in output_config", func(m object) { in(m, "output_config")["format"] = object{} }, "output_config.format"},
		{"Model beside model", func(m object) { m["Model"] = sonnet }, "Model"},
		{"an unknown type of a content", func(m object) { in(m, result...)["type"] = "server_tool_use" }, "server_tool_use"},
		{"a type that is no string", func(m object) { in(m, result...)["type"] = 5 }, "type"},
		{"a content with no type", func(m object) { delete(in(m, result...), "type") }, "no type"},
		{"a tool of the type custom, which was not recorded", func(m object) { in(m, "tools", 0)["type"] = "custom" }, "custom"},
		{"an unknown thinking", func(m object) { m["thinking"] = object{"type": "enabled"} }, "enabled"},
		{"a thinking with no type", func(m object) { m["thinking"] = object{} }, "thinking"},
		{"a content that is an object", func(m object) { in(m, "messages", 0)["content"] = object{} }, "messages[].content"},
		{"a content that is an object of the recorder's word", func(m object) { in(m, "messages", 0)["content"] = object{"type": "(a string)"} }, "messages[].content"},
		{"a content that is a number", func(m object) { in(m, "messages", 0)["content"] = 5 }, "messages[].content"},
		{"a content that holds a string", func(m object) { in(m, "messages", 0)["content"] = []any{"hi"} }, "messages[].content"},
		{"a content that holds a list", func(m object) { in(m, "messages", 0)["content"] = []any{[]any{}} }, "messages[].content"},
		{"a type that spells the place of what is in it", func(m object) {
			in(m, "messages", 0)["content"] = []any{object{"type": "tool_result>.content[]<text", "text": "x"}}
		}, "tool_result>.content[]<text"},
		{"an object with 65 members", func(m object) {
			o := in(m, "messages", 0)
			for i := len(o); i < 65; i++ {
				o[fmt.Sprintf("novel%02d", i)] = 1
			}
		}, "messages[] (more than 64 members)"},
		{"a body with 65 members", func(m object) {
			for i := len(m); i < 65; i++ {
				m[fmt.Sprintf("novel%02d", i)] = 1
			}
		}, "(the body) (more than 64 members)"},
		{"a system that is a string", func(m object) { m["system"] = "x" }, "system"},
		{"a source that is a string", func(m object) { in(m, append(result, "content", 1)...)["source"] = "https://example.invalid/" }, "source"},
		{"a list where no list was recorded", func(m object) { in(m, "metadata")["user_id"] = []any{"a"} }, "metadata.user_id"},
		{"an object where none was recorded", func(m object) { m["max_tokens"] = object{} }, "max_tokens"},
		{"a message that is no object", func(m object) { m["messages"] = []any{"hi"} }, "messages"},
		{"another role", func(m object) { in(m, "messages", 0)["role"] = "developer" }, "developer"},
		{"a role that is no string", func(m object) { in(m, "messages", 0)["role"] = 1 }, "role"},
		{"a stream that is no boolean", func(m object) { m["stream"] = "yes" }, "stream"},
		{"a key that spells a place", func(m object) { m["output_config.effort"] = "high" }, "output_config.effort"},
		{"a key that spells a free place", func(m object) { in(m, "messages", 1, "content", 0)["input.model"] = 1 }, "input.model"},
	} {
		m := decode(t, good)
		tc.change(m)
		refused(t, tc.what, check(t, messages, body(t, m)), 403, tc.name)
	}

	// On count_tokens only what was recorded there passes.
	text := func(extra object) func(m object) {
		return func(m object) { in(m, "messages", 0)["content"] = []any{extra} }
	}
	for _, tc := range []struct {
		what   string
		change func(m object)
		name   string
	}{
		{"system", func(m object) { m["system"] = []any{object{"type": "text", "text": "x"}} }, "system"},
		{"thinking", func(m object) { m["thinking"] = object{"type": "adaptive"} }, "thinking"},
		{"a picture", text(object{"type": "image", "source": object{"type": "base64", "data": "x"}}), "messages[].content"},
		{"a tool's result", text(object{"type": "tool_result", "content": "r"}), "messages[].content"},
		{"a tool", func(m object) { m["tools"] = []any{object{"name": "t"}} }, "tools"},
		{"stream", func(m object) { m["stream"] = false }, "stream"},
	} {
		m := decode(t, goodCount)
		tc.change(m)
		refused(t, "count_tokens, "+tc.what, check(t, count, body(t, m)), 403, tc.name)
	}

	l := lists(t)
	for _, tc := range []struct{ path, value string }{
		{messages, "novel-2026-12-01"}, {count, "effort-2025-11-24"}, {messages, "token-counting-2024-11-01"},
	} {
		s := map[string]string{messages: good, count: goodCount}[tc.path]
		for _, header := range [][]string{{tc.value}, {"oauth-2025-04-20," + tc.value}, {"oauth-2025-04-20", " " + tc.value}} {
			refused(t, fmt.Sprintf("beta %q on %s", header, tc.path), l.Check(context.Background(), tc.path, header, []string{sonnet}, []byte(s)), 403, tc.value)
		}
	}
	// A value is trimmed of space and tab, as a header is, and of nothing else: it goes on as it came.
	for _, mark := range []string{"\u00a0", "\u0085", "\u2003", "\u3000", "\v", "\f"} {
		for _, header := range []string{"effort-2025-11-24" + mark, mark + "effort-2025-11-24", "oauth-2025-04-20," + mark + "effort-2025-11-24"} {
			refused(t, fmt.Sprintf("beta %q", header), l.Check(context.Background(), messages, []string{header}, []string{sonnet}, []byte(good)), 403, "effort")
		}
	}
	if r := l.Check(context.Background(), messages, []string{" \toauth-2025-04-20\t,\t effort-2025-11-24 ,"}, []string{sonnet}, []byte(good)); r != nil {
		t.Errorf("listed values with spaces and tabs: %v", r)
	}
	if r := l.Check(context.Background(), messages, []string{"oauth-2025-04-20, effort-2025-11-24,"}, []string{sonnet}, []byte(good)); r != nil {
		t.Errorf("listed values in one header: %v", r)
	}
	refused(t, "no list of the path", l.Check(context.Background(), "/v1/files", nil, []string{sonnet}, []byte(good)), 403, "/v1/files")
	refused(t, "a session with no models", l.Check(context.Background(), messages, nil, nil, []byte(good)), 403, sonnet)

	// The check does not go down into what the lists do not have: a key twice in there is not looked for.
	for _, s := range []string{
		`{"model":"claude-sonnet-5-5","novel":{"a":1,"a":2}}`,
		`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":[{"type":"novel","a":{"b":1,"b":2}}]}]}`,
		`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":[[{"b":1,"b":2}]]}]}`,
	} {
		if r := check(t, messages, []byte(s)); r == nil || r.Status != 403 {
			t.Errorf("a key twice in a refused value, %s: %v; want 403", s, r)
		}
	}

	// Nothing that is no such JSON passes.
	deep := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	tail := goodCount[1:]
	for what, s := range map[string]string{
		"a key twice":                      `{"model":"claude-sonnet-5-5",` + tail,
		"mod\\u0065l beside model":         `{"mod\u0065l":"claude-opus-4-1",` + tail,
		"a key twice, deep":                `{"model":"claude-sonnet-5-5","messages":[{"role":"user","role":"user","content":"hi"}]}`,
		"two objects":                      goodCount + goodCount,
		"a list":                           "[" + goodCount + "]",
		"a string":                         `"x"`,
		"an empty body":                    "",
		"a cut body":                       goodCount[:len(goodCount)-1],
		"a byte order mark":                "\ufeff" + goodCount,
		"bytes that are not UTF-8":         strings.Replace(goodCount, "hi", "h\xff", 1),
		"a nesting of 10,000":              `{"a":` + deep(10000) + "}",
		"a nesting of 10,000 in free data": strings.Replace(good, `"input":{"a":1}`, `"input":`+deep(10000), 1),
		"a nesting of 200 in free data":    strings.Replace(good, `"input":{"a":1}`, `"input":`+deep(200), 1),
		"a trailing comma":                 `{"model":"claude-sonnet-5-5",}`,
	} {
		for _, path := range []string{messages, count} {
			r := check(t, path, []byte(s))
			if r == nil || r.Status != 400 {
				t.Errorf("%s on %s: %v; want a refusal with status 400", what, path, r)
			}
		}
	}
}

func TestContentAndRolePass(t *testing.T) {
	for what, change := range map[string]func(m object){
		"content as a list":      func(m object) { in(m, "messages", 0)["content"] = []any{object{"type": "text", "text": "x"}} },
		"an empty content":       func(m object) { in(m, "messages", 0)["content"] = []any{} },
		"stream false":           func(m object) { m["stream"] = false },
		"no stream":              func(m object) { delete(m, "stream") },
		"a tool result's string": func(m object) { in(m, "messages", 2, "content", 0)["content"] = "r" },
		"thinking contents": func(m object) {
			in(m, "messages", 1)["content"] = []any{object{"type": "thinking", "thinking": "x", "signature": "s"}, object{"type": "redacted_thinking", "data": "d"}}
		},
		"text that holds the names of refused fields": func(m object) { in(m, "messages", 0)["content"] = `{"container":1,"model":"x"}` },
	} {
		m := decode(t, good)
		change(m)
		if r := check(t, messages, body(t, m)); r != nil {
			t.Errorf("%s: %v", what, r)
		}
	}
}

func TestFreeData(t *testing.T) {
	// A body nests at most 128 deep, free data too. The input of a tool's use lies 6 deep.
	for n, want := range map[int]int{122: 128, 123: 129} {
		s := strings.Replace(good, `"input":{"a":1}`, `"input":{"a":`+strings.Repeat("[", n)+strings.Repeat("]", n)+`}`, 1)
		if got := nesting([]byte(s)); got != want {
			t.Fatalf("the body nests %d deep, not %d", got, want)
		}
		if r := check(t, messages, []byte(s)); (r == nil) != (want == 128) {
			t.Errorf("a body that nests %d deep in free data: %v", want, r)
		}
	}
	const data = `{"model":"claude-opus-4-1","container":"c","mcp_servers":[],"source":{"type":"url","url":"u"},"tools":[{"type":"web_search"}],"a.b":1,"type":"x","a":1,"a":2,"deep":[[["s"]]],"n":1e400}`
	for what, s := range map[string]string{
		"a tool's input":  strings.Replace(good, `"input":{"a":1}`, `"input":`+data, 1),
		"a tool's schema": strings.Replace(good, `"input_schema":{"type":"object"}`, `"input_schema":`+data, 1),
	} {
		if r := check(t, messages, []byte(s)); r != nil {
			t.Errorf("%s that holds %s: %v", what, data, r)
		}
	}
	// The same object as a content of a message is refused.
	s := strings.Replace(good, `"content":"hi"`, `"content":[{"model":"x","source":{"type":"url"}}]`, 1)
	if r := check(t, messages, []byte(s)); r == nil {
		t.Error("the object passed as a content of a message")
	}
	// Only the two places are free: another field of the same name is not.
	m := decode(t, good)
	in(m, "messages", 0)["input"] = object{"a": 1}
	refused(t, "input outside a tool_use", check(t, messages, body(t, m)), 403, "messages[].input")
}

// waysOut are the five ways out through the provider, as fields to add to an object, and how a list would name each.
var waysOut = []struct {
	what, name string
	fields     object
	list       func(place string) (fields []string, types map[string]string)
}{
	{"a tool that the provider runs", "web_search_20250305", object{"tools": []any{object{"type": "web_search_20250305", "name": "web_search"}}},
		func(p string) ([]string, map[string]string) {
			return []string{p + ".tools", p + ".tools[]<web_search_20250305>.type", p + ".tools[]<web_search_20250305>.name"}, map[string]string{p + ".tools[]": "web_search_20250305"}
		}},
	{"container", "container", object{"container": "c"},
		func(p string) ([]string, map[string]string) { return []string{p + ".container"}, nil }},
	{"mcp_servers", "mcp_servers", object{"mcp_servers": []any{}},
		func(p string) ([]string, map[string]string) { return []string{p + ".mcp_servers"}, nil }},
	{"a source of type url", "url", object{"source": object{"type": "url"}},
		func(p string) ([]string, map[string]string) {
			return []string{p + ".source", p + ".source<url>.type"}, map[string]string{p + ".source": "url"}
		}},
	{"a source of type file", "file", object{"source": object{"type": "file"}},
		func(p string) ([]string, map[string]string) {
			return []string{p + ".source", p + ".source<file>.type"}, map[string]string{p + ".source": "file"}
		}},
}

// onTheLists returns the lists of base with the entries added for path, as a file.
func onTheLists(t *testing.T, base []byte, path string, fields []string, types map[string]string) []byte {
	t.Helper()
	m := decode(t, string(base))
	p := in(m, "paths", path)
	for _, f := range fields {
		in(p, "fields")[strings.TrimPrefix(f, ".")] = "both"
	}
	for place, v := range types {
		place = strings.TrimPrefix(place, ".")
		at, ok := in(p, "types")[place].(object)
		if !ok {
			at = object{}
			in(p, "types")[place] = at
		}
		at[v] = "both"
	}
	return body(t, m)
}

func TestTheWaysOutAreClosed(t *testing.T) {
	// Where the object is added: the steps to it, and its place as the lists write it.
	type spot struct {
		what, place string
		steps       []any
	}
	spots := map[string][]spot{
		messages: {
			{"at the top", "", nil},
			{"in a message", "messages[]", []any{"messages", 0}},
			{"inside a tool's result", "messages[].content[]<tool_result>.content[]<text>", []any{"messages", 2, "content", 0, "content", 0}},
		},
		count: {
			{"at the top", "", nil},
			{"in a message", "messages[]", []any{"messages", 0}},
			{"inside a tool's result", "messages[].content[]<tool_result>.content[]<text>", []any{"messages", 1, "content", 0, "content", 0}},
		},
	}
	for path, at := range spots {
		for _, s := range at {
			for _, way := range waysOut {
				src, base := good, listsBytes(t)
				if path == count {
					src = goodCount
				}
				// No tool's result was recorded on count_tokens, so for that spot the lists get one.
				if path == count && len(s.steps) > 2 {
					src = strings.Replace(goodCount, `"hi"}`, `"hi"},{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"r"}]}]}`, 1)
					at := "messages[].content[]<tool_result>."
					base = onTheLists(t, base, path, []string{at + "type", at + "content", at + "content[]<text>.type", at + "content[]<text>.text"},
						map[string]string{"messages[].content[]": "tool_result", at + "content[]": "text"})
				}
				m := decode(t, src)
				for k, v := range way.fields {
					in(m, s.steps...)[k] = v
				}
				what := fmt.Sprintf("%s %s on %s", way.what, s.what, path)
				// A way out is named where the check comes to it: a key of an object that it reads, or, on these lists, a
				// tool at the top. Inside a field that the lists do not have, the field is named.
				name := way.name
				for key := range way.fields {
					if (key == "source" || key == "tools") && !(key == "tools" && s.place == "") {
						name = strings.TrimPrefix(s.place+"."+key, ".")
					}
				}
				without, err := Load(base)
				if err != nil {
					t.Fatalf("%s: Load() = %v", what, err)
				}
				refused(t, what, without.Check(context.Background(), path, betas(t, path), []string{sonnet}, body(t, m)), 403, name)

				fields, types := way.list(s.place)
				file := onTheLists(t, base, path, fields, types)
				if _, err := Load(file); err == nil {
					t.Errorf("%s: Load() took lists that hold it", what)
				}
				// Check refuses it by itself, on lists that Load never saw.
				l, err := parse(file)
				if err != nil {
					t.Fatalf("%s: parse() = %v", what, err)
				}
				r := l.Check(context.Background(), path, betas(t, path), []string{sonnet}, body(t, m))
				if r == nil || r.Kind != wayOut {
					t.Errorf("%s, on the lists: %v; want the refusal of a way out", what, r)
				}
			}
		}
	}

	// Those of openai, on lists that hold each at the place where it is added.
	for _, steps := range [][]any{nil, {"messages", 0}, {"messages", 1, "content", 0}, {"messages", 2, "tool_calls", 0, "function"}} {
		for _, way := range []string{`{"models":["x"]}`, `{"route":"fallback"}`, `{"plugins":[{"id":"web"}]}`, `{"web_search_options":{}}`, `{"extra_body":{"a":1}}`,
			`{"provider_options":{"a":1}}`, `{"container":"c"}`, `{"mcp_servers":[]}`, `{"tools":[{"type":"web_search"}]}`, `{"tool_choice":{"type":"web_search"}}`,
			`{"image_url":{"url":"https://example.invalid/x"}}`, `{"file":{"file_data":"https://example.invalid/x"}}`} {
			for _, kind := range []string{kindOpenRouter, kindOwn} {
				m := decode(t, goodChat)
				maps.Copy(in(m, steps...), decode(t, way))
				file := chatLists("pi", kind)
				grow(file, m, "")
				l, err := parse(body(t, file))
				if err != nil {
					t.Fatal(err)
				}
				if r := l.CheckChat(context.Background(), false, chatModel, body(t, m)); r == nil || r.Kind != wayOut {
					t.Errorf("%s in %v at %s: %v; want the refusal of a way out", way, steps, kind, r)
				}
			}
		}
	}
}

func TestLoadRefuses(t *testing.T) {
	change := func(f func(m object)) []byte {
		m := decode(t, string(listsBytes(t)))
		f(m)
		return body(t, m)
	}
	add := func(kind, name string) []byte {
		return change(func(m object) { in(m, "paths", messages, kind)[name] = "both" })
	}
	for name, b := range map[string][]byte{
		"a key in another letter case":     []byte(strings.Replace(string(listsBytes(t)), `"version":`, `"Version":`, 1)),
		"a kind in another letter case":    []byte(strings.Replace(string(listsBytes(t)), `"fields":`, `"Fields":`, 1)),
		"an unknown key":                   change(func(m object) { m["extra"] = 1 }),
		"an unknown kind":                  change(func(m object) { in(m, "paths", messages)["values"] = object{} }),
		"an unknown path":                  change(func(m object) { in(m, "paths")["/v1/files"] = in(m, "paths", messages) }),
		"a key twice":                      []byte(strings.Replace(string(listsBytes(t)), `"version":`, `"version": "2.1.284", "version":`, 1)),
		"no origin":                        change(func(m object) { in(m, "paths", messages, "fields")["model"] = "" }),
		"no origin of a type":              change(func(m object) { in(m, "paths", messages, "types", "system[]")["text"] = 1 }),
		"no origin of an alias":            change(func(m object) { delete(in(m, "aliases", "opus"), "origin") }),
		"a part missing":                   change(func(m object) { delete(in(m, "parts"), "stand-in") }),
		"a part of another version":        change(func(m object) { in(m, "parts")["provider"] = "2.1.283" }),
		"free data of a whole content":     add("free", "messages[].content"),
		"free data of a tool's result":     add("free", "messages[].content[]<tool_result>.content"),
		"free data of a server's tool":     add("free", "messages[].content[]<server_tool_use>.input"),
		"a field that names a model":       add("fields", "fallbacks[].model"),
		"a field that names another model": add("fields", "advisor_model"),
		"Container":                        add("fields", "Container"),
		"Container in a message":           add("fields", "messages[].Container"),
	} {
		if _, err := Load(b); err == nil {
			t.Errorf("%s: Load() took the lists", name)
		}
	}
}

// The time of a check grows with the size of the body: what the lists do not have is skipped as one value. When the
// place of each thing below was built as a string, each of these two bodies took many seconds.
func TestTheTimeOfACheck(t *testing.T) {
	long := strings.Repeat("k", 1<<19)
	many := "[" + strings.Repeat("{},", 1<<16) + "{}]"
	l, beta := lists(t), betas(t, messages)
	for what, s := range map[string]string{
		"a long key over many objects": `{"model":"claude-sonnet-5-5","` + long + `":` + many + `}`,
		"a long type over many objects": `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":[{"type":"` + long + long + `","content":` +
			"[" + strings.Repeat("{},", 1<<17) + "{}]" + `}]}]}`,
	} {
		start := time.Now()
		r := l.Check(context.Background(), messages, beta, []string{sonnet}, []byte(s))
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("%s: the check took %s", what, took)
		}
		if r == nil || r.Status != 403 {
			t.Errorf("%s: it is not refused with 403", what)
		}
	}
}

// --- the recording ---

type record struct {
	Event, Session, Method, Path string
	Crafted                      bool
	Stream                       *string
	Beta                         []string
	Body                         *struct{ Fields, Types, Free, Roles, Models []string }
}

// seen is what the recorder writes of a body: its fields by place, and its types.
type seen struct{ fields, types map[string]bool }

// describe reads a decoded body as the recorder does.
func describe(s seen, v any, place string, free []string) {
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			describe(s, e, place+"[]", free)
		}
	case object:
		at := place
		if typ, ok := v["type"].(string); ok {
			at += "<" + typ + ">"
			if place != "" {
				s.types[place+" = "+typ] = true
			}
		} else if strings.HasSuffix(place, "tools[]") {
			s.types[place+" = (no type)"] = true
		}
		for k, w := range v {
			p := strings.TrimPrefix(at+"."+k, ".")
			s.fields[p] = true
			if slices.Contains(free, p) {
				continue
			}
			if _, ok := w.(string); ok {
				if k == "content" || k == "system" {
					s.types[p+" = (a string)"] = true
				}
				continue
			}
			describe(s, w, p, free)
		}
	}
}

// rebuilder makes bodies with made-up texts that have the fields and types of a record.
type rebuilder struct {
	r            record
	fields       []string
	types        map[string][]string
	role, stream int
	fixed        func(p, key string) ([]any, bool) // nil, or the values of fields that are no made-up text
}

// values returns the values that, between them, hold all that the record shows at and under the field p.
func (b *rebuilder) values(p, key string) []any {
	if b.fixed != nil {
		if v, ok := b.fixed(p, key); ok {
			return v
		}
	}
	if slices.Contains(b.r.Body.Free, p) {
		return []any{object{"model": "made-up", "container": 1, "source": object{"type": "url"}}}
	}
	var out []any
	if slices.Contains(b.types[p], "(a string)") {
		out = append(out, "made-up")
	}
	if slices.Contains(b.types[p], "(null)") {
		out = append(out, nil)
	}
	if list := b.elements(p + "[]"); len(list) > 0 {
		out = append(out, list)
	}
	typed := false
	for _, typ := range b.types[p] {
		if typ != "(a string)" && typ != "(null)" {
			typed = true
			at := p + "<" + typ + ">"
			if typ == "(no type)" {
				at, typ = p, ""
			}
			for _, o := range b.objects(at, typ) {
				out = append(out, o)
			}
		}
	}
	if !typed && b.has(p+".") {
		for _, o := range b.objects(p, "") {
			out = append(out, o)
		}
	}
	if len(out) > 0 {
		return out
	}
	switch {
	case p == "model":
		return []any{strings.TrimPrefix(b.r.Body.Models[0], "model = ")}
	case p == "stream":
		return []any{b.r.Stream == nil || *b.r.Stream == "true"}
	case key == "tools": // no tool was recorded: an empty list
		return []any{[]any{}}
	case key == "role":
		var roles []any
		for _, r := range b.r.Body.Roles {
			roles = append(roles, r)
		}
		return roles
	}
	return []any{"made-up"}
}

func (b *rebuilder) has(prefix string) bool {
	return slices.ContainsFunc(b.fields, func(f string) bool { return strings.HasPrefix(f, prefix) })
}

// elements returns the elements of the list at place p (which ends in []).
func (b *rebuilder) elements(p string) []any {
	var out []any
	typed := false
	for _, typ := range b.types[p] {
		if typ == "(a string)" {
			out = append(out, "made-up")
			continue
		}
		at := p + "<" + typ + ">"
		if typ == "(no type)" {
			at, typ = p, ""
		}
		typed = true
		for _, o := range b.objects(at, typ) {
			out = append(out, o)
		}
	}
	if !typed && b.has(p+".") {
		for _, o := range b.objects(p, "") {
			out = append(out, o)
		}
	}
	return out
}

// objects returns as many objects of the place at as it takes to hold every value of every field there.
func (b *rebuilder) objects(at, typ string) []object {
	prefix := at + "."
	if at == "" {
		prefix = ""
	}
	children := map[string][]any{}
	n := 1
	for _, f := range b.fields {
		rest, ok := strings.CutPrefix(f, prefix)
		if !ok || strings.ContainsAny(rest, ".<[") {
			continue
		}
		if rest == "type" && typ != "" {
			children[rest] = []any{typ}
			continue
		}
		children[rest] = b.values(f, rest)
		n = max(n, len(children[rest]))
	}
	out := make([]object, n)
	for i := range out {
		out[i] = object{}
		for k, v := range children {
			out[i][k] = v[i%len(v)]
		}
	}
	return out
}

func TestTheRecordingPasses(t *testing.T) {
	l := lists(t)
	files, err := filepath.Glob("testdata/recording/2026-12-25-*/recording.jsonl")
	if err != nil || len(files) != 3 {
		t.Fatalf("the records: %v, %v; want the three folders of the recording", files, err)
	}
	total := map[string]int{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for n, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
			var r record
			if err := json.Unmarshal(line, &r); err != nil {
				t.Fatal(err)
			}
			if r.Event != "request" && r.Event != "refused" || r.Session == "" || r.Crafted || r.Session == "crafted" || r.Method != "POST" || r.Body == nil {
				continue
			}
			where := fmt.Sprintf("%s:%d (%s)", file, n+1, r.Session)
			b := &rebuilder{r: r, fields: r.Body.Fields, types: map[string][]string{}}
			for _, entry := range r.Body.Types {
				place, typ, _ := strings.Cut(entry, " = ")
				b.types[place] = append(b.types[place], typ)
			}
			got := seen{map[string]bool{}, map[string]bool{}}
			for _, o := range b.objects("", "") {
				describe(got, o, "", r.Body.Free)
				raw := body(t, o)
				model := strings.TrimPrefix(r.Body.Models[0], "model = ")
				if refusal := l.Check(context.Background(), r.Path, r.Beta, []string{model}, raw); refusal != nil {
					t.Errorf("%s: %v\n%s", where, refusal, raw)
				}
			}
			for what, pair := range map[string][2]any{"fields": {got.fields, r.Body.Fields}, "types": {got.types, r.Body.Types}} {
				var keys []string
				for k := range pair[0].(map[string]bool) {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				if want := slices.Sorted(slices.Values(pair[1].([]string))); !reflect.DeepEqual(keys, want) {
					t.Fatalf("%s: control: the rebuilt bodies have other %s than the record:\n%q\nwant\n%q", where, what, keys, want)
				}
			}
			total[r.Path]++
		}
	}
	t.Logf("requests rebuilt: %v", total)
	if total[messages] < 100 || total[count] < 5 {
		t.Errorf("control: %v requests were rebuilt", total)
	}
}

// --- fuzzing ---

// unlisted reads a body with encoding/json and returns what it holds that the lists do not, by the file alone.
func unlisted(t testing.TB, path string, b []byte) []string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return []string{"encoding/json: " + err.Error()}
	}
	var f struct {
		Paths map[string]struct {
			Fields, Free map[string]string
			Types        map[string]map[string]string
		}
	}
	if err := json.Unmarshal(listsBytes(t), &f); err != nil {
		t.Fatal(err)
	}
	p := f.Paths[path]
	var free []string
	for k := range p.Free {
		free = append(free, k)
	}
	got := seen{map[string]bool{}, map[string]bool{}}
	describe(got, v, "", free)
	var out []string
	for k := range got.fields {
		if p.Fields[k] == "" {
			out = append(out, "field "+k)
		}
	}
	for k := range got.types {
		place, typ, _ := strings.Cut(k, " = ")
		if p.Types[place][typ] == "" {
			out = append(out, "type "+k)
		}
	}
	// A key that holds a mark of a place could pass for another field's.
	var walk func(v any, key string)
	walk = func(v any, key string) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(e, key)
			}
		case object:
			for k, w := range v {
				if strings.ContainsAny(k, ".<>[]") {
					out = append(out, "key "+k)
				}
				if k != "input" && k != "input_schema" {
					walk(w, k)
				}
			}
		}
	}
	walk(v, "")
	if m, _ := v.(object); m == nil || m["model"] != sonnet {
		out = append(out, "model")
	}
	return out
}

func FuzzCheck(f *testing.F) {
	for _, s := range []string{good, goodCount, `{"model":"claude-sonnet-5-5","messages":[{"content":[{"text":"a","type":"text"}],"role":"user"}]}`,
		`{"model":"claude-sonnet-5-5","tools":[{"input_schema":{"a":1},"name":"n"}]}`, `{"mod\u0065l":"claude-sonnet-5-5","output_config":{"effort":"\ud800"}}`,
		`{"model":"claude-sonnet-5-5","a":{"b":[1,{"c":"}]\""}]}}`} {
		f.Add([]byte(s), false)
		f.Add([]byte(s), true)
	}
	l := lists(f)
	all := map[string][]string{messages: betas(f, messages), count: betas(f, count)}
	f.Fuzz(func(t *testing.T, b []byte, counting bool) {
		path := messages
		if counting {
			path = count
		}
		if l.Check(context.Background(), path, all[path], []string{sonnet}, b) != nil {
			return
		}
		if got := unlisted(t, path, b); len(got) > 0 {
			t.Errorf("the check passes a body of %s with %v:\n%q", path, got, b)
		}
	})
}
