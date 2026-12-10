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

	if _, _, err := EnsureEpicBranch(cfg, "kwt", nil); err != nil {
		t.Errorf("second call must be a no-op: %v", err)
	}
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
	for _, id := range []string{"", "-x", "--upload-pack=evil", "a/b", "..", "a..b", "a b", "x.lock"} {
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
	// Move the epic branch ahead of main through another clone.
	other := filepath.Join(t.TempDir(), "other")
	realGit(t, repo, "clone", strings.TrimSpace(realGit(t, repo, "remote", "get-url", "origin")), other)
	realGit(t, other, "switch", "epic/kwt")
	writeFile(t, filepath.Join(other, "epic.txt"), "epic work\n")
	realGit(t, other, "add", "epic.txt")
	realGit(t, other, "commit", "-m", "epic work")
	realGit(t, other, "push", "origin", "epic/kwt")

	wt, err := EnsureWithBase(cfg, "tevel-e1", "origin/epic/kwt", nil)
	if err != nil {
		t.Fatalf("EnsureWithBase: %v", err)
	}
	if got := strings.TrimSpace(realGit(t, wt.Path, "rev-parse", "HEAD")); got != strings.TrimSpace(realGit(t, repo, "rev-parse", "origin/epic/kwt")) {
		t.Errorf("worktree HEAD %s is not origin/epic/kwt", got)
	}

	gen, err := EnsureForGenerationWithBase(cfg, "tevel-e2", 2, "", nil)
	if err != nil {
		t.Fatalf("EnsureForGenerationWithBase: %v", err)
	}
	if got := strings.TrimSpace(realGit(t, gen.Path, "rev-parse", "HEAD")); got != strings.TrimSpace(realGit(t, repo, "rev-parse", "origin/main")) {
		t.Errorf("empty base should default to origin/main, HEAD = %s", got)
	}
}
