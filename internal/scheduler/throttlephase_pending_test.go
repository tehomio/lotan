// Tests for phase 0.5 (usage handoffs) and resume-first admission, over the
// headless world fixture (a context names the fleet, so the conductor-shaped
// path the throttle really takes is the one exercised).
package scheduler

import (
	"errors"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/throttle"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A pending run this store has never heard of is another domain's: no journal
// means leave it alone (not Dropped).
func TestThrottlePendingRunWithNoJournalIsLeftAlone(t *testing.T) {
	w, led, _ := throttledWorld(t)
	if _, err := os.Stat(w.Store.JournalPath("ghost-1")); err == nil {
		t.Fatal("fixture: ghost run has a journal")
	}
	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 0,
		Pending: []throttle.PendingHandoff{{RunID: "ghost-1", BeadID: "ghost-1", RequestedAt: w.clock.now.Add(-time.Hour)}}}), nil)
	if len(led.dropped)+len(led.forced) != 0 || countKind(report, HandoffDroppedKind) != 0 {
		t.Errorf("acted on a journal-less run: dropped=%v forced=%v", led.dropped, led.forced)
	}
}

// A negative GraceSeconds is clamped to 0: a request stamped in the future
// (elapsed < 0) must NOT be due. Unclamped, -1s >= -5s would force the pane.
func TestThrottleNegativeGraceIsClampedToZero(t *testing.T) {
	w, led, _ := throttledWorld(t)
	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: -5,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now.Add(time.Second)}}}), nil)
	if !w.run(headlessBead).Active() || len(led.forced) != 0 || countKind(report, HandoffForcedKind) != 0 {
		t.Errorf("forced under negative grace: forced=%v actions=%v", led.forced, report.Actions)
	}
}

func TestThrottlePendingWithClosedBeadIsDroppedNotReleased(t *testing.T) {
	w, led, workerPane := throttledWorld(t)
	t0 := w.clock.now
	w.Beads.WorkerCloses(headlessBead)
	w.advance(10 * time.Minute)
	pend := throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 60,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}})
	// call the phase directly: the full tick's completion phase would reap
	// the closed bead first, which is not the path under test.
	_, owned, err := w.S.boards(w.S.fleet(headlessDomain))
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := w.S.Mux.Snapshot()
	report := &TickReport{}
	if err := w.S.applyThrottle(owned, snap, paneTabs(w, workerPane), nil, pend, report); err != nil {
		t.Fatal(err)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("released a closed bead: %v", w.Beads.Released)
	}
	if len(led.dropped) != 1 || !strings.Contains(led.dropped[0], "bead already closed") || len(led.forced) != 0 {
		t.Errorf("dropped=%v forced=%v", led.dropped, led.forced)
	}
	if countKind(*report, "bead-closed") != 1 || countKind(*report, HandoffDroppedKind) != 1 {
		t.Errorf("actions = %v", report.Actions)
	}
	if hasEvent(w.journal(headlessBead), events.RunReleased) || hasEvent(w.journal(headlessBead), events.RunArchived) {
		t.Error("released/archived a run whose bead closed")
	}
}

func TestThrottleInReviewBeadIsNotedNotReleased(t *testing.T) {
	w, led, pane := throttledWorld(t)
	t0 := w.clock.now
	w.Beads.Statuses[headlessBead] = "in_review"
	w.advance(10 * time.Minute)
	w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 60,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}}), nil)
	if len(w.Beads.Released) != 0 {
		t.Errorf("released an in_review bead: %v", w.Beads.Released)
	}
	notes := w.Beads.Notes[headlessBead]
	if len(notes) != 1 || !strings.Contains(notes[0], "in_review") || !strings.Contains(notes[0], "KEPT") {
		t.Errorf("notes = %v", notes)
	}
	if _, ok := w.Zellij.Pane(pane); ok {
		t.Error("pane not closed")
	}
	if !reflect.DeepEqual(led.forced, []string{headlessBead + "|" + headlessBead + "|false"}) {
		t.Errorf("Forced = %v", led.forced)
	}
	if !hasEvent(archivedJournal(t, w, headlessBead), events.RunArchived) {
		t.Error("not archived")
	}
}

func TestThrottleForgottenFinishedPendingRunIsDropped(t *testing.T) {
	w, led, _ := throttledWorld(t)
	w.record(headlessBead, events.RunReleased, map[string]any{"reason": "x"}, events.ActorScheduler)
	if w.run(headlessBead).Active() {
		t.Fatal("fixture: released run still counted active")
	}
	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now}}}), nil)
	if len(led.dropped) != 1 || !strings.Contains(led.dropped[0], "run no longer active") ||
		countKind(report, HandoffDroppedKind) != 1 {
		t.Errorf("dropped=%v actions=%v", led.dropped, report.Actions)
	}
}

// A pending handoff whose run was ARCHIVED (here: the bead closed during the
// grace and reap culled the run) is dropped on the next tick. Its live journal
// is gone, so only the archive says the run finished; reading the live path
// alone would leave the entry pending forever and block throttle.hardened.
func TestThrottlePendingForAnArchivedRunIsDropped(t *testing.T) {
	w, _, _ := throttledWorld(t)
	led := realLedger(t, w)
	t0 := w.clock.now
	if err := led.Requested(throttle.HandoffRequest{RunID: headlessBead, BeadID: headlessBead,
		Domain: headlessDomain, At: t0, Pct: 91, Level: "90%"}); err != nil {
		t.Fatal(err)
	}
	w.Beads.WorkerCloses(headlessBead)
	w.tickAs(headlessContext(), nil) // no orders: completion + reap archive the run

	// Fixture honesty: the live journal is gone, the archive holds the run,
	// and the handoff is still pending going into the tick under test.
	if _, err := os.Stat(w.Store.JournalPath(headlessBead)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture: live journal still present (%v)", err)
	}
	if !hasEvent(archivedJournal(t, w, headlessBead), events.RunArchived) {
		t.Fatal("fixture: run not archived")
	}
	if st := loadLedger(t, led); len(st.Pending) != 1 {
		t.Fatalf("fixture: pending = %v, want the one request", st.Pending)
	}

	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 600,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}}), nil)
	if countKind(report, HandoffDroppedKind) != 1 {
		t.Errorf("actions = %v, want one %s", report.Actions, HandoffDroppedKind)
	}
	st := loadLedger(t, led)
	if len(st.Pending) != 0 || len(st.ResumeFirst) != 0 {
		t.Errorf("after the tick: pending=%v resumeFirst=%v, want both empty", st.Pending, st.ResumeFirst)
	}
}

// An archive that fails AFTER the bead was handed back still leaves the bead
// owed a resume: handoff.forced is journaled before the archive. The archive
// root is a regular file, so the move fails for root too (CI runs as uid 0).
func TestThrottleArchiveFailureAfterReleaseKeepsResumeFirst(t *testing.T) {
	w, _, workerPane := throttledWorld(t)
	led := realLedger(t, w)
	t0 := w.clock.now
	if err := led.Requested(throttle.HandoffRequest{RunID: headlessBead, BeadID: headlessBead,
		Domain: headlessDomain, At: t0, Pct: 91, Level: "90%"}); err != nil {
		t.Fatal(err)
	}
	root := w.S.Config.ArchiveDir()
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.advance(10 * time.Minute)

	_, owned, err := w.S.boards(w.S.fleet(headlessDomain))
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := w.S.Mux.Snapshot()
	report := &TickReport{}
	pend := throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 60,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}})
	if err := w.S.applyThrottle(owned, snap, paneTabs(w, workerPane), nil, pend, report); err == nil {
		t.Fatal("fixture: the archive did not fail")
	}
	// Fixture honesty: the bead WAS handed back and the run released.
	if !reflect.DeepEqual(w.Beads.Released, []string{headlessBead}) || w.run(headlessBead).Active() {
		t.Fatalf("fixture: released=%v active=%v", w.Beads.Released, w.run(headlessBead).Active())
	}
	st := loadLedger(t, led)
	if len(st.Pending) != 0 || !reflect.DeepEqual(st.ResumeFirst, []string{headlessBead}) {
		t.Errorf("pending=%v resumeFirst=%v, want none pending and the bead owed a resume", st.Pending, st.ResumeFirst)
	}
}

// A pane a forced handoff retired outlives the force: the wrapper is signalled
// but zellij keeps the pane until it exits, so it sits in this tick's
// snapshot (taken before phase 0.5) AND in the next tick's. Reconcile must
// not adopt it back — that would give the handed-back bead a new live run
// that revive then respawns, in the middle of a halt.
func TestThrottleRetiredPaneThatSurvivesIsNotAdopted(t *testing.T) {
	w, led, pane := throttledWorld(t)
	w.S.OpenProcess = terminate.KillOpener(func(int, syscall.Signal) error { return nil }) // the pane outlives its wrapper
	halted := func(o ThrottleOrders) *FleetContext {
		o.Level, o.Pct, o.Halted, o.GraceSeconds = "halted", 97, true, 30
		return throttleCtx(o)
	}
	zero := 0
	t0 := w.clock.now
	w.tickAs(halted(ThrottleOrders{RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), &zero)
	w.advance(time.Minute)
	spawnsBefore := len(w.Zellij.Spawns)

	forced := w.tickAs(halted(ThrottleOrders{
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}}), &zero)
	if len(led.forced) != 1 || countKind(forced, HandoffForcedKind) != 1 {
		t.Fatalf("fixture: not forced: %v %v", led.forced, forced.Actions)
	}
	assertRetiredPaneLeftAlone(t, w, pane, forced, "the forcing tick")

	w.advance(time.Minute)
	next := w.tickAs(halted(ThrottleOrders{ResumeFirst: []string{headlessBead}}), &zero)
	assertRetiredPaneLeftAlone(t, w, pane, next, "the next tick")
	if len(w.Zellij.Spawns) != spawnsBefore || countKind(next, "revived") != 0 {
		t.Errorf("the retired bead was respawned: %d new pane(s), actions %v",
			len(w.Zellij.Spawns)-spawnsBefore, next.Actions)
	}
}

func assertRetiredPaneLeftAlone(t *testing.T, w *world, pane string, r TickReport, when string) {
	t.Helper()
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Fatalf("fixture (%s): the retired pane must still be alive for this test to mean anything", when)
	}
	if n := countKind(r, "adopted") + countKind(r, "adopted-unknown"); n != 0 {
		t.Errorf("%s adopted the retired pane: %v", when, r.Actions)
	}
	if _, err := os.Stat(w.Store.JournalPath(headlessBead)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s left a live journal for the handed-back bead (%v)", when, err)
	}
}

// A forced handoff finishes only on a CONFIRMED close. Tick 1: the wrapper
// cannot be signalled and the ClosePane fallback is the silent no-op of an
// unattended session, so the pane — and its agent — live on. Archiving then,
// with the pane named in run.released, would hide that agent from reconcile
// forever. Tick 2: the wrapper is signalled and the handoff completes.
func TestThrottleUnconfirmedPaneCloseLeavesTheHandoffPending(t *testing.T) {
	w, led, pane := throttledWorld(t)
	t0 := w.clock.now
	pend := throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}})
	w.S.OpenProcess = terminate.KillOpener(func(int, syscall.Signal) error { return syscall.EPERM })
	w.S.Mux = adaptFake(failingZellij{Client: w.Zellij, closeNoop: true})
	zero := 0
	w.advance(time.Minute)

	r1 := w.tickAs(pend, &zero)
	// Fixture honesty: the force really ran (the bead was handed back) and the
	// pane really survived it.
	if !slices.Contains(w.Beads.Released, headlessBead) {
		t.Fatalf("fixture: the handoff never reached the pane close: released=%v errors=%v", w.Beads.Released, r1.Errors)
	}
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Fatal("fixture: the no-op close took the pane")
	}
	if !reportHasError(r1, "not confirmed closed") || !reportHasError(r1, "still pending") {
		t.Errorf("errors = %v, want the unconfirmed close reported as pending", r1.Errors)
	}
	if len(led.forced) != 0 || countKind(r1, HandoffForcedKind) != 0 {
		t.Errorf("forced on an unconfirmed close: forced=%v actions=%v", led.forced, r1.Actions)
	}
	if !w.run(headlessBead).Active() || hasEvent(w.journal(headlessBead), events.RunReleased) {
		t.Error("run released on an unconfirmed close")
	}
	if w.S.paneRetiredByHandoff(headlessBead, pane) {
		t.Error("the surviving pane was marked retired, hiding its agent from reconcile")
	}

	w.S.OpenProcess = terminate.KillOpener(w.Kill.kill)
	w.S.Mux = adaptFake(w.Zellij)
	w.advance(time.Minute)
	r2 := w.tickAs(pend, &zero)
	if !reflect.DeepEqual(led.forced, []string{headlessBead + "|" + headlessBead + "|true"}) ||
		countKind(r2, HandoffForcedKind) != 1 {
		t.Fatalf("retry: forced=%v actions=%v errors=%v", led.forced, r2.Actions, r2.Errors)
	}
	if !hasEvent(archivedJournal(t, w, headlessBead), events.RunArchived) {
		t.Error("retry did not archive the run")
	}
	if _, ok := w.Zellij.Pane(pane); ok {
		t.Error("the signalled wrapper's pane is still present")
	}
	if !w.S.paneRetiredByHandoff(headlessBead, pane) {
		t.Error("the confirmed-closed pane is not recorded as retired")
	}
}

// While usage has halted admission, phase 3 must not respawn a lost run — a
// revived pane is admission by another door — and says so with a
// revive-skipped line per run. Across several halted ticks the run stays lost
// and unrevived; the first tick whose orders are no longer halted revives it
// exactly as before.
func TestReviveIsSkippedWhileUsageHalted(t *testing.T) {
	w, _, pane := throttledWorld(t)
	zero := 0
	halted := throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30})
	w.Zellij.RemovePane(pane) // the agent exited; its run is still live in the journal
	spawnsBefore := len(w.Zellij.Spawns)

	for i := range 3 {
		r := w.tickAs(halted, &zero)
		if i == 0 && countKind(r, "lost") != 1 {
			t.Fatalf("fixture: the run was not marked lost: %v", r.Actions)
		}
		if countKind(r, "revived") != 0 || len(w.Zellij.Spawns) != spawnsBefore {
			t.Fatalf("tick %d: a lost run was revived mid-halt: %d new pane(s), actions %v",
				i, len(w.Zellij.Spawns)-spawnsBefore, r.Actions)
		}
		skipped := false
		for _, a := range r.Actions {
			if a.Kind == "revive-skipped" && a.RunID == headlessBead && a.Detail == ReviveHaltedDetail {
				skipped = true
			}
		}
		if !skipped {
			t.Fatalf("tick %d: no revive-skipped %q for %s: %v", i, ReviveHaltedDetail, headlessBead, r.Actions)
		}
		w.advance(time.Minute)
	}

	resumed := w.tickAs(throttleCtx(ThrottleOrders{Level: "none", Pct: 10}), nil)
	if countKind(resumed, "revived") != 1 || len(w.Zellij.Spawns) != spawnsBefore+1 {
		t.Fatalf("not halted: revive did not proceed: %d new pane(s), actions %v",
			len(w.Zellij.Spawns)-spawnsBefore, resumed.Actions)
	}
	if countKind(resumed, "revive-skipped") != 0 {
		t.Fatalf("not halted: revive-skipped still reported: %v", resumed.Actions)
	}
}
