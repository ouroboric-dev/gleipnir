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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

// namesProbe is node in the work container: it sends one DNS query for each name and type of its arguments
// (NAME/TYPE, and /CH for that class, /edns for an EDNS option of its own or /tcp) to the nameserver of resolv.conf,
// and prints a JSON object of the answers. An answer is its flags,
// status and counts, and the text of each address in it. It holds nothing of the question, so the answers to two
// names compare. Node's own resolver hides the status, so the query is made by hand.
const namesProbe = `const dgram = require("dgram"), net = require("net"), fs = require("fs");
const server = /^nameserver\s+(\S+)/m.exec(fs.readFileSync("/etc/resolv.conf", "utf8"))[1];
const types = { A: 1, SOA: 6, TXT: 16, AAAA: 28, SRV: 33, HTTPS: 65, ANY: 255, TYPE65280: 65280 }, status = { 0: "NOERROR", 2: "SERVFAIL", 3: "NXDOMAIN", 5: "REFUSED" };
const skip = (b, o) => { while (b[o] && b[o] < 192) o += b[o] + 1; return o + (b[o] ? 2 : 1); };
const ask = (name, type, how) => new Promise(done => {
  const timer = setTimeout(() => done("no answer"), 5000);
  const read = b => {
    clearTimeout(timer);
    const addresses = []; let o = skip(b, 12) + 4;
    for (let i = b.readUInt16BE(6); i > 0; i--) {
      o = skip(b, o);
      const t = b.readUInt16BE(o), n = b.readUInt16BE(o + 8), d = b.subarray(o + 10, o + 10 + n);
      addresses.push(t == 1 ? d.join(".") : "type " + t); o += 10 + n;
    }
    done([status[b[3] & 15] || b[3] & 15, "flags " + b[2].toString(16) + (b[3] >> 4).toString(16),
      "counts " + [6, 8, 10].map(i => b.readUInt16BE(i)).join(" "), ...addresses.sort()].join(", "));
  };
  const labels = name.split(".").map(l => Buffer.concat([Buffer.from([l.length]), Buffer.from(l)]));
  const option = how == "edns" ? [Buffer.from([0, 0, 41, 16, 0, 0, 0, 0, 0, 0, 8, 0xfd, 0xe9, 0, 4]), Buffer.from("made")] : [];
  const query = Buffer.concat([Buffer.from([1, 2, 1, 0, 0, 1, 0, 0, 0, 0, 0, option.length ? 1 : 0]), ...labels,
    Buffer.from([0, types[type] >> 8, types[type] & 255, 0, how == "CH" ? 3 : 1]), ...option]);
  if (how == "tcp") {
    let all = Buffer.alloc(0);
    const s = net.connect(53, server, () => s.write(Buffer.concat([Buffer.from([query.length >> 8, query.length & 255]), query])));
    s.on("data", b => { all = Buffer.concat([all, b]); if (all.length > 1 && all.length >= 2 + all.readUInt16BE(0)) { s.destroy(); read(all.subarray(2)); } });
    s.on("error", e => { clearTimeout(timer); done(e.code); });
  } else {
    const s = dgram.createSocket("udp4");
    s.on("message", b => { s.close(); read(b); });
    s.send(query, 53, server);
  }
});
(async () => {
  const answers = {};
  for (const q of process.argv.slice(1)) answers[q] = await ask(...q.split("/"));
  console.log(JSON.stringify(answers));
  process.exit();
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
	// A second container of the model server's name, so that the name has two addresses.
	second := models + "-second"
	if _, err := podman("run", "-d", "--pull=never", "--name", second, "--cpus", "1", "--memory", "1g", "--network", models+"-net:alias="+models,
		"--entrypoint", "node", d.cfg.Images.Firewall, "-e", serve); err != nil {
		t.Fatal(err)
	}
	remove("rm", "-f", "-t", "0", second)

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
	if _, err := podman("start", models); err != nil {
		t.Fatal(err)
	}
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
	listed := map[string][]string{gateway: {address(gateway, gateway+"-net")}, "svc": {address(svc, svcNet)},
		models: {address(models, models+"-net"), address(second, models+"-net")}}
	slices.Sort(listed[models])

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

	// The DNS that leaves the firewall's container is counted after every other rule: root's, which is the script's own
	// look-ups, and anyone else's, which is the work container's and dnsmasq's.
	fw := container("fw")
	owners := map[string][]string{"root": {"--uid-owner", "0"}, "others": {"!", "--uid-owner", "0"}}
	for _, owner := range owners {
		for _, proto := range []string{"udp", "tcp"} {
			if _, err := podman(append([]string{"exec", fw, "iptables", "-t", "mangle", "-A", "POSTROUTING", "-p", proto, "--dport", "53", "-m", "owner"}, owner...)...); err != nil {
				t.Fatal(err)
			}
		}
	}
	// packets sums the counts of the rules of a chain that hold the words, and wants two rules, for udp and for tcp.
	packets := func(table, chain, words string) int {
		t.Helper()
		out, err := podman("exec", fw, "iptables", "-t", table, "-v", "-S", chain)
		if err != nil {
			t.Fatal(err)
		}
		rules, total := 0, 0
		for _, line := range strings.Split(out, "\n") {
			_, counts, found := strings.Cut(line, " -c ")
			if !found || !strings.Contains(line, "--dport 53 ") || !strings.Contains(line, words) {
				continue
			}
			n, err := strconv.Atoi(strings.Fields(counts)[0])
			if err != nil {
				t.Fatalf("the count in %q: %v", line, err)
			}
			rules, total = rules+1, total+n
		}
		if rules != 2 {
			t.Fatalf("%d rules of %s with %q, want 2:\n%s", rules, chain, words, out)
		}
		return total
	}
	sent := func() int { t.Helper(); return packets("mangle", "POSTROUTING", "owner ! --uid-owner 0") }
	byRoot := packets("mangle", "POSTROUTING", "owner --uid-owner 0")
	if _, err := podman("exec", fw, "getent", "ahostsv4", "svc"); err != nil || packets("mangle", "POSTROUTING", "owner --uid-owner 0") == byRoot {
		t.Fatalf("control: the count does not see a query that leaves: %v", err)
	}
	kinds := []string{"A", "AAAA", "TXT", "SOA", "SRV", "HTTPS", "ANY", "TYPE65280", "TXT/CH", "A/edns", "TXT/edns", "A/tcp", "TXT/tcp"}
	queriesFor := func(name string) (queries []string) {
		for _, kind := range kinds {
			queries = append(queries, name+"/"+kind)
		}
		return queries
	}
	unlisted := "unlisted-" + suffix + ".example"
	want := ask(queriesFor(unlisted)...)
	t.Logf("a name on no list: %v", want)
	exact := func(when string) {
		t.Helper()
		for name, addrs := range listed {
			before := sent()
			got := ask(queriesFor(name)...)
			t.Logf("%s, %s: %v", when, name, got)
			for kind, extra := range map[string]string{"A": " 0 0, ", "A/edns": " 0 1, ", "A/tcp": " 0 0, "} { // 1: the option's record
				if a := got[name+"/"+kind]; !strings.HasPrefix(a, "NOERROR") || !strings.HasSuffix(a, strconv.Itoa(len(addrs))+extra+strings.Join(addrs, ", ")) {
					t.Errorf("%s, %s/%s: %q; want its addresses %v", when, name, kind, a, addrs)
				}
			}
			// "No such address" is an answer, and a client goes on with the other one.
			for _, kind := range []string{"AAAA", "TXT", "HTTPS"} {
				if a := got[name+"/"+kind]; !strings.HasPrefix(a, "NOERROR") || !strings.HasSuffix(a, "counts 0 0 0") {
					t.Errorf("%s, %s/%s: %q; want NOERROR and nothing in it", when, name, kind, a)
				}
			}
			if n := sent() - before; n != 0 {
				t.Errorf("%s, %s: %d packets of its queries were sent on; want none", when, name, n)
			}
			for _, host := range append([]string{name}, addrs...) {
				if code := connect(host, port); code != 0 {
					t.Errorf("%s, %s:%d: exit %d; want a connection", when, host, port, code)
				}
			}
		}
	}
	refused := func(name string) {
		t.Helper()
		before := sent()
		got := ask(queriesFor(name)...)
		for _, kind := range kinds {
			if a := got[name+"/"+kind]; a != want[unlisted+"/"+kind] {
				t.Errorf("%s/%s: %q; want the answer of a name on no list, %q", name, kind, a, want[unlisted+"/"+kind])
			}
		}
		if n := sent() - before; n != 0 {
			t.Errorf("%s: %d packets of its queries were sent on; want none", name, n)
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

	// A query from the port of a look-up that root has just made belongs to the same flow for the kernel. It does not
	// leave either. Here root asks from ports that the test chose, as a look-up of the script does from any.
	const joined = `const dgram = require("dgram"), server = /^nameserver\s+(\S+)/m.exec(require("fs").readFileSync("/etc/resolv.conf", "utf8"))[1];
const query = Buffer.concat([Buffer.from([1, 2, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 3]), Buffer.from("svc"), Buffer.from([0, 0, 1, 0, 1])]);
let answers = 0;
for (let port = 40000; port < 40040; port++) {
  const s = dgram.createSocket("udp4").on("message", () => answers++).on("error", () => {});
  s.bind(port, () => s.send(query, 53, server));
}
setTimeout(() => { console.log(answers); process.exit(); }, 1500);`
	if out, err := podman("exec", fw, "node", "-e", joined); err != nil || out == "0" {
		t.Fatalf("control: root's own queries have no answer: %q, %v", out, err)
	}
	before := sent()
	code, out := inSandbox(t, ctx, d, env, "node", "-e", joined)
	if n := sent() - before; code != 0 || n != 0 {
		t.Errorf("from the ports of root's look-ups: exit %d, %d packets left, %s answers; want none", code, n, out)
	} else if packets("filter", "OUTPUT", " -j DROP") == 0 {
		t.Error("control: no query came to the rule that drops it")
	}

	// The service gets another address. The firewall's next refresh opens it, and then the name leads there. While the
	// service is away, its name keeps its address, and no query goes looking for it.
	if _, err := podman("network", "disconnect", svcNet, svc); err != nil {
		t.Fatal(err)
	}
	before = sent()
	if a := ask("svc/A")["svc/A"]; !strings.HasSuffix(a, ", "+listed["svc"][0]) {
		t.Errorf("the service is away: %q; want its address %s", a, listed["svc"][0])
	}
	if n := sent() - before; n != 0 {
		t.Errorf("the service is away: %d packets of the queries for it were sent on; want none", n)
	}
	if _, err := podman("network", "connect", "--alias", "svc", svcNet, svc); err != nil {
		t.Fatal(err)
	}
	moved := address(svc, svcNet)
	old := listed["svc"][0]
	if moved == old {
		t.Fatalf("control: the service still has the address %s", moved)
	}
	listed["svc"] = []string{moved}
	opens := func(rules, addr string) bool { return strings.Contains(rules, "-d "+addr+"/32 ") }
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		// The name is asked first, then the rules are read: what it leads to is open by then.
		leads := strings.HasSuffix(ask("svc/A")["svc/A"], ", "+moved)
		rules, err := podman("exec", fw, "iptables", "-S")
		if err != nil {
			t.Fatal(err)
		}
		if leads && !opens(rules, moved) {
			t.Fatalf("the name leads to %s, which the rules do not open:\n%s", moved, rules)
		}
		if leads && !opens(rules, old) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no refresh opened the service's new address %s in place of %s:\n%s", moved, old, rules)
		}
	}
	exact("after a refresh")
	refused("below.svc")
}
