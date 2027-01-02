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
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	pytestContainerPrefix = "pytest-of-"
	pytestSessionPrefix   = "pytest-"

	// emergencyPytestSessionMinAge is the minimum idle age for a dead
	// pytest-<N> session directory (whose .lock PID is provably dead and
	// which has no open handles) to be pruned inside pytest-of-* under
	// hard disk/inode pressure.
	emergencyPytestSessionMinAge = 5 * time.Minute
)

// DefaultTmpPrefixes are the safe top-level directory prefixes eligible for
// /tmp cleanup.
var DefaultTmpPrefixes = []string{"pytest-", "tmp", "go-build", "lotan-sandbox-", "lotan-"}

// TmpFS measures and prunes dead, same-device, same-UID, symlink-free
// top-level directories under Root, and descends one level into pytest-of-*
// containers to prune dead pytest-* session subdirectories.
type TmpFS struct {
	Root      string
	LockPath  string
	Prefixes  []string
	StatFS    StatFSFunc
	Emergency bool
	Now       func() time.Time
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
		if strings.HasPrefix(e.Name(), pytestContainerPrefix) {
			if err := t.prunePytestContainer(ctx, path, rootDev, uid, cutoff, dryRun, &rep); err != nil {
				rep.Error = err.Error()
				return rep, err
			}
			continue
		}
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

func (t TmpFS) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

type pytestLockStatus int

const (
	pytestLockNone pytestLockStatus = iota
	pytestLockDead
	pytestLockLive
)

// prunePytestContainer handles a top-level pytest-of-<user> directory. When
// the entire container is dead (no live child locks, no open handles, every
// entry older than cutoff) the whole container is pruned as one item.
// Otherwise it descends one level and prunes individual dead pytest-* session
// subdirectories (cleaning up any sibling .lock file as well) while preserving
// active, locked, open, or symlinked entries.
func (t TmpFS) prunePytestContainer(
	ctx context.Context,
	containerPath string,
	rootDev uint64,
	uid uint32,
	cutoff time.Time,
	dryRun bool,
	rep *CategoryReport,
) error {
	info, err := os.Lstat(containerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return nil
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(st.Dev) != rootDev || st.Uid != uid { //nolint:unconvert // Dev width differs per platform
		return nil
	}

	children, err := os.ReadDir(containerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return nil
	}

	type childSession struct {
		dir         string
		siblingLock string
		lock        pytestLockStatus
	}
	var sessions []childSession
	anyLiveLock := false
	for _, ce := range children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ce.Type()&fs.ModeSymlink != 0 || !ce.IsDir() || !strings.HasPrefix(ce.Name(), pytestSessionPrefix) {
			continue
		}
		childDir := filepath.Join(containerPath, ce.Name())
		lockStatus, siblingLock := inspectPytestSessionLock(childDir, rootDev, uid)
		if lockStatus == pytestLockLive {
			anyLiveLock = true
		}
		sessions = append(sessions, childSession{
			dir:         childDir,
			siblingLock: siblingLock,
			lock:        lockStatus,
		})
	}

	// If no pytest-* child sessions exist, treat pytest-of-* as a plain top-level dir.
	if len(sessions) == 0 {
		dead, sz := deadTree(ctx, containerPath, rootDev, uid, cutoff)
		rep.BytesBefore += sz
		if !dead {
			return nil
		}
		if !dryRun {
			chmodWritable(containerPath)
			if err := os.RemoveAll(containerPath); err != nil {
				return err
			}
		}
		rep.ReclaimedBytes += sz
		rep.ItemsRemoved++
		return nil
	}

	// If the entire container is dead with no live child locks and no open
	// handles, remove the whole container.
	if !anyLiveLock {
		if wholeDead, wholeSz := deadTree(ctx, containerPath, rootDev, uid, cutoff); wholeDead {
			busy, err := openHandleDirs(ctx, []string{containerPath})
			if err != nil {
				return err
			}
			if !busy[containerPath] {
				rep.BytesBefore += wholeSz
				if !dryRun {
					chmodWritable(containerPath)
					if err := os.RemoveAll(containerPath); err != nil {
						return err
					}
				}
				rep.ReclaimedBytes += wholeSz
				rep.ItemsRemoved++
				return nil
			}
		}
	}

	// Descend one level and prune dead pytest-* session subdirectories.
	containerSz, containerSzOK := ownedSameDevSize(ctx, containerPath, rootDev, uid)
	if containerSzOK {
		rep.BytesBefore += containerSz
	}

	emergencyCutoff := t.now().Add(-emergencyPytestSessionMinAge)
	type candidate struct {
		dir         string
		siblingLock string
		size        int64
	}
	var candidates []candidate
	var candidateDirs []string
	for _, s := range sessions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.lock == pytestLockLive {
			continue
		}
		effectiveCutoff := cutoff
		if t.Emergency && s.lock == pytestLockDead && emergencyCutoff.After(effectiveCutoff) {
			effectiveCutoff = emergencyCutoff
		}
		dead, sz := deadTree(ctx, s.dir, rootDev, uid, effectiveCutoff)
		if !containerSzOK {
			rep.BytesBefore += sz
		}
		if !dead {
			continue
		}
		candidates = append(candidates, candidate{
			dir:         s.dir,
			siblingLock: s.siblingLock,
			size:        sz,
		})
		candidateDirs = append(candidateDirs, s.dir)
	}
	if len(candidates) == 0 {
		return nil
	}

	busy, err := openHandleDirs(ctx, candidateDirs)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if busy[c.dir] {
			continue
		}
		if !dryRun {
			chmodWritable(c.dir)
			if err := os.RemoveAll(c.dir); err != nil {
				return err
			}
			if c.siblingLock != "" {
				removeOwnedSameDevFile(c.siblingLock, rootDev, uid)
			}
		}
		rep.ReclaimedBytes += c.size
		rep.ItemsRemoved++
	}
	return nil
}

// inspectPytestSessionLock checks a pytest-* session directory's lock file.
// Real pytest writes `<childDir>/.lock` inside the session directory; a
// sibling `<childDir>.lock` is also honored if present. Either lock failing
// closed or reporting a live PID returns pytestLockLive.
func inspectPytestSessionLock(childDir string, dev uint64, uid uint32) (pytestLockStatus, string) {
	innerStatus := inspectPytestLock(filepath.Join(childDir, ".lock"), dev, uid)
	sibPath := childDir + ".lock"
	sibStatus := inspectPytestLock(sibPath, dev, uid)

	siblingLock := ""
	if sibStatus != pytestLockNone {
		siblingLock = sibPath
	}

	if innerStatus == pytestLockLive || sibStatus == pytestLockLive {
		return pytestLockLive, siblingLock
	}
	if innerStatus == pytestLockDead || sibStatus == pytestLockDead {
		return pytestLockDead, siblingLock
	}
	return pytestLockNone, siblingLock
}

// inspectPytestLock inspects a pytest lock file (`<childDir>/.lock` or a
// sibling `<childDir>.lock`), which pytest creates as a regular file containing
// the owning PID or a symlink to the owning PID on POSIX. Unknown or unreadable
// lock files fail closed as pytestLockLive.
func inspectPytestLock(lockPath string, dev uint64, uid uint32) pytestLockStatus {
	info, err := os.Lstat(lockPath)
	if errors.Is(err, os.ErrNotExist) {
		return pytestLockNone
	}
	if err != nil {
		return pytestLockLive
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(st.Dev) != dev || st.Uid != uid { //nolint:unconvert // Dev width differs per platform
		return pytestLockLive
	}

	var raw string
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(lockPath)
		if err != nil {
			return pytestLockLive
		}
		raw = target
	case info.Mode().IsRegular():
		if info.Size() > 4096 {
			return pytestLockLive
		}
		data, err := os.ReadFile(lockPath)
		if err != nil {
			return pytestLockLive
		}
		raw = string(data)
	default:
		return pytestLockLive
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return pytestLockNone
	}
	pid, ok := parseLockPID(trimmed)
	if !ok {
		return pytestLockLive
	}
	if pidAlive(pid) {
		return pytestLockLive
	}
	return pytestLockDead
}

func parseLockPID(s string) (int, bool) {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n, true
	}
	if strings.Contains(strings.ToLower(s), "pid") {
		fields := strings.FieldsFunc(s, func(r rune) bool {
			return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '=' || r == ':'
		})
		if len(fields) > 0 {
			if n, err := strconv.Atoi(fields[len(fields)-1]); err == nil && n > 0 {
				return n, true
			}
		}
	}
	return 0, false
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func removeOwnedSameDevFile(path string, dev uint64, uid uint32) {
	info, err := os.Lstat(path)
	if err != nil || info.IsDir() {
		return
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(st.Dev) != dev || st.Uid != uid { //nolint:unconvert // Dev width differs per platform
		return
	}
	_ = os.Remove(path)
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
