// How a research run ends (completion.go, reap.go): Research closes its goal
// bead on publish or releases it to open on abandon, so a research run ends
// when its worker has exited and `bd` no longer shows the bead in_progress,
// and it is reaped without a merged pull request. Real ticks against
// beads.Fake and the multiplexer fake.
package scheduler

import (
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// dispatchedResearchWorld is researchWorld one tick on: the research run is
// live in its pane, its bead claimed (in_progress).
func dispatchedResearchWorld(t *testing.T, opts ...worldOption) *world {
	t.Helper()
	w := researchWorld(t, opts...)
	w.tick()
	run := w.run(researchBead)
	if !run.IsResearch() || run.PaneID == nil {
		t.Fatalf("fixture: no live research run: %+v", run)
	}
	return w
}

// workerExits journals the run's wrapper reporting its agent's exit.
func (w *world) workerExits(runID string, code int) {
	w.t.Helper()
	w.record(runID, events.WorkerFinished,
		map[string]any{"exit_code": code, "spawn": w.run(runID).SpawnToken}, events.ActorWorker)
	if !w.run(runID).WorkerExited() {
		w.t.Fatalf("fixture: %s does not read as having exited", runID)
	}
}

func TestResearchRunEndsWhenItsBeadIsHandedBack(t *testing.T) {
	w := dispatchedResearchWorld(t)
	paneID := paneOrEmpty(w.run(researchBead).PaneID)
	w.workerExits(researchBead, 0)
	w.Beads.Statuses[researchBead] = beads.StatusOpen // handed back

	report := w.tick()

	var detail string
	for _, action := range report.Actions {
		if action.Kind == "bead-closed" && action.RunID == researchBead {
			detail = action.Detail
		}
	}
	if detail != ResearchEndedReason {
		t.Fatalf("bead-closed detail = %q, want %q (actions %v)", detail, ResearchEndedReason, report.Actions)
	}
	archived := archivedJournal(t, w, researchBead)
	closed := findEvent(archived, events.RunBeadClosed)
	want := map[string]any{"reported_by_pane": false, events.BeadClosedReasonKey: ResearchEndedReason}
	if closed == nil || !reflect.DeepEqual(closed.Data, want) {
		t.Errorf("run.bead_closed = %+v, want data %v", closed, want)
	}
	reaped := findEvent(archived, events.RunReaped)
	if reaped == nil || reaped.Data["reason"] != ResearchReapedReason {
		t.Errorf("run.reaped = %+v, want reason %q", reaped, ResearchReapedReason)
	}
	if !hasAction(report, "archived") {
		t.Errorf("the ended research run was not reaped in the same tick: %v", report.Actions)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Errorf("pane %s survived the reap", paneID)
	}
	if len(w.Beads.Released) != 0 || len(w.Beads.Closed) != 0 {
		t.Errorf("released = %v closed = %v, want the scheduler to touch the bead not at all",
			w.Beads.Released, w.Beads.Closed)
	}
}

func TestResearchRunEndsWhenItsBeadIsClosed(t *testing.T) {
	// The publish ending: Research closes its goal bead, and the run ends and
	// is reaped by the same rule as the abandon ending, under the same reasons.
	// The literals pin the reason strings byte-identical across the change.
	const (
		wantEnded   = "research ended — bd shows the goal bead handed back"
		wantReaped  = "research ended; the pane handed its goal bead back"
		wantSkipped = "research ended — its worker exited and bd shows the goal bead handed back"
	)
	for got, want := range map[string]string{
		ResearchEndedReason:   wantEnded,
		ResearchReapedReason:  wantReaped,
		researchReviveSkipped: wantSkipped,
	} {
		if got != want {
			t.Errorf("reason constant = %q, want %q", got, want)
		}
	}

	w := dispatchedResearchWorld(t)
	paneID := paneOrEmpty(w.run(researchBead).PaneID)
	w.workerExits(researchBead, 0)
	w.Beads.WorkerCloses(researchBead) // closed on publish

	report := w.tick()

	var detail string
	for _, action := range report.Actions {
		if action.Kind == "bead-closed" && action.RunID == researchBead {
			detail = action.Detail
		}
	}
	if detail != wantEnded {
		t.Fatalf("bead-closed detail = %q, want %q (actions %v)", detail, wantEnded, report.Actions)
	}
	archived := archivedJournal(t, w, researchBead)
	closed := findEvent(archived, events.RunBeadClosed)
	want := map[string]any{"reported_by_pane": false, events.BeadClosedReasonKey: wantEnded}
	if closed == nil || !reflect.DeepEqual(closed.Data, want) {
		t.Errorf("run.bead_closed = %+v, want data %v", closed, want)
	}
	reaped := findEvent(archived, events.RunReaped)
	if reaped == nil || reaped.Data["reason"] != wantReaped {
		t.Errorf("run.reaped = %+v, want reason %q", reaped, wantReaped)
	}
	if !hasAction(report, "archived") {
		t.Errorf("the ended research run was not reaped in the same tick: %v", report.Actions)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Errorf("pane %s survived the reap", paneID)
	}
	if len(w.Beads.Released) != 0 || len(w.Beads.Closed) != 1 || w.Beads.Closed[0] != researchBead {
		t.Errorf("released = %v closed = %v, want only the worker's own close",
			w.Beads.Released, w.Beads.Closed)
	}
}

func TestResearchRunWithBeadInProgressIsADeadWorker(t *testing.T) {
	// The positive control is shared with build: a build run in the same
	// position takes the very same path.
	cases := []struct {
		name  string
		setup func(t *testing.T) (*world, string)
	}{
		{"research", func(t *testing.T) (*world, string) {
			return dispatchedResearchWorld(t), researchBead
		}},
		{"build (control)", func(t *testing.T) (*world, string) {
			w := newWorld(t, withResearchCommand())
			w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
			w.tick()
			w.Beads.ReadyBeads = nil
			return w, "tevel-a1"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, runID := tc.setup(t)
			if status := w.Beads.Statuses[runID]; status != beads.StatusInProgress {
				t.Fatalf("fixture: %s is %q, want in_progress", runID, status)
			}
			w.workerExits(runID, 1)
			w.advance(10 * time.Minute) // past the dead-worker grace

			report := w.tick()

			if !hasAction(report, "released-dead-worker") {
				t.Errorf("not released as a dead worker: %v", report.Actions)
			}
			if hasAction(report, "bead-closed") {
				t.Errorf("a bead still in_progress was marked closed: %v", report.Actions)
			}
			if len(w.Beads.Released) != 1 || w.Beads.Released[0] != runID {
				t.Errorf("released = %v, want [%s]", w.Beads.Released, runID)
			}
		})
	}
}

func TestResearchRunWaitsForItsWorkerToExit(t *testing.T) {
	for _, status := range []string{beads.StatusOpen, beads.StatusClosed} {
		t.Run(status, func(t *testing.T) {
			w := dispatchedResearchWorld(t)
			paneID := paneOrEmpty(w.run(researchBead).PaneID)
			w.Beads.Statuses[researchBead] = status

			report := w.tick()

			if hasAction(report, "bead-closed") || hasAction(report, "archived") {
				t.Errorf("a research run whose worker is still running was ended: %v", report.Actions)
			}
			if run := w.run(researchBead); run.BeadClosed || !run.Active() {
				t.Errorf("run = closed %v active %v, want it live", run.BeadClosed, run.Active())
			}
			if _, ok := w.Zellij.Pane(paneID); !ok {
				t.Errorf("pane %s was culled", paneID)
			}
		})
	}
	// Control: a build run whose bead closed IS ended without its worker exiting.
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.WorkerCloses("tevel-a1")
	if report := w.tick(); !hasAction(report, "bead-closed") {
		t.Errorf("control: the build run's closed bead was not noticed: %v", report.Actions)
	}
}

func TestResearchRunIgnoresRequirePRMerged(t *testing.T) {
	requirePR := worldConfig(func(c *config.Config) { c.Reap.RequirePRMerged = true })

	w := dispatchedResearchWorld(t, requirePR)
	w.workerExits(researchBead, 0)
	w.Beads.Statuses[researchBead] = beads.StatusOpen
	report := w.tick()
	if !hasAction(report, "archived") {
		t.Errorf("require_pr_merged held a research run: %v (errors %v)", report.Actions, report.Errors)
	}
	if hasError(report, "reap.require_pr_merged") {
		t.Errorf("a research run was reported against require_pr_merged: %v", report.Errors)
	}

	// Control: a build run with its bead closed and no merged PR is held.
	b := newWorld(t, requirePR)
	b.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	b.tick()
	b.Beads.WorkerCloses("tevel-a1")
	held := b.tick()
	if hasAction(held, "archived") || !hasError(held, "reap.require_pr_merged") {
		t.Errorf("control: the build run was not held by require_pr_merged: %v %v", held.Actions, held.Errors)
	}
	if run := b.run("tevel-a1"); run.Lifecycle == model.LifecycleArchived {
		t.Errorf("control: the build run was archived")
	}
}

func TestResearchRunLostAfterItEndedIsNotRevived(t *testing.T) {
	t.Run("ended: ended and reaped, not relaunched", func(t *testing.T) {
		w := dispatchedResearchWorld(t)
		paneID := paneOrEmpty(w.run(researchBead).PaneID)
		w.workerExits(researchBead, 0)
		w.Beads.Statuses[researchBead] = beads.StatusOpen // handed back
		w.Zellij.RemovePane(paneID)                       // closed before the next tick
		spawnsBefore := len(w.Zellij.Spawns)

		report := w.tick()

		if hasAction(report, "revived") || len(w.Zellij.Spawns) != spawnsBefore {
			t.Errorf("an ended research run was relaunched: %v", report.Actions)
		}
		var skipped string
		for _, action := range report.Actions {
			if action.Kind == "revive-skipped" && action.RunID == researchBead {
				skipped = action.Detail
			}
		}
		if skipped != researchReviveSkipped {
			t.Errorf("revive-skipped detail = %q, want %q", skipped, researchReviveSkipped)
		}
		if !hasAction(report, "bead-closed") || !hasAction(report, "archived") {
			t.Errorf("the ended run was not ended and reaped in the same tick: %v", report.Actions)
		}
	})

	t.Run("still in_progress: revived like any run", func(t *testing.T) {
		w := dispatchedResearchWorld(t)
		paneID := paneOrEmpty(w.run(researchBead).PaneID)
		w.workerExits(researchBead, 1)
		w.Zellij.RemovePane(paneID)

		report := w.tick()

		if !hasAction(report, "revived") {
			t.Errorf("a lost research run still holding its bead was not revived: %v", report.Actions)
		}
	})
}
