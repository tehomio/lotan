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

func epicConfig(template string) *config.Config {
	cfg := &config.Config{}
	cfg.Worktree.EpicBranchTemplate = template
	return cfg
}

func TestEpicBranchNameRendersTheTemplate(t *testing.T) {
	for _, tc := range []struct {
		template, id, want string
	}{
		{"", "tevel-e1", "epic/tevel-e1"},
		{"team/{slug}/integration", "tevel-E1.2", "team/e1-2/integration"},
	} {
		got, err := EpicBranchName(epicConfig(tc.template), tc.id)
		if err != nil || got != tc.want {
			t.Errorf("EpicBranchName(%q, %q) = %q, %v; want %q", tc.template, tc.id, got, err, tc.want)
		}
	}
}

func TestEpicBranchNameRefusesUnsafeRefs(t *testing.T) {
	for name, tc := range map[string]struct{ template, id string }{
		"leading dash":        {"-{id}", "e1"},
		"dotdot":              {"epic/..{id}", "e1"},
		"lock suffix":         {"epic/{id}.lock", "e1"},
		"hidden component":    {"epic/.{id}", "e1"},
		"whitespace":          {"epic {id}", "e1"},
		"colon":               {"epic:{id}", "e1"},
		"reflog syntax":       {"epic@{{id}", "e1"},
		"trailing slash":      {"epic/{id}/", "e1"},
		"unknown placeholder": {"epic/{team}", "e1"},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := EpicBranchName(epicConfig(tc.template), tc.id); err == nil {
				t.Errorf("EpicBranchName(%q, %q) = %q, want a refusal", tc.template, tc.id, got)
			}
		})
	}
}

func TestExternalRefTemplatesExpandAndFallBackToTheSlug(t *testing.T) {
	cfg := &config.Config{}
	cfg.RepoRoot = t.TempDir()
	cfg.Worktree.Root = ".."
	cfg.Worktree.NameTemplate = "wt-{external_slug}"
	cfg.Worktree.BranchTemplate = "feat/{external_ref}"
	for _, tc := range []struct {
		name, ref, wantName, wantBranch string
	}{
		{"external ref", "PROJ-123", "wt-proj-123", "feat/PROJ-123"},
		{"no ref falls back to slug", "", "wt-a1", "feat/a1"},
		{"trailing dot is not a valid ref", "A.", "wt-a", "feat/a"},
		{"unsafe ref cannot climb out", "../../etc/x", "wt-etc-x", "feat/etc-x"},
		{"option-shaped ref", "-rf", "wt-rf", "feat/rf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, branch, err := PathsForExternalRef(cfg, "tevel-a1", 1, tc.ref)
			if err != nil {
				t.Fatalf("PathsForExternalRef: %v", err)
			}
			if filepath.Base(path) != tc.wantName || branch != tc.wantBranch {
				t.Errorf("got %s on %s, want %s on %s", filepath.Base(path), branch, tc.wantName, tc.wantBranch)
			}
			if !strings.HasPrefix(path, filepath.Dir(cfg.RepoRoot)) {
				t.Errorf("path %q left the worktree root", path)
			}
		})
	}
	// A generation 2 retry stays distinct from generation 1 even though the
	// templates never mention {slug}.
	_, b1, _ := PathsForExternalRef(cfg, "tevel-a1", 1, "PROJ-1")
	_, b2, _ := PathsForExternalRef(cfg, "tevel-a1", 2, "PROJ-1")
	if b1 == b2 {
		t.Errorf("generation 1 and 2 share branch %q", b1)
	}
	// With no reference the placeholder falls back to the generation slug,
	// which already makes the name unique: no second suffix.
	if _, b, _ := PathsForExternalRef(cfg, "tevel-a1", 2, ""); b != "feat/a1-g2" {
		t.Errorf("generation 2 without a reference branch = %q, want feat/a1-g2", b)
	}
}
