package scheduler

import (
	"os"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// TestRefreshBlockersKeepsABeadClosedOffWorkflowRunBlocked is at-5 across
// ticks: a run whose pull request is first seen merged with its bead already
// closed is parked off-workflow, and refreshBlockers must not retract that
// block as "the bead closed" on a later tick — the run stays blocked,
// active and unarchived, with no run.summary or run.reaped, until a human
// clears it.
func TestRefreshBlockersKeepsABeadClosedOffWorkflowRunBlocked(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	owShowPR(t, w, "tevel-a1", 86, model.PrMerged)
	w.Beads.WorkerCloses("tevel-a1")

	w.tick()
	for i := 0; i < 3; i++ {
		report := w.tick()
		if hasAction(report, "unblocked") || hasAction(report, "archived") {
			t.Fatalf("tick %d retracted or archived the held run: %v", i+2, report.Actions)
		}
	}

	run := w.run("tevel-a1")
	if !run.Blocked || !run.OffWorkflowParked || !run.Active() {
		t.Errorf("Blocked=%v OffWorkflowParked=%v Active=%v, want all true while the block stands",
			run.Blocked, run.OffWorkflowParked, run.Active())
	}
	for _, kind := range []string{events.RunUnblocked, events.RunSummary, events.RunReaped} {
		if n := len(owEvents(w, "tevel-a1", kind)); n != 0 {
			t.Errorf("%s records = %d, want none while the off-workflow block stands", kind, n)
		}
	}
	if _, err := os.Stat(w.S.Config.RunDir("tevel-a1")); err != nil {
		t.Errorf("the run directory is gone (archived?): %v", err)
	}

	w.record("tevel-a1", events.RunUnblocked, map[string]any{}, events.ActorHuman)
	report := w.tick()
	if !hasAction(report, "archived") {
		t.Errorf("not archived after the human unblock: actions=%v errors=%v", report.Actions, report.Errors)
	}
}

// owAssertHeld checks that runID still wears its off-workflow hold: blocked,
// OffWorkflowParked, naming no dependency, with no scheduler run.unblocked,
// run.summary or run.reaped journaled and exactly the one run.blocked the
// off-workflow park recorded after the pull request was first seen.
func owAssertHeld(t *testing.T, w *world, runID string, blockedBefore int) {
	t.Helper()
	run := w.run(runID)
	if !run.Blocked || !run.OffWorkflowParked || len(run.BlockedBy) != 0 {
		t.Errorf("Blocked=%v OffWorkflowParked=%v BlockedBy=%v, want the unnamed off-workflow hold to stand",
			run.Blocked, run.OffWorkflowParked, run.BlockedBy)
	}
	for _, kind := range []string{events.RunUnblocked, events.RunSummary, events.RunReaped} {
		if n := len(owEvents(w, runID, kind)); n != 0 {
			t.Errorf("%s records = %d, want none while the off-workflow block stands", kind, n)
		}
	}
	if n := len(owEvents(w, runID, events.RunBlocked)); n != blockedBefore+1 {
		t.Errorf("run.blocked records = %d, want %d (only the off-workflow park added one)", n, blockedBefore+1)
	}
}

// TestRefreshBlockersKeepsAnOpenBeadOffWorkflowHoldThroughADependency is the
// open-bead case: after the off-workflow park, a dependency that appears and
// then closes over several ticks must neither replace the hold with a named
// dependency block nor retract it — and once the bead closes, the run is
// still neither summarised nor reaped.
func TestRefreshBlockersKeepsAnOpenBeadOffWorkflowHoldThroughADependency(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	owShowPR(t, w, "tevel-a1", 87, model.PrMerged)
	w.tick()
	if run := w.run("tevel-a1"); !offWorkflowHeld(run) || run.BeadClosed {
		t.Fatalf("fixture: want an open-bead off-workflow hold, got Blocked=%v OffWorkflowParked=%v BeadClosed=%v",
			run.Blocked, run.OffWorkflowParked, run.BeadClosed)
	}

	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-z"}
	for i := 0; i < 3; i++ {
		if report := w.tick(); hasAction(report, "unblocked") || hasAction(report, "archived") {
			t.Fatalf("dependency tick %d retracted or archived the held run: %v", i+1, report.Actions)
		}
	}
	delete(w.Beads.BlockersByBead, "tevel-a1")
	for i := 0; i < 3; i++ {
		if report := w.tick(); hasAction(report, "unblocked") || hasAction(report, "archived") {
			t.Fatalf("cleared-dependency tick %d retracted or archived the held run: %v", i+1, report.Actions)
		}
	}
	owAssertHeld(t, w, "tevel-a1", 0)

	w.Beads.WorkerCloses("tevel-a1")
	for i := 0; i < 2; i++ {
		w.tick()
	}
	if !w.run("tevel-a1").BeadClosed {
		t.Fatalf("fixture: the bead never closed")
	}
	owAssertHeld(t, w, "tevel-a1", 0)
}

// TestRefreshBlockersKeepsAnOffWorkflowHoldOverADependencyPresentAtPark is
// the case where the dependency already stands when the off-workflow park
// fires: the park's unnamed block must not be replaced by the dependency's
// named one, nor retracted when the dependency closes.
func TestRefreshBlockersKeepsAnOffWorkflowHoldOverADependencyPresentAtPark(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-z"}
	w.tick()
	if run := w.run("tevel-a1"); !run.Blocked || len(run.BlockedBy) != 1 || run.OffWorkflowParked {
		t.Fatalf("fixture: want a named dependency block before the park, got Blocked=%v BlockedBy=%v OffWorkflowParked=%v",
			run.Blocked, run.BlockedBy, run.OffWorkflowParked)
	}
	before := len(owEvents(w, "tevel-a1", events.RunBlocked))

	owShowPR(t, w, "tevel-a1", 88, model.PrMerged)
	w.tick()
	if run := w.run("tevel-a1"); !offWorkflowHeld(run) {
		t.Fatalf("fixture: the off-workflow park never fired over the dependency: Blocked=%v OffWorkflowParked=%v",
			run.Blocked, run.OffWorkflowParked)
	}
	for i := 0; i < 3; i++ {
		w.tick()
	}
	delete(w.Beads.BlockersByBead, "tevel-a1")
	for i := 0; i < 3; i++ {
		if report := w.tick(); hasAction(report, "unblocked") || hasAction(report, "archived") {
			t.Fatalf("cleared-dependency tick %d retracted or archived the held run: %v", i+1, report.Actions)
		}
	}
	owAssertHeld(t, w, "tevel-a1", before)
}

// TestRefreshBlockersResumesAfterAHumanClearsAnOffWorkflowHold: once a person
// journals run.unblocked, ordinary dependency refresh resumes — a dependency
// is blocked on by name and retracted when it closes — and the run is reaped
// once its bead closes.
func TestRefreshBlockersResumesAfterAHumanClearsAnOffWorkflowHold(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	owShowPR(t, w, "tevel-a1", 89, model.PrMerged)
	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-z"}
	w.tick()
	w.tick()
	if run := w.run("tevel-a1"); !offWorkflowHeld(run) {
		t.Fatalf("fixture: want an off-workflow hold, got Blocked=%v OffWorkflowParked=%v",
			run.Blocked, run.OffWorkflowParked)
	}

	w.record("tevel-a1", events.RunUnblocked, map[string]any{}, events.ActorHuman)
	w.tick()
	if run := w.run("tevel-a1"); !run.Blocked || !slices.Equal(run.BlockedBy, []string{"tevel-z"}) {
		t.Fatalf("after the human unblock: Blocked=%v BlockedBy=%v, want a named block on tevel-z",
			run.Blocked, run.BlockedBy)
	}

	delete(w.Beads.BlockersByBead, "tevel-a1")
	if report := w.tick(); !hasAction(report, "unblocked") {
		t.Fatalf("the dependency block was not retracted: %v", report.Actions)
	}
	if w.run("tevel-a1").Blocked {
		t.Fatalf("still blocked after the dependency closed")
	}

	w.Beads.WorkerCloses("tevel-a1")
	archived := false
	for i := 0; i < 3 && !archived; i++ {
		archived = hasAction(w.tick(), "archived")
	}
	if !archived {
		t.Errorf("not archived after the human unblock and the bead closing")
	}
}
