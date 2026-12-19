package scheduler

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/refreshhold"
)

func TestRefreshPhaseRereadsHoldBeforeMoving(t *testing.T) {
	git := newWiredGit()
	git.behind = 2
	w := newRefreshWorld(t, git, true)
	path := refreshCheckout(t, "held")
	aRunWithAWorktree(t, w, path, "")
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	w.record("tevel-a1", events.RunRefreshHeld, nil, events.ActorScheduler)
	var report TickReport
	if err := w.S.refreshCheckouts(board, "", nil, &report); err != nil {
		t.Fatal(err)
	}
	if git.ran("update-ref") || git.ran("status") {
		t.Fatal("held run was inspected or moved")
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != RefreshSkippedKind || !strings.Contains(report.Actions[0].Detail, "refresh hold (2 behind)") {
		t.Fatalf("report: %+v", report)
	}
}

func TestRefreshPhaseHoldReleasedAndCurrent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		behind  int
		release bool
	}{{"released", 1, true}, {"current", 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			git := newWiredGit()
			git.behind = tc.behind
			w := newRefreshWorld(t, git, true)
			aRunWithAWorktree(t, w, refreshCheckout(t, "run"), "")
			w.record("tevel-a1", events.RunRefreshHeld, nil, events.ActorScheduler)
			if tc.release {
				w.record("tevel-a1", events.RunRefreshHoldReleased, map[string]any{"reason": "done"}, events.ActorScheduler)
			}
			board, err := w.Store.LoadBoard()
			if err != nil {
				t.Fatal(err)
			}
			var report TickReport
			if err = w.S.refreshCheckouts(board, "", nil, &report); err != nil {
				t.Fatal(err)
			}
			if git.ran("update-ref") != tc.release {
				t.Fatalf("calls %v report %+v", git.calls, report)
			}
			if !tc.release && (len(report.Actions) != 0 || len(report.Errors) != 0) {
				t.Fatalf("current not silent: %+v", report)
			}
		})
	}
}

func TestRefreshPhaseBusyHoldLockDoesNotMove(t *testing.T) {
	git := newWiredGit()
	git.behind = 1
	w := newRefreshWorld(t, git, true)
	aRunWithAWorktree(t, w, refreshCheckout(t, "run"), "")
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	release, err := refreshhold.Lock(w.S.Config, "tevel-a1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var report TickReport
	if err = w.S.refreshCheckouts(board, "", nil, &report); err != nil {
		t.Fatal(err)
	}
	if git.ran("update-ref") || len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "refresh hold lock busy; refresh deferred") {
		t.Fatalf("calls %v report %+v", git.calls, report)
	}
}

func swappedSettingsFixture(t *testing.T) (string, string, func(...string) string) {
	t.Helper()
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	run("init", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	if err := os.MkdirAll(filepath.Join(root, ".pi"), 0755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(root, ".pi", "settings.json")
	if err := os.WriteFile(settings, []byte("original\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "base")
	run("branch", "run")
	run("checkout", "run")
	run("checkout", "main")
	if err := os.WriteFile(filepath.Join(root, "new"), []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "new")
	run("commit", "-m", "advance")
	run("checkout", "run")
	run("update-index", "--skip-worktree", ".pi/settings.json")
	if err := os.WriteFile(settings, []byte("swapped\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return root, settings, run
}

func readRefreshFixtureFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Exercise the actual index and swapped settings: git status could refresh the
// index even when it appears to be a read-only cleanliness check.
func TestHeldRefreshPreservesSwappedSettingsAndIndex(t *testing.T) {
	root, settings, run := swappedSettingsFixture(t)
	index := filepath.Join(root, ".git", "index")
	beforeIndex := readRefreshFixtureFile(t, index)
	beforeSettings := readRefreshFixtureFile(t, settings)
	git := newWiredGit()
	w := newRefreshWorld(t, git, true)
	w.S.Runner = process.Default
	w.S.Config.RepoRoot = t.TempDir()
	w.S.Config.Worktree.Enabled = true
	w.S.Config.Worktree.BaseRef = "main"
	w.S.Config.Refresh.Paths = []string{"."}
	// A local fetch is supplied by the fake only for the phase's shared fetch.
	w.S.Runner = &fetchPassthrough{real: process.Default}
	aRunWithAWorktree(t, w, root, "")
	w.record("tevel-a1", events.RunRefreshHeld, nil, events.ActorScheduler)
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	var report TickReport
	if err = w.S.refreshCheckouts(board, "", nil, &report); err != nil {
		t.Fatal(err)
	}
	afterIndex := readRefreshFixtureFile(t, index)
	afterSettings := readRefreshFixtureFile(t, settings)
	if !bytes.Equal(beforeIndex, afterIndex) || !bytes.Equal(beforeSettings, afterSettings) {
		t.Fatal("held refresh modified index or settings")
	}
	if len(report.Actions) != 1 || !strings.Contains(report.Actions[0].Detail, "refresh hold (1 behind)") {
		t.Fatalf("report %+v", report)
	}
	// A published branch is eligible for a sync commit, so the hold is what
	// still protects it.
	run("update-ref", "refs/remotes/origin/run", "HEAD")
	var pushed TickReport
	if err := w.S.refreshCheckouts(board, "", nil, &pushed); err != nil {
		t.Fatal(err)
	}
	if len(pushed.Actions) != 1 || !strings.Contains(pushed.Actions[0].Detail, "refresh hold (1 behind)") {
		t.Fatalf("pushed report %+v", pushed)
	}
}

type fetchPassthrough struct{ real process.Runner }

func (f *fetchPassthrough) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) > 3 && argv[3] == "fetch" {
		return process.CommandResult{Argv: argv}, nil
	}
	return f.real.Run(argv, opts)
}

func TestRefreshPhaseFailsClosedOnHoldOrJournalError(t *testing.T) {
	for _, fault := range []string{"lock", "journal"} {
		t.Run(fault, func(t *testing.T) {
			git := newWiredGit()
			git.behind = 1
			w := newRefreshWorld(t, git, true)
			aRunWithAWorktree(t, w, refreshCheckout(t, "run"), "")
			board, err := w.Store.LoadBoard()
			if err != nil {
				t.Fatal(err)
			}
			if fault == "lock" {
				path := filepath.Join(t.TempDir(), "not-a-directory")
				if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
					t.Fatal(err)
				}
				w.S.Config.StateDir = path
			} else {
				path := w.Store.JournalPath("tevel-a1")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("journal.jsonl", path); err != nil {
					t.Fatal(err)
				}
			}
			var report TickReport
			if err := w.S.refreshCheckouts(board, "", nil, &report); err != nil {
				t.Fatal(err)
			}
			if git.ran("update-ref") || len(report.Errors) != 1 {
				t.Fatalf("calls %v report %+v", git.calls, report)
			}
		})
	}
}
