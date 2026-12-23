package evalcore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// gitRepo makes a repository with two commits and returns it and the first
// commit's SHA. keep.txt is v1 at that commit and v2 at HEAD.
func gitRepo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com",
			"-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "GIT_") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(rel, data string) {
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if target, ok := strings.CutPrefix(data, "symlink:"); ok {
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	write("keep.txt", "v1")
	for rel, data := range files {
		write(rel, data)
	}
	run("add", "-A")
	run("commit", "-q", "-m", "one")
	sha := run("rev-parse", "HEAD")
	write("keep.txt", "v2")
	run("commit", "-q", "-am", "two")
	return repo, sha
}

func TestPiRunnerRunsInAPinnedStrippedOverlaidWorktree(t *testing.T) {
	repo, sha := gitRepo(t, map[string]string{"secret/notes.md": "hidden", "sub/x.txt": "x", "AGENTS.md": "ctx",
		"link.txt": "symlink:sub/x.txt"})
	head, err := git(repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := git(repo, "update-ref", "refs/remotes/origin/main", "HEAD"); err != nil {
		t.Fatalf("update-ref: %v\n%s", err, out)
	}
	// The checkout is one fixture commit: the host's commits (pinned and
	// later) and its origin refs are absent, and git diff HEAD shows exactly
	// the trial's own edits.
	history := "git rev-list --all --count; git for-each-ref --format='%(refname)'; " +
		"git cat-file -e " + sha + " 2>/dev/null && echo leak-pinned; " +
		"git cat-file -e " + strings.TrimSpace(string(head)) + " 2>/dev/null && echo leak-head; " +
		"git status --porcelain; echo edit >> keep.txt; git diff --stat HEAD"
	inputs := t.TempDir()
	for name, data := range map[string]string{"overlay.txt": "o", "fixture.txt": "f"} {
		if err := os.WriteFile(filepath.Join(inputs, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec := TrialSpec{ID: "t", Prompt: "p",
		Worktree: &WorktreeFixture{RepoRoot: repo, Ref: sha, StripPaths: []string{"secret"},
			Overlays: []Fixture{{Rel: "overlay.txt", Src: filepath.Join(inputs, "overlay.txt")}}},
		Fixtures: []Fixture{{Rel: "fixture.txt", Src: filepath.Join(inputs, "fixture.txt")}},
		Mount:    &MountSpec{AllowContextDiscovery: true},
		Graders: []CodeGrader{
			{ID: "tree", Command: []string{"sh", "-c", "cat keep.txt; echo; ls -A"}, TimeoutS: 30},
			// Without a GraderRoot, a ./ argument reaches the grader verbatim.
			{ID: "verbatim", Command: []string{"ls", "-d", "./sub"}, TimeoutS: 30},
			{ID: "history", Command: []string{"sh", "-c", history}, TimeoutS: 30},
			{ID: "link", Command: []string{"cat", "link.txt"}, TimeoutS: 30},
		}}
	out, err := (&PiRunner{UnsafeNoSandbox: true, Pi: fakePi(t, "echo")}).Run(context.Background(), spec)
	if err != nil || out.Status != StatusOK || len(out.Graders) != 4 {
		t.Fatalf("Run = %+v, %v", out, err)
	}
	tree := out.Graders[0].Output
	if !strings.HasPrefix(tree, "v1\n") || strings.Contains(tree, "secret") ||
		!strings.Contains(tree, "overlay.txt") || !strings.Contains(tree, "fixture.txt") {
		t.Errorf("work tree is not the pinned, stripped, overlaid checkout:\n%s", tree)
	}
	if got := out.Graders[1].Output; got != "./sub\n" {
		t.Errorf("verbatim grader output = %q, want %q", got, "./sub\n")
	}
	want := "1\nrefs/heads/bench\n keep.txt | 2 +-\n 1 file changed, 1 insertion(+), 1 deletion(-)\n"
	if got := out.Graders[2].Output; got != want {
		t.Errorf("checkout history = %q, want one clean fixture commit %q", got, want)
	}
	if got := out.Graders[3].Output; got != "x" {
		t.Errorf("in-tree symlink reads %q, want %q", got, "x")
	}

	var d piDump
	if err := json.Unmarshal([]byte(out.FinalText), &d); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(d.Args, "--no-context-files") || !slices.Contains(d.Args, "--no-skills") ||
		!slices.Contains(d.Args, "--offline") {
		t.Errorf("argv with context discovery = %v", d.Args)
	}
	var gocache string
	env := strings.Join(d.Env, "\n")
	for _, kv := range d.Env {
		if v, ok := strings.CutPrefix(kv, "GOCACHE="); ok {
			gocache = v
		}
	}
	if gocache == "" || !strings.Contains(env, "GOMODCACHE=") || !strings.Contains(env, "GOPROXY=off") {
		t.Errorf("worktree trial lacks the offline Go environment:\n%s", env)
	}
	if _, err := os.Stat(filepath.Dir(gocache)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("scratch directory survives the trial: %v", err)
	}
}

func TestPiRunnerRefusesStripPathsOutsideTheWorktree(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, sha := gitRepo(t, map[string]string{"out": "symlink:" + outside})
	r := &PiRunner{UnsafeNoSandbox: true, Pi: fakePi(t, "echo")}
	for _, strip := range []string{"../escape", "/abs", ".", "out/victim"} {
		t.Run(strip, func(t *testing.T) {
			_, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p",
				Worktree: &WorktreeFixture{RepoRoot: repo, Ref: sha, StripPaths: []string{strip}}})
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
			if _, err := os.Stat(victim); err != nil {
				t.Errorf("file outside the worktree was removed: %v", err)
			}
		})
	}
}

func TestPiRunnerRefusesCheckoutSymlinksEscapingTheWorktree(t *testing.T) {
	outside := t.TempDir()
	marker := filepath.Join(t.TempDir(), "started")
	pi := fakePiEnv(t, "echo", "EVALCORE_START_MARKER", marker)
	for name, files := range map[string]map[string]string{
		"absolute": {"out": "symlink:" + outside},
		"relative": {"sub/up": "symlink:../../escape"},
		"chained":  {"a": "symlink:.", "b": "symlink:a/.."},
		"dangling": {"a": "symlink:.", "b": "symlink:a/../agent/auth.json"},
	} {
		t.Run(name, func(t *testing.T) {
			repo, sha := gitRepo(t, files)
			_, err := (&PiRunner{UnsafeNoSandbox: true, Pi: pi}).Run(context.Background(),
				TrialSpec{ID: "t", Prompt: "p", Worktree: &WorktreeFixture{RepoRoot: repo, Ref: sha}})
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Error("pi started on a checkout with an escaping symlink")
			}
		})
	}
}
