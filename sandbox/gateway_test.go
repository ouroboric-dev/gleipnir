package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

// The tests of the gateways' network (changes credential-gateway-claude-code, R15, and model-endpoints, R26): a sandbox
// whose spec names gateways joins their internal network through the firewall, which opens each gateway's name on its
// one port.

var gateways = []gungnir.Gateway{{Network: "ygg-gw-run", Name: "ygg-gateway", Port: 8443}, {Network: "ygg-gw-run", Name: "ygg-gateway-2", Port: 8444}}

// generateIn writes the configuration of sp in a fresh folder the engine sees as /mnt/wsl/cfg.
func generateIn(t *testing.T, sp gungnir.SandboxSpec) (Generated, Config) {
	t.Helper()
	tmp := t.TempDir()
	c := cfg()
	c.Mounts = append(c.Mounts, PathMap{Host: tmp, Engine: "/mnt/wsl/cfg"})
	g, err := Generate(filepath.Join(tmp, "sandbox"), sp, c)
	if err != nil {
		t.Fatal(err)
	}
	return g, c
}

func TestTheFirewallJoinsTheGateways(t *testing.T) {
	for name, tc := range map[string]struct {
		base     gungnir.SandboxSpec
		gateways []gungnir.Gateway
		wantFw   []string
		ports    string // the lines after those of the base spec
	}{
		"one":               {spec("/home/ana/ygg/proj"), gateways[:1], []string{"default", GatewayNetwork}, "ygg-gateway 8443\n"},
		"two":               {spec("/home/ana/ygg/proj"), gateways, []string{"default", GatewayNetwork}, "ygg-gateway 8443\nygg-gateway-2 8444\n"},
		"two with services": {withServices(), gateways, []string{"default", ServicesNetwork, GatewayNetwork}, "ygg-gateway 8443\nygg-gateway-2 8444\n"},
	} {
		t.Run(name, func(t *testing.T) {
			sp := tc.base
			sp.Gateways = tc.gateways
			g, c := generateIn(t, sp)
			m := composeMap(t, g.Compose)
			want := map[string]any{"default": map[string]any{}, GatewayNetwork: map[string]any{"external": true, "name": "ygg-gw-run"}}
			if len(tc.base.Services) > 0 {
				want[ServicesNetwork] = map[string]any{"internal": true}
			}
			if got := m["networks"]; !reflect.DeepEqual(got, want) {
				t.Errorf("networks = %v, want %v and no other", got, want)
			}
			if got := networksOf(m, "fw"); !slices.Equal(got, tc.wantFw) {
				t.Errorf("fw is on networks %v, want %v", got, tc.wantFw)
			}
			for _, v := range tc.base.Services {
				if got := networksOf(m, v.Name); !slices.Equal(got, []string{ServicesNetwork}) {
					t.Errorf("service %s is on %v; only the firewall joins the gateways' network", v.Name, got)
				}
			}

			plain, _ := generateIn(t, tc.base)
			if got, was := svc(m, "work"), svc(composeMap(t, plain.Compose), "work"); !reflect.DeepEqual(got, was) {
				t.Errorf("work = %v\nwithout a gateway it is %v", got, was)
			}
			if got, want := read(t, g.Services), read(t, plain.Services)+tc.ports; got != want {
				t.Errorf("fw/services = %q, want %q", got, want)
			}
			if got, was := read(t, g.Hosts), read(t, plain.Hosts); got != was {
				t.Errorf("fw/hosts = %q, without a gateway %q; a gateway is no host of the open internet", got, was)
			}
			if err := Validate(g, sp, c); err != nil {
				t.Errorf("Validate() = %v on what Generate wrote", err)
			}
		})
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestOnlyTheFirewallJoins(t *testing.T) {
	with := withServices()
	with.Gateways = gateways
	networks := func(m map[string]any) map[string]any { return m["networks"].(map[string]any) }
	join := func(service string) func(m map[string]any) {
		return func(m map[string]any) {
			s := svc(m, service)
			nets, _ := s["networks"].([]any)
			s["networks"] = append(nets, GatewayNetwork)
		}
	}
	const notMade = "the factory did not make"
	for name, tc := range map[string]struct {
		sp     gungnir.SandboxSpec
		change func(m map[string]any)
		say    string
	}{
		"the network on work": {with, join("work"), "service work joins the gateways' network"},
		"the network on work, under its long form": {with, func(m map[string]any) {
			svc(m, "work")["networks"] = map[string]any{GatewayNetwork: map[string]any{}}
		}, "service work joins the gateways' network"},
		"the network on a service": {with, join("postgres"), "service postgres joins the gateways' network"},
		"another external network": {with, func(m map[string]any) {
			networks(m)["outside"] = map[string]any{"external": true, "name": "podman"}
		}, notMade},
		"another name for it": {with, func(m map[string]any) {
			networks(m)[GatewayNetwork] = map[string]any{"external": true, "name": "podman"}
		}, notMade},
		"external written the way YAML 1.1 reads it": {spec("/home/ana/ygg/proj"), func(m map[string]any) {
			m["networks"] = map[string]any{"default": map[string]any{"external": "yes"}}
		}, notMade},
		"external as a map that names the network": {with, func(m map[string]any) {
			networks(m)[ServicesNetwork] = map[string]any{"external": map[string]any{"name": "podman"}}
		}, notMade},
		"a plain network that names an existing one": {with, func(m map[string]any) {
			networks(m)["default"] = map[string]any{"name": "podman"}
		}, notMade},
		"the network under another key": {with, func(m map[string]any) {
			networks(m)["out"] = networks(m)[GatewayNetwork]
			delete(networks(m), GatewayNetwork)
		}, notMade},
		"the network in a spec without a gateway": {spec("/home/ana/ygg/proj"), func(m map[string]any) {
			m["networks"] = map[string]any{"default": map[string]any{}, GatewayNetwork: map[string]any{"external": true, "name": "ygg-gw-run"}}
		}, notMade},
	} {
		t.Run(name, func(t *testing.T) {
			g, c := generateIn(t, tc.sp)
			if tc.sp.Gateways != nil && !slices.Contains(networksOf(composeMap(t, g.Compose), "fw"), GatewayNetwork) {
				t.Fatal("control: the firewall does not join the gateways' network")
			}
			if err := Validate(g, tc.sp, c); err != nil {
				t.Fatalf("control: Validate() = %v before the change", err)
			}
			mutate(t, g.Compose, tc.change)
			err := Validate(g, tc.sp, c)
			var pe *PolicyError
			if !errors.As(err, &pe) || !strings.Contains(err.Error(), tc.say) {
				t.Errorf("Validate() = %v; want a *PolicyError that says %q", err, tc.say)
			}
		})
	}
}

func TestTheNetworkIsInternal(t *testing.T) {
	d, log, sp := fakeEngine(t)
	sp.Gateways = gateways
	refused := func(why string) {
		t.Helper()
		_, err := d.Up(context.Background(), sp)
		if err == nil || !strings.Contains(err.Error(), "the gateways' network ygg-gw-run") {
			t.Errorf("%s: Up() = %v; want a refusal that names the gateways' network", why, err)
		}
	}
	for answer, why := range map[string]string{"false": "an open network", "": "no answer", "True": "anything but true"} {
		t.Setenv("STUB_NET_INTERNAL", answer)
		refused(why)
	}
	t.Setenv("STUB_NET_INTERNAL", "true")
	t.Setenv("STUB_NET_INSPECT_EXIT", "125")
	refused("a network that can't be inspected")
	got := logOf(t, log)
	if !strings.Contains(got, "podman network inspect --format {{.Internal}} ygg-gw-run") {
		t.Errorf("the network was not inspected:\n%s", got)
	}
	if strings.Contains(got, "devcontainer up") {
		t.Errorf("the sandbox started on a network that is not internal:\n%s", got)
	}

	t.Setenv("STUB_NET_INSPECT_EXIT", "0")
	env, err := d.Up(context.Background(), sp)
	if err != nil {
		t.Fatalf("an internal network: Up() = %v", err)
	}
	got = logOf(t, log)
	if i, j := strings.LastIndex(got, "podman network inspect"), strings.LastIndex(got, "devcontainer up"); i < 0 || j < i {
		t.Errorf("the network is inspected before compose runs:\n%s", got)
	}
	// The network is the run's: Down removes the sandbox's own networks and never it.
	if err := d.Down(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(logOf(t, log), "\n") {
		if strings.HasPrefix(line, "podman network") && strings.Contains(line, " rm") && strings.Contains(line, "ygg-gw-run") {
			t.Errorf("Down removed the gateways' network: %s", line)
		}
	}

	// A spec without a gateway inspects no network.
	d2, log2, plain := fakeEngine(t)
	if _, err := d2.Up(context.Background(), plain); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logOf(t, log2), "network inspect") {
		t.Error("a sandbox without a gateway inspected a network")
	}
}

// The firewall's script is the same with gateways: each is one more line of its services file.
func TestAGatewayChangesNoScript(t *testing.T) {
	sp := spec("/home/ana/ygg/proj")
	sp.Gateways = gateways
	g, _ := generateIn(t, sp)
	if got := read(t, filepath.Join(filepath.Dir(g.Hosts), "egress.sh")); got != EgressScript {
		t.Error("fw/egress.sh differs with a gateway")
	}
}

// The files in testdata/nogateway are what Generate wrote before a sandbox could join a network that the factory does
// not make (main at 97f2aba), and for the read-only sandbox before it could name several gateways. A spec without a
// gateway still gets them, byte for byte. egress.sh.sha256 there is the hash of the script that every sandbox gets: a
// change of the script changes every sandbox, so it needs a new hash (sha256sum of assets/egress.sh).
func TestASandboxWithoutAGatewayHasTheFilesOfBefore(t *testing.T) {
	scratch := gungnir.SandboxSpec{Run: "20261016-101500-a1b2c3", Name: "scratch/design", Scratch: true, Parent: "/home/ana/ygg/proj",
		Leaf: "/home/ana/ygg/proj/scratch/design", Egress: []string{"api.anthropic.com"}}
	readOnly := withServices()
	readOnly.ReadOnly = true
	for name, sp := range map[string]gungnir.SandboxSpec{"plain": spec("/home/ana/ygg/proj"), "services": withServices(), "scratch": scratch, "readonly": readOnly} {
		t.Run(name, func(t *testing.T) {
			g, _ := generateIn(t, sp)
			for base, path := range map[string]string{"compose.yaml": g.Compose, "devcontainer.json": g.Devcontainer, "hosts": g.Hosts, "services": g.Services} {
				if got, want := read(t, path), read(t, filepath.Join("testdata", "nogateway", name, base)); got != want {
					t.Errorf("%s differs from what it was:\ngot:\n%s\nwant:\n%s", base, got, want)
				}
			}
			sum := sha256.Sum256([]byte(read(t, filepath.Join(filepath.Dir(g.Hosts), "egress.sh"))))
			if got, want := hex.EncodeToString(sum[:]), strings.TrimSpace(read(t, filepath.Join("testdata", "nogateway", "egress.sh.sha256"))); got != want {
				t.Errorf("fw/egress.sh has the hash %s, want %s", got, want)
			}
		})
	}
}
