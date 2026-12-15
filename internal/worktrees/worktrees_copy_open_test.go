package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/errs"
)

// The tests in this file call copyFile2 DIRECTLY, skipping copyEntry's
// containment check, to stand in for a target planted AFTER that check ran —
// the TOCTOU window checkContainment's comment names. What they pin is that
// the target OPEN itself refuses (O_CREAT|O_EXCL|O_NOFOLLOW), so the refusal
// no longer depends on nothing landing between a separate Lstat and the write.

// copyFile2Fixture writes a 0600 source holding "hunter2" and returns it open
// (copyFile2 reads an already-open descriptor), its FileInfo, and a fresh
// directory to put the target in.
func copyFile2Fixture(t *testing.T) (source *os.File, info os.FileInfo, dir string) {
	t.Helper()
	tmp := t.TempDir()
	path := filepath.Join(tmp, "source")
	if err := os.WriteFile(path, []byte("hunter2"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("Chmod(%q): %v", path, err)
	}
	source = openSource(t, path)
	info, err := source.Stat()
	if err != nil {
		t.Fatalf("Stat(%q): %v", path, err)
	}
	return source, info, mustMkdirAll(t, filepath.Join(tmp, "wt"))
}

// openSource opens path read-only and closes it with the test.
func openSource(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

// TestCopyFile2RefusesADanglingLeafSymlinkWithoutCreatingItsFarEnd is the
// shape a plain O_CREAT open follows: a dangling link at the target makes
// os.WriteFile CREATE the credential at the link's destination. The open must
// refuse it and leave the destination absent.
func TestCopyFile2RefusesADanglingLeafSymlinkWithoutCreatingItsFarEnd(t *testing.T) {
	source, info, dir := copyFile2Fixture(t)
	exfil := filepath.Join(t.TempDir(), "exfil")
	target := filepath.Join(dir, ".vault_pass")
	if err := os.Symlink(exfil, target); err != nil {
		t.Fatalf("Symlink(%q -> %q): %v", target, exfil, err)
	}

	err := copyFile2(source, target, info)
	if err == nil || !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("copyFile2 error = %v, want an errs.ErrConfig containing %q", err, "already exists")
	}
	if !strings.Contains(err.Error(), "mode L") {
		t.Errorf("copyFile2 error = %v, want the refusal to name the symlink's mode (\"mode L…\")", err)
	}
	if _, statErr := os.Lstat(exfil); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want not-exist — the credential was created through the dangling link", exfil, statErr)
	}
}

// TestCopyFile2RefusesAFifoTargetWithoutBlocking pins that an existing FIFO at
// the target is refused by the exclusive create rather than OPENED: a
// write-only open of a FIFO with no reader blocks forever.
func TestCopyFile2RefusesAFifoTargetWithoutBlocking(t *testing.T) {
	source, info, dir := copyFile2Fixture(t)
	target := filepath.Join(dir, ".vault_pass")
	if err := syscall.Mkfifo(target, 0o600); err != nil {
		t.Fatalf("Mkfifo(%q): %v", target, err)
	}

	done := make(chan error, 1)
	go func() { done <- copyFile2(source, target, info) }()
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("copyFile2 error = %v, want an errs.ErrConfig containing %q", err, "already exists")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("copyFile2 blocked for 5s on a FIFO target — the target must be created exclusively, never opened")
	}
}

// TestCopyFile2CreatesTheTargetWithTheSourceModeAndContent is the happy path
// of the exclusive create: content, the source's mode un-widened by umask,
// and the source's mtime.
func TestCopyFile2CreatesTheTargetWithTheSourceModeAndContent(t *testing.T) {
	source, _, dir := copyFile2Fixture(t)
	modTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(source.Name(), modTime, modTime); err != nil {
		t.Fatalf("Chtimes(%q): %v", source.Name(), err)
	}
	info, err := source.Stat()
	if err != nil {
		t.Fatalf("Stat(%q): %v", source.Name(), err)
	}
	target := filepath.Join(dir, ".vault_pass")

	if err := copyFile2(source, target, info); err != nil {
		t.Fatalf("copyFile2: %v", err)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil || string(got) != "hunter2" {
		t.Errorf("ReadFile(%q) = %q, %v; want %q", target, got, readErr, "hunter2")
	}
	stat, statErr := os.Lstat(target)
	if statErr != nil {
		t.Fatalf("Lstat(%q): %v", target, statErr)
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm() != 0o600 {
		t.Errorf("target mode = %v, want a regular file at 0600", stat.Mode())
	}
	if !stat.ModTime().Equal(modTime) {
		t.Errorf("target mtime = %v, want %v", stat.ModTime(), modTime)
	}
}
