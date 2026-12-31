package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
)

// Label marks a gateway's container, with the run's id. It is not the label of a sandbox.
const Label = "dev.ouroboric.ygg.gateway"

// wayOut is the engine's default network, on which the gateway reaches a provider or a server on another machine.
const wayOut = "podman"

// socketFile is where the program finds the socket of a server on this machine (program/endpoint.go).
const socketFile = "/endpoint.sock"

// The exit codes of the program (program/main.go). The engine's own codes are others.
const (
	ExitClosed    = 0 // standard input was closed
	ExitFailed    = 1
	ExitArguments = 2
)

// UnknownReason stands for what the gateway said on standard error when it is none of the program's reasons.
const UnknownReason = "unknown reason"

// reasons are the program's reasons to end (program/main.go). None quotes anything that the program was given.
var reasons = map[string]bool{
	"the arguments are wrong: they are -network, an IPv4 network, -port and -lists": true,
	"the lists cannot be loaded":                     true,
	"its memory cannot be closed to other processes": true,
	"the first line is not an endpoint":              true,
	"the endpoint's credential is not one: it needs at least 20 printable ASCII characters and no space": true,
	"the endpoint's address is not in its one form":                                                      true,
	"an address for an endpoint that the program knows":                                                  true,
	"an address without https, for a credential or in a strict run":                                      true,
	"a second endpoint": true,
	"it has no lists for this kind of endpoint, so no session could send anything": true,
	"a line that is not one of the protocol's":                                     true,
	"a placeholder that was used":                                                  true,
	"a session that is there already":                                              true,
	"the machine has no one address in the network":                                true,
	"it cannot listen, or stopped listening":                                       true,
	"no line for too long":                                                         true,
	"standard input closed":                                                        true,
}

// Spec says which gateway to start.
type Spec struct {
	Run      string // the run's id
	Network  string // the run's internal network
	Name     string // the name by which a sandbox reaches the gateway on that network
	Port     int
	Sessions int    // how many sessions can be live at once: it sets the limit on memory
	Address  string // empty, or the address on Network that an earlier gateway of this run had
	Socket   string // empty, or the path of the socket of a relay of this run (Odin's internal/relay)
}

var plainName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func (s Spec) check() error {
	for _, v := range []struct{ what, value string }{{"run", s.Run}, {"network", s.Network}, {"name", s.Name}} {
		if !plainName.MatchString(v.value) {
			return fmt.Errorf("the gateway's %s %q is not a plain name", v.what, v.value)
		}
	}
	if s.Port < 1 || s.Port > 65535 || s.Sessions < 1 {
		return fmt.Errorf("the gateway needs a port and at least one session, not port %d and %d sessions", s.Port, s.Sessions)
	}
	if s.Socket != "" {
		return checkSocket(s.Socket, s.Run)
	}
	return nil
}

// checkSocket refuses anything but the socket of a relay of run, in a private folder of this user, on a path that no
// other user can change. The names of the folder and the socket belong together with those that Odin's internal/relay
// makes: change both.
// So what is there when the engine mounts it, after this check, is what was checked. No message holds the path.
func checkSocket(path, run string) error {
	relay := regexp.MustCompile("^ygg-relay-" + regexp.QuoteMeta(run) + "-[0-9a-f]{8}$")
	if filepath.Base(path) != "socket" || !relay.MatchString(filepath.Base(filepath.Dir(path))) {
		return errors.New("the gateway's socket is not one that a relay of its run made")
	}
	// A comma or a quote would give the engine's option --mount more than one path.
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsFunc(path, func(r rune) bool { return r == ',' || r == '"' || unicode.IsControl(r) }) {
		return errors.New("the gateway's socket needs a clean, absolute path with no comma, quote or control character")
	}
	st, err := os.Lstat(path)
	if err != nil || st.Mode().Type() != fs.ModeSocket {
		return errors.New("the gateway's socket is not there, or is no socket")
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() { // a link is none
			return errors.New("a part of the path of the gateway's socket is a link, or no folder")
		}
		owner, ok := st.Sys().(*syscall.Stat_t)
		own := ok && int64(owner.Uid) == int64(os.Geteuid())
		if dir == filepath.Dir(path) && (!own || st.Mode().Perm() != 0o700) {
			return errors.New("the folder of the gateway's socket is not this user's alone, with mode 0700")
		}
		// Where all may write, as in /tmp, the sticky bit keeps each from the folders of others.
		if !ok || !own && owner.Uid != 0 || st.Mode().Perm()&0o022 != 0 && st.Mode()&fs.ModeSticky == 0 {
			return errors.New("another user can change the path of the gateway's socket")
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// arguments is the whole command of the start. The credential, the placeholders and the endpoint's addresses are not in it:
// they go to the program on its standard input.
func arguments(name, image, subnet string, s Spec) []string {
	network := s.Network + ":alias=" + s.Name
	if s.Address != "" {
		network += ",ip=" + s.Address
	}
	// 128 MiB, and 128 MiB for each session that can be live: a session's bodies are at most 32 MiB at once.
	memory := strconv.Itoa(128+128*s.Sessions) + "m"
	way := []string{"--network", wayOut}
	if s.Socket != "" { // instead of a way out, and the only thing of this machine that the container gets
		way = []string{"--mount", "type=bind,src=" + s.Socket + ",dst=" + socketFile + ",ro=true,relabel=private"}
	}
	var lists []string // of every program: which one a session has is known when it begins
	for _, name := range slices.Sorted(maps.Keys(listFiles())) {
		lists = append(lists, "-lists", "/lists/"+name)
	}
	return slices.Concat([]string{
		"run", "--rm", "-i", "--pull=never", "--name", name,
		"--label", Label + "=" + s.Run,
		"--network", network}, way, []string{
		"--http-proxy=false", "--unsetenv-all",
		"--user", "65534:65534", "--cap-drop", "all", "--security-opt", "no-new-privileges",
		"--read-only", "--read-only-tmpfs=false",
		"--memory", memory, "--memory-swap", memory, "--pids-limit", "256",
		"--ulimit", "core=0", "--log-driver", "none",
		image, "-network", subnet, "-port", strconv.Itoa(s.Port),
	}, lists)
}

// Gateway is a started gateway. Its protocol is that of the program: lines of JSON on Stdin and Stdout.
type Gateway struct {
	Name   string // the container's, new at each start
	Stdin  io.WriteCloser
	Stdout io.Reader // read it to its end before Wait

	engine  Engine
	network string
	cmd     *exec.Cmd
	stderr  *tail
}

// Start starts the gateway's container on the image of a run, which it neither builds nor pulls. ctx bounds the calls
// that Start makes, not the gateway's life: it ends when Stdin is closed, or by Remove.
func Start(ctx context.Context, e Engine, s Spec) (*Gateway, error) { return start(ctx, e, Image(), s) }

func start(ctx context.Context, e Engine, image string, s Spec) (*Gateway, error) {
	if err := errors.Join(e.check(), s.check()); err != nil {
		return nil, err
	}
	subnet, err := subnetOf(ctx, e, s.Network)
	if err != nil {
		return nil, err
	}
	if s.Address != "" {
		if a, err := netip.ParseAddr(s.Address); err != nil || !subnet.Contains(a) {
			return nil, fmt.Errorf("the gateway's address %q is not in the network %s", s.Address, subnet)
		}
	}
	var random [6]byte
	_, _ = rand.Read(random[:])
	g := &Gateway{Name: "ygg-gateway-" + s.Run + "-" + hex.EncodeToString(random[:]), engine: e, network: s.Network,
		stderr: &tail{}}
	g.cmd = e.command(context.WithoutCancel(ctx), arguments(g.Name, image, subnet.String(), s)...)
	g.cmd.Stderr = g.stderr
	if g.Stdin, err = g.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if g.Stdout, err = g.cmd.StdoutPipe(); err != nil {
		return nil, err
	}
	if err := g.cmd.Start(); err != nil {
		return nil, err
	}
	return g, nil
}

// subnetOf returns the one IPv4 subnet of a network.
func subnetOf(ctx context.Context, e Engine, network string) (netip.Prefix, error) {
	out, err := e.run(ctx, "network", "inspect", "--format", "{{range .Subnets}}{{.Subnet}} {{end}}", network)
	if err != nil {
		return netip.Prefix{}, err
	}
	var v4 []netip.Prefix
	for _, f := range strings.Fields(out) {
		if p, err := netip.ParsePrefix(f); err == nil && p.Addr().Is4() {
			v4 = append(v4, p)
		}
	}
	if len(v4) != 1 {
		return netip.Prefix{}, fmt.Errorf("the network %s has %d IPv4 subnets, not one", network, len(v4))
	}
	return v4[0], nil
}

// Address returns the gateway's address on the run's network, which a later Start takes in Spec.Address. Ask once
// the gateway said that it is ready.
func (g *Gateway) Address(ctx context.Context) (string, error) {
	out, err := g.engine.run(ctx, "inspect", "--format", `{{(index .NetworkSettings.Networks "`+g.network+`").IPAddress}}`, g.Name)
	if err != nil {
		return "", err
	}
	if _, err := netip.ParseAddr(out); err != nil {
		return "", fmt.Errorf("the engine gives the gateway no address on %s", g.network)
	}
	return out, nil
}

// Remove closes Stdin and removes the container, running or not. Right after Start there may be no container yet: the
// engine then makes one after the removal, which reads the end of its input, ends and is removed by --rm. So the caller
// then calls Wait, which returns when the client has ended, also when it gives -1.
func (g *Gateway) Remove(ctx context.Context) error {
	_ = g.Stdin.Close() // closed already is as good
	_, err := g.engine.run(ctx, "rm", "-f", "-i", "-t", "0", g.Name)
	return err
}

// Wait waits for the gateway to end and returns the exit code, or -1 when there is none.
func (g *Gateway) Wait() int {
	err := g.cmd.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return -1
	}
	return g.cmd.ProcessState.ExitCode()
}

// Reason returns why the program ended, from the last line of its standard error, after Wait. It is one of the
// program's reasons, or UnknownReason: no other text of the standard error is ever given out.
func (g *Gateway) Reason() string {
	lines := strings.Split(strings.TrimSuffix(string(g.stderr.b), "\n"), "\n")
	if r, ok := strings.CutPrefix(lines[len(lines)-1], "ygg-gateway: "); ok && reasons[r] {
		return r
	}
	return UnknownReason
}

// tail keeps the last 4 KiB of what is written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	const keep = 4 << 10
	n := len(p)
	p = p[max(0, n-keep):]
	t.b = append(t.b[max(0, len(t.b)+len(p)-keep):], p...)
	return n, nil
}
