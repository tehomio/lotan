package refresh

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

// scriptedGit records every git call and answers each one successfully,
// except `rev-parse --absolute-git-dir`, which points into the checkout so
// inProgress can be exercised against the real filesystem. Everything this
// package decides from git's ANSWERS is covered against real git in
// realgit_test.go; this fake exists for the rows about what is — or is not —
// ever handed to git at all.
type scriptedGit struct {
	calls [][]string
}

func newScriptedGit() *scriptedGit { return &scriptedGit{} }

func (g *scriptedGit) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	call := append([]string(nil), argv...)
	g.calls = append(g.calls, call)
	out := ""
	if len(argv) > 3 && argv[3] == "rev-parse" && slices.Contains(argv, "--absolute-git-dir") {
		out = filepath.Join(argv[2], ".gitdir")
	}
	return process.CommandResult{Argv: call, Stdout: out}, nil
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

func TestTargetsALegacyRebaseConflictedRunIsStillConsidered(t *testing.T) {
	// A targeted sync never rebases, so a run whose journal remembers an old
	// rebase conflict has nothing to be retired over.
	root := t.TempDir()
	live := checkout(t, root, "wt/tevel-a1")
	cfg := testConfig(filepath.Join(root, "repo"))
	board := boardWith(model.RunState{RunID: "tevel-a1", Worktree: live, RebaseConflicted: true})

	if got := labelsOf(Targets(cfg, board)); !reflect.DeepEqual(got, []string{"tevel-a1", RepoLabel}) {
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
// the other path. Refresh hands cfg.Worktree.BaseRef to git as a bare word
// (diff, merge-base, merge). The call count is what proves the refusal
// happens before git runs at all.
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
// it hands the whole ref to git, so the same value is refused there. Do not "tidy" it by guarding base_ref in Fetch as well.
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

func TestHeldOutcomeNeverAppliesToThePrimaryCheckout(t *testing.T) {
	g := newScriptedGit()
	cfg := testConfig(t.TempDir())
	if out := HeldOutcome(cfg, primaryTarget(cfg), g); out.Action != Failed || len(g.calls) != 0 {
		t.Fatalf("held primary = %+v, calls = %v", out, g.calls)
	}
}

func TestJournalReasonFallsBackToDetail(t *testing.T) {
	if got := (Outcome{Detail: "dirty"}).JournalReason(); got != "dirty" {
		t.Errorf("JournalReason() with no JournalDetail = %q, want Detail", got)
	}
	if got := (Outcome{Detail: `"q"`, JournalDetail: "q"}).JournalReason(); got != "q" {
		t.Errorf("JournalReason() = %q, want JournalDetail", got)
	}
}
