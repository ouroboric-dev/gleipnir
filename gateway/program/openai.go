package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// The protocol of openai, at openrouter and at an endpoint of the operator's own (R15): one path below the endpoint's,
// and one list for each program at each of the two kinds.

// pathChat is what the protocol adds to the endpoint's path.
const pathChat = "/chat/completions"

// parseChat reads the lists of a program at a kind of endpoint. Only Load may give its result to a session.
//
//	version           the program's version, with which both parts were recorded
//	program           opencode or pi
//	endpoint          openrouter or own: the kind
//	parts             the version of each part: provider, which is OpenRouter or a real server, and stand-in
//	signed_reasoning  whether the program sends signed reasoning back there
//	roles, headers, fields, free
//	                  names, each with its origin: provider, stand-in or both
//	types             by place, the types that were seen there, each with its origin. "(a string)" and "(null)" are for a
//	                  place that also holds a list or an object, and "(a string)" at a place that ends in [] for a list of
//	                  strings.
func parseChat(file map[string]any) (*Lists, error) {
	if _, err := keyed(file, "the file", "version", "program", "endpoint", "parts", "signed_reasoning", "roles", "headers", "fields", "types", "free"); err != nil {
		return nil, err
	}
	l := &Lists{}
	var ok bool
	l.program, _ = file["program"].(string)
	l.kind, _ = file["endpoint"].(string)
	if (l.program != "opencode" && l.program != "pi") || (l.kind != kindOpenRouter && l.kind != kindOwn) {
		return nil, errors.New("they are for no program at a kind of endpoint")
	}
	if err := l.versions(file); err != nil {
		return nil, err
	}
	if l.signed, ok = file["signed_reasoning"].(bool); !ok {
		return nil, errors.New("they do not say whether signed reasoning is sent back")
	}
	p, err := readPath(file, pathChat, "headers", "fields", "free")
	if err != nil {
		return nil, err
	}
	l.paths = map[string]*pathLists{pathChat: p}
	if l.roles, err = entries(file["roles"], "roles"); err != nil {
		return nil, err
	}
	return l, nil
}

var (
	chatRole = regexp.MustCompile(`^(system|developer|user|assistant|tool)$`)
	// chatName is a field's name, with no letter that another reader could take for another one.
	chatName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// chatFreeData are the places that the lists may name as free data. Every other text of R15's is a string, and no string
	// is ever looked into.
	chatFreeData = regexp.MustCompile(`^(tools\[\]<function>\.function\.parameters|messages\[\]\.tool_calls\[\]<function>\.function\.arguments)$`)
)

// closedChat refuses lists that would open what R15 closes.
func (l *Lists) closedChat() error {
	for role := range l.roles {
		if !chatRole.MatchString(role) {
			return fmt.Errorf("%s is no role", role)
		}
	}
	p := l.paths[pathChat]
	for _, set := range []map[string]bool{p.fields, p.free} {
		for place := range set {
			if err := chatPlace(place); err != nil {
				return err
			}
		}
	}
	for place := range p.free {
		if !chatFreeData.MatchString(place) {
			return fmt.Errorf("%s is not free data", place)
		}
	}
	for place, values := range p.types {
		if err := chatPlace(place); err != nil {
			return err
		}
		for value := range values {
			if why := closedChatType(place, value); why != "" {
				return fmt.Errorf("%s = %s is a way out: %s", place, value, why)
			}
		}
	}
	return nil
}

func chatPlace(place string) error {
	dotted := marks.ReplaceAllString(place, "")
	for _, name := range strings.Split(dotted, ".") {
		if !chatName.MatchString(name) {
			return fmt.Errorf("%s holds a name that is none", place)
		}
		if why := closedChatField(name); why != "" {
			return fmt.Errorf("%s is a way out: %s", place, why)
		}
	}
	return closedName(dotted)
}

// fold gives the names that a reader in any letter case takes for the same one the same form, and bare also those that
// differ in how their words are joined, such as web_search and webSearch.
func fold(name string) string {
	if !strings.ContainsFunc(name, func(r rune) bool { return r >= 'A' && r <= 'Z' || r > '~' }) {
		return name
	}
	return strings.ToLower(strings.ToUpper(name))
}

var joints = strings.NewReplacer("_", "", "-", "", " ", "")

func bare(name string) string { return joints.Replace(fold(name)) }

// spelled are the names that the check goes by. In another spelling the check would not know them, and a server might.
var spelled = map[string]string{}

func init() {
	for _, name := range []string{"messages", "role", "content", "type", "text", "stream", "tools", "tool_calls", "tool_choice", "reasoning", "effort",
		"provider", "data_collection", "zdr", "allow_fallbacks"} {
		spelled[bare(name)] = name
	}
}

// closedChatField says why a field of this name is a way out, whatever the lists say: "" when it is not. A field that
// names a model is refused beside it (closedName).
func closedChatField(name string) string {
	if spelled[name] == name { // most fields of a body are one of these
		return ""
	}
	p := bare(name)
	if right, ok := spelled[p]; ok {
		if name != right {
			return "another spelling of " + right
		}
		return ""
	}
	switch p {
	case "route", "routes", "router", "routing", "preset", "presets":
		return "a route to other models"
	case "container", "mcpservers":
		return "what the provider runs"
	case "extrabody", "provideroptions":
		return "fields for the provider that nobody checks"
	}
	for _, part := range []struct{ holds, why string }{
		{"model", "a name of another model"}, {"fallback", "a route to other models"}, {"plugin", "what the provider runs"}, {"search", "what the provider runs"},
	} {
		if strings.Contains(p, part.holds) && name != "model" {
			return part.why
		}
	}
	return ""
}

// closedChatType says why an object of the type value at place is a way out, whatever the lists say. The two words for a
// string and for no type count too: a tool is an object, and says that it is a function.
func closedChatType(place, value string) string {
	last := place[strings.LastIndexByte(place, '.')+1:]
	name := bare(strings.TrimSuffix(last, "[]"))
	tools := strings.HasSuffix(name, "tools") || name == "functions" || name == "toolchoice" && strings.HasSuffix(last, "[]")
	call := name == "toolcalls" || name == "toolchoice" // which can be a word, or an object with no type
	switch {
	case !tools && !call, value == "function", !tools && (value == aString || value == noType || value == aNull):
		return ""
	}
	return "a tool that is no function"
}

// choosesModel says whether a provider reads the model's name as a choice of its own, or as a search of the web beside
// the model. Every name under openrouter/ at OpenRouter is a router, or a model whose maker is not told.
func choosesModel(kind, name string) bool {
	name = strings.TrimLeft(strings.ToLower(name), "~") // which marks a name that moves
	return name == "auto" || name == "openrouter/auto" || strings.Contains(name, "@preset/") || strings.Contains(name+":", ":online:") ||
		kind == kindOpenRouter && strings.HasPrefix(name, "openrouter/")
}

// linked finds the fields that hold a picture, a sound or a file, or the address of one.
var linked = regexp.MustCompile(`((url|uri)s?|^(src|href|path|link|attachment)s?|^(input)?(image|file|document|audio|video|picture|media)(s|data|ids?)?)$`)

// textFields are the fields of a part of a content whose string is a text, which may hold an address.
var textFields = map[string]bool{"text": true, "refusal": true, "thinking": true, "signature": true}

// chat is what the check of a body of openai keeps, beside what the lists hold.
type chat struct {
	places  map[string]chatPlaceKind // what was worked out for a place that is on the lists: a body has many of the same
	efforts []effort
	strict  map[string]bool // the settings of a strict run that were there
}

// chatPlaceKind says what the string at a place may be.
type chatPlaceKind struct{ effort, link, media bool }

type effort struct{ place, word string }

// strictly are the settings of OpenRouter that a strict run needs, each with its value as JSON.
var strictly = []struct{ name, value string }{{"data_collection", `"deny"`}, {"zdr", "true"}, {"allow_fallbacks", "false"}}

// chatField looks at a field that is on the lists, at the place p, whose value starts at i.
func (w *walker) chatField(p string, i int) {
	if w.chatKind(p).effort {
		word, ok := w.text(i)
		if !ok {
			w.refuse(aValue, p+" (no string)")
			return
		}
		w.chat.efforts = append(w.chat.efforts, effort{p, word})
	}
	for _, s := range strictly {
		if p == "provider."+s.name && string(w.b[i:w.skip(i)]) == s.value {
			w.chat.strict[s.name] = true
		}
	}
}

// chatFree looks at free data, whose value starts at i, for its kind alone: both programs send the arguments of a call as
// a text and the schema of a tool as an object.
func (w *walker) chatFree(p string, i int) {
	first, kind := byte('{'), "object"
	if strings.HasSuffix(p, ".arguments") {
		first, kind = '"', "string"
	}
	if w.b[i] != first {
		w.refuse(aValue, p+" (no "+kind+")")
	}
}

// chatString looks at a string at the place p, which starts at i. A picture or a file comes with the request, as data:,
// and never as an address. In a part of a content that is no text, no string is an address, whatever its field is called.
func (w *walker) chatString(p string, i int) {
	if w.b[i] != '"' || bytes.HasPrefix(w.b[i:], []byte(`"data:`)) {
		return
	}
	k := w.chatKind(p)
	if !k.link && !k.media {
		return
	}
	if text, _ := w.text(i); !strings.HasPrefix(text, "data:") && (k.link || strings.Contains(text, "://") || k.media && leads(p, text)) {
		w.way("a picture or a file that is not data: at " + p)
	}
}

// scheme is the start of an address, also one that has a slash less than it should.
var scheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// leads says whether a string of a part that is no text is an address or a path. The name of a file may look like one,
// and so may the bytes of a sound in base64, which can begin with a slash.
func leads(p, text string) bool {
	switch bare(p[strings.LastIndexByte(p, '.')+1:]) {
	case "filename":
		return false
	case "data":
		if _, err := base64.StdEncoding.DecodeString(text); err == nil {
			return false
		}
	}
	text = strings.TrimLeftFunc(text, func(r rune) bool { return r <= ' ' })
	return scheme.MatchString(text) || strings.HasPrefix(text, "/") || strings.HasPrefix(text, `\`)
}

func (w *walker) chatKind(p string) chatPlaceKind {
	k, ok := w.chat.places[p]
	if ok {
		return k
	}
	name := bare(strings.TrimSuffix(p[strings.LastIndexByte(p, '.')+1:], "[]"))
	k.effort = name == "effort" || name == "reasoningeffort"
	k.link = linked.MatchString(name)
	if part := strings.LastIndex(p, "content[]"); part >= 0 && !textFields[name] {
		in := p[part+len("content[]"):]
		k.media = in != "" && !strings.HasPrefix(in, "<text>")
	}
	w.chat.places[p] = k
	return k
}

// chatRefusal is what the whole body is refused for, once each field of it is on the lists.
func (l *Lists) chatRefusal(c *chat, strict bool) *Refusal {
	for _, e := range c.efforts {
		if first := c.efforts[0]; e.word != first.word {
			return l.refusal(403, aValue, first.place+" = "+first.word+" and "+e.place+" = "+e.word)
		}
	}
	for _, s := range strictly {
		if strict && l.kind == kindOpenRouter && !c.strict[s.name] {
			r := l.refusal(403, notStrict, "provider."+s.name)
			r.Note = " must be " + s.value
			return r
		}
	}
	return nil
}

// CheckChat says whether the body of a request may pass, for a session that has the one model, as Check does. In a
// strict run a request to OpenRouter needs the settings of one.
func (l *Lists) CheckChat(ctx context.Context, strict bool, model string, body []byte) *Refusal {
	c := &chat{places: map[string]chatPlaceKind{}, strict: map[string]bool{}}
	if r := l.checkBody(ctx, pathChat, []string{model}, body, c); r != nil {
		return r
	}
	return l.chatRefusal(c, strict)
}
