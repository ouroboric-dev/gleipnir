//go:build sandbox

package gateway

// The gateway on a real engine (change credential-gateway-claude-code, R14), with the same environment as the tests of
// package sandbox. The stand-in (testdata/standin.js) takes the provider's place: the gateway of a test build gets the
// stand-in's address alone, with its port and its certificate set at link time, so that nothing can reach a real
// address. The token and the placeholders are made up here. Each network and container is named for this run alone and
// removed by name at the end, as are the images that the test built; the test touches nothing else on the engine. The
// sessions run the pinned program in the factory's work image, which the test does not build.
//
// Run: go test -tags sandbox -v -timeout 40m ./gateway

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ouroboric-dev/gleipnir/sandbox"
	"github.com/ouroboric-dev/gungnir"
)

// ClaudeArgs is the adapter's command line (claudecode.Args). integration_args_test.go sets it: the adapter imports
// this package, so a test inside the package cannot import the adapter.
var ClaudeArgs func(gungnir.Task) []string

// ClaudeSession runs a task through the adapter itself, for a session whose input only the adapter builds, such as
// one with a picture. integration_args_test.go sets it too.
var ClaudeSession func(context.Context, gungnir.Task) (gungnir.Result, error)

const (
	gatewayPort = 8443
	model       = "claude-sonnet-5"
)

type rig struct {
	t       *testing.T
	ctx     context.Context
	engine  Engine
	raw     Engine // without the limits of the test, for what reads
	run     string // the run's id, and the prefix of every name
	network string // internal
	token   string
	work    string // the factory's work image
}

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newRig makes the run's internal network. Every container of the test has at most one CPU and 1 GB, and a build four
// CPUs and 4 GB: the client of the test's engine is a script that adds those limits.
func newRig(t *testing.T) *rig {
	t.Helper()
	socket, tree := os.Getenv("YGG_SANDBOX_ENGINE"), os.Getenv("YGG_SANDBOX_TREE")
	if socket == "" || tree == "" {
		t.Skip("set YGG_SANDBOX_ENGINE and YGG_SANDBOX_TREE to run the integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	work, err := os.MkdirTemp(tree, "gateway-it-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(work) })
	d, err := sandbox.New(socket, sandbox.Config{}, work)
	if err != nil {
		t.Fatal(err)
	}
	podman, err := exec.LookPath(d.Podman)
	if err != nil {
		t.Fatal(err)
	}
	limited := filepath.Join(work, "podman")
	script := "#!/bin/sh\ncase $1 in\n" +
		"run) shift; exec " + podman + " run --cpus 1 \"$@\";;\n" +
		"build) shift; exec " + podman + " build --cpu-period 100000 --cpu-quota 400000 --memory 4g \"$@\";;\n" +
		"*) exec " + podman + " \"$@\";;\nesac\n"
	if err := os.WriteFile(limited, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// What would change the program's ways or the client's, set where podman is called: none of it may matter.
	env := append(d.Env(), "HTTP_PROXY=http://made-up.invalid:1", "HTTPS_PROXY=http://made-up.invalid:1",
		"http_proxy=http://made-up.invalid:1", "https_proxy=http://made-up.invalid:1",
		"SSL_CERT_FILE=/made-up/certificates", "GODEBUG=http2client=0")
	r := &rig{t: t, ctx: ctx, engine: Engine{Podman: limited, Env: env, Work: work}, run: "oj-t006g-" + random(4),
		token: "made-up-token-" + random(20), work: sandbox.FactoryImages().Work}
	r.raw = Engine{Podman: podman, Env: d.Env()}
	r.network = r.run + "-net"
	r.podman("network", "create", "--internal", r.network)
	t.Cleanup(func() { r.remove("network", "rm", r.network) })
	return r
}

func (r *rig) podman(args ...string) string {
	r.t.Helper()
	out, err := r.engine.run(r.ctx, args...)
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *rig) remove(args ...string) {
	if _, err := r.engine.run(context.Background(), args...); err != nil {
		r.t.Errorf("removing what the test made: %v", err)
	}
}

// image builds the gateway's image from base and link and removes it at the end, unless it was there
// before. The tag is a hash of every input, so an image that is there is the image of these inputs:
// building over it would give its tag to a new copy, so it is left alone.
func (r *rig) image(link string) string {
	r.t.Helper()
	in := built()
	in.link = link
	return r.imageOf(in)
}

func (r *rig) imageOf(in inputs) string {
	r.t.Helper()
	if _, err := r.engine.run(r.ctx, "image", "exists", in.tag()); err == nil {
		return in.tag()
	}
	tag, err := build(r.ctx, r.engine, in)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { r.remove("rmi", tag) })
	return tag
}

// standIn starts the stand-in on the engine's default network and returns its address, the image of a gateway that
// trusts it, and a reader of what it says.
func (r *rig) standIn() (address, image string, said func() string) {
	r.t.Helper()
	if _, err := r.engine.run(r.ctx, "image", "exists", r.work); err != nil {
		r.t.Skipf("the factory's work image %s is not there; build it with `ygg sandbox build`", r.work)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		r.t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "stand-in"},
		DNSNames: []string{"api.anthropic.com"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		r.t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		r.t.Fatal(err)
	}
	standin, err := filepath.Abs("testdata/standin.js")
	if err != nil {
		r.t.Fatal(err)
	}
	files := map[string][]byte{"cert.pem": certPEM, "key.pem": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(r.engine.Work, name), b, 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(standin); err != nil {
		r.t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(r.engine.Work, "standin.js"), b, 0o644); err != nil {
		r.t.Fatal(err)
	}
	name := r.run + "-standin"
	sum := sha256.Sum256([]byte(r.token))
	mount := func(f string) string { return filepath.Join(r.engine.Work, f) + ":/" + f + ":ro,z" }
	// The log is a file: the system's journal, which podman may use, drops lines when the machine is busy.
	r.podman("run", "-d", "--pull=never", "--log-driver", "k8s-file", "--name", name, "--memory", "1g", "--network", wayOut, "--user", "1000:1000",
		"--cap-drop", "all", "-e", "STANDIN_PORT=8443", "-e", "MADE_UP_SHA256="+hex.EncodeToString(sum[:]),
		"-v", mount("standin.js"), "-v", mount("cert.pem"), "-v", mount("key.pem"), "--entrypoint", "node", r.work, "/standin.js")
	r.t.Cleanup(func() { r.remove("rm", "-f", "-t", "0", name) })
	said = func() string { return r.podman("logs", name) }
	for i := 0; !strings.Contains(said(), "standin-ready"); i++ {
		if i == 100 {
			r.t.Fatalf("the stand-in did not start: %s", said())
		}
		time.Sleep(100 * time.Millisecond)
	}
	address = r.podman("inspect", "--format", `{{(index .NetworkSettings.Networks "`+wayOut+`").IPAddress}}`, name)
	image = r.image("-X main.portOverride=8443 -X main.authorityOverride=" + base64.StdEncoding.EncodeToString(certPEM))
	if image == Image() {
		r.t.Fatal("the image of the test build has the tag of a run's")
	}
	return address, image, said
}

// fed is a gateway that the test feeds and beats for.
type fed struct {
	*Gateway
	r     *rig
	mu    sync.Mutex
	lines []string
	done  chan struct{}
	quit  chan struct{}
	close sync.Once
}

// gateway starts a gateway of image, gives it the token and the addresses, and waits until it is ready.
func (r *rig) gateway(image, address string, spec Spec) *fed {
	r.t.Helper()
	return r.feed(image, spec, map[string]any{"endpoint": map[string]any{"kind": "claude", "credential": r.token, "strict": false}},
		map[string]any{"addresses": []string{address}})
}

// feed starts a gateway of image, gives it its first lines, and waits until it is ready.
func (r *rig) feed(image string, spec Spec, first ...map[string]any) *fed {
	r.t.Helper()
	spec.Run, spec.Network, spec.Name, spec.Port = r.run, r.network, "ygg-gateway", gatewayPort
	g, err := start(r.ctx, r.engine, image, spec)
	if err != nil {
		r.t.Fatal(err)
	}
	f := &fed{Gateway: g, r: r, done: make(chan struct{}), quit: make(chan struct{})}
	r.t.Cleanup(func() {
		f.stop()
		if err := g.Remove(context.Background()); err != nil {
			r.t.Errorf("removing the test's gateway: %v", err)
		}
	})
	go func() {
		defer close(f.done)
		for s := bufio.NewScanner(g.Stdout); s.Scan(); {
			f.mu.Lock()
			f.lines = append(f.lines, s.Text())
			f.mu.Unlock()
		}
	}()
	for _, line := range first {
		f.say(line)
	}
	go func() {
		for {
			f.say(map[string]any{"beat": true})
			select {
			case <-f.quit:
				return
			case <-time.After(time.Second):
			}
		}
	}()
	f.await(`{"ready":`)
	return f
}

func (f *fed) say(line any) {
	b, _ := json.Marshal(line)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = f.Stdin.Write(append(b, '\n'))
}

func (f *fed) said() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.lines)
}

// await returns the first line that begins with start and holds each of holds.
func (f *fed) await(start string, holds ...string) string {
	f.r.t.Helper()
	for i := 0; i < 600; i++ {
		for _, l := range f.said() {
			if strings.HasPrefix(l, start) && !slices.ContainsFunc(holds, func(h string) bool { return !strings.Contains(l, h) }) {
				return l
			}
		}
		select {
		case <-f.done:
			f.r.t.Fatalf("the gateway ended, %d, %q, before %s; it said %q", f.Wait(), f.Reason(), start, f.said())
		case <-time.After(100 * time.Millisecond):
		}
	}
	f.r.t.Fatalf("the gateway never said %s; it said %q", start, f.said())
	return ""
}

// stop closes the gateway's input and waits for it.
func (f *fed) stop() {
	f.close.Do(func() {
		close(f.quit)
		f.mu.Lock()
		_ = f.Stdin.Close()
		f.mu.Unlock()
		<-f.done
		if code := f.Wait(); code != ExitClosed || f.Reason() != "standard input closed" {
			f.r.t.Errorf("the gateway ended with %d, %q", code, f.Reason())
		}
	})
}

// begin begins a session and returns its placeholder.
func (f *fed) begin(name string) string {
	f.r.t.Helper()
	placeholder := "made-up-placeholder-" + random(16)
	f.say(map[string]any{"begin": map[string]any{"placeholder": placeholder, "name": name, "program": "claude-code", "models": []string{model}}})
	f.await(`{"begun":{"name":"` + name + `"`)
	return placeholder
}

// node runs a script in a container of the test's own on a network and returns what it prints.
func (r *rig) node(network, script string) string {
	r.t.Helper()
	return r.podman("run", "--rm", "--pull=never", "--name", r.run+"-node-"+random(3), "--memory", "1g", "--network", network,
		"--user", "1000:1000", "--cap-drop", "all", "--entrypoint", "node", r.work, "-e", script)
}

func TestGatewayHoldsTheTokenAlone(t *testing.T) {
	r := newRig(t)
	address, image, standin := r.standIn()
	run := r.image("") // the image of a run
	if run != Image() {
		t.Fatalf("Build() gives %s, Image() %s", run, Image())
	}

	// The image holds the program, the lists and the certificates, and no shell. So does the test's, the one that runs.
	for _, tag := range []string{run, image} {
		archive := filepath.Join(r.engine.Work, "image.tar")
		r.podman("save", "-o", archive, tag)
		files := layers(t, archive, r.token)
		if want := []string{"etc/ssl/certs/ca-certificates.crt", "lists/claude-code.json",
			"lists/opencode-openrouter.json", "lists/opencode-own.json", "lists/pi-openrouter.json", "lists/pi-own.json", "ygg-gateway"}; !slices.Equal(files, want) {
			t.Errorf("%s holds %q, want %q", tag, files, want)
		}
		os.Remove(archive)
	}

	g := r.gateway(image, address, Spec{Sessions: 1})
	placeholder := g.begin("alone")
	first, err := g.Address(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A request goes through, so the gateway has used the token. The body is the least that is on the lists.
	answer := r.node(r.network, `fetch("http://ygg-gateway:8443/v1/messages?beta=true", {method: "POST", headers: {authorization: "Bearer `+placeholder+`",
	  "content-type": "application/json", "anthropic-version": "2023-06-01", "anthropic-beta": "oauth-2025-04-20"},
	  body: JSON.stringify({model: "`+model+`", max_tokens: 1, messages: [{role: "user", content: "[session none]"}]})}).then(async (a) => console.log(a.status))`)
	if answer != "200" || !strings.Contains(standin(), `"made_up_credential":true`) {
		t.Errorf("a request gets %s, and the stand-in says %s", answer, standin())
	}

	inspect := r.podman("inspect", g.Name)
	for where, text := range map[string]string{"podman inspect": inspect, "what the gateway said": strings.Join(g.said(), "\n")} {
		if strings.Contains(text, r.token) || strings.Contains(text, placeholder) {
			t.Errorf("%s holds the token or the placeholder", where)
		}
	}
	if logs, err := r.engine.run(r.ctx, "logs", g.Name); err == nil && logs != "" {
		t.Errorf("podman logs gives %q", logs)
	}
	// No command line and no environment that a process of this user can read holds it.
	procs, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, p := range procs {
		for _, file := range []string{"cmdline", "environ"} {
			b, err := os.ReadFile(filepath.Join(p, file))
			if err != nil {
				continue
			}
			read++
			if bytes.Contains(b, []byte(r.token)) || bytes.Contains(b, []byte(placeholder)) {
				t.Errorf("%s/%s holds the token or the placeholder", p, file)
			}
		}
	}
	if read == 0 {
		t.Error("no process could be read, so nothing is shown")
	}

	var c []struct {
		Mounts []any
		Config struct {
			Env    []string
			User   string
			Labels map[string]string
		}
		HostConfig struct {
			ReadonlyRootfs               bool
			Memory, MemorySwap           int64
			PidsLimit                    int64
			CapDrop, CapAdd, SecurityOpt []string
			PortBindings                 map[string]any
			LogConfig                    struct{ Type string }
			Ulimits                      []struct {
				Name       string
				Soft, Hard int64
			}
		}
		EffectiveCaps   []string
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
		}
	}
	if err := json.Unmarshal([]byte(inspect), &c); err != nil || len(c) != 1 {
		t.Fatalf("podman inspect: %v", err)
	}
	h := c[0].HostConfig
	core := false
	for _, u := range h.Ulimits {
		core = core || strings.Contains(strings.ToUpper(u.Name), "CORE") && u.Soft == 0 && u.Hard == 0
	}
	if len(c[0].Mounts) != 0 || c[0].Config.User != "65534:65534" || c[0].Config.Labels[Label] != r.run ||
		len(c[0].EffectiveCaps) != 0 || len(h.CapAdd) != 0 || len(h.PortBindings) != 0 || !h.ReadonlyRootfs ||
		h.Memory != 256<<20 || h.MemorySwap != 256<<20 || h.PidsLimit != 256 || h.LogConfig.Type != "none" || !core ||
		!slices.Contains(h.SecurityOpt, "no-new-privileges") {
		t.Errorf("the container is not as R14 says: %s", inspect)
	}
	networks := c[0].NetworkSettings.Networks
	if len(networks) != 2 || networks[r.network].IPAddress != first || networks[wayOut].IPAddress == "" {
		t.Fatalf("the gateway is on %v, and Address() = %q", networks, first)
	}
	// The environment is what the engine always sets, and nothing of the image, the host or the caller.
	for _, e := range c[0].Config.Env {
		if name, _, _ := strings.Cut(e, "="); name != "HOME" && name != "HOSTNAME" {
			t.Errorf("the gateway's environment holds %s", name)
		}
	}
	// From the default network the port is closed at both addresses.
	for _, a := range []string{first, networks[wayOut].IPAddress} {
		got := r.node(wayOut, `const s = require("net").connect({host: "`+a+`", port: 8443});
		  const end = (w) => { console.log(w); process.exit(0); };
		  s.setTimeout(3000, () => end("closed: no answer")); s.on("error", (e) => end("closed: " + e.code));
		  s.on("close", () => end("closed: at once")); s.on("data", () => end("open: it answered"));
		  s.on("connect", () => s.write("HEAD /api/hello HTTP/1.1\r\nhost: x\r\n\r\n"));`)
		if !strings.HasPrefix(got, "closed") {
			t.Errorf("from the default network, %s: %s", a, got)
		}
	}
	// A start on an address that was used before gives that address again.
	g.stop()
	_ = g.Remove(r.ctx)
	again := r.gateway(image, address, Spec{Sessions: 1, Address: first})
	if got, err := again.Address(r.ctx); err != nil || got != first {
		t.Errorf("a start on %s gives %s, %v", first, got, err)
	}
	if again.Name == g.Name {
		t.Error("two starts have one name")
	}
}

// layers returns the files of every layer of a saved image, and fails when a layer or the configuration holds secret.
func layers(t *testing.T, archive, secret string) []string {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var files []string
	for outer := tar.NewReader(f); ; {
		h, err := outer.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(outer)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(secret)) {
			t.Errorf("%s of the saved image holds the token", h.Name)
		}
		if h.Typeflag != tar.TypeReg || !strings.HasSuffix(h.Name, ".tar") {
			continue
		}
		for inner := tar.NewReader(bytes.NewReader(b)); ; {
			e, err := inner.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if e.Typeflag != tar.TypeDir {
				files = append(files, strings.TrimPrefix(e.Name, "/"))
			}
		}
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// session runs the pinned program in the work image, on the run's network, with the command of the adapter, and
// returns its stream.
func (r *rig) session(name, placeholder string, task gungnir.Task, env ...string) string {
	setup := `mkdir -p /tmp/w && cd /tmp/w && printf 'module.exports = (a, b) => a - b;\n' >add.js &&
printf "if (require('./add.js')(2, 3) !== 5) process.exit(1);\n" >test.js &&
i=0; while [ $i -lt 600 ]; do echo "Line $i: a plain filler sentence for a long session."; i=$((i+1)); done >part.txt && echo pear >last.txt &&
git init -q && exec "$@"`
	args := []string{"run", "--rm", "-i", "--pull=never", "--name", r.run + "-session-" + name, "--memory", "1g", "--network", r.network,
		"--user", "1000:1000", "--cap-drop", "all", "--security-opt", "no-new-privileges", "-e", "HOME=/home/ygg",
		"-e", "ANTHROPIC_BASE_URL=http://ygg-gateway:8443", "-e", "CLAUDE_CODE_OAUTH_TOKEN=" + placeholder}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	args = append(append(args, "--entrypoint", "sh", r.work, "-c", setup, "sh"), ClaudeArgs(task)...)
	cmd := r.engine.command(r.ctx, args...)
	cmd.Stdin = strings.NewReader("Do the made-up task of this folder. [session " + name + "]")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		r.t.Errorf("the session %s: %v: %s", name, err, stderr.String())
	}
	return out.String()
}

// inImage runs each command of the adapter in the work image, on the run's network, with the command's environment.
type inImage struct {
	r    *rig
	name string
	n    int
}

func (s *inImage) Run(ctx context.Context, c gungnir.Cmd) (gungnir.ExecResult, error) {
	s.n++
	args := []string{"run", "--rm", "-i", "--pull=never", "--name", fmt.Sprintf("%s-session-%s-%d", s.r.run, s.name, s.n),
		"--memory", "1g", "--network", s.r.network, "--user", "1000:1000", "--cap-drop", "all",
		"--security-opt", "no-new-privileges", "-e", "HOME=/home/ygg"}
	for k, v := range c.Env {
		args = append(args, "-e", k+"="+v)
	}
	args = append(append(args, "--entrypoint", "sh", s.r.work, "-c", `mkdir -p /tmp/w && cd /tmp/w && exec "$@"`, "sh"), c.Argv...)
	cmd := s.r.engine.command(ctx, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	return gungnir.ExecResult{}, cmd.Run()
}

// pictureSession sends one picture through the adapter and the gateway, and returns the SHA-256 of its bytes.
func (r *rig) pictureSession(name, placeholder string) string {
	r.t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, 200, 100))
	draw.Draw(picture, picture.Bounds(), image.NewUniform(color.RGBA{R: 20, G: 90, B: 160, A: 255}), image.Point{}, draw.Src)
	var b bytes.Buffer
	if err := png.Encode(&b, picture); err != nil {
		r.t.Fatal(err)
	}
	dir := r.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "one.png"), b.Bytes(), 0o600); err != nil {
		r.t.Fatal(err)
	}
	res, err := ClaudeSession(r.ctx, gungnir.Task{Node: name, Attempt: 1, Model: model, MaxTurns: 5, ReadOnly: true,
		Prompt: "What is in the picture? [session " + name + "]", Images: []string{"one.png"}, Workdir: dir,
		TranscriptDir: r.t.TempDir(), Sandbox: &inImage{r: r, name: name},
		Gateway: &gungnir.SessionGateway{URL: "http://ygg-gateway:8443", Placeholder: placeholder}})
	if err != nil || res.Status != gungnir.StatusOK {
		r.t.Errorf("the session %s: %+v, %v", name, res, err)
	}
	sum := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(sum[:])
}

// result checks that a session's stream ends well: it finished with no error, and no tool failed.
func result(t *testing.T, name, stream string) {
	t.Helper()
	finished, failed := false, strings.Contains(stream, `"is_error":true`)
	for _, line := range strings.Split(stream, "\n") {
		var e struct {
			Type, Subtype string
			IsError       bool `json:"is_error"`
		}
		if json.Unmarshal([]byte(line), &e) == nil && e.Type == "result" {
			finished = e.Subtype == "success" && !e.IsError
		}
	}
	if !finished || failed {
		t.Errorf("the session %s did not complete: %s", name, stream[max(0, len(stream)-4000):])
	}
}

// refusals checks the gateway's reports: each session's requests reached the provider, and the gateway refused none
// but HEAD /api/hello.
func refusals(t *testing.T, g *fed, sessions ...string) {
	t.Helper()
	for _, name := range sessions {
		g.say(map[string]any{"end": map[string]any{"name": name}})
		ended := g.await(`{"ended":`, `"name":"`+name+`"`)
		if !strings.Contains(ended, `"status":200`) {
			t.Errorf("the session %s: %s", name, ended)
		}
	}
	for _, l := range g.said() {
		if strings.HasPrefix(l, `{"refused":`) && !strings.Contains(l, `"/api/hello"`) || strings.HasPrefix(l, `{"cut":`) {
			t.Errorf("the gateway: %s", l)
		}
	}
}

func TestThePinnedProgramWorksThroughIt(t *testing.T) {
	r := newRig(t)
	address, image, standin := r.standIn()
	g := r.gateway(image, address, Spec{Sessions: 1})
	compact := []string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW=100000", "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=15"}
	sessions := []struct {
		name string
		task gungnir.Task
		env  []string
		want []string // what the stream holds
	}{
		{name: "task", task: gungnir.Task{Model: model, MaxTurns: 20}, want: []string{`"name":"Read"`, `"name":"Edit"`, `"name":"Bash"`}},
		{name: "reviewer", task: gungnir.Task{Model: model, MaxTurns: 20, ReadOnly: true, Output: "ygg.review/v1"},
			want: []string{`"name":"mcp__ygg__submit"`, "accepted: the document is a valid"}},
		{name: "thinking", task: gungnir.Task{Model: model, MaxTurns: 20}, want: []string{`"type":"thinking"`}},
		{name: "compact", task: gungnir.Task{Model: model, MaxTurns: 20}, env: compact, want: []string{`"subtype":"compact_boundary"`}},
	}
	var names []string
	for _, s := range sessions {
		stream := r.session(s.name, g.begin(s.name), s.task, s.env...)
		result(t, s.name, stream)
		for _, w := range s.want {
			if !strings.Contains(stream, w) {
				t.Errorf("the session %s holds no %s", s.name, w)
			}
		}
		names = append(names, s.name)
	}
	sum := r.pictureSession("picture", g.begin("picture"))
	names = append(names, "picture")
	refusals(t, g, names...)
	said := standin()
	if !strings.Contains(said, `"session":"picture","pictures":["`+sum+`"]`) {
		t.Errorf("no request of the session with a picture holds the picture's bytes, %s: %s", sum, said)
	}
	if strings.Contains(said, `"made_up_credential":false`) || strings.Contains(said, `"placeholder_seen":true`) {
		t.Errorf("the stand-in: %s", said)
	}
}

func TestTwoSessionsAtOnce(t *testing.T) {
	r := newRig(t)
	address, image, standin := r.standIn()
	g := r.gateway(image, address, Spec{Sessions: 2})
	a, b := g.begin("pair-a"), g.begin("pair-b")
	if a == b {
		t.Fatal("one placeholder")
	}
	var wg sync.WaitGroup
	for name, placeholder := range map[string]string{"pair-a": a, "pair-b": b} {
		wg.Go(func() { result(t, name, r.session(name, placeholder, gungnir.Task{Model: model, MaxTurns: 10})) })
	}
	wg.Wait()
	refusals(t, g, "pair-a", "pair-b")
	if said := standin(); strings.Contains(said, `"made_up_credential":false`) {
		t.Errorf("the stand-in: %s", said)
	}

	// The gateway sees each sandbox with an address of its own: it holds 64 connections of one and serves another.
	name := r.run + "-many"
	r.podman("run", "-d", "--pull=never", "--log-driver", "k8s-file", "--name", name, "--memory", "1g", "--network", r.network, "--user", "1000:1000",
		"--cap-drop", "all", "--entrypoint", "node", r.work, "-e", `const net = require("net"); let open = 0;
for (let i = 0; i < 80; i++) { const s = net.connect({host: "ygg-gateway", port: 8443}, () => { open++; s.on("close", () => open--); }); s.on("error", () => {}); }
setTimeout(() => console.log("open " + open), 2000); setTimeout(() => {}, 120000);`)
	t.Cleanup(func() { r.remove("rm", "-f", "-t", "0", name) })
	var held string
	for i := 0; held == "" && i < 100; i++ {
		time.Sleep(200 * time.Millisecond)
		held = r.podman("logs", name)
	}
	if held != "open 64" {
		t.Errorf("one sandbox: %q", held)
	}
	if got := r.node(r.network, `fetch("http://ygg-gateway:8443/v1/messages?beta=true", {method: "POST", body: "{}"}).then((a) => console.log(a.status), (e) => console.log(e.cause.code))`); got != "401" {
		t.Errorf("another sandbox, while the first holds its connections: %q", got)
	}
}

// The build loads the lists with the program that it has built: lists that the program would not take make no image.
func TestBadListsFailTheBuild(t *testing.T) {
	r := newRig(t)
	var lists map[string]any
	if err := json.Unmarshal(listsFile, &lists); err != nil {
		t.Fatal(err)
	}
	lists["paths"].(map[string]any)["/v1/messages"].(map[string]any)["fields"].(map[string]any)["container"] = "stand-in"
	wayOut, err := json.Marshal(lists)
	if err != nil {
		t.Fatal(err)
	}
	for what, bad := range map[string]string{"no lists": "not lists", "a way out in them": string(wayOut)} {
		in := built()
		in.lists["claude-code.json"] = bad
		if tag, err := build(r.ctx, r.engine, in); err == nil {
			t.Errorf("%s: the build gives %s", what, tag)
			r.remove("rmi", tag)
		}
	}
}

// A removal right after the start, while the beats go on, leaves no gateway.
func TestRemoveRightAfterTheStart(t *testing.T) {
	r := newRig(t)
	address, image, _ := r.standIn()
	g, err := start(r.ctx, r.engine, image, Spec{Run: r.run, Network: r.network, Name: "ygg-gateway", Port: gatewayPort, Sessions: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.remove("rm", "-f", "-i", "-t", "0", g.Name) })
	go func() {
		_, _ = fmt.Fprintf(g.Stdin, "{\"endpoint\":{\"kind\":\"claude\",\"credential\":%q,\"strict\":false}}\n{\"addresses\":[%q]}\n", r.token, address)
		for {
			if _, err := io.WriteString(g.Stdin, "{\"beat\":true}\n"); err != nil {
				return
			}
			time.Sleep(time.Second)
		}
	}()
	if err := g.Remove(r.ctx); err != nil {
		t.Fatal(err)
	}
	ended := make(chan int, 1)
	go func() {
		_, _ = io.Copy(io.Discard, g.Stdout)
		ended <- g.Wait()
	}()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the gateway lives on after Remove")
	}
	if left := r.podman("ps", "-a", "-q", "--filter", "name="+g.Name); left != "" {
		t.Errorf("a container is left: %s", left)
	}
}

// ownLists let OpenCode send one plain message to an own endpoint. The recorded ones are not needed here: what passes is
// the program's to test.
const ownLists = `{"version":"1","program":"opencode","endpoint":"own","parts":{"provider":"1","stand-in":"1"},"signed_reasoning":false,
"roles":{"user":"both"},"headers":{},"fields":{"model":"both","messages":"both","messages[].role":"both","messages[].content":"both"},
"types":{},"free":{}}`

// A server that listens on 127.0.0.1 of this machine alone is reached by a session through the gateway and its socket,
// and by nothing else that the session has (change model-endpoints, R21).
func TestAGatewayWithASocket(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.run(r.ctx, "image", "exists", r.work); err != nil {
		t.Skipf("the factory's work image %s is not there; build it with `ygg sandbox build`", r.work)
	}
	server, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	var asked atomic.Int32
	go func() {
		_ = http.Serve(server, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			asked.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"made up at %s"},"finish_reason":"stop"}]}`, req.URL.Path)
		}))
	}()
	// What Odin's relay does, in short.
	path := socketIn(t, r.run)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	socket, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := socket.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				s, err := net.Dial("tcp4", server.Addr().String())
				if err != nil {
					return
				}
				defer s.Close()
				go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
				_, _ = io.Copy(c, s)
			}()
		}
	}()

	in := built()
	in.lists["opencode-own.json"] = ownLists
	g := r.feed(r.imageOf(in), Spec{Sessions: 1, Socket: path}, map[string]any{"endpoint": map[string]any{
		"kind": "own", "credential": nil, "strict": true, "socket": map[string]any{"path": "/v1"}}})
	placeholder := "made-up-placeholder-" + random(16)
	g.say(map[string]any{"begin": map[string]any{"placeholder": placeholder, "name": "s1", "program": "opencode", "models": []string{"made-up-model"}}})
	g.await(`{"begun":{"name":"s1"`)

	answer := r.node(r.network, `fetch("http://ygg-gateway:8443/v1/chat/completions", {method: "POST", headers: {authorization: "Bearer `+placeholder+`",
	  "content-type": "application/json"}, body: JSON.stringify({model: "made-up-model", messages: [{role: "user", content: "hello"}]})})
	  .then(async (a) => console.log(a.status, await a.text()))`)
	if !strings.HasPrefix(answer, "200 ") || !strings.Contains(answer, "made up at /v1/chat/completions") || asked.Load() != 1 {
		t.Errorf("a session gets %s, and the server had %d requests", answer, asked.Load())
	}

	var c []struct {
		Mounts []struct {
			Type, Source, Destination string
			RW                        bool
		}
		HostConfig      struct{ ReadonlyRootfs bool }
		EffectiveCaps   []string
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress, Gateway string }
		}
	}
	inspect := r.podman("inspect", g.Name)
	if err := json.Unmarshal([]byte(inspect), &c); err != nil || len(c) != 1 {
		t.Fatalf("podman inspect: %v", err)
	}
	if m := c[0].Mounts; len(m) != 1 || m[0].Type != "bind" || m[0].Source != path || m[0].Destination != socketFile || m[0].RW {
		t.Errorf("the mounts are %+v, want the socket alone, read-only", m)
	}
	networks := c[0].NetworkSettings.Networks
	if len(networks) != 1 || networks[r.network].IPAddress == "" || !c[0].HostConfig.ReadonlyRootfs || len(c[0].EffectiveCaps) != 0 {
		t.Errorf("the container is not as R21 says: %s", inspect)
	}

	// A session's container has no socket, and no address leads it to the server.
	_, port, _ := net.SplitHostPort(server.Addr().String())
	reached := r.node(r.network, `const net = require("net"), fs = require("fs"), dns = require("dns").promises;
	  const via = (o) => new Promise((done) => { const s = net.connect(o); const end = (w) => { s.destroy(); done(w); };
	    s.setTimeout(3000, () => end(false)); s.on("error", () => end(false)); s.on("close", () => end(false));
	    s.on("data", () => end(true)); s.on("connect", () => s.write("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); });
	  (async () => {
	    const gateway = (await dns.lookup("ygg-gateway")).address;
	    const hosts = ["127.0.0.1", gateway, "`+networks[r.network].Gateway+`", "169.254.1.2", "10.0.2.2", "host.containers.internal"].filter((h) => h);
	    const got = [fs.existsSync("`+socketFile+`"), await via({path: "`+socketFile+`"})];
	    for (const host of hosts) got.push(await via({host, port: `+port+`}));
	    if (!await via({host: gateway, port: 8443})) return console.log("the probe finds nothing, not even the gateway");
	    console.log(got.includes(true) ? "reached: " + got : "nothing of " + got.length); })()`)
	if !strings.HasPrefix(reached, "nothing of ") || asked.Load() != 1 {
		t.Errorf("a session's container by itself: %s, and the server had %d requests", reached, asked.Load())
	}
}
