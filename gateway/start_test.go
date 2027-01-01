package gateway

import (
	"context"
	"io"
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
)

func TestTheTag(t *testing.T) {
	sources := map[string]string{"main.go": "package main", "pass.go": "package main // pass"}
	tag := func(change func(in *inputs)) string {
		in := inputs{program: maps.Clone(sources), gomod: goMod, lists: map[string]string{"a.json": "{}"}, containerfile: "FROM scratch", base: goImage}
		change(&in)
		return in.tag()
	}
	same := tag(func(*inputs) {})
	if !strings.HasPrefix(same, "localhost/ygg-gateway:") || same != tag(func(*inputs) {}) {
		t.Fatalf("the tag %q", same)
	}
	seen := map[string]string{same: "nothing"}
	for what, change := range map[string]func(in *inputs){
		"the program":       func(in *inputs) { in.program["pass.go"] += " " },
		"a file's name":     func(in *inputs) { in.program["pass2.go"] = in.program["pass.go"]; delete(in.program, "pass.go") },
		"a file of it gone": func(in *inputs) { delete(in.program, "pass.go") },
		"the go.mod":        func(in *inputs) { in.gomod += " " },
		"the lists":         func(in *inputs) { in.lists["a.json"] += " " },
		"another list":      func(in *inputs) { in.lists["b.json"] = "{}" },
		"the Containerfile": func(in *inputs) { in.containerfile += "\n" },
		"the base":          func(in *inputs) { in.base = strings.Replace(in.base, "@sha256:", "@sha256:0", 1) },
		"a test's link":     func(in *inputs) { in.link = "-X main.portOverride=1" },
	} {
		got := tag(change)
		if other, ok := seen[got]; ok {
			t.Errorf("%s gives the tag of %s", what, other)
		}
		seen[got] = what
	}
	// The image of a run is built from what is embedded, with no link of a test.
	if Image() != built().tag() || built().link != "" || !strings.Contains(built().base, "@sha256:") {
		t.Errorf("Image() = %s", Image())
	}
	for name := range built().program {
		if strings.HasSuffix(name, "_test.go") {
			t.Errorf("a test's file %s is in the image's program", name)
		}
	}
	if built().gomod != goMod || built().program["main.go"] == "" || built().lists["claude-code.json"] != string(listsFile) ||
		len(built().lists) != 5 {
		t.Error("the program or the lists are not in the inputs")
	}
	// A base with no digest is refused before anything runs.
	e, ran := fake(t, "exit 0")
	bad := built()
	bad.base = "docker.io/library/golang:1.26"
	_, err := build(context.Background(), e, bad)
	if err == nil || !strings.Contains(err.Error(), "digest") || ran() != "" {
		t.Errorf("a base with no digest: %v, ran %q", err, ran())
	}
}

// program writes a script that can be run. No other test starts a program meanwhile: that one would hold this file open
// for writing until it runs, and Linux runs no file that is open so ("text file busy").
func program(t *testing.T, path, script string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A script runs at once, also while other tests start programs.
func TestAScriptRunsAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var others sync.WaitGroup
	for range 8 {
		others.Go(func() {
			for ctx.Err() == nil {
				_ = exec.Command("true").Run()
			}
		})
	}
	defer others.Wait()
	defer cancel()
	for i := range 500 {
		path := filepath.Join(t.TempDir(), "script")
		program(t, path, "#!/bin/sh\n")
		if err := exec.Command(path).Run(); err != nil {
			t.Fatalf("script %d: %v", i, err)
		}
	}
}

// fake returns an engine whose client is a shell script that notes its arguments, one a line, and then runs body.
func fake(t *testing.T, body string) (Engine, func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "ran")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done >>" + log + "\n" +
		"if [ \"$1 $2\" = 'network inspect' ]; then echo '10.89.7.0/24 '; exit 0; fi\n" + body + "\n"
	path := filepath.Join(dir, "podman")
	program(t, path, script)
	return Engine{Podman: path, Work: dir, Env: []string{"CONTAINER_HOST=unix:///made-up"}}, func() string { b, _ := os.ReadFile(log); return string(b) }
}

var spec = Spec{Run: "20261225-100000-abc123", Network: "ygg-gw-net", Name: "ygg-gateway", Port: 8443, Sessions: 3}

func TestTheArgumentsOfTheStart(t *testing.T) {
	want := []string{
		"run", "--rm", "-i", "--pull=never", "--name", "NAME",
		"--label", "dev.ouroboric.ygg.gateway=20261225-100000-abc123",
		"--network", "ygg-gw-net:alias=ygg-gateway", "--network", "podman",
		"--http-proxy=false", "--unsetenv-all",
		"--user", "65534:65534", "--cap-drop", "all", "--security-opt", "no-new-privileges",
		"--read-only", "--read-only-tmpfs=false",
		"--memory", "512m", "--memory-swap", "512m", "--pids-limit", "256",
		"--ulimit", "core=0", "--log-driver", "none",
		Image(), "-network", "10.89.7.0/24", "-port", "8443",
		"-lists", "/lists/claude-code.json", "-lists", "/lists/opencode-openrouter.json", "-lists", "/lists/opencode-own.json",
		"-lists", "/lists/pi-openrouter.json", "-lists", "/lists/pi-own.json",
	}
	got := arguments("NAME", Image(), "10.89.7.0/24", spec)
	if !slices.Equal(got, want) {
		t.Errorf("the arguments are\n%q\nwant\n%q", got, want)
	}
	again := spec
	again.Address = "10.89.7.9"
	if got := arguments("NAME", Image(), "10.89.7.0/24", again); !slices.Contains(got, "ygg-gw-net:alias=ygg-gateway,ip=10.89.7.9") {
		t.Errorf("a start on an address: %q", got)
	}

	// What Start runs is that, with a new name each time, and nothing that the input of the gateway holds.
	const made = "made-up-token-0123456789"
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", made)
	t.Setenv("HTTPS_PROXY", "http://made-up.invalid:1")
	dir := t.TempDir()
	leaked := filepath.Join(dir, "leaked")
	e, ran := fake(t, `[ -z "$CLAUDE_CODE_OAUTH_TOKEN$HTTPS_PROXY" ] || echo leaked >>`+leaked+`
cat >/dev/null`)
	var names []string
	for range 2 {
		g, err := Start(context.Background(), e, spec)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(g.Stdin, `{"endpoint":{"kind":"claude","credential":"`+made+`","strict":false}}`+"\n"+`{"begin":{"placeholder":"made-up-placeholder-012345"}}`+"\n")
		g.Stdin.Close()
		io.Copy(io.Discard, g.Stdout)
		if code := g.Wait(); code != 0 {
			t.Errorf("exit %d", code)
		}
		names = append(names, g.Name)
	}
	if names[0] == names[1] || !strings.HasPrefix(names[0], "ygg-gateway-"+spec.Run+"-") {
		t.Errorf("the names %q", names)
	}
	for _, secret := range []string{made, "made-up-placeholder", "made-up.invalid"} {
		if strings.Contains(ran(), secret) {
			t.Errorf("a command line holds %q", secret)
		}
	}
	if !strings.Contains(ran(), strings.Join(arguments(names[1], Image(), "10.89.7.0/24", spec), "\n")+"\n") {
		t.Errorf("Start ran %q", ran())
	}
	if _, err := os.Stat(leaked); err == nil {
		t.Error("the engine's client got a variable of the token or of a proxy, which its helpers keep")
	}
	for what, s := range map[string]Spec{
		"no run":                 {Network: "n", Name: "g", Port: 1, Sessions: 1},
		"a network with a comma": {Run: "r", Network: "n,ip=1", Name: "g", Port: 1, Sessions: 1},
		"a name with a colon":    {Run: "r", Network: "n", Name: "g:x", Port: 1, Sessions: 1},
		"no port":                {Run: "r", Network: "n", Name: "g", Sessions: 1},
		"no session":             {Run: "r", Network: "n", Name: "g", Port: 1},
		"a port past the last":   {Run: "r", Network: "n", Name: "g", Port: 65536, Sessions: 1},
		"an address outside":     {Run: "r", Network: "n", Name: "g", Port: 1, Sessions: 1, Address: "10.90.0.1"},
	} {
		if _, err := Start(context.Background(), e, s); err == nil {
			t.Errorf("%s: Start() took it", what)
		}
	}
}

// inSource returns the reasons that program/main.go defines, and the pairs of exit code and reason with which the
// program's source ends.
func inSource(t *testing.T) (defined []string, ends []string) {
	t.Helper()
	main := built().program["main.go"]
	_, block, _ := strings.Cut(main, "const (\n\tbadArguments ")
	block, _, _ = strings.Cut("badArguments "+block, "\n)")
	names := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+)\s+= ("[^"\n]*")`).FindAllStringSubmatch(block, -1) {
		names[m[1]], _ = strconv.Unquote(m[2])
		defined = append(defined, names[m[1]])
	}
	for name, body := range built().program {
		for _, m := range regexp.MustCompile(`\b(?:end\(|return )(\d+), (\w+)`).FindAllStringSubmatch(body, -1) {
			if reason, ok := names[m[2]]; ok {
				ends = append(ends, m[1]+" "+reason)
			} else if m[2] != "reason" {
				t.Errorf("%s ends with %s, which is no reason", name, m[2])
			}
		}
	}
	slices.Sort(defined)
	slices.Sort(ends)
	return defined, slices.Compact(ends)
}

func TestTheReasonOfAnEnd(t *testing.T) {
	defined, ends := inSource(t)
	if !slices.Equal(defined, slices.Sorted(maps.Keys(reasons))) || len(defined) < 10 {
		t.Errorf("the reasons of the program are\n%q\nand of this package\n%q", defined, slices.Sorted(maps.Keys(reasons)))
	}
	// 0: its input was closed. 2: its arguments. 1: everything else.
	for _, end := range ends {
		code, reason, _ := strings.Cut(end, " ")
		switch {
		case code == strconv.Itoa(ExitClosed) && reason == "standard input closed":
		case code == strconv.Itoa(ExitArguments) && strings.HasPrefix(reason, "the arguments are wrong"):
		case code == strconv.Itoa(ExitFailed) && !strings.HasPrefix(reason, "the arguments are wrong"):
		default:
			t.Errorf("the program ends with %q", end)
		}
	}
	for _, code := range []int{ExitClosed, ExitFailed, ExitArguments} {
		if !slices.ContainsFunc(ends, func(e string) bool { return strings.HasPrefix(e, strconv.Itoa(code)+" ") }) {
			t.Errorf("the program never ends with %d", code)
		}
	}
	for what, c := range map[string]struct {
		script, reason string
		code           int
	}{
		"a reason of the program": {`echo 'ygg-gateway: a second endpoint' >&2; exit 1`, "a second endpoint", 1},
		"the input closed":        {`echo 'ygg-gateway: standard input closed' >&2; exit 0`, "standard input closed", 0},
		"another text":            {`echo 'ygg-gateway: the token is made-up' >&2; exit 1`, "unknown reason", 1},
		"the engine's text":       {`echo 'Error: made up' >&2; exit 125`, "unknown reason", 125},
		"text after a reason":     {`printf 'ygg-gateway: a second endpoint\nmore\n' >&2; exit 1`, "unknown reason", 1},
		"nothing":                 {`exit 137`, "unknown reason", 137},
		"a megabyte first":        {`head -c 1048576 /dev/zero | tr '\0' x >&2; printf '\nygg-gateway: a second endpoint\n' >&2; exit 1`, "a second endpoint", 1},
	} {
		e, _ := fake(t, c.script)
		g, err := Start(context.Background(), e, spec)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		io.Copy(io.Discard, g.Stdout)
		if code := g.Wait(); code != c.code || g.Reason() != c.reason {
			t.Errorf("%s: exit %d, %q; want %d, %q", what, code, g.Reason(), c.code, c.reason)
		}
		if n := len(g.stderr.b); n > 4<<10 {
			t.Errorf("%s: %d bytes of standard error are kept", what, n)
		}
	}
}

// Each reason of the program is shown as it is. One that this package does not list would be "unknown reason".
func TestEveryReasonIsListed(t *testing.T) {
	defined, _ := inSource(t)
	for _, reason := range defined {
		g := &Gateway{stderr: &tail{b: []byte("ygg-gateway: " + reason + "\n")}}
		if got := g.Reason(); got != reason {
			t.Errorf("the program ends with %q, and an operator reads %q", reason, got)
		}
	}
}

// Every call that changes something on the engine, word for word: none of them may reach what is another's.
func TestTheOtherCalls(t *testing.T) {
	ctx := context.Background()
	e, ran := fake(t, "cat >/dev/null")
	tag, err := Build(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	want := regexp.MustCompile("^" + regexp.QuoteMeta("pull\n-q\n"+goImage+"\nbuild\n--pull=never\n--network=none\n--layers=false\n-t\n"+Image()+"\n-f\n") +
		"(" + regexp.QuoteMeta(e.Work) + "/gateway-[0-9]+)/Containerfile\n" + regexp.QuoteMeta("--build-arg\nBASE="+goImage+"\n--build-arg\nLINK=\n") + "(.*)\n$")
	m := want.FindStringSubmatch(ran())
	if tag != Image() || m == nil || m[1] != m[2] {
		t.Fatalf("Build() = %s, and it ran %q", tag, ran())
	}
	if _, err := os.Stat(m[1]); err == nil {
		t.Error("the build's context is still there")
	}

	g, err := Start(ctx, e, spec)
	if err != nil {
		t.Fatal(err)
	}
	// The client notes its arguments by itself: wait until the start's are there.
	for i := 0; !strings.HasSuffix(ran(), "/pi-own.json\n") && i < 500; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	before := ran()
	if err := g.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimPrefix(ran(), before); !strings.HasSuffix(got, "rm\n-f\n-i\n-t\n0\n"+g.Name+"\n") || strings.Count(got, "rm\n") != 1 {
		t.Errorf("Remove() ran %q", got)
	}
}

// A removal right after a start finds no container yet. The input is closed first, so the gateway that the engine makes
// after it reads the end of its input, and ends.
func TestRemoveEndsAGatewayThatHasNoContainerYet(t *testing.T) {
	e, _ := fake(t, `[ "$1" != run ] || cat >/dev/null`)
	g, err := Start(context.Background(), e, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	ended := make(chan int, 1)
	go func() {
		_, _ = io.Copy(io.Discard, g.Stdout)
		ended <- g.Wait()
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		_ = g.Stdin.Close()
		t.Error("the gateway's client lives on after Remove")
	}
}

func TestStartAndBuildRefuse(t *testing.T) {
	ctx := context.Background()
	for what, env := range map[string][]string{"no environment": nil, "no host": {"PATH=/usr/bin"}, "an empty host": {"CONTAINER_HOST="}} {
		e, ran := fake(t, "cat >/dev/null")
		e.Env = env
		_, startErr := Start(ctx, e, spec)
		_, buildErr := Build(ctx, e)
		for _, err := range []error{startErr, buildErr} {
			if err == nil || !strings.Contains(err.Error(), "CONTAINER_HOST") {
				t.Errorf("%s: %v", what, err)
			}
		}
		if ran() != "" {
			t.Errorf("%s: ran %q", what, ran())
		}
	}
	e, ran := fake(t, "cat >/dev/null")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Start(cancelled, e, spec); err == nil || ran() != "" {
		t.Errorf("a start whose context is cancelled: %v, ran %q", err, ran())
	}
	program(t, e.Podman, "#!/bin/sh\n[ \"$1\" = network ] && echo '10.89.7.0/24 10.89.8.0/24 '\n")
	if _, err := Start(ctx, e, spec); err == nil || !strings.Contains(err.Error(), "2 IPv4 subnets") {
		t.Errorf("a network with two subnets: %v", err)
	}
}
