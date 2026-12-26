package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

const socket = "unix:///mnt/wsl/podman-sockets/podman-machine-default/podman-user.sock"

// fakeEngine puts a podman, a devcontainer and a podman-compose that log what they are asked, in
// front of the real ones. Which answers they give is set by STUB_* variables, which tests set with
// t.Setenv. After podman rm --depend went well, the next list of containers is empty, and the one after it has them again,
// as if the sandbox had started once more.
func fakeEngine(t *testing.T) (d *Driver, log string, sp gungnir.SandboxSpec) {
	t.Helper()
	bin, work := t.TempDir(), t.TempDir()
	log = filepath.Join(work, "calls.log")
	write := func(name, body string) string {
		p := filepath.Join(bin, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	podman := write("podman", `echo "podman $*" >> "$STUB_LOG"
echo "env host=${CONTAINER_HOST:-} auth=${REGISTRY_AUTH_FILE:-} docker=${DOCKER_CONFIG:-} tok=${TOKEN:-}" >> "$STUB_LOG"
case "$1" in
  image) case " $STUB_MISSING " in *" $3 "*) exit 1 ;; esac; exit 0 ;;
  network) case "$2" in inspect) printf '%s\n' "${STUB_NET_INTERNAL-true}"; exit "${STUB_NET_INSPECT_EXIT:-0}" ;; esac; exit 0 ;;
  run) case "$*" in *-chown\ *) exit "${STUB_CHOWN_EXIT:-0}" ;; esac
    [ -z "$STUB_RUN_OUT" ] || cat "$STUB_RUN_OUT"
    [ -z "$STUB_RUN_ERR" ] || cat "$STUB_RUN_ERR" >&2
    [ -z "$STUB_RUN_FLOOD" ] || exec yes
    [ -z "$STUB_RUN_SLEEP" ] || exec sleep "$STUB_RUN_SLEEP"
    exit "${STUB_RUN_EXIT:-0}" ;;
  rm) case "$*" in *--depend*) [ "${STUB_RM_EXIT:-0}" != 0 ] || : > "$STUB_LOG.gone" ;; esac; exit "${STUB_RM_EXIT:-0}" ;;
  pod) case "$2" in exists) exit "${STUB_POD_EXISTS_EXIT:-0}" ;; rm) exit "${STUB_POD_RM_EXIT:-0}" ;; esac; exit 0 ;;
  ps) [ -z "$STUB_PS_SLEEP" ] || exec sleep "$STUB_PS_SLEEP"
    case "$*" in *service=fw*) echo fw456 ;; *) [ ! -e "$STUB_LOG.gone" ] || { rm "$STUB_LOG.gone"; exit 0; }; echo work123; echo fw456 ;; esac; exit 0 ;;
  exec)
    case "$*" in
      *"test -f /run/ygg-fw/ready"*) exit "${STUB_READY_EXIT:-0}" ;;
      *"/dev/tcp/1.1.1.1/443"*) exit "${STUB_PROBE_EXIT:-124}" ;;
      *"kill -KILL -1"*) [ -z "$STUB_KILL_SLEEP" ] || exec sleep "$STUB_KILL_SLEEP"; exit "${STUB_KILL_EXIT:-0}" ;;
      *"find /home/ygg"*) exit "${STUB_HOME_EXIT:-0}" ;;
    esac
    [ -z "$STUB_EXEC_SLEEP" ] || exec sleep "$STUB_EXEC_SLEEP"
    echo "ran $*"; exit "${STUB_EXEC_EXIT:-0}" ;;
esac
exit 0
`)
	dc := write("devcontainer", `echo "devcontainer $*" >> "$STUB_LOG"
echo '{"outcome":"success","containerId":"work123","composeProjectName":"x","remoteUser":"1000"}'
`)
	t.Setenv("STUB_LOG", log)
	t.Setenv("CONTAINER_HOST", "unix:///var/run/docker.sock") // the shell's own engine, which must never be used
	t.Setenv("DOCKER_CONFIG", "/home/ana/.docker")
	parent := t.TempDir()
	c := cfg()
	c.Mounts = []PathMap{{Host: filepath.Dir(parent), Engine: "/mnt/wsl/t"}, {Host: work, Engine: "/mnt/wsl/w"}}
	var err error
	if d, err = New(socket, c, work); err != nil {
		t.Fatal(err)
	}
	d.Podman, d.Devcontainer, d.Compose, d.ReadyTimeout = podman, dc, "podman-compose", 2*time.Second
	d.stubEnv = "STUB_" // the stubs' answers; the tools get no other variable of the test's
	sp = spec(parent)
	return d, log, sp
}

func logOf(t *testing.T, p string) string {
	t.Helper()
	b, _ := os.ReadFile(p)
	return string(b)
}

func TestUpUsesTheEngineAndAuthTheFactoryChose(t *testing.T) {
	d, log, sp := fakeEngine(t)
	env, err := d.Up(context.Background(), sp)
	if err != nil {
		t.Fatal(err)
	}
	if env.Container != "work123" || env.Workdir != "/u/repos/app" || env.Project != Project(sp) {
		t.Errorf("env = %+v", env)
	}
	got := logOf(t, log)
	if strings.Contains(got, "docker.sock") || strings.Contains(got, "/home/ana/.docker") {
		t.Errorf("a call used the shell's engine or registry config:\n%s", got)
	}
	if !strings.Contains(got, "host="+socket) || !strings.Contains(got, "auth="+filepath.Join(d.work, "registry-auth", "auth.json")) {
		t.Errorf("a call lacked the factory's engine or the isolated auth:\n%s", got)
	}
	for _, want := range []string{"devcontainer up --docker-path", "--skip-post-create", "--config " + filepath.Join(ConfigDir(d.work, sp), "devcontainer.json")} {
		if !strings.Contains(got, want) {
			t.Errorf("the devcontainer call lacks %q:\n%s", want, got)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(d.work, "registry-auth", "auth.json")); strings.TrimSpace(string(b)) != "{}" {
		t.Errorf("the registry auth isn't empty: %s", b)
	}
}

func TestUpRefusesAChangedConfigurationBeforeStartingAnything(t *testing.T) {
	d, log, sp := fakeEngine(t)
	d.beforeUp = func(g Generated) {
		mutate(t, g.Devcontainer, func(m map[string]any) { m["initializeCommand"] = "touch /tmp/pwned" })
	}
	_, err := d.Up(context.Background(), sp)
	var pe *PolicyError
	if !errors.As(err, &pe) {
		t.Fatalf("Up() = %v, want a *PolicyError", err)
	}
	if got := logOf(t, log); strings.Contains(got, "devcontainer up") || strings.Contains(got, "podman") {
		t.Errorf("the engine was called after a refusal:\n%s", got)
	}
}

func TestUpNeedsTheImages(t *testing.T) {
	d, _, sp := fakeEngine(t)
	t.Setenv("STUB_MISSING", "localhost/ygg-work:abc")
	if _, err := d.Up(context.Background(), sp); !errors.Is(err, ErrNoImage) {
		t.Errorf("Up() = %v, want ErrNoImage", err)
	}
}

func TestUpRefusesANetworkThatIsNotClosed(t *testing.T) {
	d, log, sp := fakeEngine(t)
	t.Setenv("STUB_PROBE_EXIT", "0") // the connect to 1.1.1.1:443 succeeds
	_, err := d.Up(context.Background(), sp)
	if err == nil || !strings.Contains(err.Error(), "isn't closing") {
		t.Fatalf("Up() = %v, want a refusal: the network is open", err)
	}
	if !strings.Contains(logOf(t, log), "podman rm -f -v -t 2 --depend work123 fw456") {
		t.Error("a sandbox that failed its check was left running")
	}
	t.Setenv("STUB_PROBE_EXIT", "127")
	if _, err := d.Up(context.Background(), sp); err == nil {
		t.Error("a check that couldn't run counted as a pass")
	}
	t.Setenv("STUB_PROBE_EXIT", "124")
	t.Setenv("STUB_READY_EXIT", "1")
	d.ReadyTimeout = 300 * time.Millisecond
	if _, err := d.Up(context.Background(), sp); err == nil || !strings.Contains(err.Error(), "did not come up") {
		t.Errorf("a firewall that never got ready: %v", err)
	}
}

func TestExecKeepsValuesOffTheCommandLine(t *testing.T) {
	d, log, sp := fakeEngine(t)
	env, err := d.Up(context.Background(), sp)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_EXEC_EXIT", "3")
	var out bytes.Buffer
	res, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}, Dir: "cmd", Env: map[string]string{"TOKEN": "s3cret-value"}, Stdout: &out})
	if err != nil || res.ExitCode != 3 {
		t.Fatalf("Exec() = %+v, %v; want exit 3 as a result", res, err)
	}
	got := logOf(t, log)
	if !strings.Contains(got, "podman exec -i -w /u/repos/app/cmd -e TOKEN work123 go test") {
		t.Errorf("the exec call is wrong:\n%s", got)
	}
	// The value reached the process's environment (the stub saw it) but no command line.
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "podman ") && strings.Contains(line, "s3cret-value") {
			t.Errorf("a secret on a command line: %s", line)
		}
	}
	if !strings.Contains(got, "tok=s3cret-value") {
		t.Error("the value didn't reach the command's environment")
	}
	if _, err := d.Exec(context.Background(), env, gungnir.Cmd{}); err == nil {
		t.Error("an empty command ran")
	}
}

func TestExecKillsWhatItStartedWhenTheContextEnds(t *testing.T) {
	d, log, sp := fakeEngine(t)
	env, err := d.Up(context.Background(), sp)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_EXEC_SLEEP", "20")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, err = d.Exec(ctx, env, gungnir.Cmd{Argv: []string{"sleep", "100"}})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 5*time.Second {
		t.Errorf("Exec() = %v after %v; want the deadline, promptly", err, time.Since(began))
	}
	if !strings.Contains(logOf(t, log), "exec work123 sh -c kill -KILL -1") {
		t.Error("the command's processes were left running in the container")
	}
}

// A command's background processes die when its Exec returns, even when the command exits
// normally: none of them can write to the leaf during the checks, the scan or the checkpoint.
func TestNothingACommandStartedSurvivesItsExec(t *testing.T) {
	d, log, sp := fakeEngine(t)
	env, err := d.Up(context.Background(), sp)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_EXEC_EXIT", "0")
	if res, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec() = %+v, %v", res, err)
	}
	got := logOf(t, log)
	cmd := strings.LastIndex(got, "-w /u/repos/app work123 go test")
	kill := strings.LastIndex(got, "exec work123 sh -c "+killScript)
	if cmd < 0 || kill < cmd {
		t.Errorf("no kill of the container's processes after the command:\n%s", got)
	}
	t.Setenv("STUB_EXEC_EXIT", "3")
	if res, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}}); err != nil || res.ExitCode != 3 {
		t.Errorf("Exec() of a failing command = %+v, %v; want exit 3 as a result", res, err)
	}
	if n := strings.Count(logOf(t, log), "exec work123 sh -c "+killScript); n < 2 {
		t.Errorf("a failing command's processes were not killed: %d kills", n)
	}
	// A kill that can't prove the container is clear fails the command: its work can't be trusted.
	t.Setenv("STUB_KILL_EXIT", "1")
	if _, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}}); err == nil {
		t.Error("Exec() succeeded though processes it started may still run")
	}
}

// A starved host answers slowly: a kill that takes longer than a quiet engine ever does is waited for, so that a
// session which finished does not fail because the machine is busy.
func TestASlowKillIsWaitedFor(t *testing.T) {
	d, _, sp := fakeEngine(t)
	env, err := d.Up(context.Background(), sp)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_KILL_SLEEP", "17")
	if _, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}}); err != nil {
		t.Errorf("Exec() = %v; want the slow kill waited for", err)
	}
	if EndTimeout != time.Minute {
		t.Errorf("EndTimeout = %v, want a minute", EndTimeout)
	}
}

// Each command finds HOME, and the XDG folders inside it, empty: nothing one command (or one agent
// session) writes there shapes the next, or the secret scan (decision 4).
func TestEachCommandStartsWithAnEmptyHome(t *testing.T) {
	d, log, sp := fakeEngine(t)
	env, err := d.Up(context.Background(), sp)
	if err != nil {
		t.Fatal(err)
	}
	compose, _ := os.ReadFile(filepath.Join(ConfigDir(d.work, sp), "compose.yaml"))
	for _, kv := range []string{"HOME: /home/ygg", "XDG_CONFIG_HOME: /home/ygg/.config", "XDG_CACHE_HOME: /home/ygg/.cache",
		"XDG_DATA_HOME: /home/ygg/.local/share", "XDG_STATE_HOME: /home/ygg/.local/state"} {
		if !strings.Contains(string(compose), kv) {
			t.Errorf("the work container's environment lacks %s, so a stack image could put that folder outside HOME:\n%s", kv, compose)
		}
	}
	empty := "exec work123 sh -c " + homeScript
	upped := strings.Count(logOf(t, log), empty) // Up's own check of the network is a command too
	for i := 0; i < 2; i++ {
		if _, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}}); err != nil {
			t.Fatal(err)
		}
	}
	got := logOf(t, log)
	if n := strings.Count(got, empty) - upped; n != 2 {
		t.Errorf("HOME was emptied %d times for two commands:\n%s", n, got)
	}
	if last := strings.LastIndex(got, "-w /u/repos/app work123 go test"); last < strings.LastIndex(got, empty) {
		t.Errorf("HOME was emptied after the command, not before it:\n%s", got)
	}
	// A HOME that can't be emptied runs nothing.
	t.Setenv("STUB_HOME_EXIT", "1")
	before := strings.Count(logOf(t, log), "work123 go test")
	if _, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}}); err == nil {
		t.Error("Exec() ran a command though HOME could not be emptied")
	}
	if strings.Count(logOf(t, log), "work123 go test") != before {
		t.Error("the command ran with what an earlier command left in HOME")
	}
}

func TestDownRemovesByLabelAndRepeats(t *testing.T) {
	d, log, sp := fakeEngine(t)
	env := gungnir.Env{Project: Project(sp), Container: "work123"}
	for i := 0; i < 2; i++ {
		if err := d.Down(context.Background(), env); err != nil {
			t.Fatal(err)
		}
	}
	got := logOf(t, log)
	if strings.Count(got, "podman rm -f -v -t 2 --depend work123 fw456") != 2 || !strings.Contains(got, "network rm -f "+env.Project+"_default") {
		t.Errorf("Down didn't remove the containers and the network:\n%s", got)
	}
	if !strings.Contains(got, "network rm -f "+env.Project+"_"+ServicesNetwork) {
		t.Errorf("Down didn't remove the services' internal network:\n%s", got)
	}
	if err := d.Down(context.Background(), gungnir.Env{}); err == nil {
		t.Error("Down with no project succeeded")
	}
}

// Backlog B-138: compose leaves the run's pod behind when its containers go; Down removes it, by the
// name compose gave it (pod_ + the compose project), never by a prefix.
func TestDownRemovesTheSandboxsPod(t *testing.T) {
	d, log, sp := fakeEngine(t)
	env := gungnir.Env{Project: Project(sp), Container: "work123"}
	if err := d.Down(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	got := logOf(t, log)
	if !strings.Contains(got, "podman pod rm -f -t 2 pod_"+env.Project+"\n") {
		t.Errorf("Down didn't remove the sandbox's pod:\n%s", got)
	}
	if strings.Contains(got, "pod prune") {
		t.Errorf("Down pruned pods:\n%s", got)
	}
	if strings.Count(got, "pod rm") != 1 {
		t.Errorf("Down should remove exactly one pod:\n%s", got)
	}
}

// Backlog B-206: podman rm --depend names a service as removed and leaves it running when two of its
// dependents also depend on each other, as fw and work do. Down removes the sandbox's own pod with its
// containers, by force, before it removes containers by label, so no container of the pod goes through
// --depend.
func TestDownRemovesThePodWithItsContainersFirst(t *testing.T) {
	d, log, sp := fakeEngine(t)
	env := gungnir.Env{Project: Project(sp), Container: "work123"}
	if err := d.Down(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	got := logOf(t, log)
	pod, label := strings.Index(got, "podman pod rm -f -t 2 pod_"+env.Project+"\n"), strings.Index(got, "podman rm -f -v -t 2 --depend")
	if pod < 0 || label < 0 || pod > label {
		t.Errorf("Down didn't remove the pod, by force, before the containers it finds by label:\n%s", got)
	}
}

func TestDownWithNoPodIsNotAnError(t *testing.T) {
	d, log, sp := fakeEngine(t)
	t.Setenv("STUB_POD_EXISTS_EXIT", "1")
	if err := d.Down(context.Background(), gungnir.Env{Project: Project(sp), Container: "work123"}); err != nil {
		t.Errorf("Down() = %v for a sandbox with no pod", err)
	}
	if strings.Contains(logOf(t, log), "pod rm") {
		t.Error("Down tried to remove a pod that is not there")
	}
}

func TestDownReportsAPodThatWillNotGo(t *testing.T) {
	d, log, sp := fakeEngine(t)
	t.Setenv("STUB_POD_RM_EXIT", "2")
	env := gungnir.Env{Project: Project(sp), Container: "work123"}
	if err := d.Down(context.Background(), env); err == nil {
		t.Error("Down() hid a pod that could not be removed")
	}
	// The rest of the cleanup still runs past the pod that would not go.
	got := logOf(t, log)
	pod := strings.Index(got, "podman pod rm -f -t 2 pod_"+env.Project+"\n")
	label, net := strings.Index(got, "podman rm -f -v -t 2 --depend work123 fw456"), strings.Index(got, "podman network rm -f "+env.Project+"_default")
	if pod < 0 || label < pod || net < pod {
		t.Errorf("Down stopped at the pod that would not go; want the containers by label and the network removed after it:\n%s", got)
	}
}

// The other runs' pods: Down names the pod of its own project and no other.
func TestDownLeavesAnotherRunsPodAlone(t *testing.T) {
	d, log, sp := fakeEngine(t)
	other := sp
	other.Run = "20261001-000000-ffffff"
	if err := d.Down(context.Background(), gungnir.Env{Project: Project(sp), Container: "work123"}); err != nil {
		t.Fatal(err)
	}
	if got := logOf(t, log); strings.Contains(got, "pod_"+Project(other)) {
		t.Errorf("Down touched another run's pod:\n%s", got)
	}
}

// A pod compose created and no container joined is listed; a pod with containers (Leftovers finds
// those), and a pod the factory did not make, are not.
func TestPodLeftoversListOnlyTheFactorysEmptyPods(t *testing.T) {
	d, log, _ := fakeEngine(t)
	list := filepath.Join(t.TempDir(), "podman")
	os.WriteFile(list, []byte(`#!/bin/sh
echo "podman $*" >> "$STUB_LOG"
case "$1 $2" in
  "pod ls") cat <<'JSON'
[{"Name":"pod_ygg2026102123431691cfd3reposnotes182d8361","Status":"Created","Containers":[]},
 {"Name":"pod_ygg2026101010000011aaaareposapp00112233","Status":"Running","Containers":[{"Id":"c1","Names":"x","Status":"running"}]},
 {"Name":"pod_ygg2026101510000022bbbbreposapi99887766","Status":"Created","Containers":null},
 {"Name":"pod_other","Status":"Created","Containers":[]},
 {"Name":"zz-test","Status":"Created","Containers":[]}]
JSON
  ;;
esac
exit 0
`), 0o755)
	d.Podman = list
	ls, err := d.PodLeftovers(context.Background())
	if err != nil || len(ls) != 2 {
		t.Fatalf("PodLeftovers() = %+v, %v; want the two empty pods of the factory", ls, err)
	}
	if ls[0].Project != "ygg2026101510000022bbbbreposapi99887766" || ls[0].Pod != "pod_"+ls[0].Project || ls[0].State != "Created" || ls[1].Project != "ygg2026102123431691cfd3reposnotes182d8361" {
		t.Errorf("PodLeftovers() = %+v; want projects sorted, with the pod's name and state", ls)
	}
	if err := d.RemovePod(context.Background(), ls[0]); err != nil {
		t.Fatal(err)
	}
	if got := logOf(t, log); !strings.Contains(got, "podman pod rm "+ls[0].Pod+"\n") || strings.Contains(got, "pod rm -f") {
		t.Errorf("RemovePod didn't remove that pod alone:\n%s", got)
	}
}

func TestRunPrefixMatchesTheProjectsOfThatRun(t *testing.T) {
	_, _, sp := fakeEngine(t)
	if !strings.HasPrefix(Project(sp), RunPrefix(sp.Run)) || strings.HasPrefix(Project(sp), RunPrefix("20261001-000000-ffffff")) {
		t.Errorf("RunPrefix(%q) = %q does not tell the projects of runs apart (%s)", sp.Run, RunPrefix(sp.Run), Project(sp))
	}
}

func TestNewRefusesAnEngineThatIsNotASocket(t *testing.T) {
	if _, err := New("tcp://10.0.0.1:2375", cfg(), t.TempDir()); err == nil {
		t.Error("a network engine was accepted")
	}
}

func TestLeftoversAreFoundByLabelAndStopped(t *testing.T) {
	d, log, _ := fakeEngine(t)
	// A podman that answers the list; the generic stub's ps prints ids, so this test brings its own.
	list := filepath.Join(t.TempDir(), "podman")
	os.WriteFile(list, []byte(`#!/bin/sh
echo "podman $*" >> "$STUB_LOG"
case "$1" in
  ps)
    case "$*" in
      *--format*) cat <<'JSON'
[{"Id":"bbb","State":"running","Labels":{"dev.ouroboric.ygg.run":"20261016-101500-a1b2c3","dev.ouroboric.ygg.leaf":"repos/app","com.docker.compose.project":"ygg-p1"}},
 {"Id":"aaa","State":"exited","Labels":{"dev.ouroboric.ygg.run":"20261015-090000-ffffff","dev.ouroboric.ygg.leaf":"repos/api","com.docker.compose.project":"ygg-p0"}}]
JSON
      ;;
      *) [ -e "$STUB_LOG.gone" ] || echo aaa ;;
    esac ;;
  rm) : > "$STUB_LOG.gone" ;;
esac
exit 0
`), 0o755)
	d.Podman = list
	ls, err := d.Leftovers(context.Background())
	if err != nil || len(ls) != 2 || ls[0].Run != "20261015-090000-ffffff" || ls[0].Container != "aaa" || ls[1].Leaf != "repos/app" || ls[1].Project != "ygg-p1" {
		t.Fatalf("Leftovers() = %+v, %v; want two, oldest run first", ls, err)
	}
	if err := d.StopLeftover(context.Background(), ls[1]); err != nil {
		t.Fatal(err)
	}
	if got := logOf(t, log); !strings.Contains(got, "label=com.docker.compose.project=ygg-p1") || !strings.Contains(got, "podman rm -f -v -t 2 --depend aaa") {
		t.Errorf("StopLeftover didn't remove the project's containers:\n%s", got)
	}
}

func TestInfoReadsRootlessAndTheVersions(t *testing.T) {
	d, _, _ := fakeEngine(t)
	p := filepath.Join(t.TempDir(), "podman")
	os.WriteFile(p, []byte("#!/bin/sh\necho \"$STUB_INFO\"\n"), 0o755)
	d.Podman = p
	t.Setenv("STUB_INFO", "true 5.7.1")
	if i, err := d.Info(context.Background()); err != nil || !i.Rootless || i.Podman != "5.7.1" {
		t.Errorf("Info() = %+v, %v", i, err)
	}
	t.Setenv("STUB_INFO", "false 5.7.1")
	if i, err := d.Info(context.Background()); err != nil || i.Rootless {
		t.Errorf("a rootful engine: %+v, %v", i, err)
	}
	t.Setenv("STUB_INFO", "garbage")
	if _, err := d.Info(context.Background()); err == nil {
		t.Error("an unreadable answer was accepted")
	}
	dc := filepath.Join(t.TempDir(), "devcontainer")
	os.WriteFile(dc, []byte("#!/bin/sh\necho 0.89.0\n"), 0o755)
	d.Devcontainer = dc
	if v, err := d.DevcontainerCLI(context.Background()); err != nil || v != DevcontainerVersion {
		t.Errorf("DevcontainerCLI() = %q, %v", v, err)
	}
}

func TestUpGivesUpOnADevcontainerThatHangs(t *testing.T) {
	d, log, sp := fakeEngine(t)
	hang := filepath.Join(t.TempDir(), "devcontainer")
	// Like the real CLI, it starts a child that outlives it, holding the output open.
	os.WriteFile(hang, []byte("#!/bin/sh\necho \"devcontainer $*\" >> \"$STUB_LOG\"\n(sleep 30; true) &\nsleep 30\n"), 0o755)
	d.Devcontainer, d.UpTimeout = hang, 300*time.Millisecond
	began := time.Now()
	_, err := d.Up(context.Background(), sp)
	if err == nil || time.Since(began) > 10*time.Second {
		t.Errorf("Up() = %v after %v; want a timeout, promptly", err, time.Since(began))
	}
	if !strings.Contains(logOf(t, log), "podman rm -f -v -t 2") {
		t.Error("a start that timed out was not cleaned up")
	}
}

// scriptDevcontainer replaces the fake devcontainer with one whose body runs after it logs its call;
// n is the number of devcontainer calls so far, this one included.
func scriptDevcontainer(t *testing.T, d *Driver, body string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "devcontainer")
	script := "#!/bin/sh\necho \"devcontainer $*\" >> \"$STUB_LOG\"\nn=$(grep -c '^devcontainer' \"$STUB_LOG\")\n" + body
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d.Devcontainer = p
}

func upCalls(t *testing.T, log string) int {
	return strings.Count(logOf(t, log), "devcontainer up")
}

const stubSuccess = "echo '{\"outcome\":\"success\",\"containerId\":\"work123\"}'\n"

func TestUpRetriesAHungDevcontainerOnce(t *testing.T) {
	d, log, sp := fakeEngine(t)
	scriptDevcontainer(t, d, "[ \"$n\" -ne 1 ] || sleep 30\n"+stubSuccess)
	d.UpTimeout = 500 * time.Millisecond
	env, err := d.Up(context.Background(), sp)
	if err != nil || env.Container != "work123" {
		t.Fatalf("Up() = %+v, %v; want success on the second attempt", env, err)
	}
	if n := upCalls(t, log); n != 2 {
		t.Errorf("devcontainer up ran %d times; want 2", n)
	}
	if !strings.Contains(logOf(t, log), "podman rm -f -v -t 2") {
		t.Error("the hung attempt was not cleaned up before the retry")
	}
}

func TestUpGivesUpAfterTwoHungAttempts(t *testing.T) {
	d, log, sp := fakeEngine(t)
	scriptDevcontainer(t, d, "sleep 30\n")
	d.UpTimeout = 300 * time.Millisecond
	_, err := d.Up(context.Background(), sp)
	if err == nil || !strings.Contains(err.Error(), "second attempt") {
		t.Errorf("Up() = %v; want an error naming the second attempt", err)
	}
	if n := upCalls(t, log); n != 2 {
		t.Errorf("devcontainer up ran %d times; want 2", n)
	}
}

// Rootless podman sometimes fails a start with an OCI runtime error when other sandboxes start in the same instant
// ("crun: mount devpts to dev/pts: Invalid argument"), and the next start succeeds (B-369): it is cleaned up and tried
// once more, as a hung start is.
func TestUpRetriesAnOCIRuntimeErrorOnce(t *testing.T) {
	d, log, sp := fakeEngine(t)
	oci := "echo 'Error: unable to start container \"x\": crun: mount `devpts` to `dev/pts`: Invalid argument: OCI runtime error' >&2\nexit 1\n"
	scriptDevcontainer(t, d, "if [ \"$n\" -eq 1 ]; then\n"+oci+"fi\n"+stubSuccess)
	env, err := d.Up(context.Background(), sp)
	if err != nil || env.Container != "work123" {
		t.Fatalf("Up() = %+v, %v; want success on the second attempt", env, err)
	}
	if n := upCalls(t, log); n != 2 {
		t.Errorf("devcontainer up ran %d times; want 2", n)
	}
	if !strings.Contains(logOf(t, log), "podman rm -f -v -t 2") {
		t.Error("the failed attempt was not cleaned up before the retry")
	}
}

func TestUpGivesUpAfterTwoOCIRuntimeErrors(t *testing.T) {
	d, log, sp := fakeEngine(t)
	scriptDevcontainer(t, d, "echo 'crun: mount `devpts` to `dev/pts`: Invalid argument: OCI runtime error' >&2\nexit 1\n")
	_, err := d.Up(context.Background(), sp)
	if err == nil || !strings.Contains(err.Error(), "second attempt") || !strings.Contains(err.Error(), "OCI runtime error") {
		t.Errorf("Up() = %v; want an error naming the second attempt and the engine's error", err)
	}
	if n := upCalls(t, log); n != 2 {
		t.Errorf("devcontainer up ran %d times; want 2", n)
	}
}

func TestUpDoesNotRetryAFailureThatIsNotATimeout(t *testing.T) {
	d, log, sp := fakeEngine(t)
	scriptDevcontainer(t, d, "echo broken >&2\nexit 1\n")
	_, err := d.Up(context.Background(), sp)
	if err == nil || strings.Contains(err.Error(), "second attempt") {
		t.Errorf("Up() = %v; want the plain failure", err)
	}
	if n := upCalls(t, log); n != 1 {
		t.Errorf("devcontainer up ran %d times; want 1", n)
	}
}

func TestUpDoesNotRetryWhenTheCallerCancels(t *testing.T) {
	d, log, sp := fakeEngine(t)
	scriptDevcontainer(t, d, "sleep 30\n")
	d.UpTimeout = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := d.Up(ctx, sp); err == nil {
		t.Error("Up() succeeded")
	}
	if n := upCalls(t, log); n != 1 {
		t.Errorf("devcontainer up ran %d times; want 1", n)
	}
}

// Backlog B-017: podman's own failure is an error, never the command's exit code.
func TestExecReportsAMissingContainerAsAnError(t *testing.T) {
	d, _, sp := fakeEngine(t)
	env, err := d.Up(context.Background(), sp)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_EXEC_EXIT", "125")
	res, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}})
	if err == nil || !strings.Contains(err.Error(), "podman couldn't run go") || res.ExitCode != 0 {
		t.Errorf("Exec() = %+v, %v; want an error and no exit code", res, err)
	}
	for _, code := range []string{"1", "2", "126", "127", "137"} {
		t.Setenv("STUB_EXEC_EXIT", code)
		if res, err := d.Exec(context.Background(), env, gungnir.Cmd{Argv: []string{"go", "test"}}); err != nil || strconv.Itoa(res.ExitCode) != code {
			t.Errorf("exit %s: Exec() = %+v, %v; the command's own exit codes stay results", code, res, err)
		}
	}
}

// Backlog B-016: a probe podman or timeout could not run does not show the network closed.
func TestUpRefusesAProbeThatCouldNotRun(t *testing.T) {
	d, log, sp := fakeEngine(t)
	t.Setenv("STUB_PROBE_EXIT", "125")
	_, err := d.Up(context.Background(), sp)
	if err == nil || !strings.Contains(err.Error(), "couldn't run") {
		t.Fatalf("Up() = %v, want a refusal: the closed-network check could not run", err)
	}
	if !strings.Contains(logOf(t, log), "podman rm -f -v -t 2 --depend work123 fw456") {
		t.Error("a sandbox that failed its check was left running")
	}
	t.Setenv("STUB_PROBE_EXIT", "124") // timeout's own status for a connect that was dropped: closed
	if _, err := d.Up(context.Background(), sp); err != nil {
		t.Errorf("a connect that timed out must show the network closed: %v", err)
	}
}

// Backlog B-028: a hung engine must not hang Down.
func TestDownGivesUpOnAHungEngine(t *testing.T) {
	d, _, sp := fakeEngine(t)
	d.DownTimeout = 300 * time.Millisecond
	t.Setenv("STUB_PS_SLEEP", "30")
	began := time.Now()
	err := d.Down(context.WithoutCancel(context.Background()), gungnir.Env{Project: Project(sp), Container: "work123"})
	if err == nil || time.Since(began) > 10*time.Second {
		t.Errorf("Down() = %v after %v; want an error, promptly", err, time.Since(began))
	}
}

// Review I-6: the engine tools get a minimal environment, not the operator's whole one. compose expands
// ${NAME} in compose.yaml from it, and nothing else in it is the factory's choice.
func TestEngineToolsGetAMinimalEnvironment(t *testing.T) {
	d, _, _ := fakeEngine(t)
	t.Setenv("YGG_UNRELATED_SETTING", "leaks-into-compose-7f3a")
	t.Setenv("HOME", "/home/ana")
	envOut := filepath.Join(t.TempDir(), "devcontainer")
	os.WriteFile(envOut, []byte("#!/bin/sh\nenv\n"), 0o755) // a tool that prints the environment it got
	d.Devcontainer = envOut
	out, err := d.DevcontainerCLI(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	if v, ok := got["YGG_UNRELATED_SETTING"]; ok {
		t.Errorf("an unrelated variable of the operator's reached the tool: YGG_UNRELATED_SETTING=%s", v)
	}
	if got["PATH"] != os.Getenv("PATH") || got["HOME"] != "/home/ana" {
		t.Errorf("PATH = %q, HOME = %q; the tools need the operator's PATH and HOME", got["PATH"], got["HOME"])
	}
	if got["CONTAINER_HOST"] != socket || got["REGISTRY_AUTH_FILE"] != filepath.Join(d.work, "registry-auth", "auth.json") || got["DOCKER_CONFIG"] != filepath.Join(d.work, "registry-auth") {
		t.Errorf("the tool lacks the factory's engine or isolated auth: %v", got)
	}
	for _, kv := range d.Env() {
		if strings.HasPrefix(kv, "YGG_UNRELATED_SETTING=") {
			t.Errorf("Env() holds %s", kv)
		}
	}
}

// Backlog N-5: an operator behind a proxy, with podman configured in its own files or with a
// company CA, keeps those settings in the engine tools; still no unrelated variable, no
// credential-like one, and the operator's registry auth never displaces the isolated one.
func TestEngineToolsKeepTheOperatorsProxyPodmanAndCAVariables(t *testing.T) {
	d, _, _ := fakeEngine(t)
	kept := map[string]string{
		"HTTP_PROXY": "http://ana:made-up-pw@proxy.example:3128", "HTTPS_PROXY": "http://proxy.example:3129",
		"NO_PROXY": "localhost,.internal.example", "http_proxy": "http://proxy.example:3130",
		"https_proxy": "http://proxy.example:3131", "no_proxy": "127.0.0.1",
		"CONTAINERS_CONF": "/etc/ana/containers.conf", "CONTAINERS_CONF_OVERRIDE": "/etc/ana/override.conf",
		"CONTAINERS_STORAGE_CONF": "/etc/ana/storage.conf", "CONTAINERS_REGISTRIES_CONF": "/etc/ana/registries.conf",
		"SSL_CERT_FILE": "/etc/ana/ca.pem", "SSL_CERT_DIR": "/etc/ana/certs",
	}
	for k, v := range kept {
		t.Setenv(k, v)
	}
	dropped := map[string]string{
		"YGG_UNRELATED_SETTING": "leaks-into-compose-7f3a", "HTTP_PROXY_TOKEN": "made-up-token-91c2",
		"REGISTRY_PASSWORD": "made-up-pw-4b7e",
	}
	for k, v := range dropped {
		t.Setenv(k, v)
	}
	t.Setenv("REGISTRY_AUTH_FILE", "/home/ana/.config/containers/auth.json")
	t.Setenv("DOCKER_CONFIG", "/home/ana/.docker")
	t.Setenv("CONTAINER_HOST", "unix:///run/user/1000/other.sock")
	envOut := filepath.Join(t.TempDir(), "devcontainer")
	os.WriteFile(envOut, []byte("#!/bin/sh\nenv\n"), 0o755) // a tool that prints the environment it got
	d.Devcontainer = envOut
	out, err := d.DevcontainerCLI(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	for k, v := range kept {
		if got[k] != v { // the values stay out of the message: a proxy URL can hold a password
			t.Errorf("%s did not reach the tool as the operator set it", k)
		}
	}
	for k := range dropped {
		if _, ok := got[k]; ok {
			t.Errorf("%s of the operator's reached the tool", k)
		}
	}
	if got["CONTAINER_HOST"] != socket || got["REGISTRY_AUTH_FILE"] != filepath.Join(d.work, "registry-auth", "auth.json") || got["DOCKER_CONFIG"] != filepath.Join(d.work, "registry-auth") {
		t.Errorf("the operator's engine or registry auth displaced the factory's: CONTAINER_HOST=%q REGISTRY_AUTH_FILE=%q DOCKER_CONFIG=%q",
			got["CONTAINER_HOST"], got["REGISTRY_AUTH_FILE"], got["DOCKER_CONFIG"])
	}
	seen := map[string]int{}
	for _, kv := range d.Env() {
		k, _, _ := strings.Cut(kv, "=")
		seen[k]++
	}
	for _, k := range []string{"CONTAINER_HOST", "REGISTRY_AUTH_FILE", "DOCKER_CONFIG"} {
		if seen[k] != 1 {
			t.Errorf("Env() holds %s %d times, want once: the factory's value only", k, seen[k])
		}
	}
}

// Backlog N-5: no name the engine tools keep from the operator looks like a credential, and Env
// refuses one even if toolEnv were to name it.
func TestToolEnvNamesNoCredential(t *testing.T) {
	for _, name := range toolEnv {
		if secretName.MatchString(name) {
			t.Errorf("toolEnv keeps %s, which looks like a credential", name)
		}
	}
	d, _, _ := fakeEngine(t)
	saved := toolEnv
	t.Cleanup(func() { toolEnv = saved })
	toolEnv = append(append([]string(nil), saved...), "YGG_PROXY_TOKEN")
	t.Setenv("YGG_PROXY_TOKEN", "made-up-token-5d1a")
	for _, kv := range d.Env() {
		if strings.HasPrefix(kv, "YGG_PROXY_TOKEN=") {
			t.Error("Env() passed YGG_PROXY_TOKEN, a name that looks like a credential")
		}
	}
}

// stopStub writes a tool that logs each TERM it gets, and a child of its own that does the same;
// body runs after the traps are set.
func stopStub(t *testing.T, name, body string) (tool, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "signals.log")
	tool = filepath.Join(dir, name)
	script := "#!/bin/sh\nLOG=" + log + "\n" +
		"(trap 'echo child TERM >> \"$LOG\"; exit 0' TERM; while :; do sleep 0.05; done) &\n" +
		"echo started >> \"$LOG\"\n" + body
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return tool, log
}

func TestCommandStopsWithSIGTERMBeforeSIGKILL(t *testing.T) {
	const grace = 500 * time.Millisecond
	t.Run("a client that exits after TERM is never killed", func(t *testing.T) {
		d, _, _ := fakeEngine(t)
		d.StopGrace = grace
		tool, log := stopStub(t, "podman", "trap 'echo TERM >> \"$LOG\"; sleep 0.2; exit 0' TERM\nwhile :; do sleep 0.05; done\n")
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := d.run(ctx, tool, "ps", "--all")
		if err == nil || !strings.Contains(err.Error(), "podman ps --all") || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("run() = %v; want an error naming the call and wrapping the deadline", err)
		}
		if err != nil && strings.Contains(err.Error(), "killed") {
			t.Errorf("run() = %v; the client was killed", err)
		}
		time.Sleep(grace + 200*time.Millisecond) // a late kill would show now
		got := logOf(t, log)
		if strings.Count(got, "\nTERM\n") != 1 || !strings.Contains(got, "child TERM") {
			t.Errorf("signals:\n%s\nwant one TERM for the client and one for its child", got)
		}
	})
	t.Run("a client that ignores TERM is killed after the grace", func(t *testing.T) {
		d, _, _ := fakeEngine(t)
		d.StopGrace = grace
		tool, log := stopStub(t, "podman", "trap 'echo TERM >> \"$LOG\"' TERM\nwhile :; do sleep 0.05; done\n")
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		began := time.Now()
		_, err := d.run(ctx, tool, "ps")
		took := time.Since(began)
		if err == nil || !strings.Contains(err.Error(), "signal: killed") {
			t.Errorf("run() = %v; want the client killed", err)
		}
		if took < 200*time.Millisecond+grace-50*time.Millisecond || took > 5*time.Second {
			t.Errorf("run() took %v; want the kill about %v after the TERM", took, grace)
		}
		if !strings.Contains(logOf(t, log), "\nTERM\n") {
			t.Errorf("signals:\n%s\nwant TERM before the kill", logOf(t, log))
		}
	})
	t.Run("a zero grace is 30 seconds and New sets it", func(t *testing.T) {
		d := &Driver{}
		if d.stopGrace() != 30*time.Second {
			t.Errorf("stopGrace() = %v; want 30s", d.stopGrace())
		}
		d.StopGrace = -time.Second
		if d.stopGrace() != 30*time.Second {
			t.Errorf("stopGrace() = %v; want 30s", d.stopGrace())
		}
		d, _, _ = fakeEngine(t)
		n, err := New(socket, d.cfg, t.TempDir())
		if err != nil || n.StopGrace != 30*time.Second {
			t.Errorf("New() StopGrace = %v, %v; want 30s", n.StopGrace, err)
		}
	})
	t.Run("Down with a hung podman", func(t *testing.T) {
		d, _, sp := fakeEngine(t)
		env := gungnir.Env{Container: "work123", Project: Project(sp)}
		d.StopGrace, d.DownTimeout = grace, 200*time.Millisecond
		tool, log := stopStub(t, "podman", "trap 'echo TERM >> \"$LOG\"' TERM\nwhile :; do sleep 0.05; done\n")
		d.Podman = tool
		began := time.Now()
		_ = d.Down(context.Background(), env)
		if time.Since(began) < grace || !strings.Contains(logOf(t, log), "\nTERM\n") {
			t.Errorf("Down took %v, signals:\n%s\nwant TERM, then a kill after the grace", time.Since(began), logOf(t, log))
		}
	})
	t.Run("Up with a hung devcontainer", func(t *testing.T) {
		d, _, sp := fakeEngine(t)
		d.StopGrace, d.UpTimeout = grace, 200*time.Millisecond
		tool, log := stopStub(t, "devcontainer", "trap 'echo TERM >> \"$LOG\"' TERM\nwhile :; do sleep 0.05; done\n")
		d.Devcontainer = tool
		began := time.Now()
		_, err := d.Up(context.Background(), sp)
		if err == nil || time.Since(began) < grace || !strings.Contains(logOf(t, log), "\nTERM\n") {
			t.Errorf("Up() = %v after %v, signals:\n%s\nwant TERM, then a kill after the grace", err, time.Since(began), logOf(t, log))
		}
	})
}

func TestExecStopsWithSIGTERMBeforeSIGKILL(t *testing.T) {
	const grace = 500 * time.Millisecond
	// The stub answers the HOME and kill calls (sh -c) at once; only the command's own exec hangs.
	stub := func(t *testing.T, trap string) (tool, log string) {
		t.Helper()
		dir := t.TempDir()
		log = filepath.Join(dir, "signals.log")
		tool = filepath.Join(dir, "podman")
		script := "#!/bin/sh\ncase \"$*\" in *'sh -c'*) exit 0 ;; esac\n" +
			"echo started >> " + log + "\n" + trap + "\nwhile :; do sleep 0.05; done\n"
		if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return tool, log
	}
	env := gungnir.Env{Container: "work123", Workdir: "/u/repos/app"}
	t.Run("a client that exits after TERM is never killed", func(t *testing.T) {
		d, _, _ := fakeEngine(t)
		d.StopGrace = grace
		tool, _ := stub(t, "trap 'echo TERM >> $0.log; sleep 0.2; exit 0' TERM")
		d.Podman = tool
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		res, err := d.Exec(ctx, env, gungnir.Cmd{Argv: []string{"sleep", "100"}})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Exec() = %+v, %v; want the deadline", res, err)
		}
		time.Sleep(grace + 200*time.Millisecond) // a late kill would show now
		got := logOf(t, tool+".log")
		if strings.Count(got, "TERM\n") != 1 || strings.Contains(got, "KILL") {
			t.Errorf("signals:\n%s\nwant one TERM and no KILL", got)
		}
	})
	t.Run("the stop goes to the client alone, not to a group", func(t *testing.T) {
		d, _, _ := fakeEngine(t)
		d.StopGrace = grace
		tool, _ := stub(t, "(trap 'echo child TERM >> $0.log; exit 0' TERM; i=0; while [ $i -lt 60 ]; do sleep 0.05; i=$((i+1)); done) &\ntrap 'echo TERM >> $0.log; exit 0' TERM")
		d.Podman = tool
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := d.Exec(ctx, env, gungnir.Cmd{Argv: []string{"sleep", "100"}})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Exec() = %v; want the deadline", err)
		}
		time.Sleep(200 * time.Millisecond)
		got := logOf(t, tool+".log")
		if !strings.Contains(got, "TERM\n") || strings.Contains(got, "child TERM") {
			t.Errorf("signals:\n%s\nwant TERM for the client only", got)
		}
	})
	t.Run("a client that never exits is killed after the grace", func(t *testing.T) {
		d, _, _ := fakeEngine(t)
		d.StopGrace = grace
		tool, _ := stub(t, "trap 'echo TERM >> $0.log' TERM")
		d.Podman = tool
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		began := time.Now()
		_, err := d.Exec(ctx, env, gungnir.Cmd{Argv: []string{"sleep", "100"}})
		took := time.Since(began)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Exec() = %v; want the deadline", err)
		}
		if took < 200*time.Millisecond+grace-50*time.Millisecond || took > 5*time.Second {
			t.Errorf("Exec() took %v; want the kill about %v after the TERM", took, grace)
		}
		if !strings.Contains(logOf(t, tool+".log"), "TERM\n") {
			t.Errorf("signals:\n%s\nwant TERM before the kill", logOf(t, tool+".log"))
		}
	})
}
