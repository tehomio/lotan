// TTL pruning of archived session handoffs under
// ~/.lotan/handoffs/<project>/archive/.

package disk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

const handoffArchiveDirName = "archive"

// HandoffArchiveOptions configures PruneHandoffArchive.
type HandoffArchiveOptions struct {
	HandoffsDir string
	MaxDays     int
	DryRun      bool
	Now         time.Time
}

type handoffFile struct {
	path    string
	size    int64
	modTime time.Time
}

// InspectHandoffArchive measures the regular .md bytes inside
// <handoffsDir>/<project>/archive/ read-only. Active handoffs, non-.md files,
// subdirectories and symlinks are never counted.
func InspectHandoffArchive(ctx context.Context, handoffsDir string) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryHandoffArchive, Path: handoffsDir}
	files, skip, err := scanHandoffArchive(ctx, handoffsDir)
	if skip != "" {
		rep.Skipped = true
		rep.SkipReason = skip
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	var total int64
	for _, f := range files {
		total += f.size
	}
	rep.BytesBefore = total
	rep.BytesAfter = total
	return rep, nil
}

// PruneHandoffArchive removes regular .md files inside
// <handoffsDir>/<project>/archive/ older than opts.MaxDays. With MaxDays <= 0
// it reports bytes and deletes nothing; with DryRun it reports the reclaimable
// count and bytes without deleting. Active handoffs directly under
// <handoffsDir>/<project>/, non-.md files and symlinks are never touched.
func PruneHandoffArchive(ctx context.Context, opts HandoffArchiveOptions) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryHandoffArchive, Path: opts.HandoffsDir}
	files, skip, err := scanHandoffArchive(ctx, opts.HandoffsDir)
	if skip != "" {
		rep.Skipped = true
		rep.SkipReason = skip
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	var total int64
	for _, f := range files {
		total += f.size
	}
	rep.BytesBefore = total
	rep.BytesAfter = total
	if opts.MaxDays <= 0 {
		return rep, nil
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.AddDate(0, 0, -min(opts.MaxDays, config.MaxDiskRetentionDays))

	var removeErrs []error
	var root string
	if !opts.DryRun && len(files) > 0 {
		// scanHandoffArchive already resolved this path successfully.
		r, err := filepath.EvalSymlinks(opts.HandoffsDir)
		if err != nil {
			err = fmt.Errorf("disk: handoffs resolve %s: %w", opts.HandoffsDir, err)
			rep.Error = err.Error()
			return rep, err
		}
		root = r
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if !f.modTime.Before(cutoff) {
			continue
		}
		if !opts.DryRun {
			// Re-check right before unlinking so a file swapped for a symlink
			// after the scan is never removed.
			fi, err := os.Lstat(f.path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				removeErrs = append(removeErrs, fmt.Errorf("disk: handoff stat %s: %w", f.path, err))
				continue
			}
			if !fi.Mode().IsRegular() {
				continue
			}
			// Re-verify full containment so a parent-directory symlink swap
			// after the scan cannot redirect the unlink outside the root.
			if !handoffContained(root, f.path) {
				continue
			}
			if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				removeErrs = append(removeErrs, fmt.Errorf("disk: handoff remove %s: %w", f.path, err))
				continue
			}
		}
		rep.ReclaimedBytes += f.size
		rep.ItemsRemoved++
	}
	rep.BytesAfter = max(int64(0), total-rep.ReclaimedBytes)
	if len(removeErrs) > 0 {
		err := errors.Join(removeErrs...)
		rep.Error = err.Error()
		return rep, err
	}
	return rep, nil
}

// scanHandoffArchive lists archived regular .md files, returning a non-empty
// skip reason when handoffsDir is unset, missing, or not a real directory.
func scanHandoffArchive(ctx context.Context, handoffsDir string) ([]handoffFile, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if handoffsDir == "" {
		return nil, "path unset", nil
	}
	rootInfo, err := os.Lstat(handoffsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "not present", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("disk: handoffs stat %s: %w", handoffsDir, err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&fs.ModeSymlink != 0 {
		return nil, "not a real directory", nil
	}
	root, err := filepath.EvalSymlinks(handoffsDir)
	if err != nil {
		return nil, "", fmt.Errorf("disk: handoffs resolve %s: %w", handoffsDir, err)
	}
	projects, err := os.ReadDir(handoffsDir)
	if err != nil {
		return nil, "", fmt.Errorf("disk: handoffs readdir %s: %w", handoffsDir, err)
	}
	var files []handoffFile
	for _, proj := range projects {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if proj.Type()&fs.ModeSymlink != 0 || !proj.IsDir() {
			continue
		}
		archDir := filepath.Join(handoffsDir, proj.Name(), handoffArchiveDirName)
		if !handoffContained(root, archDir) {
			continue
		}
		entries, err := os.ReadDir(archDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			p := filepath.Join(archDir, e.Name())
			fi, err := os.Lstat(p)
			if err != nil || !fi.Mode().IsRegular() || !handoffContained(root, p) {
				continue
			}
			files = append(files, handoffFile{path: p, size: fi.Size(), modTime: fi.ModTime()})
		}
	}
	return files, "", nil
}

// handoffContained reports whether p is a non-symlink path that resolves
// strictly inside the resolved handoffs root.
func handoffContained(root, p string) bool {
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&fs.ModeSymlink != 0 {
		return false
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
