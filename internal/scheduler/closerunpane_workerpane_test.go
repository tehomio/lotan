package scheduler

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/zellij"
)

// closeRunPane acts only on a worker pane: these rows pin that for the direct
// call and for every release path that goes through it.

type killRecorder struct{ pids []int }

func (k *killRecorder) kill(pid int, _ syscall.Signal) error {
	k.pids = append(k.pids, pid)
	return nil
}

// lifecycleAttachForeignPane puts a pane in the session OUTSIDE every worker
// tab, so IsWorkerPane rejects it.
func lifecycleAttachForeignPane(t *testing.T, s *Scheduler, paneID string) {
	t.Helper()
	fakeOf(t, s).PutPane(zellij.PaneInfo{PaneID: paneID, Title: "elsewhere", IsSelectable: true,
		TabID: 902, TabName: "Elsewhere"})
}

// lifecycleAttachOtherFleetWorkerPane puts a worker candidate in a valid worker
// tab of ANOTHER fleet: IsWorkerPane accepts it, isOwnWorkerPane must not.
func lifecycleAttachOtherFleetWorkerPane(t *testing.T, s *Scheduler, paneID string) {
	t.Helper()
	fakeOf(t, s).PutPane(zellij.PaneInfo{PaneID: paneID, Title: "other fleet", IsSelectable: true,
		TabID: 903, TabName: "Rust" + s.Config.Zellij.SlavesTabSuffix})
}

// paneTabs is the worker-tab set holding paneID right now: call it BEFORE a test
// moves the pane, so it stands for this fleet's worker tab.
func paneTabs(w *world, paneID string) []multiplexer.TabInfo {
	p, _ := w.Zellij.Pane(paneID)
	return tabSet(muxTab(p.TabID))
}

// lifecycleAttachNonCandidatePane puts a non-candidate (unselectable) pane IN
// the worker tab.
func lifecycleAttachNonCandidatePane(t *testing.T, s *Scheduler, paneID string) {
	t.Helper()
	tabName := "Agentic" + s.Config.Zellij.SlavesTabSuffix
	fakeOf(t, s).PutPane(zellij.PaneInfo{PaneID: paneID, Title: "bar", IsSelectable: false,
		TabID: lcWorkerTabID, TabName: tabName})
}

func TestCloseRunPaneLeavesANonWorkerPaneAlone(t *testing.T) {
	cases := map[string]func(*testing.T, *Scheduler, string){
		"outside the worker tabs":     lifecycleAttachForeignPane,
		"non-candidate in worker tab": lifecycleAttachNonCandidatePane,
		"another fleet's worker tab":  lifecycleAttachOtherFleetWorkerPane,
	}
	for name, attach := range cases {
		t.Run(name, func(t *testing.T) {
			s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
			attach(t, s, lcPaneID)
			k := &killRecorder{}
			s.OpenProcess = terminate.KillOpener(k.kill)
			snap, err := s.Mux.Snapshot()
			if err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			pid := int64(4242)
			pane := lcPaneID
			run := model.RunState{RunID: lcRunID, PaneID: &pane, WorkerPID: &pid}
			report := &TickReport{}

			if s.closeRunPane(run, snap, lcWorkerTabs(), nil, report) {
				t.Error("closeRunPane = true for a non-worker pane")
			}
			if len(k.pids) != 0 {
				t.Errorf("Kill called with %v, want none", k.pids)
			}
			if lifecyclePaneGone(t, s, lcPaneID) {
				t.Error("the non-worker pane was closed")
			}
			if len(report.Actions) != 1 || report.Actions[0].Kind != "pane-kept" ||
				!strings.Contains(report.Actions[0].Detail, lcPaneID) {
				t.Errorf("actions = %+v, want one pane-kept naming %s", report.Actions, lcPaneID)
			}
			if len(report.Errors) != 0 {
				t.Errorf("errors = %q, want none", report.Errors)
			}
		})
	}
}

// A worker candidate in our own tab is still refused when the fleet has no
// worker tabs: no fallback to the name-only check.
func TestCloseRunPaneRefusesEveryPaneWithoutFleetWorkerTabs(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	k := &killRecorder{}
	s.OpenProcess = terminate.KillOpener(k.kill)
	pid := int64(4242)
	pane := lcPaneID
	run := model.RunState{RunID: lcRunID, PaneID: &pane, WorkerPID: &pid}
	report := &TickReport{}

	if s.closeRunPane(run, snap, nil, nil, report) {
		t.Error("closeRunPane = true with no fleet worker tabs")
	}
	if len(k.pids) != 0 || lifecyclePaneGone(t, s, lcPaneID) {
		t.Errorf("kills=%v paneGone=%v, want the pane untouched", k.pids, lifecyclePaneGone(t, s, lcPaneID))
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "pane-kept" ||
		!strings.Contains(report.Actions[0].Detail, lcPaneID) {
		t.Errorf("actions = %+v, want one pane-kept naming %s", report.Actions, lcPaneID)
	}
}

func TestCloseRunPaneStillReleasesAWorkerPane(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	var sigs []syscall.Signal
	s.OpenProcess = terminate.KillOpener(func(_ int, sig syscall.Signal) error { sigs = append(sigs, sig); return nil })
	pid := int64(4242)
	pane := lcPaneID
	run := model.RunState{RunID: lcRunID, PaneID: &pane, WorkerPID: &pid}
	report := &TickReport{}

	if !s.closeRunPane(run, snap, lcWorkerTabs(), nil, report) {
		t.Error("closeRunPane = false for a worker pane with a delivered SIGTERM")
	}
	if len(sigs) != 1 || sigs[0] != syscall.SIGTERM {
		t.Errorf("signals = %v, want one SIGTERM", sigs)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "pane-released" {
		t.Errorf("actions = %+v, want one pane-released", report.Actions)
	}
}

func TestCloseRunPaneHomePaneStaysSilentEvenOutsideAWorkerTab(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	lifecycleAttachForeignPane(t, s, "terminal_home")
	k := &killRecorder{}
	s.OpenProcess = terminate.KillOpener(k.kill)
	snap, _ := s.Mux.Snapshot()
	home := "terminal_home"
	pid := int64(4242)
	run := model.RunState{RunID: lcRunID, PaneID: &home, WorkerPID: &pid}
	report := &TickReport{}

	s.closeRunPane(run, snap, lcWorkerTabs(), &home, report)

	if len(k.pids) != 0 || len(report.Actions) != 0 || len(report.Errors) != 0 {
		t.Errorf("kills=%v actions=%+v errors=%q, want the protected pane untouched and unreported",
			k.pids, report.Actions, report.Errors)
	}
}

// reapFixture seeds a reapable run (bead closed) with a started worker pid.
func reapFixture(t *testing.T, attach func(*testing.T, *Scheduler, string)) (*Scheduler, *store.Store, *killRecorder) {
	t.Helper()
	s, _, st, _ := newLifecycleScheduler(t, beads.NewFake())
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	attach(t, s, lcPaneID)
	if _, err := st.Record(lcRunID, events.WorkerStarted, map[string]any{"pid": 4242}, events.ActorWorker); err != nil {
		t.Fatalf("seed worker start: %v", err)
	}
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatalf("seed bead-closed: %v", err)
	}
	k := &killRecorder{}
	s.OpenProcess = terminate.KillOpener(k.kill)
	return s, st, k
}

func attachWorker(t *testing.T, s *Scheduler, paneID string) {
	lifecycleAttachPane(t, s, paneID, "worker")
}

func TestReapLeavesANonWorkerPaneOpenAndStillArchives(t *testing.T) {
	for name, attach := range map[string]func(*testing.T, *Scheduler, string){
		"outside the worker tabs":    lifecycleAttachForeignPane,
		"another fleet's worker tab": lifecycleAttachOtherFleetWorkerPane,
	} {
		t.Run(name, func(t *testing.T) { reapLeavesPaneOpenAndArchives(t, attach) })
	}
}

func reapLeavesPaneOpenAndArchives(t *testing.T, attach func(*testing.T, *Scheduler, string)) {
	t.Helper()
	s, st, k := reapFixture(t, attach)
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	snap, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	if len(k.pids) != 0 || lifecyclePaneGone(t, s, lcPaneID) {
		t.Errorf("kills=%v paneGone=%v, want the non-worker pane left open", k.pids, lifecyclePaneGone(t, s, lcPaneID))
	}
	kinds := map[string]bool{}
	for _, a := range report.Actions {
		kinds[a.Kind] = true
	}
	if !kinds["pane-kept"] || !kinds["archived"] {
		t.Errorf("actions = %+v, want pane-kept and archived", report.Actions)
	}
	if lifecycleRunDirExists(t, s.Config, lcRunID) {
		t.Error("the run was not archived")
	}
	reaped := false
	entries, err := os.ReadDir(s.Config.ArchiveDir())
	if err != nil {
		t.Fatalf("read archive dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), lcRunID+"-") {
			recs, err := journal.Read(filepath.Join(s.Config.ArchiveDir(), e.Name(), journal.JournalFilename))
			if err != nil {
				t.Fatalf("read archived journal: %v", err)
			}
			reaped = hasEvent(recs, events.RunReaped)
		}
	}
	if !reaped {
		t.Error("run.reaped was not journalled")
	}
}

func TestReapStillReleasesAWorkerPane(t *testing.T) {
	s, st, k := reapFixture(t, attachWorker)
	board, _ := st.LoadBoard()
	snap, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(k.pids) != 1 {
		t.Errorf("kills = %v, want one SIGTERM to the worker pane's wrapper", k.pids)
	}
}

func TestReleaseDeadWorkerPaneRule(t *testing.T) {
	for name, tc := range map[string]struct {
		attach    func(*testing.T, *Scheduler, string)
		wantKills int
	}{
		"non-worker pane left open":  {lifecycleAttachForeignPane, 0},
		"another fleet's worker tab": {lifecycleAttachOtherFleetWorkerPane, 0},
		"worker pane released":       {attachWorker, 1},
	} {
		t.Run(name, func(t *testing.T) {
			code := int64(1)
			s, _, st, _ := lifecycleDeadWorkerFixture(t, beads.NewFake(), &code, "")
			if _, err := st.Record(lcRunID, events.WorkerStarted, map[string]any{"pid": 4242}, events.ActorWorker); err != nil {
				t.Fatalf("seed worker start: %v", err)
			}
			tc.attach(t, s, lcPaneID)
			k := &killRecorder{}
			s.OpenProcess = terminate.KillOpener(k.kill)
			board, _ := st.LoadBoard()
			run := board.Runs[lcRunID]
			if run.WorkerPID == nil {
				t.Fatal("fixture: run has no WorkerPID")
			}
			snap, _ := s.Mux.Snapshot()
			report := &TickReport{}

			if err := s.releaseDeadWorker(run, board, snap, lcWorkerTabs(), nil, report); err != nil {
				t.Fatalf("releaseDeadWorker: %v", err)
			}
			if len(k.pids) != tc.wantKills {
				t.Errorf("kills = %v, want %d", k.pids, tc.wantKills)
			}
			if tc.wantKills == 0 && lifecyclePaneGone(t, s, lcPaneID) {
				t.Error("non-worker pane was closed")
			}
			released := false
			for _, a := range report.Actions {
				if a.Kind == "released-dead-worker" {
					released = true
				}
			}
			if kept := countKind(*report, "pane-kept"); (tc.wantKills == 0) != (kept == 1) {
				t.Errorf("pane-kept actions = %d with %d kills: %+v", kept, tc.wantKills, report.Actions)
			}
			if !released {
				t.Errorf("actions = %+v, want the dead-worker sequence to proceed", report.Actions)
			}
		})
	}
}

// moveOutsideWorkerTabs puts the pane in a tab that is not a worker tab.
func moveOutsideWorkerTabs(_ *testing.T, p zellij.PaneInfo) zellij.PaneInfo {
	p.TabName = "Elsewhere"
	p.TabID = 902
	return p
}

// moveToOtherFleetWorkerTab puts the pane in a worker-named tab outside this fleet's tabs.
func moveToOtherFleetWorkerTab(_ *testing.T, p zellij.PaneInfo) zellij.PaneInfo {
	p.TabName = "Rust-slaves"
	p.TabID = 903
	return p
}

// makeNonCandidate keeps the pane in its worker tab but makes it unselectable.
func makeNonCandidate(_ *testing.T, p zellij.PaneInfo) zellij.PaneInfo {
	p.IsSelectable = false
	return p
}

func TestForcedHandoffLeavesANonWorkerPaneAndStaysPending(t *testing.T) {
	cases := map[string]func(*testing.T, zellij.PaneInfo) zellij.PaneInfo{
		"outside the worker tabs":     moveOutsideWorkerTabs,
		"non-candidate in worker tab": makeNonCandidate,
		"another fleet's worker tab":  moveToOtherFleetWorkerTab,
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			tabs := paneTabs(w, pane)
			k := &killRecorder{}
			w.S.OpenProcess = terminate.KillOpener(k.kill)
			p, _ := w.Zellij.Pane(pane)
			fixturePane := mutate(t, p)
			w.Zellij.PutPane(fixturePane)
			snap, _ := w.S.Mux.Snapshot()
			report := TickReport{}
			run := w.run(headlessBead)
			pass := &throttlePass{orders: &ThrottleOrders{Level: "halted", Pct: 97}, snapshot: snap, tabs: tabs, report: &report, owned: map[string]model.RunState{headlessBead: run}}

			if err := w.S.forceHandoff(pass, run, "grace elapsed", true); err != nil {
				t.Fatalf("forceHandoff: %v", err)
			}

			if len(k.pids) != 0 {
				t.Errorf("Kill called with %v, want none", k.pids)
			}
			// A stuck run keeps its bead: the kept-pane check comes before the hand-back.
			if len(w.Beads.Released) != 0 {
				t.Errorf("Released = %v, want none while the handoff is stuck", w.Beads.Released)
			}
			if reportHasError(report, "not confirmed closed") || reportHasError(report, "still pending") {
				t.Errorf("errors = %v, want no unconfirmed-close error", report.Errors)
			}
			if len(report.StuckHandoffs) != 1 {
				t.Fatalf("StuckHandoffs = %v, want one entry", report.StuckHandoffs)
			}
			e := report.StuckHandoffs[0]
			if e["run"] != headlessBead || e["bead"] != headlessBead || e["pane"] != pane ||
				e["reason"] != "it is not a worker pane in this fleet (a worker candidate in one of its worker tabs)" ||
				e["kind"] != StuckKindNotWorkerPane || e["tab"] != fixturePane.TabName {
				t.Errorf("stuck entry = %v", e)
			}
			if _, ok := w.Zellij.Pane(pane); !ok {
				t.Error("non-worker pane was closed")
			}
			if len(led.forced) != 0 || countKind(report, HandoffForcedKind) != 0 {
				t.Errorf("forced: %v %v", led.forced, report.Actions)
			}
			if !w.run(headlessBead).Active() || hasEvent(w.journal(headlessBead), events.RunReleased) {
				t.Error("run released although the handoff did not complete")
			}
			if _, err := os.Stat(w.Store.JournalPath(headlessBead)); err != nil {
				t.Errorf("live journal gone (archived?): %v", err)
			}
			if countKind(report, "pane-kept") != 0 {
				t.Errorf("actions = %v, want no pane-kept", report.Actions)
			}
		})
	}
}

// foreignTab is a tab outside this fleet's worker tabs a run's pane can be dragged
// to, and the reconcile error that keeps the run while its agent may be running.
type foreignTab struct {
	move func(*testing.T, zellij.PaneInfo) zellij.PaneInfo
	kept string
}

// foreignTabs are both such tabs: another fleet's worker tab, and a tab that is
// no fleet's worker tab.
var foreignTabs = map[string]foreignTab{
	"another fleet's worker tab": {moveToOtherFleetWorkerTab, workerTabElsewhereKept},
	"outside the worker tabs":    {moveOutsideWorkerTabs, nonWorkerTabKept},
}

// foreignTabForce builds a halted world whose run's pane was moved by move out of
// this fleet's worker tabs, and a force helper running one forced-handoff pass
// over it.
func foreignTabForce(t *testing.T, move func(*testing.T, zellij.PaneInfo) zellij.PaneInfo) (w *world, led *fakeHandoffs, k *killRecorder, pane string, workerTab int64, force func(*TickReport)) {
	t.Helper()
	w, led, pane = throttledWorld(t)
	k = &killRecorder{}
	w.S.OpenProcess = terminate.KillOpener(k.kill)
	p, _ := w.Zellij.Pane(pane)
	workerTab = p.TabID
	w.Zellij.PutPane(move(t, p))
	force = func(report *TickReport) {
		t.Helper()
		snap, _ := w.S.Mux.Snapshot()
		run := w.run(headlessBead)
		pass := &throttlePass{orders: &ThrottleOrders{Level: "halted", Pct: 97}, snapshot: snap, tabs: tabSet(muxTab(workerTab)), report: report, owned: map[string]model.RunState{headlessBead: run}}
		if err := w.S.forceHandoff(pass, run, "grace elapsed", true); err != nil {
			t.Fatalf("forceHandoff: %v", err)
		}
	}
	return
}

func reconcileForeign(t *testing.T, w *world, workerTab int64) *TickReport {
	t.Helper()
	full, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	snap, _ := w.S.Mux.Snapshot()
	rec := &TickReport{SlavesTab: "slaves"}
	if err := w.S.reconcilePanes(full, snap, tabSet(muxTab(workerTab)), "", true, rec); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	return rec
}

// A pane moved out of this fleet's worker tabs — into another fleet's worker tab,
// or into a tab that is no fleet's worker tab — may still host a live agent:
// reconcile keeps the run (reporting it), so the pending handoff cannot archive
// it under that agent and stays pending until the pane is gone.
func TestForcedHandoffOnAPaneOutsideTheWorkerTabsStaysPendingUntilThePaneIsGone(t *testing.T) {
	for name, tab := range foreignTabs {
		t.Run(name, func(t *testing.T) {
			w, led, k, pane, workerTab, force := foreignTabForce(t, tab.move)
			p, _ := w.Zellij.Pane(pane)

			first := TickReport{}
			force(&first)
			if len(first.StuckHandoffs) != 1 || reportHasError(first, "still pending") {
				t.Fatalf("first pass stuck=%v errors=%v, want one stuck entry and no error", first.StuckHandoffs, first.Errors)
			}

			rec := reconcileForeign(t, w, workerTab)
			run := w.run(headlessBead)
			if run.Lost || !run.Active() || run.PaneID == nil || *run.PaneID != pane {
				t.Fatalf("run lost=%v active=%v pane=%v, want kept", run.Lost, run.Active(), run.PaneID)
			}
			want := []string{fmt.Sprintf(tab.kept, headlessBead, pane, p.TabName)}
			if !slices.Equal(rec.Errors, want) {
				t.Errorf("errors = %q, want %q", rec.Errors, want)
			}
			if countKind(*rec, "lost") != 0 {
				t.Errorf("actions = %v, want no lost", rec.Actions)
			}

			second := TickReport{}
			force(&second)
			if len(second.StuckHandoffs) != 1 || second.StuckHandoffs[0]["kind"] != StuckKindNotWorkerPane {
				t.Fatalf("second pass StuckHandoffs = %v, want one not-worker-pane entry", second.StuckHandoffs)
			}
			if len(led.forced) != 0 || countKind(second, HandoffForcedKind) != 0 {
				t.Errorf("forced: %v %v", led.forced, second.Actions)
			}
			if !w.run(headlessBead).Active() || hasEvent(w.journal(headlessBead), events.RunReleased) {
				t.Error("run released although its pane is still outside the worker tabs")
			}
			if _, err := os.Stat(w.Store.JournalPath(headlessBead)); err != nil {
				t.Errorf("live journal gone (archived?): %v", err)
			}
			if len(k.pids) != 0 {
				t.Errorf("Kill called with %v, want none", k.pids)
			}
			if _, ok := w.Zellij.Pane(pane); !ok {
				t.Error("the pane was closed")
			}

			w.Zellij.RemovePane(pane)
			third := TickReport{}
			force(&third)
			assertHandoffCompleted(t, w, led, third)
			if len(third.StuckHandoffs) != 0 {
				t.Errorf("third pass StuckHandoffs = %v, want none", third.StuckHandoffs)
			}
			if len(k.pids) != 0 {
				t.Errorf("Kill called with %v, want none", k.pids)
			}
		})
	}
}

// Once the worker in a pane outside this fleet's worker tabs has reported
// exiting, reconcile marks the run lost and the handoff finishes without
// touching the pane.
func TestForcedHandoffOnAnExitedWorkerOutsideTheWorkerTabsFinishesAfterReconcile(t *testing.T) {
	for name, tab := range foreignTabs {
		t.Run(name, func(t *testing.T) {
			w, led, k, pane, workerTab, force := foreignTabForce(t, tab.move)

			first := TickReport{}
			force(&first)
			w.record(headlessBead, events.WorkerFinished,
				map[string]any{"exit_code": 0, "spawn": w.run(headlessBead).SpawnToken}, events.ActorWorker)
			if !w.run(headlessBead).WorkerExited() {
				t.Fatal("fixture: worker not exited")
			}

			rec := reconcileForeign(t, w, workerTab)
			if !w.run(headlessBead).Lost {
				t.Fatalf("run not marked lost; actions = %v", rec.Actions)
			}
			if reportHasError(*rec, "not marked lost") {
				t.Errorf("errors = %v, want no kept error", rec.Errors)
			}

			second := TickReport{}
			force(&second)
			assertHandoffCompleted(t, w, led, second)
			if len(second.StuckHandoffs) != 0 {
				t.Errorf("second pass StuckHandoffs = %v, want none", second.StuckHandoffs)
			}
			if len(k.pids) != 0 {
				t.Errorf("Kill called with %v, want none", k.pids)
			}
			if _, ok := w.Zellij.Pane(pane); !ok {
				t.Error("the pane was closed")
			}
		})
	}
}

// A fleet with no worker tabs of its own closes nothing automatically: even an
// untouched worker-candidate pane is stuck (not-worker-pane), and reconcile with
// no tabs never marks the run lost, so the handoff stays pending.
func TestForcedHandoffStuckWhenTheFleetHasNoWorkerTabs(t *testing.T) {
	w, led, pane := throttledWorld(t)
	k := &killRecorder{}
	w.S.OpenProcess = terminate.KillOpener(k.kill)
	snap, _ := w.S.Mux.Snapshot()
	run := w.run(headlessBead)
	report := TickReport{}
	pass := &throttlePass{orders: &ThrottleOrders{Level: "halted", Pct: 97}, snapshot: snap, report: &report,
		owned: map[string]model.RunState{headlessBead: run}}
	if err := w.S.forceHandoff(pass, run, "grace elapsed", true); err != nil {
		t.Fatalf("forceHandoff: %v", err)
	}
	if len(report.StuckHandoffs) != 1 || report.StuckHandoffs[0]["kind"] != StuckKindNotWorkerPane {
		t.Fatalf("StuckHandoffs = %v, want one not-worker-pane entry", report.StuckHandoffs)
	}
	if len(report.Errors) != 0 || countKind(report, "pane-kept") != 0 || len(k.pids) != 0 {
		t.Errorf("errors=%v actions=%v kills=%v, want none", report.Errors, report.Actions, k.pids)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("Released = %v, want the bead kept while the handoff is stuck", w.Beads.Released)
	}
	full, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if err := w.S.reconcilePanes(full, snap, nil, "", true, &TickReport{SlavesTab: "slaves"}); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	if got := w.run(headlessBead); !got.Active() || got.Lost {
		t.Errorf("run active=%v lost=%v, want active and not lost", got.Active(), got.Lost)
	}
	if len(led.forced) != 0 {
		t.Errorf("forced %v, want none", led.forced)
	}
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Error("pane was closed")
	}
}

func TestForcedHandoffStillFinishesOnAWorkerPane(t *testing.T) {
	w, led, workerPane := throttledWorld(t)
	tabs := paneTabs(w, workerPane)
	snap, _ := w.S.Mux.Snapshot()
	report := TickReport{}
	run := w.run(headlessBead)
	pass := &throttlePass{orders: &ThrottleOrders{Level: "halted", Pct: 97}, snapshot: snap, tabs: tabs, report: &report, owned: map[string]model.RunState{headlessBead: run}}

	if err := w.S.forceHandoff(pass, run, "grace elapsed", true); err != nil {
		t.Fatalf("forceHandoff: %v", err)
	}
	assertHandoffCompleted(t, w, led, report)
}
