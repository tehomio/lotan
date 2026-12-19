package scheduler

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// parkRun spawns tevel-a1, gives its pane a live wrapper (pid 4242) and returns its pane id.
func parkRun(t *testing.T, w *world) string {
	t.Helper()
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil
	paneID := w.workerPanes(worldSlavesTab)[0].PaneID
	w.record("tevel-a1", events.WorkerStarted,
		map[string]any{"pid": 4242, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	w.registerWrapper(4242, paneID)
	return paneID
}

func parkExhaust(w *world) {
	w.record("tevel-a1", events.RunExhausted,
		map[string]any{"reason": "verifier REFUTED 3 rounds", "node": "pkg-x.verify"}, events.ActorWorker)
}

var errBd = errors.New("bd is down")

func actionOf(report TickReport, kind string) (Action, bool) {
	for _, a := range report.Actions {
		if a.Kind == kind {
			return a, true
		}
	}
	return Action{}, false
}

func TestParkExhaustedRunCullsPaneFlagsBeadAndKeepsClaim(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	parkExhaust(w)

	report := w.tick()

	if !slices.Equal(w.terminated(), []int{4242}) {
		t.Errorf("signalled = %v, want the wrapper 4242", w.terminated())
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("the parked run's pane is still open")
	}
	if !hasAction(report, "pane-released") || !hasAction(report, "parked") {
		t.Errorf("want pane-released and parked: %v", report.Actions)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunParked); n != 1 {
		t.Fatalf("run.parked count = %d, want 1", n)
	}
	if got := w.run("tevel-a1"); !got.ParkFlagged || got.ParkLabel != ParkLabel {
		t.Errorf("run park state = flagged %v label %q", got.ParkFlagged, got.ParkLabel)
	}
	if got := w.Beads.LabelsAdded["tevel-a1"]; !slices.Equal(got, []string{"needs-human"}) {
		t.Errorf("LabelsAdded = %v", got)
	}
	comments := w.Beads.Comments["tevel-a1"]
	if len(comments) != 1 {
		t.Fatalf("comments = %v, want exactly one", comments)
	}
	for _, want := range []string{"verifier REFUTED 3 rounds", "stopped at: pkg-x.verify",
		"blockers: (none named)", "lotan exhausted --run tevel-a1 --clear"} {
		if !strings.Contains(comments[0], want) {
			t.Errorf("comment lacks %q:\n%s", want, comments[0])
		}
	}
	if a, _ := actionOf(report, "parked"); strings.Contains(a.Detail, "pane culled") {
		t.Errorf("parked detail claims a cull that has not happened yet: %q", a.Detail)
	}
	run1 := w.run("tevel-a1")
	orNone := func(v string) string {
		if v == "" {
			return "(none)"
		}
		return v
	}
	wantLine1 := config.Program + ": parked run tevel-a1 — its pane is closed to free the slot, unless it is the supervisor's home pane or outside this fleet's worker tabs. The bead stays in_progress; branch " +
		orNone(run1.Branch) + " and worktree " + orNone(run1.Worktree) + " are kept for review."
	if line1, _, _ := strings.Cut(comments[0], "\n"); line1 != wantLine1 {
		t.Errorf("comment line 1 = %q, want %q", line1, wantLine1)
	}
	wantResume := "resume: run `" + config.Program + " exhausted --run tevel-a1 --clear`. The next tick that may revive (revive enabled, fleet not usage-halted) then respawns it into a fresh pane from the kept worktree."
	if !strings.Contains(comments[0], "\n"+wantResume+"\n") {
		t.Errorf("comment lacks the exact resume line %q:\n%s", wantResume, comments[0])
	}
	for name, list := range map[string][]string{
		"Released": w.Beads.Released, "Blocked": w.Beads.Blocked, "Closed": w.Beads.Closed,
	} {
		if slices.Contains(list, "tevel-a1") {
			t.Errorf("bead was %s", name)
		}
	}
	if st, _ := w.Beads.StatusOf("tevel-a1"); st != "in_progress" {
		t.Errorf("bead status = %q, want in_progress", st)
	}
	if hasAction(report, "worktree-removed") || hasAction(report, "archived") {
		t.Errorf("parking removed state: %v", report.Actions)
	}
	if len(report.Exhausted) != 1 || report.Exhausted[0]["run"] != "tevel-a1" {
		t.Errorf("Exhausted = %v", report.Exhausted)
	}
	if !w.run("tevel-a1").Active() {
		t.Error("run is no longer active")
	}

	// Second tick: pane gone -> lost, skipped, nothing flagged twice, slot free.
	report = w.tick()
	if !w.run("tevel-a1").Lost {
		t.Error("run not lost on the second tick")
	}
	if a, ok := actionOf(report, "revive-skipped"); !ok || !strings.Contains(a.Detail, "exhausted: ") {
		t.Errorf("revive-skipped missing: %v", report.Actions)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunParked); n != 1 {
		t.Errorf("run.parked count = %d after second tick", n)
	}
	if len(w.Beads.Comments["tevel-a1"]) != 1 || len(w.Beads.LabelsAdded["tevel-a1"]) != 1 {
		t.Errorf("flagged twice: %v %v", w.Beads.Comments, w.Beads.LabelsAdded)
	}
	if hasAction(report, "pane-released") {
		t.Errorf("a lost parked run was culled again: %v", report.Actions)
	}
}

func TestParkedRunDoesNotHoldASlot(t *testing.T) {
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 1 }))
	parkRun(t, w)
	parkExhaust(w)
	w.tick()
	w.ready(drainBead("tevel-b2", "two"))

	report := w.tick()

	if report.Active != 1 || report.FreeSlots != 0 {
		// tevel-b2 was spawned this tick: active 1 (b2), parked a1 not counted.
		t.Errorf("Active=%d FreeSlots=%d, want 1/0 (only tevel-b2 holds the slot)", report.Active, report.FreeSlots)
	}
	if !slices.Contains(w.Beads.Claimed, "tevel-b2") {
		t.Errorf("tevel-b2 was not claimed into the parked run's slot: %v", report.Actions)
	}
	if !w.run("tevel-a1").Parked() {
		t.Error("tevel-a1 is not parked")
	}
}

func TestParkMergedRunOnlyAfterItReportsExhausted(t *testing.T) {
	const goal, deploy, replacement = "tevel-a1", "tevel-d1", "tevel-b2"
	const evidence = "Attended deploy halted; see tevel-d1 for the live verification needed."
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		c.Zellij.MaxPanes = 1
		c.Worktree.RemoveOnArchive = true
	}))
	paneID := parkRun(t, w)
	before := w.run(goal)
	w.record(goal, events.WorkerPhase, map[string]any{"phase": "build-direct.finish"}, events.ActorWorker)
	owShowPR(t, w, goal, 2801, model.PrMerged)
	deployBead := drainBead(deploy, "attended rollout", beads.WithLabels([]any{"deploy"}), beads.WithDeployRun(goal))
	w.Beads.Records[deploy] = deployBead
	w.ready(deployBead, drainBead(replacement, "next build"))

	// Merged and in finish with a deploy bead, but still working. Give park
	// another tick after the PR refresh so it sees the merged state too.
	w.tick()
	report := w.tick()
	if _, present := w.Zellij.Pane(paneID); !present || !slices.Equal(w.Beads.Claimed, []string{goal}) {
		t.Fatalf("a merged worker still finishing did not keep its slot: %v", report.Actions)
	}

	// The interactive wrapper remains alive after the terminal exhaustion
	// report. Preserve the follow-up evidence the workflow already wrote.
	w.Beads.Records[goal] = drainBead(goal, "one", beads.WithLabels([]any{ParkLabel}))
	w.Beads.Comments[goal] = []string{evidence}
	w.record(goal, events.RunExhausted, map[string]any{
		"reason": "deploy: merged, not verified live; see the goal bead", "node": "finish",
	}, events.ActorWorker)
	report = w.tick()
	if _, present := w.Zellij.Pane(paneID); present || !hasAction(report, "parked") {
		t.Fatalf("the exhausted worker was not parked: %v", report.Actions)
	}
	report = w.tick() // reconcile the removed pane and admit the replacement
	if !slices.Equal(w.Beads.Claimed, []string{goal, replacement}) {
		t.Errorf("claimed %v, want the replacement but not the owned deploy bead: %v", w.Beads.Claimed, report.Actions)
	}
	assertMergedParkPreservedState(t, w, before, deployBead)
	if comments := w.Beads.Comments[goal]; len(comments) != 2 || comments[0] != evidence ||
		!strings.Contains(comments[1], "stopped at: finish") || !strings.Contains(comments[1], "a merged run is not automatically revived") {
		t.Errorf("goal comments lost evidence or give the wrong follow-up: %v", comments)
	}
}

func TestParkMergedRunBlockedOnDeployCullsPaneAndFreesSlot(t *testing.T) {
	const goal, deploy, replacement = "tevel-a1", "tevel-d1", "tevel-b2"
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		c.Zellij.MaxPanes = 1
		c.Worktree.RemoveOnArchive = true
	}))
	paneID := parkRun(t, w)
	before := w.run(goal)
	w.record(goal, events.WorkerPhase, map[string]any{"phase": "build-direct.finish"}, events.ActorWorker)
	owShowPR(t, w, goal, 2801, model.PrMerged)
	deployBead := drainBead(deploy, "attended rollout", beads.WithLabels([]any{"deploy"}), beads.WithDeployRun(goal))
	w.Beads.Records[deploy] = deployBead
	w.ready(deployBead, drainBead(replacement, "next build"))

	w.tick()
	report := w.tick()
	if _, present := w.Zellij.Pane(paneID); !present || !slices.Equal(w.Beads.Claimed, []string{goal}) {
		t.Fatalf("a merged, unblocked worker did not keep its slot: %v", report.Actions)
	}

	w.Beads.BlockersByBead[goal] = []string{deploy}
	w.record(goal, events.RunBlocked,
		map[string]any{"blocked_by": []string{deploy}, "reason": "waiting on the deploy"}, events.ActorWorker)
	report = w.tick()
	if _, present := w.Zellij.Pane(paneID); present || !hasAction(report, "parked") {
		t.Fatalf("the blocked merged worker was not parked: %v", report.Actions)
	}
	if !slices.Contains(w.Beads.LabelsAdded[goal], ParkLabel) {
		t.Errorf("goal labels added = %v, want %s", w.Beads.LabelsAdded[goal], ParkLabel)
	}
	w.tick() // reconcile the removed pane and admit the replacement
	if !slices.Equal(w.Beads.Claimed, []string{goal, replacement}) {
		t.Errorf("claimed %v, want the replacement but not the owned deploy bead", w.Beads.Claimed)
	}
	assertMergedParkPreservedState(t, w, before, deployBead)
	c := w.Beads.Comments[goal]
	if len(c) != 1 || !strings.Contains(c[0], "A merged run is not automatically revived; close the goal bead in bd once resolved.") ||
		strings.Contains(c[0], "respawned into a fresh pane") {
		t.Errorf("goal comments give the wrong follow-up: %v", c)
	}
}

func assertMergedParkPreservedState(t *testing.T, w *world, before model.RunState, deployBead beads.Record) {
	t.Helper()
	if run := w.run(before.RunID); !run.Parked() || !run.Merged() || run.BeadClosed || run.Worktree != before.Worktree || run.Branch != before.Branch {
		t.Errorf("park did not preserve the unresolved run: %+v", run)
	}
	if got, _ := w.Beads.StatusOf(before.RunID); got != beads.StatusInProgress {
		t.Errorf("goal status = %q, want its claim kept", got)
	}
	if rec, _ := w.Beads.Show(deployBead.ID); rec.Status != beads.StatusOpen || string(rec.Metadata) != string(deployBead.Metadata) {
		t.Errorf("owned deploy bead was not preserved: %+v", rec)
	}
	if calls := owDestructive(w.Runner.Calls); len(calls) > 0 {
		t.Errorf("parking modified git state: %v", calls)
	}
}

func TestParkedRunReportsFreeSlotWhenNothingElseIsReady(t *testing.T) {
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 1 }))
	parkRun(t, w)
	parkExhaust(w)
	w.tick()
	report := w.tick()
	if report.Active != 0 || report.FreeSlots != 1 {
		t.Errorf("Active=%d FreeSlots=%d, want 0/1", report.Active, report.FreeSlots)
	}
}

func TestParkClearedExhaustionRevivesAndUnflagsInOneTick(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.tick()
	w.tick() // lost
	wt := w.run("tevel-a1").Worktree

	w.record("tevel-a1", events.RunResumed, map[string]any{}, events.ActorWorker)
	report := w.tick()

	if !hasAction(report, "revived") || !hasAction(report, "unparked") {
		t.Fatalf("want revived and unparked: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunUnparked); n != 1 {
		t.Errorf("run.unparked count = %d", n)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{"needs-human"}) {
		t.Errorf("LabelsRemoved = %v", got)
	}
	run := w.run("tevel-a1")
	if run.ParkFlagged || run.Lost || run.Worktree != wt || run.PaneID == nil {
		t.Errorf("run after resume: flagged=%v lost=%v worktree=%q (was %q) pane=%v",
			run.ParkFlagged, run.Lost, run.Worktree, wt, run.PaneID)
	}
}

func TestParkBlockedViaBdThenUnblockedRevivesInOneTick(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	w.drainBlocker("tevel-z9") // a blocker inside a live drain: it closes by itself
	w.Beads.BlockersByBead["tevel-a1"] = []string{"tevel-z9"}

	report := w.tick()

	j := w.journal("tevel-a1")
	var order []string
	for _, e := range j {
		if e.Event == events.RunBlocked && e.Actor == events.ActorScheduler || e.Event == events.RunParked {
			order = append(order, e.Event)
		}
	}
	if !slices.Equal(order, []string{events.RunBlocked, events.RunParked}) {
		t.Errorf("event order = %v", order)
	}
	if bb := w.run("tevel-a1").BlockedBy; !slices.Equal(bb, []string{"tevel-z9"}) {
		t.Errorf("BlockedBy = %v", bb)
	}
	var parked events.Event
	for _, e := range j {
		if e.Event == events.RunParked {
			parked = e
		}
	}
	if bb, ok := parked.Data["blocked_by"].([]any); !ok || len(bb) != 1 || bb[0] != "tevel-z9" {
		t.Errorf("run.parked blocked_by = %#v", parked.Data["blocked_by"])
	}
	if parked.Data["label"] != ParkLabel || parked.Data["node"] != parkNode(w.run("tevel-a1")) ||
		parked.Data["reason"] != parkReason(w.run("tevel-a1")) {
		t.Errorf("run.parked payload = %#v", parked.Data)
	}
	if r, _ := parked.Data["reason"].(string); !strings.Contains(r, "tevel-z9") {
		t.Errorf("run.parked reason = %q, want it to name tevel-z9", r)
	}
	c := w.Beads.Comments["tevel-a1"]
	if len(c) != 1 || !strings.Contains(c[0], "blockers: tevel-z9") || !strings.Contains(c[0], "once tevel-z9 close") {
		t.Errorf("comment = %v", c)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Errorf("pane not culled: %v", report.Actions)
	}

	w.tick() // lost
	w.Beads.BlockersByBead = map[string][]string{}
	report = w.tick()
	if !hasAction(report, "unblocked") || !hasAction(report, "revived") || !hasAction(report, "unparked") {
		t.Errorf("want unblocked, revived, unparked: %v errors=%v", report.Actions, report.Errors)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{"needs-human"}) {
		t.Errorf("LabelsRemoved = %v", got)
	}
}

func TestParkBlockedByAgentWithNoNamedBlocker(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	w.record("tevel-a1", events.RunBlocked,
		map[string]any{"reason": "waiting on a credential"}, events.ActorWorker)

	w.tick()
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("pane not culled")
	}
	c := w.Beads.Comments["tevel-a1"]
	if len(c) != 1 || !strings.Contains(c[0], "run `lotan blocked --run tevel-a1 --clear`") ||
		!strings.Contains(c[0], "waiting on a credential") {
		t.Errorf("comment = %v", c)
	}
	w.tick()
	w.tick()
	if !w.run("tevel-a1").Blocked {
		t.Error("an empty bd answer unblocked an unnamed block")
	}
	if len(w.Beads.Comments["tevel-a1"]) != 1 {
		t.Error("flagged more than once")
	}
}

func TestParkPreExistingLabelIsNeverAddedOrRemoved(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	rec := beads.Bead("tevel-a1", "one")
	rec.Labels = []string{ParkLabel}
	w.Beads.Records["tevel-a1"] = rec
	parkExhaust(w)

	w.tick()
	if len(w.Beads.LabelsAdded["tevel-a1"]) != 0 {
		t.Errorf("label added: %v", w.Beads.LabelsAdded)
	}
	if got := w.run("tevel-a1").ParkLabel; got != "" || !w.run("tevel-a1").ParkFlagged {
		t.Errorf("ParkLabel = %q flagged=%v", got, w.run("tevel-a1").ParkFlagged)
	}
	if c := w.Beads.Comments["tevel-a1"]; len(c) != 1 || !strings.Contains(c[0], "already on this bead") {
		t.Errorf("comment = %v", c)
	}
	w.tick()
	w.record("tevel-a1", events.RunResumed, map[string]any{}, events.ActorWorker)
	report := w.tick()
	if !hasAction(report, "unparked") {
		t.Errorf("no unparked: %v %v", report.Actions, report.Errors)
	}
	if len(w.Beads.LabelsRemoved["tevel-a1"]) != 0 {
		t.Errorf("a label we did not add was removed: %v", w.Beads.LabelsRemoved)
	}
}

func TestParkBdFailureStillCullsAndRetriesNextTick(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	parkExhaust(w)
	w.Beads.CommentError = errBd

	report := w.tick()
	if !reportHasError(report, "could not flag parked run for follow-up") {
		t.Errorf("errors = %v", report.Errors)
	}
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 0 {
		t.Error("run.parked recorded despite the failure")
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("pane not culled despite the bd failure")
	}

	w.Beads.CommentError = nil
	w.tick()
	w.tick()
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 || len(w.Beads.Comments["tevel-a1"]) != 1 {
		t.Errorf("parked %d times, comments %v", countEvents(w.journal("tevel-a1"), events.RunParked), w.Beads.Comments)
	}
}

func TestParkUnflagLabelFailureIsRetried(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.tick()
	w.tick()
	w.record("tevel-a1", events.RunResumed, map[string]any{}, events.ActorWorker)
	w.Beads.LabelError = errBd

	report := w.tick()
	if !reportHasError(report, "could not remove the needs-human label after it resumed") {
		t.Errorf("errors = %v", report.Errors)
	}
	if countEvents(w.journal("tevel-a1"), events.RunUnparked) != 0 {
		t.Error("run.unparked recorded despite the failure")
	}

	w.Beads.LabelError = nil
	report = w.tick()
	if !hasAction(report, "unparked") || countEvents(w.journal("tevel-a1"), events.RunUnparked) != 1 {
		t.Errorf("not retried: %v %v", report.Actions, report.Errors)
	}
}

func TestParkRefusalsLeaveThePaneButStillFlag(t *testing.T) {
	t.Run("outside the fleet's worker tabs", func(t *testing.T) {
		w := newDrainsWorld(t)
		paneID := parkRun(t, w)
		parkExhaust(w)
		p, _ := w.Zellij.Pane(paneID)
		w.Zellij.PutPane(moveToOtherFleetWorkerTab(t, p))

		report := w.tick()
		if _, still := w.Zellij.Pane(paneID); !still {
			t.Error("a foreign pane was closed")
		}
		if len(w.terminated()) != 0 {
			t.Errorf("signalled %v", w.terminated())
		}
		if !hasAction(report, "pane-kept") {
			t.Errorf("no pane-kept: %v", report.Actions)
		}
		if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 {
			t.Error("run was not flagged")
		}
		w.tick()
		if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 {
			t.Error("flagged twice")
		}
	})
	t.Run("home pane", func(t *testing.T) {
		w := newDrainsWorld(t)
		paneID := parkRun(t, w)
		parkExhaust(w)
		ctx := &FleetContext{Domain: worldDomain, TabBase: worldHomeTabName, HomePaneID: &paneID}

		w.tickAs(ctx, nil)
		if _, still := w.Zellij.Pane(paneID); !still {
			t.Error("the home pane was closed")
		}
		if len(w.terminated()) != 0 {
			t.Errorf("signalled %v", w.terminated())
		}
		if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 {
			t.Error("run was not flagged")
		}
		if c := w.Beads.Comments["tevel-a1"]; len(c) != 1 || strings.Contains(c[0], "pane was closed") {
			t.Errorf("comment claims a closed pane: %v", c)
		}
	})
}

func TestParkLeavesAClosedBeadToReap(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.Beads.WorkerCloses("tevel-a1")
	// The completion phase runs after park, so the closure must already be journalled.
	w.record("tevel-a1", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)

	w.tick()
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 0 || len(w.Beads.Comments["tevel-a1"]) != 0 ||
		len(w.Beads.LabelsAdded["tevel-a1"]) != 0 {
		t.Errorf("a closed bead was flagged: %v %v", w.Beads.Comments, w.Beads.LabelsAdded)
	}
}

func TestParkCommentNamesBothStatesWhenBoth(t *testing.T) {
	run := model.RunState{RunID: "r1", Exhausted: true, Blocked: true, BlockedBy: []string{"b1", "b2"}}
	got := parkComment(run, "", nil)
	for _, want := range []string{
		"branch (none) and worktree (none)", "state: exhausted, blocked",
		"reason: exhausted: (no reason given); blocked by b1, b2", "stopped at: (not reported)",
		"blockers: b1, b2", "run `lotan exhausted --run r1 --clear`; it unblocks by itself once b1, b2 close in bd",
		"already on this bead",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("comment lacks %q:\n%s", want, got)
		}
	}
}

func TestParkLabelIsASelectionExclusion(t *testing.T) {
	if !slices.Contains([]string(config.DefaultSelection().ExcludeLabels), ParkLabel) {
		t.Errorf("%q is not in DefaultSelection().ExcludeLabels: selection skips that label, and parking depends on it to keep a parked bead from being picked again", ParkLabel)
	}
}

func TestParkLabelFailureJournalsIntentAndRetriesTheLabelAlone(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	parkExhaust(w)
	w.Beads.LabelError = errBd

	report := w.tick()
	if !reportHasError(report, "could not add the needs-human label") {
		t.Errorf("errors = %v", report.Errors)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunParked); n != 1 {
		t.Errorf("run.parked count = %d, want 1", n)
	}
	for _, e := range w.journal("tevel-a1") {
		if e.Event == events.RunParked && (e.Data["label"] != ParkLabel || e.Data["label_pending"] != true) {
			t.Errorf("run.parked data = %v, want label %q and label_pending true", e.Data, ParkLabel)
		}
	}
	if got := w.run("tevel-a1"); !got.ParkFlagged || got.ParkLabel != ParkLabel || !got.ParkLabelPending {
		t.Errorf("run park state = flagged %v label %q pending %v", got.ParkFlagged, got.ParkLabel, got.ParkLabelPending)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunParkLabeled); n != 0 {
		t.Errorf("run.park_labeled count = %d, want 0", n)
	}
	if len(w.Beads.Comments["tevel-a1"]) != 1 {
		t.Errorf("comments = %v, want 1", w.Beads.Comments)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("pane not culled despite the label failure")
	}
	if !hasAction(report, "parked") {
		t.Errorf("no parked action: %v", report.Actions)
	}

	report = w.tick()
	if len(w.Beads.Comments["tevel-a1"]) != 1 || countEvents(w.journal("tevel-a1"), events.RunParked) != 1 {
		t.Errorf("a refused label re-commented or re-journaled: %v", w.Beads.Comments)
	}
	if !reportHasError(report, "could not add the needs-human label") {
		t.Errorf("retry error not reported again: %v", report.Errors)
	}

	w.Beads.LabelError = nil
	w.tick()
	if got := w.Beads.LabelsAdded["tevel-a1"]; !slices.Equal(got, []string{"needs-human"}) {
		t.Errorf("LabelsAdded = %v", got)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunParkLabeled); n != 1 {
		t.Errorf("run.park_labeled count = %d, want 1", n)
	}
	if w.run("tevel-a1").ParkLabelPending {
		t.Error("label still pending after the add")
	}

	w.tick()
	if len(w.Beads.LabelsAdded["tevel-a1"]) != 1 || len(w.Beads.Comments["tevel-a1"]) != 1 {
		t.Errorf("settled park still writes: added %v comments %v", w.Beads.LabelsAdded, w.Beads.Comments)
	}
}

// addLabelChecksJournalBeads: AddLabel asserts the intent-bearing run.parked record is already in
// the journal before delegating.
type addLabelChecksJournalBeads struct {
	beads.Client
	t     *testing.T
	w     *world
	calls *int
}

func (b addLabelChecksJournalBeads) AddLabel(id, label string) error {
	b.t.Helper()
	*b.calls++
	found := false
	for _, e := range b.w.journal(id) {
		if e.Event == events.RunParked && e.Data["label"] == ParkLabel && e.Data["label_pending"] == true {
			found = true
		}
	}
	if !found {
		b.t.Errorf("AddLabel(%s, %s) ran before a run.parked record with label and label_pending was journaled", id, label)
	}
	return b.Client.AddLabel(id, label)
}

func TestParkJournalsRunParkedBeforeAddingTheLabel(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	calls := 0
	w.S.Beads = addLabelChecksJournalBeads{Client: w.Beads, t: t, w: w, calls: &calls}

	w.tick()

	if calls != 1 {
		t.Errorf("AddLabel calls = %d, want 1", calls)
	}
	if got := w.Beads.LabelsAdded["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsAdded = %v", got)
	}
}

// recordPendingPark journals run.parked as flagParked does before its label add.
func recordPendingPark(w *world, data map[string]any) {
	w.record("tevel-a1", events.RunParked, data, events.ActorScheduler)
}

func TestParkPendingLabelFromTheJournalIsAppliedWithoutAComment(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	recordPendingPark(w, map[string]any{"label": ParkLabel, "label_pending": true, "reason": "x"})

	w.tick()

	if got := w.Beads.LabelsAdded["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsAdded = %v", got)
	}
	if len(w.Beads.Comments["tevel-a1"]) != 0 {
		t.Errorf("comments = %v, want none", w.Beads.Comments)
	}
	j := w.journal("tevel-a1")
	if countEvents(j, events.RunParkLabeled) != 1 || countEvents(j, events.RunParked) != 1 {
		t.Errorf("park_labeled %d parked %d, want 1 and 1",
			countEvents(j, events.RunParkLabeled), countEvents(j, events.RunParked))
	}
}

func TestParkCrashAfterTheLabelBeforeConfirmationStillRemovesItOnResume(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	rec := beads.Bead("tevel-a1", "one")
	rec.Labels = []string{ParkLabel} // AddLabel had landed
	w.Beads.Records["tevel-a1"] = rec
	parkExhaust(w)
	recordPendingPark(w, map[string]any{"label": ParkLabel, "label_pending": true, "reason": "x"})

	w.tick()
	if len(w.Beads.Comments["tevel-a1"]) != 0 {
		t.Errorf("comments = %v, want none", w.Beads.Comments)
	}
	if countEvents(w.journal("tevel-a1"), events.RunParkLabeled) != 1 {
		t.Error("run.park_labeled not recorded")
	}
	if got := w.Beads.LabelsAdded["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsAdded = %v, want the idempotent re-add", got)
	}
	w.tick()
	w.record("tevel-a1", events.RunResumed, map[string]any{}, events.ActorWorker)
	report := w.tick()
	if !hasAction(report, "unparked") {
		t.Fatalf("no unparked: %v %v", report.Actions, report.Errors)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsRemoved = %v, want the label removed", got)
	}
}

func TestParkLegacyParkedRecordIsNotRelabelled(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	recordPendingPark(w, map[string]any{"label": ParkLabel})

	w.tick()

	if len(w.Beads.LabelsAdded["tevel-a1"]) != 0 {
		t.Errorf("LabelsAdded = %v, want none", w.Beads.LabelsAdded)
	}
	if w.run("tevel-a1").ParkLabelPending {
		t.Error("a legacy record folded as pending")
	}
}

// The journal is data: a pending label other than ParkLabel is never added, because EndParking
// would never remove it.
func TestParkPendingForeignLabelIsNotAdded(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	recordPendingPark(w, map[string]any{"label": "other", "label_pending": true, "reason": "x"})

	w.tick()

	if len(w.Beads.LabelsAdded["tevel-a1"]) != 0 {
		t.Errorf("LabelsAdded = %v, want none", w.Beads.LabelsAdded)
	}
	if countEvents(w.journal("tevel-a1"), events.RunParkLabeled) != 0 {
		t.Error("run.park_labeled recorded for a label never added")
	}
}

func TestParkResumeWhileTheLabelIsStillPendingRemovesAndUnparks(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.Beads.LabelError = errBd
	w.tick() // parked, label pending, pane culled
	w.tick() // lost; the retry fails again
	w.Beads.LabelError = nil
	w.record("tevel-a1", events.RunResumed, map[string]any{}, events.ActorWorker)

	report := w.tick()

	if !hasAction(report, "revived") || !hasAction(report, "unparked") {
		t.Fatalf("want revived and unparked: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if len(w.Beads.LabelsAdded["tevel-a1"]) != 0 {
		t.Errorf("LabelsAdded = %v, the add never succeeded", w.Beads.LabelsAdded)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsRemoved = %v", got)
	}
	if a, ok := actionOf(report, "unparked"); !ok || strings.Contains(a.Detail, "removed the "+ParkLabel) {
		t.Errorf("unparked action = %+v (%v), want one that claims no removal", a, ok)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunUnparked); n != 1 {
		t.Errorf("run.unparked count = %d", n)
	}
	if run := w.run("tevel-a1"); run.ParkFlagged || run.ParkLabelPending {
		t.Errorf("flagged %v pending %v", run.ParkFlagged, run.ParkLabelPending)
	}
}

func TestParkDoesNotUnflagAClearedRunUntilItHasAPane(t *testing.T) {
	w := newDrainsWorld(t)
	w.S.ReviveEnabled = false
	parkRun(t, w)
	parkExhaust(w)
	w.tick()
	w.tick() // lost
	w.record("tevel-a1", events.RunResumed, map[string]any{}, events.ActorWorker)

	for range 2 {
		report := w.tick()
		if got := w.run("tevel-a1"); !got.Lost || got.Exhausted || !got.ParkFlagged {
			t.Fatalf("fixture: lost=%v exhausted=%v flagged=%v", got.Lost, got.Exhausted, got.ParkFlagged)
		}
		if hasAction(report, "unparked") || countEvents(w.journal("tevel-a1"), events.RunUnparked) != 0 ||
			len(w.Beads.LabelsRemoved["tevel-a1"]) != 0 {
			t.Fatalf("unflagged a run with no pane: %v removed=%v", report.Actions, w.Beads.LabelsRemoved)
		}
	}

	// Once it has a pane again it is unflagged.
	w.S.ReviveEnabled = true
	report := w.tick()
	if !hasAction(report, "revived") || !hasAction(report, "unparked") {
		t.Errorf("want revived and unparked: %v %v", report.Actions, report.Errors)
	}
}

func TestParkRunsWhileReviveIsDisabled(t *testing.T) {
	w := newDrainsWorld(t)
	w.S.ReviveEnabled = false
	paneID := parkRun(t, w)
	parkExhaust(w)

	report := w.tick()
	if !hasAction(report, "parked") || !hasAction(report, "pane-released") {
		t.Errorf("want parked and pane-released: %v %v", report.Actions, report.Errors)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("pane not culled with revive disabled")
	}
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 || !slices.Equal(w.Beads.LabelsAdded["tevel-a1"], []string{"needs-human"}) {
		t.Errorf("not flagged: %v", w.Beads.LabelsAdded)
	}
}

func TestParkRunsWhileUsageHalted(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	parkExhaust(w)
	halted := &FleetContext{Domain: worldDomain, TabBase: worldHomeTabName,
		Throttle: &ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30}}
	zero := 0

	report := w.tickAs(halted, &zero)
	if !hasAction(report, "parked") || !hasAction(report, "pane-released") {
		t.Errorf("want parked and pane-released: %v %v", report.Actions, report.Errors)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("pane not culled while halted")
	}
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 || !slices.Equal(w.Beads.LabelsAdded["tevel-a1"], []string{"needs-human"}) {
		t.Errorf("not flagged: %v", w.Beads.LabelsAdded)
	}
}

// A strand parked while needs-human was already on the bead: the last line says release leaves it.
func TestParkStrandWithPreExistingLabelLastLine(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	rec := beads.Bead("tevel-a1", "one")
	rec.Labels = []string{ParkLabel}
	w.Beads.Records["tevel-a1"] = rec
	w.record("tevel-a1", events.RunBlocked,
		map[string]any{"reason": "worker died 3 times"}, events.ActorScheduler)

	w.tick()

	c := w.Beads.Comments["tevel-a1"]
	if len(c) != 1 {
		t.Fatalf("want one comment, got %v", c)
	}
	lines := strings.Split(c[0], "\n")
	want := "The needs-human label was already on this bead, and release leaves it in place: selection skips the bead until a person removes the label."
	if got := lines[len(lines)-1]; got != want {
		t.Errorf("last line = %q, want %q", got, want)
	}
}

// A block the scheduler itself recorded with no blocker is the dead-worker breaker's strand:
// its remedy is release, never `blocked --clear`. An agent's unnamed block keeps --clear.
func TestParkCommentResumeClauseForUnnamedBlocks(t *testing.T) {
	for name, tc := range map[string]struct {
		actor      string
		wantLines  []string
		denyPieces []string
	}{
		"scheduler strand": {events.ActorScheduler, []string{
			"resume: fix the cause, then run `lotan release --run tevel-a1` to hand the bead back.",
			"The needs-human label is removed when it is released (unless released with --keep-bead).",
		}, []string{"revives it", "is removed when it resumes", "blocked --run", "bd label remove"}},
		"agent block": {events.ActorWorker, []string{
			"resume: run `lotan blocked --run tevel-a1 --clear`. The next tick that may revive (revive enabled, fleet not usage-halted) then respawns it into a fresh pane from the kept worktree.",
			"The needs-human label is removed when it resumes.",
		}, []string{"release --run", "bd label remove"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDrainsWorld(t)
			parkRun(t, w)
			w.record("tevel-a1", events.RunBlocked,
				map[string]any{"reason": "worker died 3 times"}, tc.actor)

			w.tick()

			c := w.Beads.Comments["tevel-a1"]
			if len(c) != 1 {
				t.Fatalf("want one comment, got %v", c)
			}
			lines := strings.Split(c[0], "\n")
			for _, want := range tc.wantLines {
				if !slices.Contains(lines, want) {
					t.Errorf("comment lacks line %q:\n%s", want, c[0])
				}
			}
			for _, deny := range tc.denyPieces {
				if strings.Contains(c[0], deny) {
					t.Errorf("comment contains %q:\n%s", deny, c[0])
				}
			}
		})
	}
}

func eventIndex(records []events.Event, event string) int {
	return slices.IndexFunc(records, func(r events.Event) bool { return r.Event == event })
}

// parkThenClose parks tevel-a1 (label added), then closes its bead so the next tick reaps it.
func parkThenClose(t *testing.T, w *world) {
	t.Helper()
	parkRun(t, w)
	parkExhaust(w)
	w.tick()
	w.tick()
	if got := w.run("tevel-a1"); !got.ParkFlagged || got.ParkLabel != ParkLabel {
		t.Fatalf("fixture: run park state = flagged %v label %q", got.ParkFlagged, got.ParkLabel)
	}
	w.Beads.WorkerCloses("tevel-a1")
	w.record("tevel-a1", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)
}

// Reap archives the run, which ends the parking episode: the label parking added comes off and
// run.unparked lands in the journal before run.archived.
func TestParkReapOfAFlaggedRunRemovesTheLabel(t *testing.T) {
	w := newDrainsWorld(t)
	parkThenClose(t, w)

	report := w.tick()
	if !hasAction(report, "archived") {
		t.Fatalf("fixture: the closed run was not reaped: %v %v", report.Actions, report.Errors)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsRemoved = %v, want [%s]", got, ParkLabel)
	}
	records := archivedJournal(t, w, "tevel-a1")
	unparked, archived := eventIndex(records, events.RunUnparked), eventIndex(records, events.RunArchived)
	if unparked < 0 || unparked > archived {
		t.Errorf("archived journal does not hold %s before %s", events.RunUnparked, events.RunArchived)
	}
	if a, ok := actionOf(report, "unparked"); !ok || !strings.Contains(a.Detail, "removed the "+ParkLabel) {
		t.Errorf("unparked action = %+v (%v)", a, ok)
	}
}

// A refused removal is reported, never a reason to keep a reaped run on the board.
func TestParkReapLabelFailureDoesNotBlockTheArchive(t *testing.T) {
	w := newDrainsWorld(t)
	parkThenClose(t, w)
	w.Beads.LabelError = errBd

	report := w.tick()
	if !hasAction(report, "archived") {
		t.Fatalf("the run was not archived: %v %v", report.Actions, report.Errors)
	}
	if !reportHasError(report, "could not remove the needs-human label before archiving it") {
		t.Errorf("errors = %v", report.Errors)
	}
	if eventIndex(archivedJournal(t, w, "tevel-a1"), events.RunUnparked) >= 0 {
		t.Error("run.unparked recorded despite the failure")
	}
}

// A label that was already on the bead is never removed, not even when the run is archived.
func TestParkReapOfARunWhoseLabelPreExistedRemovesNothing(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	rec := beads.Bead("tevel-a1", "one")
	rec.Labels = []string{ParkLabel}
	w.Beads.Records["tevel-a1"] = rec
	parkExhaust(w)
	w.tick()
	if got := w.run("tevel-a1"); !got.ParkFlagged || got.ParkLabel != "" {
		t.Fatalf("fixture: run park state = flagged %v label %q", got.ParkFlagged, got.ParkLabel)
	}
	w.Beads.WorkerCloses("tevel-a1")
	w.record("tevel-a1", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)

	report := w.tick()
	if !hasAction(report, "archived") {
		t.Fatalf("fixture: the closed run was not reaped: %v %v", report.Actions, report.Errors)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; len(got) != 0 {
		t.Errorf("LabelsRemoved = %v, want none", got)
	}
}

func TestParkClearedAgentBlockRevivesAndUnflagsInOneTick(t *testing.T) {
	w := newDrainsWorld(t)
	parkRun(t, w)
	w.record("tevel-a1", events.RunBlocked,
		map[string]any{"reason": "waiting on a credential"}, events.ActorWorker)
	w.tick() // parked
	w.tick() // lost
	wt := w.run("tevel-a1").Worktree

	// what `lotan blocked --run X --clear` journals (worker.ReportUnblocked)
	w.record("tevel-a1", events.RunUnblocked, map[string]any{"reason": ""}, events.ActorWorker)
	report := w.tick()

	if !hasAction(report, "revived") || !hasAction(report, "unparked") {
		t.Fatalf("want revived and unparked: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunUnparked); n != 1 {
		t.Errorf("run.unparked count = %d", n)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{"needs-human"}) {
		t.Errorf("LabelsRemoved = %v", got)
	}
	run := w.run("tevel-a1")
	if run.Blocked || run.ParkFlagged || run.Lost || run.Worktree != wt || run.PaneID == nil {
		t.Errorf("run after clear: blocked=%v flagged=%v lost=%v worktree=%q (was %q) pane=%v",
			run.Blocked, run.ParkFlagged, run.Lost, run.Worktree, wt, run.PaneID)
	}
}

func TestParkShowFailureFlagsNothingButStillCullsThenRetries(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	parkExhaust(w)
	w.Beads.ReadError = errBdTracker // a tracker error the drain resolution survives

	report := w.tick()
	if !reportHasError(report, "could not flag parked run for follow-up") {
		t.Errorf("errors = %v", report.Errors)
	}
	if len(w.Beads.Comments["tevel-a1"]) != 0 || len(w.Beads.LabelsAdded["tevel-a1"]) != 0 ||
		countEvents(w.journal("tevel-a1"), events.RunParked) != 0 {
		t.Errorf("flagged despite Show failing: comments=%v labels=%v", w.Beads.Comments, w.Beads.LabelsAdded)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("pane not culled despite Show failing")
	}

	w.Beads.ReadError = nil
	w.tick()
	w.tick()
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 || len(w.Beads.Comments["tevel-a1"]) != 1 {
		t.Errorf("parked %d times, comments %v", countEvents(w.journal("tevel-a1"), events.RunParked), w.Beads.Comments)
	}
}

// A pane that vanished before the tick: reconcile marks the run lost with no pane, so parkOne
// stops at hasLivePaneID and closeRunPane is never reached. It pins the flag-once half only; the
// absent-pane guard is pinned by the direct parkOne test below.
func TestParkPaneAbsentFromSnapshotFlagsOnceWithoutCulling(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	parkExhaust(w)
	w.Zellij.RemovePane(paneID)

	report := w.tick()
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 {
		t.Errorf("run.parked count != 1: actions=%v errors=%v", report.Actions, report.Errors)
	}
	w.tick()
	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 || len(w.Beads.Comments["tevel-a1"]) != 1 {
		t.Errorf("flagged more than once: comments %v", w.Beads.Comments)
	}
}

// parkOne has no presence guard of its own: a live-looking run (PaneID set, not lost) whose pane
// the snapshot no longer shows reaches closeRunPane, and ReleasePane's absent-pane check makes
// that nothing to do — no close, no signal, no pane action. The run is still flagged once.
func TestParkOneWithAPaneTheSnapshotNoLongerShowsFlagsWithoutActingOnIt(t *testing.T) {
	w := newDrainsWorld(t)
	paneID := parkRun(t, w)
	parkExhaust(w)
	run := w.run("tevel-a1")
	if !run.Exhausted || !hasLivePaneID(run) {
		t.Fatalf("fixture: exhausted=%v live pane id=%v", run.Exhausted, hasLivePaneID(run))
	}
	w.Zellij.RemovePane(paneID)
	snapshot, err := w.S.Mux.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, shown := snapshot.Pane(paneID); shown {
		t.Fatal("fixture: the snapshot still shows the pane")
	}

	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	report := &TickReport{}
	if err := w.S.parkOne(run, w.S.newParkTick(board, report), paneCtx{snapshot: snapshot}, report); err != nil {
		t.Fatal(err)
	}

	if countEvents(w.journal("tevel-a1"), events.RunParked) != 1 {
		t.Errorf("run.parked count != 1: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if hasAction(*report, "pane-released") || hasAction(*report, "pane-kept") {
		t.Errorf("a pane action for an absent pane: %v", report.Actions)
	}
	if len(w.Zellij.Closed) != 0 || len(w.Kill.terminated) != 0 {
		t.Errorf("an absent pane was acted on: closed=%v signalled=%v", w.Zellij.Closed, w.Kill.terminated)
	}
}

// TestParkOffWorkflowBlockIsNotAStrand is at-3: an off-workflow block is
// recorded by the scheduler and names no blocker — the strand's exact shape —
// yet it is not the dead-worker breaker's strand. Its park reason carries the
// off-workflow token, the human gate is an unnamed block a person clears, and
// the comment says to clear the block, never to release the run. The control
// is the same run without OffWorkflowParked, which IS a strand.
func TestParkOffWorkflowBlockIsNotAStrand(t *testing.T) {
	run := model.RunState{
		RunID: "tevel-a1", BeadID: "tevel-a1",
		Blocked: true, BlockedSource: events.ActorScheduler,
		BlockedReason:     "off-workflow: pull request #7 shows no Build position reported and no molecule declared",
		OffWorkflowParked: true,
		PR:                &model.PullRequest{Number: 7, State: model.PrMerged},
	}
	control := run
	control.OffWorkflowParked = false
	if !isStrand(control) {
		t.Fatal("fixture: the control (same block, no off-workflow flag) is not a strand")
	}

	if isStrand(run) {
		t.Error("isStrand(off-workflow block) = true, want false")
	}
	if reason := parkReason(run); !strings.Contains(reason, "off-workflow") {
		t.Errorf("parkReason = %q, want the off-workflow token", reason)
	}
	if reason, _ := parkedData(run, ParkLabel, nil)["reason"].(string); !strings.Contains(reason, "off-workflow") {
		t.Errorf("run.parked reason = %q, want the off-workflow token", reason)
	}
	gated, _, _, kind := HumanGate(run, model.Board{}, GateSelection{})
	if !gated || kind != GateKindUnnamedBlock {
		t.Errorf("HumanGate = gated %v kind %q, want gated %q", gated, kind, GateKindUnnamedBlock)
	}
	comment := parkComment(run, ParkLabel, &model.HumanGate{Kind: kind})
	if strings.Contains(comment, " release --run ") || strings.Contains(comment, "strand") {
		t.Errorf("comment calls the off-workflow park a strand:\n%s", comment)
	}
	if !strings.Contains(comment, config.Program+" blocked --run tevel-a1 --clear") {
		t.Errorf("comment does not say to clear the block:\n%s", comment)
	}
	if strings.Contains(comment, "in_progress") {
		t.Errorf("comment for a merged pull request claims the bead is kept in_progress:\n%s", comment)
	}
}
