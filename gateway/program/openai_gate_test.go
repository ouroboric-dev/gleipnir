//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Each test of the model gate (sandbox/modelgate_test.go) has its twin here, at an endpoint of the operator's own, or a
// line that says why it needs none. The gate goes in a later change, and these tests take its place.
//
//	TestModelGatePassesTheAllowedModel       TestGatePassesTheModel
//	TestModelGateStreams                     TestGateStreams
//	TestModelGateRefuses                     TestGateRefuses; no allow file and an empty one: none, begin gives the model and
//	                                         holds at least one with a name (TestTheFirstLineNamesAnEndpoint)
//	TestModelGatePassesAnIdentityBody        TestGatePassesAnIdentityBody
//	TestModelGateRereadsTheAllowFile         TestGateKnowsTheModelOfEachSession: there is no file, begin gives the model
//	TestModelGateNeedsItsFlags               none: the endpoint comes on the first line (TestTheFirstLineNamesAnEndpoint),
//	                                         and the flags are those of every gateway (TestItListensOnOneAddress)
//	TestModelGateCapsRequestsInFlight        TestGateCapsRequestsInFlight: 4 of one session, not 8 in all
//	TestModelGateRefusalsKeepNoSlot          TestGateRefusalsKeepNoSlot
//	TestModelGateTimesOutASlowBody           TestGateTimesOutASlowBody
//	TestModelGateWindowDoesNotCutAStream     TestGateWindowDoesNotCutAStream
//	TestModelGateRefusesAStalledBodyPromptly TestGateRefusesAStalledBodyPromptly

const (
	toChat    = "/v1/chat/completions"
	chatModel = "maker/model-7b"
	aChat     = `{"model":"maker/model-7b","messages":[{"role":"user","content":"Say OK."}]}`
)

// chatLists is a file of lists for a program at a kind of endpoint, crafted: the lists of the recordings come later.
func chatLists(program, kind string) object {
	set := func(names ...string) object {
		o := object{}
		for _, n := range names {
			o[n] = "both"
		}
		return o
	}
	const call = "messages[].tool_calls[]<function>"
	fields := set("model", "max_tokens", "temperature", "stream", "stream_options", "stream_options.include_usage", "stop", "tool_choice", "reasoning_effort",
		"messages", "messages[].role", "messages[].content", "messages[].name", "messages[].tool_call_id", "messages[].reasoning_content", "messages[].reasoning",
		"messages[].content[]<text>.type", "messages[].content[]<text>.text", "messages[].content[]<text>.cache_control",
		"messages[].content[]<text>.cache_control<ephemeral>.type",
		"messages[].content[]<image_url>.type", "messages[].content[]<image_url>.image_url", "messages[].content[]<image_url>.image_url.url",
		"messages[].tool_calls", call+".type", call+".id", call+".function", call+".function.name", call+".function.arguments",
		"messages[].reasoning_details",
		"tools", "tools[]<function>.type", "tools[]<function>.function", "tools[]<function>.function.name", "tools[]<function>.function.description",
		"tools[]<function>.function.parameters", "tools[]<function>.function.strict")
	types := object{
		"messages[].content":                       set("(a string)", "(null)"),
		"messages[].content[]":                     set("text", "image_url"),
		"messages[].content[]<text>.cache_control": set("ephemeral"),
		"messages[].tool_calls[]":                  set("function"),
		"messages[].reasoning_details[]":           set("reasoning.text", "reasoning.summary", "reasoning.encrypted"),
		"stop[]":                                   set("(a string)"),
		"tools[]":                                  set("function"),
	}
	for _, typ := range []string{"reasoning.text", "reasoning.summary", "reasoning.encrypted"} {
		for _, f := range []string{"type", "format", "index", "id", "text", "signature", "summary", "data"} {
			fields["messages[].reasoning_details[]<"+typ+">."+f] = "both"
		}
	}
	if kind == kindOpenRouter {
		for _, f := range []string{"reasoning", "reasoning.effort", "reasoningEffort", "provider", "provider.data_collection", "provider.zdr", "provider.allow_fallbacks", "usage", "usage.include"} {
			fields[f] = "both"
		}
	}
	return object{"version": "1.2.3", "program": program, "endpoint": kind, "parts": object{"provider": "1.2.3", "stand-in": "1.2.3"},
		"signed_reasoning": program == "pi" || kind == kindOpenRouter, "roles": set("system", "user", "assistant", "tool"),
		"headers": set("user-agent", "accept", "x-session-id"), "fields": fields, "types": types,
		"free": set("tools[]<function>.function.parameters", call+".function.arguments")}
}

// everyChatList are made-up lists of both programs at both kinds of endpoint.
func everyChatList(t *testing.T) []*Lists {
	t.Helper()
	var out []*Lists
	for _, k := range chatKinds {
		l, err := Load(body(t, chatLists(k.program, k.kind)))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, l)
	}
	return out
}

// chatFiles writes the same lists, and returns the arguments that give them to the program.
func chatFiles(t *testing.T) []string {
	t.Helper()
	folder, args := t.TempDir(), []string(nil)
	for _, k := range chatKinds {
		file := filepath.Join(folder, k.String()+".json")
		if err := os.WriteFile(file, body(t, chatLists(k.program, k.kind)), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-lists", file)
	}
	return args
}

// chatAt starts a gateway with the first line and the lists of both programs, and gives it its beats.
func chatAt(t *testing.T, ldflags, first string) *program {
	t.Helper()
	return chatOn(t, ldflags, first, true)
}

// chatOn does so for an endpoint with addresses, or with a socket.
func chatOn(t *testing.T, ldflags, first string, addresses bool) *program {
	t.Helper()
	port := freePort(t)
	cmd := command(build(t, ldflags), "127.0.0.1/32", port)
	cmd.Args = append(cmd.Args, chatFiles(t)...)
	g := run(t, cmd, port)
	g.chat = true
	g.raw(first)
	if addresses {
		g.send("addresses", []string{"127.0.0.1"})
	}
	g.send("beat", true)
	if l := g.line(); l != `{"ready":{}}` {
		t.Fatalf("got %s, want ready", l)
	}
	g.beats(200 * time.Millisecond)
	return g
}

// beginChat begins a session of pi with a model of its own.
func (g *program) beginChat(name, model string) string {
	g.t.Helper()
	p := "made-up-placeholder-" + name + strings.Repeat("0", 20)
	g.send("begin", map[string]any{"placeholder": p, "name": name, "program": "pi", "models": []string{model}})
	g.begun(name)
	return p
}

// gate is a gateway before a server that answers as a does, and the placeholder of its one session.
func gate(t *testing.T, ldflags string, a behaviour) (*program, *standIn, string) {
	t.Helper()
	l := listen(t, "tcp", "127.0.0.1:0")
	server := plain(t, l, a)
	g := chatAt(t, ldflags, own("null", "address", `{"scheme":"http","name":"models.example","port":`+strconv.Itoa(l.Addr().(*net.TCPAddr).Port)+`,"path":"/v1"}`))
	return g, server, g.beginChat("a", chatModel)
}

func aReply(w http.ResponseWriter, _ *http.Request, _ []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Upstream", "llama")
	io.WriteString(w, `{"choices":[{"message":{"content":"OK"}}]}`)
}

func TestGatePassesTheModel(t *testing.T) {
	g, server, p := gate(t, "", aReply)
	r := g.post(p, toChat, aChat, "Content-Type", "text/plain", "User-Agent", "made-up/1", "X-Unlisted", "dropped", "X-Session-Id", "s")
	if r.status != 200 || r.body != `{"choices":[{"message":{"content":"OK"}}]}` || r.header.Get("X-Upstream") != "llama" {
		t.Errorf("got %+v; want the server's reply", r)
	}
	if a := g.next("answered"); a["name"] != "a" || a["path"] != pathChat || a["model"] != chatModel || a["status"] != 200.0 {
		t.Errorf("answered %v", a)
	}
	q := server.took()[0]
	if q.method != "POST" || q.uri != toChat || string(q.body) != aChat {
		t.Errorf("the server got %s %s %q; want the request as it was sent", q.method, q.uri, q.body)
	}
	if q.header.Get("Content-Type") != "application/json" || q.header.Get("User-Agent") != "made-up/1" || q.header.Get("X-Session-Id") != "s" ||
		q.header.Get("X-Unlisted") != "" || q.header.Get("Authorization") != "" || q.header.Get("Anthropic-Beta") != "" {
		t.Errorf("the server got the headers %v", q.header)
	}
	// A body of exactly 32 MiB is still at most 32 MiB.
	full := strings.Replace(aChat, "Say OK.", strings.Repeat("a", maxBody-len(aChat)+len("Say OK.")), 1)
	if r := g.post(p, toChat, full); r.status != 200 || len(server.took()[1].body) != maxBody {
		t.Errorf("a body of exactly 32 MiB: %d %s %v", r.status, r.body, r.err)
	}
}

// chatStream asks for a stream and returns its answer.
func chatStream(t *testing.T, g *program, p string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", "http://"+g.address("127.0.0.1")+toChat, strings.NewReader(strings.Replace(aChat, "{", `{"stream":true,`, 1)))
	req.Header.Set("Authorization", "Bearer "+p)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

// inTwo answers with a stream whose second piece waits for release.
func inTwo(release chan struct{}) behaviour {
	return func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		http.NewResponseController(w).Flush()
		select {
		case <-release:
			io.WriteString(w, "data: two\n\n"+allDone)
		case <-r.Context().Done():
		}
	}
}

func TestGateStreams(t *testing.T) {
	release := make(chan struct{})
	g, _, p := gate(t, "", inTwo(release))
	r := bufio.NewReader(chatStream(t, g, p).Body)
	if first, err := r.ReadString('\n'); err != nil || first != "data: one\n" {
		t.Fatalf("the first piece: %q, %v", first, err)
	}
	close(release) // only now does the server write the rest
	if rest, err := io.ReadAll(r); err != nil || string(rest) != "\ndata: two\n\n"+allDone {
		t.Errorf("the rest: %q, %v", rest, err)
	}
}

// openAIRefusal returns the text of a refusal in the form of the OpenAI protocol.
func openAIRefusal(t *testing.T, r reply) string {
	t.Helper()
	var body struct {
		Type  string
		Error struct{ Message, Type string }
	}
	if err := json.Unmarshal([]byte(r.body), &body); err != nil || body.Type != "" || body.Error.Type == "" || !strings.HasPrefix(body.Error.Message, "ygg-gateway refused") {
		t.Errorf("%d %q is not the protocol's form of a refusal", r.status, r.body)
	}
	return body.Error.Message
}

func TestGateRefuses(t *testing.T) {
	g, server, p := gate(t, "", aReply)
	auth := "Authorization: Bearer " + p + "\r\n"
	raw := func(method, target, headers, body string) reply {
		return g.rawRequest(method + " " + target + " HTTP/1.1\r\nHost: x\r\n" + auth + headers + "Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body)
	}
	long := strings.Repeat("a", maxBody)
	for _, c := range []struct {
		name, method, target, headers, body string
		want                                int
	}{
		{"another model", "POST", toChat, "", strings.Replace(aChat, "7b", "8b", 1), 403},
		{"the model with a space", "POST", toChat, "", strings.Replace(aChat, "maker", " maker", 1), 403},
		{"a load", "POST", "/models/load", "", aChat, 403},
		{"an unload", "POST", "/models/unload", "", aChat, 403},
		{"the slots", "GET", "/slots", "", "", 403},
		{"the metrics", "GET", "/metrics", "", "", 403},
		{"the props", "GET", "/props", "", "", 403},
		{"the model list", "GET", "/v1/models", "", "", 403},
		{"the model list of the server", "GET", "/models", "", "", 403},
		{"a client that waits, on another path", "POST", "/slots", "Expect: 100-continue\r\n", aChat, 403},
		{"a client that waits, for another model", "POST", toChat, "Expect: 100-continue\r\n", strings.Replace(aChat, "7b", "8b", 1), 403},
		{"the responses", "POST", "/v1/responses", "", aChat, 403},
		{"the older completions", "POST", "/v1/completions", "", aChat, 403},
		{"the messages of Claude", "POST", toMessages, "", aChat, 403},
		{"the hello of Claude Code", "HEAD", "/api/hello", "", "", 403},
		{"a GET of the path", "GET", toChat, "", "", 403},
		{"a PUT of the path", "PUT", toChat, "", aChat, 403},
		{"the path without the endpoint's", "POST", pathChat, "", aChat, 403},
		{"the path of another endpoint", "POST", "/api/v1/chat/completions", "", aChat, 403},
		{"a query", "POST", toChat + "?autoload=false", "", aChat, 403},
		{"an empty query", "POST", toChat + "?", "", aChat, 403},
		{"a trailing slash", "POST", toChat + "/", "", aChat, 403},
		{"an escaped slash", "POST", "/v1/chat%2Fcompletions", "", aChat, 403},
		{"a double slash", "POST", "/v1//chat/completions", "", aChat, 403},
		{"a dot segment", "POST", "/v1/x/../chat/completions", "", aChat, 403},
		{"another letter case", "POST", "/v1/Chat/completions", "", aChat, 403},
		{"an absolute target", "POST", "http://x" + toChat, "", aChat, 403},
		{"a lower case post", "post", toChat, "", aChat, 403},
		{"not JSON", "POST", toChat, "", "model=x", 400},
		{"cut JSON", "POST", toChat, "", strings.TrimSuffix(aChat, "}"), 400},
		{"JSON and more", "POST", toChat, "", aChat + " {}", 400},
		{"an array", "POST", toChat, "", "[" + aChat + "]", 400},
		{"no model", "POST", toChat, "", `{"messages":[]}`, 403},
		{"a model that is not a string", "POST", toChat, "", `{"model":["maker/model-7b"]}`, 403},
		{"two models", "POST", toChat, "", strings.Replace(aChat, "{", `{"model":"maker/model-7b",`, 1), 400},
		{"an escaped second model", "POST", toChat, "", strings.Replace(aChat, "{", `{"mod\u0065l":"other",`, 1), 400},
		{"not UTF-8", "POST", toChat, "", strings.Replace(aChat, "Say", "\xff", 1), 400},
		{"an upgrade", "POST", toChat, "Connection: Upgrade\r\nUpgrade: websocket\r\n", aChat, 403},
		{"an Upgrade header alone", "POST", toChat, "Upgrade: h2c\r\n", aChat, 403},
		{"a Connection that names upgrade", "POST", toChat, "Connection: keep-alive, upgrade\r\n", aChat, 403},
		{"a gzip body", "POST", toChat, "Content-Encoding: gzip\r\n", aChat, 403},
		{"identity then gzip", "POST", toChat, "Content-Encoding: identity, gzip\r\n", aChat, 403},
	} {
		r := raw(c.method, c.target, c.headers, c.body)
		if r.status != c.want {
			t.Errorf("%s: %d %q %v; want %d", c.name, r.status, r.body, r.err, c.want)
			continue
		}
		if c.method != "HEAD" {
			openAIRefusal(t, r)
		}
		if e := g.next("refused"); e["status"] != float64(c.want) || e["name"] != "a" {
			t.Errorf("%s: refused %v", c.name, e)
		}
	}
	if r := g.rawRequest("POST " + toChat + " HTTP/1.1\r\nHost: x\r\n" + auth + "Content-Length: " + strconv.Itoa(maxBody+1) + "\r\n\r\n"); r.status != 413 {
		t.Errorf("above 32 MiB: %d", r.status)
	}
	req, _ := http.NewRequest("POST", "http://"+g.address("127.0.0.1")+toChat, io.MultiReader(strings.NewReader(long), strings.NewReader("a")))
	req.Header.Set("Authorization", "Bearer "+p)
	if res, err := client.Do(req); err == nil { // the connection may end while the body is sent
		res.Body.Close()
		if res.StatusCode != 413 {
			t.Errorf("above 32 MiB, chunked: %d", res.StatusCode)
		}
	}
	// With no placeholder the form is the protocol's too, and the field that is refused is named.
	if r := g.post("made-up-placeholder-0000000000000", toChat, aChat); r.status != 401 {
		t.Errorf("no session: %d", r.status)
	} else {
		openAIRefusal(t, r)
	}
	r := g.post(p, toChat, strings.Replace(aChat, "{", `{"cache_prompt":true,`, 1))
	if text := openAIRefusal(t, r); r.status != 403 || !strings.Contains(text, `"cache_prompt"`) || !strings.Contains(text, "lists for pi 1.2.3 at own") {
		t.Errorf("a field that is not on the lists: %d %s", r.status, text)
	}
	if n := len(server.took()); n != 0 {
		t.Errorf("the server took %d requests", n)
	}
}

func TestGatePassesAnIdentityBody(t *testing.T) {
	g, server, p := gate(t, "", aReply)
	for _, encoding := range []string{"identity", ""} {
		if r := g.post(p, toChat, aChat, "Content-Encoding", encoding); r.status != 200 {
			t.Errorf("content-encoding %q: %d", encoding, r.status)
		}
	}
	if n := len(server.took()); n != 2 {
		t.Errorf("the server took %d requests, want 2", n)
	}
}

func TestGateKnowsTheModelOfEachSession(t *testing.T) {
	g, server, p := gate(t, "", aReply)
	q := g.beginChat("b", "other")
	ask := func(p, model string) int {
		return g.post(p, toChat, strings.Replace(aChat, chatModel, model, 1)).status
	}
	for _, c := range []struct {
		p, model string
		want     int
	}{{p, chatModel, 200}, {p, "other", 403}, {q, "other", 200}, {q, chatModel, 403}} {
		if got := ask(c.p, c.model); got != c.want {
			t.Errorf("%s: %d, want %d", c.model, got, c.want)
		}
	}
	g.finish("a")
	if got := ask(p, chatModel); got != 401 {
		t.Errorf("a session that ended: %d, want 401", got)
	}
	if n := len(server.took()); n != 2 {
		t.Errorf("the server took %d requests, want 2", n)
	}
}

// heldFirst holds the first n requests until release gives each a token, and says when each came.
func heldFirst(n int, came, release chan struct{}) behaviour {
	left := make(chan struct{}, n)
	for range n {
		left <- struct{}{}
	}
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		select {
		case <-left:
			came <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		default:
		}
		aReply(w, r, body)
	}
}

// arrived waits until a held request is at the server.
func arrived(t *testing.T, came chan struct{}) {
	t.Helper()
	select {
	case <-came:
	case <-time.After(10 * time.Second):
		t.Fatal("a request did not reach the server")
	}
}

func TestGateCapsRequestsInFlight(t *testing.T) {
	came, release := make(chan struct{}), make(chan struct{})
	g, server, p := gate(t, "", heldFirst(maxRequests, came, release))
	ended := make(chan int, maxRequests)
	for range maxRequests {
		go func() { ended <- g.post(p, toChat, aChat).status }()
		arrived(t, came)
	}
	if r := g.post(p, toChat, aChat); r.status != 503 {
		t.Errorf("one request too many: %d, want 503", r.status)
	} else {
		openAIRefusal(t, r)
	}
	if n := len(server.took()); n != maxRequests {
		t.Errorf("the server took %d requests, want %d", n, maxRequests)
	}
	release <- struct{}{}
	if s := <-ended; s != 200 {
		t.Fatalf("a held request ended with %d", s)
	}
	// The session has its answer a moment before the place is free.
	var last int
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if last = g.post(p, toChat, aChat).status; last != 503 {
			break
		}
	}
	if last != 200 {
		t.Errorf("after one ended, the next: %d, want 200", last)
	}
	close(release)
	for range maxRequests - 1 {
		<-ended
	}
}

func TestGateRefusalsKeepNoSlot(t *testing.T) {
	g, server, p := gate(t, "", aReply)
	for range 20 {
		if r := g.post(p, toChat, strings.Replace(aChat, chatModel, "other", 1)); r.status != 403 {
			t.Fatalf("another model: %d", r.status)
		}
	}
	if r := g.post(p, toChat, aChat); r.status != 200 || len(server.took()) != 1 {
		t.Errorf("after 20 refusals: %d, and the server took %d", r.status, len(server.took()))
	}
}

const shortBody = " -X main.bodyOverride=300ms"

// stalled sends the head of a request and the start of its body, and returns the status that comes.
func (g *program) stalled(p, target string) int {
	return g.rawRequest("POST " + target + " HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer " + p + "\r\nContent-Length: 100\r\n\r\n{\"mo").status
}

func TestGateTimesOutASlowBody(t *testing.T) {
	g, server, p := gate(t, shortBody, aReply)
	if s := g.stalled(p, toChat); s != 408 {
		t.Errorf("a body that stalls: %d, want 408", s)
	}
	if n := len(server.took()); n != 0 {
		t.Errorf("the server took %d requests", n)
	}
	if r := g.post(p, toChat, aChat); r.status != 200 {
		t.Errorf("after it: %d", r.status)
	}
}

func TestGateWindowDoesNotCutAStream(t *testing.T) {
	release := make(chan struct{})
	g, _, p := gate(t, shortBody, inTwo(release))
	r := bufio.NewReader(chatStream(t, g, p).Body)
	if first, err := r.ReadString('\n'); err != nil || first != "data: one\n" {
		t.Fatalf("the first piece: %q, %v", first, err)
	}
	time.Sleep(900 * time.Millisecond) // the stream outlives the time of a body
	close(release)
	if rest, err := io.ReadAll(r); err != nil || string(rest) != "\ndata: two\n\n"+allDone {
		t.Errorf("the rest: %q, %v", rest, err)
	}
}

func TestGateRefusesAStalledBodyPromptly(t *testing.T) {
	came, release := make(chan struct{}), make(chan struct{})
	g, _, p := gate(t, "", heldFirst(maxRequests, came, release)) // with the 60 seconds of a body
	from := time.Now()
	if s := g.stalled(p, "/slots"); s != 403 {
		t.Errorf("a body that stalls on a refused path: %d, want 403", s)
	}
	done := make(chan struct{}, maxRequests)
	for range maxRequests {
		go func() { g.post(p, toChat, aChat); done <- struct{}{} }()
		arrived(t, came)
	}
	if s := g.stalled(p, toChat); s != 503 {
		t.Errorf("a body that stalls past the limit: %d, want 503", s)
	}
	if took := time.Since(from); took > 5*time.Second {
		t.Errorf("the refusals took %s", took)
	}
	close(release)
	for range maxRequests {
		<-done
	}
}

func TestAProgramWithoutLists(t *testing.T) {
	l := listen(t, "tcp", "127.0.0.1:0")
	server := plain(t, l, aReply)
	port := freePort(t)
	cmd := command(build(t, ""), "127.0.0.1/32", port)
	cmd.Args = append(cmd.Args, chatFiles(t)[:2]...) // those of opencode at an own endpoint, and none of pi
	g := run(t, cmd, port)
	g.chat = true
	g.raw(own("null", "address", atPort("http", l.Addr())))
	g.send("addresses", []string{"127.0.0.1"})
	g.send("beat", true)
	g.next("ready")
	g.beats(200 * time.Millisecond)
	if r := g.post(g.beginChat("a", chatModel), "/base"+pathChat, aChat); r.status != 403 || !strings.Contains(openAIRefusal(t, r), noLists) {
		t.Errorf("got %+v", r)
	}
	if n := len(server.took()); n != 0 {
		t.Errorf("the server took %d requests", n)
	}
}

func TestTwoFilesForOneProgram(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lists.json")
	if err := os.WriteFile(file, body(t, chatLists("pi", kindOwn)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, twice := range []string{file, listsFile} {
		port := freePort(t)
		cmd := command(build(t, ""), "127.0.0.1/32", port)
		cmd.Args = append(cmd.Args, "-lists", file, "-lists", twice)
		g := run(t, cmd, port)
		if code := g.wait(); code != 1 || !strings.Contains(g.stderr.String(), badLists) {
			t.Errorf("exit %d, %q", code, g.stderr.String())
		}
	}
}
