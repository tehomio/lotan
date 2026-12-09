// Unit rows for the substrate: New's default resolution, the anchor/tab
// helpers, and the two shared bead-bookkeeping writes. Table-driven where a
// function has several independent clauses; one row per clause otherwise.
// Nothing here drives a tick.
package scheduler

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

// -- test helpers -----------------------------------------------------

func newTestScheduler(t *testing.T) (*Scheduler, config.Config, *store.Store) {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	st := store.New(cfg, nil)
	return New(Options{
		Config: cfg,
		Mux:    adaptFake(zellij.NewFake()),
		Beads:  beads.NewFake(),
		Github: github.NewFake(),
		Store:  st,
	}), cfg, st
}

// -- New / Options ------------------------------------------------------

// -- homeTabBase / matchTab / findSlavesTab / ensureSlavesTab ------------

func TestCoreHomeTabBaseStripsMarkersAndReturnsTheBase(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	snapshot := multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{
		{PaneID: "terminal_1", TabName: "Infra [BLOCKED]", HomeName: "Infra [BLOCKED]"},
	}}

	got, err := s.homeTabBase(snapshot, "terminal_1")
	if err != nil {
		t.Fatalf("homeTabBase: %v", err)
	}
	if got != "Infra" {
		t.Errorf("homeTabBase = %q, want %q", got, "Infra")
	}
}

func TestCoreHomeTabBaseRefusesAnUnknownPane(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	snapshot := multiplexer.Snapshot{}

	_, err := s.homeTabBase(snapshot, "terminal_nope")

	if !errors.Is(err, errs.ErrScheduler) {
		t.Fatalf("homeTabBase error = %v, want a scheduler error", err)
	}
}

func TestCoreHomePane(t *testing.T) {
	const want = `home pane "terminal_nope" is not in this multiplexer session — run the scheduler from the pane it should live in`
	snapshot := multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{PaneID: "terminal_1"}}}

	pane, err := HomePane(snapshot, "terminal_1")
	if err != nil || pane.PaneID != "terminal_1" {
		t.Fatalf("HomePane = %+v, %v; want terminal_1", pane, err)
	}

	_, err = HomePane(multiplexer.Snapshot{}, "terminal_nope")
	if err == nil || err.Error() != want || !errors.Is(err, errs.ErrScheduler) {
		t.Fatalf("HomePane unknown = %v; want %q as a scheduler error", err, want)
	}

	_, err = HomePane(snapshot, "")
	if err == nil || !errors.Is(err, errs.ErrScheduler) ||
		err.Error() != `home pane "" is not in this multiplexer session — run the scheduler from the pane it should live in` {
		t.Fatalf("HomePane empty id = %v; want the same refusal", err)
	}
}

func TestCoreHomeTabBaseRefusesItsOwnSlavesTab(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	base := "Infra" + s.Config.Zellij.SlavesTabSuffix
	snapshot := multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{
		{PaneID: "terminal_1", TabName: base, HomeName: base},
	}}

	_, err := s.homeTabBase(snapshot, "terminal_1")

	if !errors.Is(err, errs.ErrScheduler) {
		t.Fatalf("homeTabBase error = %v, want a scheduler error", err)
	}
	// The base is %q-quoted (double-quoted, one escaped token) — this is
	// the message a person reads, and a bare %s would still contain the
	// base and pass a plain Contains check.
	wantQuoted := strconv.Quote(base)
	if !strings.Contains(err.Error(), wantQuoted) {
		t.Errorf("homeTabBase error = %q, want it to contain %s (%%q-quoted)", err.Error(), wantQuoted)
	}
}

func TestCoreMatchTabFindsAMarkerDecoratedTab(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	snapshot := multiplexer.Snapshot{Tabs: []multiplexer.TabInfo{
		{TabID: "3", Name: "Infra-slaves [EXHAUSTED]"},
	}}

	tab, ok := s.matchTab(snapshot, "Infra-slaves")
	if !ok {
		t.Fatal("matchTab did not find the decorated tab")
	}
	if tab.TabID != "3" {
		t.Errorf("matchTab tab id = %s, want 3", tab.TabID)
	}

	id := s.findSlavesTab(snapshot, "Infra-slaves")
	if id != "3" {
		t.Errorf("findSlavesTab = %q, want 3", id)
	}
}

func TestCoreEnsureSlavesTabReturnsAnExistingID(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	existing := multiplexer.TabID("7")
	report := &TickReport{}

	got, err := s.ensureSlavesTab(existing, "Infra-slaves", report)

	if err != nil {
		t.Fatalf("ensureSlavesTab: %v", err)
	}
	if got != "7" {
		t.Errorf("ensureSlavesTab = %s, want 7", got)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %v, want none for an already-existing tab", report.Actions)
	}
}

func TestCoreEnsureSlavesTabCreatesTheTabAndRenamesItsConsolePane(t *testing.T) {
	s, _, st := newTestScheduler(t)
	report := &TickReport{}

	tabID, err := s.ensureSlavesTab("", "Infra-slaves", report)
	if err != nil {
		t.Fatalf("ensureSlavesTab: %v", err)
	}

	snapshot, err := s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	panes := snapshot.PanesInTab(tabID)
	if len(panes) != 1 {
		t.Fatalf("PanesInTab = %v, want exactly one console pane", panes)
	}
	if panes[0].Title != ConsolePaneName {
		t.Errorf("console pane title = %q, want %q", panes[0].Title, ConsolePaneName)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "tab-created" {
		t.Errorf("report.Actions = %v, want one tab-created action", report.Actions)
	}

	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read the scheduler's own journal: %v", err)
	}
	if len(records) != 1 || records[0].Event != events.Note {
		t.Fatalf("scheduler journal = %v, want exactly one note event", records)
	}
	// The EXACT spelling, not a substring: a bare %s would still contain
	// Infra-slaves and pass a Contains check while spelling the message wrong.
	want := fmt.Sprintf(`created tab "Infra-slaves" (id %s)`, tabID)
	if got, _ := records[0].Data["message"].(string); got != want {
		t.Errorf("note message = %q, want %q", got, want)
	}
}

// -- boards / anchor ------------------------------------------------------

func TestCoreBoardsNarrowsToTheOwningDomain(t *testing.T) {
	s, _, st := newTestScheduler(t)
	if _, err := st.Record("tevel-a1", events.RunClaimed,
		map[string]any{"bead": "tevel-a1", "domain": "rust"}, events.ActorScheduler); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := st.Record("tevel-a1", events.RunSpawned,
		map[string]any{"pane_id": "terminal_1"}, events.ActorScheduler); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := st.Record("tevel-b2", events.RunClaimed,
		map[string]any{"bead": "tevel-b2", "domain": "agentic"}, events.ActorScheduler); err != nil {
		t.Fatalf("seed: %v", err)
	}

	full, owned, err := s.boards(Fleet{Selects: "rust", Owns: "rust"})
	if err != nil {
		t.Fatalf("boards: %v", err)
	}
	if len(full.Runs) != 2 {
		t.Errorf("len(full.Runs) = %d, want 2", len(full.Runs))
	}
	if len(owned.Runs) != 1 {
		t.Errorf("len(owned.Runs) = %d, want 1", len(owned.Runs))
	}
	if _, ok := owned.Runs["tevel-a1"]; !ok {
		t.Error("owned board is missing tevel-a1")
	}
}

func TestCoreAnchorWithNoContextDerivesFromTheHomePane(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	fake := fakeOf(t, s)
	fake.HomePane = "terminal_7" // NewFake's own seeded pane, tab "Agentic"

	homePaneID, base, err := s.anchor(multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{
		{PaneID: "terminal_7", TabName: "Agentic", HomeName: "Agentic"},
	}}, nil)

	if err != nil {
		t.Fatalf("anchor: %v", err)
	}
	if homePaneID == nil || *homePaneID != "terminal_7" {
		t.Errorf("anchor home pane = %v, want terminal_7", homePaneID)
	}
	if base != "Agentic" {
		t.Errorf("anchor base = %q, want Agentic", base)
	}
}

// -- markBeadClosed / clearAttempts ---------------------------------------

func TestCoreMarkBeadClosedRecordsAndClearsAttempts(t *testing.T) {
	s, _, st := newTestScheduler(t)
	if _, err := st.Record(config.SchedulerRunID, events.BeadAttemptFailed,
		map[string]any{"bead": "tevel-a1", "reason": "dead"}, events.ActorScheduler); err != nil {
		t.Fatalf("seed: %v", err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if board.AttemptsFor("tevel-a1") == 0 {
		t.Fatal("fixture is not set up: no attempts recorded for tevel-a1")
	}
	run := model.RunState{RunID: "tevel-a1", BeadID: "tevel-a1", Completed: true}
	report := &TickReport{}

	if err := s.markBeadClosed(run, board, "the pane closed its bead", report); err != nil {
		t.Fatalf("markBeadClosed: %v", err)
	}

	if len(report.Actions) != 2 {
		t.Fatalf("report.Actions = %v, want [bead-closed, attempts-cleared]", report.Actions)
	}
	if report.Actions[0] != (Action{Kind: "bead-closed", RunID: "tevel-a1", Detail: "the pane closed its bead"}) {
		t.Errorf("report.Actions[0] = %+v", report.Actions[0])
	}
	if report.Actions[1].Kind != "attempts-cleared" {
		t.Errorf("report.Actions[1].Kind = %q, want attempts-cleared", report.Actions[1].Kind)
	}

	after, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("reload board: %v", err)
	}
	if after.AttemptsFor("tevel-a1") != 0 {
		t.Errorf("AttemptsFor after clearing = %d, want 0", after.AttemptsFor("tevel-a1"))
	}
}

func TestCoreClearAttemptsIsANoOpWhenThereIsNothingToClear(t *testing.T) {
	s, _, st := newTestScheduler(t)
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	run := model.RunState{RunID: "tevel-a1", BeadID: "tevel-a1"}
	report := &TickReport{}

	if err := s.clearAttempts(board, run, report); err != nil {
		t.Fatalf("clearAttempts: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %v, want none", report.Actions)
	}
}
