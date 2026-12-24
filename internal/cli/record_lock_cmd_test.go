package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/update"
)

// runCaptureDeadline runs runCapture, failing the test if it has not returned
// within a generous bound so a blocking lock cannot hang the suite.
func runCaptureDeadline(t *testing.T, argv ...string) (code int, out, errs string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, out, errs = runCapture(t, argv...)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("command did not return: lock acquisition appears to block")
	}
	return code, out, errs
}

// holdRecordLock takes target's record lock on a raw fd for the test's life and
// shrinks the wait budget.
func holdRecordLock(t *testing.T, target install.Target) string {
	t.Helper()
	old := update.RecordLockWait
	update.RecordLockWait = 300 * time.Millisecond
	t.Cleanup(func() { update.RecordLockWait = old })
	dir, err := update.RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, update.RecordName(target)+".lock")
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInitFailsLoudlyOnHeldRecordLock(t *testing.T) {
	for _, source := range []bool{true, false} {
		repo, _ := initBare(t)
		if source {
			makeSourceRepo(t, repo)
		}
		updateSetVersion(t, "1.3.0")
		target := targetFor(t, repo, !source)
		lockPath := holdRecordLock(t, target)
		code, _, errs := runCaptureDeadline(t, "--repo", repo, "init", "--yes")
		if code != exitError {
			t.Errorf("source=%v code %d, stderr %q", source, code, errs)
		}
		if !strings.Contains(errs, "lotan: init: reconcile record: lock "+lockPath) || !strings.Contains(errs, "still held after") {
			t.Errorf("source=%v stderr %q", source, errs)
		}
		entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if p := target.Path(e.Path); p != "" {
				if _, err := os.Lstat(p); err == nil {
					t.Errorf("source=%v %s was written", source, p)
				}
			}
		}
		if got := updateRecorded(t, target); got != "" {
			t.Errorf("source=%v recorded %q", source, got)
		}
	}
}

func TestUpdateAssetsOnlyFailsLoudlyOnHeldRecordLock(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.3.0")
	target := targetFor(t, repo, true)
	installPayload(t, target)
	lockPath := holdRecordLock(t, target)
	code, _, errs := runCaptureDeadline(t, "--repo", repo, "update", "--assets-only")
	if code != exitError || !strings.Contains(errs, "lotan: update: reconcile record: lock "+lockPath) {
		t.Errorf("code %d stderr %q", code, errs)
	}
	if got := updateRecorded(t, target); got != "" {
		t.Errorf("recorded %q", got)
	}
}
