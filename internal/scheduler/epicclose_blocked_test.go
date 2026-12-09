package scheduler

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
)

// The close engine's decision on a finished epic whose status is blocked
// (tevel-gdwbum.14). Status is not a hold: only the labels no-auto and
// needs-human and the OpenSpec change guard hold a finished epic. A blocked
// epic is never a STARTING POINT of either pass (a blocked drain epic is
// skipped, and the default allowed_statuses leaves a blocked epic out of the
// backlog pass), but a finished blocked epic beneath an epic a pass does walk
// is finished like any other and is closed, bottom-up. A person who wants a
// finished epic kept open labels it no-auto.

// TestCloseBacklogEpicsClosesFinishedBlockedSubEpic pins that a childless
// blocked sub-epic beneath an admitted epic is closed, then the admitted epic.
func TestCloseBacklogEpicsClosesFinishedBlockedSubEpic(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{backlogEpic("tevel-a")}, map[string][]beads.Record{
		"tevel-a": {ecEpic("tevel-a.1", beads.WithStatus("blocked"))},
	})

	backlogPass(t, w, model.Board{})

	if want := []string{"tevel-a.1", "tevel-a"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
}

// TestCloseBacklogEpicsLeavesBlockedAdmittedEpic pins that a finished epic
// carrying auto and a served domain, but blocked, is not admitted under the
// default allowed_statuses and so is never closed by the backlog pass.
func TestCloseBacklogEpicsLeavesBlockedAdmittedEpic(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{backlogEpic("tevel-a", beads.WithStatus("blocked"))}, nil)

	backlogPass(t, w, model.Board{})

	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
}

// TestCloseDrainEpicsClosesFinishedBlockedSubEpic pins that a drain closes a
// childless blocked sub-epic and then its finished drain epic.
func TestCloseDrainEpicsClosesFinishedBlockedSubEpic(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-e.1", beads.WithStatus("blocked"))},
	})

	out, _ := ecDrainPass(t, w, ecDrains("tevel-e"))

	if want := []string{"tevel-e.1", "tevel-e"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
	if len(out.held) != 0 || len(out.holds) != 0 {
		t.Errorf("held = %v, holds = %v, want none", out.held, out.holds)
	}
}
