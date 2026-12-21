// Unified /tmp dead-tree cleanup shared between disk.Manager and
// supervisorrun.TmpFS.

package disk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// DefaultTmpPrefixes are the safe top-level directory prefixes eligible for
// /tmp cleanup.
var DefaultTmpPrefixes = []string{"pytest-", "tmp", "go-build", "lotan-sandbox-", "lotan-"}

// TmpFS measures and prunes dead, same-device, same-UID, symlink-free
// top-level directories under Root.
type TmpFS struct {
	Root     string
	LockPath string
	Prefixes []string
	StatFS   StatFSFunc
}

// NewTmpFS returns a TmpFS targeting os.TempDir().
func NewTmpFS() TmpFS { return TmpFS{Root: os.TempDir()} }

// NewTmpFSAt returns a TmpFS targeting root.
func NewTmpFSAt(root string) TmpFS { return TmpFS{Root: root} }

// UsedPercent measures df-style filesystem usage (0..100) for Root.
func (t TmpFS) UsedPercent(ctx context.Context) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	probe := t.StatFS
	if probe == nil {
		probe = StatFS
	}
	info, err := probe(t.Root)
	if err != nil {
		return 0, err
	}
	return info.UsedPercent(), nil
}

// Prune removes eligible dead directories untouched since cutoff and returns
// how many directories were removed.
func (t TmpFS) Prune(ctx context.Context, cutoff time.Time) (int, error) {
	rep, err := t.PruneDetailed(ctx, cutoff, false, true)
	return rep.ItemsRemoved, err
}

// Inspect measures the total regular-file bytes in top-level matching temp
// directories under Root without mutating disk.
func (t TmpFS) Inspect(ctx context.Context) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryTmp, Path: t.Root}
	if t.Root == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}
	rootInfo, err := os.Lstat(t.Root)
	if errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	rootDev, ok := statDev(rootInfo)
	if !ok {
		return rep, fmt.Errorf("disk: tmp stat %s: no device id", t.Root)
	}
	entries, err := os.ReadDir(t.Root)
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	uid := uint32(os.Geteuid()) //nolint:gosec // euid is non-negative on Unix
	prefixes := t.effectivePrefixes()
	var total int64
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if e.Type()&fs.ModeSymlink != 0 || !e.IsDir() || !hasAnyPrefix(e.Name(), prefixes) {
			continue
		}
		path := filepath.Join(t.Root, e.Name())
		sz, ok := ownedSameDevSize(ctx, path, rootDev, uid)
		if ok {
			total += sz
		}
	}
	rep.BytesBefore = total
	rep.BytesAfter = total
	return rep, nil
}

// PruneDetailed inspects or removes eligible dead temp directories under Root.
// When LockPath is non-empty and dryRun is false, PruneDetailed serializes
// execution under that flock.
func (t TmpFS) PruneDetailed(ctx context.Context, cutoff time.Time, dryRun, blockingLock bool) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryTmp, Path: t.Root}
	if err := ctx.Err(); err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	if t.Root == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}

	if t.LockPath != "" && !dryRun {
		unlock, err := AcquireLock(ctx, t.LockPath, blockingLock)
		if errors.Is(err, ErrLockBusy) {
			rep.Skipped = true
			rep.SkipReason = "lock busy"
			return rep, nil
		}
		if err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		defer unlock()
	}

	rootInfo, err := os.Lstat(t.Root)
	if errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	rootDev, ok := statDev(rootInfo)
	if !ok {
		return rep, fmt.Errorf("disk: tmp stat %s: no device id", t.Root)
	}
	entries, err := os.ReadDir(t.Root)
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}

	uid := uint32(os.Geteuid()) //nolint:gosec // euid is non-negative on Unix
	prefixes := t.effectivePrefixes()
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if e.Type()&fs.ModeSymlink != 0 || !e.IsDir() || !hasAnyPrefix(e.Name(), prefixes) {
			continue
		}
		path := filepath.Join(t.Root, e.Name())
		dead, sz := deadTree(ctx, path, rootDev, uid, cutoff)
		rep.BytesBefore += sz
		if !dead {
			continue
		}
		if !dryRun {
			chmodWritable(path)
			if err := os.RemoveAll(path); err != nil {
				rep.Error = err.Error()
				return rep, err
			}
		}
		rep.ReclaimedBytes += sz
		rep.ItemsRemoved++
	}
	rep.BytesAfter = max(int64(0), rep.BytesBefore-rep.ReclaimedBytes)
	return rep, nil
}

func (t TmpFS) effectivePrefixes() []string {
	if len(t.Prefixes) > 0 {
		return t.Prefixes
	}
	return DefaultTmpPrefixes
}

func hasAnyPrefix(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func statDev(info fs.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true //nolint:unconvert // Dev width differs per platform
}

func ownedSameDevSize(ctx context.Context, dir string, dev uint64, uid uint32) (int64, bool) {
	var total int64
	ok := true
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, walkErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if walkErr != nil {
			ok = false
			return fs.SkipAll
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			ok = false
			return fs.SkipAll
		}
		st, hasStat := info.Sys().(*syscall.Stat_t)
		if !hasStat || uint64(st.Dev) != dev || st.Uid != uid { //nolint:unconvert // Dev width differs per platform
			ok = false
			return fs.SkipAll
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err == nil && ok
}

// deadTree reports whether every entry under dir is on dev, owned by uid,
// symlink-free (no symlinks followed), and last modified before cutoff, along
// with the total regular-file bytes observed.
func deadTree(ctx context.Context, dir string, dev uint64, uid uint32, cutoff time.Time) (bool, int64) {
	dead := true
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, walkErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if walkErr != nil {
			dead = false
			return fs.SkipAll
		}
		if d.Type()&fs.ModeSymlink != 0 {
			// Symlinks are never followed; still check lstat metadata for dev/uid/mtime.
			info, err := d.Info()
			if err != nil {
				dead = false
				return fs.SkipAll
			}
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok || uint64(st.Dev) != dev || st.Uid != uid || !info.ModTime().Before(cutoff) { //nolint:unconvert // Dev width differs per platform
				dead = false
				return fs.SkipAll
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			dead = false
			return fs.SkipAll
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || uint64(st.Dev) != dev || st.Uid != uid || !info.ModTime().Before(cutoff) { //nolint:unconvert // Dev width differs per platform
			dead = false
			return fs.SkipAll
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return err == nil && dead, total
}
