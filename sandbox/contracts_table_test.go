package sandbox

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir/schema"
)

// contractsTable reads the CONTRACTS table of ygg-submit.mjs: contract id to schema file name.
func contractsTable(t *testing.T) map[string]string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("assets", "ygg-submit.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(src), "const CONTRACTS = {")
	if !ok {
		t.Fatal("ygg-submit.mjs has no CONTRACTS table")
	}
	body, _, ok := strings.Cut(rest, "\n};")
	if !ok {
		t.Fatal("the CONTRACTS table does not end")
	}
	table := map[string]string{}
	for _, m := range regexp.MustCompile(`'([^']+)':\s*'([^']+)'`).FindAllStringSubmatch(body, -1) {
		table[m[1]] = m[2]
	}
	return table
}

// The table of ygg-submit is gungnir's list of contracts, each with its schema file (B-483): a contract that gungnir adds
// and the table lacks fails here, and not in a session that cannot submit.
func TestTheSubmitTableIsTheContractsOfGungnir(t *testing.T) {
	table := contractsTable(t)
	for _, c := range schema.Contracts() {
		file, ok := c.SchemaFile()
		if !ok {
			t.Errorf("gungnir lists %s and embeds no schema for it", c)
			continue
		}
		got, listed := table[string(c)]
		if !listed {
			t.Errorf("gungnir lists %s; the CONTRACTS table of ygg-submit.mjs does not", c)
		} else if got != file {
			t.Errorf("%s: gungnir's schema file is %s, the table says %s", c, file, got)
		}
	}
	listed := map[string]bool{}
	for _, c := range schema.Contracts() {
		listed[string(c)] = true
	}
	for id := range table {
		if !listed[id] {
			t.Errorf("the table lists %s, which gungnir does not", id)
		}
	}
}

// A session of the experiment's retrospective contract submits a document of it (B-483).
func TestASessionOfTheExperimentRetroContractCanSubmit(t *testing.T) {
	submitLayout(t)
	good, err := os.ReadFile(filepath.Join(filepath.Dir(gungnirTestdata(t)), "experiment-retro", "ok", "experiment-retro.noise.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := verdict(t, t.TempDir(), "ygg.experiment-retro/v1", good); got.IsError {
		t.Fatalf("a valid document is refused: %s", got.text())
	}
	if got := verdict(t, t.TempDir(), "ygg.experiment-retro/v1", []byte(`{}`)); !got.IsError {
		t.Fatalf("an empty document is accepted: %s", got.text())
	}
}
