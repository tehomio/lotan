package refresh

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

// Everything in refresh_test.go scripts `git`, which is the only way to
// state "the remote is down" or "a rebase conflicted" — and precisely the
// reason these exist too. A fake cannot be wrong about what this package
// ASKS, but it can be wrong about what git ANSWERS: that a worktree's
// ".git" is a file, what `rev-parse --absolute-git-dir` returns inside one,
// that `rev-list --count` takes a pathspec after `--`, that
// `--verify --quiet` on a missing remote ref exits non-zero rather than
// erroring. Each of those is load-bearing here.
//
// Skipped cleanly when git is not on PATH. NEVER guarded on euid: CI runs
// as uid 0, and a privilege-guarded row is silently deleted in the
// environment that gates the merge — this guard is about tool
// availability, not privilege.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
}

// realGit runs a real git command with a pinned identity — user.name,
// user.email, commit.gpgsign=false — or these tests fail on a machine (and in
// CI) with no git identity configured.
func realGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	argv := append([]string{
		"git",
		"-c", "user.name=test",
		"-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false",
	}, args...)
	result, err := process.Default.Run(argv, process.Options{Cwd: dir})
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, result.Describe())
	}
	return result.Stdout
}

// realCommit writes text to repo/relative and commits it.
func realCommit(t *testing.T, repo, relative, text string) {
	t.Helper()
	path := filepath.Join(repo, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	realGit(t, repo, "add", "-A")
	realGit(t, repo, "commit", "-m", "touch "+relative)
}

// cloned builds an `origin` with a `main` carrying one watched file, and a
// clone of it on a run's own branch.
func cloned(t *testing.T) (config.Config, string) {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	realGit(t, origin, "init", "-b", "main")
	realCommit(t, origin, ".shachar/skills/scheduler.md", "the runbook\n")

	work := filepath.Join(root, "work")
	realGit(t, root, "clone", origin, work)
	// Refresh runs git rebase itself, not through realGit's per-command -c flags.
	// Configure only the disposable clone (and its linked worktrees).
	realGit(t, work, "config", "--local", "user.name", "test")
	realGit(t, work, "config", "--local", "user.email", "test@example.com")
	realGit(t, work, "checkout", "-b", "sched/a1")
	realCommit(t, work, "rust/crates/thing.rs", "the run's own work\n")

	cfg := config.Config{
		RepoRoot: work,
		Worktree: config.Worktree{BaseRef: "origin/main"},
		Refresh:  config.Refresh{Paths: []string{".shachar"}},
	}
	return cfg, origin
}

func TestRealWorktreeIsMovedOntoARealCommit(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	tree := filepath.Join(filepath.Dir(cfg.RepoRoot), "wt-a1")
	realGit(t, cfg.RepoRoot, "worktree", "add", tree, "-b", "sched/wt")
	realCommit(t, origin, ".shachar/skills/scheduler.md", "the runbook, edited\n")

	Fetch(cfg, nil)
	outcome := Refresh(cfg, Target{Label: "wt", Path: tree, RunID: "r"}, nil)

	if outcome.Action != Rebased {
		t.Fatalf("action = %q, detail = %q", outcome.Action, outcome.Detail)
	}
	got, err := os.ReadFile(filepath.Join(tree, ".shachar", "skills", "scheduler.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "the runbook, edited\n" {
		t.Errorf("watched file = %q", got)
	}
	want := strings.TrimSpace(realGit(t, tree, "rev-parse", "HEAD"))
	if outcome.Head != want {
		t.Errorf("head = %q, want %q", outcome.Head, want)
	}
}

func TestRealCommitOutsideTheWatchedPathsMovesNothing(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, "rust/crates/other.rs", "unrelated to any agent\n")
	before := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "HEAD"))

	Fetch(cfg, nil)
	outcome := Refresh(cfg, Target{Label: "a1", Path: cfg.RepoRoot, RunID: "r"}, nil)

	if outcome.Action != Current {
		t.Fatalf("action = %q", outcome.Action)
	}
	if after := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "HEAD")); after != before {
		t.Errorf("HEAD moved: before=%q after=%q", before, after)
	}
}

func TestRealPrimaryRefreshesUnwatchedCommitWhileWorkerStays(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	worker := cfg.RepoRoot
	primary := filepath.Join(filepath.Dir(worker), "primary")
	realGit(t, worker, "worktree", "add", primary, "main")
	before := strings.TrimSpace(realGit(t, worker, "rev-parse", "HEAD"))
	realCommit(t, origin, "rust/crates/other.rs", "unwatched\n")
	Fetch(cfg, nil)

	out := Refresh(cfg, Target{Label: "primary", Path: primary, Primary: true}, nil)
	if out.Action != Rebased || out.Commits != 1 {
		t.Fatalf("primary refresh = %+v", out)
	}
	if got := strings.TrimSpace(realGit(t, primary, "rev-parse", "HEAD")); got != strings.TrimSpace(realGit(t, primary, "rev-parse", "origin/main")) {
		t.Fatalf("primary HEAD %s did not reach base", got)
	}
	out = Refresh(cfg, Target{Label: "worker", Path: worker}, nil)
	if out.Action != Current || strings.TrimSpace(realGit(t, worker, "rev-parse", "HEAD")) != before {
		t.Fatalf("worker moved on unwatched commit: %+v", out)
	}
}

func TestRealRebaseGitRefusesToStartIsNotReadAsAConflict(t *testing.T) {
	// The exact shape that made this worth distinguishing: the agent in
	// that worktree is running its own git command, so index.lock exists
	// and the rebase never begins. Nothing was touched and the run must
	// stay eligible.
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, ".shachar/skills/scheduler.md", "edited\n")
	gitDir := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "--absolute-git-dir"))
	if err := os.WriteFile(filepath.Join(gitDir, "index.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	before := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "HEAD"))

	Fetch(cfg, nil)
	outcome := Refresh(cfg, Target{Label: "a1", Path: cfg.RepoRoot, RunID: "r"}, nil)

	if outcome.Action != Failed {
		t.Fatalf("action = %q, detail = %q", outcome.Action, outcome.Detail)
	}
	if after := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "HEAD")); after != before {
		t.Errorf("HEAD moved: before=%q after=%q", before, after)
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "rebase-merge")); err == nil {
		t.Error("no in-progress marker should remain")
	}
}

// TestRealGitignoredFileNeitherBlocksNorLosesARebase proves isDirty's
// gitignore exemption is real against real git, not just against the
// scripted fake: a gitignored file must not count as uncommitted work (so it
// never blocks an otherwise-clean rebase), and the rebase — which checks the
// base ref's tree out over the worktree — must not disturb it either. The
// doc comment on isDirty calls this exemption LOAD-BEARING because
// worktrees.Ensure copies gitignored credentials (e.g. a vault password)
// into every worktree it creates specifically so agents can use them; a
// check that treated those as dirt would refuse every run this package
// exists to serve.
func TestRealGitignoredFileNeitherBlocksNorLosesARebase(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	if err := os.WriteFile(filepath.Join(cfg.RepoRoot, ".gitignore"), []byte("secret.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	realGit(t, cfg.RepoRoot, "add", ".gitignore")
	realGit(t, cfg.RepoRoot, "commit", "-m", "ignore secret.txt")
	secret := filepath.Join(cfg.RepoRoot, "secret.txt")
	if err := os.WriteFile(secret, []byte("hunter2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	realCommit(t, origin, ".shachar/skills/scheduler.md", "edited past the gitignored file\n")

	Fetch(cfg, nil)
	outcome := Refresh(cfg, Target{Label: "a1", Path: cfg.RepoRoot, RunID: "r"}, nil)

	if outcome.Action != Rebased {
		t.Fatalf("action = %q, detail = %q", outcome.Action, outcome.Detail)
	}
	got, err := os.ReadFile(secret)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hunter2\n" {
		t.Errorf("gitignored file = %q, want %q", got, "hunter2\n")
	}
}

func TestRealPublishedBranchIsRecognised(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realGit(t, cfg.RepoRoot, "push", "-u", "origin", "sched/a1")
	realCommit(t, origin, ".shachar/skills/scheduler.md", "edited once more\n")

	Fetch(cfg, nil)
	outcome := Refresh(cfg, Target{Label: "a1", Path: cfg.RepoRoot, RunID: "r"}, nil)

	if outcome.Action != Skipped {
		t.Fatalf("action = %q", outcome.Action)
	}
	if !strings.Contains(outcome.Detail, "pushed") {
		t.Errorf("detail = %q", outcome.Detail)
	}
}

// TestRealConflictLeavesTheBranchExactlyWhereItWas is the headline row for
// criterion 2 ("a refused or aborted rebase leaves the branch EXACTLY where
// it was and journals nothing claiming otherwise"), against a real git.
// Both sides edit the same watched file, so a rebase of this branch onto
// origin/main cannot apply and must not be left half-done — and this
// asserts every half of that: the outcome, HEAD, the branch name, `git
// status`, and that no in-progress marker remains.
func TestRealConflictLeavesTheBranchExactlyWhereItWas(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, ".shachar/skills/scheduler.md", "theirs\n")
	realCommit(t, cfg.RepoRoot, ".shachar/skills/scheduler.md", "ours\n")

	beforeHead := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "HEAD"))
	beforeBranch := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "--abbrev-ref", "HEAD"))
	beforeStatus := realGit(t, cfg.RepoRoot, "status", "--porcelain")

	Fetch(cfg, nil)
	outcome := Refresh(cfg, Target{Label: "a1", Path: cfg.RepoRoot, RunID: "r"}, nil)

	if outcome.Action != Conflicted {
		t.Fatalf("action = %q, detail = %q", outcome.Action, outcome.Detail)
	}

	// 1. The branch's HEAD is byte-identical to what it was before.
	if afterHead := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "HEAD")); afterHead != beforeHead {
		t.Errorf("HEAD moved: before=%q after=%q", beforeHead, afterHead)
	}
	// 2. The branch name is unchanged.
	afterBranch := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "--abbrev-ref", "HEAD"))
	if afterBranch != beforeBranch {
		t.Errorf("branch changed: before=%q after=%q", beforeBranch, afterBranch)
	}
	// 3. `git status --porcelain` reports the same set it did before.
	if afterStatus := realGit(t, cfg.RepoRoot, "status", "--porcelain"); afterStatus != beforeStatus {
		t.Errorf("status changed: before=%q after=%q", beforeStatus, afterStatus)
	}
	// 3a. Specifically, the working tree still carries "ours" — the rebase
	// never got as far as checking the base ref's content out.
	got, err := os.ReadFile(filepath.Join(cfg.RepoRoot, ".shachar", "skills", "scheduler.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "ours\n" {
		t.Errorf("watched file = %q, want %q", got, "ours\n")
	}
	// 4. No in-progress marker file remains in the git dir — the abort
	// really did run and really did succeed.
	if marker := inProgress(Target{Label: "a1", Path: cfg.RepoRoot}, process.Default); marker != "" {
		t.Errorf("in-progress marker remained: %q", marker)
	}
}

// TestRealDanglingRebaseMergeLinkIsNotReportedAsRebased is tevel-lb017. A
// dangling <git_dir>/rebase-merge symlink whose target's PARENT does not
// exist reads as absent to inProgress (os.Stat follows the link), so the
// refusal gate passes and the rebase runs — and git then writes "could not
// create temporary .git/rebase-merge: File exists" to stderr, does nothing,
// and — on some git versions (2.53 and 2.56 measured) — EXITS 0. Trusting that exit code reported Rebased for a checkout that
// never moved, every tick, for as long as the link stayed. move's
// postcondition is what refuses the claim now.
func TestRealDanglingRebaseMergeLinkIsNotReportedAsRebased(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, ".shachar/skills/scheduler.md", "edited under a dangling marker\n")
	gitDir := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "--absolute-git-dir"))
	if err := os.Symlink(filepath.Join(gitDir, "no", "such", "rebase-merge"), filepath.Join(gitDir, "rebase-merge")); err != nil {
		t.Fatal(err)
	}
	before := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "HEAD"))

	Fetch(cfg, nil)
	outcome := Refresh(cfg, Target{Label: "a1", Path: cfg.RepoRoot, RunID: "r"}, nil)

	after := strings.TrimSpace(realGit(t, cfg.RepoRoot, "rev-parse", "HEAD"))
	if after != before {
		// git's behaviour here is the premise of this test, not the subject
		// of it: if a future git really moves the branch, the Rebased
		// outcome would be honest and this row no longer proves anything.
		t.Skipf("this git moved HEAD under a dangling rebase-merge link (%s); premise gone", outcome.Action)
	}
	if outcome.Action != Failed {
		t.Fatalf("action = %q, detail = %q; HEAD never moved", outcome.Action, outcome.Detail)
	}
	if outcome.Head != "" {
		t.Errorf("Head = %q, want empty: nothing moved", outcome.Head)
	}
	// git versions disagree on the exit code here: 2.53 and 2.56 exit 0 (the
	// lie this pins), while the one CI runs exits 1, which unwind already
	// reported as Failed before this fix. Either way the outcome must be
	// Failed; only the exit-0 path is the postcondition's doing, so only it
	// must say so. The scripted
	// TestRefreshAWriteThatExitsZeroWithoutMovingHeadIsNotRebased pins that
	// path whatever git is installed.
	if strings.Contains(outcome.Detail, "exited 0") && !strings.Contains(outcome.Detail, "HEAD did not move") {
		t.Errorf("detail = %q", outcome.Detail)
	}
}

func TestRealRefreshFollowsAnOverlayOnlyChange(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	const rel = ".agents/overlay/skills/local-guide.md"
	const body = "# Repo guide\n"
	realCommit(t, origin, rel, body)
	Fetch(cfg, nil)
	out := Refresh(cfg, Target{Label: "run", Path: cfg.RepoRoot}, nil)
	got, err := os.ReadFile(filepath.Join(cfg.RepoRoot, rel))
	if out.Action != Rebased || err != nil || string(got) != body {
		t.Fatalf("refresh = %+v, overlay read = %q, %v", out, got, err)
	}
}

func TestRealRefreshDoesNotMistakeAnExactUntrackedFormulaForAnEdit(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	const source = ".agents/overlay/formulas/local-job.formula.toml"
	const dest = ".beads/formulas/local-job.formula.toml"
	const body = "formula = 'local-job'\n"
	const marked = "# shachar-overlay-source: " + source + "\n" + body
	realCommit(t, cfg.RepoRoot, ".agents/overlay/overlay.toml", "[formulas.local-job]\n")
	realCommit(t, cfg.RepoRoot, source, body)
	realCommit(t, origin, ".agents/lifecycle.toml", "prepare = 'prepare checkout'\n")
	Fetch(cfg, nil)
	target := Target{Label: "run", Path: cfg.RepoRoot}
	copyPath := filepath.Join(cfg.RepoRoot, dest)
	if err := os.MkdirAll(filepath.Dir(copyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, []byte(marked+"# edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := Refresh(cfg, target, nil); out.Action != Skipped || out.Detail != "uncommitted changes" {
		t.Fatalf("edited formula was not protected: %+v", out)
	}
	if err := os.WriteFile(copyPath, []byte(marked), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := Refresh(cfg, target, nil); out.Action != Rebased {
		t.Fatalf("exact materialization blocked refresh: %+v", out)
	}
	if got, err := os.ReadFile(copyPath); err != nil || string(got) != marked {
		t.Fatalf("refresh touched the materialization: %q, %v", got, err)
	}
}
