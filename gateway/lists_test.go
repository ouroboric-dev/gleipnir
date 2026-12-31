package gateway

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gleipnir/sandbox"
)

func TestLists(t *testing.T) {
	l, err := Load(listsFile)
	if err != nil {
		t.Fatalf("Load() = %v on the lists of the repository", err)
	}
	want := map[string]string{"opus": "claude-opus-5-5", "sonnet": "claude-sonnet-5-5"}
	if !reflect.DeepEqual(l.aliases, want) {
		t.Errorf("aliases = %v, want %v", l.aliases, want)
	}
	if want := []string{"claude-opus-5-5", "claude-sonnet-5", "claude-sonnet-5-5"}; !reflect.DeepEqual(l.models, want) {
		t.Errorf("full names = %v, want %v", l.models, want)
	}
}

// changed returns the repository's lists after change.
func changed(t *testing.T, change func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(listsFile, &m); err != nil {
		t.Fatal(err)
	}
	change(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func at(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		m = m[k].(map[string]any)
	}
	return m
}

func TestListsRefuse(t *testing.T) {
	if _, err := Load(changed(t, func(map[string]any) {})); err != nil {
		t.Fatalf("control: the lists written again do not load: %v", err)
	}
	const path = "/v1/messages"
	for name, b := range map[string][]byte{
		"a key in another letter case":  []byte(strings.Replace(string(listsFile), `"version":`, `"Version":`, 1)),
		"a kind in another letter case": []byte(strings.Replace(string(listsFile), `"fields":`, `"Fields":`, 1)),
		"an alias in another case":      changed(t, func(m map[string]any) { a := at(m, "aliases", "opus"); a["Origin"] = a["origin"]; delete(a, "origin") }),
		"an unknown key":                changed(t, func(m map[string]any) { m["extra"] = 1 }),
		"an unknown key of an alias":    changed(t, func(m map[string]any) { at(m, "aliases", "opus")["extra"] = 1 }),
		"an unknown kind of a path":     changed(t, func(m map[string]any) { at(m, "paths", path)["values"] = map[string]any{} }),
		"a kind missing":                changed(t, func(m map[string]any) { delete(at(m, "paths", path), "free") }),
		"an unknown path":               changed(t, func(m map[string]any) { at(m, "paths")["/v1/files"] = at(m, "paths", path) }),
		"an unknown part":               changed(t, func(m map[string]any) { at(m, "parts")["guess"] = "2.1.284" }),
		"a key twice":                   []byte(strings.Replace(string(listsFile), `"version":`, `"version": "2.1.284", "version":`, 1)),
		"a key twice, written escaped":  []byte(strings.Replace(string(listsFile), `"sonnet":`, `"\u006fpus": {"model": "x", "origin": "both"}, "sonnet":`, 1)),
		"two documents":                 []byte(string(listsFile) + "{}"),
		"not JSON":                      []byte("lists"),
		"a field with no origin":        changed(t, func(m map[string]any) { at(m, "paths", path, "fields")["model"] = "" }),
		"a beta value with no origin":   changed(t, func(m map[string]any) { at(m, "paths", path, "beta")["oauth-2025-04-20"] = nil }),
		"a type with no origin":         changed(t, func(m map[string]any) { at(m, "paths", path, "types", "system[]")["text"] = "guess" }),
		"an alias with no origin":       changed(t, func(m map[string]any) { delete(at(m, "aliases", "opus"), "origin") }),
		"a full name with no origin":    changed(t, func(m map[string]any) { at(m, "models")["claude-sonnet-5"] = true }),
		"the provider's part missing":   changed(t, func(m map[string]any) { delete(at(m, "parts"), "provider") }),
		"the stand-in's part missing":   changed(t, func(m map[string]any) { delete(at(m, "parts"), "stand-in") }),
		"a part of another version":     changed(t, func(m map[string]any) { at(m, "parts")["provider"] = "2.1.283" }),
		"no version":                    changed(t, func(m map[string]any) { delete(m, "version") }),
		"an empty version": changed(t, func(m map[string]any) {
			m["version"] = ""
			at(m, "parts")["provider"] = ""
			at(m, "parts")["stand-in"] = ""
		}),
		"an alias with no full name":   changed(t, func(m map[string]any) { at(m, "aliases", "opus")["model"] = "" }),
		"a list that is not an object": changed(t, func(m map[string]any) { at(m, "paths", path)["fields"] = []any{"model"} }),
	} {
		if l, err := Load(b); err == nil {
			t.Errorf("%s: Load() = %+v, want an error", name, l)
		}
	}
}

func TestModels(t *testing.T) {
	for name, want := range map[string]string{
		"sonnet": "claude-sonnet-5-5", "opus": "claude-opus-5-5",
		"claude-sonnet-5": "claude-sonnet-5", "claude-sonnet-5-5": "claude-sonnet-5-5", "claude-opus-5-5": "claude-opus-5-5",
	} {
		got, err := Models(name)
		if err != nil || !reflect.DeepEqual(got, []string{want}) {
			t.Errorf("Models(%q) = %v, %v; want [%s]", name, got, err, want)
		}
	}
	for _, name := range []string{"haiku", "claude-opus-4-1", "claude-sonnet-5[1m]", "Sonnet", "", "claude-sonnet"} {
		got, err := Models(name)
		if err == nil || got != nil {
			t.Errorf("Models(%q) = %v, %v; want an error", name, got, err)
			continue
		}
		for _, held := range []string{"opus", "sonnet", "claude-opus-5-5", "claude-sonnet-5", "claude-sonnet-5-5"} {
			if !strings.Contains(err.Error(), held) {
				t.Errorf("Models(%q): %v; the error names what the lists hold, %s among it", name, err, held)
			}
		}
	}
}

func TestTheListsNameThePinnedVersion(t *testing.T) {
	l, err := Load(listsFile)
	if err != nil {
		t.Fatal(err)
	}
	if l.version != sandbox.ClaudeCode {
		t.Errorf("the lists are for Claude Code %s and the sandbox pins %s: record again (scripts/ygg-gateway-record.sh of yggdrasil)", l.version, sandbox.ClaudeCode)
	}
	// The other two programs have a file for each kind of endpoint. TestTheListsAreOfTheRecords says which.
	pins, seen := map[string]string{"opencode": sandbox.OpenCode, "pi": sandbox.Pi}, map[string]bool{}
	for name, text := range listFiles() {
		var f struct{ Version, Program, Endpoint string }
		if err := json.Unmarshal([]byte(text), &f); err != nil {
			t.Fatal(err)
		}
		if name == "claude-code.json" {
			continue
		}
		if name != f.Program+"-"+f.Endpoint+".json" {
			t.Errorf("%s is for %s at %s", name, f.Program, f.Endpoint)
		}
		if f.Version != pins[f.Program] {
			t.Errorf("%s is for version %s and the sandbox pins %s: record again (scripts/ygg-gateway-record.sh of yggdrasil)", name, f.Version, pins[f.Program])
		}
		seen[f.Program] = true
	}
	if len(seen) != len(pins) {
		t.Errorf("there are lists for %v, want some for each of %v", seen, pins)
	}
}
