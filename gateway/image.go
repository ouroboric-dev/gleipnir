package gateway

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ouroboric-dev/gungnir"
)

// The gateway's image (R14 of change credential-gateway-claude-code). It is built from the sources that are embedded
// here: the program of the folder program, the lists and the Containerfile. Its tag is a hash of every input.

//go:embed program/*.go
var programFiles embed.FS

//go:embed Containerfile
var containerfile string

// goImage is the builder. The image of a run holds nothing of it but its certificates of the public authorities.
const goImage = "docker.io/library/golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff"

const goMod = "module ygg-gateway\n\ngo 1.26.0\n"

// Engine is the container engine as Build and Start call it. The errors of Build, Start, Address and Remove hold the
// engine's text.
type Engine struct {
	Podman string // the client
	// Env is the client's whole environment, such as sandbox.Driver.Env(): what else the caller's own environment holds,
	// such as a token, never passes to the client or to what it starts. It names the engine in CONTAINER_HOST.
	Env  []string
	Work string // where Build writes its context
}

// check refuses an Env that names no engine: podman would then act on its own default one.
func (e Engine) check() error {
	if !slices.ContainsFunc(e.Env, func(v string) bool {
		host, ok := strings.CutPrefix(v, "CONTAINER_HOST=")
		return ok && host != ""
	}) {
		return errors.New("the gateway needs an engine: its environment has no CONTAINER_HOST")
	}
	return nil
}

func (e Engine) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, e.Podman, args...)
	cmd.Env = append([]string{}, e.Env...)
	// A group of its own: a Ctrl-C at the terminal is for who started it, who ends the gateway in its turn.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Once the client is killed or has ended, what it left behind may still hold its output open: the wait for that ends.
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

func (e Engine) run(ctx context.Context, args ...string) (string, error) {
	cmd := e.command(ctx, args...)
	stderr := &tail{}
	cmd.Stderr = stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", filepath.Base(e.Podman), args[0], err, strings.TrimSpace(string(stderr.b)))
	}
	return strings.TrimSpace(string(out)), nil
}

type inputs struct {
	program, lists             map[string]string // file name to source
	gomod, containerfile, base string
	link                       string // what a test sets at link time; empty in the image of a run
}

// built returns the inputs of the image of a run: what is embedded.
func built() inputs {
	in := inputs{program: embedded(programFiles, "program"), gomod: goMod, base: goImage, lists: listFiles(), containerfile: containerfile}
	maps.DeleteFunc(in.program, func(name, _ string) bool { return strings.HasSuffix(name, "_test.go") })
	return in
}

// embedded returns the files of a folder of files by name.
func embedded(files embed.FS, folder string) map[string]string {
	names, err := files.ReadDir(folder)
	if err != nil {
		panic(err) // a broken build of gleipnir
	}
	out := map[string]string{}
	for _, n := range names {
		b, err := files.ReadFile(folder + "/" + n.Name())
		if err != nil {
			panic(err)
		}
		out[n.Name()] = string(b)
	}
	return out
}

func (in inputs) tag() string {
	h := sha256.New()
	part := func(s string) { _, _ = io.WriteString(h, fmt.Sprintf("%d:%s\n", len(s), s)) }
	part(in.base)
	part(in.gomod)
	part(in.containerfile)
	part(in.link)
	for _, files := range []map[string]string{in.lists, in.program} {
		part(strconv.Itoa(len(files)))
		for _, name := range slices.Sorted(maps.Keys(files)) {
			part(name)
			part(files[name])
		}
	}
	return "localhost/ygg-gateway:" + hex.EncodeToString(h.Sum(nil))[:12]
}

// Image returns the tag of the gateway's image of a run. Only Build makes it: a run never builds or pulls it.
func Image() string { return built().tag() }

// Build builds the image of a run and returns its tag. It pulls the builder by its digest.
func Build(ctx context.Context, e Engine) (string, error) { return build(ctx, e, built()) }

func build(ctx context.Context, e Engine, in inputs) (string, error) {
	if err := e.check(); err != nil {
		return "", err
	}
	if !gungnir.ValidImage(in.base) {
		return "", fmt.Errorf("the gateway's base %q is not pinned by digest, so it is not pulled", in.base)
	}
	if _, err := e.run(ctx, "pull", "-q", in.base); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(e.Work, "gateway-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	files := map[string]string{"Containerfile": in.containerfile, "go.mod": in.gomod}
	maps.Copy(files, in.program)
	if err := os.Mkdir(filepath.Join(dir, "lists"), 0o755); err != nil {
		return "", err
	}
	for name, body := range in.lists {
		files["lists/"+name] = body
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			return "", err
		}
	}
	tag := in.tag()
	// The build has no network, and leaves no image of its stages behind.
	_, err = e.run(ctx, "build", "--pull=never", "--network=none", "--layers=false", "-t", tag, "-f", filepath.Join(dir, "Containerfile"),
		"--build-arg", "BASE="+in.base, "--build-arg", "LINK="+in.link, dir)
	if err != nil {
		return "", err
	}
	return tag, nil
}
