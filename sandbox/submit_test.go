package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/submit"
	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/schema"
)

// The tests of ygg-submit run the real script under node, in the layout of the work image: bin/ygg-submit,
// lib/ygg-submit/node_modules (ajv, installed from the lock file in assets/submit) and schemas/.
var (
	submitOnce sync.Once
	submitRoot string
	submitErr  error
)

// submitLayout builds the image's /opt/ygg once per test run and returns its root.
func submitLayout(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatal("node is needed for the sandbox tools' tests")
	}
	submitOnce.Do(func() {
		submitRoot, submitErr = buildSubmitLayout()
	})
	if submitErr != nil {
		t.Fatal(submitErr)
	}
	return submitRoot
}

func buildSubmitLayout() (string, error) {
	root, err := os.MkdirTemp("", "ygg-submit-")
	if err != nil {
		return "", err
	}
	lib := filepath.Join(root, "lib", "ygg-submit")
	for _, d := range []string{filepath.Join(root, "bin"), lib, filepath.Join(root, "schemas")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "ygg-submit.mjs"), []byte(submitScript), 0o755); err != nil {
		return "", err
	}
	if err := os.Symlink("ygg-submit.mjs", filepath.Join(root, "bin", "ygg-submit")); err != nil {
		return "", err
	}
	if err := writeSchemas(filepath.Join(root, "schemas")); err != nil {
		return "", err
	}
	// The image's own lock file, so the test and the image install the same tree.
	for f, body := range map[string]string{"package.json": submitPackage, "package-lock.json": submitLock} {
		if err := os.WriteFile(filepath.Join(lib, f), []byte(body), 0o644); err != nil {
			return "", err
		}
	}
	cmd := exec.Command("npm", "ci", "--prefix", lib, "--no-audit", "--no-fund")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", &installError{err, string(out)}
	}
	return root, nil
}

type installError struct {
	err error
	out string
}

func (e *installError) Error() string {
	return "npm ci of the test's ajv failed: " + e.err.Error() + "\n" + e.out
}

func TestMain(m *testing.M) {
	code := m.Run()
	if submitRoot != "" {
		os.RemoveAll(submitRoot)
	}
	os.Exit(code)
}

// rpc is one JSON-RPC answer.
type rpc struct {
	ID     any             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// toolResult is the result of a tools/call.
type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func (r toolResult) text() string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

// serve starts ygg-submit in dir for the contract, sends the requests as lines, closes its input and returns
// the answers by id.
func serve(t *testing.T, dir, contract string, requests ...map[string]any) map[int]rpc {
	t.Helper()
	return serveAt(t, submitLayout(t), dir, contract, requests...)
}

// serveAt is serve with the image layout at root.
func serveAt(t *testing.T, root, dir, contract string, requests ...map[string]any) map[int]rpc {
	t.Helper()
	var lines [][]byte
	for _, r := range requests {
		r["jsonrpc"] = "2.0"
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, b)
	}
	return serveLines(t, root, dir, contract, lines...)
}

// serveLines is serveAt with each request's line as it is written: Go's encoder escapes some characters that another
// client writes as they are.
func serveLines(t *testing.T, root, dir, contract string, lines ...[]byte) map[int]rpc {
	t.Helper()
	var in bytes.Buffer
	for _, l := range lines {
		in.Write(l)
		in.WriteByte('\n')
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second) // a server that hangs fails the test
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join(root, "bin", "ygg-submit")) // not the script itself: its first line names the image's node
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "YGG_OUTPUT_CONTRACT="+contract)
	cmd.Stdin = &in
	cmd.WaitDelay = 2 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ygg-submit: %v\n%s", err, stderr.String())
	}
	got := map[int]rpc{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var r rpc
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("ygg-submit wrote a line that is not JSON: %q", sc.Text())
		}
		id, ok := r.ID.(float64)
		if !ok {
			t.Fatalf("an answer with no numeric id: %s", sc.Text())
		}
		got[int(id)] = r
	}
	return got
}

func call(id int, tool string, args map[string]any) map[string]any {
	return map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}
}

// verdict submits doc inline and returns the tool's result.
func verdict(t *testing.T, dir, contract string, doc []byte) toolResult {
	t.Helper()
	var output any
	if err := json.Unmarshal(doc, &output); err != nil {
		t.Fatal(err)
	}
	got := serve(t, dir, contract, call(1, "submit", map[string]any{"output": output}))
	return toolOf(t, got[1])
}

func toolOf(t *testing.T, r rpc) toolResult {
	t.Helper()
	if r.Error != nil {
		t.Fatalf("a protocol error: %+v", r.Error)
	}
	var tr toolResult
	if err := json.Unmarshal(r.Result, &tr); err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestSubmitAnswersTheProtocol(t *testing.T) {
	got := serve(t, t.TempDir(), string(schema.ContractReview),
		map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"}}},
		map[string]any{"method": "notifications/initialized"},
		map[string]any{"id": 2, "method": "tools/list"},
		map[string]any{"id": 3, "method": "ping"},
		map[string]any{"id": 4, "method": "resources/list"},
		call(5, "nothing", map[string]any{}),
	)
	if len(got) != 5 {
		t.Fatalf("want 5 answers (the notification gets none), got %d: %+v", len(got), got)
	}
	var init struct {
		ProtocolVersion string         `json:"protocolVersion"`
		Capabilities    map[string]any `json:"capabilities"`
		ServerInfo      struct{ Name string }
	}
	if err := json.Unmarshal(got[1].Result, &init); err != nil || init.ProtocolVersion != "2025-06-18" || init.ServerInfo.Name != "ygg" || init.Capabilities["tools"] == nil {
		t.Errorf("initialize = %s, %v", got[1].Result, err)
	}
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(got[2].Result, &list); err != nil || len(list.Tools) != 2 {
		t.Fatalf("tools/list = %s, %v", got[2].Result, err)
	}
	byName := map[string]map[string]any{}
	for _, tool := range list.Tools {
		byName[tool.Name] = tool.InputSchema
	}
	if byName["submit"] == nil || byName["check"] == nil {
		t.Fatalf("the tools are %v; want submit and check", byName)
	}
	// The Anthropic API refuses a tool whose input schema has a oneOf, anyOf or allOf at its root (R21).
	for name, sch := range byName {
		for _, k := range []string{"oneOf", "anyOf", "allOf", "not", "enum"} {
			if _, ok := sch[k]; ok {
				t.Errorf("%s's input schema has %s at its root", name, k)
			}
		}
		if sch["type"] != "object" || sch["additionalProperties"] != false {
			t.Errorf("%s's input schema = %v; want a closed object", name, sch)
		}
	}
	// A review session's tools take no openapi_file; a contract session's do (TestSubmitShowsOpenAPIFileOnlyToAContractSession).
	if props, _ := byName["submit"]["properties"].(map[string]any); props["output"] == nil || props["file"] == nil || len(props) != 2 || byName["submit"]["required"] != nil {
		t.Errorf("submit's input schema = %v; want optional output and file", byName["submit"])
	}
	if props, _ := byName["check"]["properties"].(map[string]any); props["file"] == nil || len(props) != 1 {
		t.Errorf("check's input schema = %v; want file", byName["check"])
	}
	if got[3].Error != nil || string(got[3].Result) != "{}" {
		t.Errorf("ping = %+v", got[3])
	}
	if got[4].Error == nil || got[4].Error.Code != -32601 {
		t.Errorf("an unknown method answered %+v; want -32601", got[4])
	}
	if got[5].Error == nil || got[5].Error.Code != -32602 {
		t.Errorf("an unknown tool answered %+v; want -32602", got[5])
	}
}

const goodReview = `{"findings":[{"id":"a-1","source":"spec","severity":"major","location":"api/auth.go:42","claim":"No throttle.","status":"open"}]}`

func TestSubmitValidatesAgainstTheContract(t *testing.T) {
	dir := t.TempDir()
	if r := verdict(t, dir, "ygg.review/v1", []byte(goodReview)); r.IsError || !strings.Contains(r.text(), "accepted") {
		t.Errorf("a valid review answered %+v", r)
	}
	bad := strings.Replace(goodReview, `"location":"api/auth.go:42",`, "", 1)
	r := verdict(t, dir, "ygg.review/v1", []byte(bad))
	if !r.IsError || !strings.Contains(r.text(), "/findings/0") || !strings.Contains(r.text(), "location") {
		t.Errorf("a finding with no location answered %+v; want an error at /findings/0 naming location", r)
	}
	bad = strings.Replace(goodReview, "api/auth.go:42", "nowhere", 1)
	if r := verdict(t, dir, "ygg.review/v1", []byte(bad)); !r.IsError || !strings.Contains(r.text(), "/findings/0/location") {
		t.Errorf("a malformed location answered %+v; want an error at /findings/0/location", r)
	}
	// The rules the schema cannot say.
	dup := strings.Replace(goodReview, "]}", `,{"id":"a-1","source":"spec","severity":"minor","location":"x.go:1","claim":"c","status":"open"}]}`, 1)
	if r := verdict(t, dir, "ygg.review/v1", []byte(dup)); !r.IsError || !strings.Contains(r.text(), "/findings/1") || !strings.Contains(r.text(), "used twice") {
		t.Errorf("a repeated finding id answered %+v; want an error at /findings/1 saying used twice", r)
	}
	// check validates a draft in out/ and writes nothing; no contract is an error, not a pass.
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out", "r.json"), []byte(goodReview), 0o644); err != nil {
		t.Fatal(err)
	}
	got := serve(t, dir, "ygg.review/v1", call(1, "check", map[string]any{"file": "out/r.json"}), call(2, "submit", map[string]any{"file": "out/r.json"}))
	for id := 1; id <= 2; id++ {
		if r := toolOf(t, got[id]); r.IsError || !strings.Contains(r.text(), "accepted") {
			t.Errorf("call %d on a valid draft answered %+v", id, r)
		}
	}
	if r := verdict(t, dir, "ygg.nothing/v1", []byte(goodReview)); !r.IsError {
		t.Errorf("an unknown contract answered %+v; want an error", r)
	}
}

// A model may pass output as a JSON string that holds the object (the probe's finding, typed-boundaries R38): the
// server takes it as that object, and refuses a string that holds anything else, saying what it held.
func TestSubmitTakesAnOutputGivenAsAJSONString(t *testing.T) {
	dir := t.TempDir()
	submit := func(s string) toolResult {
		return toolOf(t, serve(t, dir, "ygg.review/v1", call(1, "submit", map[string]any{"output": s}))[1])
	}
	if r := submit(goodReview); r.IsError || !strings.Contains(r.text(), "accepted") {
		t.Errorf("a stringified valid review answered %+v", r)
	}
	bad := strings.Replace(goodReview, `"location":"api/auth.go:42",`, "", 1)
	if r := submit(bad); !r.IsError || !strings.Contains(r.text(), "/findings/0") {
		t.Errorf("a stringified review with no location answered %+v; want the contract errors", r)
	}
	for name, s := range map[string]string{"invalid JSON": `{"findings": [`, "an array": `[1, 2]`, "two documents": goodReview + goodReview} {
		r := submit(s)
		if !r.IsError || !strings.Contains(r.text(), "output is a string that does not hold one JSON object") {
			t.Errorf("a string holding %s answered %+v; want a refusal that says so", name, r)
		}
	}
}

func TestSubmitTakesALargeOutput(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(goodReview), &doc); err != nil {
		t.Fatal(err)
	}
	doc["notes"] = []string{}
	findings := doc["findings"].([]any)
	for i := range 80 {
		findings = append(findings, map[string]any{"id": "f-" + strconv.Itoa(i), "source": "spec", "severity": "minor", "location": "a.go:1",
			"claim": strings.Repeat("c", 3800), "status": "open"})
	}
	doc["findings"] = findings
	b, _ := json.Marshal(doc)
	if len(b) < 300_000 {
		t.Fatalf("the review is only %d bytes", len(b))
	}
	if r := verdict(t, t.TempDir(), "ygg.review/v1", b); r.IsError || !strings.Contains(r.text(), "accepted") {
		t.Errorf("a %d-byte review answered %.300s", len(b), r.text())
	}
}

func TestSubmitReadsOnlyDraftsInTheWorkspace(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(filepath.Join(out, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.json"), []byte(goodReview), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "ok.json"), []byte(goodReview), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "big.json"), append([]byte(goodReview[:len(goodReview)-1]+`,"notes":["`), append(bytes.Repeat([]byte("n"), 4<<20), []byte(`"]}`)...)...), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"link.json": filepath.Join(dir, "x.json"), "sub/inner.json": filepath.Join(out, "ok.json")} {
		if err := os.Symlink(target, filepath.Join(out, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(out, filepath.Join(dir, "outlink")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(out, "fifo.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(out, "dir.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	refused := []string{"../x.json", "out/../x.json", "/etc/passwd", filepath.Join(out, "ok.json"), "out/link.json", "out/sub/inner.json", "outlink/ok.json",
		"x.json", "out", "out/missing.json", "out/big.json", "", "out/ok.json/", "out/fifo.json", "out/dir.json"}
	var requests []map[string]any
	for i, f := range refused {
		requests = append(requests, call(i*2+1, "submit", map[string]any{"file": f}), call(i*2+2, "check", map[string]any{"file": f}))
	}
	pingID := len(refused)*2 + 1 // a FIFO must not hang the server: a later request is still answered
	requests = append(requests, map[string]any{"id": pingID, "method": "ping"})
	got := serve(t, dir, "ygg.review/v1", requests...)
	for i, f := range refused {
		for _, id := range []int{i*2 + 1, i*2 + 2} {
			if r := toolOf(t, got[id]); !r.IsError || strings.Contains(r.text(), "accepted") {
				t.Errorf("file %q (call %d) answered %+v; want a refusal", f, id, r)
			}
		}
	}
	if got[pingID].Error != nil || string(got[pingID].Result) != "{}" {
		t.Errorf("the ping after the refusals answered %+v", got[pingID])
	}
	// The draft that is fine is read, and nothing is written anywhere.
	before := listTree(t, dir)
	got = serve(t, dir, "ygg.review/v1", call(1, "submit", map[string]any{"file": "out/ok.json"}))
	if r := toolOf(t, got[1]); r.IsError {
		t.Errorf("a draft under out/ answered %+v", r)
	}
	if after := listTree(t, dir); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Errorf("the workspace changed:\n%v\n%v", before, after)
	}
	// Both fields, or neither, is a refusal too.
	got = serve(t, dir, "ygg.review/v1", call(1, "submit", map[string]any{}), call(2, "submit", map[string]any{"file": "out/ok.json", "output": map[string]any{}}), call(3, "submit", map[string]any{"output": []any{}}))
	for id := 1; id <= 3; id++ {
		if r := toolOf(t, got[id]); !r.IsError {
			t.Errorf("call %d answered %+v; want a refusal", id, r)
		}
	}
}

func TestSubmitAnswersWhenItIsBroken(t *testing.T) {
	// The script with no ajv beside it, as an image that lost its lib would have it.
	root := t.TempDir()
	for _, d := range []string{"bin", "schemas"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "ygg-submit.mjs"), []byte(submitScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ygg-submit.mjs", filepath.Join(root, "bin", "ygg-submit")); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatal("node is needed for the sandbox tools' tests")
	}
	got := serveAt(t, root, t.TempDir(), "ygg.review/v1", call(1, "submit", map[string]any{"output": map[string]any{}}), map[string]any{"id": 2, "method": "ping"})
	if r := toolOf(t, got[1]); !r.IsError || !strings.Contains(r.text(), "ygg-submit is broken") {
		t.Errorf("a submit with no ajv answered %+v; want an error result saying ygg-submit is broken", got[1])
	}
	if got[2].Error != nil {
		t.Errorf("the ping after answered %+v", got[2])
	}
}

func listTree(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, _ := d.Info()
		names = append(names, p+" "+info.Mode().String()+" "+strconv.FormatInt(info.Size(), 10)+" "+info.ModTime().String())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// gungnirTestdata returns gungnir's schema/testdata/contracts, read through the module the way a Go test of
// gungnir reads it.
func gungnirTestdata(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/ouroboric-dev/gungnir").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	return filepath.Join(strings.TrimSpace(string(out)), "schema", "testdata", "contracts")
}

// gungnirReasons returns gungnir's schema/testdata/reasons.json: for each labelled invalid fixture
// (contract-bad.keyless-flow-map-pair), the reason gungnir's error holds, and ygg-submit's must hold too.
func gungnirReasons(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(gungnirTestdata(t)), "reasons.json"))
	if err != nil {
		t.Fatal(err)
	}
	var reasons map[string]string
	if err := json.Unmarshal(data, &reasons); err != nil {
		t.Fatalf("reasons.json: %v", err)
	}
	return reasons
}

// parityDesign is the part of a design input that the cases are read with: the reference stylesheet and tokens.json,
// as a design session's workspace holds them under design/. A file that is nil is not there.
type parityDesign struct{ stylesheet, tokens *string }

// parityStylesheet holds the layout classes, the classes of the base components the cases use, and the steps 1 to 7 of
// data-gap, each step once however often the stylesheet names it, and a data-gap that is no number, which is no step.
// A class that only a comment names is no class of it.
const parityStylesheet = `.ds-page { max-width: 64rem; margin-inline: auto; }
.ds-page[data-width="narrow"] { max-width: 30rem; }
.ds-stack { display: grid; gap: var(--space-3); }
.ds-row { display: flex; flex-wrap: wrap; gap: var(--space-3); }
.ds-grid { display: grid; gap: var(--space-3); }
:is(.ds-stack, .ds-row, .ds-grid)[data-gap="1"] { gap: var(--space-1); }
:is(.ds-stack, .ds-row, .ds-grid)[data-gap="2"] { gap: var(--space-2); }
:is(.ds-stack, .ds-row, .ds-grid)[data-gap="3"] { gap: var(--space-3); }
:is(.ds-stack, .ds-row, .ds-grid)[data-gap="4"] { gap: var(--space-4); }
:is(.ds-stack, .ds-row, .ds-grid)[data-gap="5"] { gap: var(--space-5); }
:is(.ds-stack, .ds-row, .ds-grid)[data-gap="6"] { gap: var(--space-6); }
:is(.ds-stack, .ds-row, .ds-grid)[data-gap="7"] { gap: var(--space-7); }
.ds-row[data-gap="2"] > a { min-height: var(--target); }
.ds-stack[data-gap="wide"] { gap: 4rem; }
.ds-btn[data-variant="filled"] { background: var(--color-accent); color: var(--color-on-accent); }
.ds-btn[data-variant="outlined"] { background: transparent; color: var(--color-accent-text); }
/* The page frame was .ds-hero once:
   no rule styles it now. */
.ds-nav { display: flex; gap: var(--space-4); }
a.ds-link { color: var(--color-accent-text); }
.ds-image, .ds-icon { display: block; }
.ds-card { border-radius: var(--radius-md); padding: var(--space-4); }
.ds-card.is-selected { box-shadow: var(--shadow-card); }
`

// Odin's reading of the classes of a reference stylesheet (odin internal/design, Classes): the comments are taken
// out, and every name after a dot is a class. Odin's package is internal, so the two patterns are copied here, and the
// cases hold ygg-submit to them.
var (
	cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssClass   = regexp.MustCompile(`\.([A-Za-z_][A-Za-z0-9_-]*)`)
)

// classesOf lists the classes that css styles, sorted, each once, as Odin gives them to gungnir's check.
func classesOf(css string) []string {
	var out []string
	for _, m := range cssClass.FindAllStringSubmatch(cssComment.ReplaceAllString(css, ""), -1) {
		out = append(out, m[1])
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func parityTokens(button string) *string {
	s := `{"target": 44, "components": {"button": "` + button + `", "link": "underlined", "card": "bordered"}, "accepted": []}`
	return &s
}

// designOf returns the design input a case is read with, which its name says: the stylesheet above and the variant
// filled, unless the name takes a file away or names another variant.
func designOf(base string) parityDesign {
	css := parityStylesheet
	d := parityDesign{stylesheet: &css, tokens: parityTokens("filled")}
	switch {
	case strings.Contains(base, "-no-design"):
		return parityDesign{}
	case strings.Contains(base, "-no-stylesheet"):
		d.stylesheet = nil
	case strings.Contains(base, "-no-tokens"):
		d.tokens = nil
	case strings.Contains(base, "-primary-outlined"):
		d.tokens = parityTokens("outlined")
	case strings.Contains(base, "-primary-soft"):
		d.tokens = parityTokens("soft")
	}
	return d
}

// write puts the design input's files in the workspace dir, where a design session has them.
func (d parityDesign) write(t *testing.T, dir string) {
	t.Helper()
	for name, body := range map[string]*string{"reference/components.css": d.stylesheet, "tokens.json": d.tokens} {
		if body == nil {
			continue
		}
		file := filepath.Join(dir, "design", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(*body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// context is what gungnir's check of a page is given: what the document itself says, or what the join holds beside it
// (the screens a link may go to, the parts of each recipe and the product components the screen lists), and what Odin
// reads of the design input, as it reads it: the classes of the stylesheet (classesOf), the steps of data-gap with
// gungnir's GapSteps, and the variant of tokens.json's components.button. With no stylesheet ygg-submit does not read
// the classes, and gungnir's check of a prototype always does: it is given the classes of parityStylesheet, so a case
// with no stylesheet uses no other.
func (d parityDesign) context(screens []string, parts map[string][]string, products []string) schema.PrototypeContext {
	ctx := schema.PrototypeContext{Classes: classesOf(parityStylesheet), Screens: screens, Parts: parts, ProductComponents: products}
	if d.stylesheet != nil {
		ctx.Classes = classesOf(*d.stylesheet)
		ctx.GapSteps = schema.GapSteps(*d.stylesheet)
	}
	if d.tokens != nil {
		var tokens struct {
			Components struct {
				Button string `json:"button"`
			} `json:"components"`
		}
		if err := json.Unmarshal([]byte(*d.tokens), &tokens); err != nil {
			panic(err)
		}
		ctx.PrimaryButton = tokens.Components.Button
	}
	return ctx
}

// refused wraps the problems gungnir's check of the markup found, each with its pointer, as a contract's refusal.
func refused(c schema.Contract, problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return &schema.ValidationError{Contract: c, Errors: problems}
}

// under names each problem by the pointer of the markup it is about.
func under(pointer string, problems []string) []string {
	out := make([]string, len(problems))
	for i, p := range problems {
		out[i] = pointer + ": " + p
	}
	return out
}

// shellProblems is gungnir's CheckShell of each header and footer, with the design input: what Odin runs on an outline
// before any screen session starts, and on the joined design.
func shellProblems(shells []schema.Shell, ctx schema.PrototypeContext) []string {
	var problems []string
	for i, sh := range shells {
		at := "/shells/" + strconv.Itoa(i)
		problems = append(problems, under(at+"/header", schema.CheckShell(sh.Header, ctx).Problems)...)
		problems = append(problems, under(at+"/footer", schema.CheckShell(sh.Footer, ctx).Problems)...)
	}
	return problems
}

// goVerdict is what gungnir says of a document: Decode into the contract's Go type, which also runs the Check
// methods, except where the type is missing or the two readers differ for a reason the case names. Of a UI design it
// is also what gungnir's check of the markup says, of each prototype (CheckPrototype) and each shell (CheckShell), with
// the design input d: gungnir leaves that check to Odin, and ygg-submit runs the part of it that it can.
func goVerdict(kind, name string, data []byte, d parityDesign) (err error, via string) {
	if name == "check-exit-code-float" {
		// The schema takes 1.0 as an integer, as JSON Schema says; Go's decoder refuses 1.0 for an int field. The
		// server follows the schema, so the case is compared with Validate.
		return schema.Validate(schema.ContractCheck, data), "Validate"
	}
	switch kind {
	case "design":
		_, err = schema.Decode[schema.Design](schema.ContractDesign, data)
	case "spec":
		if strings.HasPrefix(name, "spec-bad-check-") {
			// Spec.Check also runs the leaves rules (paths, nesting, consumes, ring), which ygg-submit does not.
			return schema.Validate(schema.ContractSpec, data), "Validate"
		}
		_, err = schema.Decode[schema.Spec](schema.ContractSpec, data)
	case "plan":
		_, err = schema.Decode[schema.Plan](schema.ContractPlan, data)
	case "reuse":
		_, err = schema.Decode[schema.ReuseReview](schema.ContractReuseReview, data)
	case "review":
		_, err = schema.Decode[schema.Review](schema.ContractReview, data)
	case "implement":
		_, err = schema.Decode[schema.Implement](schema.ContractImplement, data)
	case "conformance":
		_, err = schema.Decode[gungnir.Conformance](schema.ContractConformance, data)
	case "check":
		_, err = schema.Decode[schema.CheckResult](schema.ContractCheck, data)
	case "decisions":
		_, err = schema.Decode[schema.Decisions](schema.ContractDecisions, data)
	case "judgement":
		_, err = schema.Decode[schema.Judgement](schema.ContractJudgement, data)
	case "retro":
		_, err = schema.Decode[schema.Retro](schema.ContractRetro, data)
	case "ui":
		var ui schema.UI
		var rules *schema.ValidationError
		ui, err = schema.Decode[schema.UI](schema.ContractUI, data)
		if err != nil {
			// A design that its schema takes and a rule of the contract refuses is read whole all the same: Odin's join
			// runs the contract's rules and the check of the markup, and gives the reasons of both (odin's joinUI).
			if !errors.As(err, &rules) || schema.Validate(schema.ContractUI, data) != nil {
				break
			}
			if err := json.Unmarshal(data, &ui); err != nil {
				panic(err)
			}
		}
		if ui.Blocked == nil {
			// The design holds its own screens and recipes, so gungnir is given them, as Odin gives them (odin's uipage),
			// and ygg-submit reads them of the same document.
			var ids []string
			parts := map[string][]string{}
			for _, sc := range ui.Screens {
				ids = append(ids, sc.ID)
			}
			for _, c := range ui.Components {
				parts[c.Name] = []string{}
				for _, p := range c.Parts {
					parts[c.Name] = append(parts[c.Name], p.Part)
				}
			}
			var problems []string
			if rules != nil {
				problems = slices.Clone(rules.Errors)
			}
			problems = append(problems, shellProblems(ui.Shells, d.context(ids, nil, nil))...)
			for i, sc := range ui.Screens {
				at := "/screens/" + strconv.Itoa(i)
				ctx := d.context(ids, parts, sc.ProductComponents)
				problems = append(problems, under(at+"/prototype", schema.CheckPrototype(sc.Prototype, ctx).Problems)...)
				for j, st := range sc.States {
					problems = append(problems, under(at+"/states/"+strconv.Itoa(j)+"/prototype", schema.CheckPrototype(st.Prototype, ctx).Problems)...)
				}
			}
			err = refused(schema.ContractUI, problems)
		}
	case "ui-outline":
		var outline schema.UIOutline
		outline, err = schema.Decode[schema.UIOutline](schema.ContractUIOutline, data)
		if err == nil && outline.Blocked == nil {
			var ids []string
			for _, sc := range outline.Screens {
				ids = append(ids, sc.ID)
			}
			err = refused(schema.ContractUIOutline, shellProblems(outline.Shells, d.context(ids, nil, nil)))
		}
	case "ui-recipes":
		_, err = schema.Decode[schema.UIRecipes](schema.ContractUIRecipes, data)
	case "ui-screen":
		var screen schema.UIScreen
		screen, err = schema.Decode[schema.UIScreen](schema.ContractUIScreen, data)
		if err == nil && screen.Blocked == nil {
			err = refused(schema.ContractUIScreen, prototypeProblems(&screen, d))
		}
	case "ui-review":
		if name == "ui-review-width-float" {
			// The schema takes 390.0 as the integer 390, as JSON Schema says; Go's decoder refuses 390.0 for an int. The
			// server follows the schema, so the case is compared with Validate, as check-exit-code-float is.
			return schema.Validate(schema.ContractUIReview, data), "Validate"
		}
		_, err = schema.Decode[schema.UIReview](schema.ContractUIReview, data)
	case "contract":
		_, err = schema.Decode[schema.APIContract](schema.ContractAPI, data)
	case "scenarios":
		// The workspace of the case holds no step patterns and no binding contract, so ygg-submit reads the scenarios
		// as Decode does, with neither (Scenarios.Check).
		_, err = schema.Decode[schema.Scenarios](schema.ContractScenarios, data)
	case "run-record":
		// No Go type yet.
		return schema.Validate(schema.ContractRecord, data), "Validate"
	default:
		panic("no contract for " + kind)
	}
	return err, "Decode"
}

// joinScreens and joinParts are what a screen session's answer does not hold, and its workspace neither: the screens of
// the outline and the recipes, which only the join has. ygg-submit knows neither there, so a case of a screen's answer
// names no other screen, shows no other product component and names no other part.
var (
	joinScreens = []string{"home", "viewer"}
	joinParts   = map[string][]string{"photo-grid": {"root", "tile"}, "lightbox": {"root", "tile"}}
)

// prototypeProblems runs gungnir's CheckPrototype on the prototype of a screen and of each state, with the design input
// d, the screen's own list of product components, and what only the join has (joinScreens, joinParts).
func prototypeProblems(s *schema.UIScreen, d parityDesign) []string {
	ctx := d.context(joinScreens, joinParts, s.ProductComponents)
	problems := under("/prototype", schema.CheckPrototype(s.Prototype, ctx).Problems)
	for i, st := range s.States {
		problems = append(problems, under("/states/"+strconv.Itoa(i)+"/prototype", schema.CheckPrototype(st.Prototype, ctx).Problems)...)
	}
	return problems
}

var kindContracts = map[string]schema.Contract{
	"design": schema.ContractDesign, "spec": schema.ContractSpec, "plan": schema.ContractPlan, "reuse": schema.ContractReuseReview,
	"review": schema.ContractReview, "implement": schema.ContractImplement, "conformance": schema.ContractConformance,
	"check": schema.ContractCheck, "decisions": schema.ContractDecisions, "judgement": schema.ContractJudgement,
	"retro": schema.ContractRetro, "run-record": schema.ContractRecord, "ui": schema.ContractUI,
	"ui-outline": schema.ContractUIOutline, "ui-recipes": schema.ContractUIRecipes, "ui-screen": schema.ContractUIScreen,
	"ui-review": schema.ContractUIReview, "contract": schema.ContractAPI, "scenarios": schema.ContractScenarios,
}

func kindOf(base string) string {
	if strings.HasPrefix(base, "run-record-") {
		return "run-record"
	}
	for _, k := range []string{"ui-outline", "ui-recipes", "ui-screen", "ui-review"} {
		if strings.HasPrefix(base, k+"-") {
			return k
		}
	}
	kind, _, _ := strings.Cut(base, "-")
	return kind
}

// severalReasons are the parity cases that are refused for more than one reason, with how many. An element a
// prototype may not use is refused with each attribute it gives, so an element of another namespace is refused with the
// xmlns that puts it there. A screen id used twice leaves the flow to the screen it replaced with no screen. One case
// holds two runs of a link and a button. A component with no recipe is refused where the screen lists it and where its
// prototype shows it. Every other case that a rule refuses, and not the schema, is refused for one reason.
var severalReasons = map[string]int{
	"ui-screen-proto-bad-form-element":     2,
	"ui-screen-proto-bad-iframe":           2,
	"ui-screen-proto-bad-link-element":     3,
	"ui-screen-proto-bad-use-svg":          2,
	"ui-screen-proto-bad-namespace":        2,
	"ui-screen-proto-bad-prefixed-element": 2,
	"ui-screen-proto-bad-svg-other-xmlns":  2,
	"ui-screen-proto-bad-beside-two-runs":  2,
	"ui-outline-bad-screen-twice":          2,
	"ui-bad-missing-recipe":                2,
}

// wordedApart are the parity cases whose one reason ygg-submit words in another way than gungnir, in a rule of the
// recipes: gungnir names the family a property takes and lists the layout functions, and ygg-submit does neither. Both
// refuse the case at the same place.
var wordedApart = map[string]bool{
	"ui-bad-family": true, "ui-recipes-bad-family": true,
	"ui-bad-function": true, "ui-recipes-bad-function": true,
}

var (
	notWellFormed = regexp.MustCompile(`(: the markup is not well-formed XHTML)\b.*$`)
	notYAML       = regexp.MustCompile(`(: the document does not parse as YAML): .*$`)
)

// sameWords removes from a reason what the two readers word apart, on purpose: markup that is not well formed, and an
// API contract's text that is not YAML, are refused by each with the words of its own parser.
func sameWords(reasons []string) []string {
	out := make([]string, len(reasons))
	for i, r := range reasons {
		out[i] = notYAML.ReplaceAllString(notWellFormed.ReplaceAllString(r, "$1"), "$1")
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// placedApart are the labelled parity cases whose reason gungnir's schema validator words, and ajv otherwise: both
// refuse a blocked answer's contract field (/blocked/contract, gungnir#92). Their reason is checked by its place
// (refusedAt); every other labelled case's reason is in ygg-submit's refusal word for word.
var placedApart = map[string]bool{
	"conformance-bad.blocked-contract":      true,
	"implement-bad.blocked-contract-string": true,
}

// refusedAt tells whether a refusal of ygg-submit names the place of reason, a reason of gungnir's validator (a JSON
// pointer, a space, and its words), or a place under it.
func refusedAt(text, reason string) bool {
	place, _, _ := strings.Cut(reason, " ")
	for _, l := range strings.Split(text, "\n")[1:] {
		at, _, _ := strings.Cut(l, ": ")
		if at == place || strings.HasPrefix(at, place+"/") {
			return true
		}
	}
	return false
}

// reasonsOf returns the reasons of a refusal of ygg-submit: its lines, without the first, which names the contract, and
// without the note of the rules the check of the markup did not read.
func reasonsOf(text string) []string {
	lines := strings.Split(text, "\n")[1:]
	if n := len(lines); n > 0 && strings.HasPrefix(lines[n-1], "(document): this check reads ") {
		lines = lines[:n-1]
	}
	return lines
}

func TestSubmitAgreesWithGungnir(t *testing.T) {
	submitLayout(t)
	dirs := []string{gungnirTestdata(t), filepath.Join("testdata", "submit", "parity")}
	reasons := gungnirReasons(t)
	counts := map[string]int{}
	for _, d := range dirs {
		names, err := filepath.Glob(filepath.Join(d, "*.json"))
		if err != nil || len(names) == 0 {
			t.Fatalf("no fixtures in %s: %v", d, err)
		}
		for _, name := range names {
			base := strings.TrimSuffix(filepath.Base(name), ".json")
			kind := kindOf(base)
			contract, ok := kindContracts[kind]
			if !ok {
				t.Errorf("%s: no contract is named %q", name, kind)
				continue
			}
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			counts[d]++
			t.Run(base, func(t *testing.T) {
				design := designOf(base)
				want, via := goVerdict(kind, base, data, design)
				// A case says in its name what it is: one that both readers refuse for the wrong reason is no case. A
				// label (contract-bad.keyless-flow-map-pair) follows the verdict after a dot.
				stem, _, _ := strings.Cut(base, ".")
				if via == "Decode" && strings.Contains(stem, "-ok") && want != nil {
					t.Fatalf("the case is named ok, and gungnir (%s) refuses it: %v", via, want)
				}
				if via == "Decode" && (strings.Contains(stem, "-bad-") || strings.HasSuffix(stem, "-bad")) && want == nil {
					t.Fatalf("the case is named bad, and gungnir (%s) accepts it", via)
				}
				// The document goes in as a draft file, so its bytes (1.0, a null, a vertical tab) reach the
				// server as they are. The design input is beside it, as in a design session's workspace.
				dir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "out", "d.json"), data, 0o644); err != nil {
					t.Fatal(err)
				}
				design.write(t, dir)
				got := serve(t, dir, string(contract), call(1, "check", map[string]any{"file": "out/d.json"}))
				r := toolOf(t, got[1])
				if (want == nil) == r.IsError {
					t.Fatalf("gungnir (%s) says %v; ygg-submit says %+v", via, want, r)
				}
				if want == nil && !strings.Contains(r.text(), "accepted") {
					t.Errorf("accepted, but the text is %q", r.text())
				}
				if want == nil {
					return
				}
				// A labelled case's reason is in gungnir's reasons.json; ygg-submit gives it too, in go-yaml's words
				// where the text is no YAML that go-yaml reads. A case of placedApart is refused by the case's schema, in
				// the words of gungnir's validator, which ajv words otherwise: ygg-submit then refuses it at that place,
				// or under it.
				if reason, ok := reasons[base]; ok {
					switch {
					case !placedApart[base]:
						if !strings.Contains(r.text(), reason) {
							t.Errorf("gungnir refuses the case for %q; ygg-submit says %q", reason, r.text())
						}
					case schema.Validate(contract, data) == nil:
						t.Errorf("the case is in placedApart, and its schema takes it: gungnir refuses it for %q", reason)
					case strings.Contains(r.text(), reason):
						t.Errorf("the case is in placedApart, and ygg-submit gives gungnir's reason %q: take it off the list", reason)
					case !refusedAt(r.text(), reason):
						t.Errorf("gungnir's schema refuses the case for %q; ygg-submit refuses it at no place under it: %q", reason, r.text())
					}
				}
				lines := strings.Split(r.text(), "\n")
				for _, l := range lines[1:] {
					if !strings.HasPrefix(l, "/") && !strings.HasPrefix(l, "(document)") {
						t.Errorf("an error line with no pointer: %q", l)
					}
				}
				if len(lines) < 2 {
					t.Errorf("a refusal that lists no error: %q", r.text())
				}
				// Where a rule refuses the document, and not its schema, both readers give the same reasons. The schema's
				// own errors are worded by each validator, so they are not compared.
				var ve *schema.ValidationError
				if via != "Decode" || !errors.As(want, &ve) || schema.Validate(contract, data) != nil {
					return
				}
				theirs, ours := sameWords(ve.Errors), sameWords(reasonsOf(r.text()))
				t.Logf("gungnir:    %q\nygg-submit: %q", ve.Errors, reasonsOf(r.text()))
				if wordedApart[base] {
					// The place of a reason is all of it before its first colon and space.
					for _, list := range [][]string{theirs, ours} {
						for i, reason := range list {
							list[i], _, _ = strings.Cut(reason, ": ")
						}
					}
				}
				if !slices.Equal(theirs, ours) {
					t.Errorf("the reasons differ.\ngungnir:    %q\nygg-submit: %q", theirs, ours)
				}
				if n := max(severalReasons[base], 1); strings.HasPrefix(kind, "ui") && len(theirs) != n {
					t.Errorf("the case is refused for %d reasons, want %d: %q", len(theirs), n, theirs)
				}
			})
		}
	}
	t.Logf("compared %d fixtures of gungnir and %d parity cases", counts[dirs[0]], counts[dirs[1]])
}

// contractWith is a valid API contract whose one error answer gives its reason code the values of enum, each a line
// of a YAML list, followed by a comment of pad.
func contractWith(enum []string, pad string) string {
	var b strings.Builder
	b.WriteString("openapi: 3.1.0\ninfo: {title: Example Studio API, version: 0.1.0}\npaths:\n  /api/healthz:\n    get:\n" +
		"      operationId: getHealth\n      responses:\n        \"200\": {description: The server is up.}\n" +
		"        \"503\":\n          description: Down.\n          content:\n            application/json:\n              schema:\n" +
		"                type: object\n                required: [code]\n                properties:\n                  code:\n" +
		"                    type: string\n                    enum:\n")
	for _, v := range enum {
		b.WriteString("                      - " + v + "\n")
	}
	if pad != "" {
		b.WriteString("# " + pad + "\n")
	}
	return b.String()
}

// What the parity cases cannot hold as files, read by both readers: which values of an enum are strings, as go-yaml
// resolves a plain scalar (each case beside a string value, so the one value decides), and the limit of the text in
// bytes, which a text of two-byte characters passes in characters and not in bytes.
func TestSubmitReadsAContractAsGungnirDoes(t *testing.T) {
	submitLayout(t)
	limit := schema.MaxAPIContractBytes
	base := contractWith([]string{"refused"}, "")
	cases := map[string]string{
		"at the limit of bytes":    contractWith([]string{"refused"}, strings.Repeat("e", limit-len(base)-3)),
		"one byte over the limit":  contractWith([]string{"refused"}, strings.Repeat("e", limit-len(base)-2)),
		"over in bytes, not chars": contractWith([]string{"refused"}, strings.Repeat("é", limit/2)),
	}
	for _, v := range []string{
		"yes", "no", "on", "off", "y", "~", "null", "Null", "NULL", "nULL", "true", "True", "tRUE", "false",
		"0", "-0", "+1", "08", "017", "0x1F", "0x", "1_000", "_1", "1__0", "0x_1F", ".5", "._5", ".5_5", ".5e3", "1.", "+.5",
		"1e400", "-1e400", "1e-400", ".inf", ".iNf", "+.inf", "-.Inf", ".nan", "-", "+", "+-1",
		"9223372036854775807", "9223372036854775808", "-9223372036854775809", "18446744073709551615", "18446744073709551616",
		"0b101", "-0b101", "0o17", "0o+00", "0o_-24", "-0o+1", "0b" + strings.Repeat("1", 64), "0b" + strings.Repeat("1", 65),
		"2026-12-12", "2024-2-29", "2026-2-29", "2026-13-01", "2026-12-12T10:00:00Z", "2026-12-12t10:00:00Z",
		"2026-12-12 10:00:00", "2026-12-12 10:00:00Z", "2026-12-12T10:00:00", "2026-12-12T10:00:00.5+01:00", "20261-12-12",
		"1:20", "190:20:30", "!!str 08", "!!str yes", "!!int 1", "!!float 1", "\"08\"", "'yes'", "<<",
	} {
		cases["the value "+v] = contractWith([]string{"refused", v}, "")
	}
	// Where go-yaml v3 reads YAML otherwise than the yaml package, which ygg-submit parses with, ygg-submit reads it as
	// go-yaml does. Gungnir's corpus holds a case of each rule; these are more, from differential fuzzing.
	for name, extra := range map[string]string{
		"a flow map continued at column 0":              "x-a: {b: 1,\nc: 2}\n",
		"a quoted scalar continued at column 0":         "x-a: \"b\nc\"\n",
		"a comment glued to a flow end":                 "x-a: [b]# c\n",
		"a dash alone in a flow sequence":               "x-a: [-]\n",
		"a colon that opens a flow scalar after ?":      "x-a: {? :x}\n",
		"a question mark that opens a flow scalar":      "x-a: {?b: c}\n",
		"a question mark inside a flow scalar":          "x-a: {u: http://x?y}\n",
		"a keyless pair after an entry":                 "x-a: [b, : c]\n",
		"an empty explicit key in a flow sequence":      "x-a: [? : b]\n",
		"a colon glued to a flow scalar":                "x-a: {type:, string}\n",
		"a tag read on into the scalar":                 "x-a: !!str,studio\n",
		"a tag ended by a flow end":                     "x-a: [!!str]\n",
		"a colon at a line start":                       "x-a: b\n: c\n",
		"an answered question":                          "x-a:\n  ? b\n  : c\n",
		"a dash at a mapping's indentation":             "x-a:\n  b: c\n- d\n",
		"an indentless sequence":                        "x-a:\n- b\n- c\nx-d: e\n",
		"an anchor on an empty flow key":                "x-a: {&b: c}\n",
		"an anchor before a block mapping":              "x-a: &b\n  c: d\nx-e: *b\n",
		"a tab in a flow continuation":                  "x-a: [b,\n\tc]\n",
		"a tab left of a plain continuation in a flow":  "x-a: [b\n\tc]\n",
		"a tab only line":                               "x-a: b\n\t\n",
		"a key with no colon on its line":               "x-a:\n  b: c\n  d\n",
		"a next line in a block plain scalar":           "x-a:\n  b: c\u0085d\n",
		"a line separator in a quoted scalar":           "x-a: \"b\u2028c\"\n",
		"a paragraph separator in a comment":            "x-a: b # c\u2029d\n",
		"a lone surrogate pair half in a single escape": "x-a: \"\\uDC00\"\n",
	} {
		cases["the YAML with "+name] = contractWith([]string{"refused"}, "") + extra
	}
	cases["the YAML with CR line ends"] = strings.ReplaceAll(contractWith([]string{"refused"}, ""), "\n", "\r")
	cases["the YAML with a %TAG comment glued to its prefix"] = "%TAG !e! tag:e,2026#:\n---\n" + contractWith([]string{"refused"}, "")
	cases["the YAML with a tab after a directive"] = "%TAG !e! tag:e,2026:\n\t\n---\n" + contractWith([]string{"refused"}, "")
	names := slices.Sorted(maps.Keys(cases))
	var requests []map[string]any
	for i, name := range names {
		requests = append(requests, call(i, "submit", map[string]any{"output": map[string]any{"openapi": cases[name]}}))
	}
	got := serve(t, t.TempDir(), string(schema.ContractAPI), requests...)
	for i, name := range names {
		data, err := json.Marshal(schema.APIContract{OpenAPI: cases[name]})
		if err != nil {
			t.Fatal(err)
		}
		_, want := schema.Decode[schema.APIContract](schema.ContractAPI, data)
		r := toolOf(t, got[i])
		if (want == nil) == r.IsError {
			t.Errorf("%s: gungnir says %v; ygg-submit says %s", name, want, r.text())
			continue
		}
		// The schema's own errors are worded by each validator, so only a rule's reasons are compared.
		var ve *schema.ValidationError
		if want == nil || !errors.As(want, &ve) || schema.Validate(schema.ContractAPI, data) != nil {
			continue
		}
		if theirs, ours := sameWords(ve.Errors), sameWords(reasonsOf(r.text())); !slices.Equal(theirs, ours) {
			t.Errorf("%s: the reasons differ.\ngungnir:    %q\nygg-submit: %q", name, theirs, ours)
		}
	}
	for _, name := range []string{"at the limit of bytes", "the value refused"} {
		if _, ok := cases[name]; ok && toolOf(t, got[slices.Index(names, name)]).IsError {
			t.Errorf("%s: refused; the case is valid", name)
		}
	}
}

// TestSubmitShowsOpenAPIFileOnlyToAContractSession: a session of another contract is not told of openapi_file, in a
// tool's schema or its description, so its model does not try it.
func TestSubmitShowsOpenAPIFileOnlyToAContractSession(t *testing.T) {
	for _, c := range []schema.Contract{schema.ContractAPI, schema.ContractReview} {
		got := serve(t, t.TempDir(), string(c), map[string]any{"id": 1, "method": "tools/list"})
		var list struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				InputSchema struct {
					Properties map[string]any `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(got[1].Result, &list); err != nil || len(list.Tools) != 2 {
			t.Fatalf("%s: tools/list = %s, %v", c, got[1].Result, err)
		}
		for _, tool := range list.Tools {
			_, shown := tool.InputSchema.Properties["openapi_file"]
			told := strings.Contains(tool.Description, "openapi_file")
			if want := c == schema.ContractAPI; shown != want || told != want {
				t.Errorf("%s: %s shows openapi_file in its schema %v and its description %v; want %v", c, tool.Name, shown, told, want)
			}
		}
	}
}

// TestSubmitRefusesSomeYAMLThatGungnirReads lists what ygg-submit refuses and gungnir reads, for want of a cheap way to
// read it as go-yaml does: each is a false refusal, which the agent mends by writing the YAML plainly, and none a false
// pass. A case that one reader comes to read otherwise is no longer a difference, and leaves the list.
func TestSubmitRefusesSomeYAMLThatGungnirReads(t *testing.T) {
	base := contractWith([]string{"refused"}, "")
	cases := map[string]string{
		"nesting 2000 deep, past the yaml package's stack": base + "x-deep: " + strings.Repeat("[", 2000) + strings.Repeat("]", 2000) + "\n",
		"a tag with a %-escape":                            base + "x-a: !!st%72 studio\n",
		"a flow scalar of two lines run into a colon":      base + "x-a: [studio\n  and:, clients]\n",
		"101 lines of a flow collection at column 0":       base + "x-r: [a,\n" + strings.Repeat("b,\n", 100) + "c]\n",
		"lines at column 0 in a large text":                base + "x-f: \"" + strings.Repeat("f", 100_000) + "\"\nx-r: [a,\n" + strings.Repeat("b,\n", 49) + "c]\n",
	}
	names := slices.Sorted(maps.Keys(cases))
	var requests []map[string]any
	for i, name := range names {
		requests = append(requests, call(i, "submit", map[string]any{"output": map[string]any{"openapi": cases[name]}}))
	}
	got := serve(t, t.TempDir(), string(schema.ContractAPI), requests...)
	for i, name := range names {
		data, err := json.Marshal(schema.APIContract{OpenAPI: cases[name]})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := schema.Decode[schema.APIContract](schema.ContractAPI, data); err != nil {
			t.Errorf("%s: gungnir refuses it now (%v); it is no difference", name, err)
		}
		if r := toolOf(t, got[i]); !r.IsError || !strings.Contains(r.text(), "does not parse as YAML") {
			t.Errorf("%s: ygg-submit says %s; it is no difference", name, r.text())
		}
	}
}

// TestSubmitReadsALongOperationIdInLinearTime: the spaces around an operationId are looked for at its two ends. A
// regular expression that trims both ends took quadratic time on a long run of spaces inside the id: x, 300 000
// spaces and x took 67 seconds.
func TestSubmitReadsALongOperationIdInLinearTime(t *testing.T) {
	id := "x" + strings.Repeat(" ", 300_000) + "x"
	doc := strings.Replace(contractWith([]string{"refused"}, ""), "operationId: getHealth", `operationId: "`+id+`"`, 1)
	start := time.Now()
	got := serve(t, t.TempDir(), string(schema.ContractAPI), call(1, "submit", map[string]any{"output": map[string]any{"openapi": doc}}))
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("ygg-submit took %v", d)
	}
	if r := toolOf(t, got[1]); !r.IsError || !strings.Contains(r.text(), "the operationId is 300002 characters") {
		t.Errorf("ygg-submit says %s", r.text())
	}
}

// TestSubmitReadsALargeContractInLinearTime: ygg-submit reads a contract of up to MaxAPIContractBytes in time linear in
// its size, whatever it holds most of. Each case once took a quadratic time to read: an edit for each comment glued to
// a flow collection rebuilt the text (1 MiB of - [a]#c in 69 seconds), a scan from each tab or token back to its line's
// start (500 000 tabs in 29 seconds, one flow line of 500 000 entries in 64), and a rescan of the whole text for each
// line continued at column 0 (100 of them after 1 MiB in 26 seconds). Each is sent alone, so that its time is its own.
func TestSubmitReadsALargeContractInLinearTime(t *testing.T) {
	base := contractWith([]string{"refused"}, "")
	fill := func(head, unit, tail string) string { // head, unit as often as fits, then tail, within the limit
		return head + strings.Repeat(unit, (schema.MaxAPIContractBytes-len(head)-len(tail))/len(unit)) + tail
	}
	continued := "x-r: [a,\n" + strings.Repeat("b,\n", 149) + "c]\n" // more lines at column 0 than are indented
	// Each case is read as gungnir reads it, but for the lines at column 0, more than ygg-submit indents in a large text.
	cases := []struct{ name, doc string }{
		{"comments glued to flow sequences", fill(base+"x-a:\n", "- [a]#c\n", "")},
		{"tabs in a flow continuation", fill(base+"x-a: [a\n ", "\t", "b]\n")},
		{"tabs after a line break", fill("a\n", "\t", "b")},
		{"one flow line of many entries", fill(base+"x-a: [", "a,", "]\n")},
		{"flow sequences as keys", fill(base+"x-a:\n", "  ["+strings.Repeat("a,", 500)+"]: b\n", "")},
		{"block questions on one line", fill(base+"x-a:\n  ", "? ", "a\n")},
		{"a run of escaped backslashes", fill(base+"x-a: \"", `\\`, "x\"\n")},
		{"escaped apostrophes", fill(base+"x-a: \"", `\'`, "\"\n")},
		{"colons glued to flow scalars", fill(base+"x-a: [", "a:,", "]\n")},
		{"lines continued at column 0 after 1 MiB", fill(base+"x-f:\n", "  - a\n", continued)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if len(c.doc) > schema.MaxAPIContractBytes {
				t.Fatalf("the case is %d bytes, over the limit", len(c.doc))
			}
			start := time.Now()
			got := serve(t, t.TempDir(), string(schema.ContractAPI), call(1, "submit", map[string]any{"output": map[string]any{"openapi": c.doc}}))
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("ygg-submit took %v", d)
			}
			data, err := json.Marshal(schema.APIContract{OpenAPI: c.doc})
			if err != nil {
				t.Fatal(err)
			}
			_, want := schema.Decode[schema.APIContract](schema.ContractAPI, data)
			if strings.HasPrefix(c.name, "lines continued at column 0") {
				want = errors.New("more lines at column 0 than ygg-submit indents")
			}
			if r := toolOf(t, got[1]); r.IsError != (want != nil) {
				t.Errorf("gungnir says %v; ygg-submit says %.300s", want, r.text())
			}
		})
	}
}

// TestSubmitIndentsAtMostAHundredLines: a line of a flow collection or a quoted scalar at column 0 is read as go-yaml
// reads it by indenting it and scanning the text again; ygg-submit does that for up to 100 lines, and for fewer in a
// large text, as each scan reads all of it. Past that it refuses the text, which gungnir reads
// (TestSubmitRefusesSomeYAMLThatGungnirReads).
func TestSubmitIndentsAtMostAHundredLines(t *testing.T) {
	base := contractWith([]string{"refused"}, "")
	continued := func(lines int) string {
		return base + "x-r: [a,\n" + strings.Repeat("b,\n", lines-1) + "c]\n"
	}
	got := serve(t, t.TempDir(), string(schema.ContractAPI),
		call(1, "submit", map[string]any{"output": map[string]any{"openapi": continued(100)}}),
		call(2, "submit", map[string]any{"output": map[string]any{"openapi": continued(101)}}),
	)
	if r := toolOf(t, got[1]); r.IsError {
		t.Errorf("100 lines at column 0: %s", r.text())
	}
	if r := toolOf(t, got[2]); !r.IsError || !strings.Contains(r.text(), "too many lines of flow collections or quoted scalars are continued at column 0") {
		t.Errorf("101 lines at column 0: %s", r.text())
	}
}

// TestSubmitReadsARequestWithALineSeparator: a client's JSON encoder may write U+2028 and U+2029 as they are, as
// JavaScript's does (Go's escapes them); a request that holds one is still one line, and NEL is no line break.
func TestSubmitReadsARequestWithALineSeparator(t *testing.T) {
	var lines [][]byte
	for i, c := range []string{"\u2028", "\u2029", "\u0085"} {
		b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": i, "method": "tools/call", "params": map[string]any{
			"name": "submit", "arguments": map[string]any{"output": map[string]any{"openapi": contractWith([]string{"refused"}, "") + "x-note: \"a" + c + "b\"\n"}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, bytes.ReplaceAll(bytes.ReplaceAll(b, []byte(`\u2028`), []byte("\u2028")), []byte(`\u2029`), []byte("\u2029")))
	}
	if !bytes.Contains(lines[0], []byte("\u2028")) {
		t.Fatal("the request does not hold U+2028 as it is")
	}
	got := serveLines(t, submitLayout(t), t.TempDir(), string(schema.ContractAPI), lines...)
	for i := range lines {
		if r, ok := got[i]; !ok {
			t.Errorf("request %d has no answer", i)
		} else if tr := toolOf(t, r); tr.IsError {
			t.Errorf("request %d: %s", i, tr.text())
		}
	}
}

// The contract step writes its document as out/openapi.yaml and hands it in as it is, so no character of it is retyped
// into a JSON string: check and submit take openapi_file and read the file as the text of {"openapi": ...}. The text is
// the file's bytes, a byte-order mark kept, and must be UTF-8. Odin's adapters read it the same way (submit.Document).
func TestSubmitTakesTheContractAsAYAMLFile(t *testing.T) {
	submitLayout(t)
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(gungnirTestdata(t), name))
		if err != nil {
			t.Fatal(err)
		}
		var c schema.APIContract
		if err := json.Unmarshal(data, &c); err != nil {
			t.Fatal(err)
		}
		return c.OpenAPI
	}
	good, bad := read("contract-ok-content-smoke.json"), read("contract-bad-check-409.json")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "out", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"openapi.yaml": good, "api/bad.yaml": bad, "bom.yaml": "\ufeff" + good, "latin1.yaml": good + "# caf\xe9\n"} {
		if err := os.WriteFile(filepath.Join(dir, "out", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const contract = string(schema.ContractAPI)
	got := serve(t, dir, contract,
		call(1, "check", map[string]any{"openapi_file": "out/openapi.yaml"}),
		call(2, "submit", map[string]any{"openapi_file": "out/openapi.yaml"}),
		call(3, "check", map[string]any{"openapi_file": "out/api/bad.yaml"}),
		call(4, "submit", map[string]any{"openapi_file": "out/bom.yaml"}),
		call(5, "check", map[string]any{"openapi_file": "out/latin1.yaml"}),
		call(6, "check", map[string]any{"openapi_file": "../openapi.yaml"}),
		call(7, "submit", map[string]any{"openapi_file": "out/openapi.yaml", "output": map[string]any{}}),
		call(8, "check", map[string]any{"openapi_file": "out/openapi.yaml", "file": "out/openapi.yaml"}),
		call(9, "check", map[string]any{}),
	)
	for id := 1; id <= 2; id++ {
		if r := toolOf(t, got[id]); r.IsError || r.text() != "accepted: the document is a valid "+contract {
			t.Errorf("call %d: %+v; want accepted", id, r)
		}
	}
	// The file's refusal is gungnir's, of the same text.
	_, want := schema.Decode[schema.APIContract](schema.ContractAPI, mustJSON(t, schema.APIContract{OpenAPI: bad}))
	var ve *schema.ValidationError
	if !errors.As(want, &ve) {
		t.Fatalf("gungnir accepts the bad case: %v", want)
	}
	if r := toolOf(t, got[3]); !r.IsError || !slices.Equal(reasonsOf(r.text()), ve.Errors) {
		t.Errorf("the bad file: %q; want gungnir's %q", r.text(), ve.Errors)
	}
	// A byte-order mark is kept, as Odin keeps the bytes: the text then does not start with openapi:, and both refuse it
	// or take it alike.
	_, bom := schema.Decode[schema.APIContract](schema.ContractAPI, mustJSON(t, schema.APIContract{OpenAPI: "\ufeff" + good}))
	if r := toolOf(t, got[4]); r.IsError != (bom != nil) {
		t.Errorf("a file with a byte-order mark: %q; gungnir says %v", r.text(), bom)
	}
	for id, want := range map[int]string{
		5: "out/latin1.yaml is not UTF-8 text",
		6: "may not hold a .. segment",
		7: "submit takes one of output, file and openapi_file",
		8: "check takes one of file and openapi_file",
		9: "check takes one of file and openapi_file",
	} {
		if r := toolOf(t, got[id]); !r.IsError || !strings.Contains(r.text(), want) {
			t.Errorf("call %d: %q; want a refusal that says %q", id, r.text(), want)
		}
	}
	// Another contract has no openapi field to put the text in.
	other := serve(t, dir, "ygg.plan/v1", call(1, "submit", map[string]any{"openapi_file": "out/openapi.yaml"}))
	if r := toolOf(t, other[1]); !r.IsError || !strings.Contains(r.text(), "openapi_file is for ygg.contract/v1") {
		t.Errorf("openapi_file in a plan session: %q; want a refusal", r.text())
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ygg-submit knows exactly gungnir's contracts, each by its own id: a version it does not know, or a schema that is
// no contract (graph.yaml's), is refused, never checked against a schema of the same name.
func TestSubmitKnowsExactlyGungnirsContracts(t *testing.T) {
	block := regexp.MustCompile(`(?s)const CONTRACTS = \{(.*?)\};`).FindStringSubmatch(submitScript)
	if block == nil {
		t.Fatal("ygg-submit.mjs has no CONTRACTS table")
	}
	listed := map[string]string{}
	for _, m := range regexp.MustCompile(`'([^']+)':\s*'([^']+)'`).FindAllStringSubmatch(block[1], -1) {
		listed[m[1]] = m[2]
	}
	want := map[string]string{}
	for _, c := range schema.Contracts() {
		file, ok := c.SchemaFile()
		if !ok {
			t.Fatalf("gungnir has no schema for %s", c)
		}
		want[string(c)] = file
	}
	if !maps.Equal(listed, want) {
		t.Errorf("ygg-submit's contracts = %v; want schema.Contracts() %v", listed, want)
	}
	dir := t.TempDir()
	for _, c := range []string{"ygg.review/v2", "ygg.graph/v1", "ygg.review/v1x", "ygg.review", ""} {
		if r := verdict(t, dir, c, []byte(goodReview)); !r.IsError || !strings.Contains(r.text(), "is not a contract this session can submit") {
			t.Errorf("contract %q answered %+v; want a refusal", c, r)
		}
	}
	for _, c := range schema.Contracts() {
		if r := verdict(t, dir, string(c), []byte(`{}`)); strings.Contains(r.text(), "is not a contract") {
			t.Errorf("contract %s answered %+v; want it known", c, r)
		}
	}
}

// Every schema file of the gungnir module that is titled as a contract (ygg.<name>/v<n>) is in ygg-submit's table,
// whatever schema.Contracts() lists. The test above compares the table with that list, so a contract that gungnir
// ships as a schema and leaves out of the list would pass it; this one reads the files.
func TestSubmitHasEverySchemaTitledAsAContract(t *testing.T) {
	block := regexp.MustCompile(`(?s)const CONTRACTS = \{(.*?)\};`).FindStringSubmatch(submitScript)
	if block == nil {
		t.Fatal("ygg-submit.mjs has no CONTRACTS table")
	}
	dir := filepath.Join(filepath.Dir(gungnirTestdata(t)), "..")
	files, err := filepath.Glob(filepath.Join(dir, "*.schema.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no schemas in %s: %v", dir, err)
	}
	title := regexp.MustCompile(`"title":\s*"(ygg\.[a-z-]+/v[0-9]+)"`)
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		m := title.FindSubmatch(data)
		if m == nil {
			continue
		}
		if !strings.Contains(block[1], "'"+string(m[1])+"': '"+filepath.Base(f)+"'") {
			t.Errorf("%s is titled %s, and ygg-submit's CONTRACTS table has no entry for it", filepath.Base(f), m[1])
		}
	}
}

// The JSON Schema of a review does not say that a hold names a finding and a pass names none: gungnir's UIReview.Check
// does. ygg-submit holds the same rule and gives gungnir's own reason, so the session reads in its tool what Odin would
// answer after it. A blocked review is not checked, there as here.
func TestSubmitHoldsTheReviewRuleInGungnirsWords(t *testing.T) {
	submitLayout(t)
	dir := t.TempDir()
	const contract = "ygg.ui-review/v1"
	const finding = `{"widths":[390],"mode":"light","state":"","seen":"The name Example Studio touches the side of the window.",` +
		`"change":"Put the name in the ds-page.","verify":"The name is 12 pixels from the side or more."}`
	for name, c := range map[string]struct{ doc, want string }{
		"a hold with no finding": {`{"screen":"home","decision":"hold","findings":[]}`, "/findings: a hold names at least one finding"},
		"a hold with no list":    {`{"screen":"home","decision":"hold","keep":["The heading Example Studio."]}`, "/findings: a hold names at least one finding"},
		"a pass with a finding":  {`{"screen":"home","decision":"pass","findings":[` + finding + `]}`, "/findings: a pass holds no finding; what is no reason to hold goes in notes"},
	} {
		_, err := schema.Decode[schema.UIReview](schema.ContractUIReview, []byte(c.doc))
		var ve *schema.ValidationError
		if !errors.As(err, &ve) || len(ve.Errors) != 1 || ve.Errors[0] != c.want {
			t.Fatalf("%s: gungnir says %v; the test expects the one reason %q", name, err, c.want)
		}
		if err := schema.Validate(schema.ContractUIReview, []byte(c.doc)); err != nil {
			t.Fatalf("%s: the schema itself refuses the document, so the rule is not what is tested: %v", name, err)
		}
		r := verdict(t, dir, contract, []byte(c.doc))
		lines := strings.Split(r.text(), "\n")
		if !r.IsError || len(lines) != 2 || lines[1] != ve.Errors[0] {
			t.Errorf("%s: ygg-submit says %+v; want a refusal whose one reason is gungnir's %q", name, r, ve.Errors[0])
		}
	}
	for name, doc := range map[string]string{
		"a pass with no list":                        `{"screen":"home","decision":"pass"}`,
		"a hold with a finding":                      `{"screen":"home","decision":"hold","findings":[` + finding + `]}`,
		"a blocked review that says hold and no why": `{"blocked":{"reason":"No picture was attached."},"screen":"home","decision":"hold"}`,
	} {
		if _, err := schema.Decode[schema.UIReview](schema.ContractUIReview, []byte(doc)); err != nil {
			t.Fatalf("%s: gungnir refuses it: %v", name, err)
		}
		if r := verdict(t, dir, contract, []byte(doc)); r.IsError || r.text() != "accepted: the document is a valid "+contract {
			t.Errorf("%s: ygg-submit says %+v; want the plain acceptance", name, r)
		}
	}
}

// screenWith is a ygg.ui-screen/v1 document with the given prototype, state prototypes and product components.
func screenWith(t *testing.T, prototype string, products []string, states ...string) []byte {
	t.Helper()
	doc := map[string]any{
		"id": "home", "layout": "One column.", "sections": []any{map[string]any{"name": "Header", "content": "The Example Studio name."}},
		"base_components": []string{}, "product_components": products, "prototype": prototype,
	}
	if products == nil {
		doc["product_components"] = []string{}
	}
	var list []any
	for i, p := range states {
		list = append(list, map[string]any{"id": "state-" + strconv.Itoa(i), "prototype": p})
	}
	if list != nil {
		doc["states"] = list
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A screen's answer holds no recipe and no other screen, and its session's workspace holds neither the recipes nor the
// outline: what needs them the check accepts, and says so. What gungnir refuses whatever they are it refuses, in
// gungnir's words, with the pointer of the prototype it found it in.
func TestSubmitChecksAScreensPrototypesWithoutTheRecipesAndTheOutline(t *testing.T) {
	submitLayout(t)
	dir := t.TempDir()
	const contract = "ygg.ui-screen/v1"
	const shown = `<main class="ds-page hero" data-component="photo-grid"><figure data-part="nope"><img class="ds-image" src="placeholder.svg" alt="Example Studio"/></figure><a class="ds-link" href="checkout.html">Checkout</a></main>`
	accepted := map[string][]byte{
		"a part, a component and a link to a screen, which the join checks, and a class with no stylesheet": screenWith(t, shown, []string{"photo-grid"}),
		"a state that shows no product component":                                                           screenWith(t, shown, []string{"photo-grid"}, `<main class="ds-page"><p>Not found.</p></main>`),
		"a base component": screenWith(t, `<main class="ds-page"><div data-component="card"><a href="#top">Example Studio</a></div></main>`, nil),
		"data-part root in a product component, which gungnir takes when the recipe has the part": screenWith(t, `<main class="ds-page" data-component="photo-grid"><p data-part="root">x</p></main>`, []string{"photo-grid"}),
		"a listed component with no recipe, which the join refuses":                               screenWith(t, `<main class="ds-page"><div data-component="caption">Example Studio</div></main>`, []string{"caption"}),
	}
	for name, doc := range accepted {
		if r := verdict(t, dir, contract, doc); r.IsError || !strings.Contains(r.text(), "accepted") || !strings.Contains(r.text(), "the join may still refuse") {
			t.Errorf("%s: %+v; want accepted, with the note that the join checks more", name, r)
		}
	}
	framed := func(content string) string { return `<main class="ds-page">` + content + `</main>` }
	refused := map[string]struct {
		doc  []byte
		want string
	}{
		"a product component not shown":              {screenWith(t, framed(`<p>Example Studio</p>`), []string{"photo-grid"}), `/product_components: the screen lists photo-grid, but its prototype does not show it: write an element with data-component="photo-grid"`},
		"shown only in a state":                      {screenWith(t, framed(``), []string{"photo-grid"}, shown), `/product_components: the screen lists photo-grid, but its prototype does not show it: write an element with data-component="photo-grid"`},
		"a product component the screen lists not":   {screenWith(t, framed(`<div data-component="caption">Example Studio</div>`), nil), `/prototype: the page shows caption, which the screen does not list in product_components`},
		"one a state shows and the screen lists not": {screenWith(t, framed(``), nil, framed(`<div data-component="caption">Example Studio</div>`)), `/states/0/prototype: the page shows caption, which the screen does not list in product_components`},
		"data-part outside a component":              {screenWith(t, framed(`<p data-part="tile">x</p>`), nil), `/prototype: data-part tile is no part of the recipe of a component around it`},
		"data-part root outside a component":         {screenWith(t, framed(`<p data-part="root">x</p>`), nil), `/prototype: data-part root is no part of the recipe of a component around it`},
		"data-part in a base component only":         {screenWith(t, framed(`<div data-component="card"><p data-part="tile">x</p></div>`), nil), `/prototype: data-part tile is no part of the recipe of a component around it`},
		"a script in a state":                        {screenWith(t, framed(``), nil, framed(`<script>x</script>`)), `/states/0/prototype: <script> is not an element a prototype may use`},
		"a link outside":                             {screenWith(t, framed(`<a href="https://example.com/">x</a>`), nil), `/prototype: href "https://example.com/": a link goes to a place on the page (#id) or to the page of a screen (<id>.html)`},
	}
	for name, c := range refused {
		r := verdict(t, dir, contract, c.doc)
		if !r.IsError || !strings.Contains(r.text(), "the join may still refuse") {
			t.Errorf("%s: %+v; want a refusal with the note", name, r)
		}
		if got := reasonsOf(r.text()); !slices.Equal(got, []string{c.want}) {
			t.Errorf("%s: the reasons are %q, want the one %q", name, got, c.want)
		}
	}
	// A document with no prototype problem and no listed component is no business of the prototype rules, and a
	// blocked document holds no prototype.
	if r := verdict(t, dir, contract, []byte(`{"blocked":{"reason":"The outline has no such screen."}}`)); r.IsError {
		t.Errorf("a blocked screen: %+v", r)
	}
}

// The steps of data-gap and the button variant are the design input's. A design session's workspace holds Odin's copy
// of it in design/, beside out/, so ygg-submit reads the two there and says what Odin's check will say: gungnir's
// reasons, with the steps and the variant of the files. A file that is not there takes its one rule away, and the
// answer says which; the rest of the check stays.
func TestSubmitReadsTheStepsAndTheVariantOfTheDesignInput(t *testing.T) {
	submitLayout(t)
	const contract = "ygg.ui-screen/v1"
	const (
		step     = `/prototype: data-gap "8" is not a step of the spacing scale: use one of 1, 2, 3, 4, 5, 6, 7`
		buttons  = `/prototype: the section "Share a gallery" holds 2 filled buttons ("Send the link", "Copy the link"), and it holds at most one, the button of its main action: the secondary button is outlined, so give the others data-variant="outlined"`
		noSteps  = "it found no step of data-gap in design/reference/components.css, so it did not read the value of a data-gap"
		noButton = "it found no button variant in design/tokens.json, so it did not count the primary buttons"
	)
	doc := screenWith(t, `<main class="ds-page"><section class="ds-stack" data-gap="8"><h2>Share a gallery</h2><div class="ds-row">`+
		`<button class="ds-btn" data-variant="filled" type="button">Send the link</button><button class="ds-btn" data-variant="filled" type="button">Copy the link</button></div></section></main>`, nil)
	css := parityStylesheet
	whole := parityDesign{stylesheet: &css, tokens: parityTokens("filled")}
	// gungnir, given what Odin reads of the same files, says the two reasons.
	screen, err := schema.Decode[schema.UIScreen](schema.ContractUIScreen, doc)
	if err != nil {
		t.Fatal(err)
	}
	if got := prototypeProblems(&screen, whole); !slices.Equal(got, []string{step, buttons}) {
		t.Fatalf("gungnir says %q; the test expects the step and the buttons", got)
	}
	notJSON, noComponents, number, eighth := `{"components": `, `{"target": 44}`, `{"components": {"button": 3}}`, css+`.ds-stack[data-gap="8"] { gap: var(--space-8); }`
	for name, c := range map[string]struct {
		design  parityDesign
		reasons []string // the reasons of the refusal, or none for an acceptance
		notes   []string // what the answer says it did not check
	}{
		"both files":                       {whole, []string{step, buttons}, nil},
		"no stylesheet":                    {parityDesign{tokens: whole.tokens}, []string{buttons}, []string{noClasses, noSteps}},
		"no tokens.json":                   {parityDesign{stylesheet: whole.stylesheet}, []string{step}, []string{noButton}},
		"no design input":                  {parityDesign{}, nil, []string{noClasses, noSteps, noButton}},
		"a stylesheet with an eighth step": {parityDesign{stylesheet: &eighth, tokens: whole.tokens}, []string{buttons}, nil},
		"a tokens.json that is not JSON":   {parityDesign{stylesheet: whole.stylesheet, tokens: &notJSON}, []string{step}, []string{noButton}},
		"a tokens.json with no variant":    {parityDesign{stylesheet: whole.stylesheet, tokens: &noComponents}, []string{step}, []string{noButton}},
		"a variant that is no string":      {parityDesign{stylesheet: whole.stylesheet, tokens: &number}, []string{step}, []string{noButton}},
		"a company whose button is soft":   {parityDesign{stylesheet: whole.stylesheet, tokens: parityTokens("soft")}, []string{step}, nil},
	} {
		dir := t.TempDir()
		c.design.write(t, dir)
		r := verdict(t, dir, contract, doc)
		if r.IsError != (len(c.reasons) > 0) {
			t.Errorf("%s: %+v; want the reasons %q", name, r, c.reasons)
			continue
		}
		if r.IsError && !slices.Equal(reasonsOf(r.text()), c.reasons) {
			t.Errorf("%s: the reasons are %q, want %q", name, reasonsOf(r.text()), c.reasons)
		}
		for _, note := range []string{noClasses, noSteps, noButton} {
			if strings.Contains(r.text(), note) != slices.Contains(c.notes, note) {
				t.Errorf("%s: the answer %q; want the note %q only where the file gave nothing", name, r.text(), note)
			}
		}
	}

	// The files are read as a draft is: a link in their place is not followed, and the rule is then not said.
	dir := t.TempDir()
	whole.write(t, dir)
	elsewhere := t.TempDir()
	whole.write(t, elsewhere)
	for _, name := range []string{"reference/components.css", "tokens.json"} {
		file := filepath.Join(dir, "design", filepath.FromSlash(name))
		if err := os.Rename(file, file+".kept"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(elsewhere, "design", filepath.FromSlash(name)), file); err != nil {
			t.Fatal(err)
		}
	}
	before := listTree(t, dir)
	if r := verdict(t, dir, contract, doc); r.IsError || !strings.Contains(r.text(), noClasses) || !strings.Contains(r.text(), noSteps) || !strings.Contains(r.text(), noButton) {
		t.Errorf("a design input behind links: %+v; want it not read, and the three notes", r)
	}
	if after := listTree(t, dir); !slices.Equal(before, after) {
		t.Errorf("the workspace changed:\n%v\n%v", before, after)
	}

	// A shell is read with the same two: an outline's header with a step the scale lacks and two primary buttons.
	outline := `{"title": "Example Studio", "slug": "example-studio", "summary": "A studio shows its galleries.", "shells": [{"name": "site", ` +
		`"header": "<header class=\"ds-row\" data-gap=\"8\"><button class=\"ds-btn\" data-variant=\"filled\" type=\"button\">Send the link</button><button class=\"ds-btn\" data-variant=\"filled\" type=\"button\">Copy the link</button></header>"}], ` +
		`"screens": [{"id": "home", "name": "Home", "address": "/", "purpose": "Lists the galleries.", "first_read": "The galleries of Example Studio.", "primary_action": "", "density": "balanced", "shell": "site", "components": []}], "flows": [], "components": []}`
	if _, err := schema.Decode[schema.UIOutline](schema.ContractUIOutline, []byte(outline)); err != nil {
		t.Fatalf("gungnir's contract refuses the outline, which it reads with no design input: %v", err)
	}
	wantShell := []string{
		`/shells/0/header: data-gap "8" is not a step of the spacing scale: use one of 1, 2, 3, 4, 5, 6, 7`,
		`/shells/0/header: the markup outside any section holds 2 filled buttons ("Send the link", "Copy the link"), and it holds at most one, the button of its main action: the secondary button is outlined, so give the others data-variant="outlined"`,
	}
	if got := shellProblems([]schema.Shell{{Name: "site", Header: `<header class="ds-row" data-gap="8"><button class="ds-btn" data-variant="filled" type="button">Send the link</button><button class="ds-btn" data-variant="filled" type="button">Copy the link</button></header>`}},
		whole.context([]string{"home"}, nil, nil)); !slices.Equal(got, wantShell) {
		t.Fatalf("gungnir's CheckShell says %q; the test expects %q", got, wantShell)
	}
	dir = t.TempDir()
	whole.write(t, dir)
	// With the whole design input the check left no rule of a shell out, so its answer has no note.
	if r := verdict(t, dir, "ygg.ui-outline/v1", []byte(outline)); !r.IsError || !slices.Equal(reasonsOf(r.text()), wantShell) || strings.Contains(r.text(), "this check reads") {
		t.Errorf("the outline with the design input: %+v; want %q and no note", r, wantShell)
	}
	if r := verdict(t, t.TempDir(), "ygg.ui-outline/v1", []byte(outline)); r.IsError || !strings.Contains(r.text(), noClasses) || !strings.Contains(r.text(), noSteps) || !strings.Contains(r.text(), noButton) {
		t.Errorf("the outline with no design input: %+v; want it accepted, with the three notes", r)
	}
}

// What an answer says of a rule it did not read, for lack of the file that holds what the rule needs.
const (
	noClasses = "it found no design/reference/components.css, so it did not read the classes"
	noJoin    = "it has no recipe and no outline for a screen's answer, so it did not read whether a product component has a recipe, " +
		"whether a data-part is a part of its recipe, nor whether a link goes to a screen: the join may still refuse a prototype that passed it"
)

// The classes a prototype and a shell may use are the ones the reference stylesheet styles, and Odin reads them from
// its text: the comments taken out, then every name after a dot (odin internal/design, Classes). ygg-submit reads the
// copy in the session's workspace the same way, so it refuses a class where Odin's check will, with gungnir's reason,
// whatever the stylesheet holds. With no stylesheet it does not read the classes, and says so.
func TestSubmitReadsTheClassesOfTheDesignInputAsOdinDoes(t *testing.T) {
	submitLayout(t)
	const contract = "ygg.ui-screen/v1"
	odd := ".ds-page, .ds-stack{} .ds-row .ds-grid > .child:hover::after {}\n" +
		"/* .in-a-comment {} */ .a.b_c.D-9 {}\n" +
		"/* a comment\n   over .two-lines */.after-a-comment{}\n" +
		"/*/ .in-a-comment-that-opens-twice */\n" +
		"@import url(\"more.css\");\n" +
		".5rem .-dash ._under { margin: .5em }\n" +
		".caf\u00e9 { background: url(img/photo.png) }\n" +
		"\xff.after-a-byte-that-is-no-text{}\n" +
		"/* nothing closes this one: .in-a-comment-nothing-closes {}\n"
	// Odin's reading, said once in full: a file name after a dot is a class, a number and a dash after one are not, a
	// name stops at a letter that is not ASCII, and a comment that nothing closes is no comment.
	listed := []string{"D-9", "_under", "a", "after-a-byte-that-is-no-text", "after-a-comment", "b_c", "caf", "child", "css",
		"ds-grid", "ds-page", "ds-row", "ds-stack", "in-a-comment-nothing-closes", "png"}
	if got := classesOf(odd); !slices.Equal(got, listed) {
		t.Fatalf("Odin's reading of the stylesheet lists %q; the test expects %q", got, listed)
	}
	candidates := append(slices.Clone(listed), "in-a-comment", "two-lines", "in-a-comment-that-opens-twice", "dash", "-dash", "5rem", "rem", "em",
		"caf\u00e9", "more", "photo", "hover", "after", "ds-pag", "A", "d-9", "ds-btn")
	for name, css := range map[string]string{"an odd stylesheet": odd, "a stylesheet with no rule": "/* .ds-page */\n", "the stylesheet of the cases": parityStylesheet} {
		dir := t.TempDir()
		parityDesign{stylesheet: &css, tokens: parityTokens("filled")}.write(t, dir)
		ctx := schema.PrototypeContext{Classes: classesOf(css)}
		var requests []map[string]any
		var docs [][]byte
		for i, class := range candidates {
			doc := screenWith(t, `<main class="ds-page"><p class="`+class+`">Example Studio</p></main>`, nil)
			var output any
			if err := json.Unmarshal(doc, &output); err != nil {
				t.Fatal(err)
			}
			docs = append(docs, doc)
			requests = append(requests, call(i+1, "submit", map[string]any{"output": output}))
		}
		got := serve(t, dir, contract, requests...)
		for i, class := range candidates {
			screen, err := schema.Decode[schema.UIScreen](schema.ContractUIScreen, docs[i])
			if err != nil {
				t.Fatal(err)
			}
			// ygg-submit sorts its reasons and says each once.
			want := sameWords(under("/prototype", schema.CheckPrototype(screen.Prototype, ctx).Problems))
			r := toolOf(t, got[i+1])
			var reasons []string
			if r.IsError {
				reasons = reasonsOf(r.text())
			}
			if !slices.Equal(sameWords(reasons), want) {
				t.Errorf("%s, the class %s: ygg-submit says %q; gungnir, with Odin's classes, says %q", name, class, reasons, want)
			}
			if strings.Contains(r.text(), noClasses) {
				t.Errorf("%s, the class %s: the answer says the classes were not read: %q", name, class, r.text())
			}
		}
	}

	// With no stylesheet the rule is not said, of a prototype and of a shell, and the answer says so.
	hero := screenWith(t, `<main class="ds-page hero"><h1>Example Studio</h1></main>`, nil)
	const reason = "the class hero is not one of the reference's components.css; style a part of your own with a recipe"
	outline := `{"title": "Example Studio", "slug": "example-studio", "summary": "A studio shows its galleries.", "shells": [{"name": "site", ` +
		`"header": "<header class=\"hero\"><p>Example Studio</p></header>"}], ` +
		`"screens": [{"id": "home", "name": "Home", "address": "/", "purpose": "Lists the galleries.", "first_read": "The galleries of Example Studio.", "primary_action": "", "density": "balanced", "shell": "site", "components": []}], "flows": [], "components": []}`
	if _, err := schema.Decode[schema.UIOutline](schema.ContractUIOutline, []byte(outline)); err != nil {
		t.Fatalf("gungnir's contract refuses the outline, which it reads with no design input: %v", err)
	}
	css := parityStylesheet
	whole := parityDesign{stylesheet: &css, tokens: parityTokens("filled")}
	if got := shellProblems([]schema.Shell{{Name: "site", Header: `<header class="hero"><p>Example Studio</p></header>`}}, whole.context([]string{"home"}, nil, nil)); !slices.Equal(got, []string{"/shells/0/header: " + reason}) {
		t.Fatalf("gungnir's CheckShell says %q; the test expects the one reason of the class", got)
	}
	for name, c := range map[string]struct {
		contract string
		doc      []byte
		want     string
	}{
		"a prototype": {contract, hero, "/prototype: " + reason},
		"a shell":     {"ygg.ui-outline/v1", []byte(outline), "/shells/0/header: " + reason},
	} {
		with, without := t.TempDir(), t.TempDir()
		whole.write(t, with)
		parityDesign{tokens: whole.tokens}.write(t, without)
		if r := verdict(t, with, c.contract, c.doc); !r.IsError || !slices.Equal(reasonsOf(r.text()), []string{c.want}) || strings.Contains(r.text(), noClasses) {
			t.Errorf("%s with the stylesheet: %+v; want the one reason %q", name, r, c.want)
		}
		if r := verdict(t, without, c.contract, c.doc); r.IsError || !strings.Contains(r.text(), noClasses) {
			t.Errorf("%s with no stylesheet: %+v; want it accepted, with the note that the classes were not read", name, r)
		}
	}
}

// An answer says which rules the check did not read, and no more: a screen's answer is always read without the recipes
// and the outline, and a design that holds its own screens and recipes, read beside the whole design input, has no note.
func TestSubmitSaysOnlyWhatItDidNotRead(t *testing.T) {
	submitLayout(t)
	css := parityStylesheet
	whole := parityDesign{stylesheet: &css, tokens: parityTokens("filled")}
	with, without := t.TempDir(), t.TempDir()
	whole.write(t, with)
	design, err := os.ReadFile(filepath.Join("testdata", "submit", "parity", "ui-proto-ok-components-parts-and-links.json"))
	if err != nil {
		t.Fatal(err)
	}
	screen := screenWith(t, `<main class="ds-page" data-component="photo-grid"><p data-part="tile">Example Studio</p></main>`, []string{"photo-grid"})
	const lead = "this check reads the markup with what the workspace holds: "
	for name, c := range map[string]struct {
		dir, contract string
		doc           []byte
		want          string
	}{
		"a design beside the whole design input":          {with, "ygg.ui/v1", design, "accepted: the document is a valid ygg.ui/v1"},
		"a design with no design input":                   {without, "ygg.ui/v1", design, "accepted: the document is a valid ygg.ui/v1 (" + lead + noClasses + "; it found no step of data-gap in design/reference/components.css, so it did not read the value of a data-gap; it found no button variant in design/tokens.json, so it did not count the primary buttons)"},
		"a screen's answer beside the whole design input": {with, "ygg.ui-screen/v1", screen, "accepted: the document is a valid ygg.ui-screen/v1 (" + lead + noJoin + ")"},
	} {
		if r := verdict(t, c.dir, c.contract, c.doc); r.IsError || r.text() != c.want {
			t.Errorf("%s: %+v; want %q", name, r, c.want)
		}
	}
}

// The vocabulary the script reads is the one in the image's schemas folder, written there from the embedded file.
func TestSubmitReadsTheVocabularyOfTheSchemasFolder(t *testing.T) {
	root := submitLayout(t)
	got, err := os.ReadFile(filepath.Join(root, "schemas", "prototype-vocabulary.json"))
	if err != nil || string(got) != prototypeVocabulary {
		t.Fatalf("the layout's vocabulary = %q, %v; want the embedded file", got, err)
	}
	if !strings.Contains(submitScript, "prototype-vocabulary.json") {
		t.Error("ygg-submit.mjs does not read prototype-vocabulary.json")
	}
}

// What ygg-submit says of a valid document must be what the adapters' Tracker takes for an acceptance, for every
// contract of the table: the note of the prototype check once made the Tracker see no accepted submit.
func TestTrackerSeesTheAcceptanceOfEveryContract(t *testing.T) {
	submitLayout(t)
	seen := map[string]string{}
	docs := map[string][]byte{}
	var names []string
	for _, d := range []string{gungnirTestdata(t), filepath.Join("testdata", "submit", "parity")} {
		found, err := filepath.Glob(filepath.Join(d, "*.json"))
		if err != nil || len(found) == 0 {
			t.Fatalf("no fixtures in %s: %v", d, err)
		}
		names = append(names, found...)
	}
	for _, name := range names {
		base := strings.TrimSuffix(filepath.Base(name), ".json")
		contract, ok := kindContracts[kindOf(base)]
		if !ok {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		// The case is submitted with no design input beside it, so gungnir is asked with none.
		if want, _ := goVerdict(kindOf(base), base, data, parityDesign{}); want == nil {
			docs[string(contract)] = data
		}
	}
	// A prototype that passes the check, so that the note is there.
	docs["ygg.ui-screen/v1"] = screenWith(t, `<main class="ds-page" data-component="card"><a href="#top">Example Studio</a></main>`, nil)
	// The graph editor's documents: gungnir has no case file for them, and no session returns them.
	docs["ygg.graph-view/v1"] = []byte(`{"pack":{"name":"software","version":"1","dir":"/graphs/software","design_input":false},` +
		`"text":"","nodes":[],"refs":[],"verdict":{"contract":{"ok":true}}}`)
	docs["ygg.graph-store/v1"] = []byte(`{"graphs_dir":"/graphs","packs":[],"roles":[],"realms":[],` +
		`"about":{"kinds":{},"fields":{},"sources":{},"contracts":{}}}`)
	// The run view's documents, the same: gungnir has no case file for them, and no session returns them.
	docs["ygg.run-view/v1"] = []byte(`{"run":{"id":"r1","graph":"software","graph_version":"1","mode":"run","status":"done","state":"done",` +
		`"lock":"free","created":"2026-01-01T00:00:00Z","updated":"2026-01-01T00:00:00Z","time":{"ms":0},` +
		`"waiting_for_person":{"ms":0},"stopped_time":{"ms":0},` +
		`"usage":{"in_tok":0,"out_tok":0,"cache_tok":0,"turns":0,"cost_usd":0,"cost_estimated":false},"position":0},` +
		`"pack":{"name":"software","version":"1","dir":"/graphs/software","state":"same"},` +
		`"nodes":[],"tasks":[],"task_counts":{"total":0,"todo":0,"doing":0,"done":0,"blocked":0},` +
		`"sessions":[],"unplaced":[],"ledger":{"lines":0,"unreadable":0}}`)
	docs["ygg.run-list/v1"] = []byte(`{"project":"example","runs":[]}`)
	docs["ygg.workspace-list/v1"] = []byte(`{"workspaces":[{"name":"example","running":0,"total":1}]}`)
	// The process record of a run built from library parts (PL-T04): the same, no case file, and no session returns it.
	docs["ygg.process/v1"] = []byte(`{"schema":"ygg.process/v1","graph":"lib/software","version":"1","local":false,"parts":[],"params":[],` +
		`"sources":{},"flat_sha256":"0000000000000000000000000000000000000000000000000000000000000000","skills_sha256":"0000000000000000000000000000000000000000000000000000000000000000","fingerprint":"0000000000000000000000000000000000000000000000000000000000000000"}`)
	// The change graph's contracts (CG-T04): their valid cases are in gungnir's corpus of changes, not of contracts.
	for kind, c := range map[string]schema.Contract{"proposal": schema.ContractProposal, "delta": schema.ContractDelta} {
		docs[string(c)] = []byte(readText(t, filepath.Join(filepath.Dir(gungnirTestdata(t)), "changes", "ok", kind+".full.json")))
	}
	// The experiment retrospective's contract (B-483): its valid cases are in gungnir's own corpus.
	docs[string(schema.ContractExperimentRetro)] = []byte(readText(t, filepath.Join(filepath.Dir(gungnirTestdata(t)), "experiment-retro", "ok", "experiment-retro.noise.json")))
	// The tracker's contracts (B-525): no session returns them, and gungnir has no case files for them.
	docs[string(schema.ContractTrackerItem)] = []byte(`{"ref":"1","key":"B-1","title":"t","body":"","state":"open","stage":"ready"}`)
	docs[string(schema.ContractTrackerStages)] = []byte(`{"ready":["open"]}`)
	docs[string(schema.ContractTrackerProtocol)] = []byte(`{"version":1,"op":"describe"}`)
	for _, c := range schema.Contracts() {
		contract := string(c)
		data, ok := docs[contract]
		if !ok {
			t.Errorf("%s: no valid fixture", contract)
			continue
		}
		r := verdict(t, t.TempDir(), contract, data)
		if r.IsError {
			t.Errorf("%s: the fixture is refused: %s", contract, r.text())
			continue
		}
		seen[contract] = r.text()
		tr := submit.NewTracker(contract)
		tr.Call("1", json.RawMessage(`{"output":{}}`))
		tr.Result("1", r.text(), false)
		if tr.Last() == nil {
			t.Errorf("%s: the Tracker does not see %q as accepted", contract, r.text())
		}
	}
	if !strings.Contains(seen["ygg.ui-screen/v1"], "the join may still refuse") {
		t.Errorf("the prototype contract's acceptance has no note: %q", seen["ygg.ui-screen/v1"])
	}
}
