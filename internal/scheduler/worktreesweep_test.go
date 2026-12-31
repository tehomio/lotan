package scheduler

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worktreesweep"
)

// Rows for phase 10.5, the worktree sweep. The sweeper is a fake that
// records its calls and answers with a canned report, so nothing here runs
// git; only the Stranded rows at the end use the real sweeper and real git.

// fakeSweeper is a WorktreeSweeper recording how often it was applied and
// answering with a canned report or error. onApply, when set, runs inside
// each Apply, so a row can observe the world at the moment of the call.
type fakeSweeper struct {
	calls   int
	report  worktreesweep.Report
	err     error
	onApply func()
}

func (f *fakeSweeper) Apply() (worktreesweep.Report, error) {
	f.calls++
	if f.onApply != nil {
		f.onApply()
	}
	return f.report, f.err
}

// sweepContext is the fleet context the sweep rows tick with: the same
// headless shape the lifecycle fixture's worker tab belongs to.
func sweepContext() *FleetContext {
	return &FleetContext{Domain: "rust", TabBase: "Agentic"}
}

func sweepTick(t *testing.T, s *Scheduler) TickReport {
	t.Helper()
	report, err := s.Tick(sweepContext(), nil)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	return report
}

// sweepActions are the report's worktree-removed and worktree-kept lines, in
// order, as "kind|run|detail".
func sweepActions(report TickReport) []string {
	var got []string
	for _, a := range report.Actions {
		if a.Kind == worktreeRemovedKind || a.Kind == worktreeKeptKind {
			got = append(got, a.Kind+"|"+a.RunID+"|"+a.Detail)
		}
	}
	return got
}

func sweepErrors(report TickReport) []string {
	var got []string
	for _, e := range report.Errors {
		if strings.Contains(e, "worktree sweep") {
			got = append(got, e)
		}
	}
	return got
}

func TestWorktreeSweepNilSweeperLeavesTheTickUnchanged(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	if s.Sweeper != nil {
		t.Fatalf("fixture: Sweeper = %v, want nil", s.Sweeper)
	}
	report := sweepTick(t, s)
	if got := sweepActions(report); len(got) != 0 {
		t.Errorf("sweep actions = %v, want none", got)
	}
	if got := sweepErrors(report); len(got) != 0 {
		t.Errorf("sweep errors = %v, want none", got)
	}
	if !s.lastWorktreeSweep.IsZero() {
		t.Errorf("lastWorktreeSweep = %v, want zero with no Sweeper", s.lastWorktreeSweep)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Loop worktree sweep reports every removal and keep
func TestWorktreeSweepDisabledNeverApplies(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	fake := &fakeSweeper{report: worktreesweep.Report{Entries: []worktreesweep.Entry{{Path: "/p", Outcome: worktreesweep.OutcomeRemoved}}}}
	s.Sweeper = fake
	s.Config.Worktree.SweepEnabled = false

	report := sweepTick(t, s)

	if fake.calls != 0 {
		t.Errorf("Apply called %d times with sweep_enabled=false, want 0", fake.calls)
	}
	if got := sweepActions(report); len(got) != 0 {
		t.Errorf("sweep actions = %v, want none", got)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Loop worktree sweep reports every removal and keep
func TestWorktreeSweepMapsEveryEntryToOneLine(t *testing.T) {
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	fake := &fakeSweeper{report: worktreesweep.Report{Entries: []worktreesweep.Entry{
		{
			Kind: worktreesweep.KindSchedulerTree, Path: "/w/a", RunID: "run-a", BeadID: "bead-a",
			Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonMerged, Detail: "its tip is in origin/main",
			Outcome: worktreesweep.OutcomeRemoved,
		},
		{
			Kind: worktreesweep.KindSchedulerTree, Path: "/w/b", BeadID: "bead-b", Branch: "sched/b",
			Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonSavedAfterGrace, Detail: "closed 9 days ago",
			Outcome: worktreesweep.OutcomeRemoved, SavedRef: "refs/shachar/reaped/sched/b", SavedHash: "abc123",
		},
		{
			Kind: worktreesweep.KindHiddenRef, Path: "refs/shachar/reaped/sched/old",
			Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonRefExpired, Detail: "older than 30 days",
			Outcome: worktreesweep.OutcomeRemoved,
		},
		{
			Kind: worktreesweep.KindWorkflowTree, Path: "/w/c", RunID: "run-c",
			Verdict: worktreesweep.VerdictKeep, Reason: worktreesweep.ReasonBeadOpen, Detail: "bead-c is still open",
			Outcome: worktreesweep.OutcomeKept,
		},
		{
			Kind: worktreesweep.KindSchedulerTree, Path: "/w/d", RunID: "run-d",
			Verdict: worktreesweep.VerdictKeep, Reason: worktreesweep.ReasonGracePending, Detail: "grace runs to Friday",
		},
		{
			Kind: worktreesweep.KindUnmappedDir, Path: "/w/e",
			Verdict: worktreesweep.VerdictReport, Reason: worktreesweep.ReasonUnmapped, Detail: "no run names it",
		},
		{
			Kind: worktreesweep.KindUnmappedDir, Path: "/w/f", BeadID: "bead-f",
			Verdict: worktreesweep.VerdictReport, Reason: worktreesweep.ReasonBeadNotFound, Detail: "bd has no such bead",
			Outcome: worktreesweep.OutcomeKept,
		},
		{
			Kind: worktreesweep.KindSchedulerTree, Path: "/w/g", RunID: "run-g",
			Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonMerged, Detail: "merged",
			Outcome: worktreesweep.OutcomeFailed, Err: "git worktree move: locked",
		},
		{
			// A reap verdict nothing acted on (a Plan entry) says nothing.
			Kind: worktreesweep.KindSchedulerTree, Path: "/w/h", RunID: "run-h",
			Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonMerged, Detail: "merged",
		},
	}}}
	s.Sweeper = fake

	report := sweepTick(t, s)

	if fake.calls != 1 {
		t.Fatalf("Apply called %d times, want 1", fake.calls)
	}
	wantActions := []string{
		"worktree-removed|run-a|/w/a (merged): its tip is in origin/main",
		"worktree-removed|bead-b|/w/b (saved-after-grace): closed 9 days ago saved as refs/shachar/reaped/sched/b at abc123",
		"worktree-removed|hidden-ref|refs/shachar/reaped/sched/old (ref-expired): older than 30 days",
		"worktree-kept|run-c|/w/c kept (bead-open): bead-c is still open",
		"worktree-kept|run-d|/w/d kept (grace-pending): grace runs to Friday",
		"worktree-kept|unmapped-dir|/w/e reported only (unmapped): no run names it",
		"worktree-kept|bead-f|/w/f reported only (bead-not-found): bd has no such bead",
	}
	got := sweepActions(report)
	if strings.Join(got, "\n") != strings.Join(wantActions, "\n") {
		t.Errorf("sweep actions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantActions, "\n"))
	}
	wantErrors := []string{"run-g: worktree sweep failed on /w/g: git worktree move: locked"}
	if gotErrors := sweepErrors(report); strings.Join(gotErrors, "\n") != strings.Join(wantErrors, "\n") {
		t.Errorf("sweep errors = %q, want %q", gotErrors, wantErrors)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Loop worktree sweep reports every removal and keep
func TestWorktreeSweepAnApplyErrorIsOneReportErrorAndTheTickGoesOn(t *testing.T) {
	s, _, st, clk := newLifecycleScheduler(t, beads.NewFake())
	// A reapable run proves the phases after the sweep still ran.
	reapableRun(t, s, st, clk)
	s.Sweeper = &fakeSweeper{err: errors.New("git is broken")}

	report, err := s.Tick(sweepContext(), nil)
	if err != nil {
		t.Fatalf("Tick returned %v, want the sweep error kept in the report", err)
	}
	want := "worktree sweep could not run: git is broken"
	got := sweepErrors(report)
	if len(got) != 1 || got[0] != want {
		t.Errorf("sweep errors = %q, want exactly %q", got, want)
	}
	if !hasAction(report, "archived") {
		t.Errorf("report.Actions = %v, want reap's archived action alongside the sweep error", report.Actions)
	}
}

func TestWorktreeSweepRunsOncePerInterval(t *testing.T) {
	s, _, _, clk := newLifecycleScheduler(t, beads.NewFake())
	fake := &fakeSweeper{}
	s.Sweeper = fake

	sweepTick(t, s)
	if fake.calls != 1 {
		t.Fatalf("first tick: Apply called %d times, want 1 (a fresh Scheduler sweeps at once)", fake.calls)
	}
	sweepTick(t, s)
	if fake.calls != 1 {
		t.Errorf("second tick at the same clock: Apply called %d times, want still 1", fake.calls)
	}
	clk.now = clk.now.Add(worktreeSweepInterval - time.Second)
	sweepTick(t, s)
	if fake.calls != 1 {
		t.Errorf("one second short of the interval: Apply called %d times, want still 1", fake.calls)
	}
	clk.now = clk.now.Add(time.Second)
	sweepTick(t, s)
	if fake.calls != 2 {
		t.Errorf("after the interval: Apply called %d times, want 2", fake.calls)
	}
}

func TestWorktreeSweepAFailedPassWaitsOneIntervalToo(t *testing.T) {
	s, _, _, clk := newLifecycleScheduler(t, beads.NewFake())
	fake := &fakeSweeper{err: errors.New("git is broken")}
	s.Sweeper = fake

	sweepTick(t, s)
	sweepTick(t, s)
	if fake.calls != 1 {
		t.Errorf("Apply called %d times across two ticks at one clock, want 1: a pass that could not run waits", fake.calls)
	}
	clk.now = clk.now.Add(worktreeSweepInterval)
	sweepTick(t, s)
	if fake.calls != 2 {
		t.Errorf("Apply called %d times after the interval, want 2", fake.calls)
	}
}

// reapableRun seeds lcRunID as a run whose bead is closed and whose pane is
// live, with a scripted `git worktree remove`, as
// TestLifecycleReapClosesTheRunEndToEnd does, so a full Tick reaps it. It
// returns the run's worktree path.
func reapableRun(t *testing.T, s *Scheduler, st *store.Store, clk *lifecycleClock) string {
	t.Helper()
	rec := &process.RecordingRunner{}
	rec.Register([]string{"git", "-C", s.Config.RepoRoot, "worktree", "remove"}, "", 0)
	s.Runner = rec
	lifecycleSpawnRun(t, st, lcRunID, lcBeadID, lcPaneID)
	tree := t.TempDir()
	if _, err := st.Record(lcRunID, events.RunWorktreeReady,
		map[string]any{"path": tree, "branch": lcRunID}, events.ActorScheduler); err != nil {
		t.Fatalf("seed worktree: %v", err)
	}
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatalf("seed bead-closed: %v", err)
	}
	clk.now = clk.now.Add(200 * time.Second)
	return tree
}

func TestWorktreeSweepRunsAfterReap(t *testing.T) {
	s, cfg, st, clk := newLifecycleScheduler(t, beads.NewFake())
	reapableRun(t, s, st, clk)
	var archivedAtApply, liveAtApply bool
	var kindsAtApply []string
	s.Sweeper = &fakeSweeper{onApply: func() {
		archivedAtApply = !lifecycleRunDirExists(t, cfg, lcRunID) && lcCount(t, cfg, st, lcRunID, events.RunArchived) == 1
		liveAtApply = lifecycleRunDirExists(t, cfg, lcRunID)
		for _, a := range s.tickWorking.Actions {
			kindsAtApply = append(kindsAtApply, a.Kind)
		}
	}}

	report := sweepTick(t, s)

	if s.Sweeper.(*fakeSweeper).calls != 1 {
		t.Fatalf("Apply called %d times, want 1", s.Sweeper.(*fakeSweeper).calls)
	}
	if liveAtApply || !archivedAtApply {
		t.Errorf("at Apply the run was archived=%v, still under runs/=%v; the sweep must run after reap", archivedAtApply, liveAtApply)
	}
	if !slices.Contains(kindsAtApply, "archived") {
		t.Errorf("actions at Apply = %v, want reap's archived action already reported", kindsAtApply)
	}
	if !hasAction(report, "archived") {
		t.Errorf("report.Actions = %v, want the run reaped", report.Actions)
	}
}

// -- the real sweeper, real git ----------------------------------------

// sweepGit runs one git command in dir and returns its trimmed stdout.
func sweepGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	result, err := process.Default.Run(append([]string{"git", "-C", dir}, args...), process.Options{})
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(result.Stdout)
}

// isolateSweepGit keeps the operator's git configuration and any hook
// environment away from the fixture repository.
func isolateSweepGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, v := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_PREFIX",
		"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
		"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
	} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Fatalf("unsetenv %s: %v", v, err)
		}
	}
}

// strandedFixture is a lifecycle scheduler whose primary checkout is a real
// repository (origin/main at its one commit) and whose sweeper is the real
// one, over that checkout, the scheduler's own store and a fake bead tracker.
type strandedFixture struct {
	s     *Scheduler
	st    *store.Store
	clk   *lifecycleClock
	beads *beads.Fake
	repo  string
	proc  string
}

func newStrandedFixture(t *testing.T) *strandedFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	isolateSweepGit(t)
	bd := beads.NewFake()
	s, cfg, st, clk := newLifecycleScheduler(t, bd)
	repo, err := filepath.EvalSymlinks(cfg.RepoRoot)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	s.Config.RepoRoot = repo
	// Nothing here may reach the network or the tracker: no fetch, no interval commit.
	s.Config.Refresh.Enabled = false
	s.Config.Tracker.CommitIntervalSeconds = 0
	s.Config.Worktree.SweepEnabled = true

	sweepGit(t, filepath.Dir(repo), "init", "-q", "-b", "main", repo)
	sweepGit(t, repo, "config", "user.name", "fixture")
	sweepGit(t, repo, "config", "user.email", "fixture@example.com")
	sweepGit(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write tracked.txt: %v", err)
	}
	sweepGit(t, repo, "add", "tracked.txt")
	sweepGit(t, repo, "commit", "-q", "-m", "base")
	sweepGit(t, repo, "remote", "add", "origin", "https://github.com/tehomio/tevel.git")
	sweepGit(t, repo, "update-ref", "refs/remotes/origin/main", sweepGit(t, repo, "rev-parse", "HEAD"))

	proc := t.TempDir()
	s.Sweeper = worktreesweep.New(worktreesweep.Deps{
		Config: &s.Config, Store: st, Beads: bd, Runner: process.Default, Clock: s.Clock, ProcRoot: proc,
	})
	return &strandedFixture{s: s, st: st, clk: clk, beads: bd, repo: repo, proc: proc}
}

// strandedTree adds a clean sibling worktree on a new branch at origin/main
// and archives, without a run.reaped, a run of bead that was released on it
// with the given release payload — the shape the dead-worker release and the
// usage-throttle handoff leave behind (both archive the run and keep the
// tree). It returns the tree's path.
func (f *strandedFixture) strandedTree(t *testing.T, slug, bead string, released map[string]any) string {
	t.Helper()
	runID := "run-" + slug
	tree := filepath.Join(filepath.Dir(f.repo), "lotan-"+slug)
	branch := "sched/" + slug
	sweepGit(t, f.repo, "worktree", "add", "-q", "-b", branch, tree, "main")
	for _, r := range []struct {
		kind string
		data map[string]any
	}{
		{events.RunClaimed, map[string]any{"bead": bead}},
		{events.RunWorktreeReady, map[string]any{"path": tree, "branch": branch}},
		{events.RunReleased, released},
	} {
		if _, err := f.st.Record(runID, r.kind, r.data, events.ActorScheduler); err != nil {
			t.Fatalf("record %s: %v", r.kind, err)
		}
	}
	if _, err := f.s.archiveRun(runID, &TickReport{}, nil); err != nil {
		t.Fatalf("archiveRun: %v", err)
	}
	f.beads.Statuses[bead] = beads.StatusOpen
	return tree
}

// TestStrandedArchivedRunsAreSweptThroughTheLoop is the end-to-end row for
// the two archive paths that keep a tree: a bead that is still open keeps
// its tree through the tick's sweep, and once it closes the next sweep
// removes it.
// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Loop worktree sweep reports every removal and keep
func TestStrandedArchivedRunsAreSweptThroughTheLoop(t *testing.T) {
	f := newStrandedFixture(t)
	dead := f.strandedTree(t, "dead", "tevel-dead",
		map[string]any{"reason": "dead worker: pane gone and no wrapper alive"})
	throttled := f.strandedTree(t, "throttled", "tevel-throttled",
		map[string]any{"reason": "usage throttle handoff at 97% (level hard)", handoffPaneKey: "%7"})
	trees := map[string]string{"run-dead": dead, "run-throttled": throttled}

	assertStrandedTreesKept(t, sweepTick(t, f.s), trees)

	closedAt := f.clk.now.Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	for _, bead := range []string{"tevel-dead", "tevel-throttled"} {
		f.beads.Statuses[bead] = beads.StatusClosed
		f.beads.Records[bead] = beads.Record{ID: bead, ClosedAt: closedAt}
	}
	f.clk.now = f.clk.now.Add(worktreeSweepInterval)

	assertStrandedTreesRemoved(t, sweepTick(t, f.s), trees)
}

func assertStrandedTreesKept(t *testing.T, report TickReport, trees map[string]string) {
	t.Helper()
	for runID, tree := range trees {
		if !slices.ContainsFunc(sweepActions(report), func(a string) bool {
			return strings.HasPrefix(a, "worktree-kept|"+runID+"|") && strings.Contains(a, tree) && strings.Contains(a, "(bead-open)")
		}) {
			t.Errorf("sweep actions = %v, want %s reported kept (bead-open) for %s", sweepActions(report), tree, runID)
		}
		if _, err := os.Stat(tree); err != nil {
			t.Errorf("%s is gone while its bead is open: %v", tree, err)
		}
	}
	if got := sweepErrors(report); len(got) != 0 {
		t.Errorf("sweep errors = %v, want none", got)
	}
	if slices.ContainsFunc(sweepActions(report), func(a string) bool { return strings.HasPrefix(a, worktreeRemovedKind) }) {
		t.Errorf("sweep actions = %v, want no removal while the beads are open", sweepActions(report))
	}
}

func assertStrandedTreesRemoved(t *testing.T, report TickReport, trees map[string]string) {
	t.Helper()
	for runID, tree := range trees {
		if !slices.ContainsFunc(sweepActions(report), func(a string) bool {
			return strings.HasPrefix(a, "worktree-removed|"+runID+"|"+tree)
		}) {
			t.Errorf("sweep actions = %v, want %s reported removed for %s", sweepActions(report), tree, runID)
		}
		if _, err := os.Stat(tree); !os.IsNotExist(err) {
			t.Errorf("%s still exists after its bead closed (stat error %v)", tree, err)
		}
	}
	if got := sweepErrors(report); len(got) != 0 {
		t.Errorf("sweep errors = %v, want none", got)
	}
}

// A process whose cwd is unknown must keep a closed run's tree through the loop.
func TestStrandedArchivedRunIsKeptWhenCwdUnknown(t *testing.T) {
	f := newStrandedFixture(t)
	tree := f.strandedTree(t, "unknown", "tevel-unknown", map[string]any{"reason": "dead worker"})
	f.beads.Statuses["tevel-unknown"] = beads.StatusClosed
	f.beads.Records["tevel-unknown"] = beads.Record{ID: "tevel-unknown", ClosedAt: f.clk.now.Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)}
	pid := filepath.Join(f.proc, "123")
	if err := os.Mkdir(pid, 0o755); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("State:\tS (sleeping)\nUid:\t%d\t%d\t%d\t%d\n", os.Getuid(), os.Getuid(), os.Getuid(), os.Getuid())
	if err := os.WriteFile(filepath.Join(pid, "status"), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
	report := sweepTick(t, f.s)
	if !slices.ContainsFunc(sweepActions(report), func(a string) bool {
		return strings.HasPrefix(a, "worktree-kept|run-unknown|") && strings.Contains(a, "(in-use)") && strings.Contains(a, "could not be read")
	}) {
		t.Errorf("sweep actions = %v, want unknown cwd kept in-use", sweepActions(report))
	}
	if _, err := os.Stat(tree); err != nil {
		t.Errorf("tree not retained: %v", err)
	}
	if got := sweepErrors(report); len(got) != 0 {
		t.Errorf("sweep errors = %v, want none", got)
	}
}
