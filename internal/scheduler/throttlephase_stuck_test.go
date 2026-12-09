package scheduler

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/throttle"
)

const notWorkerPaneReason = "it is not a worker pane in this fleet (a worker candidate in one of its worker tabs)"

func TestForcedHandoffStuckOnANonCandidatePaneAcrossTicks(t *testing.T) {
	w, led, pane := throttledWorld(t)
	k := &killRecorder{}
	w.S.OpenProcess = terminate.KillOpener(k.kill)
	p, _ := w.Zellij.Pane(pane)
	w.Zellij.PutPane(makeNonCandidate(t, p))
	t0 := w.clock.now
	pend := throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}})
	zero := 0
	w.advance(time.Minute)

	for i := range 2 {
		r := w.tickAs(pend, &zero)
		if len(r.StuckHandoffs) != 1 {
			t.Fatalf("tick %d: StuckHandoffs = %v, want one (errors %v)", i, r.StuckHandoffs, r.Errors)
		}
		e := r.StuckHandoffs[0]
		if e["run"] != headlessBead || e["bead"] != headlessBead || e["pane"] != pane || e["reason"] != notWorkerPaneReason ||
			e["tab"] != p.TabName || e["kind"] != StuckKindNotWorkerPane {
			t.Errorf("tick %d: entry = %v", i, e)
		}
		if countKind(r, "pane-kept") != 0 {
			t.Errorf("tick %d: pane-kept emitted: %v", i, r.Actions)
		}
		if reportHasError(r, "not confirmed closed") || reportHasError(r, "still pending") {
			t.Errorf("tick %d: errors = %v", i, r.Errors)
		}
		if len(k.pids) != 0 {
			t.Errorf("tick %d: Kill called with %v", i, k.pids)
		}
		if _, ok := w.Zellij.Pane(pane); !ok {
			t.Fatalf("tick %d: pane was closed", i)
		}
		run := w.run(headlessBead)
		if !run.Active() || run.Lost {
			t.Errorf("tick %d: run active=%v lost=%v", i, run.Active(), run.Lost)
		}
		j := w.journal(headlessBead)
		if hasEvent(j, events.RunReleased) || hasEvent(j, events.RunArchived) {
			t.Errorf("tick %d: run released/archived", i)
		}
		if len(led.forced) != 0 {
			t.Errorf("tick %d: forced %v", i, led.forced)
		}
		w.advance(time.Minute)
	}
	n := 0
	for _, b := range w.Beads.Released {
		if b == headlessBead {
			n++
		}
	}
	if n != 0 {
		t.Errorf("Released = %v, want the bead kept (not handed back) while the handoff is stuck", w.Beads.Released)
	}

	w.Zellij.RemovePane(pane)
	r := w.tickAs(pend, &zero)
	if countKind(r, HandoffForcedKind) != 1 || len(led.forced) != 1 {
		t.Fatalf("after pane gone: forced=%v actions=%v errors=%v", led.forced, r.Actions, r.Errors)
	}
	if !hasEvent(archivedJournal(t, w, headlessBead), events.RunArchived) {
		t.Error("run not archived")
	}
	if len(r.StuckHandoffs) != 0 || len(k.pids) != 0 {
		t.Errorf("stuck=%v kills=%v, want none", r.StuckHandoffs, k.pids)
	}
	if !slices.Equal(w.Beads.Released, []string{headlessBead}) {
		t.Errorf("Released = %v, want %s exactly once, once the pane is gone", w.Beads.Released, headlessBead)
	}
}

func TestForcedHandoffStuckOnTheHomePane(t *testing.T) {
	w, led, pane := throttledWorld(t)
	k := &killRecorder{}
	w.S.OpenProcess = terminate.KillOpener(k.kill)
	snap, _ := w.S.Mux.Snapshot()
	run := w.run(headlessBead)
	home := pane
	hp, _ := w.Zellij.Pane(pane)
	var report TickReport
	for i := range 2 {
		report = TickReport{}
		pass := &throttlePass{orders: &ThrottleOrders{Level: "halted", Pct: 97}, snapshot: snap, report: &report,
			homePaneID: &home, owned: map[string]model.RunState{headlessBead: run}}
		if err := w.S.forceHandoff(pass, run, "grace elapsed", true); err != nil {
			t.Fatalf("call %d: forceHandoff: %v", i, err)
		}
		if len(report.StuckHandoffs) != 1 {
			t.Fatalf("call %d: StuckHandoffs = %v, want one", i, report.StuckHandoffs)
		}
		e := report.StuckHandoffs[0]
		if e["kind"] != StuckKindHomePane || e["reason"] != "it is the supervisor's home pane" ||
			e["pane"] != pane || e["tab"] != hp.TabName {
			t.Fatalf("call %d: entry = %v", i, e)
		}
		if len(report.Errors) != 0 || countKind(report, "pane-kept") != 0 || len(k.pids) != 0 {
			t.Errorf("call %d: errors=%v actions=%v kills=%v", i, report.Errors, report.Actions, k.pids)
		}
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("Released = %v, want the bead kept (not handed back) across both calls", w.Beads.Released)
	}
	if len(led.forced) != 0 || !w.run(headlessBead).Active() {
		t.Error("handoff finished or run inactive")
	}
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Error("home pane closed")
	}
}

// A full tick over a pane moved outside every worker tab whose worker has reported exiting: phase
// 0.5 refuses the pane but lists no stuck entry and hands nothing back, because the same tick's
// reconcile marks the run lost; the next tick finishes the handoff without touching the pane.
func TestForcedHandoffOnAnExitedWorkerOutsideTheWorkerTabsIsNotListedForTheTickReconcileLosesIt(t *testing.T) {
	w, led, pane := throttledWorld(t)
	k := &killRecorder{}
	w.S.OpenProcess = terminate.KillOpener(k.kill)
	p, _ := w.Zellij.Pane(pane)
	w.Zellij.PutPane(moveOutsideWorkerTabs(t, p))
	w.record(headlessBead, events.WorkerFinished,
		map[string]any{"exit_code": 0, "spawn": w.run(headlessBead).SpawnToken}, events.ActorWorker)
	t0 := w.clock.now
	pend := throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}})
	zero := 0
	w.advance(time.Minute)

	first := w.tickAs(pend, &zero)
	if len(first.StuckHandoffs) != 0 {
		t.Errorf("first tick StuckHandoffs = %v, want none", first.StuckHandoffs)
	}
	if countKind(first, "lost") != 1 || countKind(first, HandoffForcedKind) != 0 {
		t.Errorf("first tick actions = %v, want the run lost and no forced handoff", first.Actions)
	}
	if len(w.Beads.Released) != 0 || len(led.forced) != 0 {
		t.Errorf("first tick released=%v forced=%v, want none", w.Beads.Released, led.forced)
	}

	w.advance(time.Minute)
	second := w.tickAs(pend, &zero)
	if len(second.StuckHandoffs) != 0 {
		t.Errorf("second tick StuckHandoffs = %v, want none", second.StuckHandoffs)
	}
	assertHandoffCompleted(t, w, led, second)
	if len(k.pids) != 0 {
		t.Errorf("Kill called with %v, want none", k.pids)
	}
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Error("the pane outside the worker tabs was closed")
	}
}

// A full tick over a pane moved outside every worker tab whose worker may still be running: the
// run is kept, so phase 0.5 lists it as stuck each tick, reconcile reports it instead of losing it,
// and the bead is neither handed back nor the run archived under the agent.
func TestForcedHandoffOnALiveWorkerOutsideTheWorkerTabsStaysListedAndKept(t *testing.T) {
	w, led, pane := throttledWorld(t)
	k := &killRecorder{}
	w.S.OpenProcess = terminate.KillOpener(k.kill)
	p, _ := w.Zellij.Pane(pane)
	w.Zellij.PutPane(moveOutsideWorkerTabs(t, p))
	t0 := w.clock.now
	pend := throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}})
	zero := 0
	want := fmt.Sprintf(nonWorkerTabKept, headlessBead, pane, "Elsewhere")

	for i := range 2 {
		w.advance(time.Minute)
		report := w.tickAs(pend, &zero)
		if len(report.StuckHandoffs) != 1 || report.StuckHandoffs[0]["kind"] != StuckKindNotWorkerPane {
			t.Errorf("tick %d StuckHandoffs = %v, want one not-worker-pane entry", i, report.StuckHandoffs)
		}
		if !slices.Contains(report.Errors, want) {
			t.Errorf("tick %d errors = %q, want %q", i, report.Errors, want)
		}
		if countKind(report, "lost") != 0 || countKind(report, HandoffForcedKind) != 0 {
			t.Errorf("tick %d actions = %v, want no lost and no forced handoff", i, report.Actions)
		}
	}
	if run := w.run(headlessBead); !run.Active() || run.Lost {
		t.Errorf("run active=%v lost=%v, want kept", run.Active(), run.Lost)
	}
	if len(w.Beads.Released) != 0 || len(led.forced) != 0 || len(k.pids) != 0 {
		t.Errorf("released=%v forced=%v kills=%v, want none", w.Beads.Released, led.forced, k.pids)
	}
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Error("the pane outside the worker tabs was closed")
	}
}
