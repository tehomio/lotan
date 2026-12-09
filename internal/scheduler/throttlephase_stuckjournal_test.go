package scheduler

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/throttle"
)

// eventCount counts the records of one event.
func eventCount(recs []events.Event, name string) int {
	n := 0
	for _, r := range recs {
		if r.Event == name {
			n++
		}
	}
	return n
}

// journalCount counts the live run's journal records of one event.
func journalCount(w *world, runID, event string) int {
	return eventCount(w.journal(runID), event)
}

// stuckJournalWorld is a throttled world whose run's pane is a non-candidate, with the
// pending handoff past its grace. It returns the original pane too.
func stuckJournalWorld(t *testing.T) (w *world, led *fakeHandoffs, pane string, orig, stuck func()) {
	t.Helper()
	w, led, pane = throttledWorld(t)
	w.S.OpenProcess = terminate.KillOpener((&killRecorder{}).kill)
	p, _ := w.Zellij.Pane(pane)
	orig = func() { w.Zellij.PutPane(p) }
	stuck = func() { w.Zellij.PutPane(makeNonCandidate(t, p)) }
	return w, led, pane, orig, stuck
}

func stuckJournalOrders(w *world) *FleetContext {
	return throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now}}})
}

func TestStuckJournalOnceThenUnstuckWhenPaneGone(t *testing.T) {
	w, led, pane, _, stuck := stuckJournalWorld(t)
	stuck()
	p, _ := w.Zellij.Pane(pane)
	pend := stuckJournalOrders(w)
	zero := 0
	w.advance(time.Minute)
	for i := range 3 {
		r := w.tickAs(pend, &zero)
		if len(r.StuckHandoffs) != 1 {
			t.Fatalf("tick %d: StuckHandoffs = %v", i, r.StuckHandoffs)
		}
		w.advance(time.Minute)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("a stuck run's bead was handed back: %v", w.Beads.Released)
	}
	if n := journalCount(w, headlessBead, events.RunHandoffStuck); n != 1 {
		t.Fatalf("run.handoff_stuck count = %d, want 1", n)
	}
	ev := findEvent(w.journal(headlessBead), events.RunHandoffStuck)
	if ev.Data["kind"] != StuckKindNotWorkerPane || ev.Data["reason"] != notWorkerPaneReason ||
		ev.Data["pane_id"] != pane || ev.Data["tab"] != p.TabName || ev.Actor != events.ActorScheduler {
		t.Errorf("record = %+v", ev)
	}
	run := w.run(headlessBead)
	if !run.HandoffStuck || run.HandoffStuckKind != StuckKindNotWorkerPane {
		t.Errorf("run latch = %v %q", run.HandoffStuck, run.HandoffStuckKind)
	}

	w.Zellij.RemovePane(pane)
	r := w.tickAs(pend, &zero)
	if countKind(r, HandoffForcedKind) != 1 || len(led.forced) != 1 {
		t.Fatalf("forced=%v actions=%v errors=%v", led.forced, r.Actions, r.Errors)
	}
	arch := archivedJournal(t, w, headlessBead)
	if n := eventCount(arch, events.RunHandoffUnstuck); n != 1 {
		t.Fatalf("run.handoff_unstuck count = %d, want 1", n)
	}
	if got := findEvent(arch, events.RunHandoffUnstuck).Data["reason"]; got != unstuckPaneGone {
		t.Errorf("reason = %v", got)
	}
	if indexOfEvent(arch, events.RunHandoffUnstuck) > indexOfEvent(arch, events.RunReleased) {
		t.Error("unstuck journaled after run.released")
	}
	if n := eventCount(arch, events.RunHandoffStuck); n != 1 {
		t.Fatalf("archived run.handoff_stuck count = %d, want 1", n)
	}
	if indexOfEvent(arch, events.RunHandoffStuck) >= indexOfEvent(arch, events.RunHandoffUnstuck) {
		t.Error("run.handoff_stuck not before run.handoff_unstuck")
	}
}

func indexOfEvent(recs []events.Event, name string) int {
	for i, r := range recs {
		if r.Event == name {
			return i
		}
	}
	return -1
}

func TestStuckJournalUnstuckWhenWorkerPaneReturns(t *testing.T) {
	w, led, _, orig, stuck := stuckJournalWorld(t)
	stuck()
	pend := stuckJournalOrders(w)
	zero := 0
	w.advance(time.Minute)
	w.tickAs(pend, &zero)
	if journalCount(w, headlessBead, events.RunHandoffStuck) != 1 {
		t.Fatal("not stuck")
	}
	orig()
	w.advance(time.Minute)
	r := w.tickAs(pend, &zero)
	if countKind(r, HandoffForcedKind) != 1 || len(led.forced) != 1 {
		t.Fatalf("handoff did not proceed: forced=%v actions=%v errors=%v", led.forced, r.Actions, r.Errors)
	}
	if arch := archivedJournal(t, w, headlessBead); !hasEvent(arch, events.RunReleased) {
		t.Error("run.released missing after the handoff proceeded")
	}
	j := archivedJournal(t, w, headlessBead) // the handoff finished: the run is archived
	if eventCount(j, events.RunHandoffUnstuck) != 1 {
		t.Fatalf("unstuck count = %d", eventCount(j, events.RunHandoffUnstuck))
	}
	reason, _ := findEvent(j, events.RunHandoffUnstuck).Data["reason"].(string)
	if reason != unstuckWorkerPane {
		t.Errorf("reason = %q", reason)
	}
}

func TestStuckJournalUnstuckWhenBeadCloses(t *testing.T) {
	w, _, _, _, stuck := stuckJournalWorld(t)
	stuck()
	pend := stuckJournalOrders(w)
	zero := 0
	w.advance(time.Minute)
	w.tickAs(pend, &zero)
	w.Beads.Statuses[headlessBead] = "closed"
	w.advance(time.Minute)
	r := w.tickAs(pend, &zero)
	if countKind(r, HandoffDroppedKind) != 1 {
		t.Fatalf("actions = %v errors = %v", r.Actions, r.Errors)
	}
	j := archivedJournal(t, w, headlessBead) // reap culls the closed run in the same tick
	if eventCount(j, events.RunHandoffUnstuck) != 1 {
		t.Fatalf("unstuck count = %d", eventCount(j, events.RunHandoffUnstuck))
	}
	if got := findEvent(j, events.RunHandoffUnstuck).Data["reason"]; got != unstuckBeadClosed {
		t.Errorf("reason = %v", got)
	}
	if i, rel := indexOfEvent(j, events.RunHandoffUnstuck), indexOfEvent(j, events.RunReleased); rel >= 0 && i > rel {
		t.Error("unstuck journaled after run.released")
	}
	if indexOfEvent(j, events.RunHandoffStuck) >= indexOfEvent(j, events.RunHandoffUnstuck) {
		t.Error("run.handoff_stuck not before run.handoff_unstuck")
	}
}

func TestStuckJournalNeverStuckWritesNothing(t *testing.T) {
	w, led, _, _, _ := stuckJournalWorld(t)
	pend := stuckJournalOrders(w)
	zero := 0
	w.advance(time.Minute)
	r := w.tickAs(pend, &zero)
	if countKind(r, HandoffForcedKind) != 1 || len(led.forced) != 1 {
		t.Fatalf("forced=%v actions=%v errors=%v", led.forced, r.Actions, r.Errors)
	}
	arch := archivedJournal(t, w, headlessBead)
	if hasEvent(arch, events.RunHandoffStuck) || hasEvent(arch, events.RunHandoffUnstuck) {
		t.Error("stuck events journaled for a normal handoff")
	}
}

func TestStuckJournalKindChangeReasserts(t *testing.T) {
	w, _, _, _, stuck := stuckJournalWorld(t)
	stuck()
	if _, err := w.S.Store.Record(headlessBead, events.RunHandoffStuck,
		map[string]any{"kind": StuckKindHomePane, "reason": "x", "pane_id": "p", "tab": "t"},
		events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
	pend := stuckJournalOrders(w)
	zero := 0
	w.advance(time.Minute)
	w.tickAs(pend, &zero)
	if n := journalCount(w, headlessBead, events.RunHandoffStuck); n != 2 {
		t.Fatalf("stuck count = %d, want 2", n)
	}
	recs := w.journal(headlessBead)
	last := recs[len(recs)-1]
	for _, r := range recs {
		if r.Event == events.RunHandoffStuck {
			last = r
		}
	}
	if last.Data["kind"] != StuckKindNotWorkerPane {
		t.Errorf("last kind = %v", last.Data["kind"])
	}
	w.advance(time.Minute)
	w.tickAs(pend, &zero)
	if n := journalCount(w, headlessBead, events.RunHandoffStuck); n != 2 {
		t.Errorf("stuck count after another tick = %d, want 2", n)
	}
}

func TestStuckJournalFailedStatusLeavesLatch(t *testing.T) {
	w, _, _, _, stuck := stuckJournalWorld(t)
	stuck()
	pend := stuckJournalOrders(w)
	zero := 0
	w.advance(time.Minute)
	w.tickAs(pend, &zero)
	w.S.Beads = failingBeads{Client: w.Beads, statusErr: errors.New("bd down")}
	w.advance(time.Minute)
	r := w.tickAs(pend, &zero)
	if !reportHasError(r, "could not read the bead's status") {
		t.Errorf("errors = %v", r.Errors)
	}
	if journalCount(w, headlessBead, events.RunHandoffUnstuck) != 0 {
		t.Error("unstuck journaled on a failed status read")
	}
	if !w.run(headlessBead).HandoffStuck {
		t.Error("latch cleared")
	}
}

// An exited worker's pane outside the worker tabs, which this tick's reconcile marks
// lost, is not listed, so nothing is journaled as stuck; a latch from an earlier tick is cleared by run.lost in the fold, not by an unstuck.
func TestStuckJournalKeptPaneReconcileLosesWritesNothing(t *testing.T) {
	for _, latched := range []bool{false, true} {
		w, _, pane, orig, stuck := stuckJournalWorld(t)
		pend := stuckJournalOrders(w)
		zero := 0
		w.advance(time.Minute)
		if latched {
			stuck()
			w.tickAs(pend, &zero)
			if !w.run(headlessBead).HandoffStuck {
				t.Fatal("setup: run not latched")
			}
			orig()
		}
		p, _ := w.Zellij.Pane(pane)
		w.Zellij.PutPane(moveOutsideWorkerTabs(t, p))
		w.record(headlessBead, events.WorkerFinished,
			map[string]any{"exit_code": 0, "spawn": w.run(headlessBead).SpawnToken}, events.ActorWorker)
		stuckBefore := journalCount(w, headlessBead, events.RunHandoffStuck)
		w.advance(time.Minute)
		r := w.tickAs(pend, &zero)
		if len(r.StuckHandoffs) != 0 || countKind(r, "lost") != 1 {
			t.Errorf("latched=%v: stuck=%v actions=%v", latched, r.StuckHandoffs, r.Actions)
		}
		if n := journalCount(w, headlessBead, events.RunHandoffStuck); n != stuckBefore {
			t.Errorf("latched=%v: run.handoff_stuck %d -> %d", latched, stuckBefore, n)
		}
		if n := journalCount(w, headlessBead, events.RunHandoffUnstuck); n != 0 {
			t.Errorf("latched=%v: run.handoff_unstuck = %d, want 0", latched, n)
		}
		if w.run(headlessBead).HandoffStuck {
			t.Errorf("latched=%v: latch survived run.lost", latched)
		}
	}
}

// A live worker's pane outside the worker tabs is kept and listed every tick, so the stuck
// record is journaled exactly once with kind not-worker-pane.
func TestStuckJournalLiveWorkerOutsideTabsJournaledOnce(t *testing.T) {
	w, _, pane, _, _ := stuckJournalWorld(t)
	pend := stuckJournalOrders(w)
	zero := 0
	p, _ := w.Zellij.Pane(pane)
	w.Zellij.PutPane(moveOutsideWorkerTabs(t, p))
	for i := range 3 {
		w.advance(time.Minute)
		w.tickAs(pend, &zero)
		if n := journalCount(w, headlessBead, events.RunHandoffStuck); n != 1 {
			t.Errorf("tick %d: run.handoff_stuck = %d, want 1", i, n)
		}
	}
	run := w.run(headlessBead)
	if !run.HandoffStuck || run.HandoffStuckKind != StuckKindNotWorkerPane {
		t.Errorf("stuck=%v kind=%q, want latched not-worker-pane", run.HandoffStuck, run.HandoffStuckKind)
	}
}

// journalBreakingBeads runs onStatus at the top of every StatusOf, which forceHandoff
// calls before it writes any stuck/unstuck record: the seam that lets a test break the
// journal for exactly that write.
type journalBreakingBeads struct {
	beads.Client
	onStatus func()
}

func (b journalBreakingBeads) StatusOf(id string) (string, error) {
	if b.onStatus != nil {
		b.onStatus()
	}
	return b.Client.StatusOf(id)
}

// breakJournalNextTick makes the next tick's journal append for the run fail, and
// returns the restore. A directory in place of the journal file fails the append's
// O_RDWR open (EISDIR) for every uid, root included. The swap happens inside the
// tick's StatusOf, after the tick loaded the run, so only the record write is hit.
func breakJournalNextTick(t *testing.T, w *world) (restore func()) {
	t.Helper()
	path := w.Store.JournalPath(headlessBead)
	aside := path + ".aside"
	broken := false
	restore = func() {
		if !broken {
			return
		}
		broken = false
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(aside, path); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(restore)
	w.S.Beads = journalBreakingBeads{Client: w.S.Beads, onStatus: func() {
		if broken {
			return
		}
		if err := os.Rename(path, aside); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		broken = true
	}}
	return restore
}

func TestStuckJournalWriteFailureStuckPropagates(t *testing.T) {
	w, _, _, _, stuck := stuckJournalWorld(t)
	stuck()
	breakJournalNextTick(t, w)
	pend := stuckJournalOrders(w)
	w.advance(time.Minute)
	zero := 0
	_, err := w.tickErr(pend, &zero)
	if err == nil || !strings.Contains(err.Error(), events.RunHandoffStuck) {
		t.Fatalf("tick error = %v, want a run.handoff_stuck record failure", err)
	}
}

// The unstuck write happens BEFORE the hand-back, so its failure leaves the bead
// unreleased and the handoff pending; once the journal is writable again the next tick
// journals exactly one unstuck and finishes the handoff.
func TestStuckJournalWriteFailureUnstuckPropagates(t *testing.T) {
	w, led, _, orig, stuck := stuckJournalWorld(t)
	stuck()
	pend := stuckJournalOrders(w)
	zero := 0
	w.advance(time.Minute)
	w.tickAs(pend, &zero)
	orig()
	restore := breakJournalNextTick(t, w)
	w.advance(time.Minute)
	_, err := w.tickErr(pend, &zero)
	if err == nil || !strings.Contains(err.Error(), events.RunHandoffUnstuck) {
		t.Fatalf("tick error = %v, want a run.handoff_unstuck record failure", err)
	}
	restore()
	if len(w.Beads.Released) != 0 {
		t.Errorf("bead released despite the failed unstuck write: %v", w.Beads.Released)
	}
	if len(led.forced) != 0 {
		t.Errorf("handoff finished despite the failed unstuck write: %v", led.forced)
	}
	if hasEvent(w.journal(headlessBead), events.RunReleased) {
		t.Error("run.released journaled despite the failed unstuck write")
	}
	if !w.run(headlessBead).HandoffStuck {
		t.Error("latch cleared by a failed write")
	}

	w.S.Beads = w.Beads
	w.advance(time.Minute)
	r := w.tickAs(pend, &zero)
	if countKind(r, HandoffForcedKind) != 1 || len(led.forced) != 1 {
		t.Fatalf("handoff did not complete: forced=%v actions=%v errors=%v", led.forced, r.Actions, r.Errors)
	}
	if n := eventCount(archivedJournal(t, w, headlessBead), events.RunHandoffUnstuck); n != 1 {
		t.Errorf("run.handoff_unstuck = %d, want 1", n)
	}
}

// A refused hand-back (Release fails) happens after the kept-check passed, which
// already retracted the latch: exactly one run.handoff_unstuck, no re-journal on the
// next tick.
func TestStuckJournalRefusedHandBackStillRetracts(t *testing.T) {
	w, _, _, orig, stuck := stuckJournalWorld(t)
	stuck()
	pend := stuckJournalOrders(w)
	zero := 0
	w.advance(time.Minute)
	w.tickAs(pend, &zero)
	orig()
	w.S.Beads = failingBeads{Client: w.Beads, releaseErr: errors.New("bd down")}
	for i := range 2 {
		w.advance(time.Minute)
		r := w.tickAs(pend, &zero)
		if !reportHasError(r, "could not hand the bead back") {
			t.Fatalf("tick %d: errors = %v", i, r.Errors)
		}
		if n := journalCount(w, headlessBead, events.RunHandoffUnstuck); n != 1 {
			t.Errorf("tick %d: run.handoff_unstuck = %d, want 1", i, n)
		}
		if w.run(headlessBead).HandoffStuck {
			t.Errorf("tick %d: latch not cleared", i)
		}
	}
}
