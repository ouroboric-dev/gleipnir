package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The recordings of OpenCode and pi (change model-endpoints, R16), each in a folder of testdata/recording as yggdrasil's
// scripts/ygg-gateway-record.sh made it: about.json, recording.jsonl, and sessions.jsonl, which holds the lines of its
// files session-*.json.

const anew = "make the lists again from the records (docs/architecture.md, The lists of openai)"

// chatRecord is a request of a session, as the recorder wrote it.
type chatRecord struct {
	record
	Headers    []string
	SignedBack []string `json:"signed_back"`
	Status     int      // of the endpoint's answer
	Body       *struct{ Fields, Types, Free, Roles, Models, Efforts []string }
}

// chatKind is a program at a kind of endpoint.
type chatKind struct{ program, kind string }

func (k chatKind) String() string { return k.program + "-" + k.kind }

var chatKinds = []chatKind{{"opencode", kindOwn}, {"pi", kindOwn}, {"opencode", kindOpenRouter}, {"pi", kindOpenRouter}}

// recorded is what the records of a program at a kind of endpoint hold.
type recorded struct {
	requests []chatRecord
	parts    map[string]bool
	lists    object // the lists that they give
}

func lines(t *testing.T, file string, each func(line []byte)) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		each(line)
	}
}

// fromRecords reads the records of k and makes its lists from them alone.
func fromRecords(t *testing.T, k chatKind) recorded {
	t.Helper()
	files, err := filepath.Glob("testdata/recording/*/about.json")
	if err != nil {
		t.Fatal(err)
	}
	out := recorded{parts: map[string]bool{}}
	version, back := "", map[string]bool{}
	seen := map[[3]string]map[string]bool{} // kind, name and type of an entry: the parts that showed it
	for _, file := range files {
		var about struct{ Part, Program, Endpoint, Version string }
		lines(t, file, func(b []byte) {
			if err := json.Unmarshal(b, &about); err != nil {
				t.Fatal(err)
			}
		})
		if about.Program != k.program || about.Endpoint != k.kind {
			continue
		}
		if version == "" {
			version = about.Version
		}
		sent := map[string]string{} // by session: the version that the program itself named
		lines(t, filepath.Join(filepath.Dir(file), "sessions.jsonl"), func(b []byte) {
			var s struct{ Session, Version string }
			if err := json.Unmarshal(b, &s); err != nil {
				t.Fatal(err)
			}
			sent[s.Session] = s.Version
		})
		lines(t, filepath.Join(filepath.Dir(file), "recording.jsonl"), func(b []byte) {
			var r chatRecord
			if err := json.Unmarshal(b, &r); err != nil {
				t.Fatal(err)
			}
			// A session of the part that costs may have been stopped before it named its version: it is on no list.
			if r.Event != "request" || r.Crafted || sent[r.Session] == "" && about.Part == "provider" && k.kind == kindOpenRouter {
				return
			}
			if r.Body == nil || sent[r.Session] != version || about.Version != version {
				t.Fatalf("%s: a request of %s, of version %q and not %q, or with no body", file, r.Session, sent[r.Session], version)
			}
			out.requests, out.parts[about.Part] = append(out.requests, r), true
			for _, b := range r.SignedBack {
				back[b] = true
			}
			for kind, names := range map[string][]string{"roles": r.Body.Roles, "headers": r.Headers, "fields": r.Body.Fields, "types": r.Body.Types, "free": r.Body.Free} {
				for _, name := range names {
					typ := ""
					if kind == "types" {
						name, typ, _ = strings.Cut(name, " = ")
					}
					key := [3]string{kind, name, typ}
					if seen[key] == nil {
						seen[key] = map[string]bool{}
					}
					seen[key][about.Part] = true
				}
			}
		})
	}
	if len(back) != 1 || back["changed"] {
		t.Fatalf("%s: signed reasoning came back %v", k, back)
	}
	out.lists = object{"version": version, "program": k.program, "endpoint": k.kind, "parts": object{}, "signed_reasoning": back["same"],
		"roles": object{}, "headers": object{}, "fields": object{}, "types": object{}, "free": object{}}
	for part := range out.parts {
		in(out.lists, "parts")[part] = version
	}
	for key, parts := range seen {
		origin := "both"
		if len(parts) == 1 {
			for origin = range parts {
			}
		}
		at := in(out.lists, key[0])
		if key[0] != "types" {
			at[key[1]] = origin
			continue
		}
		if at[key[1]] == nil {
			at[key[1]] = object{}
		}
		in(at, key[1])[key[2]] = origin
	}
	return out
}

// Lists that were changed by hand, or whose records came and went, are not those that the records give. Each program has
// lists at each kind of endpoint, from both parts of its recording.
func TestTheListsAreOfTheRecords(t *testing.T) {
	for _, k := range chatKinds {
		file := filepath.Join("..", "lists", k.String()+".json")
		b, err := os.ReadFile(file)
		from := fromRecords(t, k)
		if len(from.parts) < 2 {
			t.Errorf("%s: the records hold only the part %v", k, from.parts)
			continue
		}
		if err != nil {
			t.Errorf("%s: %v: %s", k, err, anew)
			continue
		}
		if _, err := Load(b); err != nil {
			t.Errorf("%s: Load() = %v", k, err)
		}
		for _, part := range []string{"provider", "stand-in"} {
			m := decode(t, string(b))
			delete(in(m, "parts"), part)
			if _, err := Load(body(t, m)); err == nil {
				t.Errorf("%s loads without the part %s", k, part)
			}
		}
		got := decode(t, string(b))
		if diff := differ("", got, from.lists); diff != nil {
			t.Errorf("%s is not what the records give: %s\n%s", file, anew, strings.Join(diff, "\n"))
		}
		// Control: one entry less, one more, one of another origin and another version are each seen.
		for what, change := range map[string]func(m object){
			"an entry less":  func(m object) { delete(in(m, "fields"), "model") },
			"an entry more":  func(m object) { in(m, "types", "messages[].content[]")["made_up"] = "both" },
			"another origin": func(m object) { in(m, "headers")["content-type"] = "provider" },
			"signed":         func(m object) { m["signed_reasoning"] = !m["signed_reasoning"].(bool) },
			"a version":      func(m object) { m["version"] = "0.0.1" },
		} {
			changed := decode(t, string(b))
			change(changed)
			if differ("", changed, from.lists) == nil {
				t.Errorf("%s: control: %s is not seen", k, what)
			}
		}
	}
}

// differ says in what the lists got are not want.
func differ(at string, got, want any) []string {
	g, ok := got.(object)
	w, both := want.(object)
	if !ok || !both {
		if reflect.DeepEqual(got, want) {
			return nil
		}
		return []string{fmt.Sprintf("  %s: %v, want %v", at, got, want)}
	}
	var out []string
	for name, v := range w {
		out = append(out, differ(at+" "+name, g[name], v)...)
	}
	for name, v := range g {
		if _, ok := w[name]; !ok {
			out = append(out, fmt.Sprintf("  %s %s: %v, want nothing", at, name, v))
		}
	}
	slices.Sort(out)
	return out
}

// chatValue gives the values of the fields that the check reads, or that can only be of one kind.
func (b *rebuilder) chatValue(r *chatRecord, p, key string) ([]any, bool) {
	for _, e := range r.Body.Efforts {
		if at, word, _ := strings.Cut(e, " = "); at == p {
			return []any{word}, true
		}
	}
	switch p {
	case "tools[]<function>.function.parameters":
		return []any{object{"model": "made-up", "plugins": []any{}}}, true
	case "messages[].tool_calls[]<function>.function.arguments":
		return []any{`{"model":"made-up","url":"https://example.invalid/"}`}, true
	case "provider.data_collection":
		return []any{"deny"}, true
	case "provider.allow_fallbacks":
		return []any{false}, true
	case "provider.zdr", "stream", "stream_options.include_usage", "usage.include":
		return []any{true}, true
	}
	switch {
	case key == "url":
		return []any{"data:image/png;base64,eA=="}, true
	case strings.HasPrefix(key, "max_"), strings.HasPrefix(key, "top_"), key == "index":
		return []any{1}, true
	}
	return nil, false
}

// bodies returns bodies with made-up texts that hold, between them, every field, type and role of a request's record.
func (r *chatRecord) bodies(t *testing.T) []object {
	t.Helper()
	old := r.record
	old.Body = &struct{ Fields, Types, Free, Roles, Models []string }{r.Body.Fields, r.Body.Types, r.Body.Free, r.Body.Roles, r.Body.Models}
	b := &rebuilder{r: old, fields: r.Body.Fields, types: map[string][]string{}}
	b.fixed = func(p, key string) ([]any, bool) { return b.chatValue(r, p, key) }
	for _, entry := range r.Body.Types {
		place, typ, _ := strings.Cut(entry, " = ")
		b.types[place] = append(b.types[place], typ)
	}
	out := b.objects("", "")
	// Control: they hold what the record says, and nothing else.
	got := seen{map[string]bool{}, map[string]bool{}}
	for _, o := range out {
		describe(got, o, "", r.Body.Free)
	}
	fields := map[string]bool{}
	for _, f := range r.Body.Fields {
		fields[f] = true
	}
	if !reflect.DeepEqual(got.fields, fields) {
		t.Fatalf("control: %s: the rebuilt bodies hold %v, and the record %v", r.Session, got.fields, fields)
	}
	for _, typ := range r.Body.Types {
		if place, word, _ := strings.Cut(typ, " = "); !strings.HasPrefix(word, "(") && !got.types[typ] {
			t.Fatalf("control: %s: the rebuilt bodies lack %s = %s", r.Session, place, word)
		}
	}
	return out
}

// everyObject calls f with each object in v that is no free data, and its place.
func everyObject(v any, place string, f func(o object, place string)) {
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			everyObject(e, place+"[]", f)
		}
	case object:
		f(v, place)
		for k, w := range v {
			if k != "parameters" {
				everyObject(w, strings.TrimPrefix(place+"."+k, "."), f)
			}
		}
	}
}

// Every request that was recorded passes, and none does with one more field, wherever it is.
func TestTheChatRecordingPasses(t *testing.T) {
	for _, k := range chatKinds {
		t.Run(k.String(), func(t *testing.T) {
			t.Parallel()
			from := fromRecords(t, k)
			b, err := os.ReadFile(filepath.Join("..", "lists", k.String()+".json"))
			if err != nil {
				t.Fatal(err)
			}
			l, err := Load(b)
			if err != nil {
				t.Fatal(err)
			}
			passed, more := map[string]bool{}, 0
			for _, r := range from.requests {
				strict := k.kind == kindOpenRouter && r.Session != "standard"
				model := strings.TrimPrefix(r.Body.Models[0], "model = ")
				check := func(o object) *Refusal { return l.CheckChat(context.Background(), strict, model, body(t, o)) }
				for _, o := range r.bodies(t) {
					if passed[string(body(t, o))] {
						continue
					}
					if refusal := check(o); refusal != nil {
						t.Errorf("%s: %v", r.Session, refusal)
						continue
					}
					passed[string(body(t, o))] = true
					if strict {
						// Each of the three settings is asked for, and the whole of them.
						settings := in(o, "provider")
						for _, name := range []string{"data_collection", "zdr", "allow_fallbacks"} {
							was := settings[name]
							delete(settings, name)
							refused(t, r.Session+", strict, without "+name, check(o), 403, "provider."+name)
							settings[name] = was
						}
						delete(o, "provider")
						refused(t, r.Session+", strict, without provider", check(o), 403, "provider.data_collection")
						o["provider"] = settings
					}
					everyObject(o, "", func(at object, place string) {
						at["made_up"] = 1
						if refusal := check(o); refusal == nil || refusal.Status != 403 || !strings.Contains(refusal.Error(), "made_up") {
							t.Errorf("%s, with one more field at %q: %v", r.Session, place, refusal)
						}
						delete(at, "made_up")
						more++
					})
				}
			}
			t.Logf("%d requests, %d bodies that differ, %d with one more field", len(from.requests), len(passed), more)
			if len(from.requests) < 130 || more < 10*len(passed) {
				t.Errorf("control: %d requests, %d bodies with one more field", len(from.requests), more)
			}
		})
	}
}

// Each kind holds what R16 names for it, so that records which lost it make no lists.
func TestWhatTheListsHave(t *testing.T) {
	details := regexp.MustCompile(`^messages\[\]\.reasoning_details\[\]<reasoning\.(text|summary|encrypted)>\.(\w+)$`)
	for _, k := range chatKinds {
		lists := fromRecords(t, k).lists
		fields := in(lists, "fields")
		has := func(want bool, names ...string) {
			t.Helper()
			for _, name := range names {
				if (fields[name] != nil) != want {
					t.Errorf("%s: %s is there: %t, want %t", k, name, !want, want)
				}
			}
		}
		pi, router := k.program == "pi", k.kind == kindOpenRouter
		has(router, "provider", "provider.data_collection", "provider.zdr", "provider.allow_fallbacks")
		has(pi || !router, "messages[].reasoning_content")
		has(pi || router, "messages[].reasoning")
		has(!pi && router, "usage.include", "reasoningEffort", "top_k", "messages[].name")
		has(true, "messages[].content[]<text>.cache_control")
		has(!pi, "messages[].content[]<image_url>.cache_control")
		if router && !pi && in(lists, "types", "messages[].content")["(a string)"] == nil {
			t.Errorf("%s: no content is a string", k)
		}
		got := map[string]bool{}
		for f := range fields {
			if m := details.FindStringSubmatch(f); m != nil {
				got[m[2]] = true
			}
		}
		want := map[string]bool{}
		if pi || router {
			for _, name := range []string{"type", "format", "index", "id", "text", "signature", "summary", "data"} {
				want[name] = true
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: an entry of reasoning_details has %v, want %v", k, got, want)
		}
		if signed := pi || router; lists["signed_reasoning"] != signed {
			t.Errorf("%s: signed reasoning is sent back: %v, want %t", k, lists["signed_reasoning"], signed)
		}
	}
}

// A gateway takes an endpoint of each kind with the lists of the image. Without those of a kind it ends there, with a
// line that says so.
func TestAKindWithNoLists(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "lists", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for kind, first := range map[string]string{
		kindClaude:     `{"endpoint":{"kind":"claude","credential":"made-up-0123456789abcdef","strict":true}}`,
		kindOpenRouter: `{"endpoint":{"kind":"openrouter","credential":"made-up-0123456789abcdef","strict":true}}`,
		kindOwn:        own("null", "address", `{"scheme":"http","name":"models.example","port":8080,"path":"/v1"}`),
	} {
		of := func(file string) bool {
			return strings.HasSuffix(file, "-"+kind+".json") || kind == kindClaude && filepath.Base(file) == "claude-code.json"
		}
		for _, without := range []bool{false, true} {
			port := freePort(t)
			cmd := exec.Command(build(t, ""), "-network", "127.0.0.1/32", "-port", strconv.Itoa(port))
			for _, file := range files {
				if !without || !of(file) {
					cmd.Args = append(cmd.Args, "-lists", file)
				}
			}
			g := run(t, cmd, port)
			g.raw(first)
			if without {
				if code := g.wait(); code != 1 || g.stderr.String() != "ygg-gateway: "+noKind+"\n" {
					t.Errorf("%s, without its lists: exit %d, %q", kind, code, g.stderr.String())
				}
				continue
			}
			g.send("addresses", []string{"127.0.0.1"})
			g.send("beat", true)
			if l := g.line(); l != `{"ready":{}}` {
				t.Errorf("%s: %s, want ready", kind, l)
			}
		}
	}
}

// OpenRouter refused a request that was recorded: its model takes no effort of none. The session gets that answer as it
// came, and it is reported as an answer. The gateway refuses nothing, cuts nothing and goes on.
func TestARefusalOfTheProviderPasses(t *testing.T) {
	k := chatKind{"opencode", kindOpenRouter}
	var bad []chatRecord
	for _, r := range fromRecords(t, k).requests {
		if r.Status == 400 && slices.Equal(r.Body.Efforts, []string{"reasoning.effort = none"}) {
			bad = append(bad, r)
		}
	}
	if len(bad) != 1 {
		t.Fatalf("the records hold %d refused requests with an effort of none, want one", len(bad))
	}
	const said = `{"error":{"message":"made-up: this effort is not supported","code":400}}`
	server := standAt(t, "127.0.0.1", testAuthority.leaf("openrouter.ai"), func(w http.ResponseWriter, r *http.Request, b []byte) {
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(b, []byte(`"effort":"none"`)) {
			w.WriteHeader(400)
			io.WriteString(w, said)
			return
		}
		io.WriteString(w, `{"choices":[]}`)
	})
	port := freePort(t)
	cmd := command(build(t, ""), "127.0.0.1/32", port)
	cmd.Args = append(cmd.Args, "-lists", filepath.Join("..", "lists", k.String()+".json"))
	g := run(t, cmd, port)
	g.raw(`{"endpoint":{"kind":"openrouter","credential":"made-up-0123456789abcdef","strict":true}}`)
	g.send("addresses", []string{"127.0.0.1"})
	g.send("beat", true)
	g.next("ready")
	g.beats(200 * time.Millisecond)
	model, p := strings.TrimPrefix(bad[0].Body.Models[0], "model = "), "made-up-placeholder-"+strings.Repeat("0", 20)
	g.send("begin", map[string]any{"placeholder": p, "name": "a", "program": k.program, "models": []string{model}})
	g.begun("a")
	o := bad[0].bodies(t)[0]
	for _, effort := range []string{"none", "low"} {
		in(o, "reasoning")["effort"] = effort
		want, text := 400, said
		if effort == "low" {
			want, text = 200, `{"choices":[]}`
		}
		if r := g.post(p, "/api/v1/chat/completions", string(body(t, o))); r.status != want || r.body != text || r.err != nil {
			t.Errorf("effort %s: %d %q, %v; want %d %q", effort, r.status, r.body, r.err, want, text)
		}
		if a := g.next("answered"); a["status"] != float64(want) || a["refused"] != nil {
			t.Errorf("effort %s: answered %v", effort, a)
		}
	}
	if n := len(server.took()); n != 2 {
		t.Errorf("the provider took %d requests, want 2", n)
	}
}
