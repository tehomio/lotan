package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// FocusLockFilename is the flock file inside the state directory that
// serializes focus admission (sibling of election's loop.lock; outside
// runs/, so run discovery never sees it).
const FocusLockFilename = "focus.lock"

// FocusLockPath is <StateDir>/focus.lock.
func (s *Store) FocusLockPath() string {
	return filepath.Join(s.cfg.StateDir, FocusLockFilename)
}

// LockFocusAdmission blocks until this process holds the exclusive flock on
// FocusLockPath, and returns the func that releases it.
//
// It is a dedicated file, not the journal's own flock: journal.Append
// locks and unlocks per append, and the conductor appends to the _scheduler
// journal constantly, so holding that lock across a recheck would stall it
// (and self-deadlock the append).
//
// The returned func captures the *os.File, and that capture IS the lock's
// lifetime: the os.File finalizer would close the fd and drop the flock if it
// became unreachable, so callers must keep release reachable (defer it) until
// the critical section ends. release is idempotent. Process death releases the
// lock (flock dies with the fd), so a stale file is harmless.
func (s *Store) LockFocusAdmission() (release func(), err error) {
	path := s.FocusLockPath()
	if err := os.MkdirAll(s.cfg.StateDir, 0o755); err != nil {
		return nil, fmt.Errorf("store: focus lock %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("store: focus lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("store: focus lock %s: %w", path, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}
