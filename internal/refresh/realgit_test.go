package refresh

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

// The sync and the primary merge are judged against REAL git: a fake cannot
// be wrong about what this package asks, but it can be wrong about what git
// answers — how --no-renames decomposes a rename, what a temporary
// GIT_INDEX_FILE leaves alone, what a combined diff lists for a merge, what a
// conflicting merge leaves behind. Each of those is load-bearing here.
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
	realCommit(t, origin, ".lotan/skills/scheduler.md", "the runbook\n")

	work := filepath.Join(root, "work")
	realGit(t, root, "clone", origin, work)
	// Refresh commits and merges itself, not through realGit's per-command -c
	// flags. Configure only the disposable clone (and its linked worktrees).
	realGit(t, work, "config", "--local", "user.name", "test")
	realGit(t, work, "config", "--local", "user.email", "test@example.com")
	realGit(t, work, "checkout", "-b", "sched/a1")
	realCommit(t, work, "rust/crates/thing.rs", "the run's own work\n")

	cfg := config.Config{
		RepoRoot: work,
		Worktree: config.Worktree{BaseRef: "origin/main"},
		Refresh:  config.Refresh{Paths: []string{".lotan"}},
	}
	return cfg, origin
}

// rev resolves a revision in dir.
func rev(t *testing.T, dir, revision string) string {
	t.Helper()
	return strings.TrimSpace(realGit(t, dir, "rev-parse", revision))
}

// write puts text at dir/relative without staging it.
func write(t *testing.T, dir, relative, text string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// read returns dir/relative's content, or "<absent>".
func read(t *testing.T, dir, relative string) string {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(relative)))
	if os.IsNotExist(err) {
		return "<absent>"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// lines splits git output into its non-empty lines.
func lines(out string) []string {
	return strings.Fields(out)
}

func worker(cfg config.Config) Target {
	return Target{Label: "a1", Path: cfg.RepoRoot, RunID: "a1"}
}

// -- worker targeted sync ----------------------------------------------------

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 updates worker worktrees via targeted skill sync commits
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#`[refresh] paths` scopes targeted worker skill sync
func TestRealSyncOnAPushedDirtyBranchCommitsOnlyTheChangedWatchedPaths(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, ".lotan/skills/old.md", "to be deleted\n")
	realCommit(t, origin, ".lotan/skills/mv.md", "to be renamed\n")
	realCommit(t, cfg.RepoRoot, "internal/foo.go", "package foo\n")
	realCommit(t, cfg.RepoRoot, "internal/bar.go", "package bar\n")
	Fetch(cfg, nil)
	realGit(t, cfg.RepoRoot, "merge", "--no-edit", "origin/main")
	realGit(t, cfg.RepoRoot, "push", "-u", "origin", "sched/a1")

	// The agent's unrelated work in progress: staged, unstaged, untracked.
	write(t, cfg.RepoRoot, "internal/foo.go", "package foo // staged\n")
	realGit(t, cfg.RepoRoot, "add", "internal/foo.go")
	write(t, cfg.RepoRoot, "internal/bar.go", "package bar // unstaged\n")
	write(t, cfg.RepoRoot, "scratch.txt", "untracked\n")

	realCommit(t, origin, ".lotan/skills/scheduler.md", "edited\n")
	realCommit(t, origin, ".lotan/skills/new.md", "added\n")
	realGit(t, origin, "rm", "-q", ".lotan/skills/old.md")
	realGit(t, origin, "mv", ".lotan/skills/mv.md", ".lotan/skills/moved.md")
	realGit(t, origin, "commit", "-q", "-m", "delete and rename")
	realCommit(t, origin, "rust/crates/other.rs", "unwatched\n")
	Fetch(cfg, nil)
	before := rev(t, cfg.RepoRoot, "HEAD")

	out := Refresh(cfg, worker(cfg), nil)

	want := []string{".lotan/skills/moved.md", ".lotan/skills/mv.md", ".lotan/skills/new.md", ".lotan/skills/old.md", ".lotan/skills/scheduler.md"}
	if out.Action != Synced || !reflect.DeepEqual(out.UpdatedPaths, want) || len(out.SkippedPaths) != 0 {
		t.Fatalf("outcome = %+v", out)
	}
	if out.Head != rev(t, cfg.RepoRoot, "HEAD") || out.HeadSHA != before || out.BaseSHA != rev(t, cfg.RepoRoot, "origin/main") {
		t.Errorf("shas = head %s/%s base %s", out.Head, out.HeadSHA, out.BaseSHA)
	}
	// An append-only commit: the pushed branch is still an ancestor, so the
	// pane's next push is a fast-forward.
	if rev(t, cfg.RepoRoot, "HEAD^") != before {
		t.Errorf("sync commit's parent is not the old HEAD")
	}
	if got := lines(realGit(t, cfg.RepoRoot, "diff-tree", "--no-commit-id", "--name-only", "--no-renames", "-r", "HEAD")); !reflect.DeepEqual(got, want) {
		t.Errorf("sync commit touched %v, want %v", got, want)
	}
	if msg := realGit(t, cfg.RepoRoot, "log", "-1", "--format=%B"); !strings.Contains(msg, SyncTrailer) {
		t.Errorf("sync commit message lacks the trailer: %q", msg)
	}
	for path, body := range map[string]string{
		".lotan/skills/scheduler.md": "edited\n",
		".lotan/skills/new.md":       "added\n",
		".lotan/skills/moved.md":     "to be renamed\n",
		".lotan/skills/old.md":       "<absent>",
		".lotan/skills/mv.md":        "<absent>",
		"rust/crates/other.rs":       "<absent>",
		"internal/foo.go":            "package foo // staged\n",
		"internal/bar.go":            "package bar // unstaged\n",
		"scratch.txt":                "untracked\n",
	} {
		if got := read(t, cfg.RepoRoot, path); got != body {
			t.Errorf("%s = %q, want %q", path, got, body)
		}
	}
	status := realGit(t, cfg.RepoRoot, "status", "--porcelain")
	if status != " M internal/bar.go\nM  internal/foo.go\n?? scratch.txt\n" {
		t.Errorf("status after sync = %q, want only the agent's own work", status)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 updates worker worktrees via targeted skill sync commits
func TestRealSyncSkipsWatchedPathsTheBranchModifiedOrLeftDirty(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, ".lotan/skills/b.md", "b\n")
	realCommit(t, origin, ".lotan/skills/c.md", "c\n")
	Fetch(cfg, nil)
	realGit(t, cfg.RepoRoot, "merge", "--no-edit", "origin/main")
	realCommit(t, cfg.RepoRoot, ".lotan/skills/b.md", "b, the worker's\n")
	write(t, cfg.RepoRoot, ".lotan/skills/c.md", "c, dirty\n")
	realCommit(t, origin, ".lotan/skills/scheduler.md", "a, upstream\n")
	realCommit(t, origin, ".lotan/skills/b.md", "b, upstream\n")
	realCommit(t, origin, ".lotan/skills/c.md", "c, upstream\n")
	Fetch(cfg, nil)

	out := Refresh(cfg, worker(cfg), nil)

	if out.Action != Synced ||
		!reflect.DeepEqual(out.UpdatedPaths, []string{".lotan/skills/scheduler.md"}) ||
		!reflect.DeepEqual(out.SkippedPaths, []string{".lotan/skills/b.md", ".lotan/skills/c.md"}) {
		t.Fatalf("outcome = %+v", out)
	}
	if got := read(t, cfg.RepoRoot, ".lotan/skills/scheduler.md"); got != "a, upstream\n" {
		t.Errorf("synced file = %q", got)
	}
	if b, c := read(t, cfg.RepoRoot, ".lotan/skills/b.md"), read(t, cfg.RepoRoot, ".lotan/skills/c.md"); b != "b, the worker's\n" || c != "c, dirty\n" {
		t.Errorf("skipped files were overwritten: b=%q c=%q", b, c)
	}

	// With only skipped paths left, nothing is committed at all.
	head := rev(t, cfg.RepoRoot, "HEAD")
	again := Refresh(cfg, worker(cfg), nil)
	if again.Action != Skipped || !reflect.DeepEqual(again.SkippedPaths, out.SkippedPaths) || rev(t, cfg.RepoRoot, "HEAD") != head {
		t.Fatalf("second pass = %+v", again)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 updates worker worktrees via targeted skill sync commits
func TestRealSequentialSyncsUpdateTheSameFileAgain(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, ".lotan/skills/scheduler.md", "V1\n")
	Fetch(cfg, nil)
	if out := Refresh(cfg, worker(cfg), nil); out.Action != Synced {
		t.Fatalf("first sync = %+v", out)
	}
	realCommit(t, cfg.RepoRoot, "rust/crates/thing.rs", "more of the run's work\n")
	realCommit(t, origin, ".lotan/skills/scheduler.md", "V2\n")
	Fetch(cfg, nil)

	out := Refresh(cfg, worker(cfg), nil)

	if out.Action != Synced || !reflect.DeepEqual(out.UpdatedPaths, []string{".lotan/skills/scheduler.md"}) {
		t.Fatalf("second sync = %+v", out)
	}
	if got := read(t, cfg.RepoRoot, ".lotan/skills/scheduler.md"); got != "V2\n" {
		t.Errorf("watched file = %q, want V2", got)
	}
	if out := Refresh(cfg, worker(cfg), nil); out.Action != Current {
		t.Errorf("third pass = %+v, want current", out)
	}
}

func TestRealSyncReplacesAFileWithADirectory(t *testing.T) {
	// --no-renames decomposes the base ref's change into a delete and an add,
	// and deletions land first so the file can become a directory.
	requireGit(t)
	cfg, origin := cloned(t)
	realGit(t, origin, "rm", "-q", ".lotan/skills/scheduler.md")
	realCommit(t, origin, ".lotan/skills/scheduler.md/index.md", "now a directory\n")
	Fetch(cfg, nil)

	out := Refresh(cfg, worker(cfg), nil)

	if out.Action != Synced || !reflect.DeepEqual(out.UpdatedPaths, []string{".lotan/skills/scheduler.md", ".lotan/skills/scheduler.md/index.md"}) {
		t.Fatalf("outcome = %+v", out)
	}
	if got := read(t, cfg.RepoRoot, ".lotan/skills/scheduler.md/index.md"); got != "now a directory\n" {
		t.Errorf("file = %q", got)
	}
	if status := realGit(t, cfg.RepoRoot, "status", "--porcelain"); status != "" {
		t.Errorf("status = %q, want clean", status)
	}
}

func TestRealSyncSkipsAFileToDirectorySwapOverAWorkerCommittedFile(t *testing.T) {
	// The base ref's new path scheduler.md/index.md is not itself a path the
	// worker committed, but it collides with one: syncing it would drop the
	// worker's scheduler.md from the tree.
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "the worker's runbook\n")
	realGit(t, origin, "rm", "-q", ".lotan/skills/scheduler.md")
	realCommit(t, origin, ".lotan/skills/scheduler.md/index.md", "now a directory\n")
	Fetch(cfg, nil)
	head := rev(t, cfg.RepoRoot, "HEAD")

	out := Refresh(cfg, worker(cfg), nil)

	if out.Action != Skipped || !reflect.DeepEqual(out.SkippedPaths, []string{".lotan/skills/scheduler.md", ".lotan/skills/scheduler.md/index.md"}) {
		t.Fatalf("outcome = %+v", out)
	}
	if rev(t, cfg.RepoRoot, "HEAD") != head {
		t.Errorf("HEAD moved")
	}
	if got := read(t, cfg.RepoRoot, ".lotan/skills/scheduler.md"); got != "the worker's runbook\n" {
		t.Errorf("worker's file = %q", got)
	}
}

func TestRealSyncRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, cfg config.Config, tg *Target)
		detail string
	}{
		{"held", func(t *testing.T, cfg config.Config, tg *Target) { tg.Held = true }, HoldRefusal},
		{"detached", func(t *testing.T, cfg config.Config, tg *Target) {
			realGit(t, cfg.RepoRoot, "checkout", "-q", "--detach")
		}, "a detached HEAD"},
		{"merge in progress", func(t *testing.T, cfg config.Config, tg *Target) {
			gitDir := rev(t, cfg.RepoRoot, "--absolute-git-dir")
			if err := os.WriteFile(filepath.Join(gitDir, "MERGE_HEAD"), []byte(rev(t, cfg.RepoRoot, "HEAD")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "a MERGE_HEAD is in progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireGit(t)
			cfg, origin := cloned(t)
			realCommit(t, origin, ".lotan/skills/scheduler.md", "edited\n")
			Fetch(cfg, nil)
			tg := worker(cfg)
			tc.setup(t, cfg, &tg)
			before := rev(t, cfg.RepoRoot, "HEAD")

			out := Refresh(cfg, tg, nil)

			if out.Action != Skipped || out.Detail != tc.detail || out.Commits != 1 {
				t.Fatalf("outcome = %+v", out)
			}
			if rev(t, cfg.RepoRoot, "HEAD") != before || read(t, cfg.RepoRoot, ".lotan/skills/scheduler.md") != "the runbook\n" {
				t.Error("a refused checkout was touched")
			}
		})
	}
}

func TestRealSyncThatCannotWriteTheWorktreeRollsTheBranchBack(t *testing.T) {
	// The agent is running its own git command, so index.lock exists: the
	// sync commit is built in its own index, but the worktree cannot take it.
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, ".lotan/skills/scheduler.md", "edited\n")
	Fetch(cfg, nil)
	gitDir := rev(t, cfg.RepoRoot, "--absolute-git-dir")
	if err := os.WriteFile(filepath.Join(gitDir, "index.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	before := rev(t, cfg.RepoRoot, "HEAD")

	out := Refresh(cfg, worker(cfg), nil)

	if out.Action != Failed || out.Head != "" || !strings.Contains(out.Detail, "rolled back") {
		t.Fatalf("outcome = %+v", out)
	}
	if rev(t, cfg.RepoRoot, "HEAD") != before || read(t, cfg.RepoRoot, ".lotan/skills/scheduler.md") != "the runbook\n" {
		t.Error("the branch or worktree moved")
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#`[refresh] paths` scopes targeted worker skill sync
func TestRealCommitOutsideTheWatchedPathsMovesNothing(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realCommit(t, origin, "rust/crates/other.rs", "unrelated to any agent\n")
	before := rev(t, cfg.RepoRoot, "HEAD")

	Fetch(cfg, nil)
	outcome := Refresh(cfg, worker(cfg), nil)

	if outcome.Action != Current || rev(t, cfg.RepoRoot, "HEAD") != before {
		t.Fatalf("outcome = %+v", outcome)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#`[refresh] paths` scopes targeted worker skill sync
func TestRealSyncFollowsAnOverlayOnlyChange(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	const rel = ".agents/overlay/skills/local-guide.md"
	realCommit(t, origin, rel, "# Repo guide\n")
	Fetch(cfg, nil)

	out := Refresh(cfg, worker(cfg), nil)

	if out.Action != Synced || read(t, cfg.RepoRoot, rel) != "# Repo guide\n" {
		t.Fatalf("refresh = %+v", out)
	}
}

func TestRealWorkerSyncsFromItsRecordedBaseRefNotTheConfiguredOne(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realGit(t, origin, "switch", "-q", "-c", "epic/e1")
	realCommit(t, origin, ".lotan/skills/scheduler.md", "the epic runbook\n")
	realGit(t, origin, "switch", "-q", "main")
	tree := filepath.Join(filepath.Dir(cfg.RepoRoot), "wt-epic")
	Fetch(cfg, nil)
	realGit(t, cfg.RepoRoot, "worktree", "add", "-q", tree, "-b", "sched/epic", "origin/main")

	if out := Refresh(cfg, Target{Label: "e", Path: tree, RunID: "e"}, nil); out.Action != Current {
		t.Fatalf("against main: %+v", out)
	}
	out := Refresh(cfg, Target{Label: "e", Path: tree, RunID: "e", BaseRef: "origin/epic/e1"}, nil)

	if out.Action != Synced || !strings.Contains(out.Detail, "origin/epic/e1") || read(t, tree, ".lotan/skills/scheduler.md") != "the epic runbook\n" {
		t.Fatalf("against the epic base: %+v", out)
	}
}

// -- primary checkout ----------------------------------------------------------

// onMain puts the clone's primary checkout on main, behind origin/main by one
// unwatched commit.
func onMain(t *testing.T) (config.Config, string, Target) {
	t.Helper()
	cfg, origin := cloned(t)
	realGit(t, cfg.RepoRoot, "checkout", "-q", "main")
	realCommit(t, origin, "rust/crates/other.rs", "upstream\n")
	Fetch(cfg, nil)
	return cfg, origin, Target{Label: RepoLabel, Path: cfg.RepoRoot, Primary: true}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files
func TestRealPrimaryFastForwardsPastBeadsAndPiRuntimeNoise(t *testing.T) {
	requireGit(t)
	cfg, _, primary := onMain(t)
	write(t, cfg.RepoRoot, ".beads/issues.db", "runtime\n")
	write(t, cfg.RepoRoot, ".pi/session.json", "runtime\n")

	out := Refresh(cfg, primary, nil)

	if out.Action != Synced || out.Commits != 1 || rev(t, cfg.RepoRoot, "HEAD") != rev(t, cfg.RepoRoot, "origin/main") {
		t.Fatalf("outcome = %+v", out)
	}
	if read(t, cfg.RepoRoot, ".beads/issues.db") != "runtime\n" || read(t, cfg.RepoRoot, ".pi/session.json") != "runtime\n" {
		t.Error("runtime noise was disturbed")
	}
}

func TestRealPrimaryMergesADivergedMainCleanly(t *testing.T) {
	requireGit(t)
	cfg, _, primary := onMain(t)
	realCommit(t, cfg.RepoRoot, "notes.md", "a human's local commit\n")
	local := rev(t, cfg.RepoRoot, "HEAD")

	out := Refresh(cfg, primary, nil)

	if out.Action != Synced || out.HeadSHA != local || out.Head != rev(t, cfg.RepoRoot, "HEAD") {
		t.Fatalf("outcome = %+v", out)
	}
	if rev(t, cfg.RepoRoot, "HEAD^1") != local || rev(t, cfg.RepoRoot, "HEAD^2") != rev(t, cfg.RepoRoot, "origin/main") {
		t.Error("HEAD is not a merge of the local commit and origin/main")
	}
}

// failingStatus is real git, except that `git status` fails.
type failingStatus struct{}

func (failingStatus) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if slices.Contains(argv, "status") {
		return process.CommandResult{Argv: argv, ReturnCode: 128, Stderr: "fatal: transient"}, nil
	}
	return process.Default.Run(argv, opts)
}

func TestRealPrimaryWithAnUnreadableStatusFailsRatherThanNeedingMainSync(t *testing.T) {
	requireGit(t)
	cfg, _, primary := onMain(t)
	head := rev(t, cfg.RepoRoot, "HEAD")

	out := Refresh(cfg, primary, failingStatus{})

	if out.Action != Failed || out.Detail != "could not read the working tree's status" || rev(t, cfg.RepoRoot, "HEAD") != head {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestRealPrimaryNeedsMainSyncAndIsLeftAsItWas(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, cfg config.Config, origin string)
		detail string
	}{
		{"conflict", func(t *testing.T, cfg config.Config, origin string) {
			realCommit(t, cfg.RepoRoot, "rust/crates/other.rs", "ours\n")
		}, "merge conflicts with origin/main"},
		{"overlapping tracked dirty file", func(t *testing.T, cfg config.Config, origin string) {
			realCommit(t, origin, ".lotan/skills/scheduler.md", "upstream edit\n")
			Fetch(cfg, nil)
			write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "a human's edit\n")
		}, "dirty files overlap incoming changes"},
		{"overlapping untracked file outside the runtime noise", func(t *testing.T, cfg config.Config, origin string) {
			write(t, cfg.RepoRoot, "rust/crates/other.rs", "a human's untracked file\n")
		}, "dirty files overlap incoming changes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireGit(t)
			cfg, origin, primary := onMain(t)
			tc.setup(t, cfg, origin)
			before := rev(t, cfg.RepoRoot, "HEAD")
			status := realGit(t, cfg.RepoRoot, "status", "--porcelain")

			out := Refresh(cfg, primary, nil)

			if out.Action != NeedsMainSync || out.Detail != tc.detail || out.HeadSHA != before || out.BaseSHA != rev(t, cfg.RepoRoot, "origin/main") || out.Head != "" {
				t.Fatalf("outcome = %+v", out)
			}
			if rev(t, cfg.RepoRoot, "HEAD") != before || realGit(t, cfg.RepoRoot, "status", "--porcelain") != status {
				t.Error("the primary checkout was left changed")
			}
			if marker := inProgress(primary, process.Default); marker != "" {
				t.Errorf("left a %s behind", marker)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files
func TestRealPrimaryDisjointDirtyFilesDoNotTriggerMainSync(t *testing.T) {
	t.Run("fast-forwards cleanly while preserving disjoint staged, unstaged, and untracked files", func(t *testing.T) {
		requireGit(t)
		cfg, _, primary := onMain(t)
		write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "unstaged edit\n")
		write(t, cfg.RepoRoot, "staged.txt", "staged file\n")
		realGit(t, cfg.RepoRoot, "add", "staged.txt")
		write(t, cfg.RepoRoot, "scratch.txt", "untracked file\n")

		out := Refresh(cfg, primary, nil)

		if out.Action != Synced || out.Commits != 1 || rev(t, cfg.RepoRoot, "HEAD") != rev(t, cfg.RepoRoot, "origin/main") {
			t.Fatalf("outcome = %+v, want Synced to origin/main", out)
		}
		if read(t, cfg.RepoRoot, "rust/crates/other.rs") != "upstream\n" {
			t.Errorf("incoming file not updated: %q", read(t, cfg.RepoRoot, "rust/crates/other.rs"))
		}
		if read(t, cfg.RepoRoot, ".lotan/skills/scheduler.md") != "unstaged edit\n" ||
			read(t, cfg.RepoRoot, "staged.txt") != "staged file\n" ||
			read(t, cfg.RepoRoot, "scratch.txt") != "untracked file\n" {
			t.Error("disjoint dirty files were disturbed")
		}
	})

	t.Run("diverged branch with disjoint tracked dirty file skips without spawning main-sync", func(t *testing.T) {
		requireGit(t)
		cfg, _, primary := onMain(t)
		realCommit(t, cfg.RepoRoot, "notes.md", "local commit\n")
		write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "unstaged edit\n")
		before := rev(t, cfg.RepoRoot, "HEAD")
		status := realGit(t, cfg.RepoRoot, "status", "--porcelain")

		out := Refresh(cfg, primary, nil)

		if out.Action != Skipped {
			t.Fatalf("outcome = %+v, want Skipped", out)
		}
		if rev(t, cfg.RepoRoot, "HEAD") != before || realGit(t, cfg.RepoRoot, "status", "--porcelain") != status {
			t.Error("diverged dirty primary checkout was modified")
		}
	})
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files
func TestRealPrimaryOnAnotherBranchFastForwardsMainRefOnly(t *testing.T) {
	requireGit(t)
	cfg, origin := cloned(t)
	realGit(t, cfg.RepoRoot, "checkout", "-q", "-b", "feature/wip")
	write(t, cfg.RepoRoot, "rust/crates/thing.rs", "dirty wip\n")
	realCommit(t, origin, "rust/crates/other.rs", "upstream\n")
	Fetch(cfg, nil)
	head := rev(t, cfg.RepoRoot, "HEAD")
	primary := Target{Label: RepoLabel, Path: cfg.RepoRoot, Primary: true}

	out := Refresh(cfg, primary, nil)

	if out.Action != Synced || rev(t, cfg.RepoRoot, "refs/heads/main") != rev(t, cfg.RepoRoot, "origin/main") {
		t.Fatalf("outcome = %+v", out)
	}
	branch := strings.TrimSpace(realGit(t, cfg.RepoRoot, "symbolic-ref", "--short", "HEAD"))
	if branch != "feature/wip" || rev(t, cfg.RepoRoot, "HEAD") != head || read(t, cfg.RepoRoot, "rust/crates/thing.rs") != "dirty wip\n" || read(t, cfg.RepoRoot, "rust/crates/other.rs") != "<absent>" {
		t.Error("the checked-out branch or working tree was touched")
	}
	if again := Refresh(cfg, primary, nil); again.Action != Current {
		t.Errorf("second pass = %+v", again)
	}
}

func TestRealPrimaryOnAnotherBranchLeavesMainAloneWhenItCannotFastForward(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, cfg config.Config)
	}{
		{"main has local commits", func(t *testing.T, cfg config.Config) {
			realGit(t, cfg.RepoRoot, "checkout", "-q", "main")
			realCommit(t, cfg.RepoRoot, "notes.md", "local\n")
			realGit(t, cfg.RepoRoot, "checkout", "-q", "sched/a1")
		}},
		{"main is checked out in another worktree", func(t *testing.T, cfg config.Config) {
			realGit(t, cfg.RepoRoot, "worktree", "add", "-q", filepath.Join(filepath.Dir(cfg.RepoRoot), "main-wt"), "main")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireGit(t)
			cfg, origin := cloned(t)
			tc.setup(t, cfg)
			realCommit(t, origin, "rust/crates/other.rs", "upstream\n")
			Fetch(cfg, nil)
			main := rev(t, cfg.RepoRoot, "refs/heads/main")

			out := Refresh(cfg, Target{Label: RepoLabel, Path: cfg.RepoRoot, Primary: true}, nil)

			if out.Action != Skipped || rev(t, cfg.RepoRoot, "refs/heads/main") != main {
				t.Fatalf("outcome = %+v", out)
			}
		})
	}
}
