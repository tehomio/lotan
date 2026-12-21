package disk

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTmpFSPrunesSafePrefixesAndProtectsLiveAndSymlinks(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	extFile := filepath.Join(external, "keep.txt")
	if err := os.WriteFile(extFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	old := now.Add(-5 * time.Hour)
	cutoff := now.Add(-2 * time.Hour)

	mk := func(name string, mod time.Time) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "sub", "f")
		if err := os.WriteFile(file, []byte("0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{file, filepath.Join(dir, "sub"), dir} {
			if err := os.Chtimes(p, mod, mod); err != nil {
				t.Fatal(err)
			}
		}
	}

	mk("pytest-of-agent", old)
	mk("tmp-old", old)
	mk("go-build123", old)
	mk("lotan-sandbox-1", old)
	mk("lotan-work", old)
	mk("tmp-fresh", now)
	mk("keep-old", old)
	mk("pytest-live", old)
	if err := os.Chtimes(filepath.Join(root, "pytest-live", "sub", "f"), now, now); err != nil {
		t.Fatal(err)
	}
	// Symlink matching prefix must never be followed or delete external target.
	if err := os.Symlink(external, filepath.Join(root, "lotan-symlink")); err != nil {
		t.Fatal(err)
	}

	tmp := TmpFS{Root: root}

	// Dry-run plans without mutating disk.
	plan, err := tmp.PruneDetailed(context.Background(), cutoff, true, false)
	if err != nil {
		t.Fatalf("dry-run PruneDetailed: %v", err)
	}
	if plan.ItemsRemoved != 5 || plan.ReclaimedBytes != 50 {
		t.Errorf("dry-run = items:%d bytes:%d, want 5 and 50", plan.ItemsRemoved, plan.ReclaimedBytes)
	}
	if _, err := os.Stat(filepath.Join(root, "lotan-sandbox-1")); err != nil {
		t.Errorf("dry-run deleted lotan-sandbox-1")
	}

	// Apply removes the 5 dead dirs and leaves live/non-matching/symlink targets intact.
	removed, err := tmp.Prune(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 5 {
		t.Errorf("Prune removed = %d, want 5", removed)
	}

	wantExists := map[string]bool{
		"pytest-of-agent": false,
		"tmp-old":         false,
		"go-build123":     false,
		"lotan-sandbox-1": false,
		"lotan-work":      false,
		"tmp-fresh":       true,
		"keep-old":        true,
		"pytest-live":     true,
		"lotan-symlink":   true,
	}
	for name, want := range wantExists {
		_, err := os.Lstat(filepath.Join(root, name))
		if exists := err == nil; exists != want {
			t.Errorf("%s exists = %v, want %v", name, exists, want)
		}
	}
	if _, err := os.Stat(extFile); err != nil {
		t.Errorf("external symlink target was affected: %v", err)
	}
}

func TestTmpFSNonBlockingLockBusySkips(t *testing.T) {
	root := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "disk-gc.lock")
	unlock, err := AcquireLock(context.Background(), lockPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	rep, err := (TmpFS{Root: root, LockPath: lockPath}).PruneDetailed(context.Background(), time.Now(), false, false)
	if err != nil {
		t.Fatalf("PruneDetailed: %v", err)
	}
	if !rep.Skipped || rep.SkipReason != "lock busy" {
		t.Errorf("rep = %+v, want skipped lock busy", rep)
	}
}
