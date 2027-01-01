//go:build sandbox

package sandbox

// The gateways' network on a real engine (changes credential-gateway-claude-code, R15, and model-endpoints, R26), with
// the same environment as TestSandboxDriverOnARealEngine. Three stand-ins, on an internal network of the test's own,
// answer HTTP on each port of the test: two are the gateways of the sandbox, and the third is on no list. They are
// node's http module in the firewall image, so the test pulls and builds nothing, and they hold no credential. The
// network and the stand-ins are named for this run alone and removed at the end; the test touches nothing else on the
// engine. The provider's address is only connected to: no request is sent to it.
//
// Run: go test -tags sandbox -run TestASessionReachesItsGatewaysAlone -v -timeout 40m ./sandbox

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

// itFactoryDriver returns a driver on the real engine with the factory's own images, and skips the test when the engine
// lacks one. YGG_SANDBOX_IMAGE names another work image, such as an older one: these tests need its node and bash alone.
func itFactoryDriver(t *testing.T, ctx context.Context) (*Driver, string) {
	t.Helper()
	socket, tree, engineTree := itEnv(t)
	work, err := os.MkdirTemp(tree, "work-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(work) })
	images := FactoryImages()
	images.Work = cmp.Or(os.Getenv("YGG_SANDBOX_IMAGE"), images.Work)
	d, err := New(socket, Config{Mounts: []PathMap{{Host: tree, Engine: engineTree}}, Images: images, UID: os.Getuid(), GID: os.Getgid()}, work)
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{images.Work, images.Firewall, NodeImage} {
		if _, err := d.run(ctx, d.Podman, "image", "exists", image); err != nil {
			t.Skipf("the engine has no %s: build the factory's images first (ygg sandbox build)", image)
		}
	}
	return d, tree
}

func TestASessionReachesItsGatewaysAlone(t *testing.T) {
	const prefix, provider, listed, svcPort = "gwit-", "api.anthropic.com", "proxy.golang.org", 7000
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	d, tree := itFactoryDriver(t, ctx)
	podman := func(args ...string) (string, error) {
		out, err := d.run(ctx, d.Podman, args...)
		return strings.TrimSpace(string(out)), err
	}
	b := make([]byte, 4)
	rand.Read(b)
	suffix := hex.EncodeToString(b)
	network, open := prefix+"net-"+suffix, prefix+"open-"+suffix
	first, second, unlisted := prefix+"gw-"+suffix, prefix+"gw2-"+suffix, prefix+"other-"+suffix
	ports := []int{8443, 8444, 8080}
	opened := map[string]int{first: 8443, second: 8444}

	// Cleanups run last in, first out: the stand-ins go before their network.
	for _, args := range [][]string{{"network", "create", "--internal", network}, {"network", "create", open}} {
		if _, err := podman(args...); err != nil {
			t.Fatal(err)
		}
		name := args[len(args)-1]
		t.Cleanup(func() {
			if _, err := d.run(context.Background(), d.Podman, "network", "rm", name); err != nil {
				t.Errorf("removing the test's network %s: %v", name, err)
			}
		})
	}
	const stub = `for (const port of process.argv.slice(1)) require("http").createServer((q, r) => r.end(require("os").hostname() + " " + port)).listen(port, "0.0.0.0")`
	addrs := map[string]string{}
	for _, name := range []string{first, second, unlisted} {
		args := []string{"run", "-d", "--pull=never", "--name", name, "--hostname", name, "--cpus", "1", "--memory", "1g", "--network", network,
			"--entrypoint", "node", d.cfg.Images.Firewall, "-e", stub}
		for _, p := range ports {
			args = append(args, strconv.Itoa(p))
		}
		if _, err := podman(args...); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := d.run(context.Background(), d.Podman, "rm", "-f", "-t", "0", name); err != nil {
				t.Errorf("removing the test's stand-in %s: %v", name, err)
			}
		})
		// Control: the stand-in answers on each port, so a port the sandbox can't reach is closed by the firewall.
		for _, p := range ports {
			probe := `require("http").get("http://127.0.0.1:` + strconv.Itoa(p) + `/", r => process.exit(r.statusCode == 200 ? 0 : 1)).on("error", () => process.exit(1))`
			for i := 0; ; i++ {
				if _, err := podman("exec", name, "node", "-e", probe); err == nil {
					break
				} else if i == 50 {
					t.Fatalf("control: %s does not answer on %d: %v", name, p, err)
				}
				time.Sleep(200 * time.Millisecond)
			}
		}
		addr, err := podman("inspect", "--format", "{{(index .NetworkSettings.Networks \""+network+"\").IPAddress}}", name)
		if err != nil || addr == "" {
			t.Fatalf("the address of %s on %s: %q, %v", name, network, addr, err)
		}
		addrs[name] = addr
	}
	// Control: the provider's address takes a connection from the host.
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", provider)
	if err != nil || len(ips) == 0 {
		t.Fatalf("control: %s does not resolve on the host: %v", provider, err)
	}
	providerAddr := ips[0].String()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(providerAddr, "443"), 6*time.Second)
	if err != nil {
		t.Fatalf("control: the host can't connect to %s:443: %v", providerAddr, err)
	}
	conn.Close()

	spec := itTree(t, tree)
	spec.Run = prefix + suffix
	spec.Egress = []string{listed} // a session behind a gateway has no provider among its hosts
	on := func(network string) []gungnir.Gateway {
		return []gungnir.Gateway{{Network: network, Name: first, Port: opened[first]}, {Network: network, Name: second, Port: opened[second]}}
	}
	left := func(run string) string {
		ids, _ := podman("ps", "-a", "-q", "--filter", "label="+LabelRun+"="+run)
		return ids
	}
	spec.Gateways = on(open)
	if env, err := d.Up(ctx, spec); err == nil || !strings.Contains(err.Error(), "not internal") {
		d.Down(context.Background(), env)
		t.Fatalf("Up() on a network that is not internal = %v; want a refusal", err)
	}
	if ids := left(spec.Run); ids != "" {
		t.Fatalf("a refused sandbox left containers: %s", ids)
	}

	spec.Gateways = on(network)
	env, err := d.Up(ctx, spec)
	if err != nil {
		t.Fatalf("Up() = %v", err)
	}
	t.Cleanup(func() { d.Down(context.Background(), env) })
	// With node, which every work image has; some have no curl.
	const get = `require("http").get(process.argv[1], { timeout: 6000 }, r => r.pipe(process.stdout)).on("timeout", () => process.exit(1)).on("error", e => { console.error(e.message); process.exit(1) })`
	reach := func(host string, p int) bool {
		code, _ := inSandbox(t, ctx, d, env, "timeout", "4", "bash", "-c", "exec 3<>/dev/tcp/"+host+"/"+strconv.Itoa(p))
		return code == 0
	}
	for name, port := range opened {
		want := name + " " + strconv.Itoa(port)
		if code, out := inSandbox(t, ctx, d, env, "node", "-e", get, "http://"+name+":"+strconv.Itoa(port)+"/"); code != 0 || out != want {
			t.Errorf("%s by its name: exit %d, %q; want %q", name, code, out, want)
		}
	}
	for name, addr := range addrs {
		for _, host := range []string{name, addr} {
			for _, p := range ports {
				if got, want := reach(host, p), opened[name] == p; got != want {
					t.Errorf("%s (%s) on port %d: reachable %v, want %v", host, name, p, got, want)
				}
			}
		}
	}
	if code, out := inSandbox(t, ctx, d, env, "getent", "ahostsv4", unlisted); code == 0 {
		t.Errorf("the name of a container on no list resolves in the work container: %s", out)
	}
	if !reach(listed, 443) {
		t.Errorf("control: the listed host %s:443 is closed", listed)
	}
	for _, host := range []string{provider, providerAddr, "example.com", "1.1.1.1"} {
		if reach(host, 443) {
			t.Errorf("%s:443 is reachable from the work container", host)
		}
	}

	// Nothing on the gateways' network reaches into the sandbox, not even a gateway. The listener ends by itself and
	// says how many connections it had: one, of the control in the sandbox itself.
	fw, err := podman("ps", "-q", "--filter", "label="+LabelRun+"="+spec.Run, "--filter", "label=com.docker.compose.service=fw")
	if err != nil {
		t.Fatal(err)
	}
	fwAddr, err := podman("inspect", "--format", "{{(index .NetworkSettings.Networks \""+network+"\").IPAddress}}", fw)
	if err != nil || fwAddr == "" {
		t.Fatalf("the firewall's address on %s: %q, %v", network, fwAddr, err)
	}
	const listen = `const net = require("net"); let n = 0;
net.createServer(s => { n++; s.destroy(); }).listen(9000, "0.0.0.0", () => net.connect(9000, "127.0.0.1").on("error", () => {}).resume());
setTimeout(() => { console.log(n); process.exit(); }, 15000);`
	const dial = `const s = require("net").connect(9000, process.argv[1], () => { console.log("connected"); process.exit(); });
s.on("error", e => { console.log(e.code); process.exit(); }); setTimeout(() => { console.log("no answer"); process.exit(); }, 3000);`
	heard := make(chan string, 1)
	go func() {
		_, out := inSandbox(t, ctx, d, env, "node", "-e", listen)
		heard <- out
	}()
	time.Sleep(3 * time.Second)
	for _, name := range []string{first, unlisted} {
		if out, err := podman("exec", name, "node", "-e", dial, fwAddr); err != nil || out == "connected" {
			t.Errorf("%s connects to a port of the work container: %q, %v", name, out, err)
		}
	}
	if out := <-heard; out != "1" {
		t.Errorf("the listener in the work container had %q connections, want 1, its own", out)
	}
	refreshResolves(t, ctx, d, env, spec)

	if err := d.Down(ctx, env); err != nil {
		t.Fatalf("Down() = %v", err)
	}
	if _, err := podman("network", "exists", network); err != nil {
		t.Errorf("Down removed the gateways' network %s", network)
	}
	for name := range opened {
		if state, err := podman("inspect", "--format", "{{.State.Running}}", name); err != nil || state != "true" {
			t.Errorf("%s after Down: running %q, %v", name, state, err)
		}
	}
	if ids := left(spec.Run); ids != "" {
		t.Errorf("Down left containers: %s", ids)
	}

	// A realm's service beside the gateways: the firewall is on the default, services and gateways' networks.
	both := itTree(t, tree)
	both.Run = "gwis-" + suffix
	both.Egress, both.Gateways = spec.Egress, spec.Gateways
	both.Services = []gungnir.Service{{Name: "svc", Image: NodeImage, Ports: []int{svcPort},
		Command: []string{"node", "-e", `process.on("SIGTERM", () => process.exit(0)); require("http").createServer((q, r) => r.end("svc")).listen(` + strconv.Itoa(svcPort) + `)`}}}
	env, err = d.Up(ctx, both)
	if err != nil {
		t.Fatalf("Up() with a service and the gateways = %v", err)
	}
	t.Cleanup(func() { d.Down(context.Background(), env) })
	for name, port := range map[string]int{first: opened[first], second: opened[second], "svc": svcPort} {
		for _, p := range []int{port, 8080} {
			if got, want := reach(name, p), p == port; got != want {
				t.Errorf("beside a service, %s on port %d: reachable %v, want %v", name, p, got, want)
			}
		}
	}
	refreshResolves(t, ctx, d, env, both)
	// Down removes a sandbox with a running service (backlog B-206).
	if err := d.Down(ctx, env); err != nil {
		t.Errorf("Down() with a service = %v", err)
	}
	if ids := left(both.Run); ids != "" {
		t.Errorf("Down left containers: %s", ids)
	}
	if _, err := podman("pod", "exists", "pod_"+env.Project); err == nil {
		t.Errorf("Down left the pod pod_%s", env.Project)
	}
}
