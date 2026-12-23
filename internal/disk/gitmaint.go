// Serialized, interval-gated Git maintenance for multi-worktree repositories.

package disk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	gitMaintLockFile = "lotan-git-maint.lock"
	gitMaintTSFile   = "lotan-git-maint.ts"
)

// GitMaintOptions configures RunGitMaintenance.
type GitMaintOptions struct {
	RepoRoot      string
	IntervalHours int
	Force         bool
	DryRun        bool
	BlockingLock  bool
	Now           time.Time
	Runner        CmdRunner
}

// RunGitMaintenance acquires <git-common-dir>/lotan-git-maint.lock, checks the
// interval timestamp <git-common-dir>/lotan-git-maint.ts, and executes
// `git -C <repoRoot> maintenance run --auto` (falling back to
// `git -C <repoRoot> gc --auto --cruft`). It never passes `--prune=now`.
func RunGitMaintenance(ctx context.Context, opts GitMaintOptions) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryGitMaint, Path: opts.RepoRoot}
	if err := ctx.Err(); err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	if opts.RepoRoot == "" {
		rep.Skipped = true
		rep.SkipReason = "repo root unset"
		return rep, nil
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	runner := opts.Runner
	if runner == nil {
		runner = DefaultCmdRunner()
	}

	commonDir, err := resolveGitCommonDir(ctx, runner, opts.RepoRoot)
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}

	tsPath := filepath.Join(commonDir, gitMaintTSFile)
	interval := time.Duration(opts.IntervalHours) * time.Hour
	if !opts.Force && interval > 0 && !gitMaintDue(tsPath, now, interval) {
		rep.Skipped = true
		rep.SkipReason = "interval not elapsed"
		return rep, nil
	}

	objectsDir := filepath.Join(commonDir, "objects")
	beforeBytes, _ := dirSizeRegular(ctx, objectsDir)
	rep.BytesBefore = beforeBytes
	rep.BytesAfter = beforeBytes

	if opts.DryRun {
		return rep, nil
	}

	lockPath := filepath.Join(commonDir, gitMaintLockFile)
	unlock, err := AcquireLock(ctx, lockPath, opts.BlockingLock)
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

	// Re-check timestamp after acquiring the lock in case another process just ran.
	if !opts.Force && interval > 0 && !gitMaintDue(tsPath, now, interval) {
		rep.Skipped = true
		rep.SkipReason = "interval not elapsed"
		return rep, nil
	}

	if _, _, err := runner.Run(ctx, "", nil, "git", "-C", opts.RepoRoot, "maintenance", "run", "--auto"); err != nil {
		if ctx.Err() != nil {
			rep.Error = ctx.Err().Error()
			return rep, ctx.Err()
		}
		if _, _, gcErr := runner.Run(ctx, "", nil, "git", "-C", opts.RepoRoot, "gc", "--auto", "--cruft"); gcErr != nil {
			combined := fmt.Errorf("disk: git maintenance failed (%w) and gc --auto --cruft fallback failed (%w)", err, gcErr)
			rep.Error = combined.Error()
			return rep, combined
		}
	}

	if err := writeFileAtomic(tsPath, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: writing git maintenance stamp %s: %w", tsPath, err)
	}

	afterBytes, _ := dirSizeRegular(ctx, objectsDir)
	rep.BytesAfter = afterBytes
	rep.ReclaimedBytes = max(int64(0), beforeBytes-afterBytes)
	rep.ItemsRemoved = 1
	return rep, nil
}

func resolveGitCommonDir(ctx context.Context, runner CmdRunner, repoRoot string) (string, error) {
	stdout, stderr, err := runner.Run(ctx, "", nil, "git", "-C", repoRoot, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg != "" {
			return "", fmt.Errorf("disk: git-common-dir for %s: %w (%s)", repoRoot, err, msg)
		}
		return "", fmt.Errorf("disk: git-common-dir for %s: %w", repoRoot, err)
	}
	dir := strings.TrimSpace(string(stdout))
	if dir == "" {
		return "", fmt.Errorf("disk: git-common-dir for %s: empty output", repoRoot)
	}
	return filepath.Clean(dir), nil
}

func gitMaintDue(tsPath string, now time.Time, interval time.Duration) bool {
	raw, err := os.ReadFile(tsPath)
	if err != nil {
		return true
	}
	last, err := time.Parse(time.RFC3339, strings.TrimSpace(string(raw)))
	if err != nil {
		return true
	}
	return !now.Before(last.Add(interval))
}
