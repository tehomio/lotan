package scheduler

import (
	"maps"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

func TestDrainScopesPriorityAndJournalOrder(t *testing.T) {
	w := newWorld(t)
	drainsEpic(w, "e1", 1)
	drainsEpic(w, "e2", 1)
	r2 := w.Beads.Records["e2"]
	r2.Priority = nil
	w.Beads.Records["e2"] = r2
	p := 3
	rec := w.Beads.Records["e1"]
	rec.Priority = &p
	w.Beads.Records["e1"] = rec
	board := model.Board{Focuses: []model.Focus{{Epic: "e1"}, {Epic: "e2"}}, Runs: map[string]model.RunState{"r": {BeadID: "e1.1", Lifecycle: model.LifecycleRunning}}}
	for _, priority := range []int{3, 1} {
		p = priority
		got, err := w.S.drainScopes(board, &TickReport{})
		if err != nil {
			t.Fatal(err)
		}
		assertDrainPriorityOrder(t, got, priority)
	}
	legacy, err := w.S.focusScopes(board, &TickReport{})
	if err != nil {
		t.Fatal(err)
	}
	assertLegacyDrainOrder(t, legacy, "e2", "e1")
	board.Runs = nil
	legacy, err = w.S.focusScopes(board, &TickReport{})
	if err != nil {
		t.Fatal(err)
	}
	assertLegacyDrainOrder(t, legacy, "e1", "e2")
}

func assertLegacyDrainOrder(t *testing.T, got []selection.FocusScope, first, second string) {
	t.Helper()
	if len(got) != 2 || got[0].Epic != first || got[1].Epic != second {
		t.Fatalf("legacy order: %+v", got)
	}
}

func assertDrainPriorityOrder(t *testing.T, got []selection.DrainScope, priority int) {
	t.Helper()
	if len(got) != 2 {
		t.Fatalf("scopes: %+v", got)
	}
	if got[0].Scope.Epic != "e1" || got[0].Priority != priority || got[0].Active != 1 {
		t.Fatalf("scopes: %+v", got)
	}
	if got[1].Scope.Epic != "e2" || got[1].Priority != 99 {
		t.Fatalf("scopes: %+v", got)
	}
}

func TestBeadDrainResolutionAndOverlap(t *testing.T) {
	w := newWorld(t)
	drainsEpic(w, "e", 1)
	board := model.Board{Focuses: []model.Focus{{Epic: "e"}, {Epic: "e.1", Bead: true}}}
	got, err := w.S.drainScopes(board, &TickReport{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got[1].Scope.Members) != 0 {
		t.Fatalf("overlap: %+v", got)
	}
	if _, owned := got[0].Scope.Members["e.1"]; !owned {
		t.Fatalf("earlier epic did not retain bead: %+v", got)
	}
	board.Focuses = board.Focuses[1:]
	got, err = w.S.drainScopes(board, &TickReport{})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleBeadScope(t, got)
	legacy, err := w.S.focusScopes(board, &TickReport{})
	if err != nil || len(legacy) != 1 || !maps.Equal(legacy[0].Members, got[0].Scope.Members) {
		t.Fatalf("legacy: %+v, %v", legacy, err)
	}
}

func assertSingleBeadScope(t *testing.T, got []selection.DrainScope) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("bead: %+v", got)
	}
	if !maps.Equal(got[0].Scope.Members, selection.BeadScope("e.1").Members) {
		t.Fatalf("bead: %+v", got)
	}
	if !maps.Equal(got[0].Scope.Allowed, selection.BeadScope("e.1").Allowed) {
		t.Fatalf("bead: %+v", got)
	}
}

type beadDrainEndCase struct {
	name            string
	missing, mode   bool
	reason, wording string
}

func TestBeadDrainEndCausesAndModeWording(t *testing.T) {
	for _, tc := range []beadDrainEndCase{
		{"closed legacy", false, false, "bead closed", "the fleet is back on the ordinary backlog"},
		{"missing legacy", true, false, "bead not found", "the fleet is back on the ordinary backlog"},
		{"closed drains", false, true, "bead closed", "the drain list is empty; nothing will be admitted"},
		{"missing drains", true, true, "bead not found", "the drain list is empty; nothing will be admitted"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkBeadDrainEnd(t, tc) })
	}
}

func checkBeadDrainEnd(t *testing.T, tc beadDrainEndCase) {
	t.Helper()
	w := newWorld(t, worldConfig(func(c *config.Config) {
		if tc.mode {
			c.Selection.Mode = config.SelectionModeDrains
		}
	}))
	if tc.missing {
		w.Beads.ShowErrors = map[string]error{"b": beads.ErrNotFound}
	} else {
		w.Beads.Statuses["b"] = "closed"
	}
	var report TickReport
	got, err := w.S.drainScopes(model.Board{Focuses: []model.Focus{{Epic: "b", Bead: true}}}, &report)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	assertBeadDrainEndAction(t, report.Actions, tc.reason+"; "+tc.wording)
	assertBeadDrainEndJournal(t, w.journal(config.SchedulerRunID), tc.reason)
}

func assertBeadDrainEndAction(t *testing.T, actions []Action, detail string) {
	t.Helper()
	for _, action := range actions {
		if action.Kind == "focus-cleared" && action.Detail == detail {
			return
		}
	}
	t.Fatalf("actions: %+v", actions)
}

func assertBeadDrainEndJournal(t *testing.T, journal []events.Event, reason string) {
	t.Helper()
	for _, event := range journal {
		if event.Event == events.FocusCleared && event.Data["reason"] == reason {
			return
		}
	}
	t.Fatalf("journal: %+v", journal)
}

func TestBeadDrainNeverClosesEpicOrUsesCeiling(t *testing.T) {
	w := newWorld(t)
	epic := beads.Bead("b", "changed type", beads.WithField("issue_type", selection.EpicIssueType))
	priority := 4
	epic.Priority = &priority
	w.Beads.Records["b"] = epic
	w.Beads.ChildrenByParent["parent"] = []beads.Record{epic}
	ceiling := 0
	board := model.Board{Focuses: []model.Focus{{Epic: "b", Bead: true, MaxPriority: &ceiling}}}
	got, err := w.S.drainScopes(board, &TickReport{})
	if err != nil || len(got) != 1 || got[0].Priority != priority || !maps.Equal(got[0].Scope.Members, selection.BeadScope("b").Members) || len(w.Beads.Closed) != 0 {
		t.Fatalf("scopes = %+v, closed = %v, err = %v", got, w.Beads.Closed, err)
	}
}
