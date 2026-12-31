//go:build linux

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The stand-in takes the provider's place: a TLS server on 127.0.0.1 with a certificate for the provider's name from
// an authority that the test makes. The test builds know its port and its authority.

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

var (
	testAuthority authority
	standPort     int
	testLinks     string // what every test build is linked with
	listsFile     = filepath.Join("..", "lists", "claude-code.json")
)

func certificate(template, parent *x509.Certificate, key, signer *ecdsa.PrivateKey) []byte {
	template.SerialNumber = big.NewInt(time.Now().UnixNano())
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	if err != nil {
		panic(err)
	}
	return der
}

func newKey() *ecdsa.PrivateKey {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return key
}

func newAuthority() authority {
	key := newKey()
	template := &x509.Certificate{Subject: pkix.Name{CommonName: "made-up"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der := certificate(template, template, key, key)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	return authority{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (a authority) leaf(name string) tls.Certificate {
	key := newKey()
	template := &x509.Certificate{DNSNames: []string{name}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	return tls.Certificate{Certificate: [][]byte{certificate(template, a.cert, key, a.key)}, PrivateKey: key}
}

func setUpTheStandIn() {
	testAuthority = newAuthority()
	port, err := nextPort()
	if err != nil {
		panic(err)
	}
	standPort = port
	testLinks = " -X main.portOverride=" + strconv.Itoa(standPort) + " -X main.authorityOverride=" + base64.StdEncoding.EncodeToString(testAuthority.pem)
}

// got is a request that the stand-in took.
type got struct {
	method, uri, host, name string
	header                  http.Header
	body                    []byte
}

type standIn struct {
	address string // where a plain one listens
	sync.Mutex
	requests []got
}

func (s *standIn) took() []got {
	s.Lock()
	defer s.Unlock()
	return slices.Clone(s.requests)
}

type behaviour func(w http.ResponseWriter, r *http.Request, body []byte)

func okay(w http.ResponseWriter, r *http.Request, _ []byte) { io.WriteString(w, `{"ok":true}`) }

func standAt(t *testing.T, address string, cert tls.Certificate, a behaviour) *standIn {
	t.Helper()
	l, err := net.Listen("tcp", net.JoinHostPort(address, strconv.Itoa(standPort)))
	if err != nil {
		t.Fatal(err)
	}
	s := &standIn{}
	srv := &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.Lock()
		s.requests = append(s.requests, got{r.Method, r.RequestURI, r.Host, r.TLS.ServerName, r.Header.Clone(), body})
		s.Unlock()
		a(w, r, body)
	})}
	go srv.Serve(tls.NewListener(l, &tls.Config{Certificates: []tls.Certificate{cert}}))
	t.Cleanup(func() { srv.Close() })
	return s
}

func stand(t *testing.T, a behaviour) *standIn {
	t.Helper()
	return standAt(t, "127.0.0.1", testAuthority.leaf("api.anthropic.com"), a)
}

// fed starts a gateway that is ready and gets its beats.
func fed(t *testing.T, ldflags string) *program {
	t.Helper()
	g := start(t, ldflags)
	g.ready()
	g.beats(200 * time.Millisecond)
	return g
}

type event struct {
	kind   string
	fields map[string]any
}

func (g *program) event() event {
	g.t.Helper()
	line := g.line()
	var m map[string]map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil || len(m) != 1 {
		g.t.Fatalf("a line that is not an object with one key: %s", line)
	}
	for k, v := range m {
		return event{k, v}
	}
	return event{}
}

// next expects the next line to be of the kind.
func (g *program) next(kind string) map[string]any {
	g.t.Helper()
	e := g.event()
	if e.kind != kind {
		g.t.Fatalf("got %q %v, want %q", e.kind, e.fields, kind)
	}
	return e.fields
}

// ended reads up to the "ended" of the session, and returns it and the kinds of the lines before it.
func (g *program) ended(name string) (map[string]any, []string) {
	g.t.Helper()
	var before []string
	for {
		e := g.event()
		if e.kind == "ended" {
			if e.fields["name"] != name {
				g.t.Fatalf("ended %v, want %s", e.fields, name)
			}
			return e.fields, before
		}
		before = append(before, e.kind)
	}
}

func (g *program) finish(name string) (map[string]any, []string) {
	g.t.Helper()
	g.send("end", map[string]any{"name": name})
	return g.ended(name)
}

var client = &http.Client{
	Timeout:       60 * time.Second,
	Transport:     &http.Transport{DisableCompression: true, DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type reply struct {
	status int
	header http.Header
	body   string
	err    error
	closed bool // the gateway closes the connection after this answer
}

// post sends a request as a session does. header holds names and values in turn.
func (g *program) post(placeholder, target, body string, header ...string) reply {
	req, err := http.NewRequest("POST", "http://"+g.address("127.0.0.1")+target, strings.NewReader(body))
	if err != nil {
		return reply{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+placeholder)
	req.Header.Set("User-Agent", "")
	for i := 0; i < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1]
			continue
		}
		req.Header.Set(header[i], header[i+1])
	}
	// The client keeps the connection, so that "closed" says what the gateway does.
	res, err := (&http.Client{Timeout: client.Timeout, Transport: &http.Transport{DisableCompression: true}, CheckRedirect: client.CheckRedirect}).Do(req)
	if err != nil {
		g.answers.Write([]byte(err.Error()))
		return reply{err: err}
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	res.Header.Write(&g.answers)
	g.answers.Write(b)
	return reply{res.StatusCode, res.Header, string(b), err, res.Close}
}

const (
	toMessages = "/v1/messages?beta=true"
	toCount    = "/v1/messages/count_tokens?beta=true"
)

// raw sends the bytes of a request and returns its answer.
func (g *program) rawRequest(request string) reply {
	g.t.Helper()
	c := dial(g.t, g, "127.0.0.1", "127.0.0.1")
	defer c.Close()
	io.WriteString(c, request)
	method, _, _ := strings.Cut(request, " ")
	res, err := http.ReadResponse(c.r, &http.Request{Method: method})
	if err == nil && res.StatusCode == http.StatusContinue {
		res, err = http.ReadResponse(c.r, &http.Request{Method: method})
	}
	if err != nil {
		return reply{err: err}
	}
	b, err := io.ReadAll(res.Body)
	res.Header.Write(&g.answers)
	g.answers.Write(b)
	return reply{res.StatusCode, res.Header, string(b), err, res.Close}
}

// message returns the text of the gateway's refusal.
func message(t *testing.T, r reply) string {
	t.Helper()
	var body struct {
		Type  string
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal([]byte(r.body), &body); err != nil || body.Type != "error" || body.Error.Type == "" ||
		!strings.HasPrefix(body.Error.Message, "ygg-gateway refused") {
		t.Errorf("%d %q is not the provider's form of a refusal", r.status, r.body)
	}
	return body.Error.Message
}

// noToken looks for the token in all that the program wrote and answered.
func (g *program) noToken() {
	g.t.Helper()
	all := g.stdout.String() + g.stderr.String() + g.answers.String()
	if !strings.Contains(all+g.token, g.token) || g.token == "" {
		g.t.Fatal("control: the search does not find a planted token")
	}
	if strings.Contains(all, g.token) {
		g.t.Errorf("the token is in an output or an answer")
	}
}

// counted returns the counts of an "ended" as "path model status n".
func counted(ended map[string]any) []string {
	var out []string
	list, _ := ended["counts"].([]any)
	for _, c := range list {
		m := c.(map[string]any)
		out = append(out, strings.Join([]string{m["path"].(string), m["model"].(string),
			strconv.Itoa(int(m["status"].(float64))), strconv.Itoa(int(m["n"].(float64)))}, " "))
	}
	slices.Sort(out)
	return out
}

func TestAGoodRequest(t *testing.T) {
	provider := stand(t, okay)
	elsewhere := standAt(t, "127.0.0.2", testAuthority.leaf("api.anthropic.com"), okay)
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	proxied := make(chan struct{}, 1)
	go func() {
		if c, err := proxy.Accept(); err == nil {
			proxied <- struct{}{}
			c.Close()
		}
	}()
	port := freePort(t)
	cmd := command(build(t, ""), "127.0.0.1/32", port)
	cmd.Env = []string{"HTTPS_PROXY=http://" + proxy.Addr().String(), "HTTP_PROXY=http://" + proxy.Addr().String()}
	g := run(t, cmd, port)
	g.ready()
	g.beats(200 * time.Millisecond)
	p := g.begin("a")

	sent := good + " \n" // the bytes go on as they are
	r := g.post(p, toMessages, sent,
		"Host", "elsewhere.example", "Content-Type", "text/plain; charset=utf-16",
		"Anthropic-Version", "2023-06-01", "Anthropic-Beta", "effort-2025-11-24", "User-Agent", "made-up/1",
		"Accept", "application/json", "Accept-Encoding", "gzip, br", "X-App", "cli", "X-Stainless-Retry-Count", "0",
		"X-Api-Key", "dropped", "Cookie", "dropped", "Proxy-Authorization", "dropped", "X-Unlisted", "dropped",
		"Anthropic-Organization", "dropped")
	if r.status != 200 || r.body != `{"ok":true}` {
		t.Fatalf("got %+v", r)
	}
	a := g.next("answered")
	if a["name"] != "a" || a["path"] != "/v1/messages" || a["model"] != sonnet || a["status"] != 200.0 {
		t.Errorf("answered %v", a)
	}
	took := provider.took()
	if len(took) != 1 {
		t.Fatalf("the stand-in took %d requests", len(took))
	}
	q := took[0]
	want := map[string]string{
		"Authorization": "Bearer " + g.token, "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(sent)),
		"Anthropic-Version": "2023-06-01", "Anthropic-Beta": "effort-2025-11-24,oauth-2025-04-20", "User-Agent": "made-up/1",
		"Accept": "application/json", "Accept-Encoding": "identity", "X-App": "cli", "X-Stainless-Retry-Count": "0",
	}
	for name, values := range q.header {
		if len(values) != 1 || values[0] != want[name] {
			t.Errorf("the stand-in got %s: %q, want %q", name, values, want[name])
		}
	}
	if len(q.header) != len(want) {
		t.Errorf("the stand-in got the headers %v", q.header)
	}
	if q.method != "POST" || q.uri != toMessages || q.host != "api.anthropic.com" || q.name != "api.anthropic.com" {
		t.Errorf("the stand-in got %s %s, host %q, name %q", q.method, q.uri, q.host, q.name)
	}
	if string(q.body) != sent {
		t.Errorf("the body changed: %q", q.body)
	}
	if strings.Contains(q.uri+q.host+string(q.body), p) || strings.Contains(headerText(q.header), p) {
		t.Error("the stand-in got the placeholder")
	}

	// With the oauth- value of its own it is not said twice; with no header of its own, it is added.
	for sent, want := range map[string]string{"oauth-2025-04-20,context-management-2025-06-27": "oauth-2025-04-20,context-management-2025-06-27", "": "oauth-2025-04-20"} {
		var header []string
		if sent != "" {
			header = []string{"Anthropic-Beta", sent}
		}
		if r := g.post(p, toCount, goodCount, header...); r.status != 200 {
			t.Fatalf("got %+v", r)
		}
		g.next("answered")
		q = provider.took()[len(provider.took())-1]
		if got := q.header.Values("Anthropic-Beta"); len(got) != 1 || got[0] != want || q.uri != toCount {
			t.Errorf("%q: the stand-in got %q on %s", sent, got, q.uri)
		}
		if _, ok := q.header["User-Agent"]; ok {
			t.Errorf("a header that the session did not send: %v", q.header)
		}
	}
	if n := len(elsewhere.took()); n != 0 {
		t.Errorf("%d requests went to an address that ygg did not give", n)
	}
	// New addresses take the place of the old ones, also for a connection that was open.
	before := len(provider.took())
	g.send("addresses", []string{"127.0.0.2"})
	time.Sleep(200 * time.Millisecond)
	if r := g.post(p, toCount, goodCount); r.status != 200 {
		t.Fatalf("got %+v", r)
	}
	if len(provider.took()) != before || len(elsewhere.took()) != 1 {
		t.Errorf("after new addresses: the old one took %d more, the new one %d", len(provider.took())-before, len(elsewhere.took()))
	}
	select {
	case <-proxied:
		t.Error("the program asked the proxy of its environment")
	default:
	}
	g.noToken()
}

func headerText(h http.Header) string {
	var b bytes.Buffer
	h.Write(&b)
	return b.String()
}

func gzipped(s string) string {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	io.WriteString(z, s)
	z.Close()
	return b.String()
}

func TestStreams(t *testing.T) {
	release := make(chan struct{})
	packed := gzipped(strings.Repeat("made-up ", 100))
	var elsewhere *standIn
	stand(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.Header.Get("X-App") {
		case "stream":
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: one\n\n")
			http.NewResponseController(w).Flush()
			<-release
			io.WriteString(w, "event: two\n\n")
		case "packed":
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(packed)))
			io.WriteString(w, packed)
		case "redirect":
			w.Header().Set("Location", "https://127.0.0.2:"+strconv.Itoa(standPort)+"/v1/messages")
			w.WriteHeader(307)
		default:
			w.Header()["Content-Type"], w.Header()["Date"] = nil, nil
			w.Header().Set("X-Made-Up", "as it is")
			w.Header().Add("X-Twice", "1")
			w.Header().Add("X-Twice", "2")
			w.WriteHeader(418)
			io.WriteString(w, "<whole>")
		}
	})
	elsewhere = standAt(t, "127.0.0.2", testAuthority.leaf("api.anthropic.com"), okay)
	g := fed(t, "")
	p := g.begin("a")

	req, _ := http.NewRequest("POST", "http://"+g.address("127.0.0.1")+toMessages, strings.NewReader(good))
	req.Header.Set("Authorization", "Bearer "+p)
	req.Header.Set("X-App", "stream")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	piece := make([]byte, len("event: one\n\n"))
	if _, err := io.ReadFull(res.Body, piece); err != nil || string(piece) != "event: one\n\n" {
		t.Fatalf("the first piece: %q, %v", piece, err)
	}
	close(release) // only now does the provider write the rest
	if rest, err := io.ReadAll(res.Body); err != nil || string(rest) != "event: two\n\n" {
		t.Errorf("the rest: %q, %v", rest, err)
	}

	r := g.post(p, toMessages, good)
	if r.status != 418 || r.body != "<whole>" || r.header.Get("X-Made-Up") != "as it is" || !slices.Equal(r.header.Values("X-Twice"), []string{"1", "2"}) {
		t.Errorf("got %+v", r)
	}
	if r.header.Get("Content-Type") != "" || r.header.Get("Date") != "" || r.header.Get("Content-Length") != "7" {
		t.Errorf("headers that the provider did not send, or a length that changed: %v", r.header)
	}
	r = g.post(p, toMessages, good, "X-App", "packed", "Accept-Encoding", "gzip")
	if r.status != 502 || strings.Contains(r.body, packed) {
		t.Errorf("a compressed answer: %d, %d bytes, %v", r.status, len(r.body), r.header)
	}
	r = g.post(p, toMessages, good, "X-App", "redirect")
	if r.status != 307 || r.header.Get("Location") != "" {
		t.Errorf("a redirect: %+v", r)
	}
	if n := len(elsewhere.took()); n != 0 {
		t.Errorf("the redirect was followed: %d requests", n)
	}
	g.noToken()
}

func TestPathsAndMethods(t *testing.T) {
	provider := stand(t, okay)
	g := fed(t, "")
	p := g.begin("a")
	request := func(method, target, authorization string) string {
		return method + " " + target + " HTTP/1.1\r\nHost: x\r\n" + authorization + "Content-Length: 0\r\n\r\n"
	}
	auth := "Authorization: Bearer " + p + "\r\n"
	for _, c := range [][2]string{
		{"POST", "/v1/messages"}, {"POST", "/v1/messages?"}, {"POST", "/v1/messages?beta=false"}, {"POST", "/v1/messages?beta=true&x=1"},
		{"POST", "/v1/messages?x=1&beta=true"}, {"POST", "/v1/messages?beta=%74rue"}, {"POST", "/v1/messages/?beta=true"},
		{"POST", "/v1/messages%2Fcount_tokens?beta=true"}, {"POST", "/v1/%6dessages?beta=true"}, {"POST", "/v1//messages?beta=true"},
		{"POST", "//v1/messages?beta=true"}, {"POST", "/v1/./messages?beta=true"}, {"POST", "/v1/messages/../messages?beta=true"},
		{"POST", "/V1/messages?beta=true"}, {"POST", "/v1/files?beta=true"}, {"POST", "http://api.anthropic.com/v1/messages?beta=true"},
		{"GET", "/v1/messages?beta=true"}, {"PUT", "/v1/messages?beta=true"}, {"HEAD", "/v1/messages?beta=true"},
		{"DELETE", "/v1/messages?beta=true"}, {"OPTIONS", "*"}, {"GET", "/api/hello"}, {"HEAD", "/api/hello?x=1"}, {"HEAD", "/"},
	} {
		r := g.rawRequest(request(c[0], c[1], auth))
		if r.status != 403 {
			t.Errorf("%s %s: %d %v, want 403", c[0], c[1], r.status, r.err)
			continue
		}
		if c[0] != "HEAD" {
			message(t, r)
		}
		if e := g.next("refused"); e["status"] != 403.0 || e["name"] != "a" {
			t.Errorf("%s %s: refused %v", c[0], c[1], e)
		}
	}
	// HEAD /api/hello gets 401, with a placeholder or none, and is never named.
	for _, authorization := range []string{"", auth} {
		if r := g.rawRequest(request("HEAD", "/api/hello", authorization)); r.status != 401 {
			t.Errorf("HEAD /api/hello: %d, want 401", r.status)
		}
	}
	// Any other request with no placeholder is named, with no session.
	if r := g.rawRequest(request("POST", toMessages, "")); r.status != 401 {
		t.Errorf("no placeholder: %d", r.status)
	}
	if e := g.next("refused"); e["status"] != 401.0 || e["name"] != "" {
		t.Errorf("the line after HEAD /api/hello: refused %v; want the one of the request with no placeholder", e)
	}
	ended, _ := g.finish("a")
	if !slices.Contains(counted(ended), "/api/hello  401 1") {
		t.Errorf("HEAD /api/hello of the session is not counted: %v", counted(ended))
	}
	if n := len(provider.took()); n != 0 {
		t.Errorf("the stand-in took %d requests", n)
	}
}

func TestRefusals(t *testing.T) {
	provider := stand(t, okay)
	g := fed(t, " -X main.bodyOverride=400ms")
	p := g.begin("a")
	refusal := func(what string, r reply, status int, holds ...string) map[string]any {
		t.Helper()
		if r.status != status {
			t.Fatalf("%s: %d %q %v, want %d", what, r.status, r.body, r.err, status)
		}
		text := message(t, r)
		for _, h := range append(holds, "(lists for Claude Code 2.1.") {
			if !strings.Contains(text, h) {
				t.Errorf("%s: %q does not hold %q", what, text, h)
			}
		}
		if !r.closed {
			t.Errorf("%s: the connection stays open", what)
		}
		return g.next("refused")
	}
	refusal("401", g.post(rand.Text(), toMessages, good), 401)
	refusal("a field", g.post(p, toMessages, `{"model":"`+sonnet+`","fallbacks":1}`), 403, "fallbacks")
	refusal("a model", g.post(p, toMessages, `{"model":"claude-opus-4-1","messages":[]}`), 403, "claude-opus-4-1", "the session may ask for "+sonnet)
	refusal("a value of anthropic-beta", g.post(p, toMessages, good, "Anthropic-Beta", "novel-2026"), 403, "novel-2026")
	refusal("an encoding", g.post(p, toMessages, gzipped(good), "Content-Encoding", "gzip"), 403, "gzip")
	refusal("an upgrade", g.post(p, toMessages, good, "Connection", "Upgrade", "Upgrade", "websocket"), 403, "websocket")
	refusal("not JSON", g.post(p, toMessages, "{"), 400)
	slow := g.rawRequest("POST " + toMessages + " HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer " + p + "\r\nContent-Length: 100\r\n\r\n{")
	refusal("a slow body", slow, 408)
	refusal("too large", g.rawRequest("POST "+toMessages+" HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer "+p+
		"\r\nContent-Length: "+strconv.Itoa(33<<20)+"\r\n\r\n"), 413)

	// A name from the session is cut to 80 characters, and what could change a terminal is made visible.
	name := "n\n\x1b[31m\u202e" + strings.Repeat("x", 200)
	key, _ := json.Marshal(name)
	e := refusal("a long name", g.post(p, toMessages, `{"model":"`+sonnet+`",`+string(key)+`:1}`), 403, `n\u000a\u001b[31m\u202e`+strings.Repeat("x", 72))
	what, _ := e["refused"].(string)
	if what != `n\u000a\u001b[31m\u202e`+strings.Repeat("x", 72) {
		t.Errorf("the report holds %q", what)
	}

	// A placeholder in a path or in a field's name is replaced before the name is cut, also another session's.
	other := g.begin("b")
	long := strings.Repeat("y", 60)
	for what, r := range map[string]func() reply{
		"a path":            func() reply { return g.post(p, "/v1/"+long+p, good) },
		"a field":           func() reply { return g.post(p, toMessages, `{"model":"`+sonnet+`","`+long+p+`":1}`) },
		"another's":         func() reply { return g.post(p, toMessages, `{"model":"`+sonnet+`","`+long+other+`":1}`) },
		"a key twice":       func() reply { return g.post(p, toMessages, `{"`+p+`":1,"`+p+`":2}`) },
		"a header's value":  func() reply { return g.post(p, toMessages, good, "Anthropic-Beta", p) },
		"a place of blocks": func() reply { return g.post(p, toMessages, `{"model":"`+sonnet+`","system":[{"type":"`+p+`"}]}`) },
	} {
		got := r()
		e := g.next("refused")
		for _, secret := range []string{p, other} {
			for _, out := range []string{got.body, e["refused"].(string)} {
				if strings.Contains(out, secret[:12]) {
					t.Errorf("%s: %q holds a part of a placeholder", what, out)
				}
			}
		}
		if !strings.Contains(e["refused"].(string), "[placeholde") {
			t.Errorf("%s: %q does not show [placeholder]", what, e["refused"])
		}
	}
	if n := len(provider.took()); n != 0 {
		t.Errorf("the stand-in took %d requests", n)
	}
	if strings.Contains(g.stdout.String()+g.stderr.String(), p) {
		t.Error("an output holds a placeholder")
	}
}

func TestTheCertificate(t *testing.T) {
	for what, cert := range map[string]tls.Certificate{
		"of another name":       testAuthority.leaf("api.anthropic.example"),
		"of no known authority": newAuthority().leaf("api.anthropic.com"),
	} {
		t.Run(what, func(t *testing.T) {
			provider := standAt(t, "127.0.0.1", cert, okay)
			g := fed(t, "")
			p := g.begin("a")
			r := g.post(p, toMessages, good)
			if r.status != 502 {
				t.Errorf("the session got %+v; want the words for a broken connection", r)
			}
			if e := g.next("cut"); e["name"] != "a" || e["path"] != "/v1/messages" || e["model"] != sonnet {
				t.Errorf("cut %v", e)
			}
			if n := len(provider.took()); n != 0 {
				t.Errorf("the stand-in took %d requests", n)
			}
			g.noToken()
		})
	}
}

// held is an answer that waits, for a request with the header x-app: hold.
func held(release chan struct{}) behaviour {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Header.Get("X-App") == "hold" {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		okay(w, r, body)
	}
}

// sized returns a request of a model of about n bytes: many messages, which is what costs the check the most memory.
func sized(n int) string {
	const m = `{"role":"user","content":"hi"},`
	return `{"model":"` + sonnet + `","messages":[` + strings.Repeat(m, n/len(m)) + `{"role":"user","content":"hi"}]}`
}

func (g *program) holding(t *testing.T, provider *standIn, placeholder, body string) <-chan reply {
	t.Helper()
	before := len(provider.took())
	done := make(chan reply, 1)
	go func() { done <- g.post(placeholder, toMessages, body, "X-App", "hold") }()
	for end := time.Now().Add(20 * time.Second); len(provider.took()) == before; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the request did not reach the stand-in: %s", g.stdout.String())
		}
	}
	return done
}

func TestLimits(t *testing.T) {
	// head asks to be told before it sends a body of n bytes.
	head := func(t *testing.T, g *program, p string, n int) int {
		c := dial(t, g, "127.0.0.1", "127.0.0.1")
		defer c.Close()
		length := "Content-Length: " + strconv.Itoa(n)
		if n < 0 {
			length = "Transfer-Encoding: chunked"
		}
		io.WriteString(c, "POST "+toMessages+" HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nAuthorization: Bearer "+p+"\r\n"+length+"\r\n\r\n")
		return c.status(t)
	}
	t.Run("four at once", func(t *testing.T) {
		release := make(chan struct{})
		provider := stand(t, held(release))
		g := fed(t, "")
		p, q := g.begin("a"), g.begin("b")
		var done []<-chan reply
		for range 4 {
			done = append(done, g.holding(t, provider, p, good))
		}
		// The status comes before the body is asked for, so a body that is no JSON gets it too.
		if s := head(t, g, p, 8); s != 503 {
			t.Errorf("the fifth request: %d, want 503", s)
		}
		if r := g.post(p, toMessages, "not JSON"); r.status != 503 {
			t.Errorf("the fifth request, sent whole: %d, want 503", r.status)
		}
		if r := g.post(q, toMessages, good); r.status != 200 {
			t.Errorf("another session: %+v", r)
		}
		close(release)
		for _, d := range done {
			if r := <-d; r.status != 200 {
				t.Errorf("a held request: %+v", r)
			}
		}
		if r := g.post(p, toMessages, good); r.status != 200 {
			t.Errorf("after they ended: %+v", r)
		}
	})
	t.Run("the bodies of one session", func(t *testing.T) {
		release := make(chan struct{})
		provider := stand(t, held(release))
		g := fed(t, "")
		p, q := g.begin("a"), g.begin("b")
		first := g.holding(t, provider, p, sized(20<<20))
		if s := head(t, g, p, 13<<20); s != 503 {
			t.Errorf("a body that makes more than 32 MiB: %d, want 503", s)
		}
		if s := head(t, g, p, -1); s != 503 {
			t.Errorf("a body with no length counts as 32 MiB: %d, want 503", s)
		}
		if s := head(t, g, p, 1<<20); s != 100 {
			t.Errorf("control: a body within the limit: %d, want 100", s)
		}
		if s := head(t, g, p, 33<<20); s != 413 {
			t.Errorf("a body of 33 MiB: %d, want 413", s)
		}
		if r := g.post(q, toMessages, sized(20<<20)); r.status != 200 {
			t.Errorf("another session: %d %v", r.status, r.err)
		}
		close(release)
		<-first
		// A body with no length that is too large is cut off at the limit.
		req, _ := http.NewRequest("POST", "http://"+g.address("127.0.0.1")+toMessages, io.LimitReader(endless{}, 33<<20))
		req.Header.Set("Authorization", "Bearer "+q)
		req.ContentLength = -1
		if res, err := client.Do(req); err == nil {
			res.Body.Close()
			if res.StatusCode != 413 {
				t.Errorf("a long body with no length: %d, want 413", res.StatusCode)
			}
		}
		if r := g.post(p, toMessages, sized(32<<20-200)); r.status != 200 {
			t.Errorf("an ordinary body of 32 MiB: %d %v %s", r.status, r.err, r.body)
		}
	})
	t.Run("a slow check", func(t *testing.T) {
		provider := stand(t, okay)
		g := fed(t, " -X main.checkOverride=100ms")
		p, q := g.begin("a"), g.begin("b")
		done := make(chan reply, 1)
		go func() { done <- g.post(p, toMessages, sized(31<<20)) }()
		if r := g.post(q, toMessages, good); r.status != 200 {
			t.Errorf("another session: %+v", r)
		}
		r := <-done
		if r.status != 413 || !strings.Contains(message(t, r), "too long") {
			t.Errorf("a check past its time: %d %s %v, want 413", r.status, r.body, r.err)
		}
		if n := len(provider.took()); n != 1 {
			t.Errorf("the stand-in took %d requests", n)
		}
	})
	t.Run("memory", func(t *testing.T) {
		if testing.Short() {
			t.Skip("builds the program without the race detector, which would count its own memory")
		}
		const sessions, limit = 3, 64 + 3*128 // MiB
		release := make(chan struct{})
		provider := stand(t, held(release))
		port := freePort(t)
		g := run(t, command(buildWith(t, "", false), "127.0.0.1/32", port), port)
		g.ready()
		g.beats(200 * time.Millisecond)
		var done []<-chan reply
		body := sized(32<<20 - 200)
		for i := range sessions {
			done = append(done, g.holding(t, provider, g.begin("s"+strconv.Itoa(i)), body))
		}
		status, err := os.ReadFile("/proc/" + strconv.Itoa(g.cmd.Process.Pid) + "/status")
		if err != nil {
			t.Fatal(err)
		}
		peak := 0
		s := bufio.NewScanner(bytes.NewReader(status))
		for s.Scan() {
			if f := strings.Fields(s.Text()); len(f) == 3 && f[0] == "VmHWM:" {
				peak, _ = strconv.Atoi(f[1])
			}
		}
		t.Logf("%d sessions, each with a body of 32 MiB: at most %d MiB", sessions, peak>>10)
		if peak == 0 || peak>>10 > limit {
			t.Errorf("the program's memory reached %d MiB, the limit is %d", peak>>10, limit)
		}
		close(release)
		for _, d := range done {
			<-d
		}
	})
}

type endless struct{}

func (endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func TestCut(t *testing.T) {
	hang := func(w http.ResponseWriter) {
		c, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			c.Close()
		}
	}
	provider := stand(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.Header.Get("X-App") {
		case "no answer":
			hang(w)
		case "half":
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "half")
			http.NewResponseController(w).Flush()
			hang(w)
		case "half a stream":
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: one\n\n")
			http.NewResponseController(w).Flush()
			hang(w)
		case "hold":
			<-r.Context().Done()
		case "limit":
			if v := r.Header.Get("X-Stainless-Os"); v != "none" {
				w.Header().Set("Anthropic-Ratelimit-Unified-Status", v)
			}
			w.WriteHeader(429)
			io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"made up"}}`)
		case "odd type":
			w.WriteHeader(500)
			io.WriteString(w, `{"type":"error","error":{"type":"Odd\nType"}}`)
		default:
			okay(w, r, body)
		}
	})
	g := fed(t, "")
	p := g.begin("a")
	for _, how := range []string{"no answer", "half", "half a stream"} {
		r := g.post(p, toMessages, good, "X-App", how)
		// Before a byte of the answer passed the session gets words, and after it its connection breaks.
		if stream := how == "half a stream"; stream != (r.err != nil) || !stream && r.status != 502 {
			t.Errorf("%s: the session got %+v", how, r)
		}
		if how != "no answer" {
			if a := g.next("answered"); a["status"] != 200.0 {
				t.Errorf("answered %v", a)
			}
		}
		if e := g.next("cut"); e["name"] != "a" || e["path"] != "/v1/messages" || e["model"] != sonnet {
			t.Errorf("%s: cut %v", how, e)
		}
	}

	for header, want := range map[string]string{
		"rejected": "rejected", "allowed": "allowed", "allowed_warning": "allowed_warning", "none": "absent", "": "absent",
		"allowed so far": "allowed", "allowed" + strings.Repeat("_", 26): "allowed", "not yet": "other",
		strings.Repeat("a", 32): strings.Repeat("a", 32), strings.Repeat("a", 33): "other",
	} {
		r := g.post(p, toMessages, good, "X-App", "limit", "X-Stainless-Os", header)
		if r.status != 429 {
			t.Fatalf("%q: %+v", header, r)
		}
		a := g.next("answered")
		if a["ratelimit"] != want || a["type"] != "rate_limit_error" || a["status"] != 429.0 {
			t.Errorf("%q: answered %v, want the value %q", header, a, want)
		}
	}
	if g.post(p, toMessages, good, "X-App", "odd type"); g.next("answered")["type"] != nil {
		t.Error("a type that is no word of lower case letters is reported")
	}

	// A request that the end of its session cuts is not a broken connection to the provider.
	before := len(provider.took())
	done := make(chan reply, 1)
	go func() { done <- g.post(p, toMessages, good, "X-App", "hold") }()
	for end := time.Now().Add(10 * time.Second); len(provider.took()) == before && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	if _, lines := g.finish("a"); slices.Contains(lines, "cut") {
		t.Error("the cut at the end of a session is reported as a broken connection")
	}
	if r := <-done; r.err == nil {
		t.Errorf("the open request is not cut: %+v", r)
	}

	// The last answer of a session, and its counts.
	limited := func(name, then string) map[string]any {
		p := g.begin(name)
		g.post(p, toMessages, good, "X-App", "limit", "X-Stainless-Os", "rejected")
		g.next("answered")
		if r := g.post(p, then, `{"model":"`+sonnet+`","system":"x"}`); r.status != 403 {
			t.Fatalf("got %+v", r)
		}
		g.next("refused")
		ended, _ := g.finish(name)
		return ended
	}
	ended := limited("b", toCount)
	last, _ := ended["last"].(map[string]any)
	if last["status"] != 429.0 || last["ratelimit"] != "rejected" || last["path"] != "/v1/messages" {
		t.Errorf("after a 429 and a refused count_tokens, ended holds %v", last)
	}
	want := []string{"/v1/messages " + sonnet + " 429 1", "/v1/messages/count_tokens  403 1"}
	if got := counted(ended); !slices.Equal(got, want) {
		t.Errorf("counts %q, want %q", got, want)
	}
	last, _ = limited("c", "/v1/unknown?beta=true")["last"].(map[string]any)
	if last["status"] != 403.0 || last["refused"] != "POST /v1/unknown?beta=true" {
		t.Errorf("after a 429 and a refused unknown path, ended holds %v", last)
	}
	g.noToken()
}
