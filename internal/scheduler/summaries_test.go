// Unit rows for the pure summary/predicate helpers in report.go and the
// TickReport shapes in types.go — the .7 JSON contract's key sets and
// orderings, and every clause of the exempt/superseded predicates
// (including which clause wins when more than one applies).
package scheduler

import (
	"math"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

func ptr[T any](v T) *T { return &v }

// requireKeySet asserts m's keys, as a SET (order-independent — map
// iteration order is not part of any contract here), equal want.
func requireKeySet[V any](t *testing.T, m map[string]V, want []string) {
	t.Helper()
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	wantSorted := append([]string(nil), want...)
	sort.Strings(wantSorted)
	if !slices.Equal(got, wantSorted) {
		t.Errorf("keys = %v, want %v", got, wantSorted)
	}
}

// -- TickReport.Document: the .7 JSON contract ----------------------------

func TestSummariesDocumentDerivesTheFourBooleansFromTheListsTheyName(t *testing.T) {
	report := &TickReport{
		Questions: []map[string]string{{"run": "tevel-a1"}},
		Blocked:   []map[string]any{{"run": "tevel-b2"}},
		Exhausted: []map[string]any{{"run": "tevel-c3"}},
		Stalled:   []map[string]any{{"run": "tevel-d4"}},
	}

	doc := report.Document()
	if !doc.NeedsInput || !doc.IsBlocked || !doc.IsExhausted || !doc.IsStalled {
		t.Errorf("booleans = %v/%v/%v/%v, want all true",
			doc.NeedsInput, doc.IsBlocked, doc.IsExhausted, doc.IsStalled)
	}
	bare := (&TickReport{}).Document()
	if bare.NeedsInput || bare.IsBlocked || bare.IsExhausted || bare.IsStalled {
		t.Errorf("bare booleans = %v/%v/%v/%v, want all false",
			bare.NeedsInput, bare.IsBlocked, bare.IsExhausted, bare.IsStalled)
	}
}

// -- BlockedByPhrase --------------------------------------------------------

func TestSummariesBlockedByPhrase(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"nil names no blocker", nil, NoNamedBlocker},
		{"empty names no blocker", []string{}, NoNamedBlocker},
		{"one bead", []string{"tevel-a1"}, "blocked by tevel-a1"},
		{"several beads join with a comma-space", []string{"tevel-a1", "tevel-b2"}, "blocked by tevel-a1, tevel-b2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BlockedByPhrase(tc.in); got != tc.want {
				t.Errorf("BlockedByPhrase(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// -- StallSupersededBy: one row per clause, order-sensitive -----------------

func TestSummariesStallSupersededBy(t *testing.T) {
	pane := "terminal_1"
	cases := []struct {
		name string
		run  model.RunState
		want string
	}{
		{"nil pane id", model.RunState{PaneID: nil}, "its pane is gone"},
		{"empty pane id counts as absent", model.RunState{PaneID: ptr("")}, "its pane is gone"},
		{"lost outranks everything after it",
			model.RunState{PaneID: &pane, Lost: true, WorkerStarted: false, BeadClosed: true},
			"its pane is gone"},
		{"no worker has reported starting",
			model.RunState{PaneID: &pane, WorkerStarted: false}, "no worker has reported starting in it"},
		{"bead closed outranks exhausted/blocked/needs-input",
			model.RunState{PaneID: &pane, WorkerStarted: true, BeadClosed: true, Exhausted: true, Blocked: true},
			"its bead is closed"},
		{"exhausted outranks blocked/needs-input",
			model.RunState{PaneID: &pane, WorkerStarted: true, Exhausted: true, Blocked: true},
			"it reported itself exhausted"},
		{"blocked outranks needs-input",
			model.RunState{PaneID: &pane, WorkerStarted: true, Blocked: true,
				Questions: []model.Question{{ID: "q1"}}},
			"it is blocked"},
		{"waiting on an answer",
			model.RunState{PaneID: &pane, WorkerStarted: true, Questions: []model.Question{{ID: "q1"}}},
			"it is waiting on an answer"},
		{"nothing supersedes a genuinely stalled run",
			model.RunState{PaneID: &pane, WorkerStarted: true}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StallSupersededBy(tc.run); got != tc.want {
				t.Errorf("StallSupersededBy(%+v) = %q, want %q", tc.run, got, tc.want)
			}
		})
	}
}

// -- DeadWorkerExempt: one row per clause, order-sensitive -------------------

func TestSummariesDeadWorkerExempt(t *testing.T) {
	mergedPR := &model.PullRequest{Number: 1, State: model.PrMerged, CI: model.CiSuccess}
	cases := []struct {
		name string
		run  model.RunState
		want string
	}{
		{"bead closed outranks merged/exhausted/blocked",
			model.RunState{BeadClosed: true, PR: mergedPR, Exhausted: true, Blocked: true},
			"its bead is closed"},
		{"merged outranks exhausted/blocked",
			model.RunState{PR: mergedPR, Exhausted: true, Blocked: true},
			"its pull request is merged"},
		{"exhausted outranks blocked",
			model.RunState{Exhausted: true, Blocked: true},
			"it reported itself exhausted"},
		{"blocked alone",
			model.RunState{Blocked: true},
			"it is blocked"},
		{"nothing exempts a genuinely dead worker",
			model.RunState{},
			""},
		{"a pending question does NOT exempt (unlike StallSupersededBy)",
			model.RunState{Questions: []model.Question{{ID: "q1"}}},
			""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DeadWorkerExempt(tc.run); got != tc.want {
				t.Errorf("DeadWorkerExempt(%+v) = %q, want %q", tc.run, got, tc.want)
			}
		})
	}
}

// -- UsableGrace --------------------------------------------------------

func TestSummariesUsableGrace(t *testing.T) {
	cases := []struct {
		name       string
		configured float64
		wantNil    bool
		want       float64
	}{
		{"zero is the documented off switch", 0, true, 0},
		{"negative reads the same as off", -5, true, 0},
		{"+Inf never elapses, so it is refused too", math.Inf(1), true, 0},
		{"-Inf is refused the same way", math.Inf(-1), true, 0},
		{"NaN must not sail a bare comparison past the guard", math.NaN(), true, 0},
		{"an ordinary positive grace is usable", 30, false, 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UsableGrace(tc.configured)
			if tc.wantNil {
				if got != nil {
					t.Errorf("UsableGrace(%v) = %v, want nil", tc.configured, *got)
				}
				return
			}
			if got == nil || *got != tc.want {
				t.Errorf("UsableGrace(%v) = %v, want %v", tc.configured, got, tc.want)
			}
		})
	}
}

// -- the summary functions: key sets pinned --------------------------------

func TestSummariesBlockedSummaryKeySetAndCopiesBlockedBy(t *testing.T) {
	run := model.RunState{RunID: "tevel-a1", BeadID: "tevel-a1", BlockedBy: []string{"tevel-b2"},
		BlockedReason: "no capacity", BlockedSource: "bd", BlockedAt: "2026-01-01T00:00:00+00:00", Title: "Fix it"}
	got := blockedSummary(run)
	requireKeySet(t, got, []string{"run", "bead", "blocked_by", "reason", "source", "since", "title"})

	blockedBy, ok := got["blocked_by"].([]string)
	if !ok {
		t.Fatalf("blocked_by = %#v, want []string", got["blocked_by"])
	}
	blockedBy[0] = "mutated"
	if run.BlockedBy[0] != "tevel-b2" {
		t.Error("blockedSummary shared run.BlockedBy's backing array instead of copying it")
	}
}

// TestSummariesBuildRunSummaryKeepsItsKeys pins the run.summary keys
// buildRunSummary has always folded: the adherence key is added by its
// caller, journalRunSummary, and changes none of these.
func TestSummariesBuildRunSummaryKeepsItsKeys(t *testing.T) {
	got := buildRunSummary(model.RunState{RunID: "r1", Workflow: events.WorkflowBuild}, nil, time.Unix(0, 0).UTC())
	requireKeySet(t, got, []string{
		"run", "formula", "outcome", "lane", "packages", "wall_clock_seconds",
		"step_durations", "stalls", "lost", "respawns",
	})
}

func TestSummariesUnattributedRunSummaryTwoRemedies(t *testing.T) {
	run := model.RunState{RunID: "tevel-a1"}

	withPane := unattributedRunSummary(run, &multiplexer.PaneInfo{PaneID: "terminal_1", TabName: "Agentic-slaves"}, "Rust-slaves")
	requireKeySet(t, withPane, []string{"run", "pane", "tab", "remedy"})
	if withPane["remedy"] != RemedyLeaveAlone {
		t.Errorf("remedy with a live pane = %v, want %v", withPane["remedy"], RemedyLeaveAlone)
	}

	withoutPane := unattributedRunSummary(run, nil, "Rust-slaves")
	requireKeySet(t, withoutPane, []string{"run", "pane", "tab", "remedy"})
	if withoutPane["remedy"] != RemedyAdoptOrRelease {
		t.Errorf("remedy with no pane = %v, want %v", withoutPane["remedy"], RemedyAdoptOrRelease)
	}
	if withoutPane["tab"] != "Rust-slaves" {
		t.Errorf("tab with no pane = %v, want the slaves tab passed in", withoutPane["tab"])
	}
}

func TestSummariesHasOpenPR(t *testing.T) {
	cases := []struct {
		name string
		run  model.RunState
		want bool
	}{
		{"no pull request at all", model.RunState{}, false},
		{"a merged pull request is not open", model.RunState{PR: &model.PullRequest{Number: 5, State: model.PrMerged}}, false},
		{"an open pull request with no usable number", model.RunState{PR: &model.PullRequest{Number: 0, State: model.PrOpen}}, false},
		{"an open, numbered pull request", model.RunState{PR: &model.PullRequest{Number: 5, State: model.PrOpen}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasOpenPR(tc.run); got != tc.want {
				t.Errorf("hasOpenPR(%+v) = %v, want %v", tc.run, got, tc.want)
			}
		})
	}
}

// -- runSort / sortRuns ---------------------------------------------------

func TestSummariesSortRunsPutsActiveRunsFirstThenOrdersByID(t *testing.T) {
	runs := []model.RunState{
		{RunID: "tevel-zz9", Lifecycle: model.LifecycleReaped},
		{RunID: "tevel-aa1", Lifecycle: model.LifecycleRunning},
		{RunID: "tevel-bb2", Lifecycle: model.LifecycleRunning},
		{RunID: "tevel-aa0", Lifecycle: model.LifecycleReleased},
	}

	sortRuns(runs)

	got := make([]string, len(runs))
	for i, r := range runs {
		got[i] = r.RunID
	}
	want := []string{"tevel-aa1", "tevel-bb2", "tevel-aa0", "tevel-zz9"}
	if !slices.Equal(got, want) {
		t.Fatalf("sortRuns order = %v, want %v", got, want)
	}
}

// -- titleOf ----------------------------------------------------------------

func TestSummariesTitleOf(t *testing.T) {
	sep := naming.Separator
	cases := []struct {
		name, in, want string
	}{
		{"bead, task and PR", "tevel-a1" + sep + "Fix the bug" + sep + "PR#42", "Fix the bug"},
		{"a leading marker is stripped first", "[BLOCKED] tevel-a1" + sep + "Fix the bug", "Fix the bug"},
		{"two leading markers are both stripped", "[EXHAUSTED] [BLOCKED] tevel-a1" + sep + "Fix the bug", "Fix the bug"},
		{"no separator at all: no recoverable task", "tevel-a1", ""},
		{"surrounding whitespace in the task is stripped", "tevel-a1" + sep + "  Fix the bug  " + sep + "PR#42", "Fix the bug"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := titleOf(tc.in); got != tc.want {
				t.Errorf("titleOf(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// -- briefReason --------------------------------------------------------

func TestSummariesBriefReason(t *testing.T) {
	pane := "terminal_1"
	cases := []struct {
		name                     string
		sourceStale, promptStale bool
		paneID                   *string
		want                     string
	}{
		{"source stale only", true, false, &pane, "pane terminal_1 predates this scheduler"},
		{"prompt stale only", false, true, &pane,
			"pane terminal_1 its instructions were edited since it started"},
		{"both facts join with \" and \"", true, true, &pane,
			"pane terminal_1 predates this scheduler and its instructions were edited since it started"},
		{"a nil pane id renders as -", true, false, nil, "pane - predates this scheduler"},
		{"an empty pane id is treated as absent too", true, false, ptr(""), "pane - predates this scheduler"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := briefReason(tc.sourceStale, tc.promptStale, tc.paneID); got != tc.want {
				t.Errorf("briefReason(%v, %v, %v) = %q, want %q",
					tc.sourceStale, tc.promptStale, tc.paneID, got, tc.want)
			}
		})
	}
}

// -- blockQuestionID ------------------------------------------------------

// -- MarkersOf ------------------------------------------------------------

// -- finaliseReport: the cross-file assembly this package's arm owns --------

func TestSummariesFinaliseReportTalliesAndFillsEveryList(t *testing.T) {
	cfg := config.DefaultConfig("/repo")
	cfg.Zellij.MaxPanes = 4
	s := New(Options{
		Config: cfg, Mux: adaptFake(zellij.NewFake()), Store: store.New(cfg, nil),
	})

	runs := map[string]model.RunState{}
	runs["tevel-owned"] = model.RunState{
		RunID: "tevel-owned", BeadID: "tevel-owned", Domain: "rust",
		Lifecycle: model.LifecycleRunning, PaneID: ptr("terminal_1"),
		PR: &model.PullRequest{Number: 5, State: model.PrOpen, CI: model.CiSuccess},
	}
	runs["tevel-foreign"] = model.RunState{
		RunID: "tevel-foreign", BeadID: "tevel-foreign", Domain: "agentic",
		Lifecycle: model.LifecycleRunning,
	}
	runs["tevel-unattributed"] = model.RunState{
		RunID: "tevel-unattributed", BeadID: "tevel-unattributed",
		Lifecycle: model.LifecycleRunning,
	}
	runs["tevel-blocked"] = model.RunState{
		RunID: "tevel-blocked", BeadID: "tevel-blocked", Domain: "rust",
		Lifecycle: model.LifecycleRunning, Blocked: true, BlockedReason: "no capacity",
	}

	full := model.Board{Runs: runs}
	owned := full.ForDomain("rust")
	report := &TickReport{}

	s.finaliseReport(report, full, owned, "rust")

	if report.Foreign != 1 {
		t.Errorf("Foreign = %d, want 1", report.Foreign)
	}
	if report.Unattributed != 1 {
		t.Errorf("Unattributed = %d, want 1", report.Unattributed)
	}
	if len(report.ForeignRuns) != 1 || report.ForeignRuns[0]["run"] != "tevel-foreign" {
		t.Errorf("ForeignRuns = %v, want one row for tevel-foreign", report.ForeignRuns)
	}
	if report.Active != 2 { // tevel-owned and tevel-blocked, both running and owned by rust
		t.Errorf("Active = %d, want 2", report.Active)
	}
	if report.FreeSlots != 2 { // 4 - 2
		t.Errorf("FreeSlots = %d, want 2", report.FreeSlots)
	}
	if len(report.Blocked) != 1 || report.Blocked[0]["run"] != "tevel-blocked" {
		t.Errorf("Blocked = %v, want one row for tevel-blocked", report.Blocked)
	}
	if len(report.OpenPullRequests) != 1 || report.OpenPullRequests[0]["run"] != "tevel-owned" {
		t.Errorf("OpenPullRequests = %v, want one row for tevel-owned", report.OpenPullRequests)
	}
	if len(report.Runs) != 2 {
		t.Errorf("Runs = %v, want 2 (owned narrowed to rust)", report.Runs)
	}
}

func TestSummariesFinaliseReportZeroesForeignAndUnattributedForAnUnscopedFleet(t *testing.T) {
	cfg := config.DefaultConfig("/repo")
	s := New(Options{Config: cfg, Mux: adaptFake(zellij.NewFake()), Store: store.New(cfg, nil)})

	runs := map[string]model.RunState{}
	runs["tevel-a1"] = model.RunState{RunID: "tevel-a1", BeadID: "tevel-a1", Lifecycle: model.LifecycleRunning}
	full := model.Board{Runs: runs}
	report := &TickReport{}

	// An un-scoped fleet (owns == "") owns the whole board — see
	// finaliseReport's own comment on the redundant-looking !OwnedBy check.
	s.finaliseReport(report, full, full, "")

	if report.Foreign != 0 || report.Unattributed != 0 {
		t.Errorf("Foreign=%d Unattributed=%d, want 0 and 0 for an un-scoped fleet",
			report.Foreign, report.Unattributed)
	}
}
