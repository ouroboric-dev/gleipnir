//go:build linux

package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The tests run the program itself, built as the image builds it, and speak to it over its pipe and its port. Every
// token and placeholder is made up by the test.

// short is the silence limit of the test build.
const short = 700 * time.Millisecond

var builds struct {
	sync.Mutex
	dir  string
	done map[string]string
}

func TestMain(m *testing.M) {
	setUpTheStandIn()
	code := m.Run()
	if builds.dir != "" {
		os.RemoveAll(builds.dir)
	}
	os.Exit(code)
}

// build returns the program built with ldflags. Every build of a test reaches the stand-in in place of the
// provider: nothing may leave this machine.
func build(t *testing.T, ldflags string) string {
	t.Helper()
	return buildWith(t, ldflags, raceBuild)
}

func buildWith(t *testing.T, ldflags string, race bool) string {
	t.Helper()
	return buildLinked(t, ldflags+testLinks, race)
}

// buildLinked builds with exactly ldflags. Who calls it sees to it that the program can reach the stand-in alone.
func buildLinked(t *testing.T, ldflags string, race bool) string {
	t.Helper()
	key := ldflags + strconv.FormatBool(race)
	builds.Lock()
	defer builds.Unlock()
	if bin, ok := builds.done[key]; ok {
		return bin
	}
	if builds.dir == "" {
		dir, err := os.MkdirTemp("", "ygg-gateway-test-")
		if err != nil {
			t.Fatal(err)
		}
		builds.dir, builds.done = dir, map[string]string{}
	}
	bin := filepath.Join(builds.dir, "gateway"+strconv.Itoa(len(builds.done)))
	args := []string{"build", "-buildvcs=false", "-o", bin, "-ldflags", ldflags}
	if race {
		args = append(args, "-race")
	}
	if out, err := exec.Command("go", append(args, ".")...).CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	builds.done[key] = bin
	return bin
}

type buffer struct {
	sync.Mutex
	b bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.Lock()
	defer b.Unlock()
	return b.b.String()
}

type program struct {
	t              *testing.T
	cmd            *exec.Cmd
	mu             sync.Mutex // for in
	in             io.WriteCloser
	lines          chan string
	stdout, stderr buffer
	exited         chan struct{}
	port           int
	stopBeats      func()
	token          string
	answers        buffer // everything that a session was answered
	chat           bool   // its sessions are those of openai
	sessions       int    // that finishAndBegin began
}

func freePort(t *testing.T) int {
	t.Helper()
	port, err := nextPort()
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// lastPort is where nextPort goes on. It begins at random, since the tests can run twice at once on a machine.
var lastPort atomic.Int32

func init() { lastPort.Store(int32(12000 + mathrand.IntN(15000))) }

// nextPort returns a port on which nobody listens, and each one once. It is below those that Linux gives to whoever asks
// for any: one of these can be another's before the program listens on it.
func nextPort() (int, error) {
	var err error
	for range 1000 {
		port := int(lastPort.Add(1))
		var l net.Listener
		if l, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port)); err == nil {
			return port, l.Close()
		}
	}
	return 0, err
}

// Linux gives a port of its range to whoever asks for any, such as each connection that a test makes.
func TestNobodyIsGivenAFreePort(t *testing.T) {
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		t.Fatal(err)
	}
	var low, high int
	if _, err := fmt.Sscan(string(b), &low, &high); err != nil {
		t.Fatal(err)
	}
	if low < 32768 {
		t.Skipf("this machine gives ports from %d", low)
	}
	seen := map[int]bool{}
	for _, port := range []int{standPort, freePort(t), freePort(t)} {
		if port >= low && port <= high || seen[port] {
			t.Errorf("port %d is within %d to %d, or was taken before", port, low, high)
		}
		seen[port] = true
	}
}

// run starts cmd as a gateway and reads what it writes.
func run(t *testing.T, cmd *exec.Cmd, port int) *program {
	t.Helper()
	g := &program{t: t, cmd: cmd, lines: make(chan string, 10000), exited: make(chan struct{}), port: port, stopBeats: func() {}}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	g.in = in
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Stderr == nil {
		cmd.Stderr = &g.stderr
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		s := bufio.NewScanner(out)
		s.Buffer(nil, 1<<20)
		for s.Scan() {
			g.stdout.Write([]byte(s.Text() + "\n"))
			g.lines <- s.Text()
		}
		close(g.lines)
		cmd.Wait()
		close(g.exited)
	}()
	t.Cleanup(func() {
		g.stopBeats()
		cmd.Process.Kill() // SIGKILL leaves no core
		<-g.exited
		// The program is built with the race detector when the test is, and only its standard error says what it found.
		if errs := g.stderr.String(); strings.Contains(errs, "DATA RACE") {
			t.Errorf("a data race in the program:\n%s", errs)
		}
	})
	return g
}

// start runs the program on 127.0.0.1.
func start(t *testing.T, ldflags string) *program {
	t.Helper()
	return startOn(t, ldflags, "127.0.0.1/32")
}

func startOn(t *testing.T, ldflags, network string) *program {
	t.Helper()
	port := freePort(t)
	cmd := command(build(t, ldflags), network, port)
	cmd.Args = append(cmd.Args, chatFiles(t)...) // so that it takes an endpoint of each kind
	return run(t, cmd, port)
}

func command(bin, network string, port int) *exec.Cmd {
	return exec.Command(bin, "-network", network, "-port", strconv.Itoa(port), "-lists", listsFile)
}

func (g *program) raw(line string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	io.WriteString(g.in, line+"\n") // the program may have ended
}

func (g *program) send(key string, value any) {
	g.t.Helper()
	b, err := json.Marshal(map[string]any{key: value})
	if err != nil {
		g.t.Fatal(err)
	}
	g.raw(string(b))
}

func (g *program) beats(every time.Duration) {
	stop := make(chan struct{})
	var once sync.Once
	g.stopBeats = func() { once.Do(func() { close(stop) }) }
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(every):
				g.raw(`{"beat":true}`)
			}
		}
	}()
}

// line returns the next line of the program's output.
func (g *program) line() string {
	g.t.Helper()
	select {
	case l, ok := <-g.lines:
		if !ok {
			g.t.Fatalf("the program ended: %s", g.stderr.String())
		}
		return l
	case <-time.After(10 * time.Second):
		g.t.Fatalf("no line from the program; %s", g.stderr.String())
	}
	return ""
}

// claude is the first line's value for the endpoint claude, in a run that is not strict.
func claude(token string) map[string]any {
	return map[string]any{"kind": "claude", "credential": token, "strict": false}
}

// ready feeds a made-up token, an address and a beat, and waits for "ready".
func (g *program) ready() {
	g.t.Helper()
	g.token = "made-up-" + rand.Text()
	g.send("endpoint", claude(g.token))
	g.send("addresses", []string{"127.0.0.1"})
	g.send("beat", true)
	if l := g.line(); l != `{"ready":{}}` {
		g.t.Fatalf("got %s, want ready", l)
	}
}

// begin starts a session of a gateway that is ready, waits until a request with its placeholder is accepted, and
// returns the placeholder.
func (g *program) begin(name string) string {
	g.t.Helper()
	p := g.sendBegin(name)
	g.begun(name)
	return p
}

func (g *program) sendBegin(name string) string {
	g.t.Helper()
	p := rand.Text()
	g.send("begin", map[string]any{"placeholder": p, "name": name, "program": "claude-code", "models": []string{"claude-sonnet-5-5"}})
	return p
}

func (g *program) begun(name string) {
	g.t.Helper()
	if l := g.line(); l != `{"begun":{"name":"`+name+`"}}` {
		g.t.Fatalf("got %s, want begun of %s", l, name)
	}
}

// wait returns the program's exit code.
func (g *program) wait() int {
	g.t.Helper()
	select {
	case <-g.exited:
		return g.cmd.ProcessState.ExitCode()
	case <-time.After(10 * time.Second):
		g.t.Fatal("the program did not end")
	}
	return 0
}

func (g *program) address(host string) string { return net.JoinHostPort(host, strconv.Itoa(g.port)) }

func (g *program) listens() bool {
	c, err := net.Dial("tcp", g.address("127.0.0.1"))
	if err == nil {
		c.Close()
	}
	return err == nil
}

type conn struct {
	net.Conn
	r *bufio.Reader
}

func dial(t *testing.T, g *program, from, to string) *conn {
	t.Helper()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}
	c, err := d.Dial("tcp", g.address(to))
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	t.Cleanup(func() { c.Close() })
	return &conn{c, bufio.NewReader(c)}
}

// head sends the head of a request that asks to be told before it sends its body.
func (c *conn) head(method, target string, length int, headers ...string) {
	io.WriteString(c, method+" "+target+" HTTP/1.1\r\nHost: api.anthropic.com\r\nExpect: 100-continue\r\nContent-Length: "+
		strconv.Itoa(length)+"\r\n"+strings.Join(append(headers, ""), "\r\n")+"\r\n")
}

// status reads the next status line and its headers.
func (c *conn) status(t *testing.T) int {
	t.Helper()
	res, err := http.ReadResponse(c.r, nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	return res.StatusCode
}

// open starts a request of the session and returns once the program reads its body.
func open(t *testing.T, g *program, placeholder string) *conn {
	t.Helper()
	c := dial(t, g, "127.0.0.1", "127.0.0.1")
	c.head("POST", "/v1/messages?beta=true", 4, "Authorization: Bearer "+placeholder)
	if s := c.status(t); s != 100 {
		t.Fatalf("status %d, want 100 Continue", s)
	}
	io.WriteString(c, "{}")
	return c
}

// cut reports whether the connection ends with no answer.
func (c *conn) cut() bool {
	n, err := c.r.Read(make([]byte, 1))
	var ne net.Error
	return n == 0 && err != nil && !(errors.As(err, &ne) && ne.Timeout())
}

func TestFeed(t *testing.T) {
	g := start(t, "")
	time.Sleep(200 * time.Millisecond)
	if g.listens() {
		t.Error("it listens before the first line")
	}
	g.send("endpoint", claude("made-up-"+rand.Text()))
	g.send("beat", true)
	time.Sleep(200 * time.Millisecond)
	if g.listens() {
		t.Error("it listens at a beat before the addresses")
	}
	g.send("addresses", []string{"127.0.0.1", "127.0.0.3"})
	g.sendBegin("given-before-ready") // a restarted gateway gets the live sessions before it says ready
	time.Sleep(200 * time.Millisecond)
	if g.listens() {
		t.Error("it listens before a beat after the addresses")
	}
	g.send("beat", true)
	if l := g.line(); l != `{"ready":{}}` {
		t.Fatalf("got %s, want ready", l)
	}
	g.begun("given-before-ready") // only now is a request with its placeholder accepted
	if !g.listens() {
		t.Fatal("ready, and it does not listen")
	}
	g.send("addresses", []string{"127.0.0.2"})
	g.send("beat", true)
	g.send("end", map[string]any{"name": "given-before-ready"})
	g.ended("given-before-ready")
	g.in.Close()
	if code := g.wait(); code != 0 {
		t.Errorf("exit %d when standard input closes, want 0", code)
	}
}

func TestABadTokenEndsIt(t *testing.T) {
	made := "made-up-" + rand.Text() // 34 characters
	holds := func(out, value string) bool {
		return value != "" && strings.Contains(out, value) || len(value) > 0 && len(value) != 20 && strings.Contains(out, strconv.Itoa(len(value)))
	}
	if !holds("x "+made+" y", made) || !holds("a token of 34", made) {
		t.Fatal("control: the check does not find a planted value or length")
	}
	quote := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	token := func(s string) string {
		return `{"endpoint":{"kind":"claude","credential":` + quote(s) + `,"strict":false}}`
	}
	good := token(made)
	placeholder := rand.Text()
	begin := func(p, name string) string {
		return `{"begin":{"placeholder":"` + p + `","name":"` + name + `","program":"claude-code","models":["m"]}}`
	}
	const badToken, badFirst, badLine = "the endpoint's credential is not one", "the first line is not an endpoint", "a line that is not one of the protocol's"
	for name, tc := range map[string]struct {
		lines  []string
		secret string
		reason string
	}{
		"an empty token":                  {[]string{token("")}, "", badToken},
		"a token of 19 characters":        {[]string{token(made[:19])}, made[:19], badToken},
		"a token with a space":            {[]string{token(made[:10] + " " + made[10:])}, made[:10], badToken},
		"a token with a carriage return":  {[]string{token(made + "\r")}, made, badToken},
		"a token with a byte past ASCII":  {[]string{token(made + "é")}, made, badToken},
		"a token that is no string":       {[]string{`{"endpoint":{"kind":"claude","credential":12345678901234567890123,"strict":false}}`}, "12345678901234567890123", badToken},
		"a beat first":                    {[]string{`{"beat":true}`}, made, badFirst},
		"the endpoint with another key":   {[]string{strings.TrimSuffix(good, "}") + `,"beat":true}`}, made, badFirst},
		"a line that is no JSON":          {[]string{made}, made, badFirst},
		"the first line of before":        {[]string{`{"token":` + quote(made) + `}`}, made, badFirst},
		"a first line past the limit":     {[]string{strings.Repeat(" ", 2<<20) + good}, made, badFirst},
		"two objects on the first line":   {[]string{good + good}, made, badFirst},
		"a second first line":             {[]string{good, good}, made, "a second endpoint"},
		"a second one that is wrong":      {[]string{good, `{"endpoint":1}`}, made, "a second endpoint"},
		"later, a line that is no JSON":   {[]string{good, made}, made, badLine},
		"an unknown key":                  {[]string{good, `{"` + made + `":1}`}, made, badLine},
		"two keys":                        {[]string{good, `{"beat":true,"end":{"name":"a"}}`}, made, badLine},
		"a key twice":                     {[]string{good, `{"beat":true,"beat":true}`}, made, badLine},
		"two objects on a line":           {[]string{good, `{"beat":true}{"beat":true}`}, made, badLine},
		"a beat that is not true":         {[]string{good, `{"beat":false}`}, made, badLine},
		"an empty line":                   {[]string{good, ""}, made, badLine},
		"a line past the limit":           {[]string{good, `{"beat":` + strings.Repeat(" ", 2<<20) + `true}`}, made, badLine},
		"no address":                      {[]string{good, `{"addresses":[]}`}, made, badLine},
		"an IPv6 address":                 {[]string{good, `{"addresses":["::1"]}`}, made, badLine},
		"a name for an address":           {[]string{good, `{"addresses":["api.anthropic.com"]}`}, made, badLine},
		"a short placeholder":             {[]string{good, begin("short", "a")}, made, badLine},
		"a placeholder with a space":      {[]string{good, begin(placeholder+" x", "a")}, made, badLine},
		"a session with no name":          {[]string{good, begin(placeholder, "")}, made, badLine},
		"a session with no model":         {[]string{good, `{"begin":{"placeholder":"` + placeholder + `","name":"a","program":"claude-code","models":[]}}`}, made, badLine},
		"a session with another field":    {[]string{good, `{"begin":{"placeholder":"` + placeholder + `","name":"a","program":"claude-code","models":["m"],"x":1}}`}, made, badLine},
		"a session with no program":       {[]string{good, `{"begin":{"placeholder":"` + placeholder + `","name":"a","models":["m"]}}`}, made, badLine},
		"a program that is no string":     {[]string{good, `{"begin":{"placeholder":"` + placeholder + `","name":"a","program":["claude-code"],"models":["m"]}}`}, made, badLine},
		"a program that is not known":     {[]string{good, strings.Replace(begin(placeholder, "a"), "claude-code", "Claude-Code", 1)}, made, badLine},
		"a program of another endpoint":   {[]string{good, strings.Replace(begin(placeholder, "a"), "claude-code", "opencode", 1)}, made, badLine},
		"claude-code at openrouter":       {[]string{strings.Replace(good, "claude", "openrouter", 1), begin(placeholder, "a")}, made, badLine},
		"a placeholder of a live session": {[]string{good, begin(placeholder, "a"), begin(placeholder, "b")}, placeholder, "a placeholder that was used"},
		"a placeholder used before":       {[]string{good, begin(placeholder, "a"), `{"end":{"name":"a"}}`, begin(placeholder, "b")}, placeholder, "a placeholder that was used"},
		"a live name again":               {[]string{good, begin(placeholder, "a"), begin(rand.Text(), "a")}, placeholder, "a session that is there already"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			endsWith(t, tc.lines, tc.reason, func(out string) bool { return holds(out, tc.secret) || holds(out, made) })
		})
	}
}

// endsWith feeds the lines to the program. It must end for the reason, listen nowhere, and write nothing that leaks
// finds.
func endsWith(t *testing.T, lines []string, reason string, leaks func(out string) bool) {
	t.Helper()
	g := start(t, "")
	for _, l := range lines {
		g.raw(l)
	}
	if code := g.wait(); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	errs := g.stderr.String()
	if !strings.HasPrefix(errs, "ygg-gateway: ") || !strings.Contains(errs, reason) || strings.Count(errs, "\n") != 1 {
		t.Errorf("standard error = %q; want one line with %q", errs, reason)
	}
	if out := g.stdout.String() + errs; leaks(out) {
		t.Errorf("the output holds what a line gave, or its length: %q", out)
	}
	if g.listens() {
		t.Error("something listens")
	}
}

func TestPlaceholders(t *testing.T) {
	g := start(t, "")
	g.ready()
	g.beats(time.Second)
	p, gone := g.begin("a"), g.begin("ended")
	g.send("end", map[string]any{"name": "ended"})
	g.ended("ended")
	last := byte('A')
	if p[len(p)-1] == last {
		last = 'B'
	}
	for name, headers := range map[string][]string{
		"no placeholder":                 nil,
		"a wrong one":                    {"Authorization: Bearer " + rand.Text()},
		"one that differs in the last":   {"Authorization: Bearer " + p[:len(p)-1] + string(last)},
		"one cut short":                  {"Authorization: Bearer " + p[:len(p)-1]},
		"one with more after it":         {"Authorization: Bearer " + p + "x"},
		"one of a session that ended":    {"Authorization: Bearer " + gone},
		"one with no Bearer":             {"Authorization: " + p},
		"one with another word":          {"Authorization: bearer " + p},
		"one in another header":          {"X-Api-Key: " + p},
		"two authorizations, one good":   {"Authorization: Bearer " + p, "Authorization: Bearer " + p},
		"two placeholders in one header": {"Authorization: Bearer " + p + ", Bearer " + p},
	} {
		for _, request := range [][2]string{{"POST", "/v1/messages?beta=true"}, {"HEAD", "/api/hello"}, {"OPTIONS", "*"}} {
			c := dial(t, g, "127.0.0.1", "127.0.0.1")
			c.head(request[0], request[1], 1<<20, headers...)
			// The first status is the answer itself: the program never asked for the body.
			res, err := http.ReadResponse(c.r, &http.Request{Method: request[0]})
			if err != nil || res.StatusCode != 401 || !res.Close {
				t.Fatalf("%s, %s %s: %v, %v; want 401 and the connection closed, with no 100 Continue", name, request[0], request[1], res, err)
			}
			if request[0] != "POST" {
				continue
			}
			var body struct {
				Type  string
				Error struct{ Type, Message string }
			}
			raw, _ := io.ReadAll(res.Body)
			// The body never comes: the program closes the connection and waits for none of it.
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if !c.cut() {
				t.Errorf("%s: the connection stays open for the body", name)
			}
			if err := json.Unmarshal(raw, &body); err != nil || body.Type != "error" || body.Error.Type != "authentication_error" || !strings.HasPrefix(body.Error.Message, "ygg-gateway refused") {
				t.Errorf("%s: the answer %q is not the provider's form of a refusal", name, raw)
			}
			if strings.Contains(string(raw), p) || strings.Contains(string(raw), gone) {
				t.Errorf("%s: the answer %q holds a placeholder", name, raw)
			}
		}
	}
	// A sender that does not wait to be told: the program waits for none of the body.
	sends := dial(t, g, "127.0.0.1", "127.0.0.1")
	io.WriteString(sends, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n{")
	sends.SetReadDeadline(time.Now().Add(2 * time.Second))
	if s := sends.status(t); s != 401 {
		t.Errorf("a body on its way: %d, want 401", s)
	}
	io.Copy(io.Discard, io.LimitReader(sends.r, 1000))
	if !sends.cut() {
		t.Error("a body on its way: the connection stays open for the rest of it")
	}
	// Control: with the placeholder of a live session the program asks for the body.
	c := open(t, g, p)
	io.WriteString(c, "  ")
	if s := c.status(t); s != 403 {
		t.Errorf("a live session: %d; the body is no request of a model, so 403", s)
	}
	if out := g.stdout.String() + g.stderr.String(); strings.Contains(out, p) || strings.Contains(out, gone) {
		t.Errorf("the output holds a placeholder: %q", out)
	}
}

func TestEndCutsASession(t *testing.T) {
	g := start(t, "")
	g.ready()
	g.beats(time.Second)
	a, b := g.begin("a"), g.begin("b")
	a1, a2, other := open(t, g, a), open(t, g, a), open(t, g, b)
	g.send("end", map[string]any{"name": "a"})
	g.ended("a")
	// Both facts hold when "ended" is here: the requests are cut, and the placeholder is no longer taken.
	for i, c := range []*conn{a1, a2} {
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if !c.cut() {
			t.Errorf("request %d of the ended session is not cut", i+1)
		}
	}
	after := dial(t, g, "127.0.0.1", "127.0.0.1")
	after.head("POST", "/v1/messages?beta=true", 4, "Authorization: Bearer "+a)
	if s := after.status(t); s != 401 {
		t.Errorf("after ended: %d, want 401", s)
	}
	io.WriteString(other, "  ")
	if s := other.status(t); s != 403 {
		t.Errorf("the other session's request: %d, want its answer", s)
	}
	// An end of a session that the program does not know gets its answer too: a gateway that was started again may
	// never have had it. Both facts are true of it.
	g.send("end", map[string]any{"name": "never-begun"})
	g.ended("never-begun")
	// The name is free for the next try, which has its own placeholder.
	c := open(t, g, g.begin("a"))
	io.WriteString(c, "  ")
	if s := c.status(t); s != 403 {
		t.Errorf("the next try: %d", s)
	}
}

func TestItListensOnOneAddress(t *testing.T) {
	t.Run("one address", func(t *testing.T) {
		// 127.0.0.1 is the one address of the loopback interface in 127.0.0.0/8; 127.0.0.2 is this machine too.
		g := startOn(t, "", "127.0.0.0/8")
		g.ready()
		if c, err := net.Dial("tcp", g.address("127.0.0.2")); !errors.Is(err, syscall.ECONNREFUSED) {
			if err == nil {
				c.Close()
			}
			t.Errorf("a connection to another address of the machine: %v, want refused", err)
		}
	})
	t.Run("from outside the network", func(t *testing.T) {
		g := start(t, "")
		g.ready()
		out := dial(t, g, "127.0.0.2", "127.0.0.1")
		io.WriteString(out, "HEAD /api/hello HTTP/1.1\r\nHost: x\r\n\r\n")
		if !out.cut() {
			t.Error("a connection from outside the network got an answer")
		}
		in := dial(t, g, "127.0.0.1", "127.0.0.1")
		io.WriteString(in, "HEAD /api/hello HTTP/1.1\r\nHost: x\r\n\r\n")
		if s := in.status(t); s != 401 {
			t.Errorf("control: from inside the network: %d", s)
		}
	})
	t.Run("a network the machine is not in", func(t *testing.T) {
		g := startOn(t, "", "203.0.113.0/24")
		g.send("endpoint", claude("made-up-"+rand.Text()))
		g.send("addresses", []string{"127.0.0.1"})
		g.send("beat", true)
		if code := g.wait(); code != 1 || !strings.Contains(g.stderr.String(), "no one address in the network") {
			t.Errorf("exit %d, %q", code, g.stderr.String())
		}
	})
	for _, args := range [][]string{
		nil, {"-port", "1"}, {"-network", "127.0.0.1/32"}, {"-network", "::1/128", "-port", "1"}, {"-network", "127.0.0.1", "-port", "1"},
		{"-network", "127.0.0.1/32", "-port", "0"}, {"-network", "127.0.0.1/32", "-port", "65536"}, {"-network", "127.0.0.1/32", "-port", "1", "x"},
		{"-network", "127.0.0.1/32", "-port", "1", "-upstream", "x"},
	} {
		if len(args) > 4 {
			args = append([]string{"-lists", listsFile}, args...)
		}
		g := run(t, exec.Command(build(t, ""), args...), 0)
		if code := g.wait(); code != 2 || !strings.Contains(g.stderr.String(), "the arguments are wrong") {
			t.Errorf("%q: exit %d, %q", args, code, g.stderr.String())
		}
	}
}

func TestSilenceEndsIt(t *testing.T) {
	for override, want := range map[string]time.Duration{"": 8 * time.Second, "1h": 8 * time.Second, "-1s": 8 * time.Second, "x": 8 * time.Second, "300ms": 300 * time.Millisecond} {
		if got := silenceFor(override); got != want {
			t.Errorf("silenceFor(%q) = %s, want %s", override, got, want)
		}
	}
	flags := "-X main.silenceOverride=" + short.String()
	t.Run("silent from the start", func(t *testing.T) {
		g := start(t, flags)
		if code := g.wait(); code != 1 || !strings.Contains(g.stderr.String(), "no line for too long") {
			t.Errorf("exit %d, %q", code, g.stderr.String())
		}
	})
	t.Run("silent later", func(t *testing.T) {
		g := start(t, flags)
		g.ready()
		g.beats(short / 4)
		c := open(t, g, g.begin("a"))
		time.Sleep(3 * short)
		select {
		case <-g.exited:
			t.Fatalf("it ended while the beats came: %s", g.stderr.String())
		default:
		}
		g.stopBeats()
		from := time.Now()
		if code := g.wait(); code != 1 || !strings.Contains(g.stderr.String(), "no line for too long") {
			t.Errorf("exit %d, %q", code, g.stderr.String())
		}
		if took := time.Since(from); took > 4*short {
			t.Errorf("it ended %s after the last beat", took)
		}
		if !c.cut() {
			t.Error("the open request is not cut")
		}
	})
	t.Run("standard input closes", func(t *testing.T) {
		g := start(t, "")
		g.ready()
		c := open(t, g, g.begin("a"))
		g.in.Close()
		if code := g.wait(); code != 0 || !strings.Contains(g.stderr.String(), "standard input closed") {
			t.Errorf("exit %d, %q", code, g.stderr.String())
		}
		if !c.cut() {
			t.Error("the open request is not cut")
		}
	})
}

// A begin that is refused gets no "begun": who sends it must not take the session for accepted.
func TestABeginIsAnswered(t *testing.T) {
	g := start(t, "")
	g.ready()
	p := g.begin("a")
	g.send("begin", map[string]any{"placeholder": p, "name": "b", "program": "claude-code", "models": []string{"m"}})
	if code := g.wait(); code != 1 {
		t.Errorf("exit %d", code)
	}
	if out := g.stdout.String(); strings.Count(out, "begun") != 1 {
		t.Errorf("standard output %q; want one begun", out)
	}
}

// fullPipe returns the write end of a pipe that takes no more, and that nobody reads.
func fullPipe(t *testing.T) *os.File {
	t.Helper()
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		t.Fatal(err)
	}
	r, w := os.NewFile(uintptr(p[0]), "r"), p[1]
	if err := syscall.SetNonblock(w, true); err != nil {
		t.Fatal(err)
	}
	for _, chunk := range [][]byte{make([]byte, 4096), make([]byte, 1)} {
		for {
			if _, err := syscall.Write(w, chunk); errors.Is(err, syscall.EAGAIN) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := syscall.SetNonblock(w, false); err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(w), "w")
	t.Cleanup(func() { f.Close(); r.Close() })
	return f
}

// The program ends also when nobody takes the reason that it writes.
func TestItEndsWithAFullStandardError(t *testing.T) {
	for what, c := range map[string]struct {
		links string
		close bool
		code  int
	}{
		"silence":        {"-X main.silenceOverride=" + short.String(), false, 1},
		"a closed input": {"", true, 0},
	} {
		t.Run(what, func(t *testing.T) {
			port := freePort(t)
			cmd := command(build(t, c.links), "127.0.0.1/32", port)
			cmd.Stderr = fullPipe(t)
			g := run(t, cmd, port)
			g.ready()
			if c.close {
				g.in.Close()
			}
			select {
			case <-g.exited:
			case <-time.After(5 * time.Second):
				t.Fatal("the program did not end")
			}
			if code := g.cmd.ProcessState.ExitCode(); code != c.code {
				t.Errorf("exit %d, want %d", code, c.code)
			}
		})
	}
}

// coreLimit returns the soft and the hard core limit of a process.
func coreLimit(t *testing.T, limits []byte) string {
	t.Helper()
	for _, l := range strings.Split(string(limits), "\n") {
		if rest, ok := strings.CutPrefix(l, "Max core file size"); ok {
			f := strings.Fields(rest)
			return f[0] + " " + f[1]
		}
	}
	t.Fatalf("no core limit in %q", limits)
	return ""
}

func readMemory(pid int) error {
	f, err := os.OpenFile("/proc/"+strconv.Itoa(pid)+"/mem", os.O_RDONLY, 0)
	if err == nil {
		f.Close()
	}
	return err
}

func TestItsMemoryIsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any process's memory")
	}
	control := exec.Command("sleep", "30")
	if err := control.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { control.Process.Kill(); control.Wait() })
	if err := readMemory(control.Process.Pid); err != nil {
		t.Skipf("this machine lets no process open its child's memory, so the test would show nothing: %v", err)
	}
	const unlimited = `ulimit -c unlimited 2>/dev/null || ulimit -c "$(ulimit -H -c)"; exec "$0" "$@"`
	before, err := exec.Command("sh", "-c", unlimited, "cat", "/proc/self/limits").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := coreLimit(t, before); got == "0 0" {
		t.Log("the hard core limit of this machine is 0: the case shows less than it should")
	} else {
		t.Logf("the program is started with the core limit %s", got)
	}
	bin, port := build(t, ""), freePort(t)
	args := command(bin, "127.0.0.1/32", port).Args
	crashing := exec.Command("sh", append([]string{"-c", unlimited}, args...)...)
	crashing.Env = []string{"GOTRACEBACK=crash"}
	for name, cmd := range map[string]*exec.Cmd{"as it is started": exec.Command(args[0], args[1:]...), "with no limit and GOTRACEBACK=crash": crashing} {
		g := run(t, cmd, port)
		pid := strconv.Itoa(cmd.Process.Pid)
		// Nothing was written to it, so it has read no line.
		var got string
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			limits, err := os.ReadFile("/proc/" + pid + "/limits")
			if err != nil {
				t.Fatalf("%s: %v; %s", name, err, g.stderr.String())
			}
			if got = coreLimit(t, limits); got == "0 0" && errors.Is(readMemory(cmd.Process.Pid), fs.ErrPermission) {
				break
			}
		}
		if got != "0 0" {
			t.Errorf("%s: before its first line the core limit is %s, want 0 0", name, got)
		}
		if err := readMemory(cmd.Process.Pid); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s: opening its memory: %v, want permission denied", name, err)
		}
		// And once it holds a token.
		g.ready()
		if err := readMemory(cmd.Process.Pid); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s: opening its memory with a token in it: %v, want permission denied", name, err)
		}
		g.in.Close()
		g.wait()
	}
}
