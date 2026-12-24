// A run claimed just before the scheduler process ended, with no pane and no
// spawn record (lotan-rmmq.13), is handed back on the first tick after the
// restart: standalone through bd, so the bead is selected and spawned again;
// in hub-worker mode as a failed LeaseReport, so the hub reopens it.
package scheduler

import (
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

func TestARunClaimedBeforeARestartIsHandedBackAndSpawnedAgain(t *testing.T) {
	w := newWorld(t)
	w.ready(drainBead("tevel-r1", "claimed, then the daemon restarted"))
	// The previous process claimed the bead and journalled run.claimed, then
	// ended before the worktree and the pane.
	if err := w.Beads.Claim("tevel-r1"); err != nil {
		t.Fatal(err)
	}
	w.record("tevel-r1", events.RunClaimed, map[string]any{"bead": "tevel-r1", "title": "claimed, then the daemon restarted"}, events.ActorScheduler)

	report := w.tick()

	if got := actionsOf(report, UnspawnedReleasedKind); len(got) != 1 || got[0].RunID != "tevel-r1" {
		t.Fatalf("%s actions = %v, want one for tevel-r1 (report %+v)", UnspawnedReleasedKind, got, report.Actions)
	}
	if len(w.Beads.Released) != 1 || w.Beads.Released[0] != "tevel-r1" {
		t.Errorf("released beads = %v, want [tevel-r1]", w.Beads.Released)
	}
	run := w.run("tevel-r1")
	if run.Lifecycle != model.LifecycleRunning || paneOrEmpty(run.PaneID) == "" {
		t.Errorf("run after the tick: lifecycle %q pane %q, want it spawned again", run.Lifecycle, paneOrEmpty(run.PaneID))
	}
	if titles := w.paneTitles(worldSlavesTab); !strings.Contains(titles, "tevel-r1") {
		t.Errorf("worker panes = %q, want tevel-r1's", titles)
	}
}

func TestAClaimedRunWhoseBeadIsNoLongerWorkableIsReleasedWithoutReopeningIt(t *testing.T) {
	w := newWorld(t)
	w.record("tevel-r2", events.RunClaimed, map[string]any{"bead": "tevel-r2", "title": "closed meanwhile"}, events.ActorScheduler)
	w.Beads.Statuses["tevel-r2"] = beads.StatusClosed

	report := w.tick()

	if len(actionsOf(report, UnspawnedReleasedKind)) != 1 {
		t.Fatalf("actions = %+v, want one %s", report.Actions, UnspawnedReleasedKind)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("released beads = %v, want none: the bead is closed", w.Beads.Released)
	}
	if run := w.run("tevel-r2"); run.Active() {
		t.Errorf("run lifecycle = %q, want released", run.Lifecycle)
	}
}

func TestHubWorkerHandsBackALeaseClaimedBeforeARestart(t *testing.T) {
	w, _, counting := newWorkerWorld(t)
	w.Beads.Statuses["tevel-h1"] = beads.StatusInProgress
	// The previous process accepted lease-1 and journalled run.claimed, then
	// ended before the spawn; the lease kept being renewed.
	w.record("tevel-h1", events.RunClaimed, map[string]any{
		"bead": "tevel-h1", "title": "leased tevel-h1",
		events.RunClaimedLeaseIDKey: "lease-1", events.RunClaimedFencingTokenKey: 3,
	}, events.ActorScheduler)

	restarted := NewHubWorker()
	w.S.UseHubWorker(restarted)
	report := w.tick()

	if len(actionsOf(report, UnspawnedReleasedKind)) != 1 {
		t.Fatalf("actions = %+v, want one %s", report.Actions, UnspawnedReleasedKind)
	}
	got := reports(restarted.TakeOutbox())
	if len(got) != 1 || got[0].GetLeaseId() != "lease-1" || got[0].GetOutcome() != LeaseOutcomeFailed || got[0].GetFencingToken() != 3 {
		t.Fatalf("reports = %v, want lease-1 failed at fencing 3", got)
	}
	if ids := restarted.RenewIDs(); len(ids) != 0 {
		t.Errorf("renew ids = %v, want none: the lease went back to the hub", ids)
	}
	assertNoLocalTrackerWrites(t, w, counting)
}

func TestAHubLeaseReleasedByHandWhileTheWorkerIsDownIsReportedAtItsStart(t *testing.T) {
	w, hw, counting := newWorkerWorld(t)
	hw.Lease(lease("lease-1", "tevel-h1"))
	w.tick()

	// `lotan release --run tevel-h1` while the worker loop is down: the run
	// is released and archived, its lease handed back through the journal.
	if id, err := HandBackHubLease(w.Store, "tevel-h1", "released by hand"); err != nil || id != "lease-1" {
		t.Fatalf("HandBackHubLease = %q, %v; want lease-1", id, err)
	}
	w.record("tevel-h1", events.RunReleased, map[string]any{"reason": "released by hand"}, events.ActorScheduler)
	if _, err := w.S.archiveRun("tevel-h1", &TickReport{}, nil); err != nil {
		t.Fatal(err)
	}

	restarted := NewHubWorker()
	w.S.UseHubWorker(restarted)
	w.tick()

	got := reports(restarted.TakeOutbox())
	if len(got) != 1 || got[0].GetLeaseId() != "lease-1" || got[0].GetOutcome() != LeaseOutcomeFailed || got[0].GetFencingToken() != 3 {
		t.Fatalf("reports = %v, want lease-1 failed at fencing 3", got)
	}
	assertNoLocalTrackerWrites(t, w, counting)
}

func TestAClaimThisProcessStrandedIsHandedBack(t *testing.T) {
	w := newWorld(t)
	w.ready(drainBead("tevel-r4", "stranded by this process"))
	if err := w.Beads.Claim("tevel-r4"); err != nil {
		t.Fatal(err)
	}
	// An earlier tick of this very process journalled the claim, then failed
	// to journal its release: no start of this process outlives its tick.
	claimed := map[string]any{"bead": "tevel-r4", "title": "stranded by this process"}
	maps.Copy(claimed, claimerStamp())
	w.record("tevel-r4", events.RunClaimed, claimed, events.ActorScheduler)

	report := w.tick()

	if got := actionsOf(report, UnspawnedReleasedKind); len(got) != 1 || got[0].RunID != "tevel-r4" {
		t.Fatalf("%s actions = %v, want one for tevel-r4", UnspawnedReleasedKind, got)
	}
}

func TestAClaimAnotherLiveProcessIsStillStartingIsLeftAlone(t *testing.T) {
	w := newWorld(t)
	w.ready(drainBead("tevel-r3", "being spawned by another process"))
	if err := w.Beads.Claim("tevel-r3"); err != nil {
		t.Fatal(err)
	}
	// A concurrent process (the loop, while this is a hand-run tick) has
	// journalled the claim and is still creating the worktree and the pane.
	claimer := os.Getppid()
	w.record("tevel-r3", events.RunClaimed, map[string]any{
		"bead": "tevel-r3", "title": "being spawned by another process",
		events.RunClaimedClaimerPIDKey: claimer, events.RunClaimedClaimerTokenKey: "other-process",
		events.RunClaimedClaimerStartKey: processStart(claimer),
	}, events.ActorScheduler)

	report := w.tick()

	if got := actionsOf(report, UnspawnedReleasedKind); len(got) != 0 {
		t.Fatalf("%s actions = %v, want none: its claimer is alive", UnspawnedReleasedKind, got)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("released beads = %v, want none", w.Beads.Released)
	}
	if run := w.run("tevel-r3"); run.Lifecycle != model.LifecycleClaimed {
		t.Errorf("run lifecycle = %q, want still claimed", run.Lifecycle)
	}
}
