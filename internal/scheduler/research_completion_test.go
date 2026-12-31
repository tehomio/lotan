// How a research run ends (completion.go, reap.go): Research closes its goal
// bead on publish or releases it to open on abandon, so a research run ends
// when its worker has exited and `bd` no longer shows the bead in_progress,
// and it is reaped without a merged pull request. Real ticks against
// beads.Fake and the multiplexer fake.
package scheduler

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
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

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Research run completion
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

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Research runs that die or are still running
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

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Research runs that die or are still running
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

// -- enrolling a published epic ----------------------------------------------

const researchEpic = "tevel-e1"

// epicRecord is an open epic bead.
func epicRecord(id string) beads.Record {
	return beads.Bead(id, "Epic "+id, beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
}

// publishedEpic registers researchEpic with n workable children (also the
// ready list, so a drain over the epic can spawn them) and returns them.
func publishedEpic(w *world, n int) []beads.Record {
	w.Beads.Records[researchEpic] = epicRecord(researchEpic)
	var kids []beads.Record
	for i := 1; i <= n; i++ {
		kids = append(kids, drainBead(fmt.Sprintf("%s.%d", researchEpic, i), "Child"))
	}
	w.Beads.ChildrenByParent[researchEpic] = kids
	w.Beads.ReadyBeads = kids
	return kids
}

// reportsResearchEnd journals the pane's research.end phase with detail.
func (w *world) reportsResearchEnd(detail string) {
	w.t.Helper()
	w.record(researchBead, events.WorkerPhase, map[string]any{"phase": "research.end", "detail": detail}, events.ActorWorker)
}

// publishes has the live research run report detail, exit and close its goal
// bead, as Research does on publish.
func (w *world) publishes(detail string) {
	w.t.Helper()
	if detail != "" {
		w.reportsResearchEnd(detail)
	}
	w.workerExits(researchBead, 0)
	w.Beads.WorkerCloses(researchBead)
}

func (w *world) drainEntry(epic string) *model.Focus {
	w.t.Helper()
	board, err := w.Store.LoadBoard()
	if err != nil {
		w.t.Fatalf("load board: %v", err)
	}
	for _, f := range board.Focuses {
		if f.Epic == epic {
			return &f
		}
	}
	return nil
}

func actionDetail(report TickReport, kind string) (string, bool) {
	for _, a := range report.Actions {
		if a.Kind == kind && a.RunID == researchBead {
			return a.Detail, true
		}
	}
	return "", false
}

// assertEndedAndReaped pins that enrolment never held the run back.
func assertEndedAndReaped(t *testing.T, report TickReport) {
	t.Helper()
	if !hasAction(report, "bead-closed") || !hasAction(report, "archived") {
		t.Errorf("the research run was not ended and reaped: %v", report.Actions)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Dispatched Research auto-drains published epics on completion
// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Accepted Research epics enroll safely and idempotently
func TestResearchPublishEnrollsItsEpicAndSpawnsItsChildrenInTheSameTick(t *testing.T) {
	w := dispatchedResearchWorld(t)
	kids := publishedEpic(w, 2)
	w.publishes("bead=" + researchBead + " outcome=published epic=" + researchEpic + " change=my-change drain=yes")

	report := w.tick()

	entry := w.drainEntry(researchEpic)
	if entry == nil || entry.SetBy != "research" || entry.Note != "research:my-change" || entry.MaxPriority != nil {
		t.Fatalf("drain entry = %+v, want the epic enrolled by research with note research:my-change", entry)
	}
	if detail, ok := actionDetail(report, ResearchDrainAddedKind); !ok || !strings.Contains(detail, researchEpic) {
		t.Errorf("research-drain-added = %q, %v (actions %v)", detail, ok, report.Actions)
	}
	assertEndedAndReaped(t, report)
	for _, kid := range kids {
		if !slicesContains(w.Beads.Claimed, kid.ID) {
			t.Errorf("claimed = %v, want %s spawned in the same tick", w.Beads.Claimed, kid.ID)
		}
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
}

func slicesContains(list []string, id string) bool {
	for _, s := range list {
		if s == id {
			return true
		}
	}
	return false
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Accepted Research epics enroll safely and idempotently
func TestResearchPublishWithoutADrainRequestEnrollsNothing(t *testing.T) {
	cases := map[string]string{
		"drain=no":   "outcome=published epic=" + researchEpic + " change=c drain=no",
		"abandoned":  "outcome=abandoned epic=" + researchEpic + " drain=yes",
		"no epic":    "outcome=published change=c drain=yes",
		"no outcome": "epic=" + researchEpic + " drain=yes",
		"legacy":     "",
	}
	for name, detail := range cases {
		t.Run(name, func(t *testing.T) {
			w := dispatchedResearchWorld(t)
			publishedEpic(w, 1)
			w.publishes(detail)

			report := w.tick()

			if entry := w.drainEntry(researchEpic); entry != nil {
				t.Errorf("drain entry = %+v, want none", entry)
			}
			if hasAction(report, ResearchDrainAddedKind) || hasAction(report, ResearchDrainSkippedKind) || len(report.Errors) != 0 {
				t.Errorf("actions %v errors %v, want enrolment to be a silent no-op", report.Actions, report.Errors)
			}
			assertEndedAndReaped(t, report)
		})
	}
}

func TestResearchPublishRejectsAnInvalidEpicIdWithoutAskingBd(t *testing.T) {
	for name, epic := range map[string]string{
		"option-like": "-rf",
		"escape":      "e1\x1b[31m\x07evil",
	} {
		t.Run(name, func(t *testing.T) {
			w := dispatchedResearchWorld(t)
			w.Beads.ShowErrors = map[string]error{epic: errors.New("must not be shown")}
			w.publishes("outcome=published drain=yes epic=" + epic)

			report := w.tick()

			if len(report.Errors) == 0 || !hasError(report, "not a bead id") {
				t.Fatalf("errors = %v, want an invalid-epic-id warning", report.Errors)
			}
			for _, e := range report.Errors {
				if strings.ContainsAny(e, "\x1b\x07") || strings.Contains(e, "must not be shown") {
					t.Errorf("error %q carries a control character or reached bd", e)
				}
			}
			if hasAction(report, ResearchDrainAddedKind) {
				t.Errorf("an invalid epic id was enrolled: %v", report.Actions)
			}
			if board, _ := w.Store.LoadBoard(); len(board.Focuses) != 0 {
				t.Errorf("focuses = %v, want none", board.Focuses)
			}
			assertEndedAndReaped(t, report)
		})
	}
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Accepted Research epics enroll safely and idempotently
func TestResearchPublishKeepsAnAlreadyDrainedEpicAsItIs(t *testing.T) {
	w := dispatchedResearchWorld(t)
	publishedEpic(w, 1)
	w.record(config.SchedulerRunID, events.FocusSet, map[string]any{
		"epic": researchEpic, "set_by": "aaron", "note": "keep me", "max_priority": 1,
		events.FocusSetModeKey: events.FocusSetModeAdd,
	}, events.ActorHuman)
	setsBefore := len(w.schedulerEvents(events.FocusSet))
	w.publishes("outcome=published epic=" + researchEpic + " change=c drain=yes")

	report := w.tick()

	if entry := w.drainEntry(researchEpic); entry == nil || entry.SetBy != "aaron" || entry.Note != "keep me" ||
		entry.MaxPriority == nil || *entry.MaxPriority != 1 {
		t.Errorf("drain entry = %+v, want the existing ceiling, note and owner kept", entry)
	}
	if got := len(w.schedulerEvents(events.FocusSet)); got != setsBefore {
		t.Errorf("focus.set events = %d, want the %d already journaled", got, setsBefore)
	}
	if !hasAction(report, ResearchDrainSkippedKind) || hasAction(report, ResearchDrainAddedKind) || len(report.Errors) != 0 {
		t.Errorf("actions %v errors %v, want one skipped action", report.Actions, report.Errors)
	}
	assertEndedAndReaped(t, report)
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Accepted Research epics enroll safely and idempotently
func TestResearchPublishWarnsWhenItsEpicCannotBeEnrolled(t *testing.T) {
	manual := fmt.Sprintf("`%s drain add %s`", config.Program, researchEpic)
	cases := []struct {
		name       string
		setup      func(w *world)
		wantError  string
		wantAction string
	}{
		{"contains an active drain", func(w *world) {
			publishedEpic(w, 0)
			sub := researchEpic + ".s"
			subRecord := epicRecord(sub)
			subRecord.Parent = researchEpic
			w.Beads.Records[sub] = subRecord
			w.Beads.ChildrenByParent[researchEpic] = []beads.Record{epicRecord(sub)}
			w.Beads.ChildrenByParent[sub] = []beads.Record{drainBead(sub+".1", "Child")}
			drainsSet(w, sub, true)
		}, "contains active drain " + researchEpic + ".s", ""},
		{"beneath an active drain", func(w *world) {
			publishedEpic(w, 1)
			w.Beads.Records["tevel-p"] = epicRecord("tevel-p")
			child := w.Beads.Records[researchEpic]
			child.Parent = "tevel-p"
			w.Beads.Records[researchEpic] = child
			w.Beads.ChildrenByParent["tevel-p"] = []beads.Record{epicRecord(researchEpic)}
			drainsSet(w, "tevel-p", true)
		}, "", ResearchDrainSkippedKind},
		{"no unfinished children", func(w *world) { publishedEpic(w, 0) }, "no unfinished child beads", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := dispatchedResearchWorld(t)
			tc.setup(w)
			focusesBefore := len(w.schedulerEvents(events.FocusSet))
			w.publishes("outcome=published epic=" + researchEpic + " change=c drain=yes")

			report := w.tick()

			if got := len(w.schedulerEvents(events.FocusSet)); got != focusesBefore {
				t.Errorf("focus.set events = %d, want %d: nothing is written on a skip", got, focusesBefore)
			}
			if w.drainEntry(researchEpic) != nil {
				t.Errorf("the epic was enrolled")
			}
			if tc.wantError != "" {
				if !hasError(report, tc.wantError) || !hasError(report, manual) {
					t.Errorf("errors = %v, want %q and the manual command %s", report.Errors, tc.wantError, manual)
				}
			} else if len(report.Errors) != 0 || !hasAction(report, tc.wantAction) {
				t.Errorf("actions %v errors %v, want a %s action and no error", report.Actions, report.Errors, tc.wantAction)
			}
			assertEndedAndReaped(t, report)
		})
	}
}

func TestResearchPublishTrackerErrorWarnsAndStillReaps(t *testing.T) {
	w := dispatchedResearchWorld(t)
	publishedEpic(w, 1)
	w.Beads.ShowErrors = map[string]error{researchEpic: errors.New("bd is down")}
	w.publishes("outcome=published epic=" + researchEpic + " change=c drain=yes")

	report := w.tick()

	manual := fmt.Sprintf("run `%s drain add %s` manually", config.Program, researchEpic)
	if !hasError(report, "bd is down") || !hasError(report, manual) {
		t.Errorf("errors = %v, want the cause and %q", report.Errors, manual)
	}
	if w.drainEntry(researchEpic) != nil {
		t.Errorf("the epic was enrolled despite the tracker error")
	}
	assertEndedAndReaped(t, report)
}

// inProgressOnce reports the research bead in_progress on its first status
// read, then what the Fake holds: the bead is handed back between the
// completion phase and the dead-worker phase of one tick.
type inProgressOnce struct {
	*beads.Fake
	served bool
}

func (b *inProgressOnce) StatusOf(id string) (string, error) {
	if id == researchBead && !b.served {
		b.served = true
		return beads.StatusInProgress, nil
	}
	return b.Fake.StatusOf(id)
}

func TestResearchHandedBackAfterCompletionPhaseStillEnrolsItsEpic(t *testing.T) {
	w := dispatchedResearchWorld(t)
	publishedEpic(w, 1)
	w.publishes("outcome=published epic=" + researchEpic + " change=c drain=yes")
	w.advance(10 * time.Minute) // past the dead-worker grace
	w.S.Beads = &inProgressOnce{Fake: w.Beads}

	report := w.tick()

	if hasAction(report, "released-dead-worker") {
		t.Errorf("a handed-back research bead was released as a dead worker: %v", report.Actions)
	}
	if w.drainEntry(researchEpic) == nil || !hasAction(report, ResearchDrainAddedKind) {
		t.Errorf("the epic was not enrolled (actions %v errors %v)", report.Actions, report.Errors)
	}
	assertEndedAndReaped(t, report)
}
