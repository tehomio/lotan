package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/store"
)

// ecEpic is an unlabelled open epic record.
func ecEpic(id string, opts ...beads.BeadOption) beads.Record {
	base := []beads.BeadOption{beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType)}
	return beads.Bead(id, "Epic "+id, append(base, opts...)...)
}

// ecTask is an unlabelled open task record.
func ecTask(id string, opts ...beads.BeadOption) beads.Record {
	return beads.Bead(id, "Task "+id, append([]beads.BeadOption{beads.WithLabels(nil)}, opts...)...)
}

// ecTree seeds the fake's listing: roots at the top level, and each
// parent -> children pair from kids.
func ecTree(w *world, roots []beads.Record, kids map[string][]beads.Record) {
	w.Beads.ChildrenByParent[""] = roots
	for parent, children := range kids {
		w.Beads.ChildrenByParent[parent] = children
	}
}

// ecDrains is a board draining each epic in order, with no ceiling.
func ecDrains(epics ...string) model.Board {
	board := model.Board{}
	for _, epic := range epics {
		board.Focuses = append(board.Focuses, model.Focus{Epic: epic})
	}
	return board
}

// ecClosedEvents is every epic.closed event on the scheduler's run.
func ecClosedEvents(w *world) []events.Event {
	var out []events.Event
	for _, ev := range w.journal(config.SchedulerRunID) {
		if ev.Event == events.EpicClosed {
			out = append(out, ev)
		}
	}
	return out
}

// TestClosePlanJournalsAndReports pins that each successful close calls bd
// close in order, journals epic.closed on the scheduler's run as the
// scheduler, and reports an epic-closed action.
// @spec-ref: openspec/specs/lotan/journal/spec.md#epic.closed records every epic the scheduler closes
func TestClosePlanJournalsAndReports(t *testing.T) {
	w := newWorld(t)
	out := newEpicCloseOutcome()
	report := &TickReport{}

	exhausted, err := w.S.closePlan([]string{"tevel-s", "tevel-e"}, "tevel-e", &out, report)
	if err != nil || exhausted != "" {
		t.Fatalf("closePlan = (%q, %v), want (\"\", nil)", exhausted, err)
	}
	if want := []string{"tevel-s", "tevel-e"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
	if got := w.Beads.CloseReasons["tevel-s"]; got != epicClosedReason {
		t.Errorf("close reason = %q, want %q", got, epicClosedReason)
	}
	evs := ecClosedEvents(w)
	if len(evs) != 2 {
		t.Fatalf("epic.closed events = %v, want two", evs)
	}
	for i, id := range []string{"tevel-s", "tevel-e"} {
		ev := evs[i]
		if ev.Run != config.SchedulerRunID || ev.Actor != events.ActorScheduler {
			t.Errorf("event %d run/actor = %q/%q, want %q/%q", i, ev.Run, ev.Actor, config.SchedulerRunID, events.ActorScheduler)
		}
		if ev.Data[events.EpicClosedEpicKey] != id || ev.Data[events.EpicClosedReasonKey] != epicClosedReason ||
			ev.Data[events.EpicClosedFocusEpicKey] != "tevel-e" {
			t.Errorf("event %d data = %v", i, ev.Data)
		}
	}
	want := []Action{
		{Kind: EpicClosedKind, RunID: "tevel-s", Detail: epicClosedReason},
		{Kind: EpicClosedKind, RunID: "tevel-e", Detail: epicClosedReason},
	}
	if !slices.Equal(report.Actions, want) {
		t.Errorf("actions = %v, want %v", report.Actions, want)
	}
	if _, ok := out.closed["tevel-s"]; !ok {
		t.Errorf("out.closed = %v, want tevel-s in it", out.closed)
	}
}

// TestClosePlanOmitsFocusEpicOutsideDrains pins that an empty focusEpic
// leaves the focus_epic key out of the journal data.
// @spec-ref: openspec/specs/lotan/journal/spec.md#epic.closed records every epic the scheduler closes
func TestClosePlanOmitsFocusEpicOutsideDrains(t *testing.T) {
	w := newWorld(t)
	out := newEpicCloseOutcome()
	if _, err := w.S.closePlan([]string{"tevel-e"}, "", &out, &TickReport{}); err != nil {
		t.Fatal(err)
	}
	evs := ecClosedEvents(w)
	if len(evs) != 1 {
		t.Fatalf("epic.closed events = %v, want one", evs)
	}
	if _, ok := evs[0].Data[events.EpicClosedFocusEpicKey]; ok {
		t.Errorf("data = %v, want no focus_epic key", evs[0].Data)
	}
}

// TestClosePlanStopsAtFirstFailure pins that a failed close stops the plan
// so the parent is never attempted, and is reported, not returned.
func TestClosePlanStopsAtFirstFailure(t *testing.T) {
	w := newWorld(t)
	w.Beads.CloseErr["tevel-s"] = errors.New("boom")
	out := newEpicCloseOutcome()
	report := &TickReport{}

	exhausted, err := w.S.closePlan([]string{"tevel-s", "tevel-e"}, "tevel-e", &out, report)

	if err != nil || exhausted != "" {
		t.Fatalf("closePlan = (%q, %v), want (\"\", nil)", exhausted, err)
	}
	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
	if want := []string{"epic tevel-s: bd close failed (1/3 consecutive): boom"}; !slices.Equal(report.Errors, want) {
		t.Errorf("errors = %v, want %v", report.Errors, want)
	}
	if _, ok := out.failed["tevel-s"]; !ok {
		t.Errorf("out.failed = %v, want tevel-s", out.failed)
	}
	if len(report.Actions) != 0 {
		t.Errorf("actions = %v, want none", report.Actions)
	}
}

// TestClosePlanSkipsClosedAndStopsAtFailedThisTick pins the per-tick memory:
// an id already closed is skipped, one already failed stops the plan.
func TestClosePlanSkipsClosedAndStopsAtFailedThisTick(t *testing.T) {
	w := newWorld(t)
	out := newEpicCloseOutcome()
	out.closed["tevel-a"] = struct{}{}
	out.failed["tevel-b"] = struct{}{}

	if _, err := w.S.closePlan([]string{"tevel-a", "tevel-b", "tevel-c"}, "", &out, &TickReport{}); err != nil {
		t.Fatal(err)
	}
	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
}

// TestClosePlanThirdConsecutiveFailureParks pins that the third consecutive
// failure labels the epic needs-human, returns its id and drops its count.
func TestClosePlanThirdConsecutiveFailureParks(t *testing.T) {
	w := newWorld(t)
	w.Beads.CloseErr["tevel-s"] = errors.New("boom")
	var exhausted string
	for tick := 1; tick <= 3; tick++ {
		out := newEpicCloseOutcome()
		got, err := w.S.closePlan([]string{"tevel-s"}, "", &out, &TickReport{})
		if err != nil {
			t.Fatal(err)
		}
		if tick < 3 && got != "" {
			t.Fatalf("tick %d exhausted = %q, want none yet", tick, got)
		}
		exhausted = got
	}
	if exhausted != "tevel-s" {
		t.Errorf("exhausted = %q, want tevel-s", exhausted)
	}
	if !slices.Contains(w.Beads.LabelsAdded["tevel-s"], ParkLabel) {
		t.Errorf("labels added = %v, want %s", w.Beads.LabelsAdded["tevel-s"], ParkLabel)
	}
	if _, ok := w.S.epicCloseFailures["tevel-s"]; ok {
		t.Errorf("epicCloseFailures = %v, want no entry for tevel-s", w.S.epicCloseFailures)
	}
}

// TestClosePlanSuccessResetsFailureCount pins that a success between failures
// resets the consecutive count.
func TestClosePlanSuccessResetsFailureCount(t *testing.T) {
	w := newWorld(t)
	pass := func() {
		out := newEpicCloseOutcome()
		if _, err := w.S.closePlan([]string{"tevel-s"}, "", &out, &TickReport{}); err != nil {
			t.Fatal(err)
		}
	}
	w.Beads.CloseErr["tevel-s"] = errors.New("boom")
	pass()
	pass()
	delete(w.Beads.CloseErr, "tevel-s")
	pass()
	w.Beads.CloseErr["tevel-s"] = errors.New("boom")
	pass()
	pass()
	if got := w.Beads.LabelsAdded["tevel-s"]; len(got) != 0 {
		t.Errorf("labels added = %v, want none", got)
	}
	if got := w.S.epicCloseFailures["tevel-s"]; got != 2 {
		t.Errorf("failures = %d, want 2", got)
	}
}

// TestClosePlanLabelFailureReported pins that a failed park label is
// reported and the exhausted id is still returned.
func TestClosePlanLabelFailureReported(t *testing.T) {
	w := newWorld(t)
	w.Beads.CloseErr["tevel-s"] = errors.New("boom")
	w.Beads.LabelError = errors.New("label down")
	var (
		exhausted string
		report    *TickReport
	)
	for range 3 {
		out := newEpicCloseOutcome()
		report = &TickReport{}
		got, err := w.S.closePlan([]string{"tevel-s"}, "", &out, report)
		if err != nil {
			t.Fatal(err)
		}
		exhausted = got
	}
	if exhausted != "tevel-s" {
		t.Errorf("exhausted = %q, want tevel-s", exhausted)
	}
	want := "epic tevel-s: cannot add needs-human after 3 failed closes: label down"
	if !slices.Contains(report.Errors, want) {
		t.Errorf("errors = %v, want %q", report.Errors, want)
	}
	if got := w.S.epicCloseFailures["tevel-s"]; got != 3 {
		t.Errorf("failures = %d, want 3 kept when the label failed", got)
	}
}

// TestClosePlanJournalFailurePropagates pins that a journal write failure is
// returned, as endFocus returns it.
func TestClosePlanJournalFailurePropagates(t *testing.T) {
	w := newWorld(t)
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := w.S.Config
	cfg.StateDir = blocker
	w.S.Store = store.New(cfg, nil)
	out := newEpicCloseOutcome()
	if _, err := w.S.closePlan([]string{"tevel-e"}, "", &out, &TickReport{}); err == nil {
		t.Fatal("closePlan err = nil, want the journal write failure")
	}
}

// TestRecordIndexAndWithoutIDs pins the two listing helpers: first occurrence
// wins, empty ids skipped, order kept, input untouched.
func TestRecordIndexAndWithoutIDs(t *testing.T) {
	records := []beads.Record{{ID: "a", Title: "first"}, {ID: ""}, {ID: "a", Title: "second"}, {ID: "b"}}
	index := recordIndex(records)
	if len(index) != 2 || index["a"].Title != "first" {
		t.Errorf("index = %v", index)
	}
	got := withoutIDs(records, map[string]struct{}{"a": {}})
	if len(got) != 2 || got[0].ID != "" || got[1].ID != "b" {
		t.Errorf("withoutIDs = %v", got)
	}
	if len(records) != 4 || records[0].ID != "a" {
		t.Errorf("input mutated: %v", records)
	}
}

// backlogEpic is an epic the legacy backlog admits: auto plus the served
// domain. LEGACY: kept for the epic-close suites still on the backlog pass
// (epicclose_blocked, epicclose_focus, epicclose_reread and tick_prose), which
// retire with it.
func backlogEpic(id string, opts ...beads.BeadOption) beads.Record {
	return ecEpic(id, append([]beads.BeadOption{beads.WithLabels([]any{"auto", "domain:" + worldDomain})}, opts...)...)
}

// backlogFleet is the fleet the world fixture serves. LEGACY, with backlogEpic.
func backlogFleet() Fleet { return Fleet{Selects: worldDomain} }

// backlogPass runs closeBacklogEpics on a fresh outcome and listing, failing
// the test on error. LEGACY, with backlogEpic.
func backlogPass(t *testing.T, w *world, board model.Board) (epicCloseOutcome, *TickReport) {
	t.Helper()
	out := newEpicCloseOutcome()
	report := &TickReport{}
	if err := w.S.closeBacklogEpics(board, backlogFleet(), beads.NewListing(w.Beads), &out, report); err != nil {
		t.Fatalf("closeBacklogEpics: %v", err)
	}
	return out, report
}

// capabilityEpic is a backlog-admitted epic naming OpenSpec change foo.
// LEGACY, with backlogEpic.
func capabilityEpic(id string) beads.Record {
	return backlogEpic(id, beads.WithField("metadata", `{"openspec_change":"foo"}`))
}
