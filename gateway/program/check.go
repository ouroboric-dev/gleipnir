package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The kinds of a refusal.
const (
	notJSON   = "a body that is not the JSON it must be"
	wayOut    = "a way out"
	aPath     = "a path"
	aBeta     = "a value of anthropic-beta"
	aField    = "a field"
	aType     = "a type"
	missing   = "a block with no type at"
	tooSlow   = "a check that took too long"
	aModel    = "a model"
	notStrict = "a request without a setting that this strict run needs"
	aValue    = "a value at"
	aString   = "(a string)" // the lists' word for a place whose value may be a string
	aNull     = "(null)"     // for one that may be null where it also holds a list or an object
	noType    = "(no type)"  // and for a block that has no type
	maxNested = 128          // the recorded places go 8 deep; a tool's input and schema add their own
	// maxMembers is the most members of an object outside free data. An object of the recording has at most a dozen.
	maxMembers = 64
)

// Refusal says why a body does not pass.
type Refusal struct {
	Status int    // 400 for a body that is not such JSON, else 403
	Kind   string // what was refused
	Name   string // which: it may come from the session, so it is quoted wherever it is shown
	Note   string // what the gateway adds from its own knowledge, shown whole
	Lists  string // which lists refused
}

func (r *Refusal) Error() string {
	return fmt.Sprintf("ygg-gateway refused %s: %s (lists for %s)", r.Kind, strconv.Quote(r.Name)+r.Note, r.Lists)
}

// Check says whether the body of a request to path may pass, for a session that may ask for models. beta holds the
// values of the header anthropic-beta, each line of it as it came. A nil result passes; the body is then sent byte
// for byte. Method, query, headers, size, encoding and time are not its matter: who sends the body on sets
// content-type: application/json itself, so that no charset of the session makes the provider read another text than
// the one checked here, and bounds the time of the check.
//
// What it cannot place on the lists it refuses. A body that is not such JSON is refused as that; else a way out is
// named before anything else that the lists lack. It does not go down into a field or a type that the lists do not
// have, so its time grows with the size of the body alone: a key twice or a way out in there is not looked for, and
// the body is refused for the field or the type.
// The check ends when ctx does, and the body is then refused: who calls it gives it the time that a check may take.
func (l *Lists) Check(ctx context.Context, path string, beta, models []string, body []byte) *Refusal {
	p := l.paths[path]
	if p == nil {
		return l.refusal(403, aPath, path)
	}
	for _, line := range beta {
		for _, v := range strings.Split(line, ",") {
			// Of space and tab alone, as a header is: the value goes on as it came.
			if v = strings.Trim(v, " \t"); v != "" && !p.beta[v] {
				return l.refusal(403, aBeta, v)
			}
		}
	}
	return l.checkBody(ctx, path, models, body, nil)
}

func (l *Lists) refusal(status int, kind, name string) *Refusal {
	return &Refusal{Status: status, Kind: kind, Name: name, Lists: l.title()}
}

func (l *Lists) checkBody(ctx context.Context, path string, models []string, body []byte, c *chat) *Refusal {
	refusal := l.refusal
	late := func() *Refusal { return refusal(413, tooSlow, "the body") }
	switch {
	case !utf8.Valid(body):
		return refusal(400, notJSON, "bytes that are not UTF-8")
	case nesting(body) > maxNested:
		return refusal(400, notJSON, fmt.Sprintf("nested more than %d deep", maxNested))
	case !json.Valid(body):
		return refusal(400, notJSON, "not one JSON value")
	}
	if ctx.Err() != nil {
		return late()
	}
	w := &walker{ctx: ctx, l: l, p: l.paths[path], b: body, models: models, chat: c}
	at := w.space(0)
	if body[at] != '{' {
		return refusal(400, notJSON, "not an object")
	}
	w.object(at, "")
	switch {
	case ctx.Err() != nil:
		return late()
	case w.broken != "":
		return refusal(400, notJSON, w.broken)
	case w.out != "":
		return refusal(403, wayOut, w.out)
	case w.first != nil:
		w.first.Lists = l.title()
		return w.first
	case !w.model:
		return refusal(403, aModel, "no model")
	}
	return nil
}

// nesting returns how deep the lists and objects of b go, strings aside. It needs no valid JSON.
func nesting(b []byte) int {
	depth, deepest := 0, 0
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '"':
			i = stringEnd(b, i) - 1
		case '{', '[':
			depth++
			deepest = max(deepest, depth)
		case '}', ']':
			depth--
		}
	}
	return deepest
}

// stringEnd returns the position after the string that starts at i, or len(b) when it does not end.
func stringEnd(b []byte, i int) int {
	for j := i + 1; ; {
		q := bytes.IndexByte(b[j:], '"')
		if q < 0 {
			return len(b)
		}
		j += q + 1
		n := 0 // the backslashes before the quote
		for b[j-2-n] == '\\' {
			n++
		}
		if n%2 == 0 {
			return j
		}
	}
}

// walker goes through a body that json.Valid took, in place: it makes no copy of it. A block's type may come after
// its other fields, so it reads each object twice, once for its keys and its type and once for its values.
type walker struct {
	ctx    context.Context
	steps  int // the things read, to look at ctx from time to time
	l      *Lists
	p      *pathLists
	b      []byte
	models []string
	chat   *chat    // nil for claude
	model  bool     // the field model was there, with a name of the session
	broken string   // why the body is not the JSON it must be
	out    string   // the first way out
	first  *Refusal // the first other thing that the lists lack
}

// stop says whether to read no further: the body is broken already, or the check has had its time.
func (w *walker) stop() bool {
	w.steps++
	return w.broken != "" || w.steps%256 == 0 && w.ctx.Err() != nil
}

func (w *walker) refuse(kind, name string) {
	if w.first == nil {
		w.first = &Refusal{Status: 403, Kind: kind, Name: name}
	}
}

func (w *walker) way(name string) {
	if w.out == "" {
		w.out = name
	}
}

func (w *walker) space(i int) int {
	for i < len(w.b) && (w.b[i] == ' ' || w.b[i] == '\t' || w.b[i] == '\n' || w.b[i] == '\r') {
		i++
	}
	return i
}

// skip returns the position after the value that starts at i.
func (w *walker) skip(i int) int {
	depth := 0
	for ; i < len(w.b); i++ {
		switch w.b[i] {
		case '"':
			i = stringEnd(w.b, i) - 1
		case '{', '[':
			depth++
			continue
		case '}', ']':
			depth--
		case ',', ':', ' ', '\t', '\n', '\r':
			continue
		default: // a number, true, false or null
			for i+1 < len(w.b) && !ends(w.b[i+1]) {
				i++
			}
		}
		if depth == 0 {
			return i + 1
		}
	}
	return i
}

// ends says whether c ends a number, true, false or null.
func ends(c byte) bool {
	switch c {
	case ',', ']', '}', ' ', '\t', '\n', '\r':
		return true
	}
	return false
}

// text returns the string that starts at i, decoded, and whether there is one.
func (w *walker) text(i int) (string, bool) {
	if w.b[i] != '"' {
		return "", false
	}
	raw := w.b[i:stringEnd(w.b, i)]
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw[1 : len(raw)-1]), true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		w.broken = "a string that cannot be read"
		return "", false
	}
	return s, true
}

type member struct {
	key string
	at  int // where its value starts
}

// object checks the object that starts at i, at place.
func (w *walker) object(i int, place string) {
	var members []member
	seen := map[string]bool{}
	typeAt := -1
	for i = w.space(i + 1); w.b[i] != '}'; {
		key, _ := w.text(i)
		same := key
		if w.chat != nil {
			same = fold(key) // some servers read a key in any letter case
		}
		if seen[same] {
			w.broken = "a key twice: " + key
			return
		}
		seen[same] = true
		if len(members) == maxMembers {
			name := place
			if name == "" {
				name = "(the body)"
			}
			w.refuse(aField, fmt.Sprintf("%s (more than %d members)", name, maxMembers))
			return
		}
		i = w.space(w.space(stringEnd(w.b, i)) + 1) // past the colon
		members = append(members, member{key, i})
		if w.stop() {
			return
		}
		if key == "type" {
			typeAt = i
		}
		if i = w.space(w.skip(i)); w.b[i] == ',' {
			i = w.space(i + 1)
		}
	}
	at := place
	if place != "" {
		var listed bool
		if at, listed = w.typed(place, typeAt); !listed {
			return
		}
	}
	for _, m := range members {
		if w.stop() {
			return
		}
		w.field(place, at, m)
	}
}

// typed checks the type of the object at place, whose value starts at i (-1 for none), and returns the place that its
// fields are under. It returns false for a type that the lists do not have.
func (w *walker) typed(place string, i int) (string, bool) {
	known := w.p.types[place]
	if i < 0 {
		last := place[strings.LastIndexByte(place, '.')+1:]
		needs := len(known) > 0 || last == "tools[]" || last == "system[]" || last == "content[]" || last == "source" ||
			last == "tool_calls[]" || last == "reasoning_details[]"
		if w.chat != nil && closedChatType(place, noType) != "" {
			w.way("a tool with no type at " + place)
		}
		if needs && !known[noType] {
			w.refuse(missing, place)
		}
		return place, true
	}
	value, ok := w.text(i)
	if !ok {
		value = "(not a string)"
	}
	why := ""
	if w.chat != nil {
		why = closedChatType(place, value)
	} else {
		why = closedType(place, value)
	}
	if why != "" {
		w.way(why + " at " + place + " = " + value)
	}
	// A value that begins with "(" is one of the lists' own words, never a type.
	if strings.HasPrefix(value, "(") || !known[value] {
		w.refuse(aType, place+" = "+value)
		return "", false
	}
	return place + "<" + value + ">", true
}

// field checks one field of an object at place, whose fields are under at.
func (w *walker) field(place, at string, m member) {
	p := m.key
	if at != "" {
		p = at + "." + m.key
	}
	// A key with a mark of a place could pass for another field's: it is never on the lists.
	spelled := strings.ContainsAny(m.key, ".<>[]")
	if w.chat == nil && closedField(m.key) {
		w.way("the field " + p)
	}
	if w.chat != nil && p != "model" {
		if why := closedChatField(m.key); why != "" {
			w.way("the field " + p + ", " + why)
		}
	}
	listed := !spelled && w.p.fields[p]
	if !listed {
		w.refuse(aField, p)
	}
	if strings.Contains(strings.ToLower(m.key), "model") && !(place == "" && m.key == "model") {
		w.refuse(aModel, p)
	}
	// What is under a field that the lists do not have is skipped as one value. json.Valid took it with the rest.
	if !listed {
		return
	}
	if w.p.free[p] {
		if w.chat != nil {
			w.chatFree(p, m.at)
		}
		return
	}
	switch {
	case place == "" && m.key == "model":
		name, ok := w.text(m.at)
		if !ok || !slices.Contains(w.models, name) {
			first := w.first == nil
			w.refuse(aModel, "model = "+name)
			if first {
				w.first.Note = "; the session may ask for " + strings.Join(w.models, ", ")
			}
			return
		}
		if w.chat != nil && choosesModel(w.l.kind, name) {
			w.way("model = " + name)
		}
		w.model = true
		return
	case place == "messages[]" && m.key == "role":
		if role, ok := w.text(m.at); !ok || !w.l.roles[role] {
			w.refuse(aValue, p+" = "+role)
		}
	case place == "" && m.key == "stream":
		if c := w.b[m.at]; c != 't' && c != 'f' {
			w.refuse(aValue, p)
		}
	}
	if w.chat != nil {
		w.chatField(p, m.at)
		w.chatString(p, m.at)
	}
	w.value(m.at, p)
}

// value checks the value that starts at i, at the place p. A place that the lists hold something under takes what
// they hold: a list, an object, or a string where they say so. Any other place takes a plain value or an empty list.
func (w *walker) value(i int, p string) {
	list, object := w.p.list[p], w.p.object[p]
	switch w.b[i] {
	case '{':
		if !object {
			w.refuse(aValue, p+" (an object)")
		}
		w.object(i, p)
	case '[':
		i = w.space(i + 1)
		if !list && (object || w.b[i] != ']') {
			w.refuse(aValue, p+" (a list)")
		}
		for w.b[i] != ']' && !w.stop() {
			switch w.b[i] {
			case '{':
				w.object(i, p+"[]")
			case '[':
				w.refuse(aValue, p+" (a list in a list)")
			case '"':
				if w.chat != nil {
					w.chatString(p+"[]", i)
					if closedChatType(p+"[]", aString) != "" {
						w.way("a tool that is a word at " + p)
					}
				}
				if !w.p.types[p+"[]"][aString] {
					w.refuse(aValue, p+" (an element that is no object)")
				}
			default:
				w.refuse(aValue, p+" (an element that is no object)")
			}
			if i = w.space(w.skip(i)); w.b[i] == ',' {
				i = w.space(i + 1)
			}
		}
	case '"':
		if w.chat != nil && closedChatType(p, aString) != "" {
			w.way("a tool that is a word at " + p)
		}
		if (list || object) && !w.p.types[p][aString] {
			w.refuse(aValue, p+" (a string)")
		}
	default:
		if (list || object) && !(w.b[i] == 'n' && w.p.types[p][aNull]) {
			w.refuse(aValue, p+" (no list and no object)")
		}
	}
}
