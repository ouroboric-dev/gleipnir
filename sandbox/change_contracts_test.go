package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir/schema"
)

// The change graph's contracts (ygg.proposal/v1 and ygg.delta/v1, change change-graph, CG-T04): ygg-submit accepts and
// refuses what gungnir's schemas and Check methods do. The corpus is gungnir's schema/testdata/changes/{ok,bad}, read
// through the module at the pinned version: a case is <kind>.<name>.json, and a bad case's reason is in reasons.json
// under <kind>-bad.<name>.

// changeDecode is gungnir's verdict on a case of the changes corpus: Decode into the contract's Go type, which runs the
// schema and the Check method.
func changeDecode(t *testing.T, kind string, data []byte) (schema.Contract, error) {
	t.Helper()
	switch kind {
	case "proposal":
		_, err := schema.Decode[schema.Proposal](schema.ContractProposal, data)
		return schema.ContractProposal, err
	case "delta":
		_, err := schema.Decode[schema.Delta](schema.ContractDelta, data)
		return schema.ContractDelta, err
	}
	t.Fatalf("no contract for the kind %q", kind)
	return "", nil
}

func TestTheSessionToolAgreesOnTheChangeContracts(t *testing.T) {
	submitLayout(t)
	corpus := filepath.Join(filepath.Dir(gungnirTestdata(t)), "changes")
	reasons := gungnirReasons(t)
	seen := map[string]int{}
	for _, verdict := range []string{"ok", "bad"} {
		names, err := filepath.Glob(filepath.Join(corpus, verdict, "*.json"))
		if err != nil || len(names) == 0 {
			t.Fatalf("no %s cases in %s: %v", verdict, corpus, err)
		}
		for _, name := range names {
			base := strings.TrimSuffix(filepath.Base(name), ".json")
			kind, label, _ := strings.Cut(base, ".")
			seen[kind+"-"+verdict]++
			t.Run(verdict+"/"+base, func(t *testing.T) {
				data, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				contract, want := changeDecode(t, kind, data)
				if (verdict == "ok") != (want == nil) {
					t.Fatalf("the case is in %s/, and gungnir says %v", verdict, want)
				}
				dir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "out", "d.json"), data, 0o644); err != nil {
					t.Fatal(err)
				}
				got := toolOf(t, serve(t, dir, string(contract), call(1, "check", map[string]any{"file": "out/d.json"}))[1])
				if (want == nil) == got.IsError {
					t.Fatalf("gungnir says %v; ygg-submit says %+v", want, got)
				}
				if want == nil {
					if !strings.Contains(got.text(), "accepted") {
						t.Errorf("accepted, but the text is %q", got.text())
					}
					return
				}
				reason, ok := reasons[kind+"-bad."+label]
				if !ok {
					t.Fatalf("reasons.json has no reason for %s-bad.%s", kind, label)
				}
				if schema.Validate(contract, data) != nil {
					// The schema refuses it: ajv words the reason otherwise, so it is compared at its place.
					if !refusedAt(got.text(), reason) {
						t.Errorf("gungnir's schema refuses the case for %q; ygg-submit refuses it at no place under it: %q", reason, got.text())
					}
				} else if !strings.Contains(got.text(), reason) {
					// A rule of the contract refuses it: the words are gungnir's.
					t.Errorf("gungnir's rule refuses the case for %q; ygg-submit says %q", reason, got.text())
				}
				for _, l := range strings.Split(got.text(), "\n")[1:] {
					if !strings.HasPrefix(l, "/") && !strings.HasPrefix(l, "(document)") {
						t.Errorf("an error line with no pointer: %q", l)
					}
				}
			})
		}
	}
	for _, k := range []string{"proposal-ok", "proposal-bad", "delta-ok", "delta-bad"} {
		if seen[k] == 0 {
			t.Errorf("the corpus holds no %s case", k)
		}
	}
}
