package main

import (
	"context"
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
	// chatFree are the places that the lists may name as free data. Every other text of R15's is a string, and no string
	// is ever looked into.
	chatFree = regexp.MustCompile(`^(tools\[\]<function>\.function\.parameters|messages\[\]\.tool_calls\[\]<function>\.function\.arguments)$`)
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
		if !chatFree.MatchString(place) {
			return fmt.Errorf("%s is not free data", place)
		}
	}
	for place := range p.types {
		if err := chatPlace(place); err != nil {
			return err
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
	}
	return closedName(dotted)
}

// CheckChat says whether the body of a request may pass, for a session that has the one model, as Check does.
func (l *Lists) CheckChat(ctx context.Context, model string, body []byte) *Refusal {
	return l.checkBody(ctx, pathChat, []string{model}, body)
}
