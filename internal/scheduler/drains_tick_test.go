// Whole-tick suite for a SET of concurrent focus drains: fair-share pick
// order, independent failure and ending, backlog suppression, and the report.
package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/selection"
)

// drainsEpic registers an open epic with n unlabelled children <epic>.1..n and
// returns the children (also placed in the ready list by drainsWorld).
func drainsEpic(w *world, epic string, n int) []beads.Record {
	w.Beads.Records[epic] = beads.Bead(epic, "Epic "+epic,
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
	var kids []beads.Record
	for i := 1; i <= n; i++ {
		kids = append(kids, beads.Bead(fmt.Sprintf("%s.%d", epic, i), "Child", beads.WithLabels(nil)))
	}
	w.Beads.ChildrenByParent[epic] = kids
	return kids
}

// drainsSet journals a drain on epic; the first plain, the rest mode add.
func drainsSet(w *world, epic string, add bool) {
	data := map[string]any{"epic": epic, "set_by": "aaron"}
	if add {
		data[events.FocusSetModeKey] = events.FocusSetModeAdd
	}
	w.record(config.SchedulerRunID, events.FocusSet, data, events.ActorHuman)
}

// drainsTwo is a world with drains ea (journaled first) and eb, each holding
// n ready children, and panes spare slots.
func drainsTwo(t *testing.T, n, panes, spawns int) *world {
	t.Helper()
	w := newWorld(t, worldConfig(func(c *config.Config) {
		c.Zellij.MaxPanes = panes
		c.Guardrails.MaxSpawnsPerTick = spawns
	}))
	a := drainsEpic(w, "tevel-ea", n)
	b := drainsEpic(w, "tevel-eb", n)
	w.Beads.ReadyBeads = append(slices.Clone(a), b...)
	drainsSet(w, "tevel-ea", false)
	drainsSet(w, "tevel-eb", true)
	return w
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Fair share across drains
func TestSpawnFairShareStartsWithTheLeastActiveDrain(t *testing.T) {
	t.Run("the drain holding fewer runs wins the only free slot", func(t *testing.T) {
		w := newWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 3 }))
		a := drainsEpic(w, "tevel-ea", 4)
		b := drainsEpic(w, "tevel-eb", 3)
		drainsSet(w, "tevel-ea", false)
		// Only A is drained at first: two of its beads get runs.
		w.Beads.ReadyBeads = a[:2]
		w.tick()
		if len(w.Beads.Claimed) != 2 {
			t.Fatalf("fixture: claimed = %v, want A's two beads", w.Beads.Claimed)
		}

		drainsSet(w, "tevel-eb", true)
		w.Beads.ReadyBeads = append(slices.Clone(a), b...)
		report := w.tick()

		if len(w.Beads.Claimed) != 3 || w.Beads.Claimed[2] != "tevel-eb.1" {
			t.Errorf("claimed = %v, want the one new spawn to be tevel-eb.1", w.Beads.Claimed)
		}
		if len(report.Focuses) != 2 || report.Focuses[0]["active"] != 2 || report.Focuses[1]["active"] != 0 {
			t.Errorf("focuses active = %v, want journal order with 2 then 0", report.Focuses)
		}
	})
	t.Run("equal share alternates starting with the first drain", func(t *testing.T) {
		w := drainsTwo(t, 3, 4, 4)

		w.tick()

		want := []string{"tevel-ea.1", "tevel-eb.1", "tevel-ea.2", "tevel-eb.2"}
		if !slices.Equal(w.Beads.Claimed, want) {
			t.Errorf("claimed = %v, want %v", w.Beads.Claimed, want)
		}
	})
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Each drain ends and fails on its own
func TestTickOneDrainsBdFailureDoesNotStopTheOther(t *testing.T) {
	w := drainsTwo(t, 2, 4, 4)
	w.S.Beads = &mintShowFailing{Client: w.S.Beads, failID: "tevel-ea"}

	report := w.tick()

	if len(report.Errors) != 1 || !strings.HasPrefix(report.Errors[0], "focus tevel-ea: cannot read the epic from bd (") ||
		!strings.HasSuffix(report.Errors[0], ") — selecting nothing for it this tick rather than falling back to the backlog") {
		t.Fatalf("errors = %q, want exactly one naming tevel-ea", report.Errors)
	}
	want := []string{"tevel-eb.1", "tevel-eb.2"}
	if !slices.Equal(w.Beads.Claimed, want) {
		t.Errorf("claimed = %v, want only B's %v", w.Beads.Claimed, want)
	}
}

func TestTickSoleDrainBdFailureSelectsNothing(t *testing.T) {
	w := newWorld(t)
	drainsEpic(w, "tevel-ea", 1)
	w.Beads.ReadyBeads = []beads.Record{agenticBead("tevel-backlog", "Backlog")}
	drainsSet(w, "tevel-ea", false)
	w.S.Beads = &mintShowFailing{Client: w.S.Beads, failID: "tevel-ea"}

	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want nothing", w.Beads.Claimed)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "focus tevel-ea:") {
		t.Errorf("errors = %q, want exactly one naming tevel-ea", report.Errors)
	}
	if len(report.Rejections) != 1 || report.Rejections[0]["bead"] != "tevel-backlog" ||
		report.Rejections[0]["reason"] != "not in the focused epic tevel-ea" {
		t.Errorf("rejections = %v, want the backlog bead outside the focused epic", report.Rejections)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Each drain ends and fails on its own
func TestTickEndsOnlyTheDrainedDrain(t *testing.T) {
	w := drainsTwo(t, 2, 4, 4)
	w.Beads.Statuses["tevel-ea"] = beads.StatusClosed

	report := w.tick()

	var cleared *Action
	for i := range report.Actions {
		if report.Actions[i].Kind == "focus-cleared" {
			cleared = &report.Actions[i]
		}
	}
	if cleared == nil || cleared.RunID != "tevel-ea" {
		t.Fatalf("focus-cleared action = %+v, want one for tevel-ea", cleared)
	}
	rec := findEvent(w.journal(config.SchedulerRunID), events.FocusCleared)
	if rec == nil || rec.Data["epic"] != "tevel-ea" || rec.Data["kind"] != "drained" {
		t.Errorf("focus.cleared = %+v, want epic tevel-ea kind drained", rec)
	}
	if len(report.Focuses) != 1 || report.Focuses[0]["epic"] != "tevel-eb" {
		t.Errorf("report.Focuses = %v, want only tevel-eb", report.Focuses)
	}
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Focuses) != 1 || board.Focuses[0].Epic != "tevel-eb" {
		t.Errorf("board focuses = %+v, want [tevel-eb]", board.Focuses)
	}
	if want := []string{"tevel-eb.1", "tevel-eb.2"}; !slices.Equal(w.Beads.Claimed, want) {
		t.Errorf("claimed = %v, want %v", w.Beads.Claimed, want)
	}
}

func TestTickBacklogSuppressedWhileAnyDrainIsActive(t *testing.T) {
	w := drainsTwo(t, 1, 4, 4)
	w.Beads.ReadyBeads = append(w.Beads.ReadyBeads, agenticBead("tevel-backlog", "Backlog"))

	report := w.tick()

	if slices.Contains(w.Beads.Claimed, "tevel-backlog") {
		t.Errorf("claimed = %v, the backlog bead must not be", w.Beads.Claimed)
	}
	found := false
	for _, r := range report.Rejections {
		if r["bead"] == "tevel-backlog" {
			found = true
			if !strings.HasPrefix(r["reason"], "not in any focused epic") {
				t.Errorf("reason = %q, want prefix %q", r["reason"], "not in any focused epic")
			}
		}
	}
	if !found {
		t.Errorf("rejections = %v, want the backlog bead", report.Rejections)
	}
}

func TestTickReportDocumentFocusesList(t *testing.T) {
	w := newWorld(t)
	a := drainsEpic(w, "tevel-ea", 1)
	b := drainsEpic(w, "tevel-eb", 1)
	risky := beads.Bead("tevel-ea.9", "Risky", beads.WithLabels([]any{"no-auto"}))
	w.Beads.ChildrenByParent["tevel-ea"] = append(slices.Clone(a), risky)
	w.Beads.ReadyBeads = append(append(slices.Clone(a), risky), b...)
	drainsSet(w, "tevel-ea", false)
	drainsSet(w, "tevel-eb", true)

	report := w.tick()
	doc := decodeDocument(t, report)

	list, _ := doc["focuses"].([]any)
	if len(list) != 2 {
		t.Fatalf("focuses = %v, want two entries", doc["focuses"])
	}
	if _, has := doc["focus"]; has {
		t.Error(`document has a "focus" key, want only "focuses"`)
	}
	first, second := list[0].(map[string]any), list[1].(map[string]any)
	if first["epic"] != "tevel-ea" || second["epic"] != "tevel-eb" {
		t.Errorf("order = %v, %v, want journal order ea, eb", first["epic"], second["epic"])
	}
	for _, e := range []map[string]any{first, second} {
		for _, k := range []string{"ready", "awaiting_consent", "active"} {
			if _, ok := e[k]; !ok {
				t.Errorf("entry %v lacks %q", e["epic"], k)
			}
		}
	}
	for _, e := range []map[string]any{first, second} {
		if e["ready"] != float64(1) {
			t.Errorf("%v ready = %v, want 1 (its own candidate only)", e["epic"], e["ready"])
		}
		if e["active"] != float64(0) {
			t.Errorf("%v active = %v, want 0 (no runs)", e["epic"], e["active"])
		}
	}
	if got, _ := first["awaiting_consent"].([]any); len(got) != 1 {
		t.Errorf("A awaiting_consent = %v, want the no-auto bead", first["awaiting_consent"])
	}
	if got, ok := second["awaiting_consent"].([]any); !ok || len(got) != 0 {
		t.Errorf("B awaiting_consent = %v, want []", second["awaiting_consent"])
	}

	quiet := newWorld(t).tick()
	if got, ok := decodeDocument(t, quiet)["focuses"].([]any); !ok || len(got) != 0 {
		t.Errorf("no drain: focuses = %v, want []", decodeDocument(t, quiet)["focuses"])
	}
}

func decodeDocument(t *testing.T, report TickReport) map[string]any {
	t.Helper()
	raw, err := json.Marshal(report.Document())
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// clearedDetails maps each focus-cleared action's epic to its detail.
func clearedDetails(report TickReport) map[string]string {
	got := map[string]string{}
	for _, a := range report.Actions {
		if a.Kind == "focus-cleared" {
			got[a.RunID] = a.Detail
		}
	}
	return got
}

// TestTickDrainEndWordingTracksRemainingDrains pins the focus-cleared detail:
// "back on the ordinary backlog" only when no drain remains, otherwise how many
// other drains still suppress it — including a drain bd could not read this
// tick, which is still focused, and drains that end later in the same tick.
func TestTickDrainEndWordingTracksRemainingDrains(t *testing.T) {
	const (
		back = "the epic is closed; the fleet is back on the ordinary backlog"
		one  = "the epic is closed; 1 other drain is still active, so the ordinary backlog stays suppressed"
		two  = "the epic is closed; 2 other drains are still active, so the ordinary backlog stays suppressed"
	)
	cases := []struct {
		name   string
		epics  []string
		closed []string
		failID string
		want   map[string]string
	}{
		{name: "sole drain ends", epics: []string{"tevel-ea"}, closed: []string{"tevel-ea"},
			want: map[string]string{"tevel-ea": back}},
		{name: "one of two ends", epics: []string{"tevel-ea", "tevel-eb"}, closed: []string{"tevel-ea"},
			want: map[string]string{"tevel-ea": one}},
		{name: "one of three ends", epics: []string{"tevel-ea", "tevel-eb", "tevel-ec"}, closed: []string{"tevel-eb"},
			want: map[string]string{"tevel-eb": two}},
		{name: "both of two end", epics: []string{"tevel-ea", "tevel-eb"}, closed: []string{"tevel-ea", "tevel-eb"},
			want: map[string]string{"tevel-ea": back, "tevel-eb": back}},
		{name: "unreadable drain still counts", epics: []string{"tevel-ea", "tevel-eb"}, closed: []string{"tevel-ea"},
			failID: "tevel-eb", want: map[string]string{"tevel-ea": one}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			for i, epic := range tc.epics {
				w.Beads.ReadyBeads = append(w.Beads.ReadyBeads, drainsEpic(w, epic, 1)...)
				drainsSet(w, epic, i > 0)
			}
			for _, epic := range tc.closed {
				w.Beads.Statuses[epic] = beads.StatusClosed
			}
			if tc.failID != "" {
				w.S.Beads = &mintShowFailing{Client: w.S.Beads, failID: tc.failID}
			}

			report := w.tick()

			if got := clearedDetails(report); !maps.Equal(got, tc.want) {
				t.Errorf("focus-cleared details = %q, want %q", got, tc.want)
			}
		})
	}
}

// A drain whose epic bd cannot read gets no report entry, but its scope still
// competes in the fair-share sort with active counted over its own epic.
func TestFocusScopesSortsAnUnreadableDrainByItsOwnActiveCount(t *testing.T) {
	w := newWorld(t)
	drainsEpic(w, "tevel-ea", 1)
	drainsEpic(w, "tevel-eb", 1)
	w.S.Beads = &mintShowFailing{Client: w.S.Beads, failID: "tevel-ea"}
	board := model.Board{
		Focuses: []model.Focus{{Epic: "tevel-eb"}, {Epic: "tevel-ea"}}, // journal order: B then A
		Runs: map[string]model.RunState{
			"tevel-eb.1": {RunID: "tevel-eb.1", BeadID: "tevel-eb.1", Lifecycle: model.LifecycleRunning},
		},
	}
	var report TickReport

	scopes, err := w.S.focusScopes(board, &report)

	if err != nil {
		t.Fatalf("focusScopes: %v", err)
	}
	if len(scopes) != 2 || scopes[0].Epic != "tevel-ea" || scopes[1].Epic != "tevel-eb" {
		t.Fatalf("scopes = %+v, want tevel-ea (0 active) sorted ahead of tevel-eb (1 active)", scopes)
	}
	if want := map[string]struct{}{"tevel-ea": {}}; !maps.Equal(scopes[0].Members, want) {
		t.Errorf("failed drain members = %v, want only its epic", scopes[0].Members)
	}
	if len(report.Errors) != 1 || !strings.HasPrefix(report.Errors[0], "focus tevel-ea:") {
		t.Errorf("errors = %v, want one focus tevel-ea error", report.Errors)
	}
	if len(report.Focuses) != 1 || report.Focuses[0]["epic"] != "tevel-eb" || report.Focuses[0]["active"] != 1 {
		t.Errorf("focuses = %v, want only tevel-eb with active 1", report.Focuses)
	}
}

func TestFillFocusReportSkipsAnEntryWithoutAStringEpic(t *testing.T) {
	focuses := []map[string]any{{"epic": "tevel-ea"}, {"epic": "tevel-eb"}, {"title": "no epic"}, {"epic": 7}}
	sel := selection.Selection{
		Candidates: []selection.Candidate{
			{BeadID: "tevel-eb.1", FocusEpic: "tevel-eb"},
			{BeadID: "tevel-eb.2", FocusEpic: "tevel-eb"},
			{BeadID: "tevel-ea.1", FocusEpic: "tevel-ea"},
			{BeadID: "tevel-backlog"},
		},
		NeedsConsent: []selection.Candidate{{BeadID: "tevel-ea.9", Title: "Risky", FocusEpic: "tevel-ea"}},
	}

	fillFocusReport(focuses, sel, false)

	if focuses[0]["ready"] != 1 {
		t.Errorf("ea ready = %v, want 1", focuses[0]["ready"])
	}
	wantConsent := []map[string]string{{
		"bead": "tevel-ea.9", "title": "Risky", "clear_with": config.Program + " focus --allow tevel-ea.9",
	}}
	if got, ok := focuses[0]["awaiting_consent"].([]map[string]string); !ok || !reflect.DeepEqual(got, wantConsent) {
		t.Errorf("ea awaiting_consent = %v, want %v", focuses[0]["awaiting_consent"], wantConsent)
	}
	if focuses[1]["ready"] != 2 {
		t.Errorf("eb ready = %v, want 2", focuses[1]["ready"])
	}
	if got, ok := focuses[1]["awaiting_consent"].([]map[string]string); !ok || got == nil || len(got) != 0 {
		t.Errorf("eb awaiting_consent = %#v, want a non-nil empty slice", focuses[1]["awaiting_consent"])
	}
	for _, i := range []int{2, 3} {
		for _, key := range []string{"ready", "awaiting_consent"} {
			if v, present := focuses[i][key]; present {
				t.Errorf("focuses[%d] has %q = %v, want it left untouched", i, key, v)
			}
		}
	}
}

func TestTickReportFocusesStayInJournalOrderWhenFairShareReordersThem(t *testing.T) {
	w := newWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 3 }))
	a := drainsEpic(w, "tevel-ea", 4)
	b := drainsEpic(w, "tevel-eb", 1)
	drainsSet(w, "tevel-ea", false)
	w.Beads.ReadyBeads = a[:2]
	w.tick()
	if len(w.Beads.Claimed) != 2 {
		t.Fatalf("fixture: claimed = %v, want A's two beads", w.Beads.Claimed)
	}

	drainsSet(w, "tevel-eb", true)
	w.Beads.ReadyBeads = append(slices.Clone(a), b...)
	report := w.tick()

	if len(w.Beads.Claimed) != 3 || w.Beads.Claimed[2] != "tevel-eb.1" {
		t.Errorf("claimed = %v, want the one new spawn to be tevel-eb.1", w.Beads.Claimed)
	}
	if len(report.Focuses) != 2 {
		t.Fatalf("focuses = %v, want two entries", report.Focuses)
	}
	for i, want := range []struct {
		epic          string
		active, ready int
	}{{"tevel-ea", 2, 2}, {"tevel-eb", 0, 1}} {
		f := report.Focuses[i]
		if f["epic"] != want.epic || f["active"] != want.active || f["ready"] != want.ready {
			t.Errorf("focuses[%d] = %v, want epic %s active %d ready %d (journal order)", i, f, want.epic, want.active, want.ready)
		}
	}
}

func TestAdoptRecordsNoDrainAttribution(t *testing.T) {
	pane := multiplexer.PaneInfo{PaneID: "terminal_7", TabID: "2", Title: "tevel-task"}
	t.Run("adopt withholds the drain", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-cap", "trace_id": mintFocusTrace})

		if err := s.adopt("tevel-task", pane, nil, "rust", &TickReport{}); err != nil {
			t.Fatalf("adopt: %v", err)
		}

		claimed := findEvent(readJournal(t, s, "tevel-task"), events.RunClaimed)
		if claimed == nil {
			t.Fatal("no run.claimed")
		}
		mintAbsent(t, claimed.Data, "focus_epic", "focus_trace_id")
		if claimed.Data["epic"] != "tevel-cap" || claimed.Data["epic_root"] != "tevel-root" {
			t.Errorf("epic/epic_root = %v/%v, want tevel-cap/tevel-root", claimed.Data["epic"], claimed.Data["epic_root"])
		}
	})
	t.Run("control: a drain pick carries it", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-cap", "trace_id": mintFocusTrace})

		d := mintStartBeadIn(t, s, "tevel-task", "tevel-cap")

		if d["focus_epic"] != "tevel-cap" || d["focus_trace_id"] != mintFocusTrace {
			t.Errorf("focus_epic/focus_trace_id = %v/%v, want tevel-cap/%s", d["focus_epic"], d["focus_trace_id"], mintFocusTrace)
		}
	})
}

func TestFocusTraceIDIsEmptyForAClosedOrAbsentDrain(t *testing.T) {
	setCap := func(t *testing.T, s *Scheduler) {
		t.Helper()
		mintSetFocus(t, s, map[string]any{"epic": "tevel-cap", "trace_id": mintFocusTrace})
	}
	t.Run("open", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		setCap(t, s)
		if got := s.focusTraceID("tevel-cap"); got != mintFocusTrace {
			t.Errorf("focusTraceID = %q, want %s", got, mintFocusTrace)
		}
	})
	t.Run("closed", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		setCap(t, s)
		cleared := map[string]any{"epic": "tevel-cap", "reason": "done", "kind": "drained"}
		if _, err := s.Store.Record(config.SchedulerRunID, events.FocusCleared, cleared, events.ActorScheduler); err != nil {
			t.Fatal(err)
		}
		if got := s.focusTraceID("tevel-cap"); got != "" {
			t.Errorf("focusTraceID = %q, want empty for a closed drain", got)
		}
		mintAbsent(t, mintStartBeadIn(t, s, "tevel-task", "tevel-cap"), "focus_epic", "focus_trace_id")
	})
	t.Run("absent", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		setCap(t, s)
		if got := s.focusTraceID("tevel-third"); got != "" {
			t.Errorf("focusTraceID = %q, want empty for an absent drain", got)
		}
		mintAbsent(t, mintStartBeadIn(t, s, "tevel-task", "tevel-third"), "focus_epic", "focus_trace_id")
	})
	t.Run("no journal", func(t *testing.T) {
		s := mintScheduler(t)
		if got := s.focusTraceID("tevel-cap"); got != "" {
			t.Errorf("focusTraceID = %q, want empty with nothing recorded", got)
		}
	})
}

func TestActiveRunsCountsOnlyActiveRunsOnMembers(t *testing.T) {
	members := map[string]struct{}{}
	board := model.Board{Runs: map[string]model.RunState{}}
	lifecycles := []model.Lifecycle{
		model.LifecycleClaimed, model.LifecycleRunning, // active: count
		model.LifecycleQueued, model.LifecycleReaped, model.LifecycleArchived, model.LifecycleReleased,
	}
	for i, lc := range lifecycles {
		id := fmt.Sprintf("tevel-ea.%d", i+1)
		members[id] = struct{}{}
		board.Runs[id] = model.RunState{RunID: id, BeadID: id, Lifecycle: lc}
	}
	board.Runs["tevel-other"] = model.RunState{RunID: "tevel-other", BeadID: "tevel-other", Lifecycle: model.LifecycleRunning}

	if got := activeRuns(board, members); got != 2 {
		t.Errorf("activeRuns = %d, want 2 (claimed and running members only)", got)
	}
}

// listingCounting counts the tracker's listing calls and can fail Unfinished.
type listingCounting struct {
	beads.Client
	unfinished, subtree int
	unfinishedErr       error
	showID              string
	showErr             error
}

func (l *listingCounting) Show(id string) (beads.Record, error) {
	if l.showErr != nil && id == l.showID {
		return beads.Record{}, l.showErr
	}
	return l.Client.Show(id)
}

func (l *listingCounting) Unfinished() ([]beads.Record, error) {
	l.unfinished++
	if l.unfinishedErr != nil {
		return nil, l.unfinishedErr
	}
	return l.Client.Unfinished()
}

func (l *listingCounting) Subtree(root string) ([]beads.Record, error) {
	l.subtree++
	return l.Client.Subtree(root)
}

func TestFocusScopesAnUnreadableEarlierDrainKeepsItsBeads(t *testing.T) {
	w := newWorld(t, worldConfig(func(c *config.Config) {
		c.Zellij.MaxPanes = 6
		c.Guardrails.MaxSpawnsPerTick = 6
	}))
	a := drainsEpic(w, "tevel-ea", 2)
	b := drainsEpic(w, "tevel-eb", 2)
	// ea sits beneath eb, so eb's subtree contains ea and its children.
	w.Beads.ChildrenByParent["tevel-eb"] = append(w.Beads.ChildrenByParent["tevel-eb"],
		beads.Bead("tevel-ea", "Epic tevel-ea", beads.WithLabels(nil)))
	w.Beads.ReadyBeads = append(slices.Clone(a), b...)
	drainsSet(w, "tevel-ea", false)
	drainsSet(w, "tevel-eb", true)
	w.S.Beads = &mintShowFailing{Client: w.S.Beads, failID: "tevel-ea"}

	board := model.Board{Focuses: []model.Focus{{Epic: "tevel-ea"}, {Epic: "tevel-eb"}}}
	var scopeReport TickReport
	scopes, err := w.S.focusScopes(board, &scopeReport)
	if err != nil {
		t.Fatalf("focusScopes: %v", err)
	}
	byEpic := map[string]selection.FocusScope{}
	for _, sc := range scopes {
		byEpic[sc.Epic] = sc
	}
	if want := map[string]struct{}{"tevel-ea": {}}; !maps.Equal(byEpic["tevel-ea"].Members, want) {
		t.Errorf("unreadable drain members = %v, want only its epic", byEpic["tevel-ea"].Members)
	}
	for _, id := range []string{"tevel-ea", "tevel-ea.1", "tevel-ea.2"} {
		if _, taken := byEpic["tevel-eb"].Members[id]; taken {
			t.Errorf("tevel-eb scope holds %s, which the unreadable earlier drain claimed", id)
		}
	}
	if _, ok := byEpic["tevel-eb"].Members["tevel-eb.1"]; !ok {
		t.Errorf("tevel-eb scope = %v, want its own children", byEpic["tevel-eb"].Members)
	}

	report := w.tick()

	if want := []string{"tevel-eb.1", "tevel-eb.2"}; !slices.Equal(w.Beads.Claimed, want) {
		t.Errorf("claimed = %v, want exactly %v", w.Beads.Claimed, want)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "focus tevel-ea:") {
		t.Errorf("errors = %q, want exactly one naming tevel-ea", report.Errors)
	}
}

func TestTickResolvesEveryDrainFromOneListing(t *testing.T) {
	w := drainsTwo(t, 3, 4, 4)
	counter := &listingCounting{Client: w.S.Beads}
	w.S.Beads = counter

	w.tick()

	if counter.unfinished != 1 || counter.subtree != 0 {
		t.Errorf("Unfinished calls = %d, Subtree calls = %d, want 1 and 0", counter.unfinished, counter.subtree)
	}
	want := []string{"tevel-ea.1", "tevel-eb.1", "tevel-ea.2", "tevel-eb.2"}
	if !slices.Equal(w.Beads.Claimed, want) {
		t.Errorf("claimed = %v, want %v", w.Beads.Claimed, want)
	}
}

func TestTickFailedListingIdlesEveryDrain(t *testing.T) {
	w := drainsTwo(t, 2, 4, 4)
	w.S.Beads = &listingCounting{Client: w.S.Beads, unfinishedErr: errs.Beadsf("list failed")}

	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want nothing", w.Beads.Claimed)
	}
	if len(report.Errors) != 2 ||
		!strings.HasPrefix(report.Errors[0], "focus tevel-ea: cannot read the epic from bd (") ||
		!strings.HasPrefix(report.Errors[1], "focus tevel-eb: cannot read the epic from bd (") {
		t.Errorf("errors = %q, want tevel-ea then tevel-eb", report.Errors)
	}
	if got := clearedDetails(report); len(got) != 0 {
		t.Errorf("focus-cleared = %q, want no drain ended", got)
	}
}

func TestFocusScopesNonSchedulerShowErrorPropagatesWithoutListing(t *testing.T) {
	w := drainsTwo(t, 2, 4, 4)
	boom := errors.New("plain non-scheduler failure")
	counter := &listingCounting{Client: w.S.Beads, showID: "tevel-ea", showErr: boom}
	w.S.Beads = counter

	board := model.Board{Focuses: []model.Focus{{Epic: "tevel-ea"}, {Epic: "tevel-eb"}}}
	// Drain resolution itself, on a listing nothing has read yet: focusScopes
	// now runs the drain close pass first, and that pass lists the tracker
	// on the same shared listing before any drain is resolved.
	_, err := w.S.resolveDrains(board, beads.NewListing(counter), newEpicCloseOutcome(), &TickReport{})

	if !errors.Is(err, boom) {
		t.Fatalf("resolveDrains err = %v, want %v", err, boom)
	}
	if counter.unfinished != 0 {
		t.Errorf("Unfinished calls = %d, want 0 before a non-scheduler error propagates", counter.unfinished)
	}
}

// TestTickFocusWorkableUnevaluatedOnEveryEarlyReturn pins tevel-iw6l22: each
// way a tick can skip selection leaves the drain's "ready" at its placeholder
// 0, so the report must carry why instead of letting it read as a count — and
// a tick that DID run selection must carry no reason at all.
func TestTickFocusWorkableUnevaluatedOnEveryEarlyReturn(t *testing.T) {
	// oneDrain is a world draining tevel-ea, whose n children are all ready.
	oneDrain := func(t *testing.T, n int, adjust func(*config.Config)) *world {
		t.Helper()
		w := newWorld(t, worldConfig(adjust))
		w.Beads.ReadyBeads = drainsEpic(w, "tevel-ea", n)
		drainsSet(w, "tevel-ea", false)
		return w
	}
	assertUnevaluated := func(t *testing.T, report TickReport, want string) {
		t.Helper()
		if report.WorkableUnevaluated != want {
			t.Errorf("WorkableUnevaluated = %q, want %q", report.WorkableUnevaluated, want)
		}
		if len(report.Focuses) != 1 || report.Focuses[0]["epic"] != "tevel-ea" {
			t.Fatalf("Focuses = %v, want the tevel-ea drain reported", report.Focuses)
		}
	}

	t.Run("selection ran: no reason, ready is a count", func(t *testing.T) {
		w := oneDrain(t, 3, func(c *config.Config) { c.Zellij.MaxPanes = 1 })
		report := w.tick()
		assertUnevaluated(t, report, "")
		if report.Focuses[0]["ready"] != 3 {
			t.Errorf("ready = %v, want 3", report.Focuses[0]["ready"])
		}
	})
	t.Run("every pane in use", func(t *testing.T) {
		w := oneDrain(t, 4, func(*config.Config) {})
		w.tick() // fills both panes
		if got := len(w.Beads.Claimed); got != w.S.Config.Zellij.MaxPanes {
			t.Fatalf("fixture: claimed = %v, want the fleet at its ceiling", w.Beads.Claimed)
		}
		assertUnevaluated(t, w.tick(), workableNoFreePanes)
	})
	t.Run("no spawn slot granted", func(t *testing.T) {
		w := oneDrain(t, 2, func(*config.Config) {})
		budget := 0
		assertUnevaluated(t, w.tickAs(nil, &budget), workableNoSpawnBudget)
	})
	t.Run("usage cap holds admission below max panes", func(t *testing.T) {
		w := oneDrain(t, 2, func(*config.Config) {})
		const hold = "throttle cap 1 of 2: anthropic 80%"
		ctx := throttleCtx(ThrottleOrders{Level: "80%", AdmissionHold: hold})
		budget := 0
		assertUnevaluated(t, w.tickAs(ctx, &budget), hold)
		pauseSet(w, "", "operator pause takes precedence")
		assertUnevaluated(t, w.tickAs(ctx, &budget), workablePaused)
	})
	t.Run("worker command unset", func(t *testing.T) {
		w := oneDrain(t, 2, func(c *config.Config) { c.Worker.Command = nil })
		report := w.tick()
		assertUnevaluated(t, report, workableWorkerCommandUnavailable)
		if len(report.Errors) == 0 {
			t.Error("Errors is empty, want the unset worker command named there")
		}
	})
	t.Run("worktree guardrail refusal", func(t *testing.T) {
		w := oneDrain(t, 2, func(c *config.Config) {
			c.Worktree.Enabled = false
			c.Guardrails.RequireWorktree = true
		})
		report := w.tick()
		assertUnevaluated(t, report, workableGuardrailRefused)
		if len(report.Errors) == 0 {
			t.Error("Errors is empty, want the guardrail refusal named there")
		}
	})
}
