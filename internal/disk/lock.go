// Host-wide and per-repo flock helpers for serializing disk hygiene passes.

package disk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// ErrLockBusy is returned by AcquireLock when blocking is false and another
// holder already owns the flock.
var ErrLockBusy = errors.New("disk: gc lock is held by another process")

// HostLockPath returns the host-wide disk GC flock path under homeDir.
func HostLockPath(homeDir string) string {
	return filepath.Join(homeDir, ".lotan", "disk-gc.lock")
}

// AcquireLock acquires an exclusive flock on path, creating parent directories
// (0700) and the lock file (0600) when absent. When blocking is false,
// contention immediately returns ErrLockBusy. When blocking is true, it waits
// until the lock is acquired or ctx is cancelled.
func AcquireLock(ctx context.Context, path string, blocking bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("disk: creating lock dir for %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("disk: opening lock file %s: %w", path, err)
	}
	_ = f.Chmod(0o600)

	fd := int(f.Fd()) //nolint:gosec // file descriptor fits in int on Unix
	if !blocking {
		if err := tryFlock(fd); err != nil {
			_ = f.Close()
			if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
				return nil, ErrLockBusy
			}
			return nil, fmt.Errorf("disk: locking %s: %w", path, err)
		}
		return makeRelease(f, fd), nil
	}

	if err := tryFlock(fd); err == nil {
		return makeRelease(f, fd), nil
	} else if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
		_ = f.Close()
		return nil, fmt.Errorf("disk: locking %s: %w", path, err)
	}

	// Contended blocking acquisition: poll with a short ticker so ctx cancellation
	// is respected without leaking a goroutine stuck in syscall.Flock.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-ticker.C:
			if err := tryFlock(fd); err == nil {
				return makeRelease(f, fd), nil
			} else if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
				_ = f.Close()
				return nil, fmt.Errorf("disk: locking %s: %w", path, err)
			}
		}
	}
}

func tryFlock(fd int) error {
	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func makeRelease(f *os.File, fd int) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unix.Flock(fd, unix.LOCK_UN)
			_ = f.Close()
		})
	}
}
