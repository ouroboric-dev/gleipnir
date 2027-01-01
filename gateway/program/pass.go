package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxBody     = 32 << 20 // of one body, and of all that are held for one session
	maxRequests = 4        // of one session at once
	bodyTime    = 60 * time.Second
	checkTime   = 30 * time.Second
	errorBytes  = 64 << 10 // of the provider's error that are read for its type
)

// The kinds of the refusals that are not the check's (check.go).
const (
	anAuthorization = "the authorization of this request"
	aRequest        = "a method, path or query"
	anEncoding      = "an encoding"
	noLists         = "a program that has no lists here"
	signedBefore    = "a request after signed reasoning, which its program would not send back"
	anUpgrade       = "an upgrade"
	aLargeBody      = "a body over 32 MiB"
	aSlowBody       = "a body that took more than 60 seconds"
	tooMany         = "a request past what a session may have open"
)

// ServeHTTP passes a request of a live session to the provider, or refuses it. The order is: the placeholder, the
// method and path, the limits, and only then the body.
func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := r.Context().Value(connKey{}).(net.Conn)
	// HEAD /api/hello is what the program sends with no credential. It gets 401 and is never named.
	claude := g.endpoint.kind == kindClaude
	hello := claude && r.Method == http.MethodHead && r.RequestURI == "/api/hello"
	s := g.take(r.Header.Values("Authorization"), c)
	program := "claude-code"
	if !claude {
		program = "" // which it is, only a session says
	}
	if s != nil {
		program = s.program
	}
	lists := g.listsOf(program)
	version := "" // says which lists refused
	if lists != nil {
		version = " (lists for " + lists.title() + ")"
	}
	if s == nil {
		// Nothing of the body is read, also not to throw it away before the connection closes.
		http.NewResponseController(w).SetReadDeadline(time.Unix(1, 0))
		if !hello {
			path, _, _ := strings.Cut(r.RequestURI, "?")
			g.report("refused", answer{Path: g.shown(path), Status: 401, Kind: anAuthorization})
		}
		g.refuse(w, http.StatusUnauthorized, "ygg-gateway refused "+anAuthorization+version)
		return
	}
	defer g.release(s, c)
	path := ""
	if claude {
		for _, p := range []string{pathMessages, pathCount} {
			if r.Method == http.MethodPost && r.RequestURI == p+"?beta=true" && lists != nil && lists.paths[p] != nil {
				path = p
			}
		}
	} else if r.Method == http.MethodPost && r.RequestURI == g.endpoint.path+pathChat {
		path = pathChat
	}
	// deny refuses a request, of which nothing goes to the provider. name came from the session.
	deny := func(status int, kind, name, note string) {
		at := path
		if at == "" {
			p, _, _ := strings.Cut(r.RequestURI, "?")
			at = g.shown(p)
		}
		what := g.shown(name)
		a := answer{Name: s.name, Path: at, Status: status, Kind: kind, Refused: what + note}
		g.note(s, a, true)
		g.report("refused", a)
		text := "ygg-gateway refused " + kind
		if what != "" {
			text += `: "` + what + `"`
		}
		http.NewResponseController(w).SetReadDeadline(time.Unix(1, 0))
		g.refuse(w, status, text+note+version)
	}
	upgrade := r.Header.Get("Upgrade")
	for _, v := range r.Header.Values("Connection") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") && upgrade == "" {
				upgrade = v
			}
		}
	}
	encoding := strings.Join(r.Header.Values("Content-Encoding"), ", ")
	switch {
	case hello:
		g.note(s, answer{Name: s.name, Path: "/api/hello", Status: 401}, false)
		http.NewResponseController(w).SetReadDeadline(time.Unix(1, 0))
		g.refuse(w, http.StatusUnauthorized, "ygg-gateway refused "+anAuthorization+version)
		return
	case path == "":
		deny(403, aRequest, r.Method+" "+r.RequestURI, "")
		return
	case lists == nil:
		deny(403, noLists, s.program, "")
		return
	case g.hadSigned(s):
		deny(403, signedBefore, "", "")
		return
	case upgrade != "":
		deny(403, anUpgrade, upgrade, "")
		return
	case encoding != "" && !strings.EqualFold(encoding, "identity"):
		deny(403, anEncoding, encoding, "")
		return
	case r.ContentLength > maxBody:
		deny(413, aLargeBody, "", "")
		return
	}
	size := r.ContentLength
	if size < 0 {
		size = maxBody // a body that does not say its size counts as the largest
	}
	if !g.reserve(s, size) {
		deny(503, tooMany, "", "")
		return
	}
	defer g.unreserve(s, size)
	body, err := readBody(w, r)
	var large *http.MaxBytesError
	switch {
	case s.ctx.Err() != nil:
		panic(http.ErrAbortHandler)
	case errors.As(err, &large):
		deny(413, aLargeBody, "", "")
		return
	case errors.Is(err, os.ErrDeadlineExceeded):
		deny(408, aSlowBody, "", "")
		return
	case err != nil: // the sender is gone
		panic(http.ErrAbortHandler)
	}
	// The request to the provider ends with the session, and with the sender's connection.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	checking, done := context.WithTimeout(ctx, shorten(checkOverride, checkTime))
	var refusal *Refusal
	if claude {
		refusal = lists.Check(checking, path, r.Header.Values("Anthropic-Beta"), s.models, body)
	} else {
		refusal = lists.CheckChat(checking, g.endpoint.strict, s.models[0], body)
	}
	done()
	switch {
	case s.ctx.Err() != nil || ctx.Err() != nil:
		panic(http.ErrAbortHandler) // ended: the credential is added to nothing of this session any more
	case refusal != nil && refusal.Kind == tooSlow:
		deny(413, tooSlow, "", "")
		return
	case refusal != nil:
		deny(refusal.Status, refusal.Kind, refusal.Name, refusal.Note)
		return
	}
	g.pass(ctx, w, r, s, path, body)
}

func (g *gateway) reserve(s *session, size int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s.requests >= maxRequests || s.held+size > maxBody {
		return false
	}
	s.requests++
	s.held += size
	return true
}

func (g *gateway) unreserve(s *session, size int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s.requests--
	s.held -= size
}

// readBody reads the body in the time that it may take. It takes no more memory than the body's size when that is said.
func readBody(w http.ResponseWriter, r *http.Request) (body []byte, err error) {
	control := http.NewResponseController(w)
	control.SetReadDeadline(time.Now().Add(shorten(bodyOverride, bodyTime)))
	if r.ContentLength >= 0 {
		body = make([]byte, r.ContentLength)
		_, err = io.ReadFull(r.Body, body)
	} else {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	}
	if err == nil {
		control.SetReadDeadline(time.Time{})
	}
	return body, err
}

// ownHeaders are the headers that the gateway drops or makes itself, whatever the lists say.
var ownHeaders = []string{"authorization", "x-api-key", "proxy-authorization", "cookie", "host", "content-type", "content-length", "connection",
	"accept-encoding",
	"idempotency-key", "x-idempotency-key"} // with which Go would send a request twice when a connection breaks

// hopHeaders belong to one connection, so the provider's are not the session's.
var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// request makes a request to the endpoint with its credential, when it has one. It is the one place that the
// credential goes to. target is what the protocol adds to the endpoint's path, with its query.
func (g *gateway) request(ctx context.Context, target string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint.base()+target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if g.endpoint.credential != "" {
		req.Header.Set("Authorization", "Bearer "+g.endpoint.credential)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity") // the check of an answer reads it
	return req, nil
}

// oauth is the value of anthropic-beta that a subscription's token is used with, as the lists of path hold it.
func (l *Lists) oauth(path string) string {
	var out []string
	if p := l.paths[path]; p != nil {
		for v := range p.beta {
			if strings.HasPrefix(v, "oauth-") {
				out = append(out, v)
			}
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// pass sends the checked body to the provider, and the answer to the session.
//
// It reports a request to claude as "answered" when its status comes, and as "cut" too when the answer then broke. A
// request to openai that was sent gives one line, when all is over: "cut" for an answer that is not whole or may not
// pass, else "answered", also when the session ended or went away before the answer did.
func (g *gateway) pass(ctx context.Context, w http.ResponseWriter, r *http.Request, s *session, path string, body []byte) {
	var said struct{ Model string }
	json.Unmarshal(body, &said) // the check took it: the model is one of the session's
	a := answer{Name: s.name, Path: path, Model: said.Model}
	claude, lists, target := g.endpoint.kind == kindClaude, g.listsOf(s.program), path
	begun := false // the session has the status
	var sent atomic.Bool
	var figures *account
	if !claude {
		figures = &account{signed: func() {
			if !lists.signed {
				g.sawSigned(s)
			}
		}}
	}
	// over reports a request of openai.
	over := func(kind string, whole bool) {
		if !sent.Load() {
			if kind == "cut" {
				g.report(kind, a) // no connection was made
			}
			return
		}
		a.Size, a.Spent, a.Failed = len(body), &spent{}, figures.failed
		if whole {
			a.Spent = &figures.spent
		}
		a.Cut = kind == "cut"
		g.note(s, a, true)
		g.report(kind, a)
		if a.Status == http.StatusUnauthorized {
			g.ask(s, a.Model)
		}
	}
	// broken reports an answer that did not come whole or may not pass. The session gets fixed words, or its connection
	// breaks when a part of the answer is with it.
	broken := func(why string) {
		switch gone := ctx.Err() != nil; {
		case !claude && gone:
			over("answered", false)
		case !claude:
			over("cut", false)
		case !gone:
			g.report("cut", answer{Name: a.Name, Path: a.Path, Model: a.Model})
		}
		if ctx.Err() == nil && !begun {
			g.refuse(w, http.StatusBadGateway, "ygg-gateway: "+why)
			return
		}
		panic(http.ErrAbortHandler)
	}
	if claude {
		target += "?beta=true"
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Store(true) }})
	req, err := g.request(ctx, target, body)
	if err != nil {
		broken(aBreak)
		return
	}
	listed := lists.paths[path].headers
	for name, values := range r.Header {
		if low := strings.ToLower(name); listed[low] && !slices.Contains(ownHeaders, low) {
			req.Header[name] = slices.Clone(values)
		}
	}
	if beta := strings.Join(req.Header.Values("Anthropic-Beta"), ","); claude && !strings.Contains(","+strings.ReplaceAll(beta, " ", ""), ",oauth-") {
		req.Header.Set("Anthropic-Beta", strings.TrimPrefix(beta+","+lists.oauth(path), ","))
	}
	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header.Set("User-Agent", "") // or Go puts its own
	}
	res, err := g.way().RoundTrip(req) // it follows no redirect
	if err != nil {
		broken(aBreak)
		return
	}
	defer res.Body.Close()
	a.Status = res.StatusCode
	bad := badHeader(g.endpoint.credential, res.Header)
	if claude {
		if res.StatusCode >= 400 && bad == "" {
			start, err := io.ReadAll(io.LimitReader(res.Body, errorBytes))
			if err != nil {
				bad = aBreak
			}
			a.Type = errorType(start)
			res.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(start), res.Body), res.Body}
		}
		if res.StatusCode == http.StatusTooManyRequests {
			a.Ratelimit = ratelimit(res.Header.Get("Anthropic-Ratelimit-Unified-Status"))
		}
		g.note(s, a, true)
		g.report("answered", a)
		if res.StatusCode == http.StatusUnauthorized {
			g.ask(s, said.Model)
		}
	}
	if bad != "" {
		broken(bad)
		return
	}
	control := http.NewResponseController(w)
	well := res.StatusCode/100 == 2
	why, ended := g.relay(res, figures, !claude && well, func(b []byte) error {
		if !begun {
			begun = true
			passHeaders(w.Header(), res.Header)
			w.WriteHeader(res.StatusCode)
		}
		if _, err := w.Write(b); len(b) > 0 && err != nil {
			return err
		}
		return control.Flush() // a streamed answer goes on as it comes
	})
	if !claude && !well {
		figures.failed = nil // the status says it
	}
	switch {
	case why != "":
		broken(why)
	case !claude:
		over("answered", ended)
	}
}

// passHeaders puts the headers of the endpoint's answer in the session's.
func passHeaders(header, from http.Header) {
	for name, values := range from {
		header[name] = values
	}
	for _, v := range from.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			header.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range slices.Concat(hopHeaders, closedHeaders) {
		header.Del(name)
	}
	if isStream(from) {
		header.Del("Content-Length") // by which a client could take a stream for whole that is cut
	}
	for _, name := range []string{"Content-Type", "Date"} {
		if _, ok := header[name]; !ok {
			header[name] = nil // or Go's server makes one up
		}
	}
}

// word reports whether s is 1 to n lower case letters and '_': what may be reported of the provider's words.
func word(s string, n int) bool {
	return s != "" && len(s) <= n && !strings.ContainsFunc(s, func(r rune) bool { return (r < 'a' || r > 'z') && r != '_' })
}

// errorType returns the type of the provider's error, when the start of its body shows one.
func errorType(body []byte) string {
	var said struct{ Error struct{ Type string } }
	if json.NewDecoder(bytes.NewReader(body)).Decode(&said) != nil || !word(said.Error.Type, 64) {
		return ""
	}
	return said.Error.Type
}

// ratelimit is what is reported of anthropic-ratelimit-unified-status (R20).
func ratelimit(value string) string {
	switch {
	case value == "":
		return "absent"
	case word(value, 32):
		return value
	case strings.HasPrefix(value, "allowed"):
		return "allowed"
	}
	return "other"
}

// transport returns the way to the endpoint: through the socket, or to these addresses and no other.
// It has no proxy and no name server. Over https the certificate has to be the endpoint's name's, and nothing in the
// program switches that check off.
func (e *endpoint) transport(addresses []netip.Addr) *http.Transport {
	port := e.port
	if portOverride != "" && e.kind != kindOwn {
		port = portOverride
	}
	socket := socketFile
	if socketOverride != "" {
		socket = socketOverride
	}
	config := &tls.Config{ServerName: e.name, MinVersion: tls.VersionTLS12}
	if authorityOverride != "" {
		config.RootCAs = x509.NewCertPool()
		pem, _ := base64.StdEncoding.DecodeString(authorityOverride)
		config.RootCAs.AppendCertsFromPEM(pem)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Transport{
		Proxy:               nil, // whatever the environment says
		TLSClientConfig:     config,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableCompression:  true, // or it would ask for a compressed answer
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if e.socket {
				return dialer.DialContext(ctx, "unix", socket)
			}
			err := errors.New("no address")
			for _, a := range addresses {
				var c net.Conn
				if c, err = dialer.DialContext(ctx, "tcp4", net.JoinHostPort(a.String(), port)); err == nil {
					return c, nil
				}
			}
			return nil, err
		},
	}
}

// way returns the transport for a new request.
func (g *gateway) way() *http.Transport {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.transport
}

// setProvider takes new addresses. They get a transport of their own, so that no later request takes a connection to an
// old one. An answer that is open ends on the old transport, whose connections close once they are idle.
func (g *gateway) setProvider(addresses []netip.Addr) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if slices.Equal(g.addresses, addresses) {
		return
	}
	old := g.transport
	g.addresses, g.transport = addresses, g.endpoint.transport(addresses)
	old.CloseIdleConnections()
}
