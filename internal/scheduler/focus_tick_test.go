// The whole-tick focused-fleet suite: does a fleet actually work only the
// beads under one focused epic, and does the mode end when the work does?
//
// The unit-level `select`/focus-veto rows live in
// internal/selection/focus_test.go (a different Go package), not here; this
// file covers the whole tick only. See this file's trailer for the four rows
// deliberately not covered here.
package scheduler

import (
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/selection"
)

// focusTickFocused builds a fleet pointed at "tevel-e1", whose children are
// ready and unlabelled.
//
// UNLABELLED IS LOAD-BEARING: a bead the ordinary fleet would never touch is
// the only honest proof that focus is what put a pane on it, rather than the
// ordinary `auto` opt-in gate.
func focusTickFocused(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.Beads.Records["tevel-e1"] = beads.Bead("tevel-e1", "The epic",
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		beads.Bead("tevel-e1.1", "First", beads.WithLabels(nil)),
		beads.Bead("tevel-e1.2", "Second", beads.WithLabels(nil)),
	}
	w.Beads.ReadyBeads = []beads.Record{
		beads.Bead("tevel-e1.1", "First", beads.WithLabels(nil)),
		// The unrelated backlog bead: agenticBead gives it the `auto`
		// opt-in label plus the fleet's own domain — the ordinary path
		// focus is supposed to override.
		agenticBead("tevel-backlog", "Unrelated"),
	}
	w.record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": "tevel-e1", "set_by": "aaron"}, events.ActorHuman)
	return w
}

// TestFocusTickAFocusedTickClaimsTheEpicsChildAndIgnoresTheBacklog pins that a focused tick claims only the epic's child, reports the epic with unfinished=2 and ready=1, and rejects the backlog bead as "not in the focused epic".
func TestFocusTickAFocusedTickClaimsTheEpicsChildAndIgnoresTheBacklog(t *testing.T) {
	w := focusTickFocused(t)

	report := w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-e1.1" {
		t.Errorf("claimed = %v, want [tevel-e1.1]", got)
	}
	if len(report.Focuses) != 1 {
		t.Fatal("report.Focuses has no single entry, want the drain payload")
	}
	focus := report.Focuses[0]
	if focus["epic"] != "tevel-e1" {
		t.Errorf("epic = %v, want tevel-e1", focus["epic"])
	}
	// report.Focuses entries are map[string]any values built in Go
	// (focusReportPayload in focus.go, completed by fillFocusReport in
	// spawn.go), not JSON-decoded here — so unfinished and ready are Go
	// ints, not float64.
	if got, ok := focus["unfinished"].(int); !ok || got != 2 {
		t.Errorf("unfinished = %v (%T), want int 2", focus["unfinished"], focus["unfinished"])
	}
	if got, ok := focus["ready"].(int); !ok || got != 1 {
		t.Errorf("ready = %v (%T), want int 1", focus["ready"], focus["ready"])
	}
	reasons := map[string]string{}
	for _, r := range report.Rejections {
		reasons[r["bead"]] = r["reason"]
	}
	// An equality check, not a substring.
	if got, want := reasons["tevel-backlog"], "not in the focused epic tevel-e1"; got != want {
		t.Errorf("rejection reason = %q, want exactly %q", got, want)
	}
}

// TestFocusTickFocusReachesAGrandchildWhoseSubEpicIsNotReady
//
// An epic with unfinished children is not itself ready, so the sub-epic is
// absent from the `bd ready` batch, and a grandchild whose parent is
// missing could never be recognised as a member from that batch alone.
// This is what made `bd list --parent` the source rather than `bd ready`.
func TestFocusTickFocusReachesAGrandchildWhoseSubEpicIsNotReady(t *testing.T) {
	w := newWorld(t)
	w.Beads.Records["tevel-e1"] = beads.Bead("tevel-e1", "The epic",
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		beads.Bead("tevel-e1.sub", "A sub-epic",
			beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType)),
	}
	w.Beads.ChildrenByParent["tevel-e1.sub"] = []beads.Record{
		beads.Bead("tevel-e1.sub.1", "Deep", beads.WithLabels(nil)),
	}
	w.Beads.ReadyBeads = []beads.Record{beads.Bead("tevel-e1.sub.1", "Deep", beads.WithLabels(nil))}
	w.record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": "tevel-e1"}, events.ActorHuman)

	w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-e1.sub.1" {
		t.Errorf("claimed = %v, want [tevel-e1.sub.1]", got)
	}
}

// TestFocusTickANoAutoChildIsReportedForConsentRatherThanStarted pins that a no-auto epic child is not claimed but listed in awaiting_consent with the exact `focus --allow` clear_with command.
func TestFocusTickANoAutoChildIsReportedForConsentRatherThanStarted(t *testing.T) {
	w := newWorld(t)
	w.Beads.Records["tevel-e1"] = beads.Bead("tevel-e1", "The epic",
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		beads.Bead("tevel-e1.1", "Risky", beads.WithLabels([]any{"no-auto"})),
	}
	w.Beads.ReadyBeads = []beads.Record{beads.Bead("tevel-e1.1", "Risky", beads.WithLabels([]any{"no-auto"}))}
	w.record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": "tevel-e1"}, events.ActorHuman)

	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want none", w.Beads.Claimed)
	}
	if len(report.Focuses) != 1 {
		t.Fatalf("report.Focuses = %v, want one drain", report.Focuses)
	}
	focus := report.Focuses[0]
	awaiting, ok := focus["awaiting_consent"].([]map[string]string)
	if !ok || len(awaiting) != 1 {
		t.Fatalf("awaiting_consent = %v, want one entry", focus["awaiting_consent"])
	}
	if awaiting[0]["bead"] != "tevel-e1.1" {
		t.Errorf("bead = %q, want tevel-e1.1", awaiting[0]["bead"])
	}
	// Not hardcoded: spawn.go builds clear_with from config.Program,
	// so asserting against that constant lets this row survive a rename.
	want := config.Program + " focus --allow tevel-e1.1"
	if awaiting[0]["clear_with"] != want {
		t.Errorf("clear_with = %q, want %q", awaiting[0]["clear_with"], want)
	}
}

// TestFocusTickAClearedNoAutoChildIsStartedOnTheNextTick pins that after a FocusBeadAllowed event the previously unclaimed no-auto child is claimed on the next tick.
func TestFocusTickAClearedNoAutoChildIsStartedOnTheNextTick(t *testing.T) {
	w := newWorld(t)
	w.Beads.Records["tevel-e1"] = beads.Bead("tevel-e1", "The epic",
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		beads.Bead("tevel-e1.1", "Risky", beads.WithLabels([]any{"no-auto"})),
	}
	w.Beads.ReadyBeads = []beads.Record{beads.Bead("tevel-e1.1", "Risky", beads.WithLabels([]any{"no-auto"}))}
	w.record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": "tevel-e1"}, events.ActorHuman)
	w.tick()
	if len(w.Beads.Claimed) != 0 {
		t.Fatalf("fixture is wrong: claimed = %v before the allowance", w.Beads.Claimed)
	}

	w.record(config.SchedulerRunID, events.FocusBeadAllowed,
		map[string]any{"bead": "tevel-e1.1", "set_by": "aaron"}, events.ActorHuman)
	w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-e1.1" {
		t.Errorf("claimed = %v, want [tevel-e1.1]", got)
	}
}

// TestFocusTickTheFocusEndsWhenNothingUnfinishedIsLeftUnderTheEpic
//
// The "until completion" half of the mode: nothing else could retire it.
func TestFocusTickTheFocusEndsWhenNothingUnfinishedIsLeftUnderTheEpic(t *testing.T) {
	w := focusTickFocused(t)
	w.Beads.WorkerCloses("tevel-e1.1")
	w.Beads.WorkerCloses("tevel-e1.2")

	// FIXTURE-HONESTY PRE-ASSERT (spawn_phase_test.go's pattern).
	// A row must be able to fail: without it, a mutant that sends foldFocusSet's
	// epic to a wrong value (e.g. "tevel-WRONG") drains that nonexistent
	// epic to empty and clears identically, so this row would pass for a
	// reason that has nothing to do with THIS epic's subtree draining.
	preBoard, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("load board: %v", err)
	}
	if len(preBoard.Focuses) != 1 || preBoard.Focuses[0].Epic != "tevel-e1" {
		t.Fatalf("fixture is wrong: focus before tick = %+v, want epic tevel-e1", preBoard.Focuses)
	}

	report := w.tick()

	if len(report.Focuses) != 0 {
		t.Errorf("report.Focuses = %v, want none", report.Focuses)
	}
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("load board: %v", err)
	}
	if len(board.Focuses) != 0 {
		t.Errorf("board focuses = %+v, want none", board.Focuses)
	}
	if !hasAction(report, "focus-cleared") {
		t.Errorf("no focus-cleared action: %v", report.Actions)
	}
	// hasAction (tick_test.go) checks only the action KIND, never WHICH
	// epic was cleared. focusScopes passes each ended drain's epic as this
	// Action's RunID — the only place the cleared focus's target reaches
	// the report — so assert on it directly: a wrong-epic mutant would
	// otherwise clear some other (nonexistent) focus and still produce a
	// "focus-cleared" action, passing this row for the wrong reason.
	var cleared *Action
	for i := range report.Actions {
		if report.Actions[i].Kind == "focus-cleared" {
			cleared = &report.Actions[i]
			break
		}
	}
	if cleared == nil || cleared.RunID != "tevel-e1" {
		t.Errorf("focus-cleared action = %+v, want RunID (epic) tevel-e1", cleared)
	}
}
