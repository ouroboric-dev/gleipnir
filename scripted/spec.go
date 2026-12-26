package scripted

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ouroboric-dev/gungnir"
	gagent "github.com/ouroboric-dev/gungnir/agent"
	"github.com/ouroboric-dev/gungnir/schema"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// optionsName is absolute: the schema library reads a relative name as a URL from the current folder, whose name may not be one.
const optionsName = "https://github.com/ouroboric-dev/gleipnir/scripted/options.schema.json"

// optionsSchema is the shape of options: for a scripted role: the path of the script, and nothing else.
var optionsSchema = sync.OnceValue(func() *jsonschema.Schema {
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(`{
		"type": "object",
		"properties": {"script": {"type": "string", "minLength": 1}},
		"required": ["script"],
		"additionalProperties": false
	}`))
	if err != nil {
		panic(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(optionsName, doc); err != nil {
		panic(err)
	}
	return c.MustCompile(optionsName)
})

// Spec describes the scripted adapter. It is the one adapter that runs outside a sandbox.
func Spec() gagent.Spec {
	return gagent.Spec{
		Name: "scripted",
		New: func(role schema.Role, env gagent.Env) (gungnir.Agent, error) {
			p, ok := role.Options["script"].(string)
			if !ok || p == "" {
				return nil, fmt.Errorf("scripted: options.script: a scripted role needs the path of its script")
			}
			if !filepath.IsAbs(p) {
				p = filepath.Join(env.ConfigDir, p)
			}
			return Load(p)
		},
		ReadsImages: func(schema.Role) bool { return false },
		Options:     optionsSchema(),
	}
}
