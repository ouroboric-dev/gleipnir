// Package sandbox is Gleipnir's devcontainer driver (spec §6): it builds a leaf's hardened
// sandbox from a factory-owned configuration, checks that configuration before every start, and
// runs commands in it through the container engine.
package sandbox

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ouroboric-dev/gungnir/schema"
)

// EgressScript is the firewall sidecar's script. See the comment at its top.
//
//go:embed assets/egress.sh
var EgressScript string

// submitScript is ygg-submit, the stdio MCP server through which a session hands back its typed output
// (change typed-boundaries). The work image carries it at /opt/ygg/bin/ygg-submit.
//
//go:embed assets/ygg-submit.mjs
var submitScript string

// piBridge is the pi extension that gives a pi session ygg-submit's tools. The work image carries it at
// /opt/ygg/lib/pi/pi-bridge.js, and its bytes are an input of the image tag.
//
//go:embed assets/pi-bridge.js
var piBridge string

// checkResultScript is ygg-check-result, which converts a check tool's machine output into a ygg.check/v1 result
// (change typed-boundaries, design section 4). The work image carries it at /opt/ygg/bin/ygg-check-result.
//
//go:embed assets/ygg-check-result.mjs
var checkResultScript string

// prototypeVocabulary is what ygg-submit reads of gungnir's rules of a UI design: the elements and attributes a prototype
// may use, the pictures it may show, the layout classes, the word budgets, the densities, the kinds of state with their
// limits, and the named entities the reader knows. It is generated from gungnir's schema package (go generate ./sandbox),
// and a test fails when it differs from the export, so a stale pin of gungnir fails CI. The work image carries it at
// /opt/ygg/schemas/prototype-vocabulary.json, next to the schemas.
//
//go:generate go run ./internal/vocab/gen -o assets/prototype-vocabulary.json
//go:embed assets/prototype-vocabulary.json
var prototypeVocabulary string

// submitPackage and submitLock pin ygg-submit's validator and everything under it. The work image installs
// them with npm ci, and the tests install the same tree.
//
//go:embed assets/submit/package.json
var submitPackage string

//go:embed assets/submit/package-lock.json
var submitLock string

// modelsContainerfile and modelsEntrypoint build and start the model server's image (local-models spec §3.4): see
// models.go.
//
//go:embed assets/Containerfile.models
var modelsContainerfile string

//go:embed assets/models-entrypoint.sh
var modelsEntrypoint string

// modelGateSource is ygg-modelgate (local-models spec §3.5), the only path from a sandbox to llama-server. The
// image's builder stage builds it from this one file, with the standard library only.
//
//go:embed assets/modelgate/main.go
var modelGateSource string

// glimmerTurboPatches is the vendored glimmer-turbo patch set (assets/glimmer-turbo, see its README):
// the Containerfile applies the .patch files to its pinned llama.cpp commit, in its listed order, and
// their digest is part of the image tag, so a changed patch is a new image, never a silently changed one.
//
//go:embed assets/glimmer-turbo
var glimmerTurboPatches embed.FS

// writeSchemas writes every embedded schema of gungnir into dir, and the prototype vocabulary: the files the work image
// carries at /opt/ygg/schemas, which ygg-submit validates against.
func writeSchemas(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, prototypeVocabularyFile), []byte(prototypeVocabulary), 0o644); err != nil {
		return err
	}
	return fs.WalkDir(schema.SchemaFS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := fs.ReadFile(schema.SchemaFS(), p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, filepath.Base(p)), body, 0o644)
	})
}
