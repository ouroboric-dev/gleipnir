package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

// The tests of the gateway's network (change credential-gateway-claude-code, R15): a sandbox whose spec names a
// gateway joins the gateway's internal network through the firewall, which opens the gateway's name on its one port.

var gateway = &gungnir.Gateway{Network: "ygg-gw-run", Name: "ygg-gateway", Port: 8443}

func TestTheFirewallJoinsTheGateway(t *testing.T) {
	for name, tc := range map[string]struct {
		base   gungnir.SandboxSpec
		models *gungnir.ModelServer
		wantFw []string
		ports  string // the lines after those of the base spec
	}{
		"alone":             {spec("/home/ana/ygg/proj"), nil, []string{"default", GatewayNetwork}, "ygg-gateway 8443\n"},
		"with services":     {withServices(), nil, []string{"default", ServicesNetwork, GatewayNetwork}, "ygg-gateway 8443\n"},
		"with models":       {spec("/home/ana/ygg/proj"), models, []string{"default", ModelsNetwork, GatewayNetwork}, "ygg-models-server 8090\nygg-gateway 8443\n"},
		"with all the rest": {withServices(), models, []string{"default", ServicesNetwork, ModelsNetwork, GatewayNetwork}, "ygg-models-server 8090\nygg-gateway 8443\n"},
	} {
		t.Run(name, func(t *testing.T) {
			sp := tc.base
			sp.Models, sp.Gateway = tc.models, gateway
			g, c := generateIn(t, sp)
			m := composeMap(t, g.Compose)
			declared, _ := m["networks"].(map[string]any)
			want := map[string]any{"external": true, "name": "ygg-gw-run"}
			if got, _ := declared[GatewayNetwork].(map[string]any); !reflect.DeepEqual(got, want) {
				t.Errorf("networks.%s = %v, want %v", GatewayNetwork, declared[GatewayNetwork], want)
			}
			if tc.models != nil {
				want = map[string]any{"external": true, "name": "ygg-models"}
				if got, _ := declared[ModelsNetwork].(map[string]any); !reflect.DeepEqual(got, want) {
					t.Errorf("networks.%s = %v, want %v", ModelsNetwork, declared[ModelsNetwork], want)
				}
			}
			if d, ok := declared["default"].(map[string]any); !ok || len(d) != 0 {
				t.Errorf("networks.default = %v; it is declared, plain", declared["default"])
			}
			if got := networksOf(m, "fw"); !slices.Equal(got, tc.wantFw) {
				t.Errorf("fw is on networks %v, want %v", got, tc.wantFw)
			}
			for _, v := range tc.base.Services {
				if got := networksOf(m, v.Name); !slices.Equal(got, []string{ServicesNetwork}) {
					t.Errorf("service %s is on %v; only the firewall joins the gateway's network", v.Name, got)
				}
			}

			plain, _ := generateIn(t, tc.base)
			if got, was := svc(m, "work"), svc(composeMap(t, plain.Compose), "work"); !reflect.DeepEqual(got, was) {
				t.Errorf("work = %v\nwithout a gateway it is %v", got, was)
			}
			ports, _ := os.ReadFile(g.Services)
			was, _ := os.ReadFile(plain.Services)
			if want := string(was) + tc.ports; string(ports) != want {
				t.Errorf("fw/services = %q, want %q", ports, want)
			}
			if got, was := read(t, g.Hosts), read(t, plain.Hosts); got != was {
				t.Errorf("fw/hosts = %q, without a gateway %q; the gateway is no host of the open internet", got, was)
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
	with.Gateway = gateway
	both := with
	both.Models = models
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
		"the network on work": {with, join("work"), "service work joins the gateway's network"},
		"the network on work, under its long form": {with, func(m map[string]any) {
			svc(m, "work")["networks"] = map[string]any{GatewayNetwork: map[string]any{}}
		}, "service work joins the gateway's network"},
		"the network on a service": {with, join("postgres"), "service postgres joins the gateway's network"},
		"another external network": {with, func(m map[string]any) {
			networks(m)["outside"] = map[string]any{"external": true, "name": "podman"}
		}, notMade},
		"another name for it": {with, func(m map[string]any) {
			networks(m)[GatewayNetwork] = map[string]any{"external": true, "name": "podman"}
		}, notMade},
		"the model server's name for it": {both, func(m map[string]any) {
			networks(m)[GatewayNetwork] = map[string]any{"external": true, "name": "ygg-models"}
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
			if tc.sp.Gateway != nil && !slices.Contains(networksOf(composeMap(t, g.Compose), "fw"), GatewayNetwork) {
				t.Fatal("control: the firewall does not join the gateway's network")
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
	sp.Gateway = gateway
	refused := func(why string) {
		t.Helper()
		_, err := d.Up(context.Background(), sp)
		if err == nil || !strings.Contains(err.Error(), "the gateway's network ygg-gw-run") {
			t.Errorf("%s: Up() = %v; want a refusal that names the gateway's network", why, err)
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
			t.Errorf("Down removed the gateway's network: %s", line)
		}
	}

	// With a model server too, both networks are inspected.
	d2, log2, both := fakeEngine(t)
	both.Models, both.Gateway = models, gateway
	if _, err := d2.Up(context.Background(), both); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ygg-models", "ygg-gw-run"} {
		if !strings.Contains(logOf(t, log2), "podman network inspect --format {{.Internal}} "+name+"\n") {
			t.Errorf("%s was not inspected:\n%s", name, logOf(t, log2))
		}
	}
}

// The firewall's script is the same with a gateway: the gateway is one more line of its services file.
func TestAGatewayChangesNoScript(t *testing.T) {
	sp := spec("/home/ana/ygg/proj")
	sp.Gateway = gateway
	g, _ := generateIn(t, sp)
	if got := read(t, filepath.Join(filepath.Dir(g.Hosts), "egress.sh")); got != EgressScript {
		t.Error("fw/egress.sh differs with a gateway")
	}
}

// The files in testdata/nogateway are what Generate wrote before a sandbox could join a network that the factory does
// not make (main at 97f2aba), and for the read-only sandbox before it could name several gateways. A spec without a
// gateway still gets them, byte for byte, and the script of the package.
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
			if read(t, filepath.Join(filepath.Dir(g.Hosts), "egress.sh")) != EgressScript {
				t.Error("fw/egress.sh is not the script of the package")
			}
		})
	}
}
