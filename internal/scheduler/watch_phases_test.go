// Method-level rows for the watch phases (0, 1, 2, 4, 5, 6, 7): attribute,
// pane reconciliation and orphan adoption, blockers, briefing, pull
// requests, completion, and the stall machinery. Each method is driven
// directly against zellij/beads/github fakes and boards built by recording
// events through a real Store into t.TempDir. Nothing here drives a full
// Scheduler.Tick; the tick-level suites live in the tick_*_test.go files.
package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

// -- test helpers -----------------------------------------------------------

// watchClock is a settable clock: seed() writes journal entries with the
// time it wants recorded, then advance() moves "now" forward before the
// method under test reads s.Clock() — the same *store.Store and the same
// clock function back both, exactly like a real Scheduler's Store and
// Scheduler.Clock always agree.
type watchClock struct{ now time.Time }

func (c *watchClock) Now() time.Time          { return c.now }
func (c *watchClock) advance(d time.Duration) { c.now = c.now.Add(d) }

// newWatchScheduler builds a Scheduler over fresh fakes and a real Store in
// t.TempDir, with clock controllable through the returned *watchClock —
// distinct from core_test.go's newTestScheduler, which fixes the clock to
// real time and is unusable for the grace/quiet/settle boundary tests this
// file needs.
func newWatchScheduler(t *testing.T) (*Scheduler, *store.Store, *zellij.Fake, *beads.Fake, *github.Fake, *watchClock) {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	clock := &watchClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	st := store.New(cfg, clock.Now)
	zf := zellij.NewFake()
	bf := beads.NewFake()
	gf := github.NewFake()
	s := New(Options{Config: cfg, Mux: adaptFake(zf), Beads: bf, Github: gf, Store: st, Clock: clock.Now})
	return s, st, zf, bf, gf, clock
}

func mustRecord(t *testing.T, st *store.Store, runID, event string, data map[string]any, actor string) {
	t.Helper()
	if _, err := st.Record(runID, event, data, actor); err != nil {
		t.Fatalf("seed %s on %s: %v", event, runID, err)
	}
}

// seedSpawned claims runID (into domain, if non-empty) and spawns it into
// paneID/tabID — the minimal journal that makes a run ACTIVE with a live
// pane, matching core_test.go's own RunClaimed+RunSpawned seeding pattern.
func seedSpawned(t *testing.T, st *store.Store, runID, domain, paneID string, tabID int64) {
	t.Helper()
	claim := map[string]any{"bead": runID}
	if domain != "" {
		claim["domain"] = domain
	}
	mustRecord(t, st, runID, events.RunClaimed, claim, events.ActorScheduler)
	mustRecord(t, st, runID, events.RunSpawned, map[string]any{"pane_id": paneID, "tab_id": tabID}, events.ActorScheduler)
}

// seedWorkerStarted records worker.started, which is what makes
// RunState.WorkerStarted true and stamps LastWorkerEventTS — the fold's
// preamble does both from the event's NAME and ACTOR respectively (see
// internal/model/fold.go's apply).
func seedWorkerStarted(t *testing.T, st *store.Store, runID string) {
	t.Helper()
	mustRecord(t, st, runID, events.WorkerStarted, map[string]any{}, events.ActorWorker)
}

func loadBoard(t *testing.T, st *store.Store) model.Board {
	t.Helper()
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	return board
}

// erroringZellij overrides one zellij.Client method to fail, otherwise
// delegating to a real Fake — the only way to exercise briefStalePanes'
// WriteChars catch, since zellij.Fake's own WriteChars never errors (see
// its doc comment).
type erroringZellij struct {
	*zellij.Fake
	writeErr error
}

func (e *erroringZellij) WriteChars(paneID, text string) error {
	if e.writeErr != nil {
		return e.writeErr
	}
	return e.Fake.WriteChars(paneID, text)
}

// erroringBeads overrides Blockers/StatusOf to fail, otherwise delegating
// to a real Fake — beads.Fake's own Blockers/StatusOf never error, so this
// is the only way to exercise refreshBlockers' and refreshCompletion's
// catches.
type erroringBeads struct {
	*beads.Fake
	blockersErr error
	statusErr   error
}

func (e *erroringBeads) Blockers(id string) ([]string, error) {
	if e.blockersErr != nil {
		return nil, e.blockersErr
	}
	return e.Fake.Blockers(id)
}

func (e *erroringBeads) Show(id string) (beads.Record, error) {
	if e.blockersErr != nil {
		return beads.Record{}, e.blockersErr
	}
	return e.Fake.Show(id)
}

func (e *erroringBeads) StatusOf(id string) (string, error) {
	if e.statusErr != nil {
		return "", e.statusErr
	}
	return e.Fake.StatusOf(id)
}

// provokeStoreRecordFailure swaps runID's already-seeded journal FILE for a
// DIRECTORY, so the next Store.Record against it fails EISDIR. Root-proof
// (unlike a permission bit — CI runs `go test ./...` as UID 0): opening an
// existing directory for read/write fails regardless of privilege. The
// journal has to exist first (every caller seeds the run normally before
// calling this) so the swap replaces a real file rather than a path
// component resolution never reached.
func provokeStoreRecordFailure(t *testing.T, st *store.Store, runID string) {
	t.Helper()
	journalPath := st.JournalPath(runID)
	if err := os.Remove(journalPath); err != nil {
		t.Fatalf("remove journal for %s: %v", runID, err)
	}
	if err := os.Mkdir(journalPath, 0o755); err != nil {
		t.Fatalf("swap the journal file for a directory for %s: %v", runID, err)
	}
}

// ==== attribute (phase 0) ===================================================

func TestWatchAttributeUnscopedFleetIsANoOp(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	seedSpawned(t, st, "tevel-a1", "", zf.HomePane, 2)
	board := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.attribute(board, snapshot, tabSet(""), "", report); err != nil {
		t.Fatalf("attribute: %v", err)
	}
	if len(report.Actions) != 0 || len(report.UnattributedRuns) != 0 {
		t.Errorf("attribute mutated an un-scoped tick's report: %+v", report)
	}
}

func TestWatchAttributeClaimsAPaneInOurSlavesTab(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, err := zf.NewTab("rust-slaves", "")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	paneID := zf.AddPane(tabID, "tevel-a1 :: do the thing")
	seedSpawned(t, st, "tevel-a1", "", paneID, tabID) // claimed with NO domain: unattributed
	board := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.attribute(board, snapshot, tabSet(muxTab(tabID)), "rust", report); err != nil {
		t.Fatalf("attribute: %v", err)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "attributed" {
		t.Fatalf("report.Actions = %+v, want one attributed action", report.Actions)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.Domain != "rust" {
		t.Errorf("run.Domain = %q, want rust", run.Domain)
	}
	if len(report.UnattributedRuns) != 0 {
		t.Errorf("report.UnattributedRuns = %+v, want none", report.UnattributedRuns)
	}
}

func TestWatchAttributeReportsANoPaneRunAsAdoptOrRelease(t *testing.T) {
	s, st, _, _, _, _ := newWatchScheduler(t)
	mustRecord(t, st, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"}, events.ActorScheduler)
	// Claimed, never spawned: active (claimed lifecycle) with no pane at all.
	board := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.attribute(board, snapshot, tabSet(""), "rust", report); err != nil {
		t.Fatalf("attribute: %v", err)
	}
	if len(report.UnattributedRuns) != 1 || report.UnattributedRuns[0]["remedy"] != RemedyAdoptOrRelease {
		t.Fatalf("report.UnattributedRuns = %+v, want one adopt-or-release remedy", report.UnattributedRuns)
	}
}

// TestWatchAttributePropagatesAStoreRecordFailure pins the design decision
// this whole package rests on (A7, matching anchor.go's own convention):
// a Store.Record failure PROPAGATES as a Go error, it is never caught into
// report.Errors the way a zellij/beads failure is. Provoked with EISDIR,
// not a permission bit: CI runs `go test ./...` as UID 0
// ([[ci-runs-as-root-privilege-guarded-tests-vanish]]), and opening an
// existing DIRECTORY for read/write fails EISDIR regardless of privilege,
// where a chmod-based provocation would silently pass for root. The run's
// journal has to exist first (seeded normally) so the swap replaces a real
// file rather than a component further up the path that was never
// resolved.
func TestWatchAttributePropagatesAStoreRecordFailure(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "", paneID, tabID) // unattributed, live pane in our slaves tab
	board := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()

	provokeStoreRecordFailure(t, st, "tevel-a1")

	report := &TickReport{}
	err := s.attribute(board, snapshot, tabSet(muxTab(tabID)), "rust", report)
	if err == nil {
		t.Fatal("attribute swallowed a Store.Record failure, want it to propagate")
	}
	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %v, want none — a Store.Record failure is never caught into it", report.Errors)
	}
}

// ==== reconcilePanes / checkSilentPane (phase 1) ============================

// TestWatchReconcilePanesMarksAVanishedPaneLost also pins the exact Detail
// text, not just Kind=="lost": both the "vanished" and "moved" arms of
// reconcilePanes' switch produce Kind=="lost", so a case-order swap that
// mis-files a vanished pane under the MOVED arm — reachable because
// snapshot.Pane's zero-value PaneInfo has TabID 0, which differs from any
// real slaves tab id and so satisfies the moved arm's condition too — would
// pass a test that checked Kind alone. Detail distinguishes them: "pane %s
// is gone" (not found at all) versus "pane left the %s tab" (found, wrong
// tab).
func TestWatchReconcilePanesMarksAVanishedPaneLost(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "x")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	zf.RemovePane(paneID) // pane vanished between the snapshot and now
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{SlavesTab: "rust-slaves"}

	if err := s.reconcilePanes(full, snapshot, tabSet(muxTab(tabID)), "rust", true, report); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	wantDetail := "pane " + paneID + " is gone"
	if len(report.Actions) != 1 || report.Actions[0].Kind != "lost" || report.Actions[0].Detail != wantDetail {
		t.Fatalf("report.Actions = %+v, want one lost action with detail %q", report.Actions, wantDetail)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if !run.Lost {
		t.Error("run.Lost = false, want true after its pane vanished")
	}
}

// movePaneToElsewhere seeds a run in the rust-slaves tab and drags its pane into
// a tab that is no fleet's worker tab.
func movePaneToElsewhere(t *testing.T) (s *Scheduler, st *store.Store, slavesTab int64, paneID string) {
	t.Helper()
	s, st, zf, _, _, _ := newWatchScheduler(t)
	slavesTab, _ = zf.NewTab("rust-slaves", "")
	otherTab, _ := zf.NewTab("elsewhere", "")
	paneID = zf.AddPane(slavesTab, "x")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, slavesTab)
	// The pane's own tab id changed underneath the run — dragged elsewhere.
	pane, _ := zf.Pane(paneID)
	pane.TabID = otherTab
	pane.TabName = "elsewhere" // the pane's tab name moves with its tab
	zf.PutPane(pane)
	return s, st, slavesTab, paneID
}

// A pane dragged into a tab that is no fleet's worker tab may still host a live
// agent: reconcile keeps the run, reporting it, so revive starts no second agent.
func TestWatchReconcilePanesKeepsAPaneMovedOutOfEveryWorkerTab(t *testing.T) {
	s, st, slavesTab, paneID := movePaneToElsewhere(t)
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{SlavesTab: "rust-slaves"}

	if err := s.reconcilePanes(full, snapshot, tabSet(muxTab(slavesTab)), "rust", true, report); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none", report.Actions)
	}
	want := []string{fmt.Sprintf(nonWorkerTabKept, "tevel-a1", paneID, "elsewhere")}
	if !slices.Equal(report.Errors, want) {
		t.Errorf("report.Errors = %q, want %q", report.Errors, want)
	}
	run := loadBoard(t, st).Runs["tevel-a1"]
	if !run.Active() || run.Lost || run.PaneID == nil || *run.PaneID != paneID {
		t.Errorf("run = active %v lost %v pane %v, want kept", run.Active(), run.Lost, run.PaneID)
	}
}

// Once its worker reports exiting, a run whose pane sits outside every worker
// tab is marked lost.
func TestWatchReconcilePanesMarksAnExitedWorkerMovedOutOfEveryWorkerTabLost(t *testing.T) {
	s, st, slavesTab, _ := movePaneToElsewhere(t)
	finished := map[string]any{"exit_code": 0}
	if tok := loadBoard(t, st).Runs["tevel-a1"].SpawnToken; tok != "" {
		finished["spawn"] = tok
	}
	mustRecord(t, st, "tevel-a1", events.WorkerFinished, finished, events.ActorWorker)
	full := loadBoard(t, st)
	if !full.Runs["tevel-a1"].WorkerExited() {
		t.Fatal("fixture: worker not exited")
	}
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{SlavesTab: "rust-slaves"}

	if err := s.reconcilePanes(full, snapshot, tabSet(muxTab(slavesTab)), "rust", true, report); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "lost" || report.Actions[0].Detail != "pane left the rust-slaves tab" {
		t.Fatalf("report.Actions = %+v, want one lost 'pane left the rust-slaves tab'", report.Actions)
	}
	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %q, want none", report.Errors)
	}
	run := loadBoard(t, st).Runs["tevel-a1"]
	if !run.Lost || run.LostReason != `pane moved to tab "elsewhere"` {
		t.Errorf("run lost=%v reason=%q", run.Lost, run.LostReason)
	}
}

// A fleet with no worker tabs leaves a live worker's pane in a non-worker tab in place,
// but once that worker reports exiting the pane may be a plain shell: the run is marked
// lost, exactly as on a fleet with worker tabs, so nothing is typed into it.
func TestWatchReconcilePanesOnAFleetWithNoWorkerTabs(t *testing.T) {
	for name, exited := range map[string]bool{"live worker": false, "exited worker": true} {
		t.Run(name, func(t *testing.T) {
			s, st, _, paneID := movePaneToElsewhere(t)
			if exited {
				finished := map[string]any{"exit_code": 0}
				if tok := loadBoard(t, st).Runs["tevel-a1"].SpawnToken; tok != "" {
					finished["spawn"] = tok
				}
				mustRecord(t, st, "tevel-a1", events.WorkerFinished, finished, events.ActorWorker)
			}
			full := loadBoard(t, st)
			if full.Runs["tevel-a1"].WorkerExited() != exited {
				t.Fatalf("fixture: WorkerExited = %v, want %v", !exited, exited)
			}
			snapshot, _ := s.Mux.Snapshot()
			report := &TickReport{SlavesTab: "rust-slaves"}

			if err := s.reconcilePanes(full, snapshot, nil, "rust", true, report); err != nil {
				t.Fatalf("reconcilePanes: %v", err)
			}
			if len(report.Errors) != 0 {
				t.Errorf("report.Errors = %q, want none", report.Errors)
			}
			run := loadBoard(t, st).Runs["tevel-a1"]
			if !exited {
				if len(report.Actions) != 0 || run.Lost || run.PaneID == nil || *run.PaneID != paneID {
					t.Errorf("actions=%+v lost=%v pane=%v, want the run left in place", report.Actions, run.Lost, run.PaneID)
				}
				return
			}
			if len(report.Actions) != 1 || report.Actions[0].Kind != "lost" {
				t.Fatalf("report.Actions = %+v, want one lost", report.Actions)
			}
			if !run.Lost || run.PaneID != nil || run.LostReason != `pane moved to tab "elsewhere"` {
				t.Errorf("run lost=%v pane=%v reason=%q, want lost with no pane", run.Lost, run.PaneID, run.LostReason)
			}
		})
	}
}

func TestWatchReconcilePanesKeepsAPaneInAnotherFleetsWorkerTab(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
	}{
		{"infra-slaves", false},
		{"infra-slaves-2", false},
		{"infra-slaves-2", true},
	} {
		name := tc.name
		if tc.marked {
			name += " (marked)"
		}
		t.Run(name, func(t *testing.T) {
			s, st, zf, _, _, _ := newWatchScheduler(t)
			other := tc.name
			if tc.marked {
				known := s.markers().Known()
				if len(known) == 0 {
					t.Fatal("fixture: scheduler has no attention markers")
				}
				other = naming.DecorateTab(tc.name, []string{known[0]}, known)
				if other == tc.name {
					t.Fatalf("fixture: %q not decorated", other)
				}
			}
			slavesTab, _ := zf.NewTab("rust-slaves", "")
			otherTab, _ := zf.NewTab(other, "")
			paneID := zf.AddPane(slavesTab, "x")
			seedSpawned(t, st, "tevel-a1", "rust", paneID, slavesTab)
			pane, _ := zf.Pane(paneID)
			pane.TabID = otherTab
			pane.TabName = other
			zf.PutPane(pane)
			full := loadBoard(t, st)
			snapshot, _ := s.Mux.Snapshot()
			if got, _ := snapshot.Pane(paneID); got.TabName != other {
				t.Fatalf("fixture: pane in %q, want %q", got.TabName, other)
			}
			report := &TickReport{SlavesTab: "rust-slaves"}

			if err := s.reconcilePanes(full, snapshot, tabSet(muxTab(slavesTab)), "rust", true, report); err != nil {
				t.Fatalf("reconcilePanes: %v", err)
			}
			if len(report.Actions) != 0 {
				t.Errorf("report.Actions = %+v, want none", report.Actions)
			}
			want := []string{fmt.Sprintf(workerTabElsewhereKept, "tevel-a1", paneID, other)}
			if !slices.Equal(report.Errors, want) {
				t.Errorf("report.Errors = %q, want %q", report.Errors, want)
			}
			run := loadBoard(t, st).Runs["tevel-a1"]
			if !run.Active() || run.Lost || run.PaneID == nil || *run.PaneID != paneID {
				t.Errorf("run = active %v lost %v pane %v, want kept", run.Active(), run.Lost, run.PaneID)
			}
		})
	}
}

func TestWatchReconcilePanesMarksAnExitedWorkerInAnotherFleetsWorkerTabLost(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	slavesTab, _ := zf.NewTab("rust-slaves", "")
	otherTab, _ := zf.NewTab("infra-slaves", "")
	paneID := zf.AddPane(slavesTab, "x")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, slavesTab)
	finished := map[string]any{"exit_code": 0}
	if tok := loadBoard(t, st).Runs["tevel-a1"].SpawnToken; tok != "" {
		finished["spawn"] = tok
	}
	mustRecord(t, st, "tevel-a1", events.WorkerFinished, finished, events.ActorWorker)
	pane, _ := zf.Pane(paneID)
	pane.TabID = otherTab
	pane.TabName = "infra-slaves"
	zf.PutPane(pane)
	full := loadBoard(t, st)
	if !full.Runs["tevel-a1"].WorkerExited() {
		t.Fatal("fixture: worker not exited")
	}
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{SlavesTab: "rust-slaves"}

	if err := s.reconcilePanes(full, snapshot, tabSet(muxTab(slavesTab)), "rust", true, report); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "lost" || report.Actions[0].Detail != "pane left the rust-slaves tab" {
		t.Fatalf("report.Actions = %+v, want one lost 'pane left the rust-slaves tab'", report.Actions)
	}
	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %q, want none", report.Errors)
	}
	run := loadBoard(t, st).Runs["tevel-a1"]
	if !run.Lost || run.LostReason != `pane moved to tab "infra-slaves"` {
		t.Errorf("run lost=%v reason=%q", run.Lost, run.LostReason)
	}
}

func TestWatchReconcilePanesSkipsARunWithNoPane(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	mustRecord(t, st, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1", "domain": "rust"}, events.ActorScheduler)
	tabID, _ := zf.NewTab("rust-slaves", "")
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.reconcilePanes(full, snapshot, tabSet(muxTab(tabID)), "rust", true, report); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none (a claimed-only run has no pane to reconcile)", report.Actions)
	}
}

func TestWatchReconcilePanesWithNoSlavesTabSkipsAdoption(t *testing.T) {
	s, st, _, _, _, _ := newWatchScheduler(t)
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{}

	// slavesTabID == nil must not call adoptOrphans (which requires a real
	// tab id); this must simply return with nothing done.
	if err := s.reconcilePanes(full, snapshot, tabSet(""), "rust", true, report); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none", report.Actions)
	}
}

// TestWatchCheckSilentPaneGraceBoundary pins the < grace / >= grace edge
// with a controlled clock: one tick below the grace produces nothing, the
// instant it is reached (or past it) produces the error line. This is the
// exact condition the check exists to catch — a mutant that flipped '<' to
// '<=' would report one tick early, and this table would fail on the
// "just under" row.
func TestWatchCheckSilentPaneGraceBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		wantErr bool
	}{
		{"just under the grace", 4999 * time.Millisecond, false},
		{"exactly at the grace", 5 * time.Second, true},
		{"past the grace", 6 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _, _, clock := newWatchScheduler(t)
			s.Config.Guardrails.SilentPaneSeconds = 5
			run := model.RunState{RunID: "tevel-a1", PaneID: ptr("terminal_1"), StartedAt: events.FormatTS(clock.Now())}
			clock.advance(tc.elapsed)
			report := &TickReport{}

			s.checkSilentPane(run, report)

			if got := len(report.Errors) > 0; got != tc.wantErr {
				t.Errorf("silent after %v: report.Errors = %v, want non-empty=%v", tc.elapsed, report.Errors, tc.wantErr)
			}
		})
	}
}

// ==== adoptOrphans / adoptable / adopt (phase 1, continued) =================

func TestWatchAdoptableSkipsTheConsolePane(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	consolePane, _ := zf.Pane(zf.HomePane) // arbitrary; look up the real console pane instead
	_ = consolePane
	pane := multiplexer.PaneInfo{PaneID: "terminal_99", Title: ConsolePaneName, TabID: muxTab(tabID)}
	report := &TickReport{}

	beadID, err := s.adoptable(pane, full, snapshot, "rust", report)
	if err != nil {
		t.Fatalf("adoptable: %v", err)
	}
	if beadID != "" {
		t.Errorf("adoptable(console pane) = %q, want empty", beadID)
	}
}

// TestWatchAdoptableChecksTheFullBoardForAnAlreadyClaimedPane pins
// adoptable's "some live run already points at it" guard: a pane a live run
// already holds never looks like an orphan, so adoptable stops there rather
// than walking into the title-parsing path below the guard.
func TestWatchAdoptableChecksTheFullBoardForAnAlreadyClaimedPane(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "", paneID, tabID)
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	pane, _ := snapshot.Pane(paneID)
	report := &TickReport{}

	beadID, err := s.adoptable(pane, full, snapshot, "", report)
	if err != nil {
		t.Fatalf("adoptable: %v", err)
	}
	if beadID != "" {
		t.Errorf("adoptable(a pane a live run holds) = %q, want empty", beadID)
	}
	if len(report.ForeignPanes) != 0 {
		t.Errorf("report.ForeignPanes = %+v, want none — the one fleet owns the pointing run", report.ForeignPanes)
	}
}

func TestWatchAdoptablePropagatesAnUncompilablePattern(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	s.Config.Selection.BeadIDPattern = "(" // invalid RE2
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1 :: title")
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	pane, _ := snapshot.Pane(paneID)
	report := &TickReport{}

	_, err := s.adoptable(pane, full, snapshot, "rust", report)
	if err == nil {
		t.Fatal("adoptable with an uncompilable bead id pattern returned nil error, want one to propagate")
	}
	if !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("adoptable's error = %v, want an errs.ErrScheduler (matching naming.BeadIDFromTitle's own contract)", err)
	}
}

func TestWatchAdoptableSkipsAPaneWithNoBeadIDInTitle(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "just some prose, no bead id here")
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	pane, _ := snapshot.Pane(paneID)
	report := &TickReport{}

	beadID, err := s.adoptable(pane, full, snapshot, "rust", report)
	if err != nil {
		t.Fatalf("adoptable: %v", err)
	}
	if beadID != "" {
		t.Errorf("adoptable(no bead id) = %q, want empty", beadID)
	}
}

func TestWatchAdoptableSkipsAMoleculeStepPane(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-mol-abcd1.pkg-x.implement")
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	pane, _ := snapshot.Pane(paneID)
	report := &TickReport{}

	beadID, err := s.adoptable(pane, full, snapshot, "rust", report)
	if err != nil {
		t.Fatalf("adoptable: %v", err)
	}
	if beadID != "" {
		t.Errorf("adoptable(molecule pane) = %q, want empty", beadID)
	}
}

func TestWatchAdoptableSkipsAnIgnoredBead(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	mustRecord(t, st, config.SchedulerRunID, events.MoleculePoured,
		map[string]any{"root": "tevel-b2", "members": []string{"tevel-b2"}}, events.ActorScheduler)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-b2 :: ignored")
	full := loadBoard(t, st)
	if !containsIgnored(full.IgnoredBeads, "tevel-b2") {
		t.Fatalf("fixture is not set up: tevel-b2 is not in IgnoredBeads (%v)", full.IgnoredBeads)
	}
	snapshot, _ := s.Mux.Snapshot()
	pane, _ := snapshot.Pane(paneID)
	report := &TickReport{}

	beadID, err := s.adoptable(pane, full, snapshot, "rust", report)
	if err != nil {
		t.Fatalf("adoptable: %v", err)
	}
	if beadID != "" {
		t.Errorf("adoptable(ignored bead) = %q, want empty", beadID)
	}
}

func containsIgnored(ignored []string, id string) bool {
	for _, v := range ignored {
		if v == id {
			return true
		}
	}
	return false
}

// TestWatchAdoptOrphansAdoptsAnUnknownBeadAndJournalsBoth uses
// naming.Separator (" \u00b7 "), NOT an ad hoc "::", between the bead id
// and the task title — titleOf (report.go) cuts on that exact separator,
// and every prior adoption fixture in this file used "::" instead, which
// made titleOf return "" unconditionally and never exercised its
// derivation at all. This is the one adoption path that actually WRITES
// the title (run == nil, so adopt journals RunClaimed with it), so it is
// the row that has to get the separator right and assert the value.
func TestWatchAdoptOrphansAdoptsAnUnknownBeadAndJournalsBoth(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	// A title with no journal behind it at all.
	zf.AddPane(tabID, "tevel-a1"+naming.Separator+"recovered from a dead scheduler")
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.adoptOrphans(full, snapshot, tabSet(muxTab(tabID)), "rust", true, report); err != nil {
		t.Fatalf("adoptOrphans: %v", err)
	}
	kinds := actionKinds(report.Actions)
	if !containsIgnored(kinds, "adopted-unknown") || !containsIgnored(kinds, "adopted") {
		t.Fatalf("report.Actions = %+v, want adopted-unknown then adopted", report.Actions)
	}
	after := loadBoard(t, st)
	run, ok := after.Runs["tevel-a1"]
	if !ok {
		t.Fatal("tevel-a1 was not adopted into the board at all")
	}
	if run.Domain != "rust" {
		t.Errorf("run.Domain = %q, want rust (adopt stamps ownership for an unknown run)", run.Domain)
	}
	if run.Title != "recovered from a dead scheduler" {
		t.Errorf("run.Title = %q, want %q (titleOf's own derivation, not the raw pane title)",
			run.Title, "recovered from a dead scheduler")
	}
	// Write ORDER pins itself here: RunClaimed must land BEFORE RunAdopted.
	// Both events fold Lifecycle (Claimed sets LifecycleClaimed
	// unconditionally; RunAdopted's shared foldRunAttached sets
	// LifecycleRunning), so whichever was appended SECOND wins the final
	// value — a swap would leave the run "claimed", never "running",
	// though every other field (Domain, PaneID) still lands the same
	// either way and would not catch it.
	if run.Lifecycle != model.LifecycleRunning {
		t.Errorf("run.Lifecycle = %q, want %q — RunClaimed must be written before RunAdopted",
			run.Lifecycle, model.LifecycleRunning)
	}
}

func TestWatchAdoptOrphansAdoptsAKnownUnattributedBeadAndAttributesIt(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	mustRecord(t, st, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"}, events.ActorScheduler)
	// Claimed with no domain and no pane — journal exists, but unattributed.
	tabID, _ := zf.NewTab("rust-slaves", "")
	zf.AddPane(tabID, "tevel-a1 :: its pane came back")
	full := loadBoard(t, st)
	snapshot, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.adoptOrphans(full, snapshot, tabSet(muxTab(tabID)), "rust", true, report); err != nil {
		t.Fatalf("adoptOrphans: %v", err)
	}
	after := loadBoard(t, st)
	run, ok := after.Runs["tevel-a1"]
	if !ok {
		t.Fatal("tevel-a1 vanished from the board")
	}
	if run.Domain != "rust" {
		t.Errorf("run.Domain = %q, want rust — an adopted, previously-unattributed run must be stamped", run.Domain)
	}
	for _, action := range report.Actions {
		if action.Kind == "adopted-unknown" {
			t.Error("adoptOrphans reported adopted-unknown for a bead with an existing journal")
		}
	}
}

// TestWatchAdoptDoesNotReattributeAnAlreadyOwnedRun is the mirror of the
// test above: a run already attributed to "rust" (via RunClaimed's own
// "domain" field — no RunAttributed event needed to be Attributed()) gets
// re-adopted onto a fresh pane after being lost. adopt's own
// `!run.Attributed()` guard must stop a second RunAttributed from ever
// being journalled — dropping the guard would re-stamp it redundantly
// every time such a run is re-adopted.
func TestWatchAdoptDoesNotReattributeAnAlreadyOwnedRun(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	oldPane := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", oldPane, tabID) // already attributed via RunClaimed's own domain field
	mustRecord(t, st, "tevel-a1", events.RunLost, map[string]any{"reason": "pane no longer exists"}, events.ActorScheduler)
	full := loadBoard(t, st)
	run, ok := full.Runs["tevel-a1"]
	if !ok || !run.Attributed() {
		t.Fatalf("fixture is not set up: run=%+v, want an already-attributed run", run)
	}
	newPane := multiplexer.PaneInfo{PaneID: "terminal_new", TabID: muxTab(tabID)}
	report := &TickReport{}

	if err := s.adopt("tevel-a1", newPane, &run, "rust", report); err != nil {
		t.Fatalf("adopt: %v", err)
	}

	records, err := journal.Read(st.JournalPath("tevel-a1"))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	attributedCount := 0
	for _, rec := range records {
		if rec.Event == events.RunAttributed {
			attributedCount++
		}
	}
	if attributedCount != 0 {
		t.Errorf("journal carries %d run.attributed event(s), want 0 — the run was already attributed", attributedCount)
	}
}

func actionKinds(actions []Action) []string {
	out := make([]string, 0, len(actions))
	for _, a := range actions {
		out = append(out, a.Kind)
	}
	return out
}

// ==== refreshBlockers / realBlockers (phase 2) ==============================

func TestWatchRefreshBlockersRetractsABlockWhenTheBeadClosed(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	mustRecord(t, st, "tevel-a1", events.RunBlocked,
		map[string]any{"reason": "bd said so", "blocked_by": []string{"tevel-x"}}, events.ActorScheduler)
	mustRecord(t, st, "tevel-a1", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshBlockers(board, report); err != nil {
		t.Fatalf("refreshBlockers: %v", err)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "unblocked" {
		t.Fatalf("report.Actions = %+v, want one unblocked action", report.Actions)
	}
}

func TestWatchRefreshBlockersCatchesABeadsFailureAndContinues(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	board := loadBoard(t, st)
	s.Beads = &erroringBeads{Fake: beads.NewFake(), blockersErr: errs.Beadsf("bd is down")}
	report := &TickReport{}

	if err := s.refreshBlockers(board, report); err != nil {
		t.Fatalf("refreshBlockers: %v (a beads failure must be caught, not propagated)", err)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("report.Errors = %v, want one entry", report.Errors)
	}
}

// TestWatchRefreshBlockersLeavesABlockStandingWhenTheReadFails pins that a
// failed dependency read (a `bd show` timeout under fleet load, tevel-hktv9)
// is UNKNOWN rather than "no dependencies": a run already blocked by a named
// bead must not be unblocked on the strength of a read that never answered,
// and the error says the state was left alone.
func TestWatchRefreshBlockersLeavesABlockStandingWhenTheReadFails(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	mustRecord(t, st, "tevel-a1", events.RunBlocked,
		map[string]any{"reason": "bd said so", "blocked_by": []string{"tevel-x"}}, events.ActorScheduler)
	board := loadBoard(t, st)
	s.Beads = &erroringBeads{Fake: beads.NewFake(), blockersErr: errs.Beadsf("bd show timed out")}
	report := &TickReport{}

	if err := s.refreshBlockers(board, report); err != nil {
		t.Fatalf("refreshBlockers: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("report.Actions = %+v, want none (a failed read must not retract the block)", report.Actions)
	}
	if run := loadBoard(t, st).Runs["tevel-a1"]; !run.Blocked || !slices.Equal(run.BlockedBy, []string{"tevel-x"}) {
		t.Errorf("run blocked=%v by=%v, want still blocked by [tevel-x]", run.Blocked, run.BlockedBy)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "blocked state left unchanged this tick") {
		t.Errorf("report.Errors = %v, want one entry saying the blocked state was left unchanged", report.Errors)
	}
}

func TestWatchRefreshBlockersRecordsANewBlockAndItsRetraction(t *testing.T) {
	s, st, zf, bf, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	bf.BlockersByBead = map[string][]string{"tevel-a1": {"tevel-x"}}
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshBlockers(board, report); err != nil {
		t.Fatalf("refreshBlockers: %v", err)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "blocked" {
		t.Fatalf("report.Actions = %+v, want one blocked action", report.Actions)
	}
	rec := lastEventOfKind(t, st, "tevel-a1", events.RunBlocked)
	if reason, _ := rec.Data["reason"].(string); reason != "bd reports 1 open blocking dependency(s)" {
		t.Errorf("RUN_BLOCKED reason = %q, want the exact count sentence", reason)
	}

	// Re-asking with the SAME blockers must not re-record — no change, no
	// new action.
	report2 := &TickReport{}
	board2 := loadBoard(t, st)
	if err := s.refreshBlockers(board2, report2); err != nil {
		t.Fatalf("refreshBlockers (idempotent pass): %v", err)
	}
	if len(report2.Actions) != 0 {
		t.Fatalf("report2.Actions = %+v, want none (blockers unchanged)", report2.Actions)
	}

	// bd now reports no blockers: retract.
	bf.BlockersByBead["tevel-a1"] = nil
	report3 := &TickReport{}
	board3 := loadBoard(t, st)
	if err := s.refreshBlockers(board3, report3); err != nil {
		t.Fatalf("refreshBlockers (retract pass): %v", err)
	}
	if len(report3.Actions) != 1 || report3.Actions[0].Kind != "unblocked" {
		t.Fatalf("report3.Actions = %+v, want one unblocked action", report3.Actions)
	}
}

// TestWatchRefreshBlockersReRecordsWhenTheBlockingSetChanges pins the
// "also fires when the *set* changes" clause: bd's answer goes from
// [tevel-x] to [tevel-y] — SAME LENGTH, different content — so a mutant
// that gates re-recording on len(blockers) alone (rather than
// !slices.Equal) would see "still one blocker" and skip the re-record,
// leaving the run's journal pointing an investigator at a blocker that
// has since closed.
func TestWatchRefreshBlockersReRecordsWhenTheBlockingSetChanges(t *testing.T) {
	s, st, zf, bf, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	bf.BlockersByBead = map[string][]string{"tevel-a1": {"tevel-x"}}
	board := loadBoard(t, st)
	if err := s.refreshBlockers(board, &TickReport{}); err != nil {
		t.Fatalf("refreshBlockers (seed pass): %v", err)
	}

	bf.BlockersByBead["tevel-a1"] = []string{"tevel-y"} // same length, different bead
	board2 := loadBoard(t, st)
	report := &TickReport{}
	if err := s.refreshBlockers(board2, report); err != nil {
		t.Fatalf("refreshBlockers (changed-set pass): %v", err)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "blocked" {
		t.Fatalf("report.Actions = %+v, want one blocked action re-recording the new set", report.Actions)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if len(run.BlockedBy) != 1 || run.BlockedBy[0] != "tevel-y" {
		t.Errorf("run.BlockedBy = %v, want [tevel-y]", run.BlockedBy)
	}
}

// TestWatchRefreshBlockersLeavesAnUnnamedBlockStanding pins the deliberate
// carve-out: a block that names NO bead (an agent's `blocked --reason`
// with no `--by`, or the scheduler's own refusal when `bd` itself is what
// failed) is not a claim `bd` silence can retract — only its own `blocked
// --clear` or a human does. `bd` reporting zero open blockers must not
// unblock it, unlike a block that DID name beads and whose named beads
// have since closed.
func TestWatchRefreshBlockersLeavesAnUnnamedBlockStanding(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	mustRecord(t, st, "tevel-a1", events.RunBlocked,
		map[string]any{"reason": "needs a decision, no bead to point at"}, events.ActorScheduler)
	// bf.BlockersByBead has no entry for tevel-a1: `bd` reports zero open
	// blockers, exactly as it would for a block naming beads that have all
	// since closed.
	board := loadBoard(t, st)
	if run := board.Runs["tevel-a1"]; !run.Blocked || len(run.BlockedBy) != 0 {
		t.Fatalf("fixture is not set up: run.Blocked=%v run.BlockedBy=%v, want blocked with no named beads",
			run.Blocked, run.BlockedBy)
	}
	report := &TickReport{}

	if err := s.refreshBlockers(board, report); err != nil {
		t.Fatalf("refreshBlockers: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("report.Actions = %+v, want none — an unnamed block must stand", report.Actions)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if !run.Blocked {
		t.Error("run.Blocked = false, want true — the unnamed block was retracted, and it must not be")
	}
}

func TestWatchRealBlockersFiltersMoleculeIDs(t *testing.T) {
	s, st, _, _, _, _ := newWatchScheduler(t)
	mustRecord(t, st, config.SchedulerRunID, events.MoleculePoured,
		map[string]any{"root": "tevel-ign", "members": []string{"tevel-ign"}}, events.ActorScheduler)
	got := s.realBlockers([]string{"tevel-real", "tevel-mol-abcd1.pkg-x.implement", "tevel-ign"})

	if !slices.Equal(got, []string{"tevel-real", "tevel-ign"}) {
		t.Errorf("realBlockers = %v, want [tevel-real tevel-ign]", got)
	}
}

// ==== briefStalePanes (phase 4) ============================================

func TestWatchBriefStalePanesSendsBothNoticesWhenBothAreStale(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	s.SourceFingerprint = "src-v2"
	s.Prompts.Worker = "prompt-v2"
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.briefStalePanes(board, report); err != nil {
		t.Fatalf("briefStalePanes: %v", err)
	}
	if len(zf.Written) != 1 {
		t.Fatalf("zf.Written = %v, want one write", zf.Written)
	}
	text := zf.Written[0][1]
	// Exact-string, not substring: pins BOTH presence and ORDER — the reload
	// notice always comes first, and a swap would type the two notices to the pane in
	// the wrong order without any substring check noticing.
	wantText := config.ReloadNotice + " " + PromptNotice
	if text != wantText {
		t.Errorf("briefed text = %q, want %q (reload notice, then prompt notice)", text, wantText)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.BriefedFingerprint != "src-v2" || run.BriefedPromptFingerprint != "prompt-v2" {
		t.Errorf("run's briefed fingerprints = %q/%q, want src-v2/prompt-v2", run.BriefedFingerprint, run.BriefedPromptFingerprint)
	}
}

func TestWatchBriefStalePanesIsANoOpWhenNeitherFingerprintIsStale(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	// s.SourceFingerprint and s.Prompts.Worker both empty: "nothing to
	// compare against" per NeedsBriefing/NeedsPromptBriefing.
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.briefStalePanes(board, report); err != nil {
		t.Fatalf("briefStalePanes: %v", err)
	}
	if len(zf.Written) != 0 {
		t.Errorf("zf.Written = %v, want none", zf.Written)
	}
}

// ON sortRuns(unfinished) in briefStalePanes: MEASURED NOT TO BE
// DISCRIMINABLE FROM HERE, and the reasoning is recorded rather than
// shipping a test that would pass either way. A first attempt seeded
// "tevel-b2" before "tevel-a1" expecting raw Map order to disagree with
// sortRuns — it did not, because store.LoadBoard discovers run
// directories through journal.DiscoverRunIDs, which is itself SORTED
// (board.go's own doc comment says as much), so board.Unfinished()'s
// "insertion order" is already alphabetical regardless of seeding order.
// Deleting the sortRuns call left that same test green (confirmed by
// mutation before this comment was written), which makes the mutation
// EQUIVALENT for any board this method ever sees in practice — a Board
// built any other way than Store.LoadBoard is not a shape this package
// constructs. The one way sortRuns' OTHER clause (active runs before
// non-active ones) could differ from plain alphabetical order is a
// non-active, unfinished run interleaved with an active one — but
// RunState.Briefable() requires Active(), so a non-active entry is never
// written to a pane regardless of its position in the loop, and so
// contributes no observable difference either. Both routes to a
// discriminating fixture are closed for this specific call site.
func TestWatchBriefStalePanesCatchesAWriteFailure(t *testing.T) {
	s, st, _, _, _, _ := newWatchScheduler(t)
	s.SourceFingerprint = "src-v2"
	fake := zellij.NewFake()
	tabID, _ := fake.NewTab("rust-slaves", "")
	paneID := fake.AddPane(tabID, "tevel-a1")
	s.Mux = adaptFake(&erroringZellij{Fake: fake, writeErr: errs.Zellijf("pane vanished")})
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.briefStalePanes(board, report); err != nil {
		t.Fatalf("briefStalePanes: %v (a write failure must be caught, not propagated)", err)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("report.Errors = %v, want one entry", report.Errors)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.BriefedFingerprint != "" {
		t.Error("run was journalled as briefed despite the write failing")
	}
}

// TestWatchBriefStalePanesStampsOnlyTheStaleFingerprintSourceStale pins the
// "only the fingerprints this notice actually covered" rule with the
// MIXED case: source stale, prompt not. Its own mutant (make the
// `if sourceStale { data["fingerprint"] = ... }` unconditional) is NOT
// killed by this fixture alone — the sourceStale branch is always taken
// here, so an always-unconditional version behaves identically. It is the
// sibling test below (prompt stale, source NOT) that kills it, by making
// the sourceStale conditional's NEGATIVE case reachable. Kept as two
// separate tests, one per fingerprint, rather than folded into one,
// because each proves the OTHER'S conditional is real.
func TestWatchBriefStalePanesStampsOnlyTheStaleFingerprintSourceStale(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	s.SourceFingerprint = "src-v2"
	s.Prompts.Worker = "prompt-v1" // matches what the run is spawned with below: NOT stale

	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	mustRecord(t, st, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1", "domain": "rust"}, events.ActorScheduler)
	mustRecord(t, st, "tevel-a1", events.RunSpawned, map[string]any{
		"pane_id": paneID, "tab_id": tabID,
		"source_fingerprint": "src-v1",    // stale against s.SourceFingerprint
		"prompt_fingerprint": "prompt-v1", // matches s.Prompts.Worker: not stale
	}, events.ActorScheduler)
	seedWorkerStarted(t, st, "tevel-a1")
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.briefStalePanes(board, report); err != nil {
		t.Fatalf("briefStalePanes: %v", err)
	}
	if len(zf.Written) != 1 {
		t.Fatalf("zf.Written = %v, want one write", zf.Written)
	}
	text := zf.Written[0][1]
	if !contains(text, "supervisor you report to") {
		t.Errorf("briefed text = %q, want the source-stale notice", text)
	}
	if contains(text, "instructions this pane was started with") {
		t.Errorf("briefed text = %q, must NOT carry the prompt notice — the prompt is not stale", text)
	}

	rec := lastEventOfKind(t, st, "tevel-a1", events.RunBriefed)
	if _, ok := rec.Data["fingerprint"]; !ok {
		t.Error("RUN_BRIEFED payload is missing 'fingerprint' — the source WAS stale")
	}
	if _, ok := rec.Data["prompt_fingerprint"]; ok {
		t.Errorf("RUN_BRIEFED payload = %+v, must NOT carry 'prompt_fingerprint' — the prompt was not stale", rec.Data)
	}
}

// TestWatchBriefStalePanesStampsOnlyTheStaleFingerprintPromptStale is the
// mirror of the test above: prompt stale, source NOT. This is the row
// that kills the `if sourceStale { data["fingerprint"] = ... }`-made-
// unconditional mutant — with the source fresh, the correct code must
// NOT stamp 'fingerprint' at all, where an unconditional-stamp mutant
// always would.
func TestWatchBriefStalePanesStampsOnlyTheStaleFingerprintPromptStale(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	s.SourceFingerprint = "src-v1" // matches what the run is spawned with below: NOT stale
	s.Prompts.Worker = "prompt-v2"

	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	mustRecord(t, st, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1", "domain": "rust"}, events.ActorScheduler)
	mustRecord(t, st, "tevel-a1", events.RunSpawned, map[string]any{
		"pane_id": paneID, "tab_id": tabID,
		"source_fingerprint": "src-v1",    // matches s.SourceFingerprint: not stale
		"prompt_fingerprint": "prompt-v1", // stale against s.Prompts.Worker
	}, events.ActorScheduler)
	seedWorkerStarted(t, st, "tevel-a1")
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.briefStalePanes(board, report); err != nil {
		t.Fatalf("briefStalePanes: %v", err)
	}
	if len(zf.Written) != 1 {
		t.Fatalf("zf.Written = %v, want one write", zf.Written)
	}
	text := zf.Written[0][1]
	if !contains(text, "instructions this pane was started with") {
		t.Errorf("briefed text = %q, want the prompt-stale notice", text)
	}
	if contains(text, "supervisor you report to") {
		t.Errorf("briefed text = %q, must NOT carry the source notice — the source is not stale", text)
	}

	rec := lastEventOfKind(t, st, "tevel-a1", events.RunBriefed)
	if _, ok := rec.Data["prompt_fingerprint"]; !ok {
		t.Error("RUN_BRIEFED payload is missing 'prompt_fingerprint' — the prompt WAS stale")
	}
	if _, ok := rec.Data["fingerprint"]; ok {
		t.Errorf("RUN_BRIEFED payload = %+v, must NOT carry 'fingerprint' — the source was not stale", rec.Data)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}

// ==== refreshPullRequests (phase 5) =========================================

// TestWatchRefreshPullRequestsSkipsARunWithNoBranch scripts gf.ByBranch
// under the EMPTY key deliberately: run.Branch is "" for this fixture, so
// without that entry PullRequestForBranch("") would return nil regardless
// of whether the `if run.Branch == "" { continue }` guard exists at all —
// the guard's absence would be invisible. With a PR registered under "",
// deleting the guard would find it and record a change; scripting it this
// way is what makes the guard's own removal show up as a failure here.
func TestWatchRefreshPullRequestsSkipsARunWithNoBranch(t *testing.T) {
	s, st, zf, _, gf, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	gf.ByBranch[""] = model.NewPullRequest(1)
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshPullRequests(board, report); err != nil {
		t.Fatalf("refreshPullRequests: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none (no branch)", report.Actions)
	}
}

// TestWatchRefreshPullRequestsIgnoresAQueuedRun pins board.Active(), not
// board.Unfinished(), as refreshPullRequests' iteration source. A QUEUED
// run — journalled (so it exists on the board) but never RunClaimed —
// is Unfinished (not terminal) yet NOT Active, so a board.Active()->
// board.Unfinished() substitution would pull it in. Built with
// RunWorktreeReady alone, which sets Branch without ever touching
// Lifecycle, so the run stays at its NewRunState default (Queued).
func TestWatchRefreshPullRequestsIgnoresAQueuedRun(t *testing.T) {
	s, st, _, _, gf, _ := newWatchScheduler(t)
	mustRecord(t, st, "tevel-a1", events.RunWorktreeReady,
		map[string]any{"path": "/w", "branch": "tevel-a1"}, events.ActorScheduler)
	board := loadBoard(t, st)
	run, ok := board.Runs["tevel-a1"]
	if !ok || run.Active() || run.Finished() || run.Branch != "tevel-a1" {
		t.Fatalf("fixture is not set up: run=%+v, want Unfinished-but-not-Active with a branch", run)
	}
	gf.ByBranch["tevel-a1"] = model.NewPullRequest(7)
	report := &TickReport{}

	if err := s.refreshPullRequests(board, report); err != nil {
		t.Fatalf("refreshPullRequests: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none — a queued (not yet active) run must not be refreshed", report.Actions)
	}
}

func TestWatchRefreshPullRequestsLooksUpByBranchWhenThereIsNoKnownPR(t *testing.T) {
	s, st, zf, _, gf, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	mustRecord(t, st, "tevel-a1", events.RunWorktreeReady,
		map[string]any{"path": "/w", "branch": "tevel-a1"}, events.ActorScheduler)
	gf.ByBranch["tevel-a1"] = model.NewPullRequest(42)
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshPullRequests(board, report); err != nil {
		t.Fatalf("refreshPullRequests: %v", err)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "pr" {
		t.Fatalf("report.Actions = %+v, want one pr action", report.Actions)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.PR == nil || run.PR.Number != 42 {
		t.Fatalf("run.PR = %+v, want #42", run.PR)
	}
}

func TestWatchRefreshPullRequestsRefreshesAKnownPRAndSkipsWhenUnchanged(t *testing.T) {
	s, st, zf, _, gf, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	mustRecord(t, st, "tevel-a1", events.RunWorktreeReady,
		map[string]any{"path": "/w", "branch": "tevel-a1"}, events.ActorScheduler)
	mustRecord(t, st, "tevel-a1", events.RunPRState, prPayload(model.NewPullRequest(42)), events.ActorScheduler)
	// Refresh's fake mirrors ByBranch when it has an entry; leave it empty
	// so Refresh(pr, branch) returns pr UNCHANGED.
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshPullRequests(board, report); err != nil {
		t.Fatalf("refreshPullRequests: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("report.Actions = %+v, want none (Refresh returned the PR unchanged)", report.Actions)
	}

	// Now the CI state actually moves.
	merged := model.NewPullRequest(42)
	merged.State = model.PrMerged
	gf.ByBranch["tevel-a1"] = merged
	report2 := &TickReport{}
	board2 := loadBoard(t, st)
	if err := s.refreshPullRequests(board2, report2); err != nil {
		t.Fatalf("refreshPullRequests (change pass): %v", err)
	}
	if len(report2.Actions) != 1 {
		t.Fatalf("report2.Actions = %+v, want one pr action once the PR actually changed", report2.Actions)
	}
}

// ==== refreshCompletion (phase 6) ===========================================

// TestWatchRefreshCompletionSkipsAnAlreadyClosedBead sets bf.Statuses to
// StatusClosed deliberately: without it, `bd`'s default answer ("open") is
// unsatisfied anyway, so deleting the `if run.BeadClosed { continue }`
// guard outright would still land on "do nothing" through the unrelated
// status-not-satisfied path — the guard itself would never be exercised.
// Making bd's answer SATISFIED forces the guard to be the only thing
// stopping a second bead-closed record from being appended.
func TestWatchRefreshCompletionSkipsAnAlreadyClosedBead(t *testing.T) {
	s, st, zf, bf, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	mustRecord(t, st, "tevel-a1", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)
	bf.Statuses = map[string]string{"tevel-a1": beads.StatusClosed} // bd also says closed
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshCompletion(board, report); err != nil {
		t.Fatalf("refreshCompletion: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none — already closed must not re-record even though bd agrees", report.Actions)
	}
}

// TestWatchRefreshCompletionIgnoresAQueuedRun is completion's sibling of
// TestWatchRefreshPullRequestsIgnoresAQueuedRun: board.Active(), not
// board.Unfinished(), is the iteration source. A run journalled but never
// RunClaimed stays Queued — Unfinished but not Active — and bd answering
// "closed" for its (default, run-id-shaped) bead id must not be enough to
// mark it BeadClosed if a board.Unfinished() substitution pulled it in.
func TestWatchRefreshCompletionIgnoresAQueuedRun(t *testing.T) {
	s, st, _, bf, _, _ := newWatchScheduler(t)
	mustRecord(t, st, "tevel-a1", events.RunWorktreeReady,
		map[string]any{"path": "/w", "branch": "tevel-a1"}, events.ActorScheduler)
	board := loadBoard(t, st)
	run, ok := board.Runs["tevel-a1"]
	if !ok || run.Active() || run.Finished() {
		t.Fatalf("fixture is not set up: run=%+v, want Unfinished-but-not-Active", run)
	}
	bf.Statuses = map[string]string{"tevel-a1": beads.StatusClosed}
	report := &TickReport{}

	if err := s.refreshCompletion(board, report); err != nil {
		t.Fatalf("refreshCompletion: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("report.Actions = %+v, want none — a queued (not yet active) run must not be marked complete", report.Actions)
	}
}

func TestWatchRefreshCompletionCatchesAStatusFailure(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	s.Beads = &erroringBeads{Fake: beads.NewFake(), statusErr: errs.Beadsf("bd timed out")}
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshCompletion(board, report); err != nil {
		t.Fatalf("refreshCompletion: %v (a status failure must be caught)", err)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("report.Errors = %v, want one entry", report.Errors)
	}
}

func TestWatchRefreshCompletionMarksAClosedBead(t *testing.T) {
	s, st, zf, bf, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	bf.Statuses = map[string]string{"tevel-a1": beads.StatusClosed}
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshCompletion(board, report); err != nil {
		t.Fatalf("refreshCompletion: %v", err)
	}
	kinds := actionKinds(report.Actions)
	if !containsIgnored(kinds, "bead-closed") {
		t.Fatalf("report.Actions = %+v, want a bead-closed action", report.Actions)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if !run.BeadClosed {
		t.Error("run.BeadClosed = false, want true")
	}
}

// TestWatchRefreshCompletionLeavesAnOpenBeadAlone proves the branch
// between "closed already" and "closed just now": `bd` answered, but the
// status it reported (open) is not in beads.SatisfiedStatuses, so nothing
// happens — no markBeadClosed call, no action, BeadClosed stays false. A
// mutant that dropped the SatisfiedStatuses guard (treating any non-error
// answer as completion) passes every other row in this file, which all
// use a status that IS satisfied or a bead already closed.
func TestWatchRefreshCompletionLeavesAnOpenBeadAlone(t *testing.T) {
	s, st, zf, bf, _, _ := newWatchScheduler(t)
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	bf.Statuses = map[string]string{"tevel-a1": beads.StatusInProgress}
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.refreshCompletion(board, report); err != nil {
		t.Fatalf("refreshCompletion: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("report.Actions = %+v, want none — the bead is not satisfied yet", report.Actions)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.BeadClosed {
		t.Error("run.BeadClosed = true, want false — bd reported the bead still in_progress")
	}
}

// ==== checkStalledPanes / retractEveryStall / confirmStalls / dump /
//      clearStall / quietFor (phase 7) =======================================

// ON sortRuns(active) in checkStalledPanes and retractEveryStall: the same
// equivalence recorded above briefStalePanes' own sortRuns call applies
// here, more directly — board.Active() is already filtered to active-only
// runs, so runSort's active-vs-not tiebreak can never differ between two
// entries here, and Store.LoadBoard's alphabetical discovery order (see
// that comment) leaves nothing left for the plain run-id tiebreak to
// reorder either. Not tested here for the same reason: no fixture
// reachable through Store.LoadBoard can make its removal observable.

// TestWatchCheckStalledPanesOffRetractsAndDumpsNothing seeds
// seedWorkerStarted deliberately: WITHOUT it, StallSupersededBy's own
// "no worker has reported starting in it" clause would clear this run via
// the ORDINARY candidate loop even if the entire off-branch
// (checkStalledPanes' `if !stall.Enabled || stall.GraceSeconds <= 0`) were
// deleted outright — same Kind ("unstalled"), same zero dumps, and the two
// paths only disagree in DETAIL TEXT, which is what this test now asserts
// exactly rather than merely presence-of-an-action. With the worker
// started, the off-branch is the ONLY thing that can produce
// "stall detection is turned off" for this fixture.
func TestWatchCheckStalledPanesOffRetractsAndDumpsNothing(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	s.Config.Stall.Enabled = false
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	mustRecord(t, st, "tevel-a1", events.RunStalled,
		map[string]any{"reason": "was stalled", "pane_id": paneID, "quiet_seconds": 999, "digest": "abc"},
		events.ActorScheduler)
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.checkStalledPanes(board, multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	if len(zf.Dumped) != 0 {
		t.Errorf("zf.Dumped = %v, want none — turning the check off must not read a single screen", zf.Dumped)
	}
	wantDetail := "stall detection is turned off"
	if len(report.Actions) != 1 || report.Actions[0].Kind != "unstalled" || report.Actions[0].Detail != wantDetail {
		t.Fatalf("report.Actions = %+v, want one unstalled action with detail %q", report.Actions, wantDetail)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.Stalled {
		t.Error("run.Stalled = true, want false after retraction")
	}

	// A SECOND tick with the check still off must retract EXACTLY ONCE —
	// clearStall is a no-op on an already-unstalled run, so no second
	// RUN_UNSTALLED line and no second action.
	report2 := &TickReport{}
	board2 := loadBoard(t, st)
	if err := s.checkStalledPanes(board2, multiplexer.Snapshot{}, nil, report2); err != nil {
		t.Fatalf("checkStalledPanes (second pass): %v", err)
	}
	if len(report2.Actions) != 0 {
		t.Fatalf("report2.Actions = %+v, want none (already unstalled)", report2.Actions)
	}
}

// TestWatchCheckStalledPanesSupersededClausesSkipTheDump proves two
// representative StallSupersededBy clauses (its own exhaustive branch
// coverage lives in summaries_test.go, core arm) are actually CONSULTED
// here: a superseded run is never dumped, and — when it actually carried a
// stall — is cleared.
//
// StallSupersededBy reads RunState fields only; it takes no zellij
// snapshot. So "its pane is gone" has to be true in the JOURNAL (a
// recorded run.lost), not merely in the fake's live pane list, or the run
// is not superseded at all and becomes a real candidate — which is exactly
// the mistake an earlier draft of this test made, and exactly what caught
// it: a bare Panes.Pop with no run.lost left the run a real candidate and
// it got dumped.
func TestWatchCheckStalledPanesSupersededClausesSkipTheDump(t *testing.T) {
	s, st, zf, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 1

	tabID, _ := zf.NewTab("rust-slaves", "")

	// "its pane is gone": run.lost clears Stalled itself (foldRunLost), so
	// there is nothing left for clearStall to retract here — the only
	// claim this row can make is "never dumped".
	panePane := zf.AddPane(tabID, "tevel-pane-gone")
	seedSpawned(t, st, "tevel-pane-gone", "rust", panePane, tabID)
	seedWorkerStarted(t, st, "tevel-pane-gone")
	mustRecord(t, st, "tevel-pane-gone", events.RunLost,
		map[string]any{"reason": "pane no longer exists"}, events.ActorScheduler)

	// "its bead is closed": stalled BEFORE the bead closed, so — unlike
	// run.lost — nothing but checkStalledPanes' own retraction clears
	// Stalled here, and clearStall has real work to do.
	beadPane := zf.AddPane(tabID, "tevel-bead-closed")
	seedSpawned(t, st, "tevel-bead-closed", "rust", beadPane, tabID)
	seedWorkerStarted(t, st, "tevel-bead-closed")
	mustRecord(t, st, "tevel-bead-closed", events.RunStalled,
		map[string]any{"reason": "was stalled before it closed", "pane_id": beadPane, "quiet_seconds": 999, "digest": "a"},
		events.ActorScheduler)
	mustRecord(t, st, "tevel-bead-closed", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)

	clock.advance(time.Hour)
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.checkStalledPanes(board, multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	if len(zf.Dumped) != 0 {
		t.Fatalf("zf.Dumped = %v, want none — both candidates are superseded", zf.Dumped)
	}
	if len(report.Actions) != 1 || report.Actions[0].RunID != "tevel-bead-closed" || report.Actions[0].Kind != "unstalled" {
		t.Fatalf("report.Actions = %+v, want exactly one unstalled action for tevel-bead-closed", report.Actions)
	}
}

// TestWatchCheckStalledPanesGraceBoundaryIsInclusive pins `<` (not `<=`)
// at stalls.go's `if *quiet < stall.GraceSeconds` with the clock advanced
// to EXACTLY the grace, not past it — the acceptance row this closes.
// Just-under must clear (no dump at all); exactly-at must become a
// candidate and get dumped. A `<=` mutant would swap the exactly-at row's
// outcome, clearing it instead.
func TestWatchCheckStalledPanesGraceBoundaryIsInclusive(t *testing.T) {
	for _, tc := range []struct {
		name       string
		elapsed    time.Duration
		wantDumped bool
	}{
		{"just under the grace", 9999 * time.Millisecond, false},
		{"exactly at the grace", 10 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, zf, _, _, clock := newWatchScheduler(t)
			s.Config.Stall.GraceSeconds = 10
			s.Config.Stall.SettleSeconds = 1
			s.Sleep = func(float64) {}
			tabID, _ := zf.NewTab("rust-slaves", "")
			paneID := zf.AddPane(tabID, "tevel-a1")
			seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
			seedWorkerStarted(t, st, "tevel-a1")
			clock.advance(tc.elapsed)
			board := loadBoard(t, st)
			report := &TickReport{}

			if err := s.checkStalledPanes(board, multiplexer.Snapshot{}, nil, report); err != nil {
				t.Fatalf("checkStalledPanes: %v", err)
			}
			if got := len(zf.Dumped) > 0; got != tc.wantDumped {
				t.Errorf("elapsed %v: dumped=%v (zf.Dumped=%v), want dumped=%v",
					tc.elapsed, got, zf.Dumped, tc.wantDumped)
			}
		})
	}
}

// TestWatchCheckStalledPanesConfirmsAStallAndPinsThePayload confirms a
// stall past grace end to end and pins every RUN_STALLED payload VALUE,
// not just key presence — it does NOT pin the grace boundary itself
// (quiet is 10.9s, past the 10s grace, deliberately not exactly AT it):
// see TestWatchCheckStalledPanesGraceBoundaryIsInclusive for that, which
// needs an exact-grace elapsed and therefore cannot also carry a
// non-round quiet value for the truncation check below. Splitting the two
// concerns is deliberate — an earlier version of this file conflated them
// in one test's doc comment, claiming boundary coverage a 10.9s fixture
// never exercised.
//
// The pane is scripted with a SINGLE known literal (not left FROZEN, which
// is an auto-generated "<pane>: frozen" string this test does not control)
// so the expected digest is computed directly from that literal — never by
// calling DumpScreen again after the fact. A post-hoc re-read happened to
// work against a frozen pane only because every call, at any position,
// returns the identical text; it proves nothing once the fixture is
// scripted, and it is not what an independent check should rest on.
//
// NOTE ON WHAT THIS CANNOT PROVE: confirmStalls only reaches the digest
// line after `first != *second` has already failed to hold (stalls.go),
// i.e. first == *second is a PRECONDITION of the line this test is
// checking. So "hash the first sample" and "hash the second sample"
// (stalls.go's actual `*second`) are byte-identical at this call site by
// construction — substituting one for the other is a provable EQUIVALENT
// MUTANT, not a live defect, and no fixture (however the queue is
// scripted) can tell them apart while that guard stands. This test
// therefore pins the digest against the KNOWN scripted value rather than
// attempting the impossible: proving which of two always-equal variables
// was read.
//
// The rest of the payload:
//   - quiet is advanced to 10.9s (not a round number), so roundHalfEven's 11
//     is distinguishable from int64(10.9)'s truncating 10 — a truncation
//     mutant would journal "10s", not "11s".
//   - pane_id is compared against the real pane id, so a mutant that
//     journals "" survives no longer.
//   - Sleep is stubbed to ALSO advance the clock by 500s. Since
//     confirmStalls' `reason` is built from c.quiet — captured in
//     checkStalledPanes' candidate loop BEFORE the sleep — the recorded
//     quiet_seconds must still read 11, not ~511; a mutant that measured
//     quiet AFTER the sleep instead would journal a wildly larger number.
func TestWatchCheckStalledPanesConfirmsAStallAndPinsThePayload(t *testing.T) {
	s, st, zf, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 10
	s.Config.Stall.SettleSeconds = 3
	var slept []float64
	s.Sleep = func(seconds float64) {
		slept = append(slept, seconds)
		clock.advance(500 * time.Second) // must NOT move the recorded quiet_seconds
	}
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	const screenText = "agent pane, holding steady at a prompt"
	zf.Screens[paneID] = []string{screenText} // single entry: every dump returns this exact text
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	clock.advance(10*time.Second + 900*time.Millisecond) // quiet == 10.9s: past grace, not a round number
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.checkStalledPanes(board, multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	if !slicesEqualFloat(slept, []float64{3}) {
		t.Fatalf("Sleep calls = %v, want exactly one call with settle=3", slept)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "stalled" {
		t.Fatalf("report.Actions = %+v, want one stalled action", report.Actions)
	}

	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if !run.Stalled {
		t.Fatal("run.Stalled = false, want true")
	}
	if run.StalledReason == "" {
		t.Error("run.StalledReason is empty")
	}

	// Read the RUN_STALLED payload straight off the journal to pin the
	// digest's length and its derivation from the KNOWN screen text —
	// computed directly, not via a further live DumpScreen call — and
	// every other field's VALUE, not merely its presence.
	rec := lastEventOfKind(t, st, "tevel-a1", events.RunStalled)
	digest, _ := rec.Data["digest"].(string)
	if len(digest) != StallDigestChars {
		t.Fatalf("digest %q has length %d, want %d", digest, len(digest), StallDigestChars)
	}
	want := sha256Hex12(screenText)
	if digest != want {
		t.Errorf("digest = %q, want %q (sha256 of %q, first %d hex chars)", digest, want, screenText, StallDigestChars)
	}
	wantReason := "nothing journalled for 11s and the screen did not change over 3s"
	if reason, _ := rec.Data["reason"].(string); reason != wantReason {
		t.Errorf("RUN_STALLED reason = %q, want %q (roundHalfEven(10.9)=11, not int()'s truncating 10, "+
			"and measured before the 500s Sleep advance, not after)", reason, wantReason)
	}
	if paneIDInPayload, _ := rec.Data["pane_id"].(string); paneIDInPayload != paneID {
		t.Errorf("RUN_STALLED pane_id = %q, want %q", paneIDInPayload, paneID)
	}
	if _, ok := rec.Data["quiet_seconds"]; !ok {
		t.Error("RUN_STALLED payload is missing 'quiet_seconds'")
	}
}

func TestWatchConfirmStallsRepaintingScreenClearsRatherThanConfirms(t *testing.T) {
	s, st, zf, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 10
	s.Config.Stall.SettleSeconds = 3
	s.Sleep = func(float64) {}
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	zf.Screens[paneID] = []string{"frame one", "frame two"} // repaints between the two dumps
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	clock.advance(20 * time.Second)
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.checkStalledPanes(board, multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("report.Actions = %+v, want none — a repainting screen must not be confirmed stalled", report.Actions)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.Stalled {
		t.Error("run.Stalled = true, want false — the screen repainted")
	}
}

func TestWatchConfirmStallsUnreadableSecondDumpNeitherClearsNorConfirms(t *testing.T) {
	s, st, _, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 10
	s.Config.Stall.SettleSeconds = 1
	var slept []float64
	s.Sleep = func(seconds float64) { slept = append(slept, seconds) }
	fake := zellij.NewFake()
	tabID, _ := fake.NewTab("rust-slaves", "")
	paneID := fake.AddPane(tabID, "tevel-a1")
	s.Mux = adaptFake(fake)
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	clock.advance(20 * time.Second)
	board := loadBoard(t, st)
	report := &TickReport{}

	// The FIRST dump (before the sleep) FAILS: script the fake so the pane
	// is unreadable from the start, so "before" never gets an entry for
	// it — exercising the "first dump fails" path (excluded from
	// candidates entirely, never sampled a second time, no clear and no
	// stall). readable=false is therefore its own outcome, distinct from
	// "busy" (differing samples). With every candidate's first dump
	// failing, `before` ends up EMPTY, and confirmStalls' own
	// `if len(before) == 0 { return nil }` must skip the settle Sleep
	// entirely — nothing is left to sample a second time regardless.
	fake.DumpErrors[paneID] = struct{}{}

	if err := s.checkStalledPanes(board, multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	if len(slept) != 0 {
		t.Errorf("Sleep calls = %v, want none — every candidate's first sample already failed", slept)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("report.Actions = %+v, want none — an unreadable pane confirms nothing", report.Actions)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("report.Errors = %v, want one dump-failure entry", report.Errors)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.Stalled {
		t.Error("run.Stalled = true, want false — readable=false must not be read as busy")
	}
}

// secondDumpFailsZellij lets the FIRST DumpScreen for one pane succeed and
// every call after that fail — the fixture the sibling
// "first sample unreadable" test above cannot express (it breaks the
// pane from the start, so the candidate is excluded before a second
// sample is ever attempted). zellij.Fake's own DumpErrors is a static
// set with no notion of "fails starting on the Nth call", so this is a
// custom double, not a Fake enhancement.
type secondDumpFailsZellij struct {
	*zellij.Fake
	paneID string
	calls  int
}

func (z *secondDumpFailsZellij) DumpScreen(paneID string) (string, error) {
	if paneID == z.paneID {
		z.calls++
		if z.calls >= 2 {
			return "", errs.Zellijf("pane vanished after the first sample")
		}
	}
	return z.Fake.DumpScreen(paneID)
}

// TestWatchConfirmStallsSecondDumpUnreadableNeitherClearsNorConfirms
// exercises confirmStalls' `if second == nil { continue }` guard, which
// the FIRST-sample-unreadable test above cannot reach at all (that
// candidate never even enters the "before" map). A mutant that removed
// this guard would nil-dereference `*second` on the very next line.
func TestWatchConfirmStallsSecondDumpUnreadableNeitherClearsNorConfirms(t *testing.T) {
	s, st, _, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 10
	s.Config.Stall.SettleSeconds = 1
	s.Sleep = func(float64) {}
	fake := zellij.NewFake()
	tabID, _ := fake.NewTab("rust-slaves", "")
	paneID := fake.AddPane(tabID, "tevel-a1")
	stub := &secondDumpFailsZellij{Fake: fake, paneID: paneID}
	s.Mux = adaptFake(stub)
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	clock.advance(20 * time.Second)
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.checkStalledPanes(board, multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	if stub.calls < 2 {
		t.Fatalf("fixture is not set up: %d dump call(s), want the first to succeed and the second to fail", stub.calls)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("report.Actions = %+v, want none — an unreadable SECOND sample confirms nothing", report.Actions)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("report.Errors = %v, want one dump-failure entry", report.Errors)
	}
	after := loadBoard(t, st)
	run := after.Runs["tevel-a1"]
	if run.Stalled {
		t.Error("run.Stalled = true, want false")
	}
}

func TestWatchConfirmStallsAlreadyStalledAndStillFrozenRecordsNothingNew(t *testing.T) {
	s, st, zf, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 10
	s.Config.Stall.SettleSeconds = 1
	s.Sleep = func(float64) {}
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	mustRecord(t, st, "tevel-a1", events.RunStalled,
		map[string]any{"reason": "already stalled", "pane_id": paneID, "quiet_seconds": 999, "digest": "abc"},
		events.ActorScheduler)
	clock.advance(20 * time.Second)
	board := loadBoard(t, st)
	report := &TickReport{}

	if err := s.checkStalledPanes(board, multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("report.Actions = %+v, want none — nothing changed", report.Actions)
	}
}

func TestWatchQuietForTakesTheLatestOfThreeStamps(t *testing.T) {
	s, _, _, _, _, clock := newWatchScheduler(t)
	started := clock.Now().Add(-time.Hour)
	lastWorker := clock.Now().Add(-time.Minute) // the latest
	attached := clock.Now().Add(-30 * time.Minute)
	run := model.RunState{
		StartedAt:         events.FormatTS(started),
		LastWorkerEventTS: events.FormatTS(lastWorker),
		PaneAttachedAt:    events.FormatTS(attached),
	}

	got := s.quietFor(run)
	if got == nil {
		t.Fatal("quietFor = nil, want a value")
	}
	want := totalSeconds(clock.Now(), lastWorker)
	if diff := *got - want; diff > 0.001 || diff < -0.001 {
		t.Errorf("quietFor = %v, want %v (measured from the LATEST of the three stamps)", *got, want)
	}
}

func TestWatchQuietForIsNilWhenNoStampParses(t *testing.T) {
	s, _, _, _, _, _ := newWatchScheduler(t)
	run := model.RunState{StartedAt: "not a timestamp"}

	if got := s.quietFor(run); got != nil {
		t.Errorf("quietFor = %v, want nil", *got)
	}
}

// -- small local test helpers -------------------------------------------

func slicesEqualFloat(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func lastEventOfKind(t *testing.T, st *store.Store, runID, kind string) events.Event {
	t.Helper()
	records, err := journal.Read(st.JournalPath(runID))
	if err != nil {
		t.Fatalf("read journal for %s: %v", runID, err)
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event == kind {
			return records[i]
		}
	}
	t.Fatalf("no %s event found for %s", kind, runID)
	return events.Event{}
}

func sha256Hex12(screen string) string {
	digest := sha256.Sum256([]byte(screen))
	return hex.EncodeToString(digest[:])[:StallDigestChars]
}
