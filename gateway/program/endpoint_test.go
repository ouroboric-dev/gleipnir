//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every address and credential here is made up.

const (
	atHome   = `{"scheme":"https","name":"models.example","port":8443,"path":"/v1"}`
	aSocket  = `{"path":"/v1"}`
	badShape = "the first line is not an endpoint"
	badPlace = "the endpoint's address is not in its one form"
	given    = "an address for an endpoint that the program knows"
	noHTTPS  = "an address without https"
	badCred  = "the endpoint's credential is not one"
	twice    = "a second endpoint"
)

// own is a first line for an endpoint of the operator's own. credential is JSON; what is "address" or "socket".
func own(credential, what, value string) string {
	return `{"endpoint":{"kind":"own","credential":` + credential + `,"strict":false,"` + what + `":` + value + `}}`
}

// takes feeds the lines and then what makes a gateway listen. It must say ready, and only then listen.
func takes(t *testing.T, lines ...string) *program {
	t.Helper()
	g := start(t, "")
	for _, l := range lines {
		g.raw(l)
	}
	time.Sleep(100 * time.Millisecond)
	if g.listens() {
		t.Error("it listens before the first beat")
	}
	g.send("beat", true)
	if l := g.line(); l != `{"ready":{}}` {
		t.Fatalf("got %s, want ready", l)
	}
	return g
}

func TestTheFirstLineNamesAnEndpoint(t *testing.T) {
	made := "made-up-" + rand.Text()
	credential := `"` + made + `"`
	const addresses = `{"addresses":["127.0.0.1"]}`
	begin := func(program string) string {
		return `{"begin":{"placeholder":"` + rand.Text() + `","name":"a","program":"` + program + `","models":["m"]}}`
	}
	known := func(kind string) string {
		return `{"endpoint":{"kind":"` + kind + `","credential":` + credential + `,"strict":true}}`
	}
	address := func(field, value string) string {
		var m map[string]any
		json.Unmarshal([]byte(atHome), &m)
		m[field] = json.RawMessage(value)
		b, _ := json.Marshal(m)
		return own("null", "address", string(b))
	}

	for name, lines := range map[string][]string{
		"claude":                    {known("claude"), addresses, begin("claude-code")},
		"openrouter":                {known("openrouter"), addresses, begin("pi")},
		"own, with a credential":    {own(credential, "address", atHome), addresses, begin("opencode")},
		"own, with none":            {own("null", "address", atHome), addresses, begin("pi")},
		"own, over http, with none": {address("scheme", `"http"`), addresses, begin("pi")},
		"own, by an IPv4 address and with no path": {own("null", "address", `{"scheme":"http","name":"192.0.2.7","port":80,"path":""}`), addresses, begin("pi")},
		// The program needs no address for the socket.
		"own, through the socket":                   {own("null", "socket", aSocket), begin("opencode")},
		"own, through the socket, and a credential": {own(credential, "socket", aSocket), begin("pi")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := takes(t, lines...)
			g.begun("a")
			// A second first line ends the program also once it listens.
			g.raw(lines[0])
			if code := g.wait(); code != 1 || !strings.Contains(g.stderr.String(), twice) {
				t.Errorf("a second first line: exit %d, %q", code, g.stderr.String())
			}
			if g.listens() {
				t.Error("it listens after a second first line")
			}
			if out := g.stdout.String() + g.stderr.String(); strings.Contains(out, made) || strings.Contains(out, "example") || strings.Contains(out, "192.0.2.7") {
				t.Errorf("the output holds the credential or the address: %q", out)
			}
		})
	}

	inside := func(fields string) string { return `{"endpoint":{` + fields + `}}` }
	type wrong struct {
		reason string
		lines  []string
	}
	cases := map[string]wrong{
		"no object":                {badShape, []string{`{"endpoint":"claude"}`}},
		"nothing in it":            {badShape, []string{inside(``)}},
		"null":                     {badShape, []string{`{"endpoint":null}`}},
		"no kind":                  {badShape, []string{inside(`"credential":` + credential + `,"strict":false`)}},
		"an unknown kind":          {badShape, []string{known(made)}},
		"a kind in capitals":       {badShape, []string{known("Claude")}},
		"a kind that is no string": {badShape, []string{inside(`"kind":["claude"],"credential":` + credential + `,"strict":false`)}},
		"no credential, unsaid":    {badShape, []string{inside(`"kind":"own","strict":false,"address":` + atHome)}},
		"an unknown field":         {badShape, []string{inside(`"kind":"claude","credential":` + credential + `,"strict":false,"insecure":true`)}},
		"an unknown field, own":    {badShape, []string{inside(`"kind":"own","credential":null,"strict":false,"insecure":true,"address":` + atHome)}},
		"a field in capitals":      {badShape, []string{inside(`"kind":"claude","Credential":` + credential + `,"strict":false`)}},
		"a field twice":            {badShape, []string{inside(`"kind":"claude","kind":"claude","credential":` + credential + `,"strict":false`)}},
		"a credential twice":       {badShape, []string{inside(`"kind":"claude","credential":null,"credential":` + credential + `,"strict":false`)}},
		"more after it":            {badShape, []string{known("claude") + " x"}},
		"it is cut short":          {badShape, []string{strings.TrimSuffix(known("claude"), "}")}},
		"own with no place":        {badShape, []string{inside(`"kind":"own","credential":null,"strict":false`)}},
		"own with both":            {badShape, []string{inside(`"kind":"own","credential":null,"strict":false,"socket":` + aSocket + `,"address":` + atHome)}},

		"claude with no credential":     {badCred, []string{inside(`"kind":"claude","credential":null,"strict":false`)}},
		"openrouter with no credential": {badCred, []string{inside(`"kind":"openrouter","credential":null,"strict":false`)}},
		"an empty credential":           {badCred, []string{own(`""`, "address", atHome)}},
		"a credential that is false":    {badCred, []string{own(`false`, "address", atHome)}},
		"a short credential":            {badCred, []string{own(`"`+made[:19]+`"`, "socket", aSocket)}},
		"a credential with a line end":  {badCred, []string{own(`"`+made+`\r\nX-Made-Up: 1"`, "address", atHome)}},

		"an address that is a string":   {badPlace, []string{own("null", "address", `"https://models.example/v1"`)}},
		"an address that is null":       {badPlace, []string{own("null", "address", `null`)}},
		"an address with no path":       {badPlace, []string{own("null", "address", `{"scheme":"https","name":"models.example","port":8443}`)}},
		"an address with another field": {badPlace, []string{own("null", "address", strings.TrimSuffix(atHome, "}")+`,"user":"x"}`)}},
		"a name twice":                  {badShape, []string{own("null", "address", strings.TrimSuffix(atHome, "}")+`,"name":"x"}`)}},
		"a socket that is true":         {badPlace, []string{own("null", "socket", `true`)}},
		"a socket with a file":          {badPlace, []string{own("null", "socket", `{"path":"/v1","file":"/run/made-up.sock"}`)}},
		"a socket with a bad path":      {badPlace, []string{own("null", "socket", `{"path":"/v1/"}`)}},

		"addresses beside a socket": {"a line that is not one of the protocol's", []string{own("null", "socket", aSocket), addresses}},
		"a model with no name":      {"a line that is not one of the protocol's", []string{own("null", "address", atHome), strings.Replace(begin("pi"), `["m"]`, `[""]`, 1)}},
		"no model":                  {"a line that is not one of the protocol's", []string{own("null", "address", atHome), strings.Replace(begin("pi"), `["m"]`, `[]`, 1)}},
		"two models at an own one":  {"a line that is not one of the protocol's", []string{own("null", "address", atHome), strings.Replace(begin("pi"), `["m"]`, `["m","n"]`, 1)}},
		"claude-code at an own one": {"a line that is not one of the protocol's", []string{own("null", "address", atHome), begin("claude-code")}},
	}
	for field, values := range map[string][]string{
		"scheme": {`""`, `"HTTPS"`, `"ftp"`, `"https:"`, `null`, `1`},
		"name": {`""`, `null`, `7`, `"Models.example"`, `"models.example."`, `"models..example"`, `".example"`, `"models.example:8443"`, `"user@models.example"`,
			`"models.example/x"`, `"models.example?x"`, `"models.example#x"`, `"models example"`, `"models.example\r\nx"`, `"models%2eexample"`, `"modèles.example"`,
			`"::1"`, `"[fd00::5]"`, `"::ffff:192.0.2.7"`, `"127.1"`, `"2130706433"`, `"0x7f000001"`, `"0300.0.2.7"`, `"-models.example"`, `"` + strings.Repeat("a", 64) + `"`,
			`"` + strings.Repeat("a.", 127) + `a"`},
		"port": {`8443.0`, `8.443e3`, `1e400`, `0`, `-1`, `65536`, `443.5`, `"443"`, `null`},
		"path": {`"/"`, `"/v1/"`, `"v1"`, `"//v1"`, `"/v1//x"`, `"/."`, `"/v1/../x"`, `"/v1?x=1"`, `"/v1#x"`, `"/%2e%2e"`, `"/v 1"`, `"/v1\r\nx"`, `null`, `1`},
	} {
		for _, v := range values {
			cases[field+" "+v] = wrong{badPlace, []string{address(field, v)}}
		}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			endsWith(t, tc.lines, tc.reason, func(out string) bool {
				return strings.Contains(out, made[:12]) || strings.Contains(out, "example") || strings.Contains(out, "/v1")
			})
		})
	}
}

func TestTheFirstLineSaysStrict(t *testing.T) {
	made := `"made-up-` + rand.Text() + `"`
	for name, tail := range map[string]string{
		"not said": "", "null": `,"strict":null`, "a string": `,"strict":"true"`, "a number": `,"strict":1`, "twice": `,"strict":true,"strict":false`,
		"in capitals": `,"Strict":true`,
	} {
		for kind, head := range map[string]string{
			"claude":     `"kind":"claude","credential":` + made,
			"openrouter": `"kind":"openrouter","credential":` + made,
			"own":        `"kind":"own","credential":null,"address":` + atHome,
			"a socket":   `"kind":"own","credential":null,"socket":` + aSocket,
		} {
			t.Run(name+", "+kind, func(t *testing.T) {
				t.Parallel()
				endsWith(t, []string{`{"endpoint":{` + head + tail + `}}`}, badShape, func(out string) bool { return strings.Contains(out, "made-up") })
			})
		}
	}
	// What it says is kept: the check of a request asks for it.
	for _, strict := range []bool{true, false} {
		g := newGateway(netip.Prefix{}, 0, append(everyChatList(t), lists(t)), io.Discard)
		line := `{"endpoint":{"kind":"openrouter","credential":` + made + `,"strict":` + strconv.FormatBool(strict) + `}}`
		if reason := g.line([]byte(line)); reason != "" || g.endpoint.strict != strict {
			t.Errorf("strict %t: %q, %t", strict, reason, g.endpoint.strict)
		}
	}
	// A strict run has no plain address on the network. It has the socket.
	strict := func(line string) []byte { return []byte(strings.Replace(line, `"strict":false`, `"strict":true`, 1)) }
	for line, want := range map[string]string{
		own("null", "address", strings.Replace(atHome, "https", "http", 1)): plainAddress,
		own("null", "address", atHome):                                      "",
		own("null", "socket", aSocket):                                      "",
	} {
		if got := newGateway(netip.Prefix{}, 0, append(everyChatList(t), lists(t)), io.Discard).line(strict(line)); got != want {
			t.Errorf("strict, %s: %q, want %q", line, got, want)
		}
	}
}

func TestAKnownAddressCannotBeGiven(t *testing.T) {
	made := `"made-up-` + rand.Text() + `"`
	named := func(credential, scheme, name string, port int) string {
		return own(credential, "address", `{"scheme":"`+scheme+`","name":"`+name+`","port":`+strconv.Itoa(port)+`,"path":"/v1"}`)
	}
	cases := map[string][2]string{
		"claude with an address":     {`{"endpoint":{"kind":"claude","credential":` + made + `,"strict":false,"address":` + atHome + `}}`, given},
		"claude with its own":        {`{"endpoint":{"kind":"claude","credential":` + made + `,"strict":false,"address":{"scheme":"https","name":"api.anthropic.com","port":443,"path":""}}}`, given},
		"claude with a socket":       {`{"endpoint":{"kind":"claude","credential":` + made + `,"strict":false,"socket":` + aSocket + `}}`, given},
		"openrouter with an address": {`{"endpoint":{"kind":"openrouter","credential":` + made + `,"strict":false,"address":` + atHome + `}}`, given},
		"openrouter with null":       {`{"endpoint":{"kind":"openrouter","credential":` + made + `,"strict":false,"address":null}}`, given},
		"openrouter with a socket":   {`{"endpoint":{"kind":"openrouter","credential":` + made + `,"strict":false,"socket":` + aSocket + `}}`, given},
		"a credential over http":     {named(made, "http", "models.example", 443), noHTTPS},
	}
	for _, name := range []string{"api.anthropic.com", "openrouter.ai"} {
		cases["own at "+name] = [2]string{named(made, "https", name, 443), given}
		cases["own at another port of "+name] = [2]string{named(made, "https", name, 8443), given}
		cases["own at "+name+" over http"] = [2]string{named("null", "http", name, 80), given}
		cases["own at an escaped "+name] = [2]string{named("null", "https", `\u006`+strconv.FormatInt(int64(name[0]&15), 16)+name[1:], 443), given}
		// The other spellings of the same name are refused as every name is that is not in its one form.
		for _, spelled := range []string{strings.ToUpper(name), name + ".", " " + name, "x@" + name, name + ":443", name + "/", strings.Replace(name, ".", "%2e", 1),
			strings.Replace(name, ".", "。", 1), strings.Replace(name, "a", "ａ", 1), strings.Replace(name, "p", "p\u200b", 1)} {
			cases["own at "+strconv.QuoteToASCII(spelled)] = [2]string{named("null", "https", spelled, 443), badPlace}
		}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			endsWith(t, []string{tc[0]}, tc[1], func(out string) bool {
				return strings.Contains(out, "made-up") || strings.Contains(out, "example") || strings.Contains(out, "anthropic") || strings.Contains(out, "openrouter")
			})
		})
	}
	// The two known ones are where the program says, on port 443, whatever else a line says.
	for kind, want := range map[string]string{"claude": "https://api.anthropic.com/x", "openrouter": "https://openrouter.ai/api/v1/x"} {
		g := newGateway(netip.Prefix{}, 0, append(everyChatList(t), lists(t)), io.Discard)
		if reason := g.line([]byte(`{"endpoint":{"kind":"` + kind + `","credential":` + made + `,"strict":false}}`)); reason != "" {
			t.Fatal(reason)
		}
		req, err := g.request(context.Background(), "/x", nil)
		if err != nil || req.URL.String() != want || g.endpoint.port != "443" {
			t.Errorf("%s: %v, %v, port %s", kind, req, err, g.endpoint.port)
		}
	}
}

// here is a gateway in the test's own process, fed with a first line and the address of the stand-ins.
func here(t *testing.T, first string) (*gateway, *buffer) {
	t.Helper()
	lists, err := Load(body(t, chatLists("pi", kindOwn)))
	if err != nil {
		t.Fatal(err)
	}
	out := &buffer{}
	g := newGateway(netip.Prefix{}, 0, []*Lists{lists}, out)
	if reason := g.line([]byte(first)); reason != "" {
		t.Fatalf("the first line: %s", reason)
	}
	if !g.endpoint.socket {
		if reason := g.line([]byte(`{"addresses":["127.0.0.1"]}`)); reason != "" {
			t.Fatal(reason)
		}
	}
	return g, out
}

// trust lets a gateway in the test's own process trust the authority of the stand-ins, as the test builds do.
func trust(t *testing.T) {
	t.Helper()
	_, authorityOverride, _ = strings.Cut(testLinks, "main.authorityOverride=")
	portOverride = "1" // it is for the known endpoints: an own one has the port that its line gives
	t.Cleanup(func() { authorityOverride, portOverride = "", "" })
}

// passed sends a request of a session on. It returns the answer, or false when the session's connection was cut.
func passed(t *testing.T, g *gateway, placeholder string) (res *httptest.ResponseRecorder, ok bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res = httptest.NewRecorder()
	defer func() {
		if e := recover(); e != nil {
			if e != http.ErrAbortHandler {
				panic(e)
			}
			ok = false
		}
	}()
	r := httptest.NewRequest("POST", "/base"+pathChat, nil)
	r.Header.Set("Authorization", "Bearer "+placeholder)
	r.Header.Set("X-Api-Key", placeholder)
	g.pass(ctx, res, r, &session{name: "a", program: "pi", counts: map[tally]int{}}, pathChat, []byte(aChat))
	return res, true
}

// plain is a stand-in for a server without TLS.
func plain(t *testing.T, l net.Listener, a behaviour) *standIn {
	t.Helper()
	s := &standIn{address: l.Addr().String()}
	srv := &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.Lock()
		s.requests = append(s.requests, got{r.Method, r.RequestURI, r.Host, "", r.Header.Clone(), body})
		s.Unlock()
		a(w, r, body)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return s
}

func listen(t *testing.T, network, address string) net.Listener {
	t.Helper()
	l, err := net.Listen(network, address)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func atPort(scheme string, l net.Addr) string {
	return `{"scheme":"` + scheme + `","name":"models.example","port":` + strconv.Itoa(l.(*net.TCPAddr).Port) + `,"path":"/base"}`
}

func TestNoCredentialNoHeader(t *testing.T) {
	made, placeholder := "made-up-"+rand.Text(), "made-up-placeholder-"+rand.Text()
	trust(t)
	folder, err := os.MkdirTemp("", "gw") // the path of a socket is short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(folder)
	socketOverride = filepath.Join(folder, "s")
	defer func() { socketOverride = "" }()

	overHTTP, onSocket := listen(t, "tcp", "127.0.0.1:0"), listen(t, "unix", socketOverride)
	plainly, through := plain(t, overHTTP, okay), plain(t, onSocket, okay)
	tlsPort := &net.TCPAddr{Port: standPort}
	safely := standAt(t, "127.0.0.1", testAuthority.leaf("models.example"), okay)

	host := func(l net.Addr) string { return "models.example:" + strconv.Itoa(l.(*net.TCPAddr).Port) }
	for name, tc := range map[string]struct {
		first      string
		server     *standIn
		host, want string
	}{
		"http, none":           {own("null", "address", atPort("http", overHTTP.Addr())), plainly, host(overHTTP.Addr()), ""},
		"https, none":          {own("null", "address", atPort("https", tlsPort)), safely, host(tlsPort), ""},
		"https, a credential":  {own(`"`+made+`"`, "address", atPort("https", tlsPort)), safely, host(tlsPort), "Bearer " + made},
		"socket, none":         {own("null", "socket", `{"path":"/base"}`), through, "localhost", ""},
		"socket, a credential": {own(`"`+made+`"`, "socket", `{"path":"/base"}`), through, "localhost", "Bearer " + made},
	} {
		t.Run(name, func(t *testing.T) {
			g, out := here(t, tc.first)
			before := len(tc.server.took())
			res, ok := passed(t, g, placeholder)
			if !ok || res.Code != 200 {
				t.Fatalf("got %d, %t; the gateway said %s", res.Code, ok, out.String())
			}
			took := tc.server.took()[before:]
			if len(took) != 1 {
				t.Fatalf("the server took %d requests", len(took))
			}
			q := took[0]
			values, there := q.header["Authorization"]
			if there != (tc.want != "") || strings.Join(values, "|") != tc.want {
				t.Errorf("authorization %q, want %q", values, tc.want)
			}
			if q.uri != "/base"+pathChat || q.host != tc.host {
				t.Errorf("it got %s for the host %s", q.uri, q.host)
			}
			if strings.Contains(headerText(q.header), placeholder) {
				t.Error("the server got the placeholder")
			}
			if strings.Contains(out.String(), made) || strings.Contains(out.String(), "example") {
				t.Errorf("the report %q holds the credential or the address", out.String())
			}
		})
	}
}

func TestNoRedirect(t *testing.T) {
	made := "made-up-" + rand.Text()
	trust(t)
	target := listen(t, "tcp", "127.0.0.1:0")
	elsewhere := plain(t, target, okay)
	for _, status := range []int{301, 302, 303, 307, 308} {
		redirect := func(w http.ResponseWriter, r *http.Request, _ []byte) {
			w.Header().Set("Location", "http://"+target.Addr().String()+"/x")
			w.WriteHeader(status)
		}
		l := listen(t, "tcp", "127.0.0.1:0")
		server := plain(t, l, redirect)
		g, _ := here(t, own("null", "address", atPort("http", l.Addr())))
		if res, ok := passed(t, g, made); !ok || res.Code != status {
			t.Errorf("%d: the session got %d, %t", status, res.Code, ok)
		}
		if n := len(server.took()); n != 1 {
			t.Errorf("%d: the server took %d requests", status, n)
		}
	}
	t.Run("https with a credential", func(t *testing.T) {
		server := standAt(t, "127.0.0.1", testAuthority.leaf("models.example"), func(w http.ResponseWriter, r *http.Request, _ []byte) {
			w.Header().Set("Location", "/again")
			w.WriteHeader(307)
		})
		g, _ := here(t, own(`"`+made+`"`, "address", atPort("https", &net.TCPAddr{Port: standPort})))
		if res, ok := passed(t, g, "p"); !ok || res.Code != 307 {
			t.Errorf("the session got %d, %t", res.Code, ok)
		}
		if n := len(server.took()); n != 1 {
			t.Errorf("the server took %d requests", n)
		}
	})
	if n := len(elsewhere.took()); n != 0 {
		t.Errorf("a redirect was followed %d times", n)
	}
}

// A name that leads elsewhere meets the check of the certificate, which nothing switches off.
func TestTheCertificateOfAnOwnEndpoint(t *testing.T) {
	made := "made-up-" + rand.Text()
	at := atPort("https", &net.TCPAddr{Port: standPort})
	for what, tc := range map[string]struct {
		cert       tls.Certificate
		credential string
	}{
		"of another name":             {testAuthority.leaf("other.example"), `"` + made + `"`},
		"of another name, none given": {testAuthority.leaf("other.example"), "null"},
		"of no known authority":       {newAuthority().leaf("models.example"), `"` + made + `"`},
	} {
		t.Run(what, func(t *testing.T) {
			trust(t)
			server := standAt(t, "127.0.0.1", tc.cert, okay)
			g, out := here(t, own(tc.credential, "address", at))
			if res, ok := passed(t, g, "p"); !ok || res.Code != 502 {
				t.Errorf("the session got %d, %t; want the words for a broken connection", res.Code, ok)
			}
			if n := len(server.took()); n != 0 {
				t.Errorf("the server took %d requests", n)
			}
			if s := out.String(); !strings.HasPrefix(s, `{"cut":`) || strings.Contains(s, made) || strings.Contains(s, "example") || strings.Contains(s, "127.0.0.1") {
				t.Errorf("the report is %q; want a cut that names neither the credential nor the address", s)
			}
		})
	}
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 5 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		if b, err := os.ReadFile(f); err != nil {
			t.Error(err)
		} else if !strings.HasSuffix(f, "_test.go") && strings.Contains(string(b), "InsecureSkipVerify") {
			t.Errorf("%s can switch the check of the certificate off", f)
		}
	}
}

// Once the addresses changed, no new request takes a connection to an old one, also not one whose answer was open when
// they changed. That answer still comes whole.
func TestNoRequestGoesToAnAddressThatWasReplaced(t *testing.T) {
	release := make(chan struct{})
	g, old, p := gate(t, "", func(w http.ResponseWriter, r *http.Request, body []byte) {
		if strings.Contains(string(body), `"stream":true`) {
			inTwo(release)(w, r, body)
			return
		}
		aReply(w, r, body)
	})
	_, port, _ := net.SplitHostPort(old.address)
	now := plain(t, listen(t, "tcp", "127.0.0.2:"+port), aReply)
	open := bufio.NewReader(chatStream(t, g, p).Body)
	if first, err := open.ReadString('\n'); err != nil || first != "data: one\n" {
		t.Fatalf("the first piece: %q, %v", first, err)
	}
	g.send("addresses", []string{"127.0.0.2"})
	q := g.beginChat("b", chatModel) // the line before it was taken
	ask := func() {
		t.Helper()
		if r := g.post(q, toChat, aChat); r.status != 200 {
			t.Fatalf("got %+v", r)
		}
		g.next("answered")
	}
	ask() // while the old answer is open
	close(release)
	if rest, err := io.ReadAll(open); err != nil || string(rest) != "\ndata: two\n\n"+allDone {
		t.Errorf("the rest of the open answer: %q, %v", rest, err)
	}
	g.next("answered")
	for range 3 {
		ask()
	}
	if len(old.took()) != 1 || len(now.took()) != 4 {
		t.Errorf("the old address took %d requests and the new one %d, want 1 and 4", len(old.took()), len(now.took()))
	}
}
