package scheduler

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/throttle"
)

// Whole-Tick pins for a run kept in a worker tab that is not this fleet's:
// once its worker reports exiting, reconcile marks it lost and the existing
// handoff / revive paths proceed. Actions, run state, ledger and pane
// presence are asserted; the kept report's wording is not.

// keptExitWorkerFinished records a clean exit for the run's current spawn.
func keptExitWorkerFinished(w *world, runID string) {
	w.record(runID, events.WorkerFinished,
		map[string]any{"exit_code": 0, "spawn": w.run(runID).SpawnToken}, events.ActorWorker)
}

// keptExitPaneUntouched asserts the old pane is still in the other tab and no
// wrapper was signalled.
func keptExitPaneUntouched(t *testing.T, w *world, paneID string) {
	t.Helper()
	if p, ok := w.Zellij.Pane(paneID); !ok || p.TabName != "Rust-slaves" {
		t.Errorf("pane = %+v (present %v), want still in Rust-slaves", p, ok)
	}
	if got := w.terminated(); len(got) != 0 {
		t.Errorf("SIGTERM sent to %v", got)
	}
}

func TestTickFinishesAPendingHandoffOnceAKeptWorkerExits(t *testing.T) {
	w, led, paneID := throttledWorld(t)
	if !w.S.ReviveEnabled {
		t.Fatal("fixture: revive disabled")
	}
	p, _ := w.Zellij.Pane(paneID)
	w.Zellij.PutPane(moveToOtherFleetWorkerTab(t, p))
	orders := ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 120,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now}}}
	w.advance(10 * time.Minute)

	first := w.tickAs(throttleCtx(orders), nil)
	run := w.run(headlessBead)
	if hasAction(first, "lost") || hasAction(first, "revived") || len(first.StuckHandoffs) != 1 ||
		!run.Active() || run.Lost || len(led.forced) != 0 {
		t.Fatalf("tick1 actions=%v stuck=%v active=%v lost=%v forced=%v, want kept and stuck",
			first.Actions, first.StuckHandoffs, run.Active(), run.Lost, led.forced)
	}

	keptExitWorkerFinished(w, headlessBead)
	w.advance(time.Minute)
	second := w.tickAs(throttleCtx(orders), nil)
	if !hasAction(second, "lost") || hasAction(second, "revived") || len(second.StuckHandoffs) != 0 {
		t.Fatalf("tick2 actions=%v stuck=%v, want lost, no revive, nothing stuck", second.Actions, second.StuckHandoffs)
	}
	if len(led.forced) != 0 {
		t.Errorf("tick2 forced %v; the force runs before reconcile", led.forced)
	}
	keptExitPaneUntouched(t, w, paneID)

	w.advance(time.Minute)
	third := w.tickAs(throttleCtx(orders), nil)
	if hasAction(third, "revived") {
		t.Errorf("tick3 revived under a halted throttle: %v", third.Actions)
	}
	assertHandoffCompleted(t, w, led, third)
	if _, err := os.Stat(w.Store.JournalPath(headlessBead)); err == nil {
		t.Error("live journal still present after the handoff finished")
	}
	keptExitPaneUntouched(t, w, paneID)
}

func TestTickRevivesAKeptRunOnceItsWorkerExits(t *testing.T) {
	w, _, paneID := throttledWorld(t)
	if !w.S.ReviveEnabled {
		t.Fatal("fixture: revive disabled")
	}
	p, _ := w.Zellij.Pane(paneID)
	w.Zellij.PutPane(moveToOtherFleetWorkerTab(t, p))

	first := w.tickAs(headlessContext(), nil)
	run := w.run(headlessBead)
	if hasAction(first, "lost") || hasAction(first, "revived") ||
		!run.Active() || run.PaneID == nil || *run.PaneID != paneID {
		t.Fatalf("tick1 actions=%v active=%v pane=%v, want kept", first.Actions, run.Active(), run.PaneID)
	}

	keptExitWorkerFinished(w, headlessBead)
	w.advance(time.Minute)
	second := w.tickAs(headlessContext(), nil)
	if !hasAction(second, "lost") || !hasAction(second, "revived") {
		t.Fatalf("tick2 actions=%v, want lost and revived", second.Actions)
	}
	run = w.run(headlessBead)
	if !run.Active() || run.PaneID == nil || *run.PaneID == paneID {
		t.Errorf("run active=%v pane=%v, want a new pane (old %s)", run.Active(), run.PaneID, paneID)
	}
	keptExitPaneUntouched(t, w, paneID)
	snap, _ := w.S.Mux.Snapshot()
	n := 0
	for _, pn := range snap.Panes {
		if strings.Contains(pn.Title, headlessBead) && pn.PaneID != paneID {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d new panes name %s, want exactly one", n, headlessBead)
	}
}
