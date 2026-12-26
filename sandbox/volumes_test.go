package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

// volumeEngine is a fake engine that keeps containers and volumes, so a test sees what is left and not only what was called. Each file
// in containers/ is a container: its project, then the volumes that it mounts. Each file in volumes/ is a volume: whether it is unnamed.
// It does what podman's manual says: rm -v takes the unnamed volumes of the container, volume rm refuses one that a container mounts,
// and pod rm takes the containers of the project with their unnamed volumes. STUB_POD is how that goes: "" well, "none" there is no
// pod, "half" it removes the first container alone and fails, "keeps" it leaves the volumes.
const volumeEngine = `#!/bin/sh
echo "podman $*" >> "$STUB_LOG"
cd "$STUB_FAKE" || exit 125
used() { for c in containers/*; do [ -e "$c" ] && grep -qx "$1" "$c" && return 0; done; return 1; }
take() { # a container, and with v its unnamed volumes
  vols=$(sed 1d "containers/$1"); rm "containers/$1"
  [ "$2" = v ] || return 0
  for v in $vols; do [ "$(cat "volumes/$v" 2>/dev/null)" = true ] && ! used "$v" && [ "$STUB_VOLUME_STAYS" != "$v" ] && rm "volumes/$v"; done; return 0
}
of() { for c in containers/*; do [ -e "$c" ] && [ "$(sed -n 1p "$c")" = "$1" ] && basename "$c"; done; return 0; }
case "$1 $2" in
  "pod exists") [ -z "$STUB_POD_EXISTS_EXIT" ] || exit "$STUB_POD_EXISTS_EXIT"; [ "$STUB_POD" != none ]; exit ;;
  "pod rm") for a in "$@"; do pod=$a; done
    for c in $(of "${pod#pod_}"); do
      case "$STUB_POD" in half) take "$c"; echo "cannot remove container" >&2; exit 125 ;; keeps) take "$c" ;; *) take "$c" v ;; esac
    done ;;
  "ps -a") for a in "$@"; do case "$a" in label=com.docker.compose.project=*) of "${a##*=}" ;; esac; done ;;
  "container inspect") [ -z "$STUB_INSPECT_EXIT" ] || exit "$STUB_INSPECT_EXIT"
    shift 4; for c in "$@"; do sed 1d "containers/$c" || exit 125; done ;;
  "volume inspect") format=$4; shift 4; for v in "$@" $STUB_INSPECT_ADDS; do
      echo "$format" | sed "s/{{\.Anonymous}}/$(cat "volumes/$v")/; s/{{\.Name}}/$v/"; done ;;
  "network exists") exit "${STUB_NETWORK_EXISTS_EXIT:-0}" ;;
  "volume exists") [ -e "volumes/$3" ] ;;
  "volume rm") [ "$STUB_VOLUME_STAYS" != "$3" ] || { echo "no space for $3" >&2; exit 125; }
    ! used "$3" || { echo "volume $3 is being used" >&2; exit 2; }; rm "volumes/$3" ;;
  "rm "*) [ -z "$STUB_RM_EXIT" ] || exit "$STUB_RM_EXIT"
    with=; for a in "$@"; do [ "$a" = -v ] && with=v; [ -e "containers/$a" ] && [ "$STUB_RM_LEAVES" != "$a" ] && take "$a" $with; done; exit 0 ;;
esac
`

// volumesOf is a driver on volumeEngine, with a sandbox that has two services: each has an unnamed volume, and one mounts a named volume
// too. Another project has a container with an unnamed volume, and there is one that no container has. left is what is there.
func volumesOf(t *testing.T) (d *Driver, env gungnir.Env, sp gungnir.SandboxSpec, left func(what string) []string) {
	t.Helper()
	d, _, sp = fakeEngine(t)
	env = gungnir.Env{Project: Project(sp), Container: "work"}
	dir := t.TempDir()
	put := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("containers/postgres", env.Project+"\naaa\nkept\n")
	put("containers/s3", env.Project+"\nbbb\n")
	put("containers/work", env.Project+"\n")
	put("containers/other", "ygg-other\nccc\n")
	for name, unnamed := range map[string]string{"aaa": "true", "bbb": "true", "ccc": "true", "ddd": "true", "kept": "false"} {
		put("volumes/"+name, unnamed+"\n")
	}
	t.Setenv("STUB_FAKE", dir)
	d.Podman = filepath.Join(t.TempDir(), "podman")
	if err := os.WriteFile(d.Podman, []byte(volumeEngine), 0o755); err != nil {
		t.Fatal(err)
	}
	return d, env, sp, func(what string) []string {
		t.Helper()
		es, err := os.ReadDir(filepath.Join(dir, what))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range es {
			names = append(names, e.Name())
		}
		return names
	}
}

// what stays of volumesOf when the sandbox is gone: the volumes that are not its own, or have a name.
var notItsOwn = []string{"ccc", "ddd", "kept"}

func TestDownTakesTheUnnamedVolumesOfItsOwnContainers(t *testing.T) {
	for _, c := range []struct {
		name, pod string
		fails     bool
	}{
		{"the pod goes with its containers", "", false},
		{"there is no pod", "none", false},
		{"the pod's removal leaves the volumes", "keeps", false},
		{"the pod's removal fails after one container", "half", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, env, _, left := volumesOf(t)
			t.Setenv("STUB_POD", c.pod)
			if err := d.Down(context.Background(), env); (err != nil) != c.fails {
				t.Errorf("Down() = %v", err)
			}
			if got := left("volumes"); !slices.Equal(got, notItsOwn) {
				t.Errorf("the volumes left are %v, want %v", got, notItsOwn)
			}
			if got := left("containers"); !slices.Equal(got, []string{"other"}) {
				t.Errorf("the containers left are %v", got)
			}
			t.Setenv("STUB_POD", "none")
			if err := d.Down(context.Background(), env); err != nil {
				t.Errorf("Down() a second time = %v", err)
			}
		})
	}
}

// A start that fails is cleaned up through Down, and so is a leftover that ygg doctor finds.
func TestAFailedStartAndALeftoverLeaveNoUnnamedVolume(t *testing.T) {
	d, env, sp, left := volumesOf(t)
	t.Setenv("STUB_POD", "keeps")
	fails := filepath.Join(t.TempDir(), "devcontainer")
	if err := os.WriteFile(fails, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.Devcontainer = fails
	if _, err := d.Up(context.Background(), sp); err == nil {
		t.Fatal("Up() succeeded")
	}
	if got := left("volumes"); !slices.Equal(got, notItsOwn) {
		t.Errorf("after a failed start the volumes are %v, want %v", got, notItsOwn)
	}

	d, env, _, left = volumesOf(t)
	if err := d.StopLeftover(context.Background(), Leftover{Project: env.Project, Container: "work"}); err != nil {
		t.Fatal(err)
	}
	if got := left("volumes"); !slices.Equal(got, notItsOwn) {
		t.Errorf("after StopLeftover the volumes are %v, want %v", got, notItsOwn)
	}
}

// A volume that does not go is named, beside every other error, and the rest is still removed.
func TestDownSaysWhichVolumeStays(t *testing.T) {
	d, env, _, left := volumesOf(t)
	t.Setenv("STUB_POD", "half")
	t.Setenv("STUB_VOLUME_STAYS", "aaa")
	err := d.Down(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "cannot remove container") || !strings.Contains(err.Error(), "volume rm aaa") {
		t.Errorf("Down() = %v, want both the pod and the volume", err)
	}
	if got := left("volumes"); !slices.Equal(got, append([]string{"aaa"}, notItsOwn...)) {
		t.Errorf("the volumes left are %v", got)
	}

	// A container that stays keeps its volume: no force.
	d, env, _, left = volumesOf(t)
	t.Setenv("STUB_POD", "none")
	t.Setenv("STUB_VOLUME_STAYS", "")
	t.Setenv("STUB_RM_EXIT", "125")
	if err := d.Down(context.Background(), env); err == nil || !strings.Contains(err.Error(), "volume aaa is being used") || !strings.Contains(err.Error(), "podman rm -f -v") {
		t.Errorf("Down() = %v, want the containers and the volumes in use", err)
	}
	if got := left("volumes"); len(got) != 5 {
		t.Errorf("the volumes left are %v", got)
	}
}

// When the volumes can't be listed, the containers go all the same, with -v, and the person is told.
func TestDownSaysThatItCannotListTheVolumes(t *testing.T) {
	d, env, _, left := volumesOf(t)
	t.Setenv("STUB_POD", "none")
	t.Setenv("STUB_INSPECT_EXIT", "125")
	if err := d.Down(context.Background(), env); err == nil || !strings.Contains(err.Error(), "unnamed volumes of "+env.Project) {
		t.Errorf("Down() = %v", err)
	}
	if got := left("volumes"); !slices.Equal(got, notItsOwn) {
		t.Errorf("the volumes left are %v, want %v", got, notItsOwn)
	}
}

// podman pod exists ends with 1 for no pod. Any other failure is no answer.
func TestDownSaysThatItCannotTellWhetherThereIsAPod(t *testing.T) {
	d, env, _, left := volumesOf(t)
	t.Setenv("STUB_POD_EXISTS_EXIT", "125")
	if err := d.Down(context.Background(), env); err == nil || !strings.Contains(err.Error(), "pod exists") {
		t.Errorf("Down() = %v", err)
	}
	if got := left("containers"); !slices.Equal(got, []string{"other"}) {
		t.Errorf("the containers left are %v", got)
	}
}

// A caller can tell a volume that stays from every other failure: OnlyVolumesLeft is true when nothing else went wrong.
func TestOnlyVolumesLeft(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		only bool
		says string
	}{
		{"a volume stays", map[string]string{"STUB_POD": "none", "STUB_VOLUME_STAYS": "aaa"}, true, "volume rm aaa"},
		{"the volumes can't be listed", map[string]string{"STUB_POD": "none", "STUB_INSPECT_EXIT": "125"}, true, "can't be listed"},
		{"a volume stays and the pod does too", map[string]string{"STUB_POD": "half", "STUB_VOLUME_STAYS": "aaa"}, false, "volume rm aaa"},
		{"the containers stay with their volumes", map[string]string{"STUB_POD": "none", "STUB_RM_EXIT": "125"}, false, "podman rm -f -v"},
		{"podman says that a container went, and it did not", map[string]string{"STUB_POD": "none", "STUB_RM_LEAVES": "postgres"}, false, "still there"},
		{"the same, and the volumes can't be listed", map[string]string{"STUB_POD": "none", "STUB_INSPECT_EXIT": "125", "STUB_RM_LEAVES": "postgres"}, false, "still there"},
		{"the same, and no volume stays", map[string]string{"STUB_POD": "none", "STUB_RM_LEAVES": "work"}, false, "still there"},
		{"podman can't tell whether there is a network", map[string]string{"STUB_NETWORK_EXISTS_EXIT": "125"}, false, "network exists"},
		{"there is no network", map[string]string{"STUB_NETWORK_EXISTS_EXIT": "1"}, false, ""},
		{"nothing stays", map[string]string{"STUB_POD": "none"}, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, env, _, _ := volumesOf(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			err := d.Down(context.Background(), env)
			if got := OnlyVolumesLeft(err); got != c.only {
				t.Errorf("OnlyVolumesLeft(%v) = %v", err, got)
			}
			if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
				t.Errorf("Down() = %v, want %q", err, c.says)
			}
		})
	}

	left, other := &VolumeLeftError{errors.New("a volume")}, errors.New("another")
	for _, c := range []struct {
		err  error
		only bool
	}{
		{nil, false},
		{other, false},
		{left, true},
		{errors.Join(left, left), true},
		{errors.Join(left, errors.Join(left, other)), false},
		{fmt.Errorf("stopping it: %w", errors.Join(left)), true},
		{fmt.Errorf("stopping it: %w", errors.Join(other, left)), false},
	} {
		if got := OnlyVolumesLeft(c.err); got != c.only {
			t.Errorf("OnlyVolumesLeft(%v) = %v", c.err, got)
		}
	}
}

// Down removes only volumes that it asked for, whatever the answer holds.
func TestDownTakesNoVolumeThatItDidNotAskFor(t *testing.T) {
	d, env, _, left := volumesOf(t)
	t.Setenv("STUB_INSPECT_ADDS", "ddd")
	if err := d.Down(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if got := left("volumes"); !slices.Equal(got, notItsOwn) {
		t.Errorf("the volumes left are %v, want %v", got, notItsOwn)
	}
}
