package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tests of the pi bridge (assets/pi-bridge.js, spec 3.6) run it under node with a stub of pi's ExtensionAPI
// (testdata/pi-stub/driver.mjs) against the real ygg-submit, in the layout the ygg-submit tests build.

const piReview = `{"findings":[{"id":"a-1","source":"spec","severity":"major","location":"api/auth.go:42","claim":"No throttle.","status":"open"}]}`

// piOut is what driver.mjs prints.
type piOut struct {
	Exports                       string   `json:"exports"`
	FactoryReturnedPromise        bool     `json:"factoryReturnedPromise"`
	ToolsRightAfterFactoryReturns []string `json:"toolsRightAfterFactoryReturned"`
	ToolsAfterAwait               []string `json:"toolsAfterAwait"`
	Log                           []string `json:"log"`
	Tools                         []struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"tools"`
	Steps []json.RawMessage `json:"steps"`
}

// piResult is what a tool's execute returns to pi.
type piResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError   bool   `json:"isError"`
	Terminate bool   `json:"terminate"`
	Thrown    string `json:"thrown"`
}

func (r piResult) text() string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

func (o piOut) result(t *testing.T, i int) piResult {
	t.Helper()
	var r piResult
	if err := json.Unmarshal(o.Steps[i], &r); err != nil {
		t.Fatalf("step %d: %v: %s", i, err, o.Steps[i])
	}
	return r
}

// piRun runs the bridge under the stub for the contract in dir and returns what the stub saw. The server is the real
// ygg-submit, started through a wrapper that records its pid in pidfile (the image's node is at /opt/ygg/bin/node, the
// host's is not).
func piRun(t *testing.T, dir, contract, pidfile string, scenario map[string]any) piOut {
	t.Helper()
	root := submitLayout(t)
	wrapper := filepath.Join(t.TempDir(), "ygg-submit")
	script := "#!/bin/sh\necho $$ > \"$YGG_TEST_PIDFILE\"\nexec node " + filepath.Join(root, "bin", "ygg-submit") + "\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	chmod := exec.Command("chmod") // the arguments are added after: they are the test's own
	chmod.Args = append(chmod.Args, "u+x", wrapper)
	if out, err := chmod.CombinedOutput(); err != nil {
		t.Fatalf("chmod: %v\n%s", err, out)
	}
	return piRunWith(t, dir, contract, wrapper, pidfile, scenario)
}

// extraEnv is added to the bridge's environment as NAME=value entries.
func piRunWith(t *testing.T, dir, contract, bin, pidfile string, scenario map[string]any, extraEnv ...string) piOut {
	t.Helper()
	sc, err := json.Marshal(scenario)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // a bridge that hangs fails the test
	defer cancel()
	here, err := os.Getwd() // the driver's paths are absolute: the bridge works in dir
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "node")
	cmd.Args = append(cmd.Args, filepath.Join(here, "testdata", "pi-stub", "driver.mjs"), filepath.Join(here, "assets", "pi-bridge.js"), string(sc))
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "YGG_OUTPUT_CONTRACT="+contract, "YGG_PI_SUBMIT_BIN="+bin, "YGG_TEST_PIDFILE="+pidfile)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("the stub driver: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	var out piOut
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("the stub driver printed %q: %v\n%s", stdout.String(), err, stderr.String())
	}
	return out
}

func piCall(tool string, args map[string]any) map[string]any {
	return map[string]any{"op": "call", "tool": tool, "args": args}
}

func TestPiBridgeRegistersTheServersTools(t *testing.T) {
	dir := t.TempDir()
	got := piRun(t, dir, "ygg.review/v1", filepath.Join(t.TempDir(), "pid"), map[string]any{})
	if got.Exports != "function" {
		t.Fatalf("the default export is a %s; want a function", got.Exports)
	}
	// The real server's own tools/list for the same contract.
	listed := serve(t, dir, "ygg.review/v1", map[string]any{"id": 1, "method": "tools/list"})
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(listed[1].Result, &list); err != nil || len(list.Tools) == 0 {
		t.Fatalf("tools/list = %s, %v", listed[1].Result, err)
	}
	if len(got.Tools) != len(list.Tools) {
		t.Fatalf("the bridge registered %d tools, the server lists %d", len(got.Tools), len(list.Tools))
	}
	for i, want := range list.Tools {
		have := got.Tools[i]
		if have.Name != "ygg_"+want.Name || have.Description != want.Description || !reflect.DeepEqual(have.Parameters, want.InputSchema) {
			t.Errorf("tool %d = %+v; want ygg_%s with the server's description and inputSchema %v", i, have, want.Name, want.InputSchema)
		}
	}
	names := []string{}
	for _, tl := range got.Tools {
		names = append(names, tl.Name)
	}
	if !reflect.DeepEqual(names, []string{"ygg_submit", "ygg_check"}) && !reflect.DeepEqual(names, []string{"ygg_check", "ygg_submit"}) {
		t.Errorf("the tools are %v; want ygg_submit and ygg_check", names)
	}
}

func TestPiBridgeAnAcceptedSubmitTerminates(t *testing.T) {
	dir := t.TempDir()
	out := piRun(t, dir, "ygg.review/v1", filepath.Join(t.TempDir(), "pid"), map[string]any{"steps": []any{
		piCall("ygg_submit", map[string]any{"output": json.RawMessage(piReview)}),
	}})
	r := out.result(t, 0)
	if r.IsError || !r.Terminate || r.text() != "accepted: the document is a valid ygg.review/v1" {
		t.Errorf("an accepted submit gave %+v; want the acceptance with terminate", r)
	}
}

func TestPiBridgeARefusedSubmitDoesNot(t *testing.T) {
	dir := t.TempDir()
	bad := strings.Replace(piReview, `"location":"api/auth.go:42",`, "", 1)
	var doc any
	if err := json.Unmarshal([]byte(bad), &doc); err != nil {
		t.Fatal(err)
	}
	out := piRun(t, dir, "ygg.review/v1", filepath.Join(t.TempDir(), "pid"), map[string]any{"steps": []any{
		piCall("ygg_submit", map[string]any{"output": doc}),
		// A check of a valid draft says "accepted" too, and must not end the session.
		piCall("ygg_check", map[string]any{"file": "out/r.json"}),
	}})
	r := out.result(t, 0)
	if r.Terminate || !r.IsError || !strings.Contains(r.text(), "/findings/0") {
		t.Errorf("a refused submit gave %+v; want the errors, isError and no terminate", r)
	}
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out", "r.json"), []byte(piReview), 0o600); err != nil {
		t.Fatal(err)
	}
	out = piRun(t, dir, "ygg.review/v1", filepath.Join(t.TempDir(), "pid"), map[string]any{"steps": []any{
		piCall("ygg_check", map[string]any{"file": "out/r.json"}),
		// The acceptance of another contract is no acceptance of this session's.
		piCall("ygg_submit", map[string]any{"file": "out/r.json"}),
	}})
	if r := out.result(t, 0); r.Terminate || r.IsError || !strings.Contains(r.text(), "accepted") {
		t.Errorf("a check gave %+v; want the acceptance and no terminate", r)
	}
	if r := out.result(t, 1); !r.Terminate {
		t.Errorf("a submit of a valid draft file gave %+v; want terminate", r)
	}
}

// The rule is submit.Tracker's: exactly the acceptance, or it and one " (note)" on the same line; an error never.
// TestPiBridgeAnswersTheSharedAcceptanceTable is the shared proof: the same table the tracker is checked against.
func TestPiBridgeTerminatesByTheTrackersRule(t *testing.T) {
	dir := t.TempDir()
	// A contract the server does not know is an error that is not the acceptance of the session's contract.
	out := piRun(t, dir, "ygg.nothing/v1", filepath.Join(t.TempDir(), "pid"), map[string]any{"steps": []any{
		piCall("ygg_submit", map[string]any{"output": json.RawMessage(piReview)}),
	}})
	if r := out.result(t, 0); r.Terminate || !r.IsError {
		t.Errorf("a submit under an unknown contract gave %+v; want an error and no terminate", r)
	}
}

func TestPiBridgeErrorsAreKept(t *testing.T) {
	dir := t.TempDir()
	out := piRun(t, dir, "ygg.review/v1", filepath.Join(t.TempDir(), "pid"), map[string]any{"steps": []any{
		piCall("ygg_check", map[string]any{"file": "out/missing.json"}),
		piCall("ygg_submit", map[string]any{"file": "../outside"}),
		piCall("ygg_nothing", map[string]any{}),
	}})
	for i := 0; i < 2; i++ {
		if r := out.result(t, i); !r.IsError || r.text() == "" || r.Terminate {
			t.Errorf("step %d gave %+v; want the server's error text with isError", i, r)
		}
	}
	if r := out.result(t, 2); r.Thrown == "" {
		t.Errorf("a call of a tool that was never registered gave %+v; the stub has no such tool", r)
	}
}

func TestPiBridgeChildDeathGivesErrorResults(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(t.TempDir(), "pid")
	out := piRun(t, dir, "ygg.review/v1", pid, map[string]any{"steps": []any{
		piCall("ygg_check", map[string]any{"file": "out/x.json"}),
		map[string]any{"op": "kill-child", "pidfile": pid},
		piCall("ygg_submit", map[string]any{"output": json.RawMessage(piReview)}),
		piCall("ygg_check", map[string]any{"file": "out/x.json"}),
	}})
	for _, i := range []int{2, 3} {
		r := out.result(t, i)
		if !r.IsError || r.Terminate || !strings.Contains(r.text(), "ygg-submit") {
			t.Errorf("call after the child died (step %d) gave %+v; want an error result that names ygg-submit", i, r)
		}
	}
}

func TestPiBridgeShutdownKillsTheChild(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(t.TempDir(), "pid")
	out := piRun(t, dir, "ygg.review/v1", pid, map[string]any{"steps": []any{
		map[string]any{"op": "alive", "pidfile": pid},
		map[string]any{"op": "shutdown"},
		map[string]any{"op": "alive", "pidfile": pid},
		map[string]any{"op": "shutdown"}, // idempotent
	}})
	if string(out.Steps[0]) != "true" || string(out.Steps[2]) != "false" {
		t.Errorf("the child was alive before shutdown: %s, after: %s; want true then false", out.Steps[0], out.Steps[2])
	}
	found := false
	for _, l := range out.Log {
		found = found || l == "on session_shutdown"
	}
	if !found {
		t.Errorf("the bridge registered %v; want a session_shutdown handler", out.Log)
	}
}

// The child must also die when the bridge's process ends with no shutdown event (spec 3.6: "and when the bridge's own
// process exits"): the driver ends right after its steps.
// processGone reports whether the process is no longer running. Signal 0 only asks whether the process table has the
// pid, and a killed child that nothing reaps stays there as a zombie (a CI container's first process may not reap its
// orphans), so a zombie counts as gone: it runs nothing and holds nothing.
func processGone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}
	// The state is the field after the command name, which is in parentheses and may hold spaces.
	i := bytes.LastIndexByte(b, ')')
	return i >= 0 && i+2 < len(b) && b[i+2] == 'Z'
}

func TestProcessGoneCountsAZombieAsGone(t *testing.T) {
	running := exec.Command("sleep", "30")
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = running.Process.Kill(); _ = running.Wait() }()
	if processGone(running.Process.Pid) {
		t.Error("a running process counted as gone")
	}
	zombie := exec.Command("true")
	if err := zombie.Start(); err != nil { // never waited for: it ends as a zombie
		t.Fatal(err)
	}
	defer func() { _ = zombie.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for !processGone(zombie.Process.Pid) {
		if time.Now().After(deadline) {
			t.Fatal("a zombie did not count as gone")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPiBridgeProcessExitKillsTheChild(t *testing.T) {
	pid := filepath.Join(t.TempDir(), "pid")
	piRun(t, t.TempDir(), "ygg.review/v1", pid, map[string]any{})
	b, err := os.ReadFile(filepath.Clean(pid))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if _, err := fmt.Sscan(strings.TrimSpace(string(b)), &n); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if processGone(n) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("the child %d outlived the process of the bridge", n)
}

// pi 1.10.0 documents that it awaits a factory that returns a promise (extensions.md, "Async factory functions"); the
// stub does the same, and the tools exist only once it has. The manual check against the real pi is in the PR.
func TestPiBridgeAsyncFactoryIsAwaitedByTheStub(t *testing.T) {
	got := piRun(t, t.TempDir(), "ygg.review/v1", filepath.Join(t.TempDir(), "pid"), map[string]any{})
	if !got.FactoryReturnedPromise {
		t.Fatal("the factory did not return a promise")
	}
	if len(got.ToolsRightAfterFactoryReturns) != 0 {
		t.Errorf("tools %v were registered before the handshake finished; the factory must register after it", got.ToolsRightAfterFactoryReturns)
	}
	if len(got.ToolsAfterAwait) != 2 {
		t.Errorf("after the awaited factory the tools are %v; want two", got.ToolsAfterAwait)
	}
	// Not awaited: nothing is there yet, which is why the real pi's await decides whether the bridge can work.
	notAwaited := piRun(t, t.TempDir(), "ygg.review/v1", filepath.Join(t.TempDir(), "pid"), map[string]any{"noAwait": true})
	if len(notAwaited.ToolsAfterAwait) != 0 {
		t.Errorf("without the await the stub saw %v; the handshake cannot be synchronous", notAwaited.ToolsAfterAwait)
	}
}

// A server that never answers the handshake is not waited for forever.
func TestPiBridgeAServerThatIsNotThereFailsTheFactory(t *testing.T) {
	sc, _ := json.Marshal(map[string]any{})
	here, _ := os.Getwd()
	cmd := exec.Command("node")
	cmd.Args = append(cmd.Args, filepath.Join(here, "testdata", "pi-stub", "driver.mjs"), filepath.Join(here, "assets", "pi-bridge.js"), string(sc))
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "YGG_OUTPUT_CONTRACT=ygg.review/v1", "YGG_PI_SUBMIT_BIN="+filepath.Join(t.TempDir(), "no-such-file"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "ygg-submit") {
		t.Errorf("a missing server: err %v, output %q; want the factory to fail naming ygg-submit", err, out)
	}
}

// The bridge answers every row of the table the tracker is checked against as the table says. The fake server's answer
// is no error result, so only the text decides.
func TestPiBridgeAnswersTheSharedAcceptanceTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "submit", "acceptance", "table.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Name     string `json:"name"`
		Contract string `json:"contract"`
		Text     string `json:"text"`
		Accepted bool   `json:"accepted"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("the acceptance table has no rows")
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(here, "testdata", "pi-stub", "fake-submit.mjs")
	for _, row := range rows {
		t.Run(row.Name, func(t *testing.T) {
			wrapper := filepath.Join(t.TempDir(), "ygg-submit")
			if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec node "+fake+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			chmod := exec.Command("chmod")
			chmod.Args = append(chmod.Args, "u+x", wrapper)
			if out, err := chmod.CombinedOutput(); err != nil {
				t.Fatalf("chmod: %v\n%s", err, out)
			}
			out := piRunWith(t, t.TempDir(), row.Contract, wrapper, filepath.Join(t.TempDir(), "pid"), map[string]any{"steps": []any{
				piCall("ygg_submit", map[string]any{"output": map[string]any{}}),
			}}, "YGG_FAKE_SUBMIT_TEXT="+row.Text)
			r := out.result(t, 0)
			if r.IsError {
				t.Errorf("row %q: the bridge gave an error result %+v", row.Name, r)
			}
			if r.Terminate != row.Accepted {
				t.Errorf("row %q: terminate = %v, the table says accepted = %v (text %q)", row.Name, r.Terminate, row.Accepted, row.Text)
			}
		})
	}
}
