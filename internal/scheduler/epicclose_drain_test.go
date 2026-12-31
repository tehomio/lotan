package scheduler

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// ecDrainPass runs closeDrainEpics on a fresh listing and report, failing the
// test on error.
func ecDrainPass(t *testing.T, w *world, board model.Board) (epicCloseOutcome, *TickReport) {
	t.Helper()
	report := &TickReport{}
	out, err := w.S.closeDrainEpics(board, beads.NewListing(w.Beads), report)
	if err != nil {
		t.Fatalf("closeDrainEpics: %v", err)
	}
	return out, report
}

// TestCloseDrainEpicsClosesFinishedSubEpicNotRoot pins that a drain closes a
// finished sub-epic, attributed to the drain, and keeps an epic with open
// work.
func TestCloseDrainEpicsClosesFinishedSubEpicNotRoot(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-e.1"), ecTask("tevel-e.2")},
	})

	out, report := ecDrainPass(t, w, ecDrains("tevel-e"))

	if want := []string{"tevel-e.1"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
	evs := ecClosedEvents(w)
	if len(evs) != 1 || evs[0].Data[events.EpicClosedFocusEpicKey] != "tevel-e" {
		t.Errorf("epic.closed events = %v, want one with focus_epic tevel-e", evs)
	}
	if _, ok := out.closed["tevel-e.1"]; !ok {
		t.Errorf("out.closed = %v", out.closed)
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v", report.Errors)
	}
}

// TestCloseDrainEpicsClosesFinishedRoot pins that a childless drain epic is
// closed.
func TestCloseDrainEpicsClosesFinishedRoot(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, nil)

	ecDrainPass(t, w, ecDrains("tevel-e"))

	if want := []string{"tevel-e"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
}

// TestCloseDrainEpicsHeldByNoAuto pins that a no-auto sub-epic holds itself
// and its drain epic, and the hold is recorded in plan order.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#An epic labelled no-auto is never closed by the scheduler
func TestCloseDrainEpicsHeldByNoAuto(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-e.1", beads.WithLabels([]any{"no-auto"}))},
	})

	out, _ := ecDrainPass(t, w, ecDrains("tevel-e"))

	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
	if want := []string{"tevel-e.1", "tevel-e"}; !slices.Equal(out.held["tevel-e"], want) {
		t.Errorf("held = %v, want %v", out.held["tevel-e"], want)
	}
}

// TestCloseDrainEpicsCeilingKeepsRootWithAboveCeilingWork pins that a
// ceiling drain closes a finished sub-epic but not its epic while work above
// the ceiling remains.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#A ceiling drain keeps its epic open while work above the ceiling remains
func TestCloseDrainEpicsCeilingKeepsRootWithAboveCeilingWork(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-e.1"), ecTask("tevel-e.2", beads.WithPriority(3))},
	})
	ceiling := 1
	board := model.Board{Focuses: []model.Focus{{Epic: "tevel-e", MaxPriority: &ceiling}}}

	ecDrainPass(t, w, board)

	if want := []string{"tevel-e.1"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
}

// TestCloseDrainEpicsSkipsAbsentAndUnfocusableRoots pins that a drain epic
// missing from the listing, or blocked, is left alone.
func TestCloseDrainEpicsSkipsAbsentAndUnfocusableRoots(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-b", beads.WithStatus("blocked"))}, nil)

	ecDrainPass(t, w, ecDrains("tevel-gone", "tevel-b"))

	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
}

// TestCloseDrainEpicsListingFailureClosesNothing pins that a listing failure
// closes nothing and reports nothing from this pass.
func TestCloseDrainEpicsListingFailureClosesNothing(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, nil)
	w.Beads.ReadError = errors.New("down")

	_, report := ecDrainPass(t, w, ecDrains("tevel-e"))

	if len(w.Beads.Closed) != 0 || len(report.Errors) != 0 {
		t.Errorf("Closed = %v errors = %v, want neither", w.Beads.Closed, report.Errors)
	}
}

// TestCloseDrainEpicsExhaustedReason pins the focus.cleared reason a drain
// gets once a sub-epic's close fails three consecutive passes.
func TestCloseDrainEpicsExhaustedReason(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-s"), ecTask("tevel-e.2")},
	})
	w.Beads.CloseErr["tevel-s"] = errors.New("boom")

	var out epicCloseOutcome
	for range 3 {
		out, _ = ecDrainPass(t, w, ecDrains("tevel-e"))
	}

	want := "closing epic tevel-s failed 3 consecutive times; labelled needs-human"
	if got := out.exhausted["tevel-e"]; got != want {
		t.Errorf("exhausted = %q, want %q", got, want)
	}
}

// TestCloseDrainEpicsHeldByActiveOpenSpecChange pins that the OpenSpec guard
// holds a finished capability epic and its drain epic, with its cause.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#An epic whose OpenSpec change is still active is never closed
func TestCloseDrainEpicsHeldByActiveOpenSpecChange(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-c", beads.WithField("metadata", `{"openspec_change":"foo"}`))},
	})
	w.Runner.Register(lsTreeArgv(w, w.S.Config.Worktree.BaseRef, "foo"), "openspec/changes/foo\n", 0)

	out, _ := ecDrainPass(t, w, ecDrains("tevel-e"))

	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
	if want := []string{"tevel-c", "tevel-e"}; !slices.Equal(out.held["tevel-e"], want) {
		t.Errorf("held = %v, want %v", out.held["tevel-e"], want)
	}
	want := []selection.Hold{{Epic: "tevel-c", Cause: "openspec change foo is still active on origin/main"}}
	if !slices.Equal(out.holds["tevel-e"], want) {
		t.Errorf("holds = %v, want %v", out.holds["tevel-e"], want)
	}
}

// TestCloseDrainEpicsClosesCapabilityEpicOnceArchived pins that an archived
// change (ls-tree prints nothing, exit 0) lets the finished capability epic
// and its drain epic close.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#An epic whose OpenSpec change is still active is never closed
func TestCloseDrainEpicsClosesCapabilityEpicOnceArchived(t *testing.T) {
	w := newDrainsWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-c", beads.WithField("metadata", `{"openspec_change":"foo"}`))},
	})
	w.Runner.Register(lsTreeArgv(w, w.S.Config.Worktree.BaseRef, "foo"), "", 0)

	ecDrainPass(t, w, ecDrains("tevel-e"))

	if want := []string{"tevel-c", "tevel-e"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
}

// TestCloseDrainEpicsGuardReadFailureHolds pins that a failed guard read
// holds the capability epic and reports one error naming the change.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#An epic whose OpenSpec change is still active is never closed
func TestCloseDrainEpicsGuardReadFailureHolds(t *testing.T) {
	w := newDrainsWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-c", beads.WithField("metadata", `{"openspec_change":"foo"}`))},
	})
	ref := w.S.Config.Worktree.BaseRef
	w.Runner.Register(lsTreeArgv(w, ref, "foo"), "", 128)

	_, report := ecDrainPass(t, w, ecDrains("tevel-e"))

	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("errors = %v, want exactly one", report.Errors)
	}
	if want := "epic close: cannot read openspec/changes/foo on " + ref + ": "; !strings.HasPrefix(report.Errors[0], want) {
		t.Errorf("error = %q, want it to start %q", report.Errors[0], want)
	}
}
