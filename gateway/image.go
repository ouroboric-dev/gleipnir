package gateway

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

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

// Engine is the container engine as Build and Start call it.
type Engine struct {
	Podman string // the client
	// Env is the client's whole environment, such as sandbox.Driver.Env(). Nil gives it none: what the caller's own
	// environment holds, such as a token, never passes to the client or to what it starts.
	Env  []string
	Work string // where Build writes its context
}

func (e Engine) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, e.Podman, args...)
	cmd.Env = append([]string{}, e.Env...)
	// A group of its own: a Ctrl-C at the terminal is for who started it, who ends the gateway in its turn.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
	program                    map[string]string // file name to source
	lists, containerfile, base string
	link                       string // what a test sets at link time; empty in the image of a run
}

// built returns the inputs of the image of a run: what is embedded.
func built() inputs {
	in := inputs{program: map[string]string{}, lists: string(listsFile), containerfile: containerfile, base: goImage}
	names, err := programFiles.ReadDir("program")
	if err != nil {
		panic(err) // a broken build of gleipnir
	}
	for _, n := range names {
		if strings.HasSuffix(n.Name(), "_test.go") {
			continue
		}
		b, err := programFiles.ReadFile("program/" + n.Name())
		if err != nil {
			panic(err)
		}
		in.program[n.Name()] = string(b)
	}
	return in
}

func (in inputs) tag() string {
	h := sha256.New()
	part := func(s string) { _, _ = io.WriteString(h, fmt.Sprintf("%d:%s\n", len(s), s)) }
	part(in.base)
	part(in.containerfile)
	part(in.link)
	part(in.lists)
	for _, name := range slices.Sorted(maps.Keys(in.program)) {
		part(name)
		part(in.program[name])
	}
	return "localhost/ygg-gateway:" + hex.EncodeToString(h.Sum(nil))[:12]
}

// Image returns the tag of the gateway's image of a run. Only Build makes it: a run never builds or pulls it.
func Image() string { return built().tag() }

// Build builds the image of a run and returns its tag. It pulls the builder by its digest.
func Build(ctx context.Context, e Engine) (string, error) { return build(ctx, e, goImage, "") }

func build(ctx context.Context, e Engine, base, link string) (string, error) {
	in := built()
	in.base, in.link = base, link
	if !gungnir.ValidImage(base) {
		return "", fmt.Errorf("the gateway's base %q is not pinned by digest, so it is not pulled", base)
	}
	if _, err := e.run(ctx, "pull", "-q", base); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(e.Work, "gateway-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	files := map[string]string{"Containerfile": in.containerfile, "go.mod": goMod, "lists.json": in.lists}
	maps.Copy(files, in.program)
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			return "", err
		}
	}
	tag := in.tag()
	_, err = e.run(ctx, "build", "--pull=never", "-t", tag, "-f", filepath.Join(dir, "Containerfile"),
		"--build-arg", "BASE="+in.base, "--build-arg", "LINK="+in.link, dir)
	if err != nil {
		return "", err
	}
	return tag, nil
}
