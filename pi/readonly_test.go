package pi

import (
	"slices"
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

func command(t *testing.T, a *Agent, mod func(*gungnir.Task)) (gungnir.Task, []string, map[string]string, error) {
	t.Helper()
	tk := task(&fake{}, t)
	if mod != nil {
		mod(&tk)
	}
	cmd, err := newDriver(a, tk).Command(tk)
	return tk, cmd.Argv, cmd.Env, err
}

func TestReadOnlyToolList(t *testing.T) {
	for _, c := range []struct{ output, want string }{
		{`{"type":"object"}`, "read,grep,find,ls,ygg_submit,ygg_check"},
		{"", "read,grep,find,ls"},
	} {
		_, argv, _, err := command(t, localAgent(t), func(tk *gungnir.Task) { tk.ReadOnly, tk.Output = true, c.output })
		if err != nil {
			t.Fatal(err)
		}
		if got := flagValue(argv, "--tools"); got != c.want {
			t.Errorf("output %q: --tools = %q, want %q", c.output, got, c.want)
		}
	}
}

func TestWritableToolList(t *testing.T) {
	for _, c := range []struct{ output, want string }{
		{`{"type":"object"}`, "read,bash,edit,write,grep,find,ls,ygg_submit,ygg_check"},
		{"", "read,bash,edit,write,grep,find,ls"},
	} {
		_, argv, _, err := command(t, localAgent(t), func(tk *gungnir.Task) { tk.Output = c.output })
		if err != nil {
			t.Fatal(err)
		}
		if got := flagValue(argv, "--tools"); got != c.want {
			t.Errorf("output %q: --tools = %q, want %q", c.output, got, c.want)
		}
	}
}

func TestNoBridgeWithoutAnOutput(t *testing.T) {
	for _, ro := range []bool{false, true} {
		_, argv, env, err := command(t, localAgent(t), func(tk *gungnir.Task) { tk.ReadOnly = ro })
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(argv, "-e") || slices.Contains(argv, bridge) {
			t.Errorf("read-only %v: the bridge is loaded without an output: %v", ro, argv)
		}
		if _, ok := env["YGG_OUTPUT_CONTRACT"]; ok {
			t.Errorf("read-only %v: YGG_OUTPUT_CONTRACT is set without an output", ro)
		}
	}
	_, argv, env, err := command(t, localAgent(t), func(tk *gungnir.Task) { tk.ReadOnly, tk.Output = true, `{}` })
	if err != nil {
		t.Fatal(err)
	}
	if flagValue(argv, "-e") != bridge || env["YGG_OUTPUT_CONTRACT"] != `{}` {
		t.Errorf("a read-only task with an output has no bridge: %v %v", argv, env)
	}
}
