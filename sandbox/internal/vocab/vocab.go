// Package vocab writes what ygg-submit reads of gungnir's prototype rules (spec §4.2): the elements a prototype may use
// with the attributes of each, the attributes every element takes, the pictures it may show, and the named entities the
// XHTML reader knows. The values come from gungnir's schema package, never from a copy, and the file the work image
// carries (assets/prototype-vocabulary.json) is this package's output: a test fails when the two differ.
package vocab

import (
	"encoding/json"
	"encoding/xml"
	"maps"
	"slices"

	"github.com/ouroboric-dev/gungnir/schema"
)

type vocabulary struct {
	Elements   map[string][]string `json:"elements"`   // each element, with the attributes it takes beside the common ones
	Attributes []string            `json:"attributes"` // the attributes every element takes, beside data-* and aria-*
	Images     []string            `json:"images"`     // the values of an img's src
	Entities   []string            `json:"entities"`   // the named entities the reader knows (&name;), sorted
}

// JSON returns the vocabulary as the file ygg-submit reads: indented, keys sorted, ending in a newline.
func JSON() ([]byte, error) {
	v := vocabulary{Elements: map[string][]string{}, Attributes: schema.PrototypeAttributes(), Images: schema.PrototypeImages()}
	for name, attrs := range schema.PrototypeElements() {
		slices.Sort(attrs)
		v.Elements[name] = append([]string{}, attrs...)
	}
	slices.Sort(v.Attributes)
	slices.Sort(v.Images)
	v.Entities = slices.Sorted(maps.Keys(xml.HTMLEntity))
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
