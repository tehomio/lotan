package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

// Snapshot only pre-existing local branches: creation may add a scheduler
// branch and refresh remote refs, but must not move the requester's refs.
func primarySnapshot(t *testing.T, repo string) map[string]string {
	t.Helper()
	state := map[string]string{
		"branch":   realGit(t, repo, "symbolic-ref", "HEAD"),
		"head":     realGit(t, repo, "rev-parse", "HEAD"),
		"main":     realGit(t, repo, "rev-parse", "refs/heads/main"),
		"feature":  realGit(t, repo, "rev-parse", "refs/heads/feature"),
		"staged":   realGit(t, repo, "diff", "--cached", "--binary"),
		"unstaged": realGit(t, repo, "diff", "--binary"),
		"status":   realGit(t, repo, "status", "--porcelain", "--untracked-files=all"),
		"stashes":  realGit(t, repo, "stash", "list"),
	}
	for _, rel := range []string{".git/index", "docs/a.md", "untracked.bin", "infra/ansible/.vault_pass"} {
		data, err := os.ReadFile(filepath.Join(repo, rel))
		if err != nil {
			t.Fatal(err)
		}
		state[rel] = string(data)
	}
	return state
}

func assertPrimaryUnchanged(t *testing.T, repo string, before map[string]string) {
	t.Helper()
	after := primarySnapshot(t, repo)
	for key, want := range before {
		if after[key] != want {
			t.Errorf("primary %s changed", key)
		}
	}
}

// Advance origin through a separate clone, then leave primary on a local
// feature commit with staged, unstaged and untracked changes. The tracking ref
// stays stale until Ensure fetches. The existing realRepo helper isolates Git
// configuration, explicitly initializes main, and sets up credential copying.
func advancedOriginAndDirtyPrimary(t *testing.T) (*config.Config, string, string, string) {
	t.Helper()
	cfg, repo := realRepo(t, ".vault_pass\n", false)
	cfg.Worktree.BaseRef = "origin/main"
	oldRemote := realGit(t, repo, "rev-parse", "origin/main")
	publisher := filepath.Join(t.TempDir(), "publisher")
	origin := strings.TrimSpace(realGit(t, repo, "remote", "get-url", "origin"))
	realGit(t, repo, "clone", origin, publisher)
	writeFile(t, filepath.Join(publisher, "remote.txt"), "remote advance\n")
	realGit(t, publisher, "add", "remote.txt")
	realGit(t, publisher, "commit", "-m", "remote advance")
	realGit(t, publisher, "push", "origin", "main")
	remoteHead := realGit(t, publisher, "rev-parse", "HEAD")
	if remoteHead == oldRemote || realGit(t, repo, "rev-parse", "origin/main") != oldRemote {
		t.Fatal("fixture must have advanced origin and stale primary tracking refs")
	}

	realGit(t, repo, "switch", "-c", "feature")
	writeFile(t, filepath.Join(repo, "local.txt"), "local commit\n")
	realGit(t, repo, "add", "local.txt")
	realGit(t, repo, "commit", "-m", "local feature")
	writeFile(t, filepath.Join(repo, "docs/a.md"), "staged change\n")
	realGit(t, repo, "add", "docs/a.md")
	writeFile(t, filepath.Join(repo, "docs/a.md"), "staged plus unstaged\n")
	writeFile(t, filepath.Join(repo, "untracked.bin"), "untracked\x00bytes\n")
	before := primarySnapshot(t, repo)
	if before["head"] == remoteHead || before["staged"] == "" || before["unstaged"] == "" || !strings.Contains(before["status"], "untracked.bin") {
		t.Fatal("fixture must have distinct local HEAD and genuine staged/unstaged/untracked changes")
	}
	return cfg, repo, oldRemote, remoteHead
}

func TestFreshCreationFetchesOriginMainWithoutChangingDirtyFeaturePrimary(t *testing.T) {
	cfg, repo, _, remoteHead := advancedOriginAndDirtyPrimary(t)
	before := primarySnapshot(t, repo)

	wt, err := Ensure(cfg, "tevel-a1", process.Default)

	if err != nil || !wt.Created {
		t.Fatalf("Ensure = %+v / %v, want fresh creation", wt, err)
	}
	if got := realGit(t, wt.Path, "rev-parse", "HEAD"); got != remoteHead {
		t.Errorf("created HEAD = %s, want fetched remote %s", got, remoteHead)
	}
	if got := realGit(t, repo, "rev-parse", "origin/main"); got != remoteHead {
		t.Errorf("origin/main = %s, want %s", got, remoteHead)
	}
	assertPrimaryUnchanged(t, repo, before)
}

func TestFailedFetchWithWarmRefsCreatesNoWorktreeOrBranch(t *testing.T) {
	cfg, repo, oldRemote, _ := advancedOriginAndDirtyPrimary(t)
	realGit(t, repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	before := primarySnapshot(t, repo)
	path, branch, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatal(err)
	}

	wt, err := Ensure(cfg, "tevel-a1", process.Default)

	var failed *process.CommandFailed
	if !errors.As(err, &failed) || !strings.Contains(strings.Join(failed.Result.Argv, " "), "fetch origin") {
		t.Fatalf("Ensure = %+v / %v, want fetch failure", wt, err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("failed fetch created worktree: %v", statErr)
	}
	if refs := realGit(t, repo, "for-each-ref", "refs/heads/"+branch); refs != "" {
		t.Errorf("failed fetch created branch: %s", refs)
	}
	if list := realGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, path) {
		t.Errorf("failed fetch registered worktree: %s", list)
	}
	if got := realGit(t, repo, "rev-parse", "origin/main"); got != oldRemote {
		t.Errorf("warm ref = %s, want unchanged %s", got, oldRemote)
	}
	assertPrimaryUnchanged(t, repo, before)
}
