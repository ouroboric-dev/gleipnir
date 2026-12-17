package opencode

import (
	"context"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

// stream-compactions.jsonl is a session of opencode 1.18.32 on a local model (spike LX-T16, docs/opencode-compaction-marker.md):
// 24 steps, seven of them the summary of a compaction, each followed by one synthetic text event that carries
// metadata.compaction_continue, and one closing answer with no marker after it.
var compactionPrice = &Price{Input: 1, Output: 1}

func runStream(t *testing.T, stream string) gungnir.Result {
	t.Helper()
	f := &fake{stdout: map[string]string{"run": stream}}
	r, err := newAgent(t, "standard", compactionPrice).Run(context.Background(), task(f, t))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// withoutMarkers drops the marker lines of a stream.
func withoutMarkers(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if !strings.Contains(l, "compaction_continue") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

func TestACompactionIsCountedByItsMarkerAndIsNoTurn(t *testing.T) {
	r := runStream(t, fixture(t, "stream-compactions.jsonl"))
	if r.Usage.Compactions != 7 || r.Usage.Turns != 17 {
		t.Errorf("usage = %+v, want 7 compactions and 17 turns (24 steps less the 7 summaries)", r.Usage)
	}
	if !strings.Contains(r.Output, "Total: 1156") || strings.Contains(r.Output, "## Objective") {
		t.Errorf("the answer is %q, want the closing answer, not a summary", r.Output)
	}
}

func TestAStreamWithoutAMarkerCountsNoCompaction(t *testing.T) {
	// The summary steps now look like closing answers, as any text step with no tool call does.
	r := runStream(t, withoutMarkers(fixture(t, "stream-compactions.jsonl")))
	if r.Usage.Compactions != 0 || r.Usage.Turns != 24 {
		t.Errorf("usage = %+v, want no compactions and 24 turns", r.Usage)
	}
	one := runStream(t, fixture(t, "success.jsonl"))
	if one.Usage.Compactions != 0 || one.Usage.Turns != 1 {
		t.Errorf("a closing answer: usage = %+v, want no compactions and 1 turn", one.Usage)
	}
}

func TestAMarkerAsTheLastEventIsCounted(t *testing.T) {
	lines := strings.Split(fixture(t, "stream-compactions.jsonl"), "\n")
	r := runStream(t, strings.Join(lines[:22], "\n")) // up to the first marker
	if r.Usage.Compactions != 1 || r.Usage.Turns != 3 {
		t.Errorf("usage = %+v, want 1 compaction and 3 turns", r.Usage)
	}
	if strings.Contains(r.Output, "## Objective") {
		t.Errorf("the answer is the summary: %q", r.Output)
	}
}

func TestACompactionStepStillCountsAgainstTheTurnCap(t *testing.T) {
	// The cap counts steps as before: 24 steps at a cap of 24, a session with no submission, is at its cap.
	f := &fake{stdout: map[string]string{"run": fixture(t, "stream-compactions.jsonl")}}
	tk := task(f, t)
	tk.MaxTurns = 24
	tk.Output = "out.json"
	r, _ := newAgent(t, "standard", compactionPrice).Run(context.Background(), tk)
	if r.Failure != gungnir.FailureTurnLimit {
		t.Errorf("Result = %+v, want a turn-limit failure: 17 turns and 7 compactions are 24 steps", r)
	}
}
