package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// The two paths the gateway passes (R6).
const (
	pathMessages = "/v1/messages"
	pathCount    = "/v1/messages/count_tokens"
)

// Lists is what a session of one program may send to one kind of endpoint, by path.
type Lists struct {
	program, kind string
	version       string
	signed        bool            // the program sends signed reasoning back there; of openai alone
	roles         map[string]bool // of a message
	paths         map[string]*pathLists
}

// title says which lists these are.
func (l *Lists) title() string {
	if l.kind == kindClaude {
		return "Claude Code " + l.version
	}
	return l.program + " " + l.version + " at " + l.kind
}

// pathLists are the lists of one path. A place is written as the recorder writes it, such as
// messages[].content[]<tool_use>.input.
type pathLists struct {
	headers            map[string]bool // the request headers that are passed on, in lower case
	beta, fields, free map[string]bool
	types              map[string]map[string]bool
	list, object       map[string]bool // the places that hold a list, or an object, by what the lists hold under them
}

// Load reads a lists file. It refuses an unknown key, a key twice, an entry with no origin, a file whose two parts
// of the recording were not both made with its version, and lists that would open one of the ways out (R5).
func Load(b []byte) (*Lists, error) {
	l, err := parse(b)
	if err == nil {
		if l.kind == kindClaude {
			err = l.closed()
		} else {
			err = l.closedChat()
		}
	}
	if err != nil {
		return nil, fmt.Errorf("the lists: %w", err)
	}
	return l, nil
}

// keyed reads v as an object with exactly the keys, when keys are given.
func keyed(v any, what string, keys ...string) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is no object", what)
	}
	if len(keys) == 0 {
		return m, nil
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			return nil, fmt.Errorf("%s has no %q", what, k)
		}
	}
	if len(m) != len(keys) {
		return nil, fmt.Errorf("%s has an unknown key", what)
	}
	return m, nil
}

func origin(v any, what string) error {
	switch v {
	case "provider", "stand-in", "both":
		return nil
	}
	return fmt.Errorf("%s has no origin", what)
}

// entries reads an object whose values are all origins, and returns its keys.
func entries(v any, what string) (map[string]bool, error) {
	m, err := keyed(v, what)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for k, o := range m {
		if err := origin(o, what+" "+k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, nil
}

// parse reads the shape of a lists file. Only Load may give its result to a session.
func parse(b []byte) (*Lists, error) {
	v, err := strict(b)
	if err != nil {
		return nil, err
	}
	if m, _ := v.(map[string]any); m["program"] != nil {
		return parseChat(m)
	}
	file, err := keyed(v, "the file", "version", "parts", "aliases", "models", "paths")
	if err != nil {
		return nil, err
	}
	l := &Lists{program: "claude-code", kind: kindClaude, roles: map[string]bool{"user": true, "assistant": true, "system": true}, paths: map[string]*pathLists{}}
	if err := l.versions(file); err != nil {
		return nil, err
	}
	aliases, err := keyed(file["aliases"], "aliases")
	if err != nil {
		return nil, err
	}
	for name, v := range aliases {
		a, err := keyed(v, "the alias "+name, "model", "origin")
		if err != nil {
			return nil, err
		}
		if s, _ := a["model"].(string); s == "" {
			return nil, fmt.Errorf("the alias %s has no full name", name)
		}
		if err := origin(a["origin"], "the alias "+name); err != nil {
			return nil, err
		}
	}
	if _, err := entries(file["models"], "models"); err != nil {
		return nil, err
	}
	paths, err := keyed(file["paths"], "paths")
	if err != nil {
		return nil, err
	}
	for path, v := range paths {
		if path != pathMessages && path != pathCount {
			return nil, fmt.Errorf("the path %s is not one the gateway passes", path)
		}
		kinds, err := keyed(v, path, "query", "headers", "beta", "fields", "types", "free")
		if err != nil {
			return nil, err
		}
		if l.paths[path], err = readPath(kinds, path, "query", "headers", "beta", "fields", "free"); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// versions reads the version of the program, and refuses a file whose two parts were not both made with it.
func (l *Lists) versions(file map[string]any) error {
	l.version, _ = file["version"].(string)
	parts, err := keyed(file["parts"], "parts", "provider", "stand-in")
	if err != nil {
		return err
	}
	if l.version == "" || parts["provider"] != l.version || parts["stand-in"] != l.version {
		return errors.New("both parts of the recording must be made with its version")
	}
	return nil
}

// readPath reads the lists of one path: the kinds, and the types.
func readPath(from map[string]any, path string, kinds ...string) (*pathLists, error) {
	sets := map[string]map[string]bool{}
	var err error
	for _, kind := range kinds {
		if sets[kind], err = entries(from[kind], path+" "+kind); err != nil {
			return nil, err
		}
	}
	p := &pathLists{headers: sets["headers"], beta: sets["beta"], fields: sets["fields"], free: sets["free"],
		types: map[string]map[string]bool{}, list: map[string]bool{}, object: map[string]bool{}}
	types, err := keyed(from["types"], path+" types")
	if err != nil {
		return nil, err
	}
	for place, v := range types {
		if p.types[place], err = entries(v, path+" "+place); err != nil {
			return nil, err
		}
	}
	p.shape()
	return p, nil
}

// shape works out which places hold a list or an object.
func (p *pathLists) shape() {
	under := func(place string) {
		for i := 0; i < len(place); i++ {
			switch {
			case strings.HasPrefix(place[i:], "[]"):
				p.list[place[:i]] = true
			case place[i] == '.':
				p.object[place[:i]] = true
			case place[i] == '<':
				p.object[place[:i]] = true
				if end := strings.IndexByte(place[i:], '>'); end > 0 {
					i += end
				}
			}
		}
	}
	for f := range p.fields {
		under(f)
	}
	for place, values := range p.types {
		under(place)
		for value := range values {
			if value != aString && value != aNull {
				p.object[place] = true
			}
		}
	}
}

// freeData are the only places the lists may name as free data (R6): the input of a tool_use in a content, and the
// schema of a tool.
var freeData = regexp.MustCompile(`^((.*\.)?content\[\]<tool_use>\.input|tools\[\]\.input_schema)$`)

var marks = regexp.MustCompile(`<[^>]*>|\[\]`)

// closed refuses lists that would open a way out, or name a model outside the field model.
func (l *Lists) closed() error {
	for path, p := range l.paths {
		for _, set := range []map[string]bool{p.fields, p.free} {
			for key := range set {
				if err := closedName(marks.ReplaceAllString(key, "")); err != nil {
					return fmt.Errorf("%s %s: %w", path, key, err)
				}
			}
		}
		for key := range p.free {
			if !freeData.MatchString(key) {
				return fmt.Errorf("%s: %s is not free data", path, key)
			}
		}
		for place, values := range p.types {
			if err := closedName(marks.ReplaceAllString(place, "")); err != nil {
				return fmt.Errorf("%s %s: %w", path, place, err)
			}
			for value := range values {
				if why := closedType(place, value); why != "" {
					return fmt.Errorf("%s %s = %s is a way out: %s", path, place, value, why)
				}
			}
		}
	}
	return nil
}

func closedName(dotted string) error {
	names := strings.Split(dotted, ".")
	for _, name := range names {
		if closedField(name) {
			return fmt.Errorf("the field %s is a way out", name)
		}
		if strings.Contains(strings.ToLower(name), "model") && dotted != "model" {
			return fmt.Errorf("only the field model may name a model, not %s", name)
		}
	}
	return nil
}

// closedField says whether a field of this name is a way out, whatever the lists say.
func closedField(name string) bool {
	return strings.EqualFold(name, "container") || strings.EqualFold(name, "mcp_servers")
}

// closedType says why an object of the type value at place is a way out, whatever the lists say: "" when it is not.
func closedType(place, value string) string {
	last := strings.ToLower(place[strings.LastIndexByte(place, '.')+1:])
	switch {
	case last == "tools[]" && value != "custom" && value != noType:
		return "a tool that the provider runs"
	case strings.TrimSuffix(last, "[]") == "source" && (strings.EqualFold(value, "url") || strings.EqualFold(value, "file")):
		return "a source of type " + strings.ToLower(value)
	}
	return ""
}

// strict reads one JSON value and refuses a key twice.
func strict(b []byte) (any, error) {
	if !json.Valid(b) {
		return nil, errors.New("not one JSON value")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // a number stays as it was written
	var value func() (any, error)
	value = func() (any, error) {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var out any
		switch t {
		case json.Delim('{'):
			m := map[string]any{}
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key := k.(string)
				if _, ok := m[key]; ok {
					return nil, fmt.Errorf("the key %q is there twice", key)
				}
				if m[key], err = value(); err != nil {
					return nil, err
				}
			}
			out = m
		case json.Delim('['):
			list := []any{}
			for dec.More() {
				e, err := value()
				if err != nil {
					return nil, err
				}
				list = append(list, e)
			}
			out = list
		default:
			return t, nil
		}
		_, err = dec.Token()
		return out, err
	}
	v, err := value()
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("not one JSON value")
	}
	return v, nil
}
