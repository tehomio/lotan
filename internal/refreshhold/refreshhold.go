// Package refreshhold provides the exclusion behind the refresh no-move guarantee.
// The refresh phase holds it from re-reading the journal through a branch move
// or abort; the hold verb holds it around appending run.refresh_held. Thus a
// successful SET cannot interleave with a move. The lock file is separate from
// the journal because journal appends take their own flock, and flock is per
// open file description. These consumers are not wired here.
package refreshhold

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// ErrBusy indicates the hold lock was not acquired before the deadline.
var ErrBusy = errors.New("refresh hold lock busy")

// Path returns the run's hold lock path.
func Path(cfg config.Config, runID string) string {
	return filepath.Join(cfg.StateDir, "refresh-hold", runID+".lock")
}

// Lock acquires the run's hold lock, waiting up to wait. The release is idempotent.
func Lock(cfg config.Config, runID string, wait time.Duration) (release func(), err error) {
	return lock(cfg, runID, wait, nil)
}

// lock's optional callback observes a failed attempt, allowing tests to coordinate a release.
func lock(cfg config.Config, runID string, wait time.Duration, onBusy func()) (release func(), err error) {
	path := Path(cfg, runID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("refresh hold %s: mkdir: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("refresh hold %s: open: %w", path, err)
	}
	deadline := time.Now().Add(wait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, fmt.Errorf("refresh hold %s: flock: %w", path, err)
		}
		if onBusy != nil {
			onBusy()
		}
		left := time.Until(deadline)
		if wait <= 0 || left <= 0 {
			_ = f.Close()
			return nil, fmt.Errorf("refresh hold %s: %w", path, ErrBusy)
		}
		if left > 50*time.Millisecond {
			left = 50 * time.Millisecond
		}
		time.Sleep(left)
	}
	var once sync.Once
	return func() { once.Do(func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }) }, nil
}
