//go:build sandbox

package sandbox

// The gateway's network on a real engine (change credential-gateway-claude-code, R15), with the same environment as
// TestSandboxDriverOnARealEngine. A stand-in gateway, on an internal network of the test's own, answers HTTP on the
// gateway's port and on one more. It is node's http module in the firewall image, so the test pulls nothing, and it
// holds no credential. The network and the stand-in are named for this run alone and removed at the end; the test
// touches nothing else on the engine. The provider's address is only connected to: no request is sent to it.
//
// Run: go test -tags sandbox -run TestSandboxReachesTheGatewayAlone -v -timeout 40m ./sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

func TestSandboxReachesTheGatewayAlone(t *testing.T) {
	const prefix, provider, listed, port, other = "gwit-", "api.anthropic.com", "proxy.golang.org", 8443, 8080
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	d, tree := itDriver(t, ctx)
	podman := func(args ...string) (string, error) {
		out, err := d.run(ctx, d.Podman, args...)
		return strings.TrimSpace(string(out)), err
	}
	b := make([]byte, 4)
	rand.Read(b)
	suffix := hex.EncodeToString(b)
	network, open, server := prefix+"net-"+suffix, prefix+"open-"+suffix, prefix+"gw-"+suffix

	// Cleanups run last in, first out: the stand-in goes before its network.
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
	stub := `const http = require("http");
for (const port of [` + strconv.Itoa(port) + `, ` + strconv.Itoa(other) + `]) http.createServer((q, r) => r.end("stand-in " + port + "\n")).listen(port, "0.0.0.0");`
	if _, err := podman("run", "-d", "--pull=never", "--name", server, "--cpus", "1", "--memory", "1g", "--network", network,
		"--entrypoint", "node", d.cfg.ImagesOf(gungnir.SandboxSpec{}).Firewall, "-e", stub); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := d.run(context.Background(), d.Podman, "rm", "-f", "-t", "0", server); err != nil {
			t.Errorf("removing the test's stand-in %s: %v", server, err)
		}
	})
	// Control: the stand-in answers on both ports, so a port the sandbox can't reach is closed by the firewall.
	for _, p := range []int{port, other} {
		probe := `require("http").get("http://127.0.0.1:` + strconv.Itoa(p) + `/", r => process.exit(r.statusCode == 200 ? 0 : 1)).on("error", () => process.exit(1))`
		for i := 0; ; i++ {
			if _, err := podman("exec", server, "node", "-e", probe); err == nil {
				break
			} else if i == 50 {
				t.Fatalf("control: the stand-in does not answer on %d: %v", p, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	addr, err := podman("inspect", "--format", "{{(index .NetworkSettings.Networks \""+network+"\").IPAddress}}", server)
	if err != nil || addr == "" {
		t.Fatalf("the stand-in's address on %s: %q, %v", network, addr, err)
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
	spec.Gateway = &gungnir.Gateway{Network: open, Name: server, Port: port}
	if env, err := d.Up(ctx, spec); err == nil || !strings.Contains(err.Error(), "not internal") {
		d.Down(context.Background(), env)
		t.Fatalf("Up() on a network that is not internal = %v; want a refusal", err)
	}
	if ids, _ := podman("ps", "-a", "-q", "--filter", "label="+LabelRun+"="+spec.Run); ids != "" {
		t.Fatalf("a refused sandbox left containers: %s", ids)
	}

	spec.Gateway.Network = network
	env, err := d.Up(ctx, spec)
	if err != nil {
		t.Fatalf("Up() = %v", err)
	}
	t.Cleanup(func() { d.Down(context.Background(), env) })

	want := "stand-in " + strconv.Itoa(port)
	// With node, which every work image has; some have no curl.
	get := `require("http").get(process.argv[1], { timeout: 6000 }, r => r.pipe(process.stdout)).on("timeout", () => process.exit(1)).on("error", e => { console.error(e.message); process.exit(1) })`
	if code, out := inSandbox(t, ctx, d, env, "node", "-e", get, "http://"+server+":"+strconv.Itoa(port)+"/"); code != 0 || out != want {
		t.Errorf("the gateway's port by name: exit %d, %q; want %q", code, out, want)
	}
	reach := func(host string, p int) int {
		code, _ := inSandbox(t, ctx, d, env, "timeout", "6", "bash", "-c", "exec 3<>/dev/tcp/"+host+"/"+strconv.Itoa(p))
		return code
	}
	if code := reach(addr, port); code != 0 {
		t.Errorf("control: %s:%d by address: exit %d; the probe can't see a connection", addr, port, code)
	}
	for _, host := range []string{server, addr} {
		if reach(host, other) == 0 {
			t.Errorf("%s:%d is reachable from the work container; only the gateway's port is open", host, other)
		}
	}
	if code := reach(listed, 443); code != 0 {
		t.Errorf("control: the listed host %s:443: exit %d", listed, code)
	}
	for _, host := range []string{provider, providerAddr} {
		if reach(host, 443) == 0 {
			t.Errorf("%s:443 is reachable from the work container", host)
		}
	}

	if err := d.Down(ctx, env); err != nil {
		t.Fatalf("Down() = %v", err)
	}
	if _, err := podman("network", "exists", network); err != nil {
		t.Errorf("Down removed the gateway's network %s", network)
	}
	if state, err := podman("inspect", "--format", "{{.State.Running}}", server); err != nil || state != "true" {
		t.Errorf("the stand-in after Down: running %q, %v", state, err)
	}
	if ids, _ := podman("ps", "-a", "-q", "--filter", "label="+LabelRun+"="+spec.Run); ids != "" {
		t.Errorf("Down left containers: %s", ids)
	}
}
