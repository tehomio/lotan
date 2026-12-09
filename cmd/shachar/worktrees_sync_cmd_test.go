package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/worktrees"
)

type wtTestEnv struct {
	root    string
	bare    string
	primary string
	wt      string
}

func setupWorktreeGitEnv(t *testing.T) wtTestEnv {
	t.Helper()
	isolateEnvironment(t)
	for k, v := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_AUTHOR_NAME":     "Test",
		"GIT_AUTHOR_EMAIL":    "test@example.invalid",
		"GIT_COMMITTER_NAME":  "Test",
		"GIT_COMMITTER_EMAIL": "test@example.invalid",
		"GIT_EDITOR":          "true",
	} {
		t.Setenv(k, v)
	}
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	primary := filepath.Join(root, "primary")
	wt := filepath.Join(root, "wt-feat")

	runGitCmd(t, root, "init", "--bare", "-q", "-b", "main", bare)
	if err := os.MkdirAll(primary, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, primary, "init", "-q", "-b", "main")
	runGitCmd(t, primary, "remote", "add", "origin", bare)
	commitTestFile(t, primary, "base.txt", "v1\n", "init")
	runGitCmd(t, primary, "push", "-q", "-u", "origin", "main")
	return wtTestEnv{root: root, bare: bare, primary: primary, wt: wt}
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func commitTestFile(t *testing.T, repo, rel, content, msg string) string {
	t.Helper()
	p := filepath.Join(repo, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repo, "add", rel)
	runGitCmd(t, repo, "commit", "-m", msg)
	return runGitCmd(t, repo, "rev-parse", "HEAD")
}

func advanceOriginMain(t *testing.T, env wtTestEnv, rel, content string) string {
	t.Helper()
	pusher := filepath.Join(env.root, "pusher-"+strings.ReplaceAll(rel, "/", "_"))
	if _, err := os.Stat(pusher); os.IsNotExist(err) {
		runGitCmd(t, env.root, "clone", "-q", env.bare, pusher)
	} else {
		runGitCmd(t, pusher, "pull", "-q", "origin", "main")
	}
	sha := commitTestFile(t, pusher, rel, content, "upstream "+rel)
	runGitCmd(t, pusher, "push", "-q", "origin", "main")
	return sha
}

func decodeJSONMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", raw, err)
	}
	return m
}

func TestWorktreesSetupCreatesReusesAndRefusesProtected(t *testing.T) {
	env := setupWorktreeGitEnv(t)

	code, out, errs := runCapture(t, "worktrees", "setup", "--repo", env.primary, "--worktree", env.wt, "--branch", "feat/x")
	if code != worktrees.ExitOK || errs != "" {
		t.Fatalf("setup created: code=%d stderr=%q stdout=%q", code, errs, out)
	}
	if got := decodeJSONMap(t, out)["status"]; got != "created" {
		t.Fatalf("status = %v, want created", got)
	}
	if br := runGitCmd(t, env.wt, "branch", "--show-current"); br != "feat/x" {
		t.Fatalf("branch = %q, want feat/x", br)
	}

	code, out, _ = runCapture(t, "worktrees", "setup", "--repo", env.primary, "--worktree", env.wt, "--branch", "feat/x")
	if code != worktrees.ExitOK || decodeJSONMap(t, out)["status"] != "reused" {
		t.Fatalf("setup reused: code=%d stdout=%q", code, out)
	}

	code, out, _ = runCapture(t, "worktrees", "setup", "--repo", env.primary, "--worktree", env.wt, "--branch", "feat/other")
	if code != worktrees.ExitRefused || decodeJSONMap(t, out)["status"] != "worktree-mismatch" {
		t.Fatalf("setup mismatch: code=%d stdout=%q", code, out)
	}

	code, out, _ = runCapture(t, "worktrees", "setup", "--repo", env.primary, "--worktree", env.wt, "--branch", "main")
	if code != worktrees.ExitRefused || decodeJSONMap(t, out)["status"] != "main-branch" {
		t.Fatalf("setup protected: code=%d stdout=%q", code, out)
	}
}

func TestWorktreesSyncFetchesAndUpdates(t *testing.T) {
	for _, tc := range []struct {
		strategy string
		expected string
	}{
		{"merge", "merged"},
		{"rebase", "rebased"},
	} {
		t.Run(tc.strategy, func(t *testing.T) {
			env := setupWorktreeGitEnv(t)
			code, _, errs := runCapture(t, "worktrees", "setup", "--repo", env.primary, "--worktree", env.wt, "--branch", "feat/s")
			if code != worktrees.ExitOK {
				t.Fatalf("setup failed: code=%d stderr=%q", code, errs)
			}
			commitTestFile(t, env.wt, "feature.txt", "work\n", "feature commit")

			// Already current -> exit 0 even if dirty.
			scratch := filepath.Join(env.wt, "scratch.txt")
			if err := os.WriteFile(scratch, []byte("untracked\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			code, out, _ := runCapture(t, "worktrees", "sync", "--worktree", env.wt, "--strategy", tc.strategy)
			if code != worktrees.ExitOK || decodeJSONMap(t, out)["status"] != "current" {
				t.Fatalf("current: code=%d stdout=%q", code, out)
			}

			upstream := advanceOriginMain(t, env, "upstream.txt", "new\n")
			code, out, _ = runCapture(t, "worktrees", "sync", "--worktree", env.wt, "--strategy", tc.strategy)
			if code != worktrees.ExitRefused || decodeJSONMap(t, out)["status"] != "dirty" {
				t.Fatalf("dirty: code=%d stdout=%q", code, out)
			}
			if err := os.Remove(scratch); err != nil {
				t.Fatal(err)
			}

			code, out, _ = runCapture(t, "worktrees", "sync", "--worktree", env.wt, "--strategy", tc.strategy)
			if code != worktrees.ExitOK {
				t.Fatalf("sync: code=%d stdout=%q", code, out)
			}
			data := decodeJSONMap(t, out)
			if data["status"] != tc.expected || data["base"] != upstream {
				t.Fatalf("sync payload = %v, want status=%s base=%s", data, tc.expected, upstream)
			}
			if b, err := os.ReadFile(filepath.Join(env.wt, "upstream.txt")); err != nil || string(b) != "new\n" {
				t.Fatalf("upstream.txt = %q (%v)", string(b), err)
			}
		})
	}
}

func TestWorktreesSyncAbortsConflictAndRefusesPrimary(t *testing.T) {
	env := setupWorktreeGitEnv(t)
	if code, _, _ := runCapture(t, "worktrees", "setup", "--repo", env.primary, "--worktree", env.wt, "--branch", "feat/c"); code != worktrees.ExitOK {
		t.Fatalf("setup failed: %d", code)
	}
	commitTestFile(t, env.wt, "base.txt", "branch-side\n", "branch edit")
	advanceOriginMain(t, env, "base.txt", "main-side\n")

	code, out, _ := runCapture(t, "worktrees", "sync", "--worktree", env.wt)
	if code != worktrees.ExitConflict || decodeJSONMap(t, out)["status"] != "conflict" {
		t.Fatalf("conflict: code=%d stdout=%q", code, out)
	}
	if status := runGitCmd(t, env.wt, "status", "--porcelain"); status != "" {
		t.Fatalf("expected clean tree after conflict abort, got %q", status)
	}

	code, out, _ = runCapture(t, "worktrees", "sync", "--worktree", env.primary)
	if code != worktrees.ExitRefused || decodeJSONMap(t, out)["status"] != "primary-checkout" {
		t.Fatalf("primary: code=%d stdout=%q", code, out)
	}
}

func TestWorktreesCleanupAncestryAndForce(t *testing.T) {
	env := setupWorktreeGitEnv(t)
	if code, _, _ := runCapture(t, "worktrees", "setup", "--repo", env.primary, "--worktree", env.wt, "--branch", "feat/u"); code != worktrees.ExitOK {
		t.Fatalf("setup failed: %d", code)
	}
	commitTestFile(t, env.wt, "unmerged.txt", "wip\n", "unmerged")

	code, out, _ := runCapture(t, "worktrees", "cleanup", "--repo", env.primary, "--worktree", env.wt)
	if code != worktrees.ExitRefused || decodeJSONMap(t, out)["status"] != "not-merged" {
		t.Fatalf("not-merged: code=%d stdout=%q", code, out)
	}

	code, out, _ = runCapture(t, "worktrees", "cleanup", "--repo", env.primary, "--worktree", env.wt, "--force")
	if code != worktrees.ExitOK || decodeJSONMap(t, out)["status"] != "removed" {
		t.Fatalf("force cleanup: code=%d stdout=%q", code, out)
	}
	if _, err := os.Stat(env.wt); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists after cleanup")
	}

	wt2 := filepath.Join(env.root, "wt-merged")
	if code, _, _ := runCapture(t, "worktrees", "setup", "--repo", env.primary, "--worktree", wt2, "--branch", "feat/m"); code != worktrees.ExitOK {
		t.Fatalf("setup wt2 failed: %d", code)
	}
	code, out, _ = runCapture(t, "worktrees", "cleanup", "--repo", env.primary, "--worktree", wt2)
	if code != worktrees.ExitOK || decodeJSONMap(t, out)["status"] != "removed" {
		t.Fatalf("merged cleanup: code=%d stdout=%q", code, out)
	}
	if _, err := os.Stat(wt2); !os.IsNotExist(err) {
		t.Fatalf("wt2 still exists after cleanup")
	}
}
