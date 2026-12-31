package main

import (
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The kinds of an endpoint. A gateway serves one: claude and openrouter, whose addresses the program knows, or one of
// the operator's own.
const (
	kindClaude     = "claude"
	kindOpenRouter = "openrouter"
	kindOwn        = "own"
)

// endpoint is where the requests go and with what. The first line gives it, once.
type endpoint struct {
	kind       string
	credential string // "" for none
	strict     bool   // the run is strict
	socket     bool   // it is reached through socketFile, and not by an address

	scheme, name, port string
	path               string // up to the part that the protocol adds; "" or with a slash before it and none after it
}

// known holds the two addresses that the program has. No flag, variable or line changes them.
var known = map[string]endpoint{
	kindClaude:     {scheme: "https", name: "api.anthropic.com", port: "443"},
	kindOpenRouter: {scheme: "https", name: "openrouter.ai", port: "443", path: "/api/v1"},
}

// socketFile is where the container has the socket of a server on the operator's machine.
const socketFile = "/endpoint.sock"

// programs are the agents that a session at an endpoint of the kind can run.
var programs = map[string][]string{
	kindClaude:     {"claude-code"},
	kindOpenRouter: {"opencode", "pi"},
	kindOwn:        {"opencode", "pi"},
}

// An address is taken in one form alone, the one that Gungnir gives a url of the config. So a name that is one of the
// known ones is found by comparing it, and no two readers take an address for two different ones.
var (
	hostName    = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?(\.[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?)*$`)
	numberAtEnd = regexp.MustCompile(`(^|\.)([0-9]+|0x[0-9a-f]*)$`) // some read such a name as an IPv4 address
	basePath    = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)*$`)
)

func isHost(s string) bool {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Is4() // addresses are IPv4
	}
	return len(s) <= 253 && hostName.MatchString(s) && !numberAtEnd.MatchString(s)
}

func isPath(s string) bool {
	segments := strings.Split(s, "/")
	return basePath.MatchString(s) && !slices.Contains(segments, ".") && !slices.Contains(segments, "..")
}

// readEndpoint reads the value of the first line, and returns the reason when it is wrong.
func readEndpoint(v any) (*endpoint, string) {
	m, _ := v.(map[string]any)
	kind, _ := m["kind"].(string)
	_, address := m["address"]
	_, socket := m["socket"]
	keys := []string{"kind", "credential", "strict"}
	e, isKnown := known[kind]
	switch {
	case isKnown && (address || socket):
		return nil, knownAddress
	case isKnown:
	case kind != kindOwn:
		return nil, badFirst
	case socket:
		keys = append(keys, "socket")
	default:
		keys = append(keys, "address")
	}
	if _, err := keyed(v, "endpoint", keys...); err != nil {
		return nil, badFirst
	}
	e.kind = kind
	var ok bool
	if e.strict, ok = m["strict"].(bool); !ok {
		return nil, badFirst
	}
	// null says that there is none, which holds for an own endpoint alone.
	if m["credential"] != nil || isKnown {
		if e.credential, ok = m["credential"].(string); !ok || !isToken(e.credential) {
			return nil, badToken
		}
	}
	switch {
	case isKnown:
		return &e, ""
	case socket:
		at, err := keyed(m["socket"], "socket", "path")
		if e.path, ok = at["path"].(string); err != nil || !ok || !isPath(e.path) {
			return nil, badAddress
		}
		// The name is what the server reads in the header host.
		e.socket, e.scheme, e.name, e.port = true, "http", "localhost", "80"
		return &e, ""
	}
	at, err := keyed(m["address"], "address", "scheme", "name", "port", "path")
	if err != nil {
		return nil, badAddress
	}
	var okName, okPath bool
	e.scheme, _ = at["scheme"].(string)
	e.name, okName = at["name"].(string)
	e.path, okPath = at["path"].(string)
	number, _ := at["port"].(json.Number)
	e.port = number.String()
	port, _ := strconv.Atoi(e.port)
	switch {
	case e.scheme != "https" && e.scheme != "http", !okName || !isHost(e.name), !okPath || !isPath(e.path),
		port < 1 || port > 65535 || strconv.Itoa(port) != e.port:
		return nil, badAddress
	case e.name == known[kindClaude].name || e.name == known[kindOpenRouter].name:
		return nil, knownAddress // also at another port
	case e.scheme == "http" && (e.credential != "" || e.strict):
		return nil, plainAddress
	}
	return &e, ""
}

// base is the endpoint's address as the start of a URL. A port that the scheme implies is left out, as clients do.
func (e *endpoint) base() string {
	host := net.JoinHostPort(e.name, e.port)
	if e.port == map[string]string{"https": "443", "http": "80"}[e.scheme] {
		host = e.name
	}
	return e.scheme + "://" + host + e.path
}
