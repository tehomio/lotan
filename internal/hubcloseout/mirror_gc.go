package hubcloseout

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/process"
)

const (
	// DefaultMirrorMaintainInterval is the cadence of lotan-server's background
	// bare-mirror GC and orphan eviction loop.
	DefaultMirrorMaintainInterval = time.Hour

	// DefaultOrphanWorktreeMaxAge is the minimum age before an inactive
	// worktree-* directory is treated as an orphan and removed.
	DefaultOrphanWorktreeMaxAge = time.Hour

	// DefaultOrphanMirrorMaxAge is the minimum age before an unreferenced
	// <hash>.git mirror directory is evicted.
	DefaultOrphanMirrorMaxAge = 24 * time.Hour
)

// MirrorGCOptions configures a Mirrors.Maintain pass. Zero values select the
// defaults (1h for orphan worktrees, 24h for orphan mirrors, time.Now).
type MirrorGCOptions struct {
	OrphanWorktreeMaxAge time.Duration
	OrphanMirrorMaxAge   time.Duration
	Now                  func() time.Time
}

// MirrorGCResult summarizes one Mirrors.Maintain pass.
type MirrorGCResult struct {
	RemovedWorktrees  int
	RemovedMirrors    int
	MaintainedMirrors int
	ReclaimedBytes    int64
}

// Maintain removes aged orphan worktree-* directories (not currently tracked
// in activeWorktrees) and aged <hash>.git.clone side directories of first
// clones no longer in flight (a server stopped mid-clone; counted as removed
// worktrees), evicts aged unreferenced <hash>.git bare mirrors, and
// runs per-mirror mutex-serialized `git worktree prune` and
// `git gc --auto --cruft` (never --prune=now) on kept mirrors.
//
// When activeHubRepoIDs is nil (for example when store.ListRepos failed),
// orphan mirror eviction is skipped fail-safe while orphan worktree cleanup
// and per-mirror git maintenance still run.
func (m *Mirrors) Maintain(ctx context.Context, activeHubRepoIDs map[string]struct{}, opts MirrorGCOptions) (MirrorGCResult, error) {
	var res MirrorGCResult
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if m.Dir == "" {
		return res, nil
	}
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return res, fmt.Errorf("read mirror dir %s: %w", m.Dir, err)
	}

	worktreeMaxAge := opts.OrphanWorktreeMaxAge
	if worktreeMaxAge <= 0 {
		worktreeMaxAge = DefaultOrphanWorktreeMaxAge
	}
	mirrorMaxAge := opts.OrphanMirrorMaxAge
	if mirrorMaxAge <= 0 {
		mirrorMaxAge = DefaultOrphanMirrorMaxAge
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	var activeMirrorDirs map[string]struct{}
	if activeHubRepoIDs != nil {
		activeMirrorDirs = make(map[string]struct{}, len(activeHubRepoIDs))
		for id := range activeHubRepoIDs {
			activeMirrorDirs[mirrorDirName(id)] = struct{}{}
		}
	}

	var (
		mirrorNames []string
		errs        []error
	)

	// Pass 1: remove aged orphan worktree-* directories before pruning bare
	// mirrors so git worktree prune clears their stale admin entries in the
	// same pass.
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		// entry.IsDir uses lstat, so symlinks are never followed or removed.
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if isMirrorDirName(name) {
			mirrorNames = append(mirrorNames, name)
			continue
		}
		if base, ok := strings.CutSuffix(name, cloneSuffix); ok && isMirrorDirName(base) {
			size, err := m.evictStaleClone(base, now, worktreeMaxAge)
			if err != nil {
				errs = append(errs, err)
			} else if size >= 0 {
				res.RemovedWorktrees++
				res.ReclaimedBytes += size
			}
			continue
		}
		if !strings.HasPrefix(name, "worktree-") {
			continue
		}
		fullPath := filepath.Clean(filepath.Join(m.Dir, name))
		if m.isActiveWorktree(fullPath) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			errs = append(errs, fmt.Errorf("stat orphan worktree %s: %w", name, err))
			continue
		}
		if now.Sub(info.ModTime()) <= worktreeMaxAge {
			continue
		}
		size := dirSizeBytes(fullPath)
		if err := os.RemoveAll(fullPath); err != nil {
			errs = append(errs, fmt.Errorf("remove orphan worktree %s: %w", name, err))
			continue
		}
		res.RemovedWorktrees++
		res.ReclaimedBytes += size
	}

	runner := &gitRunner{inner: m.Runner, dir: m.Dir, forgeToken: true}

	// Pass 2: evict aged unreferenced mirrors (when activeMirrorDirs != nil)
	// or run mutex-serialized git worktree prune + git gc --auto --cruft on
	// kept mirrors.
	for _, name := range mirrorNames {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if err := m.maintainMirror(ctx, runner, name, activeMirrorDirs, mirrorMaxAge, now, &res); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return res, err
			}
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return res, errors.Join(errs...)
	}
	return res, nil
}

func (m *Mirrors) maintainMirror(
	ctx context.Context,
	runner process.Runner,
	name string,
	activeMirrorDirs map[string]struct{},
	mirrorMaxAge time.Duration,
	now time.Time,
	res *MirrorGCResult,
) error {
	unlock := m.lockMirror(name)
	defer unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	fullPath := filepath.Clean(filepath.Join(m.Dir, name))
	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat mirror %s: %w", name, err)
	}
	if !info.IsDir() {
		return nil
	}

	if activeMirrorDirs != nil {
		if _, active := activeMirrorDirs[name]; !active && now.Sub(info.ModTime()) > mirrorMaxAge {
			size := dirSizeBytes(fullPath)
			if err := os.RemoveAll(fullPath); err != nil {
				return fmt.Errorf("remove orphan mirror %s: %w", name, err)
			}
			res.RemovedMirrors++
			res.ReclaimedBytes += size
			return nil
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := runner.Run([]string{"git", "-c", noHooks, "-C", fullPath, "worktree", "prune"}, process.Options{}); err != nil {
		return fmt.Errorf("worktree prune mirror %s: %w", name, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := runner.Run([]string{"git", "-c", noHooks, "-C", fullPath, "gc", "--auto", "--cruft"}, process.Options{}); err != nil {
		return fmt.Errorf("gc mirror %s: %w", name, err)
	}
	res.MaintainedMirrors++
	return nil
}

// evictStaleClone removes the first-clone side directory of mirror base when
// it is older than maxAge and no clone of base is in flight, returning the
// bytes reclaimed, or -1 when it was kept. The directory is renamed aside
// under m.mu, so a clone starting meanwhile never has its fresh side
// directory removed from under it.
func (m *Mirrors) evictStaleClone(base string, now time.Time, maxAge time.Duration) (int64, error) {
	tmp := filepath.Join(m.Dir, base+cloneSuffix)
	gone := tmp + ".gc"
	m.mu.Lock()
	if st := m.clones[base]; st != nil && st.attempt != nil {
		m.mu.Unlock()
		return -1, nil
	}
	info, err := os.Lstat(tmp)
	if err != nil || !info.IsDir() || now.Sub(info.ModTime()) <= maxAge {
		m.mu.Unlock()
		return -1, nil
	}
	_ = os.RemoveAll(gone)
	err = os.Rename(tmp, gone)
	m.mu.Unlock()
	if err != nil {
		return -1, fmt.Errorf("remove stale first clone %s: %w", base+cloneSuffix, err)
	}
	size := dirSizeBytes(gone)
	if err := os.RemoveAll(gone); err != nil {
		return -1, fmt.Errorf("remove stale first clone %s: %w", base+cloneSuffix, err)
	}
	return size, nil
}

// isMirrorDirName reports whether name matches <16-lowercase-hex>.git as
// produced by mirrorDirName.
func isMirrorDirName(name string) bool {
	const hashLen = 16
	if len(name) != hashLen+4 || !strings.HasSuffix(name, ".git") {
		return false
	}
	for i := 0; i < hashLen; i++ {
		c := name[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
