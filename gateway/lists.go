// Package gateway is what starts the gateway of Claude Code, and knows its lists (change
// credential-gateway-claude-code). It gives the image the lists of the other programs too, which only the gateway's own
// program reads (change model-endpoints). The program that runs in the gateway's container is in program/: it has the
// standard library only and shares no code with this package, which is why both read the lists file.
package gateway

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

//go:embed lists/claude-code.json
var listsFile []byte

// recordedLists are the lists of every program: claude-code.json, and PROGRAM-KIND.json for each other program at each
// kind of endpoint whose recording is whole. A new file is in the image with no other change.
//
//go:embed lists/*.json
var recordedLists embed.FS

// listFiles returns the files of the lists by name.
func listFiles() map[string]string { return embedded(recordedLists, "lists") }

// Lists is what this package takes from a lists file: the version of the program, and the models.
type Lists struct {
	version string
	aliases map[string]string // the full name that each alias becomes
	models  []string          // the full names a role may give, sorted
}

// Models returns the full model names that a session of a role with the model name may ask for, by the lists of this
// build: an alias gives the full name it becomes, and a full name on the lists gives itself.
func Models(name string) ([]string, error) {
	l, err := Load(listsFile)
	if err != nil {
		return nil, err
	}
	return l.Models(name)
}

// Models is Models on these lists.
func (l *Lists) Models(name string) ([]string, error) {
	if full, ok := l.aliases[name]; ok {
		return []string{full}, nil
	}
	if slices.Contains(l.models, name) {
		return []string{name}, nil
	}
	return nil, fmt.Errorf("claude-code: the model %q is not on the lists of the gateway; they hold %s and %s", name,
		strings.Join(slices.Sorted(maps.Keys(l.aliases)), ", "), strings.Join(l.models, ", "))
}

// Load reads a lists file. It refuses an unknown key, a key twice, an entry with no origin, and a file whose two
// parts of the recording were not both made with its version.
func Load(b []byte) (*Lists, error) {
	l, err := load(b)
	if err != nil {
		return nil, fmt.Errorf("the lists of the gateway: %w", err)
	}
	return l, nil
}

func load(b []byte) (*Lists, error) {
	if err := noKeyTwice(b); err != nil {
		return nil, err
	}
	// Maps, not structs: encoding/json matches a struct's keys in any letter case.
	var file map[string]json.RawMessage
	var version string
	var parts, models map[string]string
	var aliases map[string]map[string]string
	var paths map[string]map[string]json.RawMessage
	if err := read(b, &file, "version", "parts", "aliases", "models", "paths"); err != nil {
		return nil, err
	}
	for key, into := range map[string]any{"version": &version, "parts": &parts, "aliases": &aliases, "models": &models, "paths": &paths} {
		if err := json.Unmarshal(file[key], into); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	if version == "" || len(parts) != 2 || parts["provider"] != version || parts["stand-in"] != version {
		return nil, errors.New("both parts of the recording, provider and stand-in, must be made with its version")
	}
	l := &Lists{version: version, aliases: map[string]string{}, models: slices.Sorted(maps.Keys(models))}
	origins := slices.Collect(maps.Values(models))
	for alias, a := range aliases {
		if len(a) != 2 || a["model"] == "" {
			return nil, fmt.Errorf("the alias %q must hold a full name and an origin, and nothing else", alias)
		}
		l.aliases[alias] = a["model"]
		origins = append(origins, a["origin"])
	}
	kinds := []string{"query", "headers", "beta", "fields", "types", "free"}
	for path, k := range paths {
		if path != "/v1/messages" && path != "/v1/messages/count_tokens" {
			return nil, fmt.Errorf("the path %q is not one the gateway passes", path)
		}
		if len(k) != len(kinds) {
			return nil, fmt.Errorf("the path %q must hold %s", path, strings.Join(kinds, ", "))
		}
		for _, kind := range kinds {
			var entries map[string]string
			var types map[string]map[string]string
			into := any(&entries)
			if kind == "types" {
				into = &types
			}
			if err := json.Unmarshal(k[kind], into); err != nil {
				return nil, fmt.Errorf("%s %s: %w", path, kind, err)
			}
			if entries == nil && types == nil {
				return nil, fmt.Errorf("the path %q lacks the list %s", path, kind)
			}
			origins = slices.AppendSeq(origins, maps.Values(entries))
			for _, values := range types {
				origins = slices.AppendSeq(origins, maps.Values(values))
			}
		}
	}
	for _, o := range origins {
		if o != "provider" && o != "stand-in" && o != "both" {
			return nil, fmt.Errorf("an entry has no origin (%q)", o)
		}
	}
	return l, nil
}

// read reads b into m, and refuses it unless m then has exactly the keys.
func read(b []byte, m *map[string]json.RawMessage, keys ...string) error {
	if err := json.Unmarshal(b, m); err != nil {
		return err
	}
	for _, k := range keys {
		if _, ok := (*m)[k]; !ok {
			return fmt.Errorf("the file has no %q", k)
		}
	}
	if len(*m) != len(keys) {
		return errors.New("the file has an unknown key")
	}
	return nil
}

// noKeyTwice refuses text that is not one JSON value, or that has an object with a key twice.
func noKeyTwice(b []byte) error {
	if !json.Valid(b) {
		return errors.New("not one JSON value")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	var value func() error
	value = func() error {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		switch t {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				key := k.(string)
				if seen[key] {
					return fmt.Errorf("the key %q is there twice", k)
				}
				seen[key] = true
				if err := value(); err != nil {
					return err
				}
			}
		case json.Delim('['):
			for dec.More() {
				if err := value(); err != nil {
					return err
				}
			}
		default:
			return nil
		}
		_, err = dec.Token()
		return err
	}
	if err := value(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("not one JSON value")
	}
	return nil
}
