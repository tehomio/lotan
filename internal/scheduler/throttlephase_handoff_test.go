// Tests for phase 0.5 (usage handoffs) and resume-first admission, over the
// headless world fixture (a context names the fleet, so the conductor-shaped
// path the throttle really takes is the one exercised).
package scheduler

import (
	"errors"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestThrottleNoOrdersOrNoLedgerIsByteIdentical(t *testing.T) {
	run := func(withLedger bool, ctx *FleetContext) []Action {
		w := newWorld(t, worldHeadless())
		if withLedger {
			w.S.Handoffs = &fakeHandoffs{}
		}
		headlessSpawn(t, w, headlessBead)
		actions := w.tickAs(ctx, nil).Actions
		// Fixture honesty: the run is live and the orders (when present) name it, so
		// a phase that acted would have typed into the pane and archived the run.
		if !w.run(headlessBead).Active() || len(w.Zellij.Written) != 0 {
			t.Fatalf("throttle acted: active=%v typed=%v", w.run(headlessBead).Active(), w.Zellij.Written)
		}
		return actions
	}
	base := run(false, headlessContext())
	if got := run(true, headlessContext()); !reflect.DeepEqual(got, base) {
		t.Errorf("ledger without orders changed the tick: %v vs %v", got, base)
	}
	orders := throttleCtx(ThrottleOrders{Level: "halted", Pct: 99, RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}})
	if got := run(false, orders); !reflect.DeepEqual(got, base) {
		t.Errorf("orders without a ledger changed the tick (nil Handoffs must be off): %v vs %v", got, base)
	}
}

func TestThrottleRequestTypesNoticeAndJournalsIt(t *testing.T) {
	w, led, pane := throttledWorld(t)
	ctx := throttleCtx(ThrottleOrders{Level: "80%", Pct: 83, GraceSeconds: 120,
		RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}})

	report := w.tickAs(ctx, nil)

	want := HandoffNotice(83, "80%", headlessBead, 120)
	var got []string
	for _, wr := range w.Zellij.Written {
		if wr[0] == pane {
			got = append(got, wr[1])
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("typed into pane = %q, want [%q]", got, want)
	}
	for _, r := range want {
		if r > 126 || r < 32 {
			t.Fatalf("notice is not one line of ASCII: %q", want)
		}
	}
	brief := findEvent(w.journal(headlessBead), events.RunBriefed)
	if brief == nil || brief.Data["reason"] != "usage-throttle" || brief.Data["text"] != want {
		t.Errorf("run.briefed = %+v, want text+reason usage-throttle", brief)
	}
	if !reflect.DeepEqual(led.requested, []string{headlessBead + "|" + headlessBead + "||80%"}) {
		t.Errorf("Requested = %v", led.requested)
	}
	if !reflect.DeepEqual(led.requestPct, []float64{83}) {
		t.Errorf("Requested pct = %v, want [83]", led.requestPct)
	}
	if !led.requestAt[0].Equal(w.clock.now) {
		t.Errorf("Requested at %v, want the scheduler clock %v", led.requestAt[0], w.clock.now)
	}
	if countKind(report, HandoffRequestedKind) != 1 {
		t.Errorf("actions = %v", report.Actions)
	}
}

func TestThrottleCrossTickRequestThenForce(t *testing.T) {
	rec := telemetrytest.Install(t) // before the world: Scheduler.Telemetry defaults to Current
	w, led, pane := throttledWorld(t)
	t0 := w.clock.now
	wt := w.run(headlessBead).Worktree
	if wt == "" {
		t.Fatal("fixture: run has no worktree")
	}
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if !w.S.Config.Worktree.RemoveOnArchive {
		t.Fatal("fixture: RemoveOnArchive must be on for the KEPT claim to mean anything")
	}
	orders := ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 120,
		RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}
	w.tickAs(throttleCtx(orders), nil)

	pend := ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 120,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}}
	w.advance(60 * time.Second)
	r1 := w.tickAs(throttleCtx(pend), nil)
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Fatal("pane released before the grace elapsed")
	}
	if len(w.Beads.Released) != 0 || len(led.forced) != 0 || countKind(r1, HandoffForcedKind) != 0 {
		t.Fatalf("forced early: released=%v forced=%v", w.Beads.Released, led.forced)
	}

	w.advance(60 * time.Second)
	r2 := w.tickAs(throttleCtx(pend), nil)
	if _, ok := w.Zellij.Pane(pane); ok {
		t.Error("pane still present after the grace")
	}
	if !reflect.DeepEqual(w.terminated(), []int{4242}) {
		t.Errorf("Kill got %v, want the wrapper pid 4242", w.terminated())
	}
	if !reflect.DeepEqual(w.Beads.Released, []string{headlessBead}) ||
		!strings.Contains(w.Beads.ReleasedReasons[headlessBead], "KEPT") {
		t.Errorf("release = %v / %q", w.Beads.Released, w.Beads.ReleasedReasons[headlessBead])
	}
	arch := archivedJournal(t, w, headlessBead)
	if !hasEvent(arch, events.RunReleased) || !hasEvent(arch, events.RunArchived) {
		t.Errorf("archived journal lacks released/archived")
	}
	if !reflect.DeepEqual(led.forced, []string{headlessBead + "|" + headlessBead + "|true"}) {
		t.Errorf("Forced = %v", led.forced)
	}
	if countKind(r2, HandoffForcedKind) != 1 {
		t.Errorf("actions = %v", r2.Actions)
	}
	if len(led.forcedDetail) != 1 || !strings.Contains(led.forcedDetail[0], "resume first") ||
		!strings.Contains(led.forcedDetail[0], "asked at") {
		t.Errorf("Forced detail = %v", led.forcedDetail)
	}
	runSpans := sinkRunSpans(t, rec)
	if len(runSpans) != 1 {
		t.Fatalf("run spans = %d, want exactly one for the forced handoff", len(runSpans))
	}
	for key, want := range map[string]string{
		"lotan.session.outcome":        "released",
		"lotan.session.release_reason": "throttle_handoff",
		"lotan.bead.id":                headlessBead,
	} {
		if got := sessCoreAttr(runSpans[0], key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	tickAssertNoDomain(t, runSpans[0])
	if runSpans[0].EndTime.Before(runSpans[0].StartTime) {
		t.Errorf("run span End %v precedes Start %v", runSpans[0].EndTime, runSpans[0].StartTime)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Errorf("worktree gone: %v", err)
	}
	if removeCalls(w) != 0 {
		t.Errorf("a worktree removal was attempted: %v", w.Runner.Calls)
	}
}

func attemptsFailed(w *world) int {
	n := 0
	recs, _ := journal.Read(w.Store.JournalPath(config.SchedulerRunID))
	for _, e := range recs {
		if e.Event == events.BeadAttemptFailed {
			n++
		}
	}
	return n
}

// The load-bearing ordering test: an agent that exited after writing its
// handoff must be archived by the handoff phase BEFORE reconcile marks it lost
// and revive respawns it. The grace is far longer than the elapsed time so ONLY
// the pane-gone / worker-exited clause can force it (no `due` backstop).
//
// What pins "before reconcile": reconcile would journal run.lost and report a
// "lost" action for a vanished pane; running first leaves neither behind.
// (Phase 0.5 also forces Lost runs, so the outcome alone cannot tell.) The
// worker-exited variant has its pane present, so reconcile does nothing to it;
// there the ordering that matters is against dead-workers, and the variant
// pins the WorkerExited clause itself.
func TestThrottleExitedAgentIsForcedBeforeReviveOrDeadWorkers(t *testing.T) {
	for _, variant := range []struct {
		name string
		exit func(t *testing.T, w *world, pane string)
	}{
		{"pane-gone", exitByLosingThePane},
		{"worker-exited-pane-present", exitWithThePanePresent},
	} {
		t.Run(variant.name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			t0 := w.clock.now
			w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 3600,
				RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), nil)
			spawnsBefore := len(w.Zellij.Spawns)

			variant.exit(t, w, pane)
			report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 3600,
				Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}}), nil)

			if len(led.forced) != 1 || countKind(report, HandoffForcedKind) != 1 {
				t.Fatalf("not forced: %v %v", led.forced, report.Actions)
			}
			assertNoLaterPhaseActed(t, w, report, spawnsBefore)
		})
	}
}

// exitByLosingThePane: the agent exited and its pane went with it.
func exitByLosingThePane(_ *testing.T, w *world, pane string) {
	w.Zellij.RemovePane(pane)
	w.advance(time.Second)
}

// exitWithThePanePresent: the wrapper reported its exit and zellij kept the
// pane; the clock moves past the dead-worker grace, far inside the handoff's.
func exitWithThePanePresent(t *testing.T, w *world, pane string) {
	t.Helper()
	w.record(headlessBead, events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": w.run(headlessBead).SpawnToken}, events.ActorWorker)
	if !w.run(headlessBead).WorkerExited() {
		t.Fatal("fixture: worker not exited")
	}
	w.advance(10 * time.Minute)
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Fatal("fixture: pane must be present in this variant")
	}
}

// assertNoLaterPhaseActed: the handoff phase archived the run before
// reconcile (lost), revive (respawn) or dead-workers (failed attempt) could.
func assertNoLaterPhaseActed(t *testing.T, w *world, report TickReport, spawnsBefore int) {
	t.Helper()
	if len(w.Zellij.Spawns) != spawnsBefore {
		t.Errorf("revive respawned the retired run: %d new pane(s)", len(w.Zellij.Spawns)-spawnsBefore)
	}
	if n := attemptsFailed(w); n != 0 {
		t.Errorf("dead-workers tallied %d failed attempt(s)", n)
	}
	if countKind(report, "released-dead-worker") != 0 || countKind(report, "lost") != 0 {
		t.Errorf("a later phase got to the run first: %v", report.Actions)
	}
	arch := archivedJournal(t, w, headlessBead)
	if !hasEvent(arch, events.RunArchived) {
		t.Error("not archived")
	}
	if hasEvent(arch, events.RunLost) {
		t.Error("reconcile marked the run lost before the handoff phase forced it")
	}
}

// A request for a run that is ALSO pending is not repeated: the pane was
// already asked, and a second notice/Requested would reset the grace.
func TestThrottleRequestForAlreadyPendingRunIsNotRepeated(t *testing.T) {
	w, led, _ := throttledWorld(t)
	w.Zellij.Written = nil
	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 600,
		RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}},
		Pending:        []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now}}}), nil)
	if len(w.Zellij.Written) != 0 || len(led.requested) != 0 || countKind(report, HandoffRequestedKind) != 0 {
		t.Errorf("re-requested a pending run: typed=%v requested=%v", w.Zellij.Written, led.requested)
	}
	if len(led.forced) != 0 || !w.run(headlessBead).Active() {
		t.Errorf("fixture: grace not yet due, yet forced=%v active=%v", led.forced, w.run(headlessBead).Active())
	}
}

func TestThrottleErrorPaths(t *testing.T) {
	pend := func(w *world, grace float64) *FleetContext {
		return throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: grace,
			Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now.Add(-time.Hour)}}})
	}
	hasErr := func(r TickReport, sub string) bool {
		for _, e := range r.Errors {
			if strings.Contains(e, sub) {
				return true
			}
		}
		return false
	}

	t.Run("write-chars-error-skips-the-request", func(t *testing.T) {
		w, led, _ := throttledWorld(t)
		w.S.Mux = adaptFake(failingZellij{Client: w.Zellij, writeErr: errors.New("boom")})
		report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 120,
			RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), nil)
		if !hasErr(report, "could not request handoff") {
			t.Errorf("errors = %v", report.Errors)
		}
		if len(led.requested) != 0 || hasEvent(w.journal(headlessBead), events.RunBriefed) {
			t.Errorf("a failed request was recorded: %v", led.requested)
		}
	})
	// A failed status read or hand-back stops the sequence where it stands (as
	// dead-workers' does): nothing closed, released, journaled or archived, so
	// the handoff stays pending; the next tick, with `bd` back, completes it.
	for _, tc := range []struct {
		name, errSub string
		inject       func(w *world)
	}{
		{"status-error-leaves-handoff-pending-then-retries", "could not read the bead's status",
			func(w *world) { w.S.Beads = failingBeads{Client: w.Beads, statusErr: errors.New("bd down")} }},
		{"release-error-leaves-handoff-pending-then-retries", "could not hand the bead back",
			func(w *world) { w.S.Beads = failingBeads{Client: w.Beads, releaseErr: errors.New("nope")} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			tc.inject(w)
			report := w.tickAs(pend(w, 60), nil)
			assertHandoffStillPending(t, w, led, pane, report, tc.errSub)
			w.S.Beads = w.Beads
			w.advance(time.Minute)
			report = w.tickAs(pend(w, 60), nil)
			assertHandoffCompleted(t, w, led, report)
		})
	}
	t.Run("note-error-is-reported", func(t *testing.T) {
		w, led, _ := throttledWorld(t)
		w.Beads.Statuses[headlessBead] = "in_review"
		w.S.Beads = failingBeads{Client: w.Beads, noteErr: errors.New("nope")}
		report := w.tickAs(pend(w, 60), nil)
		if !hasErr(report, "could not note the bead") {
			t.Errorf("errors = %v", report.Errors)
		}
		if len(led.forced) != 1 || !hasEvent(archivedJournal(t, w, headlessBead), events.RunArchived) {
			t.Errorf("forced=%v", led.forced)
		}
	})
}

func TestThrottleLostRunIsForcedImmediatelyWithoutTyping(t *testing.T) {
	// The pane is deliberately LEFT in the snapshot, so the snapshot-miss clause
	// cannot be what forces the run. NOTE: foldRunLost also nils run.PaneID, so
	// the PaneID==nil clause backs the run.Lost clause up; deleting run.Lost
	// alone is an EQUIVALENT mutant for any fold-derived state (confirmed by
	// mutation) and this test does not claim to pin it.
	w, led, pane := throttledWorld(t)
	w.record(headlessBead, events.RunLost, map[string]any{}, events.ActorScheduler)
	if !w.run(headlessBead).Lost {
		t.Fatal("fixture: run not lost")
	}
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Fatal("fixture: pane must still exist")
	}
	w.Zellij.Written = nil
	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, GraceSeconds: 120, Halted: true,
		RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), nil)
	if len(w.Zellij.Written) != 0 {
		t.Errorf("typed into a lost run: %v", w.Zellij.Written)
	}
	// The request is still journaled (before the force, so a failed force is
	// pending), but nothing is typed and no handoff-requested is reported.
	if len(led.requested) != 1 || len(led.forced) != 1 || countKind(report, HandoffForcedKind) != 1 ||
		countKind(report, HandoffRequestedKind) != 0 {
		t.Errorf("requested=%v forced=%v", led.requested, led.forced)
	}
	if len(led.forcedDetail) != 1 || !strings.Contains(led.forcedDetail[0], "no pane to ask") {
		t.Errorf("detail = %v", led.forcedDetail)
	}
}
