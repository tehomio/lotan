// A run.park_labeled journal write that fails after bd added the label: the next tick retries the add
// once, with no second comment.
package scheduler

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
)

// parkLabeledBreakingBeads: the first AddLabel delegates and then swaps the journal for a directory
// (the run.park_labeled write fails); later calls just delegate. Root-proof, like
// firstRemoveBreaksJournalBeads.
type parkLabeledBreakingBeads struct {
	beads.Client
	journalPath string
	saved       *[]byte
	calls       *int
}

func (b parkLabeledBreakingBeads) AddLabel(id, label string) error {
	if err := b.Client.AddLabel(id, label); err != nil {
		return err
	}
	*b.calls++
	if *b.calls > 1 {
		return nil
	}
	data, err := os.ReadFile(b.journalPath)
	if err != nil {
		return err
	}
	*b.saved = data
	if err := os.Remove(b.journalPath); err != nil {
		return err
	}
	return os.Mkdir(b.journalPath, 0o755)
}

func TestParkLabeledJournalFailureRetriesTheAddOnceWithoutASecondComment(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	var saved []byte
	calls := 0
	path := w.Store.JournalPath("tevel-a1")
	w.S.Beads = parkLabeledBreakingBeads{Client: w.Beads, journalPath: path, saved: &saved, calls: &calls}

	_, err := w.tickErr(nil, nil)
	if err == nil || !strings.Contains(err.Error(), events.RunParkLabeled) {
		t.Fatalf("tick error = %v, want the %s write failure", err, events.RunParkLabeled)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	run := w.run("tevel-a1")
	if !run.ParkFlagged || run.ParkLabel != ParkLabel || !run.ParkLabelPending {
		t.Fatalf("run park state = flagged %v label %q pending %v", run.ParkFlagged, run.ParkLabel, run.ParkLabelPending)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunParkLabeled); n != 0 {
		t.Fatalf("run.park_labeled count = %d, want 0", n)
	}

	w.tick()

	if got := w.Beads.LabelsAdded["tevel-a1"]; !slices.Equal(got, []string{ParkLabel, ParkLabel}) {
		t.Errorf("LabelsAdded = %v, want one re-add", got)
	}
	if calls != 2 {
		t.Errorf("AddLabel calls = %d, want 2", calls)
	}
	recs := w.journal("tevel-a1")
	if n := countEvents(recs, events.RunParkLabeled); n != 1 {
		t.Errorf("run.park_labeled count = %d, want 1", n)
	}
	if n := countEvents(recs, events.RunParked); n != 1 {
		t.Errorf("run.parked count = %d, want 1", n)
	}
	if n := len(w.Beads.Comments["tevel-a1"]); n != 1 {
		t.Errorf("comments = %d, want 1", n)
	}
	if w.run("tevel-a1").ParkLabelPending {
		t.Error("label still pending after the retry")
	}

	w.tick()
	if got := len(w.Beads.LabelsAdded["tevel-a1"]); got != 2 {
		t.Errorf("LabelsAdded len = %d after another tick, want 2", got)
	}
	if n := len(w.Beads.Comments["tevel-a1"]); n != 1 {
		t.Errorf("comments = %d after another tick, want 1", n)
	}
}
