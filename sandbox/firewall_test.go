package sandbox

import (
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// stubs puts fake iptables, ip6tables and getent first on PATH: iptables and ip6tables log their
// arguments, and getent answers from a fixed table.
func stubs(t *testing.T) (bin, log string) {
	t.Helper()
	bin, log = t.TempDir(), filepath.Join(t.TempDir(), "calls.log")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("iptables", `echo "iptables $*" >> "$STUB_LOG"`+"\n")
	write("ip6tables", `echo "ip6tables $*" >> "$STUB_LOG"`+"\n")
	write("getent", `case "${2%.dns.podman.}" in
  api.anthropic.com) echo "160.79.104.10 STREAM api.anthropic.com" ;;
  proxy.golang.org) echo "142.250.1.1 STREAM"; echo "142.250.1.2 STREAM" ;;
  postgres) echo "10.89.5.5 STREAM postgres" ;;
  seaweedfs) echo "10.89.5.6 STREAM seaweedfs" ;;
  lmit-server) echo "10.89.7.2 STREAM lmit-server" ;;
  pair) echo "10.89.5.8 STREAM pair"; echo "10.89.5.9 STREAM pair" ;;
  late) n="$(cat "$STUB_LATE" 2>/dev/null || echo 0)"; echo $((n+1)) > "$STUB_LATE"; [ "$n" -ge 2 ] && echo "10.89.5.7 STREAM late" ;;
  outside) echo "203.0.113.9 STREAM outside" ;;
  mixed) echo "203.0.113.9 STREAM mixed"; echo "10.89.5.4 STREAM mixed"; echo "10.89.0.77 STREAM" ;;
  strays) n="$(cat "$STUB_LATE" 2>/dev/null || echo 0)"; echo $((n+1)) > "$STUB_LATE"; [ "$n" -gt 0 ] && echo "203.0.113.9 STREAM" || echo "10.89.5.2 STREAM" ;;
  searched) [ "$2" = searched.dns.podman. ] || echo "10.89.5.1 STREAM searched.example.com" ;;
  gone) [ -e "$STUB_LATE" ] || echo "10.89.5.3 STREAM gone"; : > "$STUB_LATE" ;;
  rotating.example.com) n="$(cat "$STUB_ROTATE" 2>/dev/null || echo 0)"; echo $((n+1)) > "$STUB_ROTATE"; echo "10.0.0.$((n+1)) STREAM rotating.example.com" ;;
esac
`)
	// dnsmasq logs how it was called and the configuration it was given, writes its pid file as the real one
	// does once it listens, and stays up a moment, or fails to start when STUB_DNSMASQ_FAIL is set.
	write("dnsmasq", `echo "dnsmasq $*" >> "$STUB_LOG"
[ -z "$STUB_DNSMASQ_FAIL" ] || exit 1
conf=""; for a in "$@"; do case "$a" in --conf-file=*) conf="${a#--conf-file=}" ;; esac; done
sed 's/^/conf: /' "$conf" >> "$STUB_LOG"
echo "$$" > "$(sed -n 's/^pid-file=//p' "$conf")"
exec /bin/sleep 2
`)
	// mv is how the script puts new answers in place: it is logged among the rules, so a test sees the order.
	mv, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	write("mv", `echo "mv $*" >> "$STUB_LOG"`+"\nexec "+mv+` "$@"`+"\n")
	// sleep lets a second pass at once, but for dnsmasq's start: once the script has written dnsmasq's
	// configuration, it waits until dnsmasq writes its pid file, for about 10 s at most (the script's 10 tries of a
	// second each). Then a loaded machine, where the dnsmasq above is slow to get there, does not use the tries up.
	write("sleep", `[ -e "$YGG_FW_STATE/dnsmasq.conf" ] && [ -z "$STUB_DNSMASQ_FAIL" ] || exit 0
i=0
while [ ! -s "$YGG_FW_STATE/dnsmasq.pid" ] && [ "$i" -lt 1000 ]; do /bin/sleep 0.01; i=$((i + 1)); done
`)
	return bin, log
}

func runEgress(t *testing.T, hosts string, extra ...string) (calls string, state string, err error) {
	t.Helper()
	return runEgressWithServices(t, hosts, "", extra...)
}

// runEgressWithServices is runEgress with a services file: one "name port" line for each port a service
// opens. An empty services means the script gets no second argument.
func runEgressWithServices(t *testing.T, hosts, services string, extra ...string) (calls string, state string, err error) {
	t.Helper()
	return runEgressIn(t, "sh", hosts, services, extra...)
}

// runEgressIn is runEgressWithServices with the shell that runs the script.
func runEgressIn(t *testing.T, shell, hosts, services string, extra ...string) (calls string, state string, err error) {
	t.Helper()
	bin, log := stubs(t)
	dir := t.TempDir()
	hostsFile := filepath.Join(dir, "hosts")
	os.WriteFile(hostsFile, []byte(hosts), 0o644)
	resolv := filepath.Join(dir, "resolv.conf")
	os.WriteFile(resolv, []byte("nameserver 10.89.0.1\n"), 0o644)
	route := filepath.Join(dir, "route")
	os.WriteFile(route, []byte(routeTable(t, "eth0 default 10.89.0.1", "eth0 10.89.0.0/24", "eth1 10.89.5.0/24", "eth2 10.0.0.0/24")), 0o644)
	script := filepath.Join(dir, "egress.sh")
	os.WriteFile(script, []byte(EgressScript), 0o755)
	state = filepath.Join(dir, "state")
	args := []string{script, hostsFile}
	if services != "" {
		servicesFile := filepath.Join(dir, "services")
		os.WriteFile(servicesFile, []byte(services), 0o644)
		args = append(args, servicesFile)
	}
	cmd := exec.Command(shell, args...)
	cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "STUB_LOG=" + log, "STUB_LATE=" + filepath.Join(dir, "late"), "STUB_ROTATE=" + filepath.Join(dir, "rotate"),
		"YGG_FW_STATE=" + state, "YGG_FW_RESOLV=" + resolv, "YGG_FW_ROUTE=" + route, "YGG_ONCE=1"}, extra...)
	out, err := cmd.CombinedOutput()
	if err := os.WriteFile(state+".out", out, 0o600); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		err = &scriptError{err, string(out)}
	}
	b, _ := os.ReadFile(log)
	return string(b), state, err
}

// printed is what the script of the run with that state folder printed.
func printed(t *testing.T, state string) string {
	t.Helper()
	b, err := os.ReadFile(state + ".out")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type scriptError struct {
	error
	out string
}

func (e *scriptError) Error() string { return e.error.Error() + ": " + e.out }

func TestEgressDeniesEverythingButTheListedHosts(t *testing.T) {
	calls, state, err := runEgress(t, "api.anthropic.com\nproxy.golang.org\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"iptables -P OUTPUT DROP", "iptables -P INPUT DROP", "iptables -P FORWARD DROP", "ip6tables -P OUTPUT DROP",
		"iptables -A OUTPUT -p udp -d 10.89.0.1 --dport 53 -j ACCEPT",
		"iptables -A YGG_HOSTS_A -p tcp -d 160.79.104.10 --dport 443 -j ACCEPT",
		"iptables -A YGG_HOSTS_A -p tcp -d 142.250.1.2 --dport 443 -j ACCEPT",
		"iptables -A OUTPUT -j YGG_HOSTS_A",
	} {
		if !strings.Contains(calls, want+"\n") {
			t.Errorf("the rules lack %q:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "-P OUTPUT ACCEPT") || strings.Contains(calls, "--dport 80") {
		t.Errorf("the rules open more than 443 to the listed hosts:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(state, "ready")); err != nil {
		t.Error("the firewall never said it was ready")
	}
}

func TestEgressRefusesToOpenHalfClosed(t *testing.T) {
	calls, state, err := runEgress(t, "api.anthropic.com\nno-such-host.example.com\n")
	if err == nil {
		t.Fatal("egress.sh succeeded with a host that doesn't resolve")
	}
	if strings.Contains(calls, "-P OUTPUT DROP") {
		t.Errorf("the script changed rules before it knew every host:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(state, "ready")); err == nil {
		t.Error("a failed firewall said it was ready")
	}
}

func TestEgressOpensAServicesPortsAndNoOthers(t *testing.T) {
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "postgres 5432\nseaweedfs 8333\nseaweedfs 9333\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"iptables -A YGG_HOSTS_A -p tcp -d 160.79.104.10 --dport 443 -j ACCEPT",
		"iptables -A YGG_HOSTS_A -p tcp -d 10.89.5.5 --dport 5432 -j ACCEPT",
		"iptables -A YGG_HOSTS_A -p tcp -d 10.89.5.6 --dport 8333 -j ACCEPT",
		"iptables -A YGG_HOSTS_A -p tcp -d 10.89.5.6 --dport 9333 -j ACCEPT",
	} {
		if !strings.Contains(calls, want+"\n") {
			t.Errorf("the rules lack %q:\n%s", want, calls)
		}
	}
	for _, not := range []string{"-d 10.89.5.5 --dport 443", "-d 10.89.5.5 --dport 5433", "-P OUTPUT ACCEPT"} {
		if strings.Contains(calls, not) {
			t.Errorf("the rules hold %q, which opens more than the service's ports:\n%s", not, calls)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "ready")); err != nil {
		t.Error("the firewall never said it was ready")
	}
}

func TestEgressWaitsForAServiceThatIsStillStarting(t *testing.T) {
	calls, _, err := runEgressWithServices(t, "api.anthropic.com\n", "late 5432\n", "YGG_SERVICE_WAIT=5")
	if err != nil || !strings.Contains(calls, "-d 10.89.5.7 --dport 5432 -j ACCEPT\n") {
		t.Errorf("a service that resolves on the third try: %v\n%s", err, calls)
	}
}

func TestEgressRefusesToOpenWithoutAService(t *testing.T) {
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "postgres 5432\nghost 5432\n", "YGG_SERVICE_WAIT=2")
	if err == nil {
		t.Fatal("egress.sh succeeded with a service that never resolves")
	}
	if strings.Contains(calls, "-P OUTPUT DROP") {
		t.Errorf("the script changed rules before it knew every address:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(state, "ready")); err == nil {
		t.Error("a failed firewall said it was ready")
	}
}

func TestEgressAnswersDNSItselfForTheListedHostsAndTheServicesAndNothingElse(t *testing.T) {
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\nproxy.golang.org\n", "postgres 5432\n")
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := os.ReadFile(filepath.Join(state, "hosts"))
	for _, want := range []string{"160.79.104.10 api.anthropic.com\n", "142.250.1.1 proxy.golang.org\n", "142.250.1.2 proxy.golang.org\n", "10.89.5.5 postgres\n"} {
		if !strings.Contains(string(hosts), want) {
			t.Errorf("the answers lack %q:\n%s", want, hosts)
		}
	}
	for _, want := range []string{"conf: port=5353\n", "conf: listen-address=127.0.0.1\n", "conf: no-resolv\n", "conf: no-hosts\n", "conf: cache-size=0\n",
		"conf: addn-hosts=" + filepath.Join(state, "hosts") + "\n", "conf: local=/postgres/\n", "conf: server=/*.postgres/#\n", "conf: user=nobody\n"} {
		if !strings.Contains(calls, want) {
			t.Errorf("dnsmasq's configuration lacks %q:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "conf: server=/api.anthropic.com") || strings.Contains(calls, "server=10.89.0.1") || strings.Contains(calls, "/10.89.0.1\n") {
		t.Errorf("dnsmasq has a resolver to ask:\n%s", calls)
	}
	// What the work container asks is answered here: every DNS query of a process that is not root (the script's own
	// lookups) goes to dnsmasq's port.
	for _, want := range []string{
		"iptables -t nat -A OUTPUT -p udp --dport 53 -m owner --uid-owner 0 -j RETURN",
		"iptables -A OUTPUT -p udp -d 127.0.0.1 --dport 5353 -j ACCEPT",
		"iptables -A OUTPUT -p tcp -d 127.0.0.1 --dport 5353 -j ACCEPT",
		"iptables -t nat -A OUTPUT -p udp --dport 53 -j REDIRECT --to-ports 5353",
		"iptables -t nat -A OUTPUT -p tcp --dport 53 -j REDIRECT --to-ports 5353",
	} {
		if !strings.Contains(calls, want+"\n") {
			t.Errorf("the rules lack %q:\n%s", want, calls)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "ready")); err != nil {
		t.Error("the firewall never said it was ready")
	}
}

// dnsmasq answers a name of SERVICES from the addresses the rules allow, as it does a host. local=/NAME/ keeps every
// other type of the name here too, and the second line gives the names below it the answer of a name on no list: # is
// the standard servers, of which there are none (no-resolv, and no server for every name). So it asks nobody.
func TestEgressAsksNobodyForTheWorkContainer(t *testing.T) {
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "seaweedfs 8333\nseaweedfs 9333\npostgres 5432\n")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(calls, "\n") {
		if strings.HasPrefix(line, "conf: server=") || strings.HasPrefix(line, "conf: local=") || strings.HasPrefix(line, "conf: address=") {
			got = append(got, strings.TrimPrefix(line, "conf: "))
		}
	}
	want := []string{"local=/postgres/", "server=/*.postgres/#", "local=/seaweedfs/", "server=/*.seaweedfs/#"}
	if !slices.Equal(got, want) {
		t.Errorf("dnsmasq's lines for the names are %q, want %q", got, want)
	}
	if !strings.Contains(calls, "conf: no-resolv\n") {
		t.Errorf("dnsmasq has standard servers:\n%s", calls)
	}
	hosts, _ := os.ReadFile(filepath.Join(state, "hosts"))
	if string(hosts) != "160.79.104.10 api.anthropic.com\n10.89.5.5 postgres\n10.89.5.6 seaweedfs\n" {
		t.Errorf("the answers are %q, want each name's address once", hosts)
	}
}

// A packet to port 53 that is not root's and was not redirected to dnsmasq is dropped before any rule can accept it, the
// one for established flows included. The rules of base are made once, and a refresh does not touch them.
func TestEgressLetsNobodyButRootSendDNS(t *testing.T) {
	calls, _, err := runEgress(t, "rotating.example.com\n", "YGG_ONCE=0", "YGG_MAX_REFRESH=1")
	if err != nil {
		t.Fatal(err)
	}
	accept := strings.Index(calls, "-j ACCEPT")
	for _, proto := range []string{"udp", "tcp"} {
		rule := "iptables -A OUTPUT -p " + proto + " --dport 53 -m owner ! --uid-owner 0 -j DROP\n"
		if i := strings.Index(calls, rule); i < 0 || i > accept || strings.Count(calls, rule) != 1 {
			t.Errorf("%q is not there once, before every rule that accepts:\n%s", rule, calls)
		}
	}
	for _, line := range strings.Split(calls, "\n") {
		if strings.Contains(line, " -F OUTPUT") && !strings.Contains(line, "-t nat") || strings.Contains(line, "-D OUTPUT") && !strings.Contains(line, "YGG_HOSTS") {
			t.Errorf("a rule of OUTPUT is taken away: %s", line)
		}
	}
}

// At a refresh the rules open a new address before dnsmasq gives it out.
func TestEgressChangesTheRulesBeforeTheAnswers(t *testing.T) {
	calls, _, err := runEgressWithServices(t, "api.anthropic.com\n", "rotating.example.com 5432\n", "YGG_ONCE=0", "YGG_MAX_REFRESH=1")
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, line := range strings.Split(calls, "\n") {
		switch {
		case strings.HasPrefix(line, "iptables -A OUTPUT -j YGG_HOSTS_"):
			order = append(order, "rules")
		case strings.HasPrefix(line, "mv ") && strings.HasSuffix(line, "/hosts"):
			order = append(order, "answers")
		}
	}
	if want := []string{"rules", "answers", "rules", "answers"}; !slices.Equal(order, want) {
		t.Errorf("at the start and at a refresh the script changes %q, want %q", order, want)
	}
}

func TestEgressAnswersEveryAddressOfAServiceAndOpensIt(t *testing.T) {
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "pair 5432\n")
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := os.ReadFile(filepath.Join(state, "hosts"))
	for _, addr := range []string{"10.89.5.8", "10.89.5.9"} {
		if !strings.Contains(string(hosts), addr+" pair\n") || !strings.Contains(calls, "iptables -A YGG_HOSTS_A -p tcp -d "+addr+" --dport 5432 -j ACCEPT\n") {
			t.Errorf("%s is not both answered and open:\n%s\n%s", addr, hosts, calls)
		}
	}
}

func TestEgressFollowsAServiceAtARefresh(t *testing.T) {
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "rotating.example.com 5432\n", "YGG_ONCE=0", "YGG_MAX_REFRESH=1")
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := os.ReadFile(filepath.Join(state, "hosts"))
	if string(hosts) != "160.79.104.10 api.anthropic.com\n10.0.0.2 rotating.example.com\n" {
		t.Errorf("after a refresh the answers are %q, want the service's new address alone", hosts)
	}
	if !strings.Contains(calls, "iptables -A YGG_HOSTS_B -p tcp -d 10.0.0.2 --dport 5432 -j ACCEPT\n") {
		t.Errorf("after a refresh the rules lack the service's new address:\n%s", calls)
	}
}

// Two gateways: one is still starting, and the other one has another address at the refresh. Each is open on its own port
// alone, and its name leads to its own address alone.
func TestEgressFollowsSeveralGateways(t *testing.T) {
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "late 8443\nrotating.example.com 8444\n", "YGG_SERVICE_WAIT=5", "YGG_ONCE=0", "YGG_MAX_REFRESH=1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(calls, "\n") {
		if strings.HasPrefix(line, "iptables -A YGG_HOSTS_") && !strings.Contains(line, "--dport 443 ") {
			got = append(got, strings.TrimPrefix(line, "iptables -A YGG_HOSTS_"))
		}
	}
	want := []string{"A -p tcp -d 10.89.5.7 --dport 8443 -j ACCEPT", "A -p tcp -d 10.0.0.1 --dport 8444 -j ACCEPT",
		"B -p tcp -d 10.89.5.7 --dport 8443 -j ACCEPT", "B -p tcp -d 10.0.0.2 --dport 8444 -j ACCEPT"}
	if !slices.Equal(got, want) {
		t.Errorf("the rules of the gateways are %q, want %q", got, want)
	}
	hosts, _ := os.ReadFile(filepath.Join(state, "hosts"))
	if want := "160.79.104.10 api.anthropic.com\n10.0.0.2 rotating.example.com\n10.89.5.7 late\n"; string(hosts) != want {
		t.Errorf("after the refresh the answers are %q, want %q", hosts, want)
	}
}

// ruleCalls are the calls of iptables and ip6tables among calls.
func ruleCalls(calls string) []string {
	return slices.DeleteFunc(strings.Split(calls, "\n"), func(l string) bool { return !strings.HasPrefix(l, "iptables ") && !strings.HasPrefix(l, "ip6tables ") })
}

// startRules are the calls that a start makes, whole and in order, with one host and what opens the gateways.
func startRules(gateways ...string) []string {
	return slices.Concat([]string{
		"iptables -A OUTPUT -p udp --dport 53 -m owner ! --uid-owner 0 -j DROP",
		"iptables -A OUTPUT -p tcp --dport 53 -m owner ! --uid-owner 0 -j DROP",
		"iptables -P INPUT DROP",
		"iptables -P FORWARD DROP",
		"iptables -P OUTPUT DROP",
		"iptables -A INPUT -i lo -j ACCEPT",
		"iptables -A OUTPUT -o lo -j ACCEPT",
		"iptables -A INPUT -m state --state ESTABLISHED,RELATED -j ACCEPT",
		"iptables -A OUTPUT -m state --state ESTABLISHED,RELATED -j ACCEPT",
		"ip6tables -P INPUT DROP",
		"ip6tables -P FORWARD DROP",
		"ip6tables -P OUTPUT DROP",
		"ip6tables -A INPUT -i lo -j ACCEPT",
		"ip6tables -A OUTPUT -o lo -j ACCEPT",
		"ip6tables -A INPUT -m state --state ESTABLISHED,RELATED -j ACCEPT",
		"ip6tables -A OUTPUT -m state --state ESTABLISHED,RELATED -j ACCEPT",
		"iptables -A OUTPUT -p udp -d 10.89.0.1 --dport 53 -j ACCEPT",
		"iptables -A OUTPUT -p tcp -d 10.89.0.1 --dport 53 -j ACCEPT",
		"iptables -t nat -F OUTPUT",
		"iptables -A OUTPUT -p udp -d 127.0.0.1 --dport 5353 -j ACCEPT",
		"iptables -t nat -A OUTPUT -p udp --dport 53 -m owner --uid-owner 0 -j RETURN",
		"iptables -t nat -A OUTPUT -p udp --dport 53 -j REDIRECT --to-ports 5353",
		"iptables -A OUTPUT -p tcp -d 127.0.0.1 --dport 5353 -j ACCEPT",
		"iptables -t nat -A OUTPUT -p tcp --dport 53 -m owner --uid-owner 0 -j RETURN",
		"iptables -t nat -A OUTPUT -p tcp --dport 53 -j REDIRECT --to-ports 5353",
		"iptables -N YGG_HOSTS_A",
		"iptables -A YGG_HOSTS_A -p tcp -d 160.79.104.10 --dport 443 -j ACCEPT",
	}, gateways, []string{"iptables -A OUTPUT -j YGG_HOSTS_A"})
}

// The whole firewall, with a host and two gateways, at the start and at a refresh: a call more, a call less or another
// order is a change of what the sandbox can reach, or of what reaches it.
func TestEveryRuleOfTheFirewall(t *testing.T) {
	calls, _, err := runEgressWithServices(t, "api.anthropic.com\n", "postgres 8443\nrotating.example.com 8444\n", "YGG_ONCE=0", "YGG_MAX_REFRESH=1")
	if err != nil {
		t.Fatal(err)
	}
	want := append(startRules("iptables -A YGG_HOSTS_A -p tcp -d 10.89.5.5 --dport 8443 -j ACCEPT",
		"iptables -A YGG_HOSTS_A -p tcp -d 10.0.0.1 --dport 8444 -j ACCEPT"),
		"iptables -N YGG_HOSTS_B",
		"iptables -A YGG_HOSTS_B -p tcp -d 160.79.104.10 --dport 443 -j ACCEPT",
		"iptables -A YGG_HOSTS_B -p tcp -d 10.89.5.5 --dport 8443 -j ACCEPT",
		"iptables -A YGG_HOSTS_B -p tcp -d 10.0.0.2 --dport 8444 -j ACCEPT",
		"iptables -A OUTPUT -j YGG_HOSTS_B",
		"iptables -D OUTPUT -j YGG_HOSTS_A",
		"iptables -F YGG_HOSTS_A")
	if got := ruleCalls(calls); !slices.Equal(got, want) {
		t.Errorf("the calls are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A gateway that has no address at a refresh: no rule and no answer changes, also not those of the other gateway, which
// has a new address.
func TestARefreshWithoutOneOfTheGateways(t *testing.T) {
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "gone 8443\nrotating.example.com 8444\n", "YGG_SERVICE_WAIT=2", "YGG_ONCE=0", "YGG_MAX_REFRESH=1")
	if err != nil {
		t.Fatal(err)
	}
	want := startRules("iptables -A YGG_HOSTS_A -p tcp -d 10.89.5.3 --dport 8443 -j ACCEPT", "iptables -A YGG_HOSTS_A -p tcp -d 10.0.0.1 --dport 8444 -j ACCEPT")
	if got := ruleCalls(calls); !slices.Equal(got, want) {
		t.Errorf("the calls are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	hosts, _ := os.ReadFile(filepath.Join(state, "hosts"))
	if want := "160.79.104.10 api.anthropic.com\n10.0.0.1 rotating.example.com\n10.89.5.3 gone\n"; string(hosts) != want {
		t.Errorf("the answers are %q, want %q", hosts, want)
	}
	if out := printed(t, state); !strings.HasSuffix(out, "egress: service gone does not resolve\negress: keeping the earlier addresses\n") {
		t.Errorf("the script printed %q", out)
	}
}

// An address for a service or a gateway is opened, and given out, only when it is on an internal network.
func TestAnAddressOutsideTheInternalNetworksIsNeverOpened(t *testing.T) {
	const refused = "egress: 203.0.113.9 is no address for %s: it is on no internal network of this sandbox\n"
	t.Run("at the start", func(t *testing.T) {
		calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "outside 8443\n", "YGG_SERVICE_WAIT=2")
		if err == nil || !strings.Contains(printed(t, state), fmt.Sprintf(refused, "outside")) {
			t.Errorf("the start: %v; want a refusal that names the address", err)
		}
		if got := ruleCalls(calls); len(got) != 0 {
			t.Errorf("rules were made: %q", got)
		}
	})
	t.Run("at a refresh", func(t *testing.T) {
		calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "strays 8443\n", "YGG_SERVICE_WAIT=2", "YGG_ONCE=0", "YGG_MAX_REFRESH=1")
		if err != nil {
			t.Fatal(err)
		}
		if got, want := ruleCalls(calls), startRules("iptables -A YGG_HOSTS_A -p tcp -d 10.89.5.2 --dport 8443 -j ACCEPT"); !slices.Equal(got, want) {
			t.Errorf("the calls are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if hosts, _ := os.ReadFile(filepath.Join(state, "hosts")); string(hosts) != "160.79.104.10 api.anthropic.com\n10.89.5.2 strays\n" {
			t.Errorf("the answers are %q", hosts)
		}
		if out := printed(t, state); !strings.Contains(out, fmt.Sprintf(refused, "strays")) || !strings.Contains(out, "keeping the earlier addresses") {
			t.Errorf("the script printed %q", out)
		}
	})
	t.Run("beside a good one", func(t *testing.T) {
		calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "mixed 8443\n")
		if err != nil {
			t.Fatal(err)
		}
		if got, want := ruleCalls(calls), startRules("iptables -A YGG_HOSTS_A -p tcp -d 10.89.5.4 --dport 8443 -j ACCEPT"); !slices.Equal(got, want) {
			t.Errorf("the calls are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if hosts, _ := os.ReadFile(filepath.Join(state, "hosts")); string(hosts) != "160.79.104.10 api.anthropic.com\n10.89.5.4 mixed\n" {
			t.Errorf("the answers are %q", hosts)
		}
		// 10.89.0.77 is in the network of the default route.
		if out := printed(t, state); !strings.Contains(out, fmt.Sprintf(refused, "mixed")) || !strings.Contains(out, "egress: 10.89.0.77 is no address") {
			t.Errorf("the script printed %q", out)
		}
	})
	t.Run("a name that is looked up elsewhere", func(t *testing.T) {
		if calls, _, err := runEgressWithServices(t, "api.anthropic.com\n", "searched 8443\n", "YGG_SERVICE_WAIT=2"); err == nil {
			t.Errorf("the name was looked up outside the engine's own domain:\n%s", calls)
		}
	})
}

func TestEgressTakesTheAddressesOfInternalNetworks(t *testing.T) {
	two := []string{"eth0 default 10.88.0.1", "eth0 10.88.0.0/16", "eth1 10.89.7.0/24", "eth2 10.89.8.128/25"}
	for _, c := range []struct{ name, route, found, want string }{
		{"each network", routeTable(t, two...), "10.89.7.2 10.89.8.200", "10.89.7.2\n10.89.8.200\n"},
		{"beside a network", routeTable(t, two...), "10.89.6.255 10.89.8.127 10.90.7.2 11.89.7.2", ""},
		{"the default route's network", routeTable(t, two...), "10.88.3.4", ""},
		{"no address", routeTable(t, two...), "", ""},
		{"no IPv4 address", routeTable(t, two...), "fd00::1 10.89.7 10.89.7.2.3 10.89.7.x", ""},
		{"a network behind a router", routeTable(t, append(two, "eth1 10.91.0.0/16 via 10.89.7.1")...), "10.91.0.2", ""},
		{"a network that the default route's interface has too", routeTable(t, append(two, "eth0 10.89.7.0/25")...), "10.89.7.2 10.89.7.200", "10.89.7.200\n"},
		{"a second default route", routeTable(t, append(two, "eth1 default 10.89.7.1 metric 100")...), "10.89.7.2 10.89.8.200", "10.89.8.200\n"},
		{"no default route", routeTable(t, "eth1 10.89.7.0/24"), "10.89.7.2", "10.89.7.2\n"},
	} {
		for awk, dir := range awks(t) {
			t.Run(c.name+" ("+awk+")", func(t *testing.T) {
				route := filepath.Join(t.TempDir(), "route")
				if err := os.WriteFile(route, []byte(c.route), 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("sh", "-c", egressFunction(t, "internal")+`internal "$1" name "$2"`, "sh", route, c.found)
				if dir != "" {
					cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
				}
				var stderr strings.Builder
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err != nil || string(out) != c.want {
					t.Errorf("internal = %q, %v (%s); want %q", out, err, stderr.String(), c.want)
				}
				if n := strings.Count(stderr.String(), "egress: "); n != len(strings.Fields(c.found))-len(strings.Fields(c.want)) {
					t.Errorf("%d lines for what was refused:\n%s", n, stderr.String())
				}
			})
		}
	}
}

func TestEgressRefusesToOpenWhenItCannotAnswerDNS(t *testing.T) {
	_, state, err := runEgress(t, "api.anthropic.com\n", "STUB_DNSMASQ_FAIL=1")
	if err == nil {
		t.Fatal("egress.sh succeeded without a resolver for the work container")
	}
	if _, err := os.Stat(filepath.Join(state, "ready")); err == nil {
		t.Error("a firewall with no resolver said it was ready")
	}
}

func TestEgressAnswersWhatItAllowsAfterARefreshToo(t *testing.T) {
	calls, state, err := runEgress(t, "rotating.example.com\n", "YGG_ONCE=0", "YGG_MAX_REFRESH=1")
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := os.ReadFile(filepath.Join(state, "hosts"))
	if string(hosts) != "10.0.0.2 rotating.example.com\n" {
		t.Errorf("after a refresh the answers are %q, want the new address alone", hosts)
	}
	for _, want := range []string{"iptables -A YGG_HOSTS_A -p tcp -d 10.0.0.1 --dport 443 -j ACCEPT\n", "iptables -A YGG_HOSTS_B -p tcp -d 10.0.0.2 --dport 443 -j ACCEPT\n"} {
		if !strings.Contains(calls, want) {
			t.Errorf("the rules lack %q:\n%s", want, calls)
		}
	}
}

// routeTable writes /proc/net/route's text for routes given as "IFACE default GATEWAY [metric N]" or
// "IFACE ADDRESS/PREFIX [via GATEWAY] [metric N]": the kernel prints each address as the hex of its 32 bits in
// memory, little-endian on the engine's machines, and a connected route's gateway as 00000000.
func routeTable(t *testing.T, routes ...string) string {
	t.Helper()
	le := func(ip net.IP) string {
		v := ip.To4()
		return fmt.Sprintf("%02X%02X%02X%02X", v[3], v[2], v[1], v[0])
	}
	var b strings.Builder
	b.WriteString("Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\t\t\n")
	for _, r := range routes {
		f := strings.Fields(r)
		dst, mask, gw, flags, metric := "00000000", "00000000", "00000000", "0001", "0"
		rest := f[2:]
		if f[1] == "default" {
			gw, flags, rest = le(net.ParseIP(f[2])), "0003", f[3:]
		} else {
			_, subnet, err := net.ParseCIDR(f[1])
			if err != nil {
				t.Fatal(err)
			}
			dst, mask = le(subnet.IP), le(net.IP(subnet.Mask))
		}
		for i := 0; i+1 < len(rest); i += 2 {
			switch rest[i] {
			case "via":
				gw, flags = le(net.ParseIP(rest[i+1])), "0003"
			case "metric":
				metric = rest[i+1]
			default:
				t.Fatalf("route %q: unknown word %q", r, rest[i])
			}
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t0\t0\t%s\t%s\t0\t0\t0   \n", f[0], dst, gw, flags, metric, mask)
	}
	return b.String()
}

// egressFunction returns the definition of the shell function name in egress.sh, with that of NET, which it may use, so a
// test can run it alone.
func egressFunction(t *testing.T, name string) string {
	t.Helper()
	start := strings.Index(EgressScript, "\n"+name+"() {\n")
	if start < 0 {
		t.Fatalf("egress.sh has no function %s", name)
	}
	end := strings.Index(EgressScript[start:], "\n}\n")
	from := strings.Index(EgressScript, "\nNET='")
	if from < 0 {
		t.Fatal("egress.sh has no NET")
	}
	to := strings.Index(EgressScript[from+len("\nNET='"):], "'\n")
	return EgressScript[from+1:from+len("\nNET='")+to+2] + EgressScript[start+1:start+end+3]
}

// awks returns a folder for each awk the firewall image might hold that this machine has: the one on PATH, and
// mawk (Debian's default) and busybox's, each linked as awk. The selection is POSIX awk, so all must agree.
func awks(t *testing.T) map[string]string {
	t.Helper()
	dirs := map[string]string{"awk": ""}
	for _, a := range [][]string{{"mawk"}, {"busybox", "awk"}} {
		path, err := exec.LookPath(a[0])
		if err != nil {
			continue
		}
		dir := t.TempDir()
		body := "#!/bin/sh\nexec " + strings.Join(append([]string{path}, a[1:]...), " ") + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, "awk"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		dirs[strings.Join(a, " ")] = dir
	}
	t.Logf("the awks this run tests: %v", slices.Sorted(maps.Keys(dirs)))
	return dirs
}

func TestEgressPicksTheResolverOfTheDefaultRoutesNetwork(t *testing.T) {
	lmis := routeTable(t, "eth1 default 10.89.12.1", "eth0 10.89.7.0/24", "eth1 10.89.12.0/24", "eth2 10.89.11.0/24")
	for _, c := range []struct {
		name, route, resolv, want, refusal string
	}{
		{"an internal network's resolver first", lmis,
			"search dns.podman dns.podman dns.podman\nnameserver 10.89.7.1\nnameserver 10.89.11.1\nnameserver 10.89.12.1\n", "10.89.12.1", ""},
		{"the default network's resolver first", lmis, "nameserver 10.89.12.1\nnameserver 10.89.7.1\n", "10.89.12.1", ""},
		{"one network", routeTable(t, "eth0 default 10.89.0.1", "eth0 10.89.0.0/24"), "nameserver 10.89.0.1\n", "10.89.0.1", ""},
		{"a wider subnet and an IPv6 resolver", routeTable(t, "eth0 10.89.7.0/24", "eth1 default 10.88.0.1", "eth1 10.88.0.0/16"),
			"nameserver fd00::1\nnameserver 10.89.7.1\nnameserver 10.88.3.1\n", "10.88.3.1", ""},
		{"no resolver in the default network", lmis, "nameserver 10.89.7.1\nnameserver 10.89.11.1\n", "", "no nameserver"},
		{"no default route", routeTable(t, "eth0 10.89.7.0/24"), "nameserver 10.89.7.1\n", "", "no default route"},
		// A split route (0.0.0.0/1) has destination 00000000 too: only mask 00000000 makes a default route.
		{"a split route on an internal interface listed first",
			routeTable(t, "eth1 0.0.0.0/1 via 10.89.7.1", "eth1 10.89.7.0/24", "eth0 default 10.89.12.1", "eth0 10.89.12.0/24"),
			"nameserver 10.89.7.1\nnameserver 10.89.12.1\n", "10.89.12.1", ""},
		// A route through a gateway is not the interface's subnet: only connected routes count.
		{"a wide route through a gateway on the default interface",
			routeTable(t, "eth0 default 10.89.12.1", "eth0 10.89.0.0/16 via 10.89.12.1", "eth0 10.89.12.0/24", "eth1 10.89.7.0/24"),
			"nameserver 10.89.7.1\nnameserver 10.89.12.1\n", "10.89.12.1", ""},
		{"two default routes: the lower metric wins, wherever it is listed",
			routeTable(t, "eth1 default 10.89.7.1 metric 200", "eth1 10.89.7.0/24", "eth0 default 10.89.12.1 metric 100", "eth0 10.89.12.0/24"),
			"nameserver 10.89.7.1\nnameserver 10.89.12.1\n", "10.89.12.1", ""},
		{"two default routes of one metric: the first listed",
			routeTable(t, "eth0 default 10.89.12.1 metric 100", "eth0 10.89.12.0/24", "eth1 default 10.89.7.1 metric 100", "eth1 10.89.7.0/24"),
			"nameserver 10.89.7.1\nnameserver 10.89.12.1\n", "10.89.12.1", ""},
	} {
		for awk, dir := range awks(t) {
			t.Run(c.name+" ("+awk+")", func(t *testing.T) {
				files := t.TempDir()
				route, resolv := filepath.Join(files, "route"), filepath.Join(files, "resolv.conf")
				os.WriteFile(route, []byte(c.route), 0o644)
				os.WriteFile(resolv, []byte(c.resolv), 0o644)
				cmd := exec.Command("sh", "-c", egressFunction(t, "default_resolver")+`default_resolver "$1" "$2"`, "sh", route, resolv)
				if dir != "" {
					cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
				}
				var stderr strings.Builder
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				got := strings.TrimSpace(string(out))
				if c.refusal == "" && (err != nil || got != c.want) {
					t.Errorf("default_resolver = %q, %v (%s); want %s", got, err, stderr.String(), c.want)
				}
				if c.refusal != "" && (err == nil || got != "" || !strings.Contains(stderr.String(), c.refusal)) {
					t.Errorf("default_resolver = %q, %v (%s); want a failure that says %q", got, err, stderr.String(), c.refusal)
				}
			})
		}
	}
}

func TestEgressAsksTheDefaultNetworksResolverAloneForEveryName(t *testing.T) {
	dir := t.TempDir()
	resolv, route := filepath.Join(dir, "resolv.conf"), filepath.Join(dir, "route")
	os.WriteFile(resolv, []byte("search dns.podman dns.podman\nnameserver 10.89.5.1\nnameserver 10.89.0.1\noptions edns0\n"), 0o644)
	os.WriteFile(route, []byte(routeTable(t, "eth0 default 10.89.0.1", "eth0 10.89.0.0/24", "eth1 10.89.5.0/24", "eth2 10.89.7.0/24")), 0o644)
	calls, state, err := runEgressWithServices(t, "api.anthropic.com\n", "postgres 5432\nlmit-server 8090\n", "YGG_FW_RESOLV="+resolv, "YGG_FW_ROUTE="+route)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"iptables -A OUTPUT -p udp -d 10.89.0.1 --dport 53 -j ACCEPT\n", "iptables -A OUTPUT -p tcp -d 10.89.0.1 --dport 53 -j ACCEPT\n",
		"conf: local=/postgres/\n", "conf: local=/lmit-server/\n",
		"conf: server=/*.postgres/#\n", "conf: server=/*.lmit-server/#\n",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("the rules or dnsmasq's configuration lack %q:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "10.89.5.1") {
		t.Errorf("the rules or dnsmasq's configuration name the internal network's resolver:\n%s", calls)
	}
	// The script's own lookups (getent) read resolv.conf: it names the chosen resolver alone, and keeps the rest.
	if b, _ := os.ReadFile(resolv); string(b) != "search dns.podman dns.podman\noptions edns0\nnameserver 10.89.0.1\n" {
		t.Errorf("the firewall's resolv.conf after the start:\n%s\nwant its search and options lines and the default network's resolver alone", b)
	}
	if _, err := os.Stat(filepath.Join(state, "ready")); err != nil {
		t.Error("the firewall never said it was ready")
	}
}

func TestEgressRefusesToOpenWithoutTheDefaultNetworksResolver(t *testing.T) {
	dir := t.TempDir()
	resolv, route := filepath.Join(dir, "resolv.conf"), filepath.Join(dir, "route")
	os.WriteFile(resolv, []byte("nameserver 10.89.5.1\n"), 0o644)
	os.WriteFile(route, []byte(routeTable(t, "eth0 default 10.89.0.1", "eth0 10.89.0.0/24", "eth1 10.89.5.0/24")), 0o644)
	calls, state, err := runEgress(t, "api.anthropic.com\n", "YGG_FW_RESOLV="+resolv, "YGG_FW_ROUTE="+route)
	if err == nil || !strings.Contains(err.Error(), "no nameserver") {
		t.Fatalf("egress.sh with no resolver in the default route's network: %v; want a refusal that says so", err)
	}
	if strings.Contains(calls, "iptables") {
		t.Errorf("the script changed rules before it knew its resolver:\n%s", calls)
	}
	if b, _ := os.ReadFile(resolv); string(b) != "nameserver 10.89.5.1\n" {
		t.Errorf("a refused start rewrote resolv.conf:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(state, "ready")); err == nil {
		t.Error("a refused firewall said it was ready")
	}
}

// TestEgressRefusesToOpenWhenItCannotRewriteResolvConf: a redirection that fails on a compound command does not
// stop dash under set -e, so the script must check it itself, or it would apply the rules with its lookups still
// asking every resolver of the old file.
func TestEgressRefusesToOpenWhenItCannotRewriteResolvConf(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes a read-only file")
	}
	var shells []string
	for _, sh := range []string{"sh", "dash", "bash"} {
		if _, err := exec.LookPath(sh); err == nil {
			shells = append(shells, sh)
		}
	}
	t.Logf("the shells this run tests: %v", shells)
	for _, sh := range shells {
		t.Run(sh, func(t *testing.T) {
			resolv := filepath.Join(t.TempDir(), "resolv.conf")
			if err := os.WriteFile(resolv, []byte("nameserver 10.89.0.1\n"), 0o444); err != nil {
				t.Fatal(err)
			}
			calls, state, err := runEgressIn(t, sh, "api.anthropic.com\n", "", "YGG_FW_RESOLV="+resolv)
			if err == nil || !strings.Contains(err.Error(), "egress: cannot rewrite "+resolv) {
				t.Errorf("egress.sh with a read-only resolv.conf: %v; want exit 1 and \"cannot rewrite\"", err)
			}
			if strings.Contains(calls, "iptables") {
				t.Errorf("the script changed rules though it could not rewrite resolv.conf:\n%s", calls)
			}
			if _, err := os.Stat(filepath.Join(state, "ready")); err == nil {
				t.Error("the firewall said it was ready")
			}
		})
	}
}
