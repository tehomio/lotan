package statemigration

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// migrated is a repository whose legacy tree was migrated, then written to by the new layout.
func migrated(t *testing.T) (l config.Layout, files map[string]string, recovery string, srcIno uint64) {
	t.Helper()
	isolate(t)
	root := newRepo(t)
	files = defaultLegacy()
	src := putLegacy(t, root, files)
	var st syscall.Stat_t
	if err := syscall.Lstat(src, &st); err != nil {
		t.Fatal(err)
	}
	l = layoutFor(t, root)
	res := mustApply(t, l, Migrate)
	if err := os.WriteFile(filepath.Join(l.DefaultStateDir, "after-cutover.jsonl"), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return l, files, res.Recovery, st.Ino
}

// requireRolledBack checks that the original .scheduler is back, byte for byte and as the same
// directory, and that the post-cutover tree is kept whole at the parked path.
func requireRolledBack(t *testing.T, l config.Layout, files map[string]string, srcIno uint64, parked string) {
	t.Helper()
	src := filepath.Join(l.RepoRoot, config.LocalConfigRelDir)
	for name, body := range files {
		if got := readFile(t, filepath.Join(src, name)); got != body {
			t.Errorf("restored %s = %q, want the original bytes", name, got)
		}
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(src, &st); err != nil || st.Ino != srcIno {
		t.Errorf("restored .scheduler is inode %d, want the original %d (%v)", st.Ino, srcIno, err)
	}
	if _, err := os.Lstat(l.RepoDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the new tree is still active at %s: %v", l.RepoDir, err)
	}
	if parked != "" {
		if got := readFile(t, filepath.Join(parked, "state", "after-cutover.jsonl")); got != "new\n" {
			t.Errorf("post-cutover state = %q, want it kept", got)
		}
		if got := readFile(t, filepath.Join(parked, "config.toml")); got != files["config.toml"] {
			t.Errorf("parked config = %q", got)
		}
		requireMode(t, parked, 0o700)
	}
	if err := config.CheckLegacy(l); err == nil {
		t.Error("the legacy guard is not active after a rollback")
	}
}

func TestStateMigrationRollbackKeepsTheOriginalsAndPostCutoverState(t *testing.T) {
	l, files, _, srcIno := migrated(t)

	res := mustApply(t, l, Rollback)

	if res.Phase != phaseRolledBack || res.Parked == "" {
		t.Fatalf("result = %+v", res)
	}
	requireRolledBack(t, l, files, srcIno, res.Parked)

	// A repeated restore is an attended no-op.
	before := snapshot(t, l.HomeDir, l.RepoRoot)
	again := mustApply(t, l, Rollback)
	if !again.Done {
		t.Fatalf("repeat = %+v, want nothing to do", again)
	}
	requireSameSnapshot(t, before, snapshot(t, l.HomeDir, l.RepoRoot))
}

func TestStateMigrationAfterRollbackStartsANewTransaction(t *testing.T) {
	l, files, firstRecovery, _ := migrated(t)
	first := mustApply(t, l, Rollback)
	j, err := readJournal(l)
	if err != nil {
		t.Fatal(err)
	}
	oldTx := j.Transaction

	res := mustApply(t, l, Migrate)

	requireMigrated(t, l, files, res)
	if res.Recovery == firstRecovery {
		t.Fatalf("the new transaction reused the recovery name %s", res.Recovery)
	}
	archived := filepath.Join(l.MigrationDir, l.RepoKey+"."+oldTx+".json")
	data := readFile(t, archived)
	if !strings.Contains(data, `"phase": "rolled-back"`) {
		t.Errorf("the rollback record was not kept: %s", data)
	}
	if got := readFile(t, filepath.Join(first.Parked, "state", "after-cutover.jsonl")); got != "new\n" {
		t.Errorf("the first rollback's parked tree was not kept: %q", got)
	}
}

var rollbackPoints = []string{phaseRollbackIntent, "park-moved", phaseNewTreeParked, "restore-moved", phaseRolledBack}

func TestStateMigrationRollbackRestartsAtEveryJournalBoundary(t *testing.T) {
	for _, point := range rollbackPoints {
		t.Run(point, func(t *testing.T) {
			l, files, recovery, srcIno := migrated(t)
			original, newTree, newIno := listing(t, recovery), listing(t, l.RepoDir), inodeOf(t, l.RepoDir)
			hit := crashAt(point)
			if _, err := Apply(mustPlan(t, l, Rollback)); !errors.Is(err, errCrash) || !*hit {
				t.Fatalf("Apply = %v (hit %t); want the simulated crash", err, *hit)
			}
			if point != phaseRolledBack {
				if err := config.CheckLegacy(l); err == nil {
					t.Fatal("the legacy guard lets normal startup run on an interrupted rollback")
				}
				if _, err := Plan(l, Migrate); err == nil {
					t.Fatal("a migration was offered over an interrupted rollback")
				}
			}
			faultHook = nil
			res := mustApply(t, l, Rollback)
			parked := res.Parked
			if point == phaseRolledBack {
				matches, _ := filepath.Glob(filepath.Join(filepath.Dir(l.RepoDir), ".*.parked-*"))
				if len(matches) != 1 {
					t.Fatalf("parked trees = %v", matches)
				}
				parked = matches[0]
			}
			requireRolledBack(t, l, files, srcIno, parked)
			requireListing(t, filepath.Join(l.RepoRoot, config.LocalConfigRelDir), original)
			requireListing(t, parked, newTree)
			if got := inodeOf(t, parked); got != newIno {
				t.Errorf("parked tree inode %d, want the committed tree %d", got, newIno)
			}
		})
	}
}

func TestStateMigrationRollbackOfAPartialTransaction(t *testing.T) {
	for _, point := range []string{phaseIntent, "copied", phaseStaged, "originals-moved", phaseOriginalsHeld, "commit-moved"} {
		t.Run(point, func(t *testing.T) {
			isolate(t)
			root := newRepo(t)
			files := defaultLegacy()
			src := putLegacy(t, root, files)
			var st syscall.Stat_t
			if err := syscall.Lstat(src, &st); err != nil {
				t.Fatal(err)
			}
			l := layoutFor(t, root)
			crashAt(point)
			if _, err := Apply(mustPlan(t, l, Migrate)); !errors.Is(err, errCrash) {
				t.Fatalf("Apply = %v", err)
			}
			faultHook = nil
			res := mustApply(t, l, Rollback)
			if res.Phase != phaseRolledBack {
				t.Fatalf("phase = %q", res.Phase)
			}
			src = filepath.Join(l.RepoRoot, config.LocalConfigRelDir)
			for name, body := range files {
				if got := readFile(t, filepath.Join(src, name)); got != body {
					t.Errorf("%s = %q, want the original bytes", name, got)
				}
			}
			var after syscall.Stat_t
			if err := syscall.Lstat(src, &after); err != nil || after.Ino != st.Ino {
				t.Errorf("the original directory was not kept in place: %v", err)
			}
			if _, err := os.Lstat(l.RepoDir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a new tree is active after the rollback: %v", err)
			}
			if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(l.RepoDir), ".*.stage-*")); len(matches) != 0 {
				t.Errorf("a stage was left unparked: %v", matches)
			}
		})
	}
}

func TestStateMigrationRollbackRefusals(t *testing.T) {
	t.Run("no journal", func(t *testing.T) {
		isolate(t)
		root := newRepo(t)
		_ = requirePlanRefused(t, layoutFor(t, root), Rollback, "nothing to roll back") // The helper already asserts the refusal.
	})
	t.Run("old destination occupied again", func(t *testing.T) {
		l, _, _, _ := migrated(t)
		if err := os.MkdirAll(filepath.Join(l.RepoRoot, config.LocalConfigRelDir), 0o755); err != nil {
			t.Fatal(err)
		}
		before := snapshot(t, l.HomeDir, l.RepoRoot)
		_ = requirePlanRefused(t, l, Rollback, "exists again") // The helper already asserts the refusal.
		requireSameSnapshot(t, before, snapshot(t, l.HomeDir, l.RepoRoot))
	})
	t.Run("new loop still running", func(t *testing.T) {
		l, _, _, _ := migrated(t)
		holdFlock(t, filepath.Join(l.DefaultStateDir, "loop.lock"))
		before := snapshot(t, l.HomeDir, l.RepoRoot)
		_ = requirePlanRefused(t, l, Rollback, "holds the conductor lock") // The helper already asserts the refusal.
		requireSameSnapshot(t, before, snapshot(t, l.HomeDir, l.RepoRoot))
	})
	t.Run("committed tree replaced", func(t *testing.T) {
		l, _, recovery, _ := migrated(t)
		if err := os.Rename(l.RepoDir, l.RepoDir+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(l.DefaultStateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := Apply(mustPlan(t, l, Rollback))
		var b *BlockedError
		if !errors.As(err, &b) {
			t.Fatalf("Apply = %v; want a blocked recovery", err)
		}
		if _, err := os.Stat(recovery); err != nil {
			t.Errorf("the kept original vanished: %v", err)
		}
		if _, err := os.Stat(l.RepoDir + ".moved"); err != nil {
			t.Errorf("the committed tree vanished: %v", err)
		}
	})
}

func TestStateMigrationAfterRollbackRestartsAtTheArchiveBoundary(t *testing.T) {
	l, files, _, _ := migrated(t)
	mustApply(t, l, Rollback)
	j, err := readJournal(l)
	if err != nil {
		t.Fatal(err)
	}
	archived := filepath.Join(l.MigrationDir, l.RepoKey+"."+j.Transaction+".json")
	hit := crashAt("archived")
	if _, err := Apply(mustPlan(t, l, Migrate)); !errors.Is(err, errCrash) || !*hit {
		t.Fatalf("Apply = %v (hit %t); want the simulated crash", err, *hit)
	}
	// The old record moved whole: one name, one link, and no journal left behind.
	var st syscall.Stat_t
	if err := syscall.Lstat(archived, &st); err != nil || st.Nlink != 1 {
		t.Fatalf("archive %s: nlink %d, %v", archived, st.Nlink, err)
	}
	if _, err := os.Lstat(filepath.Join(l.MigrationDir, l.RepoKey+".json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the journal is still in place: %v", err)
	}
	faultHook = nil
	res := mustApply(t, l, Migrate)
	requireMigrated(t, l, files, res)
	if !strings.Contains(readFile(t, archived), `"phase": "rolled-back"`) {
		t.Error("the rollback record was not kept")
	}
}
