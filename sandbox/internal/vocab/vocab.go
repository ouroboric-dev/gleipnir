// Package vocab writes what ygg-submit reads of gungnir's rules of a UI design (spec §4.2): the elements a prototype may
// use with the attributes of each, the attributes every element takes, the pictures it may show with the files of dark
// mode it must not name, the layout classes, the two word budgets, the densities and the kinds of state with their
// limits, and the named entities the XHTML reader knows with the character of each. The values come from gungnir's schema
// package, never from a copy, and the file the work image carries (assets/prototype-vocabulary.json) is this package's
// output: a test fails when the two differ.
package vocab

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"slices"

	"github.com/ouroboric-dev/gungnir/schema"
)

type vocabulary struct {
	Elements   map[string][]string `json:"elements"`    // each element, with the attributes it takes beside the common ones
	Attributes []string            `json:"attributes"`  // the attributes every element takes, beside data-* and aria-*
	Images     []string            `json:"images"`      // the values of an img's src, in the order gungnir's reason lists them
	DarkImages map[string]string   `json:"dark_images"` // each file of dark mode a prototype must not name, with the file to name
	PageClass  string              `json:"page_class"`  // the class of the page frame
	GapClasses []string            `json:"gap_classes"` // the classes whose element takes data-gap, in the order of the reason

	MaxParagraphWords int `json:"max_paragraph_words"` // the most words of a paragraph
	MaxPrototypeWords int `json:"max_prototype_words"` // the most words of a prototype

	Densities        []string `json:"densities"`          // the densities of a screen's brief, in the order of the reason
	FailureKind      string   `json:"failure_kind"`       // the kind of a state the specification names
	DesignKinds      []string `json:"design_kinds"`       // the other kinds of state, in the order of the reason
	MaxFailureStates int      `json:"max_failure_states"` // the most failure states of a screen
	MaxDesignStates  int      `json:"max_design_states"`  // the most states of the other kinds of a screen

	Entities map[string]rune `json:"entities"` // the named entities the reader knows (&name;), each with the code point it stands for
}

// JSON returns the vocabulary as the file ygg-submit reads: indented, the keys of each object sorted, ending in a
// newline. A list that a reason of gungnir's reads out keeps gungnir's order.
func JSON() ([]byte, error) {
	layout := schema.LayoutClasses() // the page frame first, then the classes that take data-gap
	v := vocabulary{
		Elements: map[string][]string{}, Attributes: schema.PrototypeAttributes(), Images: schema.PrototypeImages(), DarkImages: map[string]string{},
		PageClass: layout[0], GapClasses: layout[1:],
		MaxParagraphWords: schema.MaxParagraphWords, MaxPrototypeWords: schema.MaxPrototypeWords,
		Densities: schema.Densities(), FailureKind: schema.StateFailure, MaxFailureStates: schema.MaxStates, MaxDesignStates: schema.MaxDesignStates,
		Entities: map[string]rune{},
	}
	for name, text := range xml.HTMLEntity {
		r := []rune(text)
		if len(r) != 1 {
			return nil, fmt.Errorf("the entity &%s; stands for %d characters, and the file holds one code point for each", name, len(r))
		}
		v.Entities[name] = r[0]
	}
	for name, attrs := range schema.PrototypeElements() {
		slices.Sort(attrs)
		v.Elements[name] = append([]string{}, attrs...)
	}
	slices.Sort(v.Attributes)
	for _, light := range v.Images {
		if dark := schema.DarkImage(light); dark != "" {
			v.DarkImages[dark] = light
		}
	}
	for _, kind := range schema.StateKinds() {
		if kind != schema.StateFailure {
			v.DesignKinds = append(v.DesignKinds, kind)
		}
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
