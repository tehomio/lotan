package scheduler

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/throttle"
)

// These tests drive a whole Tick with a run whose pane sits in ANOTHER fleet's
// worker tab, so the gate is exercised through tick.go's own p.tabs wiring.
//
// Reconcile no longer marks lost a run whose pane sits in another fleet's
// worker tab while its worker is live (it reports an error instead), but it
// still does once the worker has exited, and reap / dead-workers only see
// Active runs — so the move is made mid-tick, by the first bd status read:
// reconcile (before it) still sees the pane at home; reap and dead-workers
// (after it) see it in the other fleet's tab, so those phases, not reconcile,
// are under test. The forced handoff runs BEFORE reconcile, so it can be
// driven with the pane moved up front.

// movePaneOnFirstStatusRead moves a pane on the first StatusOf call.
type movePaneOnFirstStatusRead struct {
	beads.Client
	move func()
	done bool
}

func (m *movePaneOnFirstStatusRead) StatusOf(id string) (string, error) {
	if !m.done {
		m.done = true
		m.move()
	}
	return m.Client.StatusOf(id)
}

// otherFleetRun spawns one run, gives it a registered wrapper (so a SIGTERM
// would visibly take the pane), and arranges for the pane to move to another
// fleet's worker tab during the next tick, after reconcile.
func otherFleetRun(t *testing.T) (*world, string) {
	t.Helper()
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	paneID := w.workerPanes(worldSlavesTab)[0].PaneID
	w.record("tevel-a1", events.WorkerStarted,
		map[string]any{"pid": 4242, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	w.registerWrapper(4242, paneID)
	w.S.Beads = &movePaneOnFirstStatusRead{Client: w.Beads, move: func() {
		p, _ := w.Zellij.Pane(paneID)
		p = moveToOtherFleetWorkerTab(t, p)
		w.Zellij.PutPane(p)
	}}
	return w, paneID
}

func assertOtherFleetPaneUntouched(t *testing.T, w *world, paneID string, report TickReport) {
	t.Helper()
	p, still := w.Zellij.Pane(paneID)
	if !still {
		t.Fatalf("the other fleet's pane was closed: %v", report.Actions)
	}
	if p.TabName != "Rust-slaves" {
		t.Fatalf("fixture: pane is in %q, want the other fleet's tab", p.TabName)
	}
	if got := w.terminated(); len(got) != 0 {
		t.Errorf("SIGTERM sent to %v; the other fleet's wrapper must be left alone", got)
	}
	if !hasAction(report, "pane-kept") {
		t.Errorf("no pane-kept action: %v", report.Actions)
	}
}

func TestTickReapLeavesAPaneInAnotherFleetsWorkerTabOpen(t *testing.T) {
	w, paneID := otherFleetRun(t)
	// A Build run reports a build.* position before its PR appears; a merged
	// PR with no workflow sign would be parked by the off-workflow rule.
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)
	pr := model.NewPullRequest(531)
	pr.State = model.PrMerged
	w.Github.ByBranch["sched/a1"] = pr
	w.Beads.WorkerCloses("tevel-a1")

	report := w.tick()

	assertOtherFleetPaneUntouched(t, w, paneID, report)
	if hasAction(report, "lost") {
		t.Errorf("fixture: reconcile saw the pane in the other tab, so reap is not what is under test: %v", report.Actions)
	}
	if !hasAction(report, "archived") {
		t.Errorf("reap did not run: %v", report.Actions)
	}
}

func TestTickDeadWorkerReleaseLeavesAPaneInAnotherFleetsWorkerTabOpen(t *testing.T) {
	w, paneID := otherFleetRun(t)
	w.record("tevel-a1", events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	w.advance(10 * time.Minute) // well past the dead-worker grace

	report := w.tick()

	assertOtherFleetPaneUntouched(t, w, paneID, report)
	if hasAction(report, "lost") {
		t.Errorf("fixture: reconcile saw the pane in the other tab: %v", report.Actions)
	}
	if !hasAction(report, "released-dead-worker") {
		t.Errorf("the dead worker was not released: %v", report.Actions)
	}
}

func TestTickForcedHandoffLeavesAPaneInAnotherFleetsWorkerTabOpen(t *testing.T) {
	w, led, paneID := throttledWorld(t)
	p, _ := w.Zellij.Pane(paneID)
	w.Zellij.PutPane(moveToOtherFleetWorkerTab(t, p))
	t0 := w.clock.now
	w.advance(10 * time.Minute) // past the grace: the force is due
	pend := ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 120,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}}

	report := w.tickAs(throttleCtx(pend), nil)

	// The open-bead forced handoff does not reach closeRunPane: handoffPaneKept
	// refuses the same pane first, so the run is listed as stuck rather than
	// reported pane-kept (and without the per-tick unconfirmed-close error).
	if p, still := w.Zellij.Pane(paneID); !still || p.TabName != "Rust-slaves" {
		t.Fatalf("the other fleet's pane was closed or moved: %v", report.Actions)
	}
	if got := w.terminated(); len(got) != 0 {
		t.Errorf("SIGTERM sent to %v; the other fleet's wrapper must be left alone", got)
	}
	if len(report.StuckHandoffs) != 1 || report.StuckHandoffs[0]["kind"] != StuckKindNotWorkerPane {
		t.Errorf("StuckHandoffs = %v, want one not-worker-pane entry", report.StuckHandoffs)
	}
	if hasAction(report, "pane-kept") || reportHasError(report, "not confirmed closed") {
		t.Errorf("actions=%v errors=%v, want no pane-kept and no unconfirmed-close error", report.Actions, report.Errors)
	}
	if len(led.forced) != 0 {
		t.Errorf("the handoff was recorded as forced though the pane was kept: %v", led.forced)
	}
}

// Neither the un-halted nor the halted tick may lose or revive a run whose
// pane sits in another fleet's worker tab: that would start a second agent on
// the bead (revive) or archive the run under a live agent (forced handoff).
func TestTickNeitherLosesNorRevivesARunWhosePaneSitsInAnotherFleetsWorkerTab(t *testing.T) {
	cases := map[string]func(throttle.PendingHandoff) ThrottleOrders{
		"un-halted": func(p throttle.PendingHandoff) ThrottleOrders {
			return ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 120, Pending: []throttle.PendingHandoff{p}}
		},
		"halted": func(p throttle.PendingHandoff) ThrottleOrders {
			return ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 120, Pending: []throttle.PendingHandoff{p}}
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			w, led, paneID := throttledWorld(t)
			if !w.S.ReviveEnabled {
				t.Fatal("fixture: revive disabled")
			}
			p, _ := w.Zellij.Pane(paneID)
			w.Zellij.PutPane(moveToOtherFleetWorkerTab(t, p))
			orders := mk(throttle.PendingHandoff{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now})
			w.advance(10 * time.Minute)
			for i := range 2 {
				report := w.tickAs(throttleCtx(orders), nil)
				if hasAction(report, "lost") || hasAction(report, "revived") {
					t.Errorf("tick %d actions = %v, want no lost / revived", i, report.Actions)
				}
				if !reportHasError(report, "which is not one of this fleet's worker tabs") {
					t.Errorf("tick %d errors = %v, want the kept report", i, report.Errors)
				}
				if len(report.StuckHandoffs) != 1 {
					t.Errorf("tick %d StuckHandoffs = %v, want one", i, report.StuckHandoffs)
				}
				w.advance(time.Minute)
			}
			run := w.run(headlessBead)
			if !run.Active() || run.Lost || run.PaneID == nil || *run.PaneID != paneID {
				t.Errorf("run active=%v lost=%v pane=%v, want kept", run.Active(), run.Lost, run.PaneID)
			}
			if len(led.forced) != 0 {
				t.Errorf("forced: %v", led.forced)
			}
			if got := w.terminated(); len(got) != 0 {
				t.Errorf("SIGTERM sent to %v", got)
			}
			snap, _ := w.S.Mux.Snapshot()
			n := 0
			for _, pn := range snap.Panes {
				if strings.Contains(pn.Title, headlessBead) {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%d panes name %s, want exactly one", n, headlessBead)
			}
			if got, ok := w.Zellij.Pane(paneID); !ok || got.TabName != "Rust-slaves" {
				t.Errorf("pane = %+v (present %v), want still in Rust-slaves", got, ok)
			}
			if _, err := os.Stat(w.Store.JournalPath(headlessBead)); err != nil {
				t.Errorf("live journal gone (archived?): %v", err)
			}
		})
	}
}
