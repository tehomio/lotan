package disk

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Secondary state hygiene for Git maintenance, archives, benchmark DB, temp dirs, and hub mirrors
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

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Secondary state hygiene for Git maintenance, archives, benchmark DB, temp dirs, and hub mirrors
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

func TestTmpFSPrunePreservesHardLinkedExternalFileMode(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "tmp")
	external := filepath.Join(base, "venv")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(external, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	old := now.Add(-5 * time.Hour)
	cutoff := now.Add(-2 * time.Hour)

	extBin := filepath.Join(external, "tool")
	if err := os.WriteFile(extBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(extBin, 0o755); err != nil {
		t.Fatal(err)
	}

	deadDir := filepath.Join(root, "lotan-hardlink")
	subDir := filepath.Join(deadDir, "ro-sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(subDir, "tool")
	if err := os.Link(extBin, linked); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{linked, subDir, deadDir} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// Make the subdirectory read-only to exercise chmodWritable during removal.
	if err := os.Chmod(subDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(subDir, 0o700) })

	removed, err := (TmpFS{Root: root}).Prune(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 1 {
		t.Fatalf("Prune removed = %d, want 1", removed)
	}
	if _, err := os.Lstat(deadDir); !os.IsNotExist(err) {
		t.Fatalf("deadDir still exists, err=%v", err)
	}
	info, err := os.Stat(extBin)
	if err != nil {
		t.Fatalf("stat external hard-linked file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("external hard-linked file mode = %04o, want 0755", got)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Secondary state hygiene for Git maintenance, archives, benchmark DB, temp dirs, and hub mirrors
func TestTmpFSPrunesDeadPytestChildrenInsidePytestOfContainer(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	extFile := filepath.Join(external, "keep.txt")
	if err := os.WriteFile(extFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Obtain a real dead PID from a short-lived exited process.
	deadCmd := exec.Command("true")
	if err := deadCmd.Run(); err != nil {
		t.Fatalf("run true for dead pid: %v", err)
	}
	deadPID := strconv.Itoa(deadCmd.Process.Pid)
	livePID := strconv.Itoa(os.Getpid())

	now := time.Now()
	old := now.Add(-4 * time.Hour)
	recent := now.Add(-15 * time.Minute)
	veryFresh := now.Add(-1 * time.Minute)
	cutoff := now.Add(-2 * time.Hour)

	container := filepath.Join(root, "pytest-of-aaron")
	if err := os.MkdirAll(container, 0o700); err != nil {
		t.Fatal(err)
	}

	mkSession := func(name string, mod time.Time, lockKind, lockContent string) string {
		t.Helper()
		dir := filepath.Join(container, name)
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(dir, "sub", "data")
		if err := os.WriteFile(f, []byte("0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(dir, ".lock")
		switch lockKind {
		case "symlink":
			if err := os.Symlink(lockContent, lockPath); err != nil {
				t.Fatal(err)
			}
			tv := unix.NsecToTimeval(mod.UnixNano())
			if err := unix.Lutimes(lockPath, []unix.Timeval{tv, tv}); err != nil {
				t.Fatal(err)
			}
		case "file":
			if err := os.WriteFile(lockPath, []byte(lockContent), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(lockPath, mod, mod); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range []string{f, filepath.Join(dir, "sub"), dir} {
			if err := os.Chtimes(p, mod, mod); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	mkSession("pytest-100", old, "file", deadPID)
	mkSession("pytest-101", old, "symlink", deadPID)
	mkSession("pytest-102", old, "file", livePID)
	openDir := mkSession("pytest-103", old, "file", deadPID)
	mkSession("pytest-144", recent, "file", deadPID)
	mkSession("pytest-145", veryFresh, "file", deadPID)

	if err := os.Symlink("pytest-145", filepath.Join(container, "pytest-current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(container, "pytest-escape")); err != nil {
		t.Fatal(err)
	}

	// Hold a real open file descriptor inside pytest-103 (Linux /proc check).
	heldFile, err := os.Open(filepath.Join(openDir, "sub", "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = heldFile.Close() }()

	tmp := TmpFS{Root: root, Now: func() time.Time { return now }}

	// Dry-run plans without mutating disk.
	plan, err := tmp.PruneDetailed(context.Background(), cutoff, true, false)
	if err != nil {
		t.Fatalf("dry-run PruneDetailed: %v", err)
	}
	wantNormalRemoved := 2
	if runtime.GOOS != "linux" {
		wantNormalRemoved = 3 // open-handle /proc scan is Linux-only
	}
	if plan.ItemsRemoved != wantNormalRemoved {
		t.Errorf("dry-run ItemsRemoved = %d, want %d", plan.ItemsRemoved, wantNormalRemoved)
	}
	if _, err := os.Stat(filepath.Join(container, "pytest-100")); err != nil {
		t.Errorf("dry-run removed pytest-100: %v", err)
	}

	// Normal pass prunes old dead sessions (pytest-100, pytest-101) along with
	// their inner .lock files, while protecting live-PID (pytest-102),
	// open-handle (pytest-103 on Linux), recent (pytest-144), very fresh
	// (pytest-145), and symlinks.
	rep, err := tmp.PruneDetailed(context.Background(), cutoff, false, false)
	if err != nil {
		t.Fatalf("normal PruneDetailed: %v", err)
	}
	if rep.ItemsRemoved != wantNormalRemoved {
		t.Errorf("normal ItemsRemoved = %d, want %d", rep.ItemsRemoved, wantNormalRemoved)
	}

	checkExists := func(rel string, want bool) {
		t.Helper()
		_, err := os.Lstat(filepath.Join(container, rel))
		if exists := err == nil; exists != want {
			t.Errorf("%s exists = %v, want %v", rel, exists, want)
		}
	}
	checkExists("pytest-100", false)
	checkExists("pytest-101", false)
	checkExists("pytest-102", true)
	checkExists(filepath.Join("pytest-102", ".lock"), true)
	checkExists("pytest-144", true)
	checkExists("pytest-145", true)
	checkExists("pytest-current", true)
	checkExists("pytest-escape", true)
	if runtime.GOOS == "linux" {
		checkExists("pytest-103", true)
	}
	if _, err := os.Stat(extFile); err != nil {
		t.Errorf("external symlink target was affected: %v", err)
	}

	// Close the open handle, then run under hard pressure (Emergency: true):
	// pytest-144 (15m old, dead PID) and pytest-103 (now closed on Linux) are
	// pruned, while live-PID pytest-102 and very fresh pytest-145 (1m old) survive.
	_ = heldFile.Close()
	emergTmp := TmpFS{Root: root, Emergency: true, Now: func() time.Time { return now }}
	emergRep, err := emergTmp.PruneDetailed(context.Background(), cutoff, false, false)
	if err != nil {
		t.Fatalf("emergency PruneDetailed: %v", err)
	}
	wantEmergRemoved := 1
	if runtime.GOOS == "linux" {
		wantEmergRemoved = 2
	}
	if emergRep.ItemsRemoved != wantEmergRemoved {
		t.Errorf("emergency ItemsRemoved = %d, want %d", emergRep.ItemsRemoved, wantEmergRemoved)
	}
	checkExists("pytest-103", false)
	checkExists("pytest-144", false)
	checkExists("pytest-102", true)
	checkExists("pytest-145", true)
}
