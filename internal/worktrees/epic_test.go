package worktrees

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

// epicRepo is realRepo with a remote-qualified base ref, the shape the
// scheduler runs with.
func epicRepo(t *testing.T) (*config.Config, string) {
	t.Helper()
	cfg, repo := realRepo(t, ".vault_pass\n", false)
	cfg.Worktree.BaseRef = "origin/main"
	cfg.Worktree.CopyPaths = nil
	return cfg, repo
}

func remoteHas(t *testing.T, repo, branch string) bool {
	t.Helper()
	return strings.TrimSpace(realGit(t, repo, "ls-remote", "--heads", "origin", branch)) != ""
}

func TestEnsureEpicBranchCreatesTheBranchFromBaseRefOnce(t *testing.T) {
	cfg, repo := epicRepo(t)

	baseRef, target, err := EnsureEpicBranch(cfg, "kwt", nil)
	if err != nil {
		t.Fatalf("EnsureEpicBranch: %v", err)
	}
	if baseRef != "origin/epic/kwt" || target != "epic/kwt" {
		t.Errorf("got (%q, %q)", baseRef, target)
	}
	if !remoteHas(t, repo, "epic/kwt") {
		t.Fatal("epic/kwt was not created on the remote")
	}
	want := strings.TrimSpace(realGit(t, repo, "rev-parse", "origin/main"))
	if got := strings.TrimSpace(realGit(t, repo, "rev-parse", "origin/epic/kwt")); got != want {
		t.Errorf("epic/kwt = %s, want origin/main %s", got, want)
	}

	// A second call must leave a branch that has since moved untouched.
	pushed := pushEpicCommit(t, repo)
	if _, _, err := EnsureEpicBranch(cfg, "kwt", nil); err != nil {
		t.Errorf("second call must be a no-op: %v", err)
	}
	remote := strings.Fields(realGit(t, repo, "ls-remote", "origin", "refs/heads/epic/kwt"))[0]
	if remote != pushed {
		t.Errorf("remote epic/kwt = %s, want the pushed %s", remote, pushed)
	}
	if got := strings.TrimSpace(realGit(t, repo, "rev-parse", "origin/epic/kwt")); got != pushed {
		t.Errorf("tracking ref origin/epic/kwt = %s, want %s", got, pushed)
	}
}

// A remote branch deleted after its merge leaves a stale tracking ref locally
// (fetch does not prune); the branch must be recreated, not assumed present.
func TestEnsureEpicBranchRecreatesABranchDeletedOnTheRemote(t *testing.T) {
	cfg, repo := epicRepo(t)
	if _, _, err := EnsureEpicBranch(cfg, "kwt", nil); err != nil {
		t.Fatal(err)
	}
	// Delete the branch inside the bare remote: `push --delete` would also drop
	// the local tracking ref, hiding the stale-ref condition under test.
	origin := strings.TrimSpace(realGit(t, repo, "remote", "get-url", "origin"))
	realGit(t, origin, "branch", "-D", "epic/kwt")
	if remoteHas(t, repo, "epic/kwt") {
		t.Fatal("fixture failed to delete the remote branch")
	}
	realGit(t, repo, "rev-parse", "--verify", "refs/remotes/origin/epic/kwt") // stale tracking ref must remain

	if _, _, err := EnsureEpicBranch(cfg, "kwt", nil); err != nil {
		t.Fatalf("EnsureEpicBranch: %v", err)
	}
	if !remoteHas(t, repo, "epic/kwt") {
		t.Error("a stale tracking ref was mistaken for a live remote branch")
	}
}

// pushEpicCommit adds a commit to origin's epic/kwt through another clone and
// returns its sha.
func pushEpicCommit(t *testing.T, repo string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	realGit(t, repo, "clone", strings.TrimSpace(realGit(t, repo, "remote", "get-url", "origin")), other)
	realGit(t, other, "switch", "epic/kwt")
	writeFile(t, filepath.Join(other, "epic.txt"), "epic work\n")
	realGit(t, other, "add", "epic.txt")
	realGit(t, other, "commit", "-m", "epic work")
	realGit(t, other, "push", "origin", "epic/kwt")
	return strings.TrimSpace(realGit(t, other, "rev-parse", "HEAD"))
}

// racingRunner lets another process create the epic branch, with different
// content, between EnsureEpicBranch's existence check and its push, so the
// push is rejected as non-fast-forward.
type racingRunner struct {
	rival, branch string
	raced         bool
	t             *testing.T
}

func (r *racingRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if !r.raced && len(argv) > 4 && argv[3] == "push" {
		r.raced = true
		realGit(r.t, r.rival, "switch", "-c", r.branch)
		writeFile(r.t, filepath.Join(r.rival, "rival.txt"), "rival\n")
		realGit(r.t, r.rival, "add", "rival.txt")
		realGit(r.t, r.rival, "commit", "-m", "rival")
		realGit(r.t, r.rival, "push", "origin", r.branch)
	}
	return process.Default.Run(argv, opts)
}

func TestEnsureEpicBranchTreatsLosingACreationRaceAsSuccess(t *testing.T) {
	cfg, repo := epicRepo(t)
	rival := filepath.Join(t.TempDir(), "rival")
	realGit(t, repo, "clone", strings.TrimSpace(realGit(t, repo, "remote", "get-url", "origin")), rival)
	runner := &racingRunner{rival: rival, branch: "epic/kwt", t: t}

	baseRef, target, err := EnsureEpicBranch(cfg, "kwt", runner)
	if err != nil {
		t.Fatalf("a lost creation race must succeed: %v", err)
	}
	if !runner.raced {
		t.Fatal("fixture never raced the push")
	}
	if baseRef != "origin/epic/kwt" || target != "epic/kwt" {
		t.Errorf("got (%q, %q)", baseRef, target)
	}
}

func TestEnsureEpicBranchFailsWhenPushFailsAndBranchIsAbsent(t *testing.T) {
	cfg, repo := epicRepo(t)
	realGit(t, repo, "remote", "set-url", "--push", "origin", filepath.Join(t.TempDir(), "missing.git"))

	if _, _, err := EnsureEpicBranch(cfg, "kwt", nil); err == nil {
		t.Fatal("expected the push error")
	}
}

func TestEnsureEpicBranchRejectsUnsafeIDs(t *testing.T) {
	cfg, repo := epicRepo(t)
	for _, id := range []string{"", "-x", "a/b", "..", "a..b", "a b", "x.lock"} {
		if _, _, err := EnsureEpicBranch(cfg, id, nil); err == nil {
			t.Errorf("id %q accepted", id)
		}
	}
	if remoteHas(t, repo, "epic/-x") {
		t.Error("a rejected id reached the remote")
	}
}

func TestEnsureWithBaseBranchesFromTheSuppliedBase(t *testing.T) {
	cfg, repo := epicRepo(t)
	if _, _, err := EnsureEpicBranch(cfg, "kwt", nil); err != nil {
		t.Fatal(err)
	}
	pushEpicCommit(t, repo)

	wt, err := EnsureWithBase(cfg, "tevel-e1", "origin/epic/kwt", nil)
	if err != nil {
		t.Fatalf("EnsureWithBase: %v", err)
	}
	if got := strings.TrimSpace(realGit(t, wt.Path, "rev-parse", "HEAD")); got != strings.TrimSpace(realGit(t, repo, "rev-parse", "origin/epic/kwt")) {
		t.Errorf("worktree HEAD %s is not origin/epic/kwt", got)
	}
}
