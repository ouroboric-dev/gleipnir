package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ouroboric-dev/gleipnir/sandbox/internal/vocab"
)

// The vocabulary ygg-submit reads comes from gungnir's export, never from a copy: the file in the repository is the
// generator's output, so a pin of gungnir that moved the lists without a regenerated file fails here.
func TestThePrototypeVocabularyIsGungnirsExport(t *testing.T) {
	want, err := vocab.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if prototypeVocabulary != string(want) {
		t.Fatal("assets/prototype-vocabulary.json differs from gungnir's export (schema.PrototypeElements, PrototypeAttributes, PrototypeImages): run go generate ./sandbox")
	}
}

// The work image carries the vocabulary next to the schemas, and a change to it is a new image tag.
func TestTheWorkImageCarriesThePrototypeVocabulary(t *testing.T) {
	dir := t.TempDir()
	if err := writeSchemas(dir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "prototype-vocabulary.json"))
	if err != nil || string(got) != prototypeVocabulary {
		t.Fatalf("the schemas folder holds the vocabulary %q (%v); want the embedded one", got, err)
	}
	digest, err := schemaDigest()
	if err != nil {
		t.Fatal(err)
	}
	old := prototypeVocabulary
	t.Cleanup(func() { prototypeVocabulary = old })
	prototypeVocabulary += " "
	moved, _ := schemaDigest()
	if string(moved) == string(digest) {
		t.Error("the schema digest, which the image tag hashes, ignores the prototype vocabulary")
	}
}
