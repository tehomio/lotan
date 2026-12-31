package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/testutil"
	"github.com/tehomio/lotan/internal/worktreesweep"
)

// fakeWorktreeSweeper stands in for worktreesweep.Sweeper behind the
// command's own interface.
type fakeWorktreeSweeper struct {
	plan, apply           worktreesweep.Report
	planErr, applyErr     error
	planCalls, applyCalls int
}

func (f *fakeWorktreeSweeper) Plan() (worktreesweep.Report, error) {
	f.planCalls++
	return f.plan, f.planErr
}

func (f *fakeWorktreeSweeper) Apply() (worktreesweep.Report, error) {
	f.applyCalls++
	return f.apply, f.applyErr
}

// swapWorktreeSweeper installs fake behind newWorktreeSweeper, records the
// Deps it was built with, and restores the seam when the test ends.
func swapWorktreeSweeper(t *testing.T, fake *fakeWorktreeSweeper) *worktreesweep.Deps {
	t.Helper()
	previous := newWorktreeSweeper
	t.Cleanup(func() { newWorktreeSweeper = previous })
	var got worktreesweep.Deps
	newWorktreeSweeper = func(deps worktreesweep.Deps) worktreeSweeper {
		got = deps
		return fake
	}
	return &got
}

func worktreesPlanReport() worktreesweep.Report {
	return worktreesweep.Report{Entries: []worktreesweep.Entry{
		{Kind: worktreesweep.KindGoalDir, Path: "/w/goal-1", BeadID: "tevel-g1", Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonGoalClosed, Detail: "the goal bead is closed"},
		{Kind: worktreesweep.KindHiddenRef, Path: "refs/shachar/reaped/old", Head: "abc123", Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonRefExpired, Detail: "older than the retention"},
		{Kind: worktreesweep.KindScratch, Path: "/w/scratch", Verdict: worktreesweep.VerdictKeep, Reason: worktreesweep.ReasonScratchFresh, Detail: "modified recently"},
		{Kind: worktreesweep.KindSchedulerTree, Path: "/w/tevel-sched-a", BeadID: "tevel-a", RunID: "run-a", Branch: "sched/a", Head: "def456", Verdict: worktreesweep.VerdictKeep, Reason: worktreesweep.ReasonLiveRun, Detail: "a run is live"},
		{Kind: worktreesweep.KindUnmappedDir, Path: "/w/stray", Verdict: worktreesweep.VerdictReport, Reason: worktreesweep.ReasonUnmapped, Detail: "no bead owns this directory"},
		{Kind: worktreesweep.KindWorkflowTree, Path: "/w/wf", BeadID: "tevel-wf", Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonMerged, Detail: "merged into main"},
	}}
}

func worktreesApplyReport() worktreesweep.Report {
	return worktreesweep.Report{Entries: []worktreesweep.Entry{
		{Kind: worktreesweep.KindSchedulerTree, Path: "/w/tevel-sched-a", BeadID: "tevel-a", Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonMerged, Detail: "merged into main", Outcome: worktreesweep.OutcomeRemoved},
		{Kind: worktreesweep.KindSchedulerTree, Path: "/w/tevel-sched-b", BeadID: "tevel-b", Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonSavedAfterGrace, Detail: "unmerged work saved first", Outcome: worktreesweep.OutcomeKept, SavedRef: "refs/shachar/reaped/tevel-b", SavedHash: "0123abc"},
		{Kind: worktreesweep.KindScratch, Path: "/w/scratch", Verdict: worktreesweep.VerdictKeep, Reason: worktreesweep.ReasonScratchFresh, Detail: "modified recently", Outcome: worktreesweep.OutcomeKept},
		{Kind: worktreesweep.KindGoalDir, Path: "/w/goal-1", Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonEmptyDir, Detail: "no trees inside", Outcome: worktreesweep.OutcomeFailed, Err: "permission denied"},
	}}
}

// worktreesRepoArgs is a temp repo with a minimal scheduler.toml and the
// global options that point at it.
func worktreesRepoArgs(t *testing.T, schedulerTOML string) (repo string, globals []string) {
	t.Helper()
	isolateEnvironment(t)
	repo = writeTempRepo(t, schedulerTOML)
	return repo, []string{"--repo", repo, "--state-dir", t.TempDir()}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#lotan worktrees lists and applies the worktree sweep
func TestWorktreesCallsPlanOrApply(t *testing.T) {
	_, globals := worktreesRepoArgs(t, minimalSchedulerTOML)
	fake := &fakeWorktreeSweeper{}
	swapWorktreeSweeper(t, fake)
	if code, _, errs := runCapture(t, append(globals, "worktrees")...); code != exitOK {
		t.Fatalf("worktrees code = %d, stderr %q", code, errs)
	}
	if fake.planCalls != 1 || fake.applyCalls != 0 {
		t.Fatalf("no flag: Plan %d, Apply %d calls; want 1, 0", fake.planCalls, fake.applyCalls)
	}
	if code, _, errs := runCapture(t, append(globals, "worktrees", "--apply")...); code != exitOK {
		t.Fatalf("worktrees --apply code = %d, stderr %q", code, errs)
	}
	if fake.planCalls != 1 || fake.applyCalls != 1 {
		t.Fatalf("--apply: Plan %d, Apply %d calls; want 1, 1", fake.planCalls, fake.applyCalls)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#lotan worktrees lists and applies the worktree sweep
func TestWorktreesGolden(t *testing.T) {
	_, globals := worktreesRepoArgs(t, minimalSchedulerTOML)
	fake := &fakeWorktreeSweeper{plan: worktreesPlanReport(), apply: worktreesApplyReport()}
	swapWorktreeSweeper(t, fake)
	cases := []struct {
		name string
		argv []string
		code int
	}{
		{"plan-text", []string{"worktrees"}, exitOK},
		{"apply-text", []string{"worktrees", "--apply"}, exitError},
		{"plan-json", []string{"--json", "worktrees"}, exitOK},
		{"apply-json", []string{"--json", "worktrees", "--apply"}, exitError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errs := runCapture(t, append(append([]string{}, globals...), tc.argv...)...)
			if code != tc.code || errs != "" {
				t.Fatalf("code = %d (want %d), stderr %q", code, tc.code, errs)
			}
			testutil.Golden(t, "testdata/golden/TestWorktreesGolden/"+tc.name+".golden", []byte(out))
		})
	}
	t.Run("empty report", func(t *testing.T) {
		swapWorktreeSweeper(t, &fakeWorktreeSweeper{})
		code, out, _ := runCapture(t, append(append([]string{}, globals...), "worktrees")...)
		if code != exitOK || out != "0 entries\n" {
			t.Fatalf("code = %d, stdout %q; want 0, the summary only", code, out)
		}
		_, out, _ = runCapture(t, append(append([]string{}, globals...), "--json", "worktrees")...)
		if !strings.Contains(out, `"entries": []`) || strings.Contains(out, "null") {
			t.Fatalf("empty JSON = %q, want an empty entries list", out)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#lotan worktrees lists and applies the worktree sweep
func TestWorktreesExitCodes(t *testing.T) {
	_, globals := worktreesRepoArgs(t, minimalSchedulerTOML)
	boom := errors.New("cannot list candidates")
	cases := []struct {
		name   string
		fake   *fakeWorktreeSweeper
		argv   []string
		code   int
		stderr string
	}{
		{"plan ok", &fakeWorktreeSweeper{plan: worktreesPlanReport()}, []string{"worktrees"}, exitOK, ""},
		{"apply with a failed entry", &fakeWorktreeSweeper{apply: worktreesApplyReport()}, []string{"worktrees", "--apply"}, exitError, ""},
		{"plan error", &fakeWorktreeSweeper{planErr: boom}, []string{"worktrees"}, exitError, "lotan: worktrees: cannot list candidates\n"},
		{"apply error", &fakeWorktreeSweeper{applyErr: boom}, []string{"worktrees", "--apply"}, exitError, "lotan: worktrees: cannot list candidates\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			swapWorktreeSweeper(t, tc.fake)
			code, out, errs := runCapture(t, append(append([]string{}, globals...), tc.argv...)...)
			if code != tc.code || errs != tc.stderr {
				t.Fatalf("code = %d (want %d), stderr %q (want %q)", code, tc.code, errs, tc.stderr)
			}
			if tc.stderr != "" && out != "" {
				t.Fatalf("stdout = %q, want empty when the sweep could not run", out)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#lotan worktrees lists and applies the worktree sweep
func TestWorktreesDepsAndSweepEnabled(t *testing.T) {
	repo, globals := worktreesRepoArgs(t, minimalSchedulerTOML+"\n[worktree]\nsweep_enabled = false\n")
	fake := &fakeWorktreeSweeper{}
	deps := swapWorktreeSweeper(t, fake)
	if code, _, errs := runCapture(t, append(globals, "worktrees")...); code != exitOK {
		t.Fatalf("code = %d, stderr %q", code, errs)
	}
	if deps.Config == nil || deps.Config.RepoRoot != repo {
		t.Fatalf("Deps.Config = %+v, want RepoRoot %q", deps.Config, repo)
	}
	if deps.Config.Worktree.SweepEnabled {
		t.Fatal("the temp config should set sweep_enabled = false")
	}
	if deps.Store == nil || deps.Beads == nil {
		t.Fatalf("Deps = %+v, want a Store and a Beads client", deps)
	}
	if deps.Runner != nil || deps.Clock != nil {
		t.Fatalf("Deps = %+v, want nil Runner and Clock (package defaults)", deps)
	}
	if fake.planCalls != 1 {
		t.Fatalf("Plan calls = %d, want 1: sweep_enabled = false must not stop the command", fake.planCalls)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#lotan worktrees lists and applies the worktree sweep
func TestWorktreesNeedsNoMultiplexer(t *testing.T) {
	_, globals := worktreesRepoArgs(t, minimalSchedulerTOML)
	for _, name := range []string{"ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID", "TMUX", "HERDR_ENV", "TEVEL_SCHEDULER_SESSION", "TEVEL_SCHEDULER_MULTIPLEXER"} {
		t.Setenv(name, "")
	}
	fake := &fakeWorktreeSweeper{plan: worktreesPlanReport()}
	swapWorktreeSweeper(t, fake)
	var stdout, stderr bytes.Buffer
	if code := run(append(globals, "worktrees"), &stdout, &stderr); code != exitOK {
		t.Fatalf("code = %d, stderr %q", code, stderr.String())
	}
	if fake.planCalls != 1 {
		t.Fatalf("Plan calls = %d, want 1", fake.planCalls)
	}
}
