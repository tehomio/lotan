package disk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAcquireLockNonBlockingContentionAndMode(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), ".lotan", "disk-gc.lock")

	unlock1, err := AcquireLock(context.Background(), lockPath, false)
	if err != nil {
		t.Fatalf("first AcquireLock: %v", err)
	}

	fi, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("stat lock file: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("lock file mode = %o, want 0600", perm)
	}

	if _, err := AcquireLock(context.Background(), lockPath, false); !errors.Is(err, ErrLockBusy) {
		t.Fatalf("contended non-blocking AcquireLock = %v, want ErrLockBusy", err)
	}

	unlock1()

	unlock2, err := AcquireLock(context.Background(), lockPath, false)
	if err != nil {
		t.Fatalf("AcquireLock after release: %v", err)
	}
	unlock2()
}

func TestAcquireLockBlockingWaitsForReleaseAndRespectsCancel(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "disk-gc.lock")

	unlock1, err := AcquireLock(context.Background(), lockPath, false)
	if err != nil {
		t.Fatalf("first AcquireLock: %v", err)
	}

	// Cancelled context fails promptly while lock is held.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := AcquireLock(cancelCtx, lockPath, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled blocking AcquireLock = %v, want context.Canceled", err)
	}

	// Uncancelled blocking acquisition succeeds once holder releases.
	acquired := make(chan error, 1)
	go func() {
		unlock2, err := AcquireLock(context.Background(), lockPath, true)
		if err == nil {
			unlock2()
		}
		acquired <- err
	}()

	unlock1()
	if err := <-acquired; err != nil {
		t.Fatalf("blocking AcquireLock after release: %v", err)
	}
}
