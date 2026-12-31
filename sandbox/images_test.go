package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const stackImage = "docker.io/library/golang:1.26.7-bookworm@sha256:e8c859f5632dcfde7b32d2012b4351728f6437930887c2f6a91ea242459e5514"

func TestImageTagsFollowEveryInput(t *testing.T) {
	a, b := ImagesFor(stackImage), ImagesFor(stackImage+"x")
	if a != ImagesFor(stackImage) {
		t.Error("the same inputs gave two tags")
	}
	if a.Work == b.Work {
		t.Error("a different stack kept the work image's tag")
	}
	if a.Firewall != b.Firewall {
		t.Error("the firewall image depends on the stack, which it doesn't hold")
	}
	if !strings.HasPrefix(a.Work, "localhost/ygg-work:") || !strings.HasPrefix(a.Firewall, "localhost/ygg-fw:") {
		t.Errorf("tags = %+v", a)
	}
}

func TestTheFactoryLayerIsPinned(t *testing.T) {
	if !strings.Contains(NodeImage, "@sha256:") || len(GitleaksSHA256) != 64 {
		t.Error("a base image or the gitleaks archive isn't pinned by digest")
	}
	for _, want := range []string{"sha256sum -c", "npm install -g --prefix /opt/ygg", "DISABLE_AUTOUPDATER=1", "AS fw", "AS work", "iptables dnsmasq-base",
		"the stack image needs bash, timeout, git, sh, realpath, head and env"} {
		if !strings.Contains(containerfile, want) {
			t.Errorf("the Containerfile lacks %q", want)
		}
	}
	// The guarded reads of a draft and of a check's result run sh, realpath and head in the work image, and a
	// check's command runs under env.
	for _, tool := range []string{"bash", "timeout", "git", "sh", "realpath", "head", "env"} {
		if !strings.Contains(containerfile, "command -v "+tool+" >/dev/null") {
			t.Errorf("the stack image check does not require %s", tool)
		}
	}
	if strings.Contains(containerfile, "@latest") || strings.Contains(containerfile, "ANTHROPIC_API_KEY") {
		t.Error("the Containerfile uses a floating version or names an API key")
	}
	// --ignore-scripts: no package of the pinned tree runs code of its own at install.
	for _, want := range []string{"npm ci --prefix /opt/ygg/lib/ygg-submit --ignore-scripts ", "COPY submit/ ", "/opt/ygg/bin/ygg-submit", "/opt/ygg/schemas"} {
		if !strings.Contains(containerfile, want) {
			t.Errorf("the Containerfile lacks %q", want)
		}
	}
}

// OpenCode's and pi's search tools run rg and fd. Each comes from an archive of its maker, checked before it is unpacked.
func TestTheSearchToolsArePinned(t *testing.T) {
	const checked = `curl -fsSL -o /tmp/NAME.tgz "https://github.com/URL" \
 && echo "${PIN_SHA256}  /tmp/NAME.tgz" | sha256sum -c - \
 && tar -xzf /tmp/NAME.tgz -C /opt/ygg/bin --strip-components=1 --no-same-owner --wildcards '*/NAME'`
	args := strings.Join(buildArgs("work", "tag", "dir", stackImage), " ")
	for _, c := range []struct{ name, pin, url, version, sum string }{
		{"rg", "RIPGREP", "BurntSushi/ripgrep/releases/download/${RIPGREP_VERSION}/ripgrep-${RIPGREP_VERSION}-x86_64-unknown-linux-musl.tar.gz", RipgrepVersion, RipgrepSHA256},
		{"fd", "FD", "sharkdp/fd/releases/download/v${FD_VERSION}/fd-v${FD_VERSION}-x86_64-unknown-linux-musl.tar.gz", FdVersion, FdSHA256},
	} {
		if want := strings.NewReplacer("NAME", c.name, "URL", c.url, "PIN", c.pin).Replace(checked); !strings.Contains(containerfile, want) {
			t.Errorf("the Containerfile lacks\n%s", want)
		}
		if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(c.version) || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(c.sum) {
			t.Errorf("%s is pinned to %q with the SHA-256 %q", c.name, c.version, c.sum)
		}
		if !strings.Contains(searchPins, c.version+" "+c.sum) {
			t.Errorf("the image's tag does not follow the pin of %s", c.name)
		}
		for _, want := range []string{"--build-arg " + c.pin + "_VERSION=" + c.version + " ", "--build-arg " + c.pin + "_SHA256=" + c.sum + " "} {
			if !strings.Contains(args, want) {
				t.Errorf("the build lacks %q: %s", want, args)
			}
		}
	}
}

func TestTheLockFilePinsAjv(t *testing.T) {
	if !strings.Contains(submitPackage, `"ajv": "`+AjvVersion+`"`) || !strings.Contains(submitLock, `"node_modules/ajv": {`) || !strings.Contains(submitLock, `"version": "`+AjvVersion+`"`) {
		t.Errorf("the package file or the lock file does not pin ajv %s", AjvVersion)
	}
	for name, body := range map[string]string{"package.json": submitPackage, "package-lock.json": submitLock} {
		if !strings.Contains(body, `"name": "ygg-submit-validator"`) || strings.Contains(body, "test-deps") {
			t.Errorf("%s does not name the package ygg-submit-validator", name)
		}
	}
}

// ygg-submit's reader of an API contract's text is the yaml package at an exact version, with no dependency, so the
// image's npm ci installs it and nothing under it, and nothing is fetched when the tool runs.
func TestTheLockFilePinsYAML(t *testing.T) {
	if !strings.Contains(submitPackage, `"yaml": "`+YAMLVersion+`"`) {
		t.Errorf("package.json does not pin yaml %s exactly", YAMLVersion)
	}
	var lock struct {
		Packages map[string]struct {
			Version      string            `json:"version"`
			Resolved     string            `json:"resolved"`
			Integrity    string            `json:"integrity"`
			License      string            `json:"license"`
			Dependencies map[string]string `json:"dependencies"`
		} `json:"packages"`
	}
	if err := json.Unmarshal([]byte(submitLock), &lock); err != nil {
		t.Fatal(err)
	}
	y, ok := lock.Packages["node_modules/yaml"]
	if !ok || y.Version != YAMLVersion || y.License != "ISC" || len(y.Dependencies) != 0 {
		t.Errorf("the lock holds yaml %+v; want %s, ISC, with no dependency", y, YAMLVersion)
	}
	// The tree is ajv with its four dependencies, and yaml: a package more is a change to review, not a refresh.
	want := []string{"node_modules/ajv", "node_modules/fast-deep-equal", "node_modules/fast-uri", "node_modules/json-schema-traverse", "node_modules/require-from-string", "node_modules/yaml"}
	if got := slices.Sorted(maps.Keys(lock.Packages)); !slices.Equal(got, append([]string{""}, want...)) {
		t.Errorf("the lock holds the packages %q; want the root and %q", got, want)
	}
	for name, p := range lock.Packages {
		if name == "" {
			continue
		}
		if !strings.HasPrefix(p.Resolved, "https://registry.npmjs.org/") || !strings.HasPrefix(p.Integrity, "sha512-") {
			t.Errorf("%s is not pinned to the registry with a sha512 integrity: %+v", name, p)
		}
	}
}

func TestTheImageAllowsOnlyOdinsServer(t *testing.T) {
	var ms struct {
		HooksOnly   bool `json:"allowManagedHooksOnly"`
		MCPOnly     bool `json:"allowManagedMcpServersOnly"`
		Allowed     []map[string]any
		Bypass      string          `json:"disableBypassPermissionsMode"`
		AllowedJSON json.RawMessage `json:"allowedMcpServers"`
	}
	if err := json.Unmarshal([]byte(ManagedSettings()), &ms); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(ms.AllowedJSON, &ms.Allowed); err != nil {
		t.Fatal(err)
	}
	// With only the first two keys, a project's .mcp.json server still ran (2026-10-16).
	if !ms.HooksOnly || !ms.MCPOnly || ms.Bypass != "disable" {
		t.Errorf("managed settings = %+v; they must block repo hooks and project MCP servers, and bypass mode", ms)
	}
	// By command, not by name: a name admits any command a leaf's .mcp.json gives it (R22).
	cmd, _ := ms.Allowed[0]["serverCommand"].([]any)
	if len(ms.Allowed) != 1 || len(ms.Allowed[0]) != 1 || len(cmd) != 1 || cmd[0] != "/opt/ygg/bin/ygg-submit" {
		t.Errorf("allowedMcpServers = %v; want exactly [{serverCommand: [/opt/ygg/bin/ygg-submit]}]", ms.Allowed)
	}
	var keys map[string]any
	if err := json.Unmarshal([]byte(ManagedSettings()), &keys); err != nil || len(keys) != 4 {
		t.Errorf("managed settings hold %v, %v; want the four keys they held, and no other", keys, err)
	}
}

func TestTheImageTagFollowsTheSubmitToolAndItsSchemas(t *testing.T) {
	same := func() submitInputs {
		return submitInputs{checkResult: checkResultScript, script: submitScript, ajv: AjvVersion, schemas: schemaBytes(t), pkg: submitPackage, lock: submitLock, pi: Pi, bridge: piBridge, search: searchPins}
	}
	base := imagesFor(stackImage, same())
	if base != ImagesFor(stackImage) {
		t.Fatal("ImagesFor does not hash the embedded script, the ajv pin, the lock file and the schemas")
	}
	for name, edit := range map[string]func(*submitInputs){
		"the script":            func(in *submitInputs) { in.script += "\n" },
		"the check-result tool": func(in *submitInputs) { in.checkResult += "\n" },
		"the ajv pin":           func(in *submitInputs) { in.ajv += "1" },
		"a schema":              func(in *submitInputs) { in.schemas = append(in.schemas, "{}"...) },
		"the lock file":         func(in *submitInputs) { in.lock += " " },
		"package.json":          func(in *submitInputs) { in.pkg += " " },
		"the pi pin":            func(in *submitInputs) { in.pi += "1" },
		"the pi bridge":         func(in *submitInputs) { in.bridge += "\n" },
		"the pins of rg and fd": func(in *submitInputs) { in.search += "1" },
	} {
		in := same()
		edit(&in)
		got := imagesFor(stackImage, in)
		if got.Work == base.Work {
			t.Errorf("a changed %s kept the work image's tag", name)
		}
		if got.Firewall != base.Firewall {
			t.Errorf("a changed %s moved the firewall image, which holds none of it", name)
		}
	}
}

func schemaBytes(t *testing.T) []byte {
	t.Helper()
	b, err := schemaDigest()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBuildPullsWithIsolatedAuthThenBuildsNeverPulling(t *testing.T) {
	d, log, _ := fakeEngine(t)
	imgs, err := d.Build(context.Background(), stackImage)
	if err != nil {
		t.Fatal(err)
	}
	got := logOf(t, log)
	for _, want := range []string{"podman pull -q --authfile " + d.auth + "/auth.json " + NodeImage, "podman pull -q --authfile " + d.auth + "/auth.json " + stackImage,
		"--pull=never --target fw -t " + imgs.Firewall, "--pull=never --target work -t " + imgs.Work, "STACK_IMAGE=" + stackImage} {
		if !strings.Contains(got, want) {
			t.Errorf("the engine calls lack %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "podman pull") > strings.Index(got, "podman build") {
		t.Error("a build ran before the pulls")
	}
}

const builtStack = "localhost/ygg-stack-midgard-react:0123456789ab"

func TestBuildStartsFromABuiltStackWithoutPullingIt(t *testing.T) {
	d, log, _ := fakeEngine(t)
	imgs, err := d.Build(context.Background(), builtStack)
	if err != nil {
		t.Fatal(err)
	}
	got := logOf(t, log)
	if strings.Contains(got, "podman pull -q --authfile "+d.auth+"/auth.json "+builtStack) {
		t.Errorf("a stack built here was pulled from a registry:\n%s", got)
	}
	for _, want := range []string{"podman image exists " + builtStack, "podman pull -q --authfile " + d.auth + "/auth.json " + NodeImage,
		"STACK_IMAGE=" + builtStack, "--pull=never --target work -t " + imgs.Work} {
		if !strings.Contains(got, want) {
			t.Errorf("the engine calls lack %q:\n%s", want, got)
		}
	}
}

func TestBuildRefusesABuiltStackThatWasNotBuilt(t *testing.T) {
	d, log, _ := fakeEngine(t)
	t.Setenv("STUB_MISSING", builtStack)
	if _, err := d.Build(context.Background(), builtStack); !errors.Is(err, ErrNoImage) || !strings.Contains(err.Error(), builtStack) {
		t.Errorf("Build() = %v; want ErrNoImage naming the stack", err)
	}
	if got := logOf(t, log); strings.Contains(got, "podman build") {
		t.Errorf("the layers were built on a stack that is missing:\n%s", got)
	}
}

func TestBuildFactoryBuildsTheFactoryStackThenTheLayerAndPullsTheNodeImageOnce(t *testing.T) {
	d, log, _ := fakeEngine(t)
	imgs, err := d.BuildFactory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if imgs != FactoryImages() {
		t.Errorf("BuildFactory() = %+v, want %+v", imgs, FactoryImages())
	}
	got := logOf(t, log)
	if n := strings.Count(got, "podman pull -q --authfile "+d.auth+"/auth.json "+NodeImage); n != 1 {
		t.Errorf("the Node image was pulled %d times, want once:\n%s", n, got)
	}
	for _, want := range []string{"podman build --pull=never -t " + FactoryStack, "--build-arg NODE_IMAGE=" + NodeImage,
		"podman image exists " + FactoryStack, "--pull=never --target fw -t " + FactoryImages().Firewall, "--pull=never --target work -t " + FactoryImages().Work,
		"STACK_IMAGE=" + FactoryStack} {
		if !strings.Contains(got, want) {
			t.Errorf("the engine calls lack %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "-t "+FactoryStack) > strings.Index(got, "--target fw") {
		t.Error("the factory layer was built before the factory stack")
	}
}

func TestTheFactoryStackTagFollowsItsFileAndTheNodeImage(t *testing.T) {
	if !strings.HasPrefix(FactoryStack, "localhost/ygg-factory-stack:") || len(FactoryStack) != len("localhost/ygg-factory-stack:")+12 {
		t.Errorf("FactoryStack = %q", FactoryStack)
	}
	if !strings.Contains(factoryStackFile, "install -y --no-install-recommends git") || !strings.Contains(factoryStackFile, "ARG NODE_IMAGE") {
		t.Error("the factory stack file does not install git on the Node image argument")
	}
	if factoryStackTag(factoryStackFile, NodeImage) != FactoryStack || factoryStackTag(factoryStackFile+"x", NodeImage) == FactoryStack ||
		factoryStackTag(factoryStackFile, NodeImage+"x") == FactoryStack {
		t.Error("the tag does not follow the file and the Node image")
	}
	if FactoryImages().Work == ImagesFor(NodeImage).Work {
		t.Error("the factory images are still on the bare Node image")
	}
}

// The two tools name their interpreter by the path the image installs it at, so a check script that fixes its own PATH
// (helheim-go's does, to keep an agent's go from coming first) still runs them. The Containerfile, the two first lines
// and the links must agree.
func TestTheToolsNameTheNodeTheImageInstalls(t *testing.T) {
	m := regexp.MustCompile(`cp /usr/local/bin/node (/opt/ygg/bin/node)\b`).FindStringSubmatch(containerfile)
	if m == nil {
		t.Fatal("the Containerfile does not copy node to a path under /opt/ygg/bin")
	}
	want := "#!" + m[1]
	for name, src := range map[string]string{"ygg-submit.mjs": submitScript, "ygg-check-result.mjs": checkResultScript} {
		if first, _, _ := strings.Cut(src, "\n"); first != want {
			t.Errorf("%s starts with %q, want %q", name, first, want)
		}
	}
	// The tools stage installs node and both tools under /opt/ygg/bin, and the work stage takes all of /opt/ygg.
	if !strings.Contains(containerfile, "COPY --from=tools /opt/ygg /opt/ygg") {
		t.Error("the work stage does not copy /opt/ygg from the tools stage")
	}
	for _, tool := range []string{"ygg-submit", "ygg-check-result"} {
		for _, want := range []string{
			"COPY " + tool + ".mjs /opt/ygg/bin/" + tool + ".mjs",
			"ln -s " + tool + ".mjs /opt/ygg/bin/" + tool,
		} {
			if !strings.Contains(containerfile, want) {
				t.Errorf("the Containerfile lacks %q, so the name %s does not resolve to the script", want, tool)
			}
		}
	}
}

func TestPiVersionIsPinnedExactly(t *testing.T) {
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(Pi) {
		t.Errorf("Pi = %q, want a full x.y.z", Pi)
	}
}

func TestPiMovesTheImageTag(t *testing.T) {
	in := submitInputs{checkResult: checkResultScript, script: submitScript, ajv: AjvVersion, schemas: schemaBytes(t), pkg: submitPackage, lock: submitLock, pi: Pi, bridge: piBridge, search: searchPins}
	base := imagesFor(stackImage, in)
	if base != ImagesFor(stackImage) {
		t.Fatal("ImagesFor does not hash Pi and the bridge")
	}
	in.pi = "0.0.1"
	if got := imagesFor(stackImage, in); got.Work == base.Work || got.Firewall != base.Firewall {
		t.Error("a changed Pi did not move only the work image's tag")
	}
}

func TestBridgeMovesTheImageTag(t *testing.T) {
	in := submitInputs{checkResult: checkResultScript, script: submitScript, ajv: AjvVersion, schemas: schemaBytes(t), pkg: submitPackage, lock: submitLock, pi: Pi, bridge: piBridge, search: searchPins}
	base := imagesFor(stackImage, in)
	in.bridge += "\n"
	if got := imagesFor(stackImage, in); got.Work == base.Work || got.Firewall != base.Firewall {
		t.Error("a changed bridge did not move only the work image's tag")
	}
}

func TestContainerfileInstallsPiWithoutScripts(t *testing.T) {
	for _, want := range []string{"ARG PI_VERSION", "@earendil-works/pi-coding-agent@${PI_VERSION}", "--ignore-scripts",
		"COPY pi-bridge.js /opt/ygg/lib/pi/pi-bridge.js"} {
		if !strings.Contains(containerfile, want) {
			t.Errorf("the Containerfile lacks %q", want)
		}
	}
	// The install that names pi carries --ignore-scripts in its own RUN, and cleans the npm cache.
	i := strings.Index(containerfile, "pi-coding-agent@${PI_VERSION}")
	if i < 0 {
		t.Fatal("no install of pi")
	}
	start := strings.LastIndex(containerfile[:i], "RUN ")
	run, _, _ := strings.Cut(containerfile[start:], "\n\n")
	for _, want := range []string{"npm install -g --prefix /opt/ygg", "--ignore-scripts", "npm cache clean --force"} {
		if !strings.Contains(run, want) {
			t.Errorf("the pi install lacks %q: %q", want, run)
		}
	}
}
