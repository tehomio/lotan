package refresh

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
)

// testNow is the fixed clock the refresh tests share.
var testNow = time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

// -- test doubles and fixtures ----------------------------------------------

// scriptedGit is a scripted git that answers by SUBCOMMAND rather than by
// argv prefix. A prefix-matching
// fake (process.RecordingRunner) cannot tell "rev-list" from "status" apart,
// since every call here begins with the same "git -C <path>".
//
// Some answers touch the real filesystem (the in-progress marker), because
// production code (inProgress) checks that with os.Stat rather than asking
// the runner.
type scriptedGit struct {
	behind          int
	published       bool
	dirty           bool
	headBranch      string
	hasLocalCommits bool
	writeFails      bool
	startsRebase    bool
	// mergeLeavesMarker makes a failed `merge --ff-only` leave an
	// in-progress marker behind too, the way a failed `rebase` does when
	// startsRebase is set. Real git's ff-only merge never does this — a
	// merge that cannot fast-forward refuses before touching anything — but
	// a fixture needs to say so anyway to prove unwind's `t.Primary ||`
	// guard is doing something: without a marker present on a failed
	// primary write, `t.Primary` and `inProgress(t, r) == ""` agree on every
	// case the rest of the suite exercises, so deleting `t.Primary ||`
	// would pass unnoticed.
	mergeLeavesMarker bool
	revListFails      bool
	revListOut        string // when set, rev-list prints this verbatim instead of strconv.Itoa(behind)
	statusFails       bool
	abortFails        bool
	// writeStderr is what a failed rebase or merge prints on stderr.
	writeStderr string
	// writeNoOp makes a `rebase`/`merge` exit 0 WITHOUT moving HEAD — real
	// git's answer under a dangling rebase-merge link (tevel-lb017). Every
	// other successful write moves HEAD from headBefore to headAfter.
	writeNoOp bool
	moved     bool

	calls [][]string
}

func newScriptedGit() *scriptedGit {
	return &scriptedGit{headBranch: "sched/a1", startsRebase: true}
}

func (g *scriptedGit) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	call := append([]string(nil), argv...)
	g.calls = append(g.calls, call)

	verb := ""
	switch {
	case len(argv) > 3:
		verb = argv[3]
	case len(argv) > 0:
		verb = argv[len(argv)-1]
	}

	code, out, errOut := 0, "", ""
	switch {
	case verb == "rev-list":
		if g.revListFails {
			code = 1
		} else {
			out = strconv.Itoa(g.behind)
			if g.revListOut != "" {
				out = g.revListOut
			}
		}
	case verb == "rev-parse" && argvContains(argv, "--verify"):
		if !g.published {
			code = 1
		}
	case verb == "rev-parse" && argvContains(argv, "--absolute-git-dir"):
		out = filepath.Join(argv[2], ".gitdir")
	case verb == "rev-parse":
		out = headBefore
		if g.moved {
			out = headAfter
		}
	case verb == "status":
		switch {
		case g.statusFails:
			code = 128
		case g.dirty:
			out = " M docs/scheduler.md\n"
		}
	case verb == "symbolic-ref":
		out = g.headBranch
	case verb == "merge-base":
		if g.hasLocalCommits {
			code = 1
		}
	case verb == "rebase" && argvContains(argv, "--abort"):
		if _, err := os.Lstat(marker(argv)); err == nil {
			_ = os.Remove(marker(argv))
		}
		if g.abortFails {
			code = 128
		}
	case verb == "rebase" || verb == "merge":
		if !g.writeFails && !g.writeNoOp {
			g.moved = true
		}
		if g.writeFails {
			code, errOut = 1, g.writeStderr
			switch {
			case verb == "rebase" && g.startsRebase:
				_ = os.MkdirAll(marker(argv), 0o755)
			case verb == "merge" && g.mergeLeavesMarker:
				_ = os.MkdirAll(marker(argv), 0o755)
			}
		}
	}
	return process.CommandResult{Argv: call, ReturnCode: code, Stdout: out, Stderr: errOut}, nil
}

// headBefore and headAfter are what the scripted `rev-parse HEAD` answers
// before and after a write that moved the branch.
const (
	headBefore = "0ld0ld"
	headAfter  = "deadbeef"
)

// marker is what a real conflicting rebase leaves behind, and the only
// thing that tells it apart from one git declined to begin.
func marker(argv []string) string {
	return filepath.Join(argv[2], ".gitdir", "rebase-merge")
}

// ran reports whether any recorded call's subcommand (the elements right
// after "git -C <path>") equals verb.
func (g *scriptedGit) ran(verb ...string) bool {
	for _, call := range g.calls {
		if len(call) < 3+len(verb) {
			continue
		}
		match := true
		for i, v := range verb {
			if call[3+i] != v {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func argvContains(argv []string, s string) bool {
	for _, a := range argv {
		if a == s {
			return true
		}
	}
	return false
}

// checkout makes path/name look like a git checkout to this package: a
// worktree's ".git" is a FILE pointing at the real git dir, exactly the
// case a naive is-directory check would miss.
func checkout(t *testing.T, root, name string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func testConfig(repoRoot string) config.Config {
	return config.Config{
		RepoRoot: repoRoot,
		Worktree: config.Worktree{BaseRef: "origin/main"},
		Refresh:  config.Refresh{Paths: []string{".shachar", ".beads/formulas"}, IncludeRepoRoot: true},
	}
}

func target(path string) Target {
	return Target{Label: "tevel-a1", Path: path, RunID: "tevel-a1"}
}

func primaryTarget(cfg config.Config) Target {
	return Target{Label: RepoLabel, Path: cfg.RepoRoot, Primary: true}
}

func boardWith(runs ...model.RunState) model.Board {
	m := make(map[string]model.RunState, len(runs))
	for _, r := range runs {
		m[r.RunID] = r
	}
	return model.Board{Runs: m}
}

func labelsOf(found []Target) []string {
	labels := make([]string, len(found))
	for i, f := range found {
		labels[i] = f.Label
	}
	return labels
}

// -- the interval -------------------------------------------------------

func TestInProgressDanglingMarkerSymlinkIsNotInProgress(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".gitdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing-marker"), filepath.Join(root, ".gitdir", "MERGE_HEAD")); err != nil {
		t.Fatal(err)
	}

	if got := inProgress(target(root), newScriptedGit()); got != "" {
		t.Errorf("inProgress() = %q, want empty for dangling marker symlink", got)
	}
}

func TestDueNeverFetchedIsDue(t *testing.T) {
	if !Due(nil, testNow, 300) {
		t.Error("a fleet that has never fetched should be due")
	}
}

func TestDueInsideIntervalIsNotDue(t *testing.T) {
	last := testNow.Add(-299 * time.Second)
	if Due(&last, testNow, 300) {
		t.Error("inside the interval should not be due")
	}
}

func TestDueOnIntervalIsDueAgain(t *testing.T) {
	last := testNow.Add(-300 * time.Second)
	if !Due(&last, testNow, 300) {
		t.Error("on the interval should be due again")
	}
}

func TestDueZeroIntervalIsOff(t *testing.T) {
	if Due(nil, testNow, 0) {
		t.Error("a zero interval should be the off switch")
	}
}

// -- what gets considered -------------------------------------------------

func TestTargetsAreLiveWorktreesPlusRepoRootLast(t *testing.T) {
	root := t.TempDir()
	live := checkout(t, root, "wt/tevel-a1")
	cfg := testConfig(filepath.Join(root, "repo"))
	board := boardWith(
		model.RunState{RunID: "tevel-a1", Worktree: live, RefreshHeld: true},
		// Claimed, but its worktree has not been cut yet.
		model.RunState{RunID: "tevel-b2"},
		// Recorded a worktree that has since been removed.
		model.RunState{RunID: "tevel-c3", Worktree: filepath.Join(root, "wt", "gone")},
	)

	found := Targets(cfg, board)

	if got := labelsOf(found); !reflect.DeepEqual(got, []string{"tevel-a1", RepoLabel}) {
		t.Fatalf("labels = %v", got)
	}
	if found[0].RunID != "tevel-a1" || !found[0].Held {
		t.Errorf("held run target = %+v", found[0])
	}
	last := found[len(found)-1]
	if !last.Primary {
		t.Error("repo root target should be primary")
	}
	if last.Path != cfg.RepoRoot {
		t.Errorf("repo root path = %q, want %q", last.Path, cfg.RepoRoot)
	}
	if last.RunID != "" {
		t.Errorf("repo root RunID = %q, want empty", last.RunID)
	}
}

func TestTargetsFinishedRunIsNotConsidered(t *testing.T) {
	// Its worktree is about to be removed; moving it would be work for nobody.
	root := t.TempDir()
	live := checkout(t, root, "wt/tevel-a1")
	cfg := testConfig(filepath.Join(root, "repo"))
	board := boardWith(model.RunState{RunID: "tevel-a1", Worktree: live, Lifecycle: model.LifecycleArchived})

	if got := labelsOf(Targets(cfg, board)); !reflect.DeepEqual(got, []string{RepoLabel}) {
		t.Fatalf("labels = %v", got)
	}
}

func TestTargetsRebaseConflictedRunIsNotConsidered(t *testing.T) {
	// The same rebase would conflict the same way again; retrying it every
	// interval means checking the base ref out over a working agent's tree
	// once per interval for the rest of the run.
	root := t.TempDir()
	live := checkout(t, root, "wt/tevel-a1")
	cfg := testConfig(filepath.Join(root, "repo"))
	board := boardWith(model.RunState{RunID: "tevel-a1", Worktree: live, RebaseConflicted: true})

	if got := labelsOf(Targets(cfg, board)); !reflect.DeepEqual(got, []string{RepoLabel}) {
		t.Fatalf("labels = %v", got)
	}
}

func TestTargetsRepoRootCanBeLeftOut(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.Refresh.IncludeRepoRoot = false

	if found := Targets(cfg, model.Board{}); len(found) != 0 {
		t.Fatalf("expected no targets, got %v", labelsOf(found))
	}
}

// -- the decision -----------------------------------------------------------

func TestRefreshBranchThatHasEverythingIsLeftAlone(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Current {
		t.Fatalf("action = %q", outcome.Action)
	}
	if g.ran("rebase") {
		t.Error("should not have rebased")
	}
}

func TestRefreshBranchBehindOnAgentFilesIsRebased(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind = 3

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Rebased {
		t.Fatalf("action = %q, detail = %q", outcome.Action, outcome.Detail)
	}
	if outcome.Commits != 3 {
		t.Errorf("commits = %d", outcome.Commits)
	}
	if !strings.Contains(outcome.Detail, "3 commits") {
		t.Errorf("detail = %q", outcome.Detail)
	}
	if outcome.Head != "deadbeef" {
		t.Errorf("head = %q", outcome.Head)
	}
	// Pinned character for character, including the singular/plural switch —
	// see TestRefreshBranchBehindByOneCommitUsesTheSingularNoun for "1
	// commit" rather than "1 commits".
	if want := "rebased onto origin/main (3 commits of agent files)"; outcome.Detail != want {
		t.Errorf("detail = %q, want %q", outcome.Detail, want)
	}
	if !g.ran("rebase", "origin/main") {
		t.Error("expected a rebase onto origin/main")
	}
}

// TestRefreshAWriteThatExitsZeroWithoutMovingHeadIsNotRebased is tevel-lb017:
// git can exit 0 having done nothing, so move checks HEAD rather than
// trusting the exit code.
func TestRefreshAWriteThatExitsZeroWithoutMovingHeadIsNotRebased(t *testing.T) {
	cases := []struct {
		name    string
		primary bool
		verb    string
	}{
		{"worktree rebase", false, "rebase origin/main"},
		{"primary fast-forward", true, "merge --ff-only origin/main"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t.TempDir())
			g := newScriptedGit()
			g.behind, g.writeNoOp = 2, true
			tgt := target(t.TempDir())
			if tc.primary {
				g.headBranch, g.published = "main", true
				tgt = primaryTarget(cfg)
			}

			outcome := Refresh(cfg, tgt, g)

			if outcome.Action != Failed {
				t.Fatalf("action = %q, detail = %q", outcome.Action, outcome.Detail)
			}
			if outcome.Head != "" {
				t.Errorf("Head = %q, want empty: nothing moved", outcome.Head)
			}
			if outcome.Commits != 2 {
				t.Errorf("commits = %d", outcome.Commits)
			}
			if !strings.Contains(outcome.Detail, "HEAD did not move") || !strings.Contains(outcome.Detail, tc.verb) {
				t.Errorf("detail = %q", outcome.Detail)
			}
			if g.ran("rebase", "--abort") {
				t.Error("there was nothing to abort")
			}
			if !strings.Contains(outcome.JournalReason(), "HEAD did not move") {
				t.Errorf("journal reason = %q", outcome.JournalReason())
			}
		})
	}
}

func TestRefreshOnlyConfiguredPathsDecideStaleness(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind = 1

	Refresh(cfg, target(t.TempDir()), g)

	var query []string
	for _, call := range g.calls {
		if len(call) > 3 && call[3] == "rev-list" {
			query = call
			break
		}
	}
	if query == nil {
		t.Fatal("no rev-list call recorded")
	}
	want := []string{"--count", "HEAD..origin/main", "--", ".shachar", ".beads/formulas", ".agents/overlay", ".agents/lifecycle.toml"}
	if !reflect.DeepEqual(query[4:], want) {
		t.Errorf("rev-list args = %v, want %v", query[4:], want)
	}
}

func TestRefreshDirtyWorktreeIsNeverRewritten(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.dirty = 2, true

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Skipped || outcome.Detail != "uncommitted changes" {
		t.Fatalf("action=%q detail=%q", outcome.Action, outcome.Detail)
	}
	if g.ran("rebase") {
		t.Error("should not have rebased")
	}
}

func TestRefreshPublishedBranchIsNeverRewritten(t *testing.T) {
	// The pane has pushed it; a rewrite turns its next push into a rejection.
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.published = 2, true

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Skipped {
		t.Fatalf("action = %q", outcome.Action)
	}
	if !strings.Contains(outcome.Detail, "pushed") {
		t.Errorf("detail = %q", outcome.Detail)
	}
	if g.ran("rebase") {
		t.Error("should not have rebased")
	}
}

func TestRefreshHalfFinishedOperationIsNeverRewritten(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind = 2
	path := t.TempDir()
	if err := os.MkdirAll(filepath.Join(path, ".gitdir", "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}

	outcome := Refresh(cfg, target(path), g)

	if outcome.Action != Skipped || outcome.Detail != "a rebase-merge is in progress" {
		t.Fatalf("action=%q detail=%q", outcome.Action, outcome.Detail)
	}
	if g.ran("rebase", "origin/main") {
		t.Error("should not have rebased")
	}
}

func TestRefreshDetachedWorktreeIsNeverRewritten(t *testing.T) {
	// Rebasing a detached HEAD leaves commits reachable from nothing — a
	// worse gift to the agent working there than stale skills.
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.headBranch = 2, ""

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Skipped || outcome.Detail != "a detached HEAD" {
		t.Fatalf("action=%q detail=%q", outcome.Action, outcome.Detail)
	}
	if g.ran("rebase") {
		t.Error("should not have rebased")
	}
}

func TestRefreshPublicationIsJudgedOnTheBranchActuallyCheckedOut(t *testing.T) {
	// The branch to test for publication is the one git says is checked
	// out — an agent that checked something else out in its worktree would
	// otherwise have one branch tested and another rewritten.
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.headBranch = 1, "sched/somewhere-else"

	Refresh(cfg, target(t.TempDir()), g)

	var asked []string
	for _, call := range g.calls {
		if argvContains(call, "--verify") {
			asked = call
			break
		}
	}
	if asked == nil {
		t.Fatal("no --verify call recorded")
	}
	if got := asked[len(asked)-1]; got != "refs/remotes/origin/sched/somewhere-else" {
		t.Errorf("verified ref = %q", got)
	}
}

func TestRefreshStalenessIsDecidedBeforeTheRefusals(t *testing.T) {
	// A busy pane's worktree is dirty for hours at a time; reporting that
	// every interval for a checkout that needed nothing would bury the one
	// that did.
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.dirty, g.published = 0, true, true

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Current {
		t.Fatalf("action = %q", outcome.Action)
	}
	if g.ran("status") {
		t.Error("should not have checked status")
	}
}

func TestRefreshConflictingRebaseIsAbortedNotLeftHalfApplied(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.writeFails = 2, true

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Conflicted {
		t.Fatalf("action = %q", outcome.Action)
	}
	if !g.ran("rebase", "--abort") {
		t.Error("expected an abort")
	}
}

func TestRefreshAnAbortThatFailsTooSaysTheWorktreeMayBeHalfRebased(t *testing.T) {
	// The one state this module promises not to produce. If it happens
	// anyway, saying so is all it can still do about it.
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.writeFails, g.abortFails = 2, true, true

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Conflicted {
		t.Fatalf("action = %q", outcome.Action)
	}
	if !strings.Contains(outcome.Detail, "the abort failed") {
		t.Errorf("detail = %q", outcome.Detail)
	}
	if !strings.Contains(outcome.Detail, "go and look at it") {
		t.Errorf("detail = %q", outcome.Detail)
	}
	if !strings.Contains(outcome.Detail, "—") {
		t.Errorf("detail should carry the em dash: %q", outcome.Detail)
	}
}

func TestRefreshRebaseGitNeverStartedIsTransientNotAConflict(t *testing.T) {
	// git rebase refuses outright when the agent holds index.lock, when a
	// file changed since the dirty check, or when the runner's timeout
	// killed it. Nothing was touched and nothing will still be true next
	// interval — retiring the run over one would cost it every refresh for
	// the rest of its life.
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.writeFails, g.startsRebase = 2, true, false

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Failed {
		t.Fatalf("action = %q", outcome.Action)
	}
	if g.ran("rebase", "--abort") {
		t.Error("there was nothing to abort")
	}
}

func TestRefreshComparisonGitCannotAnswerTouchesNothing(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.revListFails = true

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Failed {
		t.Fatalf("action = %q", outcome.Action)
	}
	if !strings.Contains(outcome.Detail, "origin/main") {
		t.Errorf("detail = %q", outcome.Detail)
	}
	if g.ran("rebase") || g.ran("status") {
		t.Error("nothing else should have been asked")
	}
}

func TestRefreshCheckoutThatCannotReportItsStateIsTreatedAsDirty(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.statusFails = 2, true

	outcome := Refresh(cfg, target(t.TempDir()), g)

	if outcome.Action != Skipped {
		t.Fatalf("action = %q", outcome.Action)
	}
	if g.ran("rebase") {
		t.Error("should not have rebased")
	}
}

// -- the primary checkout -----------------------------------------------

func TestRefreshRepoRootIsFastForwardedNeverRebased(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.headBranch, g.published = 1, "main", true

	outcome := Refresh(cfg, primaryTarget(cfg), g)

	if outcome.Action != Rebased {
		t.Fatalf("action = %q, detail = %q", outcome.Action, outcome.Detail)
	}
	if !strings.Contains(outcome.Detail, "fast-forwarded") {
		t.Errorf("detail = %q", outcome.Detail)
	}
	if !g.ran("merge", "--ff-only", "origin/main") {
		t.Error("expected merge --ff-only")
	}
	if g.ran("rebase") {
		t.Error("should not have rebased")
	}
}

func TestRefreshRepoRootIsLeftAloneOnAnyOtherBranch(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.headBranch = 1, "feat/something"

	outcome := Refresh(cfg, primaryTarget(cfg), g)

	if outcome.Action != Skipped || outcome.Detail != "on feat/something, not main" {
		t.Fatalf("action=%q detail=%q", outcome.Action, outcome.Detail)
	}
	if g.ran("merge") {
		t.Error("should not have merged")
	}
}

func TestRefreshRepoRootIsLeftAloneOnADetachedHead(t *testing.T) {
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.headBranch = 1, ""

	outcome := Refresh(cfg, primaryTarget(cfg), g)

	if outcome.Action != Skipped {
		t.Fatalf("action = %q", outcome.Action)
	}
	if !strings.Contains(outcome.Detail, "detached HEAD") {
		t.Errorf("detail = %q", outcome.Detail)
	}
}

func TestRefreshPrimaryFastForwardFailureNeverAttemptsAnAbortEvenWithAMarkerPresent(t *testing.T) {
	// The test above (TestRefreshFastForwardThatWillNotApplyLeavesNoAbortBehind)
	// never leaves a marker behind, so it cannot tell apart unwind's
	// `t.Primary || inProgress(t, r) == ""` from just `inProgress(t, r) ==
	// ""` — both read the same way when no marker exists. This forces a
	// marker to exist anyway (see mergeLeavesMarker) so the two are
	// distinguishable: a primary checkout must never attempt `rebase
	// --abort`, no matter what inProgress reports, because a failed `merge
	// --ff-only` never started a rebase to abort.
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.headBranch, g.writeFails, g.mergeLeavesMarker = 1, "main", true, true

	outcome := Refresh(cfg, primaryTarget(cfg), g)

	if outcome.Action != Failed {
		t.Fatalf("action = %q, detail = %q", outcome.Action, outcome.Detail)
	}
	if g.ran("rebase", "--abort") {
		t.Error("primary checkout should never attempt an abort")
	}
}

func TestRefreshRepoRootIsLeftAloneWhenItCarriesLocalCommits(t *testing.T) {
	// A commit of a human's own is a choice, not a fault: it is skipped
	// quietly rather than reported as a failed fast-forward every interval.
	cfg := testConfig(t.TempDir())
	g := newScriptedGit()
	g.behind, g.headBranch, g.hasLocalCommits = 1, "main", true

	outcome := Refresh(cfg, primaryTarget(cfg), g)

	if outcome.Action != Skipped || outcome.Detail != "has local commits origin/main does not carry" {
		t.Fatalf("action=%q detail=%q", outcome.Action, outcome.Detail)
	}
	if g.ran("merge") {
		t.Error("should not have merged")
	}
}

// -- one fetch, for every worktree at once -------------------------------

func TestFetchUsesTheRemoteDerivedFromTheBaseRefNotAlwaysOrigin(t *testing.T) {
	// Every other Fetch fixture uses a BaseRef of "origin/main", so replacing
	// RemoteOf(cfg.Worktree.BaseRef) with the literal "origin" at the call
	// site would pass unnoticed. A non-"origin" remote is what tells the
	// derivation apart from a hardcoded default.
	cfg := testConfig("/repo")
	cfg.Worktree.BaseRef = "upstream/trunk"
	g := newScriptedGit()

	Fetch(cfg, g)

	want := [][]string{{"git", "-C", "/repo", "fetch", "upstream", "--quiet"}}
	if !reflect.DeepEqual(g.calls, want) {
		t.Errorf("calls = %v, want %v", g.calls, want)
	}
}

func TestTheRemoteAndBranchComeFromTheBaseRef(t *testing.T) {
	if got := RemoteOf("upstream/trunk"); got != "upstream" {
		t.Errorf("RemoteOf(upstream/trunk) = %q", got)
	}
	if got := RemoteOf("main"); got != "origin" {
		t.Errorf("RemoteOf(main) = %q", got)
	}
	if got := BranchOf("upstream/trunk"); got != "trunk" {
		t.Errorf("BranchOf(upstream/trunk) = %q", got)
	}
	if got := BranchOf("main"); got != "main" {
		t.Errorf("BranchOf(main) = %q", got)
	}
}

// -- criterion 6: Conflicted is terminal and deliberately unpaired ---------

// -- criterion 2: a refused or aborted rebase journals nothing claiming a move

func TestNonRebasedOutcomesNeverClaimAMove(t *testing.T) {
	// Outcome.Head is the only field a caller can read as "the branch
	// moved" — move is the only place that ever sets it — so this asserts
	// it stays empty across every outcome that is not Rebased: current,
	// skipped (a refusal), conflicted (an aborted rebase), and failed.
	cfg := testConfig(t.TempDir())

	cases := []struct {
		name string
		g    *scriptedGit
	}{
		{"current", newScriptedGit()},
		{"skipped-dirty", func() *scriptedGit { g := newScriptedGit(); g.behind, g.dirty = 2, true; return g }()},
		{"conflicted", func() *scriptedGit { g := newScriptedGit(); g.behind, g.writeFails = 2, true; return g }()},
		{"failed", func() *scriptedGit { g := newScriptedGit(); g.revListFails = true; return g }()},
		{"failed-no-op-write", func() *scriptedGit { g := newScriptedGit(); g.behind, g.writeNoOp = 2, true; return g }()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome := Refresh(cfg, target(t.TempDir()), tc.g)
			if outcome.Action == Rebased {
				t.Fatalf("test setup produced a Rebased outcome, want a non-move one")
			}
			if outcome.Head != "" {
				t.Errorf("action %s: Head = %q, want empty", outcome.Action, outcome.Head)
			}
		})
	}
}

// TestTargetsDanglingGitSymlinkIsNotACheckout pins hasCheckout's use of
// os.Stat over os.Lstat, which is observable in exactly this one case.
// os.Stat follows the link and answers false; os.Lstat would answer true and
// offer git a path it cannot open. A live symlink to a real git file stays a checkout under both.
func TestTargetsDanglingGitSymlinkIsNotACheckout(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "repo"))
	cfg.Refresh.IncludeRepoRoot = false

	dangling := filepath.Join(root, "wt", "tevel-a1")
	if err := os.MkdirAll(dangling, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "no", "such", "gitfile"), filepath.Join(dangling, ".git")); err != nil {
		t.Fatal(err)
	}

	live := filepath.Join(root, "wt", "tevel-b2")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	gitfile := filepath.Join(root, "elsewhere-git")
	if err := os.WriteFile(gitfile, []byte("gitdir: elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(gitfile, filepath.Join(live, ".git")); err != nil {
		t.Fatal(err)
	}

	board := boardWith(
		model.RunState{RunID: "tevel-a1", Worktree: dangling},
		model.RunState{RunID: "tevel-b2", Worktree: live},
	)
	if got := labelsOf(Targets(cfg, board)); !reflect.DeepEqual(got, []string{"tevel-b2"}) {
		t.Fatalf("labels = %v, want only the run whose .git symlink resolves", got)
	}
}

// -- a dash-led base ref --------------------------------------------------

// TestFetchRefusesADashLedRemoteWithoutRunningGit pins the refusal Fetch
// itself owes. RemoteOf splits base_ref at the first "/" and hands the head
// to `git fetch` as a bare argv word, and base_ref has no config validation
// standing in front of it — so a value shaped like "--upload-pack=<cmd>"
// reaches git as an option naming a program to run. The assertion that
// matters is that NO call was made: a refusal that still ran the fetch would
// be no refusal at all.
func TestFetchRefusesADashLedRemoteWithoutRunningGit(t *testing.T) {
	cfg := testConfig("/repo")
	cfg.Worktree.BaseRef = "--upload-pack=touch /tmp/pwned"
	g := newScriptedGit()

	result := Fetch(cfg, g)

	if len(g.calls) != 0 {
		t.Fatalf("calls = %v, want none — the refusal must happen before git runs", g.calls)
	}
	if result.OK() {
		t.Error("result.OK() = true, want a non-OK result for a refused base_ref")
	}
	if !strings.Contains(result.Stderr, "base_ref") {
		t.Errorf("result.Stderr = %q, want it to name the setting at fault", result.Stderr)
	}
}

// TestFetchStillAcceptsARemoteThatMerelyContainsADash guards the refusal from
// being a ban on the character: only a LEADING dash makes git read the word
// as an option, and a remote named "my-fork" is ordinary.
func TestFetchStillAcceptsARemoteThatMerelyContainsADash(t *testing.T) {
	cfg := testConfig("/repo")
	cfg.Worktree.BaseRef = "my-fork/main"
	g := newScriptedGit()

	Fetch(cfg, g)

	want := [][]string{{"git", "-C", "/repo", "fetch", "my-fork", "--quiet"}}
	if !reflect.DeepEqual(g.calls, want) {
		t.Errorf("calls = %v, want %v", g.calls, want)
	}
}

// TestRefreshRefusesADashLedBaseRefBeforeAnyGitRuns is the same refusal on
// the other path. Refresh hands cfg.Worktree.BaseRef to `git rebase` (via
// move) as a bare word, where "--exec=<cmd>" is a program git runs. Today
// behindCount happens to fail first — "HEAD..--exec=x" is an unparseable rev
// range — so this test would pass on the Action alone against a Refresh with
// no guard whatever. The call count is what actually kills that mutant: with
// the guard removed, behindCount runs and the recorder sees a rev-list.
func TestRefreshRefusesADashLedBaseRefBeforeAnyGitRuns(t *testing.T) {
	cfg := testConfig("/repo")
	cfg.Worktree.BaseRef = "--exec=touch /tmp/pwned"
	g := newScriptedGit()

	got := Refresh(cfg, target("/repo/wt/tevel-a1"), g)

	if len(g.calls) != 0 {
		t.Fatalf("calls = %v, want none — the refusal must happen before git runs", g.calls)
	}
	if got.Action != Failed {
		t.Errorf("Action = %v, want %v", got.Action, Failed)
	}
	if !strings.Contains(got.Detail, "base_ref") {
		t.Errorf("Detail = %q, want it to name the setting at fault", got.Detail)
	}
}

// TestTheAsymmetryBetweenTheTwoSitesIsDeliberate pins the difference in REACH
// the two guards were written with, and the surprising pair it produces. Fetch
// guards RemoteOf(base_ref) — the word `git fetch` is actually handed — and
// RemoteOf falls back to "origin" for a ref with no non-empty tail, so "--foo"
// leaves the fetch entirely ordinary. Refresh guards the WHOLE ref, because
// move hands the whole ref to `git rebase`, so the same value is refused
// there. Do not "tidy" it by guarding base_ref in Fetch as well.
func TestTheAsymmetryBetweenTheTwoSitesIsDeliberate(t *testing.T) {
	cfg := testConfig("/repo")
	cfg.Worktree.BaseRef = "--foo"

	fetchGit := newScriptedGit()
	Fetch(cfg, fetchGit)

	want := [][]string{{"git", "-C", "/repo", "fetch", "origin", "--quiet"}}
	if !reflect.DeepEqual(fetchGit.calls, want) {
		t.Errorf("fetch calls = %v, want %v — RemoteOf falls back to origin, so nothing dash-led reaches git", fetchGit.calls, want)
	}

	refreshGit := newScriptedGit()
	got := Refresh(cfg, target("/repo/wt/tevel-a1"), refreshGit)

	if len(refreshGit.calls) != 0 {
		t.Fatalf("refresh calls = %v, want none — the whole ref is refused here", refreshGit.calls)
	}
	if got.Action != Failed {
		t.Errorf("Action = %v, want %v", got.Action, Failed)
	}
}

// TestRefreshRejectsNonStrictRevListCounts: behindCount uses strict base-10
// parsing, so underscore and non-ASCII digit counts are "could not compare".
func TestRefreshRejectsNonStrictRevListCounts(t *testing.T) {
	for _, out := range []string{"1_000", "\u0663", "abc"} {
		t.Run(out, func(t *testing.T) {
			cfg := testConfig(t.TempDir())
			g := newScriptedGit()
			g.revListOut = out
			outcome := Refresh(cfg, target(t.TempDir()), g)
			if outcome.Action != Failed || !strings.HasPrefix(outcome.Detail, "could not compare against ") {
				t.Fatalf("rev-list %q: action = %q, detail = %q, want Failed/could not compare", out, outcome.Action, outcome.Detail)
			}
		})
	}
}

// TestRefreshJournalReasonCarriesTheCommandLinesUnquoted pins tevel-cbv5w:
// a Failed or Conflicted outcome keeps the quoted Describe line in Detail
// for the tick report, and JournalReason renders the same failure with
// JournalText, because the journal's encoder escapes it itself.
func TestRefreshJournalReasonCarriesTheCommandLinesUnquoted(t *testing.T) {
	const stderr = "fatal: \x1b[2J"
	for _, tc := range []struct {
		name       string
		starts     bool
		abortFails bool
		action     string
	}{
		{name: "never started", action: Failed},
		{name: "conflicted", starts: true, action: Conflicted},
		{name: "conflicted, abort failed", starts: true, abortFails: true, action: Conflicted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newScriptedGit()
			g.behind, g.writeFails, g.writeStderr = 2, true, stderr
			g.startsRebase, g.abortFails = tc.starts, tc.abortFails

			outcome := Refresh(testConfig(t.TempDir()), target(t.TempDir()), g)

			if outcome.Action != tc.action {
				t.Fatalf("action = %q, want %q", outcome.Action, tc.action)
			}
			if !strings.Contains(outcome.Detail, `"fatal: \x1b[2J"`) {
				t.Errorf("Detail = %q, want the quoted Describe tail", outcome.Detail)
			}
			reason := outcome.JournalReason()
			if !strings.Contains(reason, "exited 1: "+stderr) || strings.Contains(reason, `\x1b`) || strings.Contains(reason, `"`) {
				t.Errorf("JournalReason() = %q, want the raw JournalText line", reason)
			}
			if tc.abortFails && !strings.Contains(reason, "the abort failed (") {
				t.Errorf("JournalReason() = %q, want the abort clause", reason)
			}
		})
	}
	if got := (Outcome{Detail: "dirty"}).JournalReason(); got != "dirty" {
		t.Errorf("JournalReason() with no JournalDetail = %q, want Detail", got)
	}
}

func TestHeldRefusalPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name           string
		behind         int
		published      bool
		branch         string
		held           bool
		action, detail string
	}{
		{"held behind", 2, false, "branch", true, Skipped, HoldRefusal},
		{"held current", 0, false, "branch", true, Current, ""},
		{"held pushed", 2, true, "branch", true, Skipped, "already pushed; rewriting it would break the pane's next push"},
		{"held detached", 2, false, "", true, Skipped, "a detached HEAD"},
		{"unheld", 2, false, "branch", false, Rebased, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newScriptedGit()
			g.behind = tc.behind
			g.published = tc.published
			g.headBranch = tc.branch
			out := Refresh(testConfig(t.TempDir()), Target{Path: t.TempDir(), Held: tc.held}, g)
			if out.Action != tc.action || (tc.detail != "" && out.Detail != tc.detail) {
				t.Fatalf("outcome: %+v", out)
			}
			if tc.held && (g.ran("rebase") || g.ran("merge") || g.ran("reset") || g.ran("status")) {
				t.Fatalf("held path wrote or checked status: %v", g.calls)
			}
			if tc.action == Skipped && out.Commits != tc.behind {
				t.Fatalf("commits: %d", out.Commits)
			}
		})
	}
}

func TestTargetsCarryTheRunsRecordedBaseRef(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "repo"))
	board := boardWith(
		model.RunState{RunID: "tevel-a1", Worktree: checkout(t, root, "wt/tevel-a1"), BaseRef: "origin/epic/e1"},
		model.RunState{RunID: "tevel-b2", Worktree: checkout(t, root, "wt/tevel-b2")},
	)

	found := Targets(cfg, board)

	if found[0].BaseRef != "origin/epic/e1" || found[1].BaseRef != "" {
		t.Errorf("BaseRefs = %q, %q", found[0].BaseRef, found[1].BaseRef)
	}
}

func TestRealWorkerIsRebasedOntoItsRecordedBaseRefNotTheConfiguredOne(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	// An epic branch on origin carries a watched change main does not.
	realGit(t, origin, "switch", "-c", "epic/e1")
	realCommit(t, origin, ".shachar/skills/scheduler.md", "the epic runbook\n")
	realGit(t, origin, "switch", "main")
	tree := filepath.Join(filepath.Dir(cfg.RepoRoot), "wt-epic")
	realGit(t, cfg.RepoRoot, "fetch", "origin", "--quiet")
	realGit(t, cfg.RepoRoot, "worktree", "add", tree, "-b", "sched/epic", "origin/main")

	// Against the configured base (main) nothing is behind.
	if out := Refresh(cfg, Target{Label: "e", Path: tree, RunID: "e"}, nil); out.Action != Current {
		t.Fatalf("against main: %+v", out)
	}
	out := Refresh(cfg, Target{Label: "e", Path: tree, RunID: "e", BaseRef: "origin/epic/e1"}, nil)

	if out.Action != Rebased || !strings.Contains(out.Detail, "origin/epic/e1") {
		t.Fatalf("against the epic base: %+v", out)
	}
	got, err := os.ReadFile(filepath.Join(tree, ".shachar", "skills", "scheduler.md"))
	if err != nil || string(got) != "the epic runbook\n" {
		t.Errorf("watched file = %q, %v", got, err)
	}
}
