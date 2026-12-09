package scheduler

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/zellij"
)

// keptNoticeWritten is the texts typed into paneID so far.
func keptNoticeWritten(w *world, paneID string) []string {
	var out []string
	for _, wr := range w.Zellij.Written {
		if wr[0] == paneID {
			out = append(out, wr[1])
		}
	}
	return out
}

func keptNoticeBriefed(w *world, runID string) int {
	n := 0
	for _, e := range w.journal(runID) {
		if e.Event == events.RunBriefed {
			n++
		}
	}
	return n
}

// keptNoticeMove puts the pane in the given tab and returns where it was.
func keptNoticeMove(w *world, paneID string, move func(*testing.T, zellij.PaneInfo) zellij.PaneInfo) zellij.PaneInfo {
	p, _ := w.Zellij.Pane(paneID)
	w.Zellij.PutPane(move(w.t, p))
	return p
}

// keptNoticeReconcile runs reconcilePanes over a watch scheduler's board.
func keptNoticeReconcile(t *testing.T, s *Scheduler, full model.Board, tabs []multiplexer.TabInfo, report *TickReport) {
	t.Helper()
	snapshot, _ := s.Mux.Snapshot()
	if err := s.reconcilePanes(full, snapshot, tabs, "rust", true, report); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
}

func TestReconcileKeepsAPaneInAnOwnNamedWorkerTabThatIsNotOneOfTheFleets(t *testing.T) {
	s, st, zf, _, _, _ := newWatchScheduler(t)
	ownTab, _ := zf.NewTab("rust-slaves", "")
	dupTab, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(ownTab, "x")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, ownTab)
	pane, _ := zf.Pane(paneID)
	pane.TabID, pane.TabName = dupTab, "rust-slaves"
	zf.PutPane(pane)
	report := &TickReport{SlavesTab: "rust-slaves"}

	keptNoticeReconcile(t, s, loadBoard(t, st), tabSet(muxTab(ownTab)), report)

	want := []string{fmt.Sprintf(workerTabElsewhereKept, "tevel-a1", paneID, "rust-slaves")}
	if !slices.Equal(report.Errors, want) {
		t.Errorf("errors = %q, want %q", report.Errors, want)
	}
	for _, e := range report.Errors {
		if strings.Contains(e, "another fleet") {
			t.Errorf("error %q names another fleet", e)
		}
		for _, sub := range []string{"which is not one of this fleet's worker tabs",
			"move it into one of this fleet's worker tabs"} {
			if !strings.Contains(e, sub) {
				t.Errorf("error %q lacks %q", e, sub)
			}
		}
	}
	run := loadBoard(t, st).Runs["tevel-a1"]
	if !run.Active() || run.Lost || len(report.Actions) != 0 {
		t.Errorf("run active=%v lost=%v actions=%v, want kept", run.Active(), run.Lost, report.Actions)
	}
}

func TestReconcileReportsAKeptPaneWhenTheFleetHasNoWorkerTabs(t *testing.T) {
	for name, tc := range map[string]struct {
		tabName  string
		wantKept bool
	}{
		"worker-named tab": {"Rust-slaves", true},
		"non-worker tab":   {"Elsewhere", false},
	} {
		t.Run(name, func(t *testing.T) {
			s, st, zf, _, _, _ := newWatchScheduler(t)
			home, _ := zf.NewTab("home", "")
			other, _ := zf.NewTab(tc.tabName, "")
			paneID := zf.AddPane(home, "x")
			seedSpawned(t, st, "tevel-a1", "rust", paneID, home)
			pane, _ := zf.Pane(paneID)
			pane.TabID, pane.TabName = other, tc.tabName
			zf.PutPane(pane)
			report := &TickReport{SlavesTab: "rust-slaves"}

			keptNoticeReconcile(t, s, loadBoard(t, st), nil, report)

			var wantErrs []string
			if tc.wantKept {
				wantErrs = []string{fmt.Sprintf(workerTabElsewhereKept, "tevel-a1", paneID, tc.tabName)}
			}
			if !slices.Equal(report.Errors, wantErrs) {
				t.Errorf("errors = %q, want %q", report.Errors, wantErrs)
			}
			if got := s.keptOutsideWorkerTabs("tevel-a1"); got != tc.wantKept {
				t.Errorf("keptOutsideWorkerTabs = %v, want %v", got, tc.wantKept)
			}
			run := loadBoard(t, st).Runs["tevel-a1"]
			if !run.Active() || run.Lost || run.PaneID == nil || *run.PaneID != paneID {
				t.Errorf("run active=%v lost=%v pane=%v, want kept", run.Active(), run.Lost, run.PaneID)
			}
		})
	}
}

func TestHerdrTickReportsAPaneDraggedOutOfTheFleetsLastWorkerTab(t *testing.T) {
	w := newHerdrDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "Do tevel-a1"))
	w.tick()
	w.Beads.ReadyBeads = nil
	pane := herdrPaneOfBead(t, w, "tevel-a1")
	ownTab := pane.TabID

	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g2", Name: "Rust", Position: 2})
	w.Mux.PutTab(multiplexer.TabInfo{TabID: "g2:t1", Name: "Rust-slaves-1", Group: "g2"})
	pane.TabID = "g2:t1"
	w.Mux.PutPane(pane)
	w.Mux.RemoveTab(ownTab)

	report := w.tick()

	if hasAction(report, "lost") || hasAction(report, "revived") {
		t.Errorf("actions = %v, want no lost / revived", report.Actions)
	}
	if !reportHasError(report, "which is not one of this fleet's worker tabs") {
		t.Errorf("errors = %v, want the kept report", report.Errors)
	}
	run := w.run("tevel-a1")
	if !run.Active() || run.PaneID == nil || *run.PaneID != pane.PaneID {
		t.Errorf("run active=%v pane=%v, want active in %s", run.Active(), run.PaneID, pane.PaneID)
	}
}

// keptNoticeMoves are the two ways a pane is kept: a worker-named tab that is not the
// fleet's, and a tab that is no fleet's worker tab.
var keptNoticeMoves = map[string]func(*testing.T, zellij.PaneInfo) zellij.PaneInfo{
	"worker tab elsewhere": moveToOtherFleetWorkerTab,
	"non-worker tab":       moveOutsideWorkerTabs,
}

func TestBriefSkipsAKeptPane(t *testing.T) {
	for name, move := range keptNoticeMoves {
		t.Run(name, func(t *testing.T) {
			w := newDrainsWorld(t, worldHeadless())
			pane := headlessDrainSpawn(t, w, headlessBead)
			w.S.SourceFingerprint = "src-v2"
			before := keptNoticeBriefed(w, headlessBead)
			w.Zellij.Written = nil
			home := keptNoticeMove(w, pane, move)

			report := w.tickAs(headlessContext(), nil)

			if got := keptNoticeWritten(w, pane); len(got) != 0 {
				t.Errorf("typed into a kept pane: %q", got)
			}
			if hasAction(report, "briefed") || keptNoticeBriefed(w, headlessBead) != before {
				t.Errorf("kept run briefed: actions=%v", report.Actions)
			}

			w.Zellij.PutPane(home)
			report = w.tickAs(headlessContext(), nil)

			if !hasAction(report, "briefed") || len(keptNoticeWritten(w, pane)) != 1 {
				t.Errorf("back in place: actions=%v written=%q, want one briefing",
					report.Actions, keptNoticeWritten(w, pane))
			}
		})
	}
}

func TestRefreshDefersARebaseWhileItsPaneIsKeptAndTellsItOnceBack(t *testing.T) {
	for name, move := range keptNoticeMoves {
		t.Run(name, func(t *testing.T) {
			git := newWiredGit()
			git.behind = 2
			w := newDrainsWorld(t, worldHeadless(), worldConfig(func(c *config.Config) { c.Refresh.IncludeRepoRoot = false }))
			pane := headlessDrainSpawn(t, w, headlessBead)
			w.record(headlessBead, events.RunWorktreeReady,
				map[string]any{"path": refreshCheckout(t, "wt/"+headlessBead), "branch": "sched/x"}, events.ActorScheduler)
			w.S.Runner = git
			w.Zellij.Written = nil
			home := keptNoticeMove(w, pane, move)
			w.advanceBoth(time.Duration(w.S.Config.Refresh.IntervalSeconds+1) * time.Second)

			report := w.tickAs(headlessContext(), nil)

			if git.ran("rebase") || countKind(report, RebasedKind) != 0 || countKind(report, "refresh-skipped") != 0 {
				t.Errorf("kept run rebased or reported: rebase=%v actions=%+v", git.ran("rebase"), report.Actions)
			}
			if n := keptRebased(w, headlessBead); n != 0 {
				t.Errorf("run.rebased entries = %d, want 0", n)
			}
			if got := keptNoticeWritten(w, pane); len(got) != 0 {
				t.Errorf("typed into a kept pane: %q", got)
			}

			w.Zellij.PutPane(home)
			report = w.tickAs(headlessContext(), nil)
			if git.ran("rebase") || countKind(report, RebasedKind) != 0 {
				t.Errorf("rebased before the next interval: actions=%+v", report.Actions)
			}
			w.advanceBoth(time.Duration(w.S.Config.Refresh.IntervalSeconds+1) * time.Second)
			report = w.tickAs(headlessContext(), nil)

			got := keptNoticeWritten(w, pane)
			if countKind(report, RebasedKind) != 1 || keptRebased(w, headlessBead) != 1 || len(got) != 1 ||
				!strings.Contains(got[0], "rebased onto origin/main") {
				t.Errorf("back in place: actions=%+v rebased=%d written=%q, want one rebase and one notice",
					report.Actions, keptRebased(w, headlessBead), got)
			}
		})
	}
}

// rebasedPaths is the checkouts a `git -C <path> rebase` ran in.
func rebasedPaths(g *wiredGit) []string {
	var out []string
	for _, call := range g.calls {
		if len(call) > 3 && call[3] == "rebase" {
			out = append(out, call[2])
		}
	}
	return out
}

func TestRefreshSkipsOnlyTheKeptRunsCheckout(t *testing.T) {
	const sibling = "tevel-i2"
	for name, move := range keptNoticeMoves {
		t.Run(name, func(t *testing.T) {
			git := newWiredGit()
			git.behind = 2
			w := newDrainsWorld(t, worldHeadless())
			git.headAt = map[string]string{w.S.Config.RepoRoot: "main"}
			keptPane := headlessDrainSpawn(t, w, headlessBead)
			sibPane := headlessDrainSpawn(t, w, sibling)
			keptPath := refreshCheckout(t, "wt/"+headlessBead)
			sibPath := refreshCheckout(t, "wt/"+sibling)
			w.record(headlessBead, events.RunWorktreeReady,
				map[string]any{"path": keptPath, "branch": "sched/x"}, events.ActorScheduler)
			w.record(sibling, events.RunWorktreeReady,
				map[string]any{"path": sibPath, "branch": "sched/y"}, events.ActorScheduler)
			w.S.Runner = git
			w.Zellij.Written = nil
			keptNoticeMove(w, keptPane, move)
			w.advanceBoth(time.Duration(w.S.Config.Refresh.IntervalSeconds+1) * time.Second)

			w.tickAs(headlessContext(), nil)

			if got := rebasedPaths(git); !slices.Contains(got, sibPath) || slices.Contains(got, keptPath) {
				t.Errorf("rebased %v, want the in-place sibling %s and not the kept %s", got, sibPath, keptPath)
			}
			if keptRebased(w, sibling) != 1 || keptRebased(w, headlessBead) != 0 {
				t.Errorf("run.rebased: sibling=%d kept=%d, want 1 and 0", keptRebased(w, sibling), keptRebased(w, headlessBead))
			}
			if got := keptNoticeWritten(w, sibPane); len(got) != 1 || !strings.Contains(got[0], "rebased onto origin/main") {
				t.Errorf("sibling told %q, want one rebase notice", got)
			}
			if got := keptNoticeWritten(w, keptPane); len(got) != 0 {
				t.Errorf("kept pane told %q", got)
			}
			// The fetch alone proves nothing: refresh.Fetch runs it in the repo
			// root before any target is looked at. Only the move itself shows
			// the primary was visited and brought up to date.
			if !slices.Contains(movedPaths(git), w.S.Config.RepoRoot) {
				t.Errorf("primary checkout %s not fast-forwarded while a run is kept: %v", w.S.Config.RepoRoot, git.calls)
			}
		})
	}
}

// movedPaths is the checkouts a `git -C <path> merge|rebase` ran in.
func movedPaths(g *wiredGit) []string {
	var out []string
	for _, call := range g.calls {
		if len(call) > 3 && (call[3] == "merge" || call[3] == "rebase") {
			out = append(out, call[2])
		}
	}
	return out
}

func keptRebased(w *world, runID string) int {
	n := 0
	for _, e := range w.journal(runID) {
		if e.Event == events.RunRebased {
			n++
		}
	}
	return n
}

func TestTickReportsKeptRunIDsOnlyWhileTheRunIsKept(t *testing.T) {
	for name, move := range keptNoticeMoves {
		t.Run(name, func(t *testing.T) {
			w := newDrainsWorld(t, worldHeadless())
			pane := headlessDrainSpawn(t, w, headlessBead)
			home := keptNoticeMove(w, pane, move)

			report := w.tickAs(headlessContext(), nil)
			if !slices.Equal(report.KeptRunIDs, []string{headlessBead}) {
				t.Errorf("KeptRunIDs = %v, want [%s]", report.KeptRunIDs, headlessBead)
			}
			for k := range decodeDocument(t, report) {
				if strings.Contains(k, "kept") {
					t.Errorf("Document carries key %q", k)
				}
			}

			w.Zellij.PutPane(home)
			if report = w.tickAs(headlessContext(), nil); len(report.KeptRunIDs) != 0 {
				t.Errorf("KeptRunIDs = %v with the pane in place, want none", report.KeptRunIDs)
			}
		})
	}
}

func TestRequestHandoffDoesNotTypeIntoAKeptPane(t *testing.T) {
	for name, move := range keptNoticeMoves {
		t.Run(name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			keptNoticeMove(w, pane, move)
			w.Zellij.Written = nil
			before := keptNoticeBriefed(w, headlessBead)

			report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 120,
				RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), nil)

			if got := keptNoticeWritten(w, pane); len(got) != 0 {
				t.Errorf("typed into a kept pane: %q", got)
			}
			want := fmt.Sprintf(handoffSkippedKept, 91.0, "90%", pane)
			if n := countKind(report, HandoffSkippedKind); n != 1 {
				t.Errorf("handoff-skipped actions = %d, want 1: %+v", n, report.Actions)
			}
			for _, a := range report.Actions {
				if a.Kind == HandoffSkippedKind && (a.RunID != headlessBead || a.Detail != want) {
					t.Errorf("action = %+v, want run %s detail %q", a, headlessBead, want)
				}
			}
			mentioning := 0
			for _, e := range report.Errors {
				if strings.Contains(e, headlessBead) {
					mentioning++
				}
				if strings.Contains(e, "handoff") {
					t.Errorf("error %q is about the handoff", e)
				}
			}
			if mentioning != 1 {
				t.Errorf("errors = %q, want exactly one naming the run", report.Errors)
			}
			if len(led.requested) != 0 || countKind(report, HandoffRequestedKind) != 0 {
				t.Errorf("ledger requested = %v actions = %+v, want no request for an unasked pane",
					led.requested, report.Actions)
			}
			if keptNoticeBriefed(w, headlessBead) != before {
				t.Error("RunBriefed journaled for a pane nothing was typed into")
			}
		})
	}
}

// keptNoticeOrders is the orders the conductor builds from the ledger: what is
// pending, and the target asked for only while it is not pending (retireTargets).
func keptNoticeOrders(t *testing.T, led *throttle.Ledger) ThrottleOrders {
	t.Helper()
	o := ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 120}
	o.Pending = loadLedger(t, led).Pending
	if len(o.Pending) == 0 {
		o.RequestHandoff = []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}
	}
	return o
}

// A handoff's grace runs only from an ask the agent received: a target kept at request
// time is asked once its pane is back, and not force-closed at the deadline the
// unasked request would have set.
func TestTickAsksAHandoffTargetOnceItsKeptPaneIsBack(t *testing.T) {
	for name, move := range keptNoticeMoves {
		t.Run(name, func(t *testing.T) {
			w, _, pane := throttledWorld(t)
			led := realLedger(t, w)
			home := keptNoticeMove(w, pane, move)
			w.Zellij.Written = nil

			w.tickAs(throttleCtx(keptNoticeOrders(t, led)), nil)
			if got := keptNoticeWritten(w, pane); len(got) != 0 {
				t.Fatalf("typed into a kept pane: %q", got)
			}

			w.Zellij.PutPane(home)
			w.advance(3 * time.Minute) // past the grace from the kept tick
			askedAt := w.clock.now
			report := w.tickAs(throttleCtx(keptNoticeOrders(t, led)), nil)

			if countKind(report, HandoffForcedKind) != 0 || len(w.Beads.Released) != 0 {
				t.Fatalf("force-closed an agent never asked: actions=%+v released=%v",
					report.Actions, w.Beads.Released)
			}
			notice := HandoffNotice(91, "90%", headlessBead, 120)
			if !slices.Equal(keptNoticeWritten(w, pane), []string{notice}) || countKind(report, HandoffRequestedKind) != 1 {
				t.Errorf("back in place: written=%q actions=%+v, want the notice asked once",
					keptNoticeWritten(w, pane), report.Actions)
			}
			pending := loadLedger(t, led).Pending
			if len(pending) != 1 || !pending[0].RequestedAt.Equal(askedAt) {
				t.Errorf("pending = %+v, want one requested at %v", pending, askedAt)
			}
		})
	}
}

func TestTickResetsTheKeptSet(t *testing.T) {
	w := newDrainsWorld(t, worldHeadless())
	pane := headlessDrainSpawn(t, w, headlessBead)
	home := keptNoticeMove(w, pane, moveToOtherFleetWorkerTab)

	w.tickAs(headlessContext(), nil)
	if !w.S.keptOutsideWorkerTabs(headlessBead) {
		t.Fatal("fixture: tick did not keep the run")
	}
	w.Zellij.PutPane(home)
	w.tickAs(headlessContext(), nil)
	if w.S.keptOutsideWorkerTabs(headlessBead) {
		t.Error("kept set survived a tick that found the pane back in place")
	}
}

// A kept pane is not judged for a stall even when the fleet has no worker tab:
// reconcile keeps and reports it, and the stall phase asserts nothing. The
// phases are driven directly because a whole tick recreates the worker tab.
func TestStallSkipsAPaneKeptWhenTheFleetHasNoWorkerTabs(t *testing.T) {
	w, pane := stallWorld(t, func(_ *testing.T, p zellij.PaneInfo) zellij.PaneInfo {
		return moveToOtherFleetWorkerTab(nil, p)
	})
	s := w.S
	s.keptThisTick = nil
	report := &TickReport{SlavesTab: "agentic-slaves"}
	snapshot, _ := s.Mux.Snapshot()
	full := loadBoard(t, w.Store)
	if err := s.reconcilePanes(full, snapshot, nil, "", true, report); err != nil {
		t.Fatalf("reconcilePanes: %v", err)
	}
	wantErr := fmt.Sprintf(workerTabElsewhereKept, "tevel-a1", pane, "Rust-slaves")
	if !slices.Contains(report.Errors, wantErr) {
		t.Fatalf("errors = %q, want %q", report.Errors, wantErr)
	}

	if err := s.checkStalledPanes(loadBoard(t, w.Store), snapshot, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}

	if w.run("tevel-a1").Stalled || hasAction(*report, "stalled") {
		t.Errorf("stalled=%v actions=%+v, want no stall for a kept pane", w.run("tevel-a1").Stalled, report.Actions)
	}
}
