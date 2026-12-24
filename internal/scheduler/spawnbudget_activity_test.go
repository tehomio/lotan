package scheduler

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// -- off-screen activity holds the spawn-budget backstop ---------------------

// activityWorktree gives sbRun's worktree a linked-worktree .git file whose
// git directory lives outside it, and returns both paths.
func activityWorktree(t *testing.T, w *world) (worktree, gitDir string) {
	t.Helper()
	worktree = w.run(sbRun).Worktree
	if worktree == "" || !filepath.IsAbs(worktree) {
		t.Fatalf("fixture: run worktree = %q, want an absolute path", worktree)
	}
	gitDir = filepath.Join(t.TempDir(), "gitdir")
	if err := os.MkdirAll(filepath.Join(gitDir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return worktree, gitDir
}

// writeReflog writes HEAD reflog entries (time, message), oldest first.
func writeReflog(t *testing.T, gitDir string, entries ...reflogEntry) {
	t.Helper()
	body := ""
	for _, e := range entries {
		body += fmt.Sprintf("%040d %040d Agent <agent@example.com> %d +0000\t%s\n", 1, 2, e.at.Unix(), e.msg)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "logs", "HEAD"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

type reflogEntry struct {
	at  time.Time
	msg string
}

// realGitWorktree replaces worktree's fixture .git file with a real
// repository holding one commit of internal/x.go, dated committed (the
// scheduler's clock is fake, so a wall-clock reflog entry would never age).
func realGitWorktree(t *testing.T, worktree string, committed time.Time) {
	t.Helper()
	if err := os.Remove(filepath.Join(worktree, ".git")); err != nil {
		t.Fatal(err)
	}
	date := committed.Format(time.RFC3339)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", worktree,
			"-c", "user.email=test@example.com", "-c", "user.name=Test",
			"-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, b)
		}
	}
	git("init", "-b", "main")
	touchFile(t, filepath.Join(worktree, "internal", "x.go"), committed)
	git("add", ".")
	git("commit", "-m", "base")
}

// touchFile writes path (creating its directory) and sets its mtime to at.
func touchFile(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// piSessionDir is the Pi session directory for worktree under the world's HOME.
func piSessionDir(t *testing.T, worktree string) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// Pi's own naming: the leading "/" dropped, every "/" a "-", wrapped in "--".
	return filepath.Join(home, ".pi", "agent", "sessions", "--"+strings.ReplaceAll(strings.TrimPrefix(worktree, "/"), "/", "-")+"--")
}

// claudeSessionDir is the Claude Code project directory for worktree under
// the world's HOME: every non-alphanumeric character a "-".
func claudeSessionDir(t *testing.T, worktree string) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	name := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, worktree)
	return filepath.Join(home, ".claude", "projects", name)
}

// The incident shape: a run journal-quiet for its whole budget at a merge
// step (which would exhaust at once) shows work the screen cannot — each sign
// inside the budget holds the pane until it is itself a budget old; the
// scheduler's own refresh commit never does.
func TestSpawnBudgetOffScreenActivityHoldsAQuietPane(t *testing.T) {
	type setup func(t *testing.T, w *world, worktree, gitDir string, at time.Time)
	commit := func(t *testing.T, _ *world, _, gitDir string, at time.Time) {
		writeReflog(t, gitDir, reflogEntry{at.Add(-time.Hour), "commit: earlier"},
			reflogEntry{at, "commit (merge): Merge origin/main into sched/x"})
	}
	refreshOnly := func(t *testing.T, _ *world, _, gitDir string, at time.Time) {
		writeReflog(t, gitDir, reflogEntry{at.Add(-time.Hour), "commit: earlier"},
			reflogEntry{at, "lotan refresh: sync agent files from origin/main"})
	}
	changedFile := func(t *testing.T, w *world, worktree, _ string, at time.Time) {
		realGitWorktree(t, worktree, at.Add(-24*time.Hour))
		old := at.Add(-time.Hour)
		tracked := filepath.Join(worktree, "internal", "x.go")
		// Modified, and older than the untracked file.
		if err := os.WriteFile(tracked, []byte("changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(tracked, old, old); err != nil {
			t.Fatal(err)
		}
		fresh := filepath.Join(worktree, "newdir", "deep", "new.go")
		touchFile(t, fresh, at)
		for _, dir := range []string{filepath.Dir(fresh), filepath.Dir(filepath.Dir(fresh))} {
			if err := os.Chtimes(dir, old, old); err != nil {
				t.Fatal(err)
			}
		}
		w.S.Runner = fakeGitStatusExecRunner{w.Runner}
	}
	sessionFile := func(t *testing.T, _ *world, worktree, _ string, at time.Time) {
		touchFile(t, filepath.Join(piSessionDir(t, worktree), "2026-07-28_abc.jsonl"), at)
	}
	claudeSession := func(t *testing.T, _ *world, worktree, _ string, at time.Time) {
		touchFile(t, filepath.Join(claudeSessionDir(t, worktree), "abc.jsonl"), at)
	}
	subagent := func(t *testing.T, _ *world, worktree, _ string, at time.Time) {
		dir := piSessionDir(t, worktree)
		touchFile(t, filepath.Join(dir, "2026-07-28_abc.jsonl"), at.Add(-time.Hour))
		touchFile(t, filepath.Join(dir, "2026-07-28_abc", "sub-1", "run-0", "session.jsonl"), at)
	}
	for _, tc := range []struct {
		name  string
		setup setup
		held  bool
		sign  string
	}{
		{"commit inside the budget", commit, true, "Merge origin/main"},
		{"only the scheduler's refresh commit", refreshOnly, false, ""},
		{"changed file inside the budget", changedFile, true, "newdir/deep/new.go"},
		{"growing session file", sessionFile, true, "2026-07-28_abc.jsonl"},
		{"growing Claude Code session file", claudeSession, true, "abc.jsonl"},
		{"running subagent", subagent, true, "session.jsonl"},
		{"no sign at all", func(*testing.T, *world, string, string, time.Time) {}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PI_CODING_AGENT_DIR", "")
			w, _ := liveBudgetRun(t)
			w.record(sbRun, events.WorkerPhase, map[string]any{"phase": "build-direct.merge"}, events.ActorWorker)
			worktree, gitDir := activityWorktree(t, w)
			w.advanceBoth(sbBudget)
			assertQuiet(t, w, 600)
			at := w.clock.now.Add(-time.Second)
			tc.setup(t, w, worktree, gitDir, at)

			report := w.tick()

			if !tc.held {
				if n := countEvents(w.journal(sbRun), events.RunExhausted); n != 1 {
					t.Fatalf("run.exhausted = %d, want 1: a dead pane is still parked (actions %v)", n, report.Actions)
				}
				if hasAction(report, "budget-held") {
					t.Errorf("budget-held on a dead pane: %v", report.Actions)
				}
				return
			}
			assertNoBudgetVerdict(t, w)
			assertActionContains(t, report, "budget-held", "counts as activity")
			assertActionContains(t, report, "budget-held", tc.sign)
			if len(w.groupsSignalled())+len(w.terminated()) != 0 {
				t.Errorf("an active pane was signalled: %v %v", w.groupsSignalled(), w.terminated())
			}

			// Once the sign is itself a whole budget old, the run is judged again.
			w.advanceBoth(sbBudget)
			w.tick()
			if n := countEvents(w.journal(sbRun), events.RunExhausted); n != 1 {
				t.Errorf("run.exhausted after the sign aged out = %d, want 1", n)
			}
		})
	}
}
