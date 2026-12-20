package submit

import (
	"encoding/json"
	"os"
	"testing"
)

// TestTrackerAnswersTheSharedAcceptanceTable runs the table that sandbox/pibridge_test.go also reads, so the tracker
// and the pi bridge agree on what a submit acceptance is.
func TestTrackerAnswersTheSharedAcceptanceTable(t *testing.T) {
	data, err := os.ReadFile("../sandbox/testdata/submit/acceptance/table.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Name     string `json:"name"`
		Contract string `json:"contract"`
		Text     string `json:"text"`
		Accepted bool   `json:"accepted"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("the table holds no row")
	}
	for i, row := range rows {
		if row.Name == "" {
			t.Fatalf("row %d has no name", i)
		}
		t.Run(row.Name, func(t *testing.T) {
			tr := NewTracker(row.Contract)
			tr.Call("a", json.RawMessage(`{"output":{}}`))
			tr.Result("a", row.Text, false)
			if got := tr.Last() != nil; got != row.Accepted {
				t.Errorf("accepted = %v, the table says %v, for %q under %s", got, row.Accepted, row.Text, row.Contract)
			}
		})
	}
}
