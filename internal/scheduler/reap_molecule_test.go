// The build-molecule guard of reap and dropWorktree: a Build run's goal bead
// closes in Phase 8, before its deploy, issue and report steps, so a closed
// bead must not cull its pane or remove its worktree while the molecule it
// declared is still open. Every clock-driven case runs on the lifecycle fake
// clock shared by the Scheduler and its Store.
package scheduler

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
)

const lcMoleculeRoot = "tevel-mol-x1"

// moleculeReapFixture is one bead-closed Build run with a worktree and a
// declared molecule, seeded at clk's starting instant (quiet 0).
type moleculeReapFixture struct {
	s      *Scheduler
	cfg    config.Config
	st     *store.Store
	clk    *lifecycleClock
	fake   *beads.Fake
	rec    *process.RecordingRunner
	start  time.Time
	wtPath string
	// openRoot is the root the guard is expected to name; declareMolecule moves
	// it to the root a test leaves open.
	openRoot string
}

// newMoleculeReapFixture seeds the run. spawnBudget > 0 is journalled on
// run.spawned as spawn_budget_seconds; 0 leaves it off (the config default
// applies). A live pane is attached, the molecule declared, the bead closed.
func newMoleculeReapFixture(t *testing.T, spawnBudget int) *moleculeReapFixture {
	t.Helper()
	fake := beads.NewFake()
	s, cfg, st, clk := newLifecycleScheduler(t, fake)
	cfg.Worktree.RemoveOnArchive = true
	s.Config = cfg
	rec := &process.RecordingRunner{}
	s.Runner = rec

	spawnData := map[string]any{"pane_id": lcPaneID}
	if spawnBudget > 0 {
		spawnData["spawn_budget_seconds"] = spawnBudget
	}
	f := &moleculeReapFixture{s: s, cfg: cfg, st: st, clk: clk, fake: fake, rec: rec, start: clk.now, openRoot: lcMoleculeRoot}
	record := func(runID, event string, data map[string]any, actor string) {
		t.Helper()
		if _, err := st.Record(runID, event, data, actor); err != nil {
			t.Fatalf("seed %s: %v", event, err)
		}
	}
	record(lcRunID, events.RunClaimed,
		map[string]any{"bead": lcBeadID, "domain": "rust", "trace_id": lcTraceHex}, events.ActorScheduler)
	record(lcRunID, events.RunSpawned, spawnData, events.ActorScheduler)
	f.wtPath = t.TempDir()
	record(lcRunID, events.RunWorktreeReady,
		map[string]any{"path": f.wtPath, "branch": lcRunID}, events.ActorScheduler)
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	record(config.SchedulerRunID, events.MoleculePoured, map[string]any{
		"root": lcMoleculeRoot, "beads": []any{lcMoleculeRoot + ".a"}, "poured_by": lcRunID,
	}, events.ActorWorker)
	record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler)
	return f
}

// declareMolecule makes the run declare one more molecule, after the ones
// already declared, and expects the guard to name root while it is the open one.
func (f *moleculeReapFixture) declareMolecule(t *testing.T, root string) {
	t.Helper()
	if _, err := f.st.Record(config.SchedulerRunID, events.MoleculePoured, map[string]any{
		"root": root, "beads": []any{root + ".a"}, "poured_by": lcRunID,
	}, events.ActorWorker); err != nil {
		t.Fatalf("declare molecule %s: %v", root, err)
	}
	f.openRoot = root
}

// record appends one more journal event to the run.
func (f *moleculeReapFixture) record(t *testing.T, event string, data map[string]any, actor string) {
	t.Helper()
	if _, err := f.st.Record(lcRunID, event, data, actor); err != nil {
		t.Fatalf("record %s: %v", event, err)
	}
}

// reapAt moves the clock to start+after and runs one reap tick on a freshly
// loaded board and a freshly taken snapshot, returning that tick's report.
func (f *moleculeReapFixture) reapAt(t *testing.T, after time.Duration) *TickReport {
	t.Helper()
	f.clk.now = f.start.Add(after)
	board, err := f.st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	snap, err := f.s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	report := &TickReport{Domain: "rust"}
	if err := f.s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}
	return report
}

// removeCalls counts the recorded runner calls that remove a worktree.
func (f *moleculeReapFixture) removeCalls() int {
	n := 0
	for _, call := range f.rec.Calls {
		joined := " " + strings.Join(call, " ") + " "
		if strings.Contains(joined, " worktree remove ") {
			n++
		}
	}
	return n
}

// action returns the first action of kind, or nil.
func moleculeAction(report *TickReport, kind string) *Action {
	for i := range report.Actions {
		if report.Actions[i].Kind == kind {
			return &report.Actions[i]
		}
	}
	return nil
}

func (f *moleculeReapFixture) assertHeld(t *testing.T, report *TickReport, wantInDetail ...string) {
	t.Helper()
	held := moleculeAction(report, offWorkflowReapHeldKind)
	if held == nil {
		t.Fatalf("report.Actions = %+v, want a %q action", report.Actions, offWorkflowReapHeldKind)
	}
	for _, want := range append([]string{f.openRoot}, wantInDetail...) {
		if !strings.Contains(held.Detail, want) {
			t.Errorf("reap-held detail = %q, want it to contain %q", held.Detail, want)
		}
	}
	for _, kind := range []string{"pane-released", "worktree-removed", "archived", worktreeKeptKind, reapHoldExpiredKind} {
		if a := moleculeAction(report, kind); a != nil {
			t.Errorf("a held run reported %+v, want nothing but reap-held", *a)
		}
	}
	if !lifecycleRunDirExists(t, f.cfg, lcRunID) {
		t.Error("a held run was archived")
	}
	if lifecyclePaneGone(t, f.s, lcPaneID) {
		t.Error("a held run's pane was released")
	}
	f.assertWorktreeIntact(t)
}

func (f *moleculeReapFixture) assertWorktreeIntact(t *testing.T) {
	t.Helper()
	if n := f.removeCalls(); n != 0 {
		t.Errorf("worktree removal was attempted %d time(s): %v", n, f.rec.Calls)
	}
	if _, err := os.Stat(f.wtPath); err != nil {
		t.Errorf("the worktree directory is gone: %v", err)
	}
}

// assertKept checks the worktree-kept action names the path and the molecule.
func (f *moleculeReapFixture) assertKept(t *testing.T, report *TickReport, wantInDetail ...string) {
	t.Helper()
	kept := moleculeAction(report, worktreeKeptKind)
	if kept == nil {
		t.Fatalf("report.Actions = %+v, want a %q action", report.Actions, worktreeKeptKind)
	}
	for _, want := range append([]string{f.wtPath, f.openRoot}, wantInDetail...) {
		if !strings.Contains(kept.Detail, want) {
			t.Errorf("worktree-kept detail = %q, want it to contain %q", kept.Detail, want)
		}
	}
	if a := moleculeAction(report, "worktree-removed"); a != nil {
		t.Errorf("report has worktree-removed %+v beside worktree-kept", *a)
	}
	f.assertWorktreeIntact(t)
}

// archivedReaped reads the archived journal's run.reaped record.
func (f *moleculeReapFixture) archivedReaped(t *testing.T, report *TickReport) events.Event {
	t.Helper()
	archived := moleculeAction(report, "archived")
	if archived == nil {
		t.Fatalf("report.Actions = %+v, want an archived action", report.Actions)
	}
	records, err := journal.Read(journal.Path(archived.Detail))
	if err != nil {
		t.Fatalf("read archived journal: %v", err)
	}
	for _, r := range records {
		if r.Event == events.RunReaped {
			return r
		}
	}
	t.Fatalf("archived journal has no %s record: %+v", events.RunReaped, records)
	return events.Event{}
}

// S1: the observed race. Bead closed, molecule open, pane working.
func TestReapHoldsABeadClosedRunWhoseMoleculeIsStillOpen(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)

	report := f.reapAt(t, 0)

	f.assertHeld(t, report)
	board, err := f.st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if !board.Runs[lcRunID].Active() {
		t.Error("a held run is no longer active; run.reaped must not be journaled")
	}
}

// S2: the molecule closes, so the hold lifts and the worktree goes.
func TestReapCullsAndRemovesTheWorktreeOnceTheMoleculeCloses(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.fake.Statuses[lcMoleculeRoot] = beads.StatusClosed
	f.rec.Register([]string{"git", "-C", f.cfg.RepoRoot, "worktree", "remove"}, "", 0)

	report := f.reapAt(t, 0)

	for _, want := range []string{"pane-released", "worktree-removed", "archived"} {
		if moleculeAction(report, want) == nil {
			t.Errorf("report.Actions = %+v, missing %q", report.Actions, want)
		}
	}
	if f.removeCalls() != 1 {
		t.Errorf("remove calls = %d, want 1: %v", f.removeCalls(), f.rec.Calls)
	}
	if reaped := f.archivedReaped(t, report); len(reaped.Data) != 1 {
		t.Errorf("run.reaped data = %v, want only a reason", reaped.Data)
	}
}

// S3: the pane reports done while the molecule reads open (SUPERSEDED, or a
// molecule nobody closes): reap proceeds, the worktree stays.
func TestReapKeepsTheWorktreeOfAFinishedRunWhoseMoleculeIsOpen(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.record(t, events.WorkerCompleted, map[string]any{"reason": "done"}, events.ActorWorker)

	report := f.reapAt(t, 0)

	for _, want := range []string{"pane-released", "archived"} {
		if moleculeAction(report, want) == nil {
			t.Errorf("report.Actions = %+v, missing %q", report.Actions, want)
		}
	}
	f.assertKept(t, report)
	if moleculeAction(report, offWorkflowReapHeldKind) != nil || moleculeAction(report, reapHoldExpiredKind) != nil {
		t.Errorf("a run that reported done was held: %+v", report.Actions)
	}
}

// S4: a person closed the bead of a lost run; its worktree is kept.
func TestReapKeepsTheWorktreeOfALostRunWhoseMoleculeIsOpen(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.record(t, events.RunLost, map[string]any{"reason": "its pane is gone"}, events.ActorScheduler)

	report := f.reapAt(t, 0)

	if moleculeAction(report, "archived") == nil {
		t.Errorf("report.Actions = %+v, want the lost run archived", report.Actions)
	}
	f.assertKept(t, report)
}

// S5: an unreadable molecule root counts as open.
func TestReapTreatsAnUnreadableMoleculeAsOpen(t *testing.T) {
	t.Run("live pane is held", func(t *testing.T) {
		f := newMoleculeReapFixture(t, 0)
		f.fake.ShowErrors = map[string]error{lcMoleculeRoot: errs.Beadsf("%s: database is locked", lcMoleculeRoot)}

		f.assertHeld(t, f.reapAt(t, 0), "could not read")
	})
	t.Run("lost run keeps its worktree", func(t *testing.T) {
		f := newMoleculeReapFixture(t, 0)
		f.fake.ShowErrors = map[string]error{lcMoleculeRoot: errs.Beadsf("%s: database is locked", lcMoleculeRoot)}
		f.record(t, events.RunLost, map[string]any{"reason": "its pane is gone"}, events.ActorScheduler)

		report := f.reapAt(t, 0)

		if moleculeAction(report, "archived") == nil {
			t.Errorf("report.Actions = %+v, want the lost run archived", report.Actions)
		}
		f.assertKept(t, report, "could not read")
	})
}

// burnedRoot is the read error of a root bd reports not found, as for a burned wisp.
func burnedRoot(root string) error { return fmt.Errorf("%s: %w", root, beads.ErrNotFound) }

// assertNoForcedRemove fails when any recorded git call forced a removal.
func (f *moleculeReapFixture) assertNoForcedRemove(t *testing.T) {
	t.Helper()
	for _, call := range f.rec.Calls {
		if strings.Contains(" "+strings.Join(call, " ")+" ", " --force ") {
			t.Errorf("a forced git call was run: %v", call)
		}
	}
}

// assertWorktreeRemoved checks a clean tree was removed once, not forced, and
// not reported kept.
func (f *moleculeReapFixture) assertWorktreeRemoved(t *testing.T, report *TickReport) {
	t.Helper()
	if moleculeAction(report, worktreeRemovedKind) == nil {
		t.Errorf("report.Actions = %+v, want %q", report.Actions, worktreeRemovedKind)
	}
	if a := moleculeAction(report, worktreeKeptKind); a != nil {
		t.Errorf("report has %+v beside worktree-removed", *a)
	}
	if f.removeCalls() != 1 {
		t.Errorf("remove calls = %d, want 1: %v", f.removeCalls(), f.rec.Calls)
	}
	f.assertNoForcedRemove(t)
}

// A burned wisp (the molecule root bd no longer finds) is finished: it neither
// holds a live pane nor keeps the worktree.
func TestReapDoesNotHoldARunWhoseMoleculeWasBurned(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.fake.ShowErrors = map[string]error{lcMoleculeRoot: burnedRoot(lcMoleculeRoot)}

	report := f.reapAt(t, 0)

	if a := moleculeAction(report, offWorkflowReapHeldKind); a != nil {
		t.Errorf("a burned molecule held the run: %+v", *a)
	}
	for _, want := range []string{"pane-released", "archived"} {
		if moleculeAction(report, want) == nil {
			t.Errorf("report.Actions = %+v, missing %q", report.Actions, want)
		}
	}
}

func TestReapRemovesTheWorktreeOfALostRunWhoseOnlyMoleculeWasBurned(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.fake.ShowErrors = map[string]error{lcMoleculeRoot: burnedRoot(lcMoleculeRoot)}
	f.record(t, events.RunLost, map[string]any{"reason": "its pane is gone"}, events.ActorScheduler)

	report := f.reapAt(t, 0)

	if moleculeAction(report, "archived") == nil {
		t.Errorf("report.Actions = %+v, want the lost run archived", report.Actions)
	}
	f.assertWorktreeRemoved(t, report)
	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %v, want none", report.Errors)
	}
}

func TestReapKeepsADirtyWorktreeOfALostRunWhoseMoleculeWasBurned(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.fake.ShowErrors = map[string]error{lcMoleculeRoot: burnedRoot(lcMoleculeRoot)}
	f.record(t, events.RunLost, map[string]any{"reason": "its pane is gone"}, events.ActorScheduler)
	const refusal = "fatal: '/wt' contains modified or untracked files, use --force to delete it"
	f.rec.Register([]string{"git", "-C", f.cfg.RepoRoot, "worktree", "remove"}, refusal, 128)

	report := f.reapAt(t, 0)

	if moleculeAction(report, "archived") == nil {
		t.Errorf("report.Actions = %+v, want the lost run archived", report.Actions)
	}
	kept := moleculeAction(report, worktreeKeptKind)
	if kept == nil {
		t.Fatalf("report.Actions = %+v, want a %q action", report.Actions, worktreeKeptKind)
	}
	for _, want := range []string{f.wtPath, "uncommitted changes", "contains modified or untracked files", "worktree sweep"} {
		if !strings.Contains(kept.Detail, want) {
			t.Errorf("worktree-kept detail = %q, want it to contain %q", kept.Detail, want)
		}
	}
	if a := moleculeAction(report, worktreeRemovedKind); a != nil {
		t.Errorf("report has worktree-removed %+v beside worktree-kept", *a)
	}
	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %v, want none for a dirty tree", report.Errors)
	}
	if f.removeCalls() != 1 {
		t.Errorf("remove calls = %d, want the one non-forced attempt: %v", f.removeCalls(), f.rec.Calls)
	}
	f.assertNoForcedRemove(t)
	if _, err := os.Stat(f.wtPath); err != nil {
		t.Errorf("the worktree directory is gone: %v", err)
	}
}

// S6: a worktree already gone is pruned and reported removed as before.
func TestReapStillTearsDownAWorktreeThatIsAlreadyGone(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.record(t, events.WorkerCompleted, map[string]any{"reason": "done"}, events.ActorWorker)
	if err := os.RemoveAll(f.wtPath); err != nil {
		t.Fatal(err)
	}
	f.rec.Register([]string{"git", "-C", f.cfg.RepoRoot, "worktree", "remove"}, "", 0)

	report := f.reapAt(t, 0)

	if moleculeAction(report, worktreeKeptKind) != nil {
		t.Errorf("report.Actions = %+v, a missing worktree must not be reported kept", report.Actions)
	}
	if moleculeAction(report, "worktree-removed") == nil {
		t.Errorf("report.Actions = %+v, want worktree-removed", report.Actions)
	}
	if f.removeCalls() != 1 {
		t.Errorf("remove calls = %d, want the teardown to run once", f.removeCalls())
	}
}

// S7: a run that declared no molecule reaps as before.
func TestReapIsUnchangedForARunThatDeclaredNoMolecule(t *testing.T) {
	fake := beads.NewFake()
	s, cfg, st, _ := newLifecycleScheduler(t, fake)
	cfg.Worktree.RemoveOnArchive = true
	s.Config = cfg
	rec := &process.RecordingRunner{}
	s.Runner = rec
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	wt := t.TempDir()
	if _, err := st.Record(lcRunID, events.RunWorktreeReady,
		map[string]any{"path": wt, "branch": lcRunID}, events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	report := &TickReport{Domain: "rust"}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	for _, want := range []string{"pane-released", "worktree-removed", "archived"} {
		if moleculeAction(report, want) == nil {
			t.Errorf("report.Actions = %+v, missing %q", report.Actions, want)
		}
	}
	if moleculeAction(report, worktreeKeptKind) != nil || moleculeAction(report, offWorkflowReapHeldKind) != nil {
		t.Errorf("report.Actions = %+v, want no hold and no kept worktree", report.Actions)
	}
}

// assertExpired checks the tick on which a silent hold runs out.
func (f *moleculeReapFixture) assertExpired(t *testing.T, report *TickReport, budget string, wantInDetail ...string) {
	t.Helper()
	expired := moleculeAction(report, reapHoldExpiredKind)
	if expired == nil {
		t.Fatalf("report.Actions = %+v, want a %q action", report.Actions, reapHoldExpiredKind)
	}
	for _, want := range append([]string{f.openRoot, budget + "s"}, wantInDetail...) {
		if !strings.Contains(expired.Detail, want) {
			t.Errorf("reap-hold-expired detail = %q, want it to contain %q", expired.Detail, want)
		}
	}
	if moleculeAction(report, offWorkflowReapHeldKind) != nil {
		t.Errorf("report.Actions = %+v, an expired hold must not also be held", report.Actions)
	}
	if moleculeAction(report, "pane-released") == nil || moleculeAction(report, "archived") == nil {
		t.Errorf("report.Actions = %+v, want the pane released and the run archived", report.Actions)
	}
	if !lifecyclePaneGone(t, f.s, lcPaneID) {
		t.Error("the expired run's pane is still in the session")
	}
	f.assertKept(t, report, wantInDetail...)
}

// S8: a silent live worker is held up to the default budget, then culled with
// its worktree kept.
func TestReapHoldExpiresAfterTheDefaultSpawnBudgetOfQuiet(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)

	before := f.reapAt(t, 3599*time.Second)
	f.assertHeld(t, before, "quiet 3600s", "quiet 3599s so far")

	at := f.reapAt(t, 3600*time.Second)
	f.assertExpired(t, at, "3600")
	reaped := f.archivedReaped(t, at)
	if reaped.Data["reason"] != "bead closed by its pane" {
		t.Errorf("run.reaped reason = %v", reaped.Data["reason"])
	}
	if reaped.Data["hold_expired"] != true || reaped.Data["open_molecule"] != lcMoleculeRoot {
		t.Errorf("run.reaped data = %v, want hold_expired true and open_molecule %s", reaped.Data, lcMoleculeRoot)
	}
	for _, key := range []string{"quiet_seconds", "budget_seconds"} {
		if got := fmt.Sprint(reaped.Data[key]); got != "3600" {
			t.Errorf("run.reaped %s = %s, want 3600", key, got)
		}
	}
}

// S9: the budget the pane was handed beats the config default.
func TestReapHoldUsesTheSpawnBudgetThePaneWasHanded(t *testing.T) {
	f := newMoleculeReapFixture(t, 600)

	f.assertHeld(t, f.reapAt(t, 599*time.Second), "quiet 600s")

	at := f.reapAt(t, 600*time.Second)
	f.assertExpired(t, at, "600")
	if got := fmt.Sprint(f.archivedReaped(t, at).Data["budget_seconds"]); got != "600" {
		t.Errorf("run.reaped budget_seconds = %s, want 600", got)
	}
}

// S9b: the LATEST pane's budget controls the hold, not an earlier pane's. The
// run is re-attached with a different budget; whichever way the budgets differ,
// the boundary and the expiry metadata follow the later one.
func TestReapHoldUsesTheLatestPanesSpawnBudget(t *testing.T) {
	for _, tc := range []struct {
		name         string
		event        string
		first, later int
	}{
		{"revive with a larger budget", events.RunRevived, 600, 1800},
		{"revive with a smaller budget", events.RunRevived, 1800, 600},
		{"respawn with a larger budget", events.RunSpawned, 600, 1800},
		{"respawn with a smaller budget", events.RunSpawned, 1800, 600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMoleculeReapFixture(t, tc.first)
			const attachedAt = 5000 * time.Second
			f.clk.now = f.start.Add(attachedAt)
			f.record(t, tc.event, map[string]any{
				"pane_id": lcPaneID, "spawn_budget_seconds": tc.later,
			}, events.ActorScheduler)
			later := time.Duration(tc.later) * time.Second

			f.assertHeld(t, f.reapAt(t, attachedAt+later-time.Second),
				fmt.Sprintf("quiet %ds", tc.later))
			if tc.first < tc.later {
				// Still held past the earlier pane's budget.
				f.assertHeld(t, f.reapAt(t, attachedAt+time.Duration(tc.first)*time.Second+time.Second))
			}

			at := f.reapAt(t, attachedAt+later)
			f.assertExpired(t, at, fmt.Sprint(tc.later))
			reaped := f.archivedReaped(t, at)
			for _, key := range []string{"budget_seconds", "quiet_seconds"} {
				if got := fmt.Sprint(reaped.Data[key]); got != fmt.Sprint(tc.later) {
					t.Errorf("run.reaped %s = %s, want %d", key, got, tc.later)
				}
			}
		})
	}
}

// S10: a sign of life from the agent resets the quiet clock.
func TestReapHoldQuietClockRestartsOnWorkerActivity(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.clk.now = f.start.Add(3000 * time.Second)
	f.record(t, events.WorkerPhase, map[string]any{"phase": "deploy"}, events.ActorWorker)

	f.assertHeld(t, f.reapAt(t, 3601*time.Second), "quiet 601s so far")

	f.assertExpired(t, f.reapAt(t, 6600*time.Second), "3600")
}

// S11: an unreadable root with a silent pane still ends the hold.
func TestReapHoldEndsForAnUnreadableMoleculeOnceTheBudgetIsSpent(t *testing.T) {
	f := newMoleculeReapFixture(t, 0)
	f.fake.ShowErrors = map[string]error{lcMoleculeRoot: errs.Beadsf("%s: database is locked", lcMoleculeRoot)}

	f.assertExpired(t, f.reapAt(t, 3600*time.Second), "3600", "could not read")
}

// S12: LEFT OPEN at the scheduler: an exhausted run whose bead is not closed
// is not reapable, so reap touches neither its pane nor its worktree.
func TestReapLeavesAnExhaustedRunWithAnOpenBeadAlone(t *testing.T) {
	s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
	cfg.Worktree.RemoveOnArchive = true
	s.Config = cfg
	rec := &process.RecordingRunner{}
	s.Runner = rec
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	wt := t.TempDir()
	for _, e := range []struct {
		run, event string
		data       map[string]any
	}{
		{lcRunID, events.RunWorktreeReady, map[string]any{"path": wt, "branch": lcRunID}},
		{config.SchedulerRunID, events.MoleculePoured, map[string]any{
			"root": lcMoleculeRoot, "beads": []any{lcMoleculeRoot + ".a"}, "poured_by": lcRunID}},
		{lcRunID, events.RunExhausted, map[string]any{"reason": "spawn-budget"}},
	} {
		if _, err := st.Record(e.run, e.event, e.data, events.ActorScheduler); err != nil {
			t.Fatalf("seed %s: %v", e.event, err)
		}
	}
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if got := board.Reapable(); len(got) != 0 {
		t.Fatalf("Reapable() = %+v, want none for an exhausted run whose bead is open", got)
	}
	report := &TickReport{Domain: "rust"}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}

	if len(report.Actions) != 0 || len(report.Errors) != 0 || len(rec.Calls) != 0 {
		t.Errorf("reap acted on an exhausted run: %+v %v %v", report.Actions, report.Errors, rec.Calls)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Errorf("the exhausted run's worktree is gone: %v", err)
	}
	if lifecyclePaneGone(t, s, lcPaneID) {
		t.Error("the exhausted run's pane was released")
	}
}

// The guard walks every declared root, not just the first: a run whose first
// root is closed and a later one is not (open, or unreadable) is still held,
// and its worktree still kept, until every root is satisfied.

// newMultiRootFixture declares a second molecule after lcMoleculeRoot, closes
// the first and leaves the second to the test.
func newMultiRootFixture(t *testing.T) *moleculeReapFixture {
	t.Helper()
	f := newMoleculeReapFixture(t, 0)
	f.declareMolecule(t, lcSecondMoleculeRoot)
	f.fake.Statuses[lcMoleculeRoot] = beads.StatusClosed
	return f
}

const lcSecondMoleculeRoot = "tevel-mol-x2"

func TestReapHoldsWhileALaterDeclaredRootIsOpen(t *testing.T) {
	f := newMultiRootFixture(t)

	f.assertHeld(t, f.reapAt(t, 0), "bd shows it open")
}

func TestReapHoldsWhileALaterDeclaredRootIsUnreadable(t *testing.T) {
	f := newMultiRootFixture(t)
	f.fake.ShowErrors = map[string]error{lcSecondMoleculeRoot: errs.Beadsf("%s: database is locked", lcSecondMoleculeRoot)}

	f.assertHeld(t, f.reapAt(t, 0), "could not read")
}

func TestReapRemovesTheWorktreeWhenTheFirstRootIsClosedAndTheSecondWasBurned(t *testing.T) {
	f := newMultiRootFixture(t)
	f.fake.ShowErrors = map[string]error{lcSecondMoleculeRoot: burnedRoot(lcSecondMoleculeRoot)}
	f.record(t, events.RunLost, map[string]any{"reason": "its pane is gone"}, events.ActorScheduler)

	report := f.reapAt(t, 0)

	f.assertWorktreeRemoved(t, report)
}

func TestReapHoldExpiryNamesTheLaterOpenRoot(t *testing.T) {
	f := newMultiRootFixture(t)

	at := f.reapAt(t, 3600*time.Second)

	f.assertExpired(t, at, "3600")
	if got := f.archivedReaped(t, at).Data["open_molecule"]; got != lcSecondMoleculeRoot {
		t.Errorf("run.reaped open_molecule = %v, want %s", got, lcSecondMoleculeRoot)
	}
}

func TestReapKeepsTheWorktreeWhileALaterDeclaredRootIsNotSatisfied(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *moleculeReapFixture)
		why   string
	}{
		{"open", func(*moleculeReapFixture) {}, "bd shows it open"},
		{"unreadable", func(f *moleculeReapFixture) {
			f.fake.ShowErrors = map[string]error{lcSecondMoleculeRoot: errs.Beadsf("%s: database is locked", lcSecondMoleculeRoot)}
		}, "could not read"},
	} {
		for _, run := range []struct {
			name  string
			event string
			data  map[string]any
			actor string
		}{
			{"finished", events.WorkerCompleted, map[string]any{"reason": "done"}, events.ActorWorker},
			{"lost", events.RunLost, map[string]any{"reason": "its pane is gone"}, events.ActorScheduler},
		} {
			t.Run(tc.name+" "+run.name, func(t *testing.T) {
				f := newMultiRootFixture(t)
				tc.setup(f)
				f.record(t, run.event, run.data, run.actor)

				report := f.reapAt(t, 0)

				if moleculeAction(report, "archived") == nil {
					t.Errorf("report.Actions = %+v, want the run archived", report.Actions)
				}
				f.assertKept(t, report, tc.why)
			})
		}
	}
}

func TestReapRemovesTheWorktreeOnlyOnceEveryDeclaredRootIsClosed(t *testing.T) {
	f := newMultiRootFixture(t)
	f.rec.Register([]string{"git", "-C", f.cfg.RepoRoot, "worktree", "remove"}, "", 0)

	f.assertHeld(t, f.reapAt(t, 0))

	f.fake.Statuses[lcSecondMoleculeRoot] = beads.StatusClosed
	report := f.reapAt(t, 0)

	for _, want := range []string{"pane-released", "worktree-removed", "archived"} {
		if moleculeAction(report, want) == nil {
			t.Errorf("report.Actions = %+v, missing %q", report.Actions, want)
		}
	}
	if f.removeCalls() != 1 {
		t.Errorf("remove calls = %d, want 1: %v", f.removeCalls(), f.rec.Calls)
	}
}
