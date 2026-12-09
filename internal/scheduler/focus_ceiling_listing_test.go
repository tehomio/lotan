// Whole-tick rows for how a priority-ceiling drain reads the tracker: from the
// tick's one shared listing, and never retired by a listing that failed.
package scheduler

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
)

// ceilingTwo is a world with a P2-ceiling drain on tevel-e1 (one within-ceiling
// bead) and a ceiling-less drain on tevel-e2 (one bead), both ready.
func ceilingTwo(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 4 }))
	ceilingEpic(w, "tevel-e1")
	ceilingEpic(w, "tevel-e2")
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{ceilingBead("tevel-e1.1", 2)}
	w.Beads.ChildrenByParent["tevel-e2"] = []beads.Record{ceilingBead("tevel-e2.1", 2)}
	w.Beads.ReadyBeads = []beads.Record{ceilingBead("tevel-e1.1", 2), ceilingBead("tevel-e2.1", 2)}
	ceilingSet(w, "tevel-e1", ptr(2))
	ceilingSet(w, "tevel-e2", nil)
	return w
}

// TestFocusCeilingTickResolvesEveryDrainFromOneListing pins that a ceiling
// drain's subtrees and blocking edges come from the tick's one shared
// listing, not a listing of their own.
func TestFocusCeilingTickResolvesEveryDrainFromOneListing(t *testing.T) {
	w := ceilingTwo(t)
	counter := &listingCounting{Client: w.S.Beads}
	w.S.Beads = counter

	w.tick()

	if counter.unfinished != 1 || counter.subtree != 0 {
		t.Errorf("Unfinished calls = %d, Subtree calls = %d, want 1 and 0", counter.unfinished, counter.subtree)
	}
	if want := []string{"tevel-e1.1", "tevel-e2.1"}; !slices.Equal(w.Beads.Claimed, want) {
		t.Errorf("claimed = %v, want %v", w.Beads.Claimed, want)
	}
}

// TestFocusCeilingTickFailedListingRetiresNoDrain pins that a failed bd
// listing idles a ceiling drain like any other rather than ending it.
func TestFocusCeilingTickFailedListingRetiresNoDrain(t *testing.T) {
	w := ceilingTwo(t)
	w.S.Beads = &listingCounting{Client: w.S.Beads, unfinishedErr: errs.Beadsf("list failed")}

	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want nothing", w.Beads.Claimed)
	}
	if got := clearedDetails(report); len(got) != 0 {
		t.Errorf("focus-cleared = %q, want no drain ended", got)
	}
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("load board: %v", err)
	}
	if len(board.Focuses) != 2 {
		t.Errorf("board focuses = %+v, want both drains still set", board.Focuses)
	}
}
