// Worktree-safe archive retention pruning for ~/.lotan/repos/<key>/archive/.

package disk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

const maxArchiveSummaryBytes = 1 << 20 // 1 MiB safety cap on summary.json reads

// ArchiveOptions configures PruneArchive.
type ArchiveOptions struct {
	ArchiveDir string
	MaxDays    int
	MaxBytes   int64
	DryRun     bool
	Now        time.Time
}

type archiveEntry struct {
	path      string
	name      string
	size      int64
	modTime   time.Time
	protected bool
}

// InspectArchive measures the total regular-file bytes under archiveDir
// read-only.
func InspectArchive(ctx context.Context, archiveDir string) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryArchive, Path: archiveDir}
	if archiveDir == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}
	sz, err := dirSizeRegular(ctx, archiveDir)
	if errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	rep.BytesBefore = sz
	rep.BytesAfter = sz
	return rep, nil
}

// PruneArchive scans opts.ArchiveDir, preserves any entry whose summary.json
// names a worktree path still present on disk, and prunes oldest unprotected
// entries exceeding opts.MaxDays or opts.MaxBytes (down to the 75% low
// watermark).
func PruneArchive(ctx context.Context, opts ArchiveOptions) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryArchive, Path: opts.ArchiveDir}
	if err := ctx.Err(); err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	if opts.ArchiveDir == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	dirInfo, err := os.Lstat(opts.ArchiveDir)
	if errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: archive stat %s: %w", opts.ArchiveDir, err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&fs.ModeSymlink != 0 {
		rep.Skipped = true
		rep.SkipReason = "not a real directory"
		return rep, nil
	}

	dirEntries, err := os.ReadDir(opts.ArchiveDir)
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: archive readdir %s: %w", opts.ArchiveDir, err)
	}

	var entries []archiveEntry
	var totalBytes int64
	for _, de := range dirEntries {
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if de.Type()&fs.ModeSymlink != 0 || !de.IsDir() {
			continue
		}
		ep := filepath.Join(opts.ArchiveDir, de.Name())
		fi, err := de.Info()
		if err != nil {
			continue
		}
		sz, _ := dirSizeRegular(ctx, ep)
		totalBytes += sz
		entries = append(entries, archiveEntry{
			path:      ep,
			name:      de.Name(),
			size:      sz,
			modTime:   fi.ModTime(),
			protected: archiveHasLiveWorktree(ep),
		})
	}
	rep.BytesBefore = totalBytes
	rep.BytesAfter = totalBytes

	slices.SortFunc(entries, func(a, b archiveEntry) int {
		if a.modTime.Before(b.modTime) {
			return -1
		}
		if a.modTime.After(b.modTime) {
			return 1
		}
		return strings.Compare(a.name, b.name)
	})

	evict := make([]bool, len(entries))
	remaining := totalBytes

	if opts.MaxDays > 0 {
		cutoff := now.AddDate(0, 0, -min(opts.MaxDays, config.MaxDiskRetentionDays))
		for i, e := range entries {
			if e.protected {
				continue
			}
			if e.modTime.Before(cutoff) {
				evict[i] = true
				remaining -= e.size
			}
		}
	}

	if opts.MaxBytes > 0 && remaining > opts.MaxBytes {
		target := int64(float64(opts.MaxBytes) * LowWatermarkRatio)
		for i, e := range entries {
			if remaining <= target {
				break
			}
			if evict[i] || e.protected {
				continue
			}
			evict[i] = true
			remaining -= e.size
		}
	}

	for i, e := range entries {
		if !evict[i] {
			continue
		}
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if !opts.DryRun {
			chmodWritable(e.path)
			if err := os.RemoveAll(e.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				rep.Error = err.Error()
				return rep, fmt.Errorf("disk: archive remove %s: %w", e.path, err)
			}
		}
		rep.ReclaimedBytes += e.size
		rep.ItemsRemoved++
	}
	rep.BytesAfter = max(int64(0), totalBytes-rep.ReclaimedBytes)
	return rep, nil
}

func archiveHasLiveWorktree(archiveEntryDir string) bool {
	summaryPath := filepath.Join(archiveEntryDir, "summary.json")
	fi, err := os.Lstat(summaryPath)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(summaryPath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxArchiveSummaryBytes))
	if err != nil {
		return false
	}
	var payload struct {
		Worktree string `json:"worktree"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	wt := strings.TrimSpace(payload.Worktree)
	if wt == "" {
		return false
	}
	_, err = os.Lstat(wt)
	return err == nil
}
