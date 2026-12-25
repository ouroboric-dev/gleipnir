//go:build sandbox

package sandbox

// The sandbox's name server on a real engine (change credential-gateway-claude-code, R15), with the same environment
// as TestSandboxDriverOnARealEngine. The gateway, the model server and the service are node in images of the factory,
// so the test pulls nothing, and they hold no credential. The networks and the stand-ins are named for this run alone
// and removed at the end; the test touches nothing else on the engine. The firewall runs egress.sh with one default
// changed, the seconds between two refreshes, so that the test need not wait 300 s for one.
//
// Run: go test -tags sandbox -run TestTheListedNamesAnswerExactly -v -timeout 40m ./sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

// namesProbe is node in the work container: it sends one DNS query for each name and type of its arguments
// (NAME/TYPE) to the nameserver of resolv.conf, and prints a JSON object of the answers. An answer is its flags,
// status and counts, and the text of each address in it. It holds nothing of the question, so the answers to two
// names compare. Node's own resolver hides the status, so the query is made by hand.
const namesProbe = `const dgram = require("dgram"), fs = require("fs");
const server = /^nameserver\s+(\S+)/m.exec(fs.readFileSync("/etc/resolv.conf", "utf8"))[1];
const types = { A: 1, TXT: 16, AAAA: 28 }, status = { 0: "NOERROR", 2: "SERVFAIL", 3: "NXDOMAIN", 5: "REFUSED" };
const skip = (b, o) => { while (b[o] && b[o] < 192) o += b[o] + 1; return o + (b[o] ? 2 : 1); };
const ask = (name, type) => new Promise(done => {
  const s = dgram.createSocket("udp4"), timer = setTimeout(() => { s.close(); done("no answer"); }, 5000);
  s.on("message", b => {
    clearTimeout(timer); s.close();
    const addresses = []; let o = skip(b, 12) + 4;
    for (let i = b.readUInt16BE(6); i > 0; i--) {
      o = skip(b, o);
      const t = b.readUInt16BE(o), n = b.readUInt16BE(o + 8), d = b.subarray(o + 10, o + 10 + n);
      addresses.push(t == 1 ? d.join(".") : "type " + t); o += 10 + n;
    }
    done([status[b[3] & 15] || b[3] & 15, "flags " + b[2].toString(16) + (b[3] >> 4).toString(16),
      "counts " + [6, 8, 10].map(i => b.readUInt16BE(i)).join(" "), ...addresses.sort()].join(", "));
  });
  const labels = name.split(".").map(l => Buffer.concat([Buffer.from([l.length]), Buffer.from(l)]));
  s.send(Buffer.concat([Buffer.from([1, 2, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0]), ...labels, Buffer.from([0, 0, types[type], 0, 1])]), 53, server);
});
(async () => {
  const answers = {};
  for (const q of process.argv.slice(1)) answers[q] = await ask(...q.split("/"));
  console.log(JSON.stringify(answers));
})();`

func TestTheListedNamesAnswerExactly(t *testing.T) {
	const prefix, host, port = "nmit-", "proxy.golang.org", 8443
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	socket, tree, engineTree := itEnv(t)
	work, err := os.MkdirTemp(tree, "work-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(work) })
	d, err := New(socket, Config{Mounts: []PathMap{{Host: tree, Engine: engineTree}}, Images: FactoryImages(), UID: os.Getuid(), GID: os.Getgid()}, work)
	if err != nil {
		t.Fatal(err)
	}
	podman := func(args ...string) (string, error) {
		out, err := d.run(ctx, d.Podman, args...)
		return strings.TrimSpace(string(out)), err
	}
	for _, image := range []string{d.cfg.Images.Work, d.cfg.Images.Firewall, NodeImage} {
		if _, err := podman("image", "exists", image); err != nil {
			t.Skipf("the engine has no %s: build the factory's images first (ygg sandbox build)", image)
		}
	}
	const every, sooner = `REFRESH="${YGG_REFRESH:-300}"`, `REFRESH="${YGG_REFRESH:-10}"`
	script := EgressScript
	if strings.Count(script, every) != 1 {
		t.Fatalf("egress.sh does not hold %q once", every)
	}
	EgressScript = strings.Replace(script, every, sooner, 1)
	t.Cleanup(func() { EgressScript = script })
	b := make([]byte, 4)
	rand.Read(b)
	suffix := hex.EncodeToString(b)
	serve := `process.on("SIGTERM", () => process.exit(0)); require("http").createServer((q, r) => r.end("ok\n")).listen(` + strconv.Itoa(port) + `, "0.0.0.0")`

	// Cleanups run last in, first out: a stand-in goes before its network.
	remove := func(args ...string) {
		t.Cleanup(func() {
			if _, err := d.run(context.Background(), d.Podman, args...); err != nil {
				t.Errorf("podman %v: %v", args, err)
			}
		})
	}
	gateway, models := prefix+"gw-"+suffix, prefix+"models-"+suffix
	for _, name := range []string{gateway, models} {
		if _, err := podman("network", "create", "--internal", name+"-net"); err != nil {
			t.Fatal(err)
		}
		remove("network", "rm", name+"-net")
		if _, err := podman("create", "--pull=never", "--name", name, "--cpus", "1", "--memory", "1g", "--network", name+"-net",
			"--entrypoint", "node", d.cfg.Images.Firewall, "-e", serve); err != nil {
			t.Fatal(err)
		}
		remove("rm", "-f", "-t", "0", name)
	}
	if _, err := podman("start", models); err != nil {
		t.Fatal(err)
	}

	spec := itTree(t, tree)
	spec.Run = prefix + suffix
	spec.Egress = []string{host}
	spec.Gateway = &gungnir.Gateway{Network: gateway + "-net", Name: gateway, Port: port}
	spec.Models = &gungnir.ModelServer{Network: models + "-net", Name: models, Port: port}
	spec.Services = []gungnir.Service{{Name: "svc", Image: NodeImage, Ports: []int{port}, Command: []string{"node", "-e", serve}}}
	container := func(service string) string {
		id, _ := podman("ps", "-q", "--filter", "label="+LabelRun+"="+spec.Run, "--filter", "label=com.docker.compose.service="+service)
		return id
	}

	// The gateway starts only when the firewall already runs, so the firewall has to wait for its name.
	late := make(chan string, 1)
	go func() {
		for container("fw") == "" {
			if ctx.Err() != nil {
				late <- "the firewall never ran"
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		time.Sleep(3 * time.Second)
		if _, err := podman("start", gateway); err != nil {
			late <- err.Error()
			return
		}
		late <- ""
	}()
	env, err := d.Up(ctx, spec)
	if err != nil {
		t.Fatalf("Up() = %v", err)
	}
	t.Cleanup(func() { d.Down(context.Background(), env) })
	select {
	case msg := <-late:
		if msg != "" {
			t.Fatalf("starting the gateway late: %s", msg)
		}
	default:
		t.Error("the sandbox was ready before the gateway had started")
	}

	address := func(id, network string) string {
		t.Helper()
		out, err := podman("inspect", "--format", `{{(index .NetworkSettings.Networks "`+network+`").IPAddress}}`, id)
		if err != nil || out == "" {
			t.Fatalf("the address of %s on %s: %q, %v", id, network, out, err)
		}
		return out
	}
	svc := container("svc")
	svcNet, err := podman("inspect", "--format", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}}{{end}}", svc)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{gateway: address(gateway, gateway+"-net"), models: address(models, models+"-net"), "svc": address(svc, svcNet)}

	ask := func(queries ...string) map[string]string {
		t.Helper()
		code, out := inSandbox(t, ctx, d, env, append([]string{"node", "-e", namesProbe}, queries...)...)
		answers := map[string]string{}
		if err := json.Unmarshal([]byte(out), &answers); code != 0 || err != nil {
			t.Fatalf("the probe: exit %d, %v, %q", code, err, out)
		}
		return answers
	}
	connect := func(name string, p int) int {
		code, _ := inSandbox(t, ctx, d, env, "timeout", "6", "bash", "-c", "exec 3<>/dev/tcp/"+name+"/"+strconv.Itoa(p))
		return code
	}

	// What dnsmasq (nobody) sends to a resolver is counted, by a rule that decides nothing.
	fw := container("fw")
	rule := []string{"OUTPUT", "-p", "udp", "--dport", "53", "-m", "owner", "--uid-owner", "65534"}
	if _, err := podman(append([]string{"exec", fw, "iptables", "-I", rule[0], "1"}, rule[1:]...)...); err != nil {
		t.Fatal(err)
	}
	sent := func() int {
		t.Helper()
		out, err := podman("exec", fw, "iptables", "-v", "-S", "OUTPUT")
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(out, "\n") {
			_, counts, found := strings.Cut(line, " -c ")
			if found && strings.Contains(line, "--uid-owner 65534") && !strings.Contains(line, " -j ") {
				n, err := strconv.Atoi(strings.Fields(counts)[0])
				if err != nil {
					t.Fatalf("the count in %q: %v", line, err)
				}
				return n
			}
		}
		t.Fatalf("the counting rule is not there:\n%s", out)
		return 0
	}

	types := []string{"A", "AAAA", "TXT"}
	unlisted := "unlisted-" + suffix + ".example"
	want := ask(unlisted+"/A", unlisted+"/AAAA", unlisted+"/TXT")
	t.Logf("a name on no list: %v", want)
	exact := func(when string) {
		t.Helper()
		for name, addr := range listed {
			before := sent()
			got := ask(name+"/A", name+"/AAAA")
			t.Logf("%s, %s: %v", when, name, got)
			if a := got[name+"/A"]; !strings.HasPrefix(a, "NOERROR") || !strings.HasSuffix(a, ", "+addr) {
				t.Errorf("%s, %s: %q; want its address %s", when, name, a, addr)
			}
			// The networks have no IPv6. "No such address" is an answer, and a client goes on with the other one.
			if a := got[name+"/AAAA"]; !strings.HasPrefix(a, "NOERROR") {
				t.Errorf("%s, %s for AAAA: %q; want NOERROR", when, name, a)
			}
			if sent() == before {
				t.Errorf("control: the count of dnsmasq's queries did not see those for %s", name)
			}
			if code := connect(name, port); code != 0 {
				t.Errorf("%s, %s:%d: exit %d; want a connection", when, name, port, code)
			}
		}
	}
	refused := func(name string) {
		t.Helper()
		before := sent()
		for _, kind := range types {
			q := name + "/" + kind
			if got := ask(q)[q]; got != want[unlisted+"/"+kind] {
				t.Errorf("%s: %q; want the answer of a name on no list, %q", q, got, want[unlisted+"/"+kind])
			}
		}
		if n := sent() - before; n != 0 {
			t.Errorf("%s: dnsmasq sent %d queries on; want none", name, n)
		}
	}

	exact("at the start")
	for name := range listed {
		for _, below := range []string{"below." + name, "a.b." + name, "BELOW." + strings.ToUpper(name)} {
			refused(below)
		}
	}
	// A host of the sandbox's list has the answers of the firewall's own file, and so has no name below it.
	if got := ask(host + "/A")[host+"/A"]; !strings.HasPrefix(got, "NOERROR") {
		t.Errorf("the listed host %s: %q; want its addresses", host, got)
	}
	if code := connect(host, 443); code != 0 {
		t.Errorf("the listed host %s:443: exit %d", host, code)
	}
	refused("below." + host)

	// The service gets another address. After the firewall's next refresh the name leads there.
	if _, err := podman("network", "disconnect", svcNet, svc); err != nil {
		t.Fatal(err)
	}
	if _, err := podman("network", "connect", "--alias", "svc", svcNet, svc); err != nil {
		t.Fatal(err)
	}
	moved := address(svc, svcNet)
	if moved == listed["svc"] {
		t.Fatalf("control: the service still has the address %s", moved)
	}
	old := listed["svc"]
	listed["svc"] = moved
	opens := func(rules, addr string) bool { return strings.Contains(rules, "-d "+addr+"/32 ") }
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		rules, err := podman("exec", fw, "iptables", "-S")
		if err != nil {
			t.Fatal(err)
		}
		if opens(rules, moved) && !opens(rules, old) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no refresh opened the service's new address %s in place of %s:\n%s", moved, old, rules)
		}
	}
	exact("after a refresh")
	refused("below.svc")
}
