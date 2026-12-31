package sandbox

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/schema"
)

//go:embed assets/Containerfile
var containerfile string

//go:embed assets/Containerfile.factory-stack
var factoryStackFile string

//go:embed assets/managed-settings.json
var managedSettings string

// prototypeVocabularyFile is the name of prototypeVocabulary in the schemas folder.
const prototypeVocabularyFile = "prototype-vocabulary.json"

// Pinned inputs of the factory layer. Each version is at least two weeks old (Phase 3 decision 6),
// and a bump is a reviewed change that moves every image tag.
const (
	NodeImage       = "docker.io/library/node@sha256:efd0ab5780c2d9ab1f0f869571a00d5edb17793bff4cce4a2792e3eb0ffc7562"
	ClaudeCode      = "2.1.284"
	OpenCode        = "1.18.32"
	Pi              = "1.10.0" // @earendil-works/pi-coding-agent; needs Node 22.19.0 or later
	GitleaksVersion = "8.30.1"
	GitleaksSHA256  = "551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb" // gitleaks_8.30.1_linux_x64.tar.gz
	RipgrepVersion  = "15.1.0"                                                           // the version OpenCode would fetch; pi names none
	RipgrepSHA256   = "1c9297be4a084eea7ecaedf93eb03d058d6faae29bbc57ecdaf5063921491599" // ripgrep-15.1.0-x86_64-unknown-linux-musl.tar.gz
	FdVersion       = "10.5.2"                                                           // for pi, which names no version
	FdSHA256        = "7e2d07fa2b8807642aaec67b7e2972a9fbe4db26fcb340a7372392db42b26694" // fd-v10.5.2-x86_64-unknown-linux-musl.tar.gz
	AjvVersion      = "8.20.0"                                                           // ygg-submit's validator
	YAMLVersion     = "2.9.1"                                                            // ygg-submit's reader of an API contract's text (no dependency)
)

// ManagedSettings is the file the work image carries at /etc/claude-code/managed-settings.json: it
// blocks repository hooks and project MCP servers, whatever flags a session gets (spec §6.2), except
// ygg-submit's server, named ygg.
func ManagedSettings() string { return managedSettings }

// ImagesFor returns the tags of the images for a stack layer. The tag is a hash of every input, so
// a new stack, a new pin or a changed Containerfile is a new image, never a silently changed one.
func ImagesFor(stack string) Images {
	digest, err := schemaDigest()
	if err != nil {
		panic("the embedded schemas can't be read: " + err.Error()) // an embedded file system failing is a broken build
	}
	return imagesFor(stack, submitInputs{checkResult: checkResultScript, script: submitScript, ajv: AjvVersion, schemas: digest, pkg: submitPackage, lock: submitLock, pi: Pi, bridge: piBridge, search: searchPins})
}

// searchPins are the pins of rg and fd, which the search tools of OpenCode and pi run.
const searchPins = RipgrepVersion + " " + RipgrepSHA256 + " " + FdVersion + " " + FdSHA256

// submitInputs are what the work image carries for ygg-submit: the script, the pin of its validator and the
// contracts' schemas (as schemaDigest holds them), and ygg-check-result's script. A change to any of them is a new
// image.
type submitInputs struct {
	script, ajv string
	checkResult string // ygg-check-result.mjs
	pkg, lock   string // package.json and package-lock.json of the validator's tree
	pi, bridge  string // the pinned version of pi and pi-bridge.js
	search      string // searchPins
	schemas     []byte
}

func imagesFor(stack string, submit submitInputs) Images {
	h := sha256.New()
	for _, part := range []string{containerfile, managedSettings, NodeImage, ClaudeCode, OpenCode, GitleaksVersion, GitleaksSHA256} {
		fmt.Fprintf(h, "%d:%s\n", len(part), part)
	}
	fw := hex.EncodeToString(h.Sum(nil))[:12]
	// The firewall image holds none of ygg-submit or ygg-check-result, so its tag is fixed above, before the work image's own inputs.
	for _, part := range []string{submit.script, submit.checkResult, submit.ajv, submit.pkg, submit.lock, string(submit.schemas), submit.pi, submit.bridge, submit.search} {
		fmt.Fprintf(h, "%d:%s\n", len(part), part)
	}
	fmt.Fprintf(h, "%d:%s\n", len(stack), stack)
	return Images{Work: "localhost/ygg-work:" + hex.EncodeToString(h.Sum(nil))[:12], Firewall: "localhost/ygg-fw:" + fw}
}

// schemaDigest lists every embedded schema, by name and length-prefixed body, in file-system order.
func schemaDigest() ([]byte, error) {
	var b []byte
	err := fs.WalkDir(schema.SchemaFS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := fs.ReadFile(schema.SchemaFS(), p)
		if err != nil {
			return err
		}
		b = fmt.Appendf(b, "%d:%s\n%d:%s\n", len(p), p, len(body), body)
		return nil
	})
	// The prototype vocabulary is written beside the schemas, so a change to it is a new image as well.
	return fmt.Appendf(b, "%d:%s\n%d:%s\n", len(prototypeVocabularyFile), prototypeVocabularyFile, len(prototypeVocabulary), prototypeVocabulary), err
}

// FactoryStack is the local tag of the stack of a sandbox with no stack: the pinned Node image plus git
// (assets/Containerfile.factory-stack). The tag is a hash of that file and the Node image.
var FactoryStack = factoryStackTag(factoryStackFile, NodeImage)

func factoryStackTag(file, node string) string {
	h := sha256.New()
	for _, part := range []string{file, node} {
		fmt.Fprintf(h, "%d:%s\n", len(part), part)
	}
	return "localhost/ygg-factory-stack:" + hex.EncodeToString(h.Sum(nil))[:12]
}

// FactoryImages returns the images of a sandbox with no stack: the factory layer on FactoryStack. A scratch
// session (design, spec, plan) starts on them; Config.Images holds them for a spec that names no Stack.
func FactoryImages() Images { return ImagesFor(FactoryStack) }

// BuildFactory builds FactoryStack locally from the Node image, pulled once with the isolated auth, then
// the factory layer on it. Like Build, it is for ygg sandbox build alone.
func (d *Driver) BuildFactory(ctx context.Context) (Images, error) {
	if _, err := d.run(ctx, d.Podman, "pull", "-q", "--authfile", filepath.Join(d.auth, "auth.json"), NodeImage); err != nil {
		return Images{}, err
	}
	dir, err := os.MkdirTemp(d.work, "factory-stack-")
	if err != nil {
		return Images{}, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "Containerfile")
	if err := os.WriteFile(file, []byte(factoryStackFile), 0o644); err != nil {
		return Images{}, err
	}
	if _, err := d.run(ctx, d.Podman, "build", "--pull=never", "-t", FactoryStack, "-f", file, "--build-arg", "NODE_IMAGE="+NodeImage, dir); err != nil {
		return Images{}, err
	}
	return d.build(ctx, FactoryStack, true)
}

// Pull fetches one image, which must be pinned by digest, with the isolated registry auth: a service's
// image, which a sandbox's compose file uses without ever pulling it (a run never pulls). Like Build, it
// is for ygg sandbox build alone.
func (d *Driver) Pull(ctx context.Context, image string) error {
	if !gungnir.ValidImage(image) {
		return fmt.Errorf("%q is not an image pinned by digest, so it is not pulled", image)
	}
	_, err := d.run(ctx, d.Podman, "pull", "-q", "--authfile", filepath.Join(d.auth, "auth.json"), image)
	return err
}

// Build pulls the bases by digest, with the isolated auth, and builds the firewall and work images
// for stack. It is the only call that reaches a registry, and ygg sandbox build is the only caller:
// a run never pulls or builds.
func (d *Driver) Build(ctx context.Context, stack string) (Images, error) {
	return d.build(ctx, stack, false)
}

// build is Build; nodePulled says the caller has just pulled the Node image, and may be true only straight
// after pull NodeImage, as in BuildFactory.
func (d *Driver) build(ctx context.Context, stack string, nodePulled bool) (Images, error) {
	imgs := ImagesFor(stack)
	ctxDir, err := os.MkdirTemp(d.work, "build-")
	if err != nil {
		return Images{}, err
	}
	defer os.RemoveAll(ctxDir)
	if err := writeBuildContext(ctxDir); err != nil {
		return Images{}, err
	}
	for _, base := range []string{NodeImage, stack} {
		if base == NodeImage && nodePulled {
			continue
		}
		if base == stack && !gungnir.ValidImage(stack) {
			// A stack built from a realm's context is local (BuildStack): there is nothing to pull.
			if _, err := d.run(ctx, d.Podman, "image", "exists", stack); err != nil {
				return Images{}, fmt.Errorf("%w: %s (build the realm's stack first)", ErrNoImage, stack)
			}
			continue
		}
		if _, err := d.run(ctx, d.Podman, "pull", "-q", "--authfile", filepath.Join(d.auth, "auth.json"), base); err != nil {
			return Images{}, err
		}
	}
	args := func(target, tag string) []string {
		return buildArgs(target, tag, ctxDir, stack)
	}
	for _, b := range []struct{ target, tag string }{{"fw", imgs.Firewall}, {"work", imgs.Work}} {
		if _, err := d.run(ctx, d.Podman, args(b.target, b.tag)...); err != nil {
			return Images{}, err
		}
	}
	return imgs, nil
}

// writeBuildContext writes the files the Containerfile copies into dir.
func writeBuildContext(dir string) error {
	for name, body := range map[string]string{"Containerfile": containerfile, "managed-settings.json": managedSettings, "ygg-submit.mjs": submitScript, "ygg-check-result.mjs": checkResultScript, "pi-bridge.js": piBridge} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "schemas"), 0o755); err != nil {
		return err
	}
	if err := writeSchemas(filepath.Join(dir, "schemas")); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(dir, "submit"), 0o755); err != nil {
		return err
	}
	for name, body := range map[string]string{"package.json": submitPackage, "package-lock.json": submitLock} {
		if err := os.WriteFile(filepath.Join(dir, "submit", name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// buildArgs is the podman build command line of one Containerfile target, built from the context dir.
func buildArgs(target, tag, dir, stack string) []string {
	return []string{"build", "--pull=never", "--target", target, "-t", tag, "-f", filepath.Join(dir, "Containerfile"),
		"--build-arg", "NODE_IMAGE=" + NodeImage, "--build-arg", "STACK_IMAGE=" + stack,
		"--build-arg", "CLAUDE_CODE_VERSION=" + ClaudeCode, "--build-arg", "OPENCODE_VERSION=" + OpenCode, "--build-arg", "PI_VERSION=" + Pi,
		"--build-arg", "GITLEAKS_VERSION=" + GitleaksVersion, "--build-arg", "GITLEAKS_SHA256=" + GitleaksSHA256,
		"--build-arg", "RIPGREP_VERSION=" + RipgrepVersion, "--build-arg", "RIPGREP_SHA256=" + RipgrepSHA256,
		"--build-arg", "FD_VERSION=" + FdVersion, "--build-arg", "FD_SHA256=" + FdSHA256, dir}
}
