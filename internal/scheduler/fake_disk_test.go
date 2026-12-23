package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/disk"
)

// fakeUVLockRunner simulates `uv cache prune` against a real flock on
// $UV_CACHE_DIR/.lock: when a shared lock is held and UV_LOCK_TIMEOUT is unset
// it blocks until ctx cancellation (mirroring uv's 5-minute default wait),
// whereas with UV_LOCK_TIMEOUT set it fails fast with a lock-timeout error.
type fakeUVLockRunner struct {
	t           *testing.T
	sawLockBusy bool
}

func (f *fakeUVLockRunner) LookPath(file string) (string, error) {
	if file == "uv" {
		return "/usr/bin/uv", nil
	}
	return "", errors.New("not found")
}

func (f *fakeUVLockRunner) Run(ctx context.Context, _ string, env []string, name string, args ...string) ([]byte, []byte, error) {
	if name != "uv" || len(args) != 2 || args[0] != "cache" || args[1] != "prune" {
		return nil, nil, errors.New("unexpected command")
	}
	var cacheDir, lockTimeout string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "UV_CACHE_DIR="); ok {
			cacheDir = v
		}
		if v, ok := strings.CutPrefix(kv, "UV_LOCK_TIMEOUT="); ok {
			lockTimeout = v
		}
	}
	lf, err := os.OpenFile(filepath.Join(cacheDir, ".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = lf.Close() }()
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		f.sawLockBusy = true
		if lockTimeout != "" {
			return nil, []byte("error: Timeout when waiting for lock"), errors.New("exit status 2")
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(5 * time.Second):
			f.t.Error("fake uv blocked on held lock without UV_LOCK_TIMEOUT")
			return nil, nil, errors.New("fake uv lock wait timed out")
		}
	}
	return nil, nil, nil
}

// blockingDiskHygiene stalls CheckAndReclaim until ctx is cancelled so tests
// can verify the tick's disk-reclaim deadline bounds the phase.
type blockingDiskHygiene struct {
	t           *testing.T
	sawDeadline bool
}

func (b *blockingDiskHygiene) CheckAndReclaim(ctx context.Context) (disk.ReclaimResult, error) {
	_, b.sawDeadline = ctx.Deadline()
	select {
	case <-ctx.Done():
		return disk.ReclaimResult{}, ctx.Err()
	case <-time.After(5 * time.Second):
		b.t.Error("CheckAndReclaim did not receive context cancellation within 5s")
		return disk.ReclaimResult{}, errors.New("blockingDiskHygiene timed out waiting for ctx.Done")
	}
}
