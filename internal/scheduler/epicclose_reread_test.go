// Whole-tick suite for the fresh re-read the epic close engine makes before
// each close: a plan made from a stale listing never closes an epic that bd
// already shows a child under, and a failed re-read closes nothing.
package scheduler

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

// TestTickBacklogDoesNotCloseReopenedGoalWithLateChild pins the
// reparent-capability-epics race: a just-reopened admitted goal sits in the
// tick's listing with no children, but its capability epic has already been
// reparented under it in bd. The tick must not close it, and once the
// listing catches up the goal stays open.
func TestTickBacklogDoesNotCloseReopenedGoalWithLateChild(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{backlogEpic("tevel-g")}, nil)
	w.Beads.LateChildren["tevel-g"] = []beads.Record{capabilityEpic("tevel-c")}

	report := w.tick()

	if len(w.Beads.Closed) != 0 || len(ecClosedEvents(w)) != 0 {
		t.Fatalf("Closed = %v, want tevel-g left open", w.Beads.Closed)
	}
	if !slices.Contains(w.Beads.ChildrenCalls, "tevel-g") {
		t.Errorf("ChildrenCalls = %v, want tevel-g re-read before its close", w.Beads.ChildrenCalls)
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none: a deferred close is not a failure", report.Errors)
	}

	// The next tick's listing shows the reparented epic under the goal.
	w.Beads.LateChildren = map[string][]beads.Record{}
	w.Beads.ChildrenByParent["tevel-g"] = []beads.Record{ecTask("tevel-c")}
	w.tick()

	if len(w.Beads.Closed) != 0 {
		t.Errorf("tick 2: Closed = %v, want tevel-g still open", w.Beads.Closed)
	}
}

// TestTickBacklogLateChildUnderSubEpicHoldsTheAncestor pins that a deferred
// sub-epic close stops the plan: its admitted parent is not closed over it.
func TestTickBacklogLateChildUnderSubEpicHoldsTheAncestor(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{backlogEpic("tevel-a")}, map[string][]beads.Record{
		"tevel-a": {ecEpic("tevel-s")},
	})
	w.Beads.LateChildren["tevel-s"] = []beads.Record{ecTask("tevel-t")}

	w.tick()

	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want neither tevel-s nor tevel-a closed", w.Beads.Closed)
	}
}

// TestTickDrainLateChildKeepsDrainAndEpicOpen pins that a drain whose epic
// the listing shows empty, but bd already shows a child under, neither
// closes the epic nor ends over it.
func TestTickDrainLateChildKeepsDrainAndEpicOpen(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, nil)
	w.Beads.LateChildren["tevel-e"] = []beads.Record{ecTask("tevel-e.1")}
	ecfDrain(w, "tevel-e")

	report := w.tick()

	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want tevel-e open", w.Beads.Closed)
	}
	if !ecfFocused(report, "tevel-e") {
		t.Errorf("focuses = %v, want the drain kept", report.Focuses)
	}
	if _, ended := ecfClearedReasons(w)["tevel-e"]; ended {
		t.Errorf("the drain ended over an epic still open")
	}
}

// TestTickRereadFailureClosesNothingAndNeverParks pins that a failed fresh
// re-read defers the close with a reported error, is never counted toward
// the park bound, and the close lands on the first tick the re-read works.
func TestTickRereadFailureClosesNothingAndNeverParks(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{backlogEpic("tevel-a")}, nil)
	w.Beads.ChildrenErrors["tevel-a"] = errors.New("boom")

	for tick := 1; tick <= 3; tick++ {
		report := w.tick()
		if len(w.Beads.Closed) != 0 {
			t.Fatalf("tick %d: Closed = %v, want none", tick, w.Beads.Closed)
		}
		if !slices.ContainsFunc(report.Errors, func(e string) bool {
			return strings.HasPrefix(e, "epic tevel-a: cannot re-read its children from bd before closing it (boom)")
		}) {
			t.Errorf("tick %d: errors = %v, want the re-read failure", tick, report.Errors)
		}
	}
	if labels := w.Beads.LabelsAdded["tevel-a"]; slices.Contains(labels, ParkLabel) {
		t.Errorf("labels added = %v, want no %s", labels, ParkLabel)
	}

	delete(w.Beads.ChildrenErrors, "tevel-a")
	w.tick()

	if want := []string{"tevel-a"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
}
