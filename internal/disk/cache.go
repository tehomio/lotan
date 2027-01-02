// Ambient toolchain cache inspection, dual-criteria 75%-watermark trimming,
// and hard-floor emergency escalation.

package disk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
)

// Closed-set reclaim category names matching the observability specification.
const (
	CategoryWorktree       = "worktree"
	CategoryArtifacts      = "artifacts"
	CategoryGoCache        = "gocache"
	CategoryGolangCILint   = "golangci_lint"
	CategoryUV             = "uv"
	CategoryNPM            = "npm"
	CategoryCargo          = "cargo"
	CategoryArchive        = "archive"
	CategoryHandoffArchive = "handoff_archive" // ~/.lotan/handoffs/<project>/archive/
	CategoryBench          = "bench"
	CategoryTmp            = "tmp"
	CategoryGitMaint       = "git_maint"
	CategoryHubMirror      = "hub_mirror"
)

const (
	// LowWatermarkRatio is the fraction of a cache's size cap that proactive
	// trimming targets once the cache exceeds 100% of its cap.
	LowWatermarkRatio = 0.75
	// minActiveEntryAge prevents trimming active cache entries modified within
	// the last hour for uv, npm, and emergency cargo sweeps.
	minActiveEntryAge = time.Hour

	// minShardEntryAge protects active Go and golangci-lint build-cache shard
	// entries during scheduled trims. Go's cmd/go/internal/cache refreshes an
	// entry's mtime at most once per hour (mtimeInterval = 1h), so an entry
	// used by an active compile or link can already appear >1h old. A 24h floor
	// guarantees any entry read within the last 23h survives even when the
	// cache exceeds its size cap.
	minShardEntryAge = 24 * time.Hour

	// uvLockTimeoutSeconds bounds how long `uv cache prune` / `uv cache clean`
	// waits for ~/.cache/uv/.lock (UV_LOCK_TIMEOUT, in seconds). Long-lived
	// uvx processes hold a shared lock on that file; without this bound uv
	// waits 5 minutes by default.
	uvLockTimeoutSeconds = 2

	// defaultUVCmdTimeout is the hard per-command deadline for `uv cache prune`
	// and emergency `uv cache clean`, so a stalled uv binary cannot hold up
	// cache trimming or the scheduler tick.
	defaultUVCmdTimeout = 10 * time.Second

	// defaultToolchainCmdTimeout is the hard per-command deadline for emergency
	// `go clean -cache` and `npm cache clean --force`.
	defaultToolchainCmdTimeout = 15 * time.Second

	// execWaitDelay bounds how long exec.CommandContext waits for child stdio
	// to close after killing a timed-out subprocess.
	execWaitDelay = 2 * time.Second
)

// CategoryReport records the measured bytes and reclaim outcome for one
// category during inspection, dry-run planning, or applied reclaim.
type CategoryReport struct {
	Category       string `json:"category"`
	Path           string `json:"path,omitempty"`
	BytesBefore    int64  `json:"bytes_before"`
	BytesAfter     int64  `json:"bytes_after"`
	ReclaimedBytes int64  `json:"reclaimed_bytes"`
	ItemsRemoved   int    `json:"items_removed"`
	Skipped        bool   `json:"skipped,omitempty"`
	SkipReason     string `json:"skip_reason,omitempty"`
	Error          string `json:"error,omitempty"`
}

// CmdRunner abstracts external command execution and PATH lookups for
// deterministic testing.
type CmdRunner interface {
	Run(ctx context.Context, dir string, env []string, name string, args ...string) (stdout, stderr []byte, err error)
	LookPath(file string) (string, error)
}

type execCmdRunner struct{}

// DefaultCmdRunner returns a CmdRunner backed by os/exec.
func DefaultCmdRunner() CmdRunner { return execCmdRunner{} }

func (execCmdRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = execWaitDelay
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func (execCmdRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// CachePaths holds the resolved ambient toolchain cache directories.
type CachePaths struct {
	GoCache      string
	GolangCILint string
	UV           string
	NPM          string
	Cargo        string
}

// ResolveCachePaths resolves ambient toolchain cache directories from env and
// homeDir without reading global state when env is injected.
func ResolveCachePaths(homeDir string, env func(string) string) CachePaths {
	if env == nil {
		env = os.Getenv
	}
	pick := func(key, rel string) string {
		v := strings.TrimSpace(env(key))
		if v != "" && filepath.IsAbs(v) && (key != "GOCACHE" || !strings.EqualFold(v, "off")) {
			return filepath.Clean(v)
		}
		if homeDir == "" {
			return ""
		}
		return filepath.Join(homeDir, rel)
	}
	return CachePaths{
		GoCache:      pick("GOCACHE", filepath.Join(".cache", "go-build")),
		GolangCILint: pick("GOLANGCI_LINT_CACHE", filepath.Join(".cache", "golangci-lint")),
		UV:           pick("UV_CACHE_DIR", filepath.Join(".cache", "uv")),
		NPM:          pick("npm_config_cache", ".npm"),
		Cargo:        pick("CARGO_HOME", ".cargo"),
	}
}

// CacheOptions configures ambient cache inspection and trimming.
type CacheOptions struct {
	Paths               CachePaths
	Disk                config.Disk
	Emergency           bool
	DryRun              bool
	Now                 time.Time
	Runner              CmdRunner
	UVCmdTimeout        time.Duration
	ToolchainCmdTimeout time.Duration
}

// InspectCaches measures ambient toolchain cache sizes read-only.
func InspectCaches(ctx context.Context, paths CachePaths) []CategoryReport {
	items := []struct {
		cat  string
		path string
	}{
		{CategoryGoCache, paths.GoCache},
		{CategoryGolangCILint, paths.GolangCILint},
		{CategoryUV, paths.UV},
		{CategoryNPM, paths.NPM},
		{CategoryCargo, paths.Cargo},
	}
	out := make([]CategoryReport, 0, len(items))
	for _, it := range items {
		if ctx.Err() != nil {
			break
		}
		rep := CategoryReport{Category: it.cat, Path: it.path}
		if it.path == "" {
			rep.Skipped = true
			rep.SkipReason = "path unset"
			out = append(out, rep)
			continue
		}
		sz, err := dirSizeRegular(ctx, it.path)
		if errors.Is(err, os.ErrNotExist) {
			rep.Skipped = true
			rep.SkipReason = "not present"
		} else if err != nil {
			rep.Error = err.Error()
		} else {
			rep.BytesBefore = sz
			rep.BytesAfter = sz
		}
		out = append(out, rep)
	}
	return out
}

// TrimCaches trims ambient toolchain caches according to opts. When
// opts.Emergency is false, GOCACHE, golangci-lint, uv, and npm are trimmed via
// dual criteria (age + 75% low-watermark size cap) while ~/.cargo is left to
// Cargo GC. When opts.Emergency is true, hard-floor escalation cleans Go/uv/npm
// caches via their toolchains and trims aged (>1h) ~/.cargo/registry/{cache,src}
// without touching credentials, config, or bin/.
func TrimCaches(ctx context.Context, opts CacheOptions) ([]CategoryReport, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	runner := opts.Runner
	if runner == nil {
		runner = DefaultCmdRunner()
	}
	maxAge := time.Duration(opts.Disk.CacheMaxAgeDays) * 24 * time.Hour
	uvCmdTimeout := opts.UVCmdTimeout
	if uvCmdTimeout <= 0 {
		uvCmdTimeout = defaultUVCmdTimeout
	}
	toolchainCmdTimeout := opts.ToolchainCmdTimeout
	if toolchainCmdTimeout <= 0 {
		toolchainCmdTimeout = defaultToolchainCmdTimeout
	}

	if opts.Emergency {
		return trimCachesEmergency(ctx, opts.Paths, opts.DryRun, now, runner, uvCmdTimeout, toolchainCmdTimeout)
	}

	var reports []CategoryReport
	var errs []error

	goRep, err := trimShardCache(ctx, CategoryGoCache, opts.Paths.GoCache, gibToInt64(opts.Disk.GoCacheMaxGiB), maxAge, minShardEntryAge, opts.DryRun, now)
	reports = append(reports, goRep)
	if err != nil {
		errs = append(errs, err)
	}
	if ctx.Err() != nil {
		return reports, errors.Join(errs...)
	}

	lintRep, err := trimShardCache(ctx, CategoryGolangCILint, opts.Paths.GolangCILint, gibToInt64(opts.Disk.GolangCILintCacheMaxGiB), maxAge, minShardEntryAge, opts.DryRun, now)
	reports = append(reports, lintRep)
	if err != nil {
		errs = append(errs, err)
	}
	if ctx.Err() != nil {
		return reports, errors.Join(errs...)
	}

	uvRep, err := trimUVCache(ctx, opts.Paths.UV, gibToInt64(opts.Disk.UVCacheMaxGiB), maxAge, opts.DryRun, now, runner, uvCmdTimeout)
	reports = append(reports, uvRep)
	if err != nil {
		errs = append(errs, err)
	}
	if ctx.Err() != nil {
		return reports, errors.Join(errs...)
	}

	npmRep, err := trimNPMCache(ctx, opts.Paths.NPM, gibToInt64(opts.Disk.NPMCacheMaxGiB), maxAge, opts.DryRun, now)
	reports = append(reports, npmRep)
	if err != nil {
		errs = append(errs, err)
	}
	if ctx.Err() != nil {
		return reports, errors.Join(errs...)
	}

	cargoRep := CategoryReport{
		Category:   CategoryCargo,
		Path:       opts.Paths.Cargo,
		Skipped:    true,
		SkipReason: "managed by cargo GC outside hard floor",
	}
	if opts.Paths.Cargo != "" {
		if sz, statErr := dirSizeRegular(ctx, opts.Paths.Cargo); statErr == nil {
			cargoRep.BytesBefore = sz
			cargoRep.BytesAfter = sz
		}
	}
	reports = append(reports, cargoRep)

	return reports, errors.Join(errs...)
}

type trimCandidate struct {
	path    string
	size    int64
	modTime time.Time
	isDir   bool
}

// trimShardCache evicts oldest-mtime regular files strictly inside 00..ff hex
// shard directories. Bookkeeping files (trim.txt, testexpire.txt), locks,
// symlinks, and entries newer than minAge (when > 0) are never touched.
func trimShardCache(ctx context.Context, category, root string, capBytes int64, maxAge, minAge time.Duration, dryRun bool, now time.Time) (CategoryReport, error) {
	rep := CategoryReport{Category: category, Path: root}
	if err := ctx.Err(); err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	if root == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: %s stat %s: %w", category, root, err)
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		rep.Skipped = true
		rep.SkipReason = "not a real directory"
		return rep, nil
	}

	totalBytes, err := dirSizeRegular(ctx, root)
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: %s measure %s: %w", category, root, err)
	}
	rep.BytesBefore = totalBytes
	rep.BytesAfter = totalBytes

	topEntries, err := os.ReadDir(root)
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: %s readdir %s: %w", category, root, err)
	}

	var minAgeCutoff time.Time
	if minAge > 0 {
		minAgeCutoff = now.Add(-minAge)
	}

	var candidates []trimCandidate
	for _, te := range topEntries {
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if te.Type()&fs.ModeSymlink != 0 || !te.IsDir() || !isHexShard(te.Name()) {
			continue
		}
		shardDir := filepath.Join(root, te.Name())
		files, err := os.ReadDir(shardDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			rep.Error = err.Error()
			return rep, fmt.Errorf("disk: %s readdir shard %s: %w", category, shardDir, err)
		}
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				rep.Error = err.Error()
				return rep, err
			}
			if f.Type()&fs.ModeSymlink != 0 || f.IsDir() {
				continue
			}
			fi, err := f.Info()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				continue
			}
			if !fi.Mode().IsRegular() {
				continue
			}
			if minAge > 0 && !fi.ModTime().Before(minAgeCutoff) {
				continue
			}
			candidates = append(candidates, trimCandidate{
				path:    filepath.Join(shardDir, f.Name()),
				size:    fi.Size(),
				modTime: fi.ModTime(),
			})
		}
	}

	reclaimed, removed, err := evictCandidates(ctx, candidates, totalBytes, capBytes, maxAge, dryRun, now)
	rep.ReclaimedBytes = reclaimed
	rep.ItemsRemoved = removed
	rep.BytesAfter = max(int64(0), totalBytes-reclaimed)
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: %s trim: %w", category, err)
	}
	return rep, nil
}

func trimUVCache(ctx context.Context, root string, capBytes int64, maxAge time.Duration, dryRun bool, now time.Time, runner CmdRunner, cmdTimeout time.Duration) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryUV, Path: root}
	if err := ctx.Err(); err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	if root == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: uv stat %s: %w", root, err)
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		rep.Skipped = true
		rep.SkipReason = "not a real directory"
		return rep, nil
	}

	beforeBytes, err := dirSizeRegular(ctx, root)
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: uv measure %s: %w", root, err)
	}
	rep.BytesBefore = beforeBytes
	currentBytes := beforeBytes

	var pruneReclaimed int64
	if !dryRun && ctx.Err() == nil {
		if _, lpErr := runner.LookPath("uv"); lpErr == nil {
			pruneCtx, cancel := context.WithTimeout(ctx, cmdTimeout)
			_, _, runErr := runner.Run(
				pruneCtx,
				"",
				[]string{
					"UV_CACHE_DIR=" + root,
					fmt.Sprintf("UV_LOCK_TIMEOUT=%d", uvLockTimeoutSeconds),
				},
				"uv", "cache", "prune",
			)
			cancel()
			if runErr == nil {
				if afterPrune, mErr := dirSizeRegular(ctx, root); mErr == nil {
					if beforeBytes > afterPrune {
						pruneReclaimed = beforeBytes - afterPrune
					}
					currentBytes = afterPrune
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		rep.Error = err.Error()
		return rep, err
	}

	// Collect entries older than 1 hour under archive-v*, wheels-v*, simple-v*.
	candidates, err := collectUVCandidates(ctx, root, now.Add(-minActiveEntryAge))
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: uv readdir %s: %w", root, err)
	}

	evictedBytes, removed, err := evictCandidates(ctx, candidates, currentBytes, capBytes, maxAge, dryRun, now)
	rep.ReclaimedBytes = pruneReclaimed + evictedBytes
	rep.ItemsRemoved = removed
	rep.BytesAfter = max(int64(0), beforeBytes-rep.ReclaimedBytes)
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: uv trim: %w", err)
	}
	return rep, nil
}

func collectUVCandidates(ctx context.Context, root string, minAgeCutoff time.Time) ([]trimCandidate, error) {
	topEntries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var candidates []trimCandidate
	for _, te := range topEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if te.Type()&fs.ModeSymlink != 0 || !te.IsDir() {
			continue
		}
		name := te.Name()
		if !strings.HasPrefix(name, "archive-v") &&
			!strings.HasPrefix(name, "wheels-v") &&
			!strings.HasPrefix(name, "simple-v") {
			continue
		}
		bucketDir := filepath.Join(root, name)
		children, err := os.ReadDir(bucketDir)
		if err != nil {
			continue
		}
		for _, ch := range children {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if ch.Type()&fs.ModeSymlink != 0 {
				continue
			}
			chPath := filepath.Join(bucketDir, ch.Name())
			sz, maxMod, ok := subtreeStats(ctx, chPath)
			if !ok || !maxMod.Before(minAgeCutoff) {
				continue
			}
			candidates = append(candidates, trimCandidate{
				path:    chPath,
				size:    sz,
				modTime: maxMod,
				isDir:   ch.IsDir(),
			})
		}
	}
	return candidates, nil
}

func isUVLockContention(root string, stderr []byte) bool {
	lower := strings.ToLower(string(stderr))
	if strings.Contains(lower, "waiting for lock") ||
		strings.Contains(lower, "cache is currently in-use") {
		return true
	}
	return isUVCacheLockHeld(root)
}

func isUVCacheLockHeld(root string) bool {
	lockPath := filepath.Join(root, ".lock")
	info, err := os.Lstat(lockPath)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	fd := int(f.Fd()) //nolint:gosec // file descriptor fits in int on Unix
	if err := tryFlock(fd); err != nil {
		return errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN)
	}
	_ = unix.Flock(fd, unix.LOCK_UN)
	return false
}

func trimNPMCache(ctx context.Context, root string, capBytes int64, maxAge time.Duration, dryRun bool, now time.Time) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryNPM, Path: root}
	if err := ctx.Err(); err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	if root == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: npm stat %s: %w", root, err)
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		rep.Skipped = true
		rep.SkipReason = "not a real directory"
		return rep, nil
	}

	totalBytes, err := dirSizeRegular(ctx, root)
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: npm measure %s: %w", root, err)
	}
	rep.BytesBefore = totalBytes
	rep.BytesAfter = totalBytes

	cacache := filepath.Join(root, "_cacache")
	ci, err := os.Lstat(cacache)
	if errors.Is(err, os.ErrNotExist) || err != nil || !ci.IsDir() || ci.Mode()&fs.ModeSymlink != 0 {
		return rep, nil
	}

	minAgeCutoff := now.Add(-minActiveEntryAge)
	var candidates []trimCandidate
	_ = filepath.WalkDir(cacache, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil || !fi.Mode().IsRegular() || !fi.ModTime().Before(minAgeCutoff) {
			return nil
		}
		candidates = append(candidates, trimCandidate{
			path:    path,
			size:    fi.Size(),
			modTime: fi.ModTime(),
		})
		return nil
	})

	reclaimed, removed, err := evictCandidates(ctx, candidates, totalBytes, capBytes, maxAge, dryRun, now)
	rep.ReclaimedBytes = reclaimed
	rep.ItemsRemoved = removed
	rep.BytesAfter = max(int64(0), totalBytes-reclaimed)
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: npm trim: %w", err)
	}
	return rep, nil
}

func trimCachesEmergency(ctx context.Context, paths CachePaths, dryRun bool, now time.Time, runner CmdRunner, uvCmdTimeout, toolchainCmdTimeout time.Duration) ([]CategoryReport, error) {
	var reports []CategoryReport
	var errs []error

	// 1. go clean -cache
	if ctx.Err() != nil {
		return reports, ctx.Err()
	}
	goRep := CategoryReport{Category: CategoryGoCache, Path: paths.GoCache}
	if paths.GoCache != "" {
		if sz, err := dirSizeRegular(ctx, paths.GoCache); err == nil {
			goRep.BytesBefore = sz
			if dryRun {
				goRep.ReclaimedBytes = sz
				goRep.BytesAfter = 0
			} else if _, lpErr := runner.LookPath("go"); lpErr == nil {
				cmdCtx, cancel := context.WithTimeout(ctx, toolchainCmdTimeout)
				_, _, runErr := runner.Run(cmdCtx, "", []string{"GOCACHE=" + paths.GoCache}, "go", "clean", "-cache")
				cancel()
				if runErr != nil {
					goRep.Error = runErr.Error()
					errs = append(errs, fmt.Errorf("disk: emergency go clean -cache: %w", runErr))
					goRep.BytesAfter = sz
				} else {
					after, _ := dirSizeRegular(ctx, paths.GoCache)
					goRep.BytesAfter = after
					goRep.ReclaimedBytes = max(int64(0), sz-after)
				}
			} else {
				goRep.Skipped = true
				goRep.SkipReason = "go not on PATH"
				goRep.BytesAfter = sz
			}
		} else if errors.Is(err, os.ErrNotExist) {
			goRep.Skipped = true
			goRep.SkipReason = "not present"
		}
	} else {
		goRep.Skipped = true
		goRep.SkipReason = "path unset"
	}
	reports = append(reports, goRep)
	if ctx.Err() != nil {
		errs = append(errs, ctx.Err())
		return reports, errors.Join(errs...)
	}

	// 2. golangci-lint: trim all shard files under emergency pressure.
	lintRep, err := trimShardCache(ctx, CategoryGolangCILint, paths.GolangCILint, 1, 0, 0, dryRun, now)
	reports = append(reports, lintRep)
	if err != nil {
		errs = append(errs, err)
	}
	if ctx.Err() != nil {
		return reports, errors.Join(errs...)
	}

	// 3. uv cache clean (falling back to aged bucket eviction when another uv
	// process holds a shared lock on $UV_CACHE_DIR/.lock).
	uvRep := CategoryReport{Category: CategoryUV, Path: paths.UV}
	if paths.UV != "" {
		if sz, err := dirSizeRegular(ctx, paths.UV); err == nil {
			uvRep.BytesBefore = sz
			if dryRun {
				uvRep.ReclaimedBytes = sz
				uvRep.BytesAfter = 0
			} else if _, lpErr := runner.LookPath("uv"); lpErr == nil {
				cmdCtx, cancel := context.WithTimeout(ctx, uvCmdTimeout)
				_, stderr, runErr := runner.Run(
					cmdCtx,
					"",
					[]string{
						"UV_CACHE_DIR=" + paths.UV,
						fmt.Sprintf("UV_LOCK_TIMEOUT=%d", uvLockTimeoutSeconds),
					},
					"uv", "cache", "clean",
				)
				cancel()
				if runErr != nil && ctx.Err() == nil && isUVLockContention(paths.UV, stderr) {
					candidates, cErr := collectUVCandidates(ctx, paths.UV, now.Add(-minActiveEntryAge))
					if cErr != nil {
						uvRep.Error = cErr.Error()
						errs = append(errs, fmt.Errorf("disk: emergency uv cache fallback: %w", cErr))
						uvRep.BytesAfter = sz
					} else {
						sortCandidatesOldestFirst(candidates)
						var reclaimed int64
						var removed int
						var evictErr error
						for _, c := range candidates {
							if err := ctx.Err(); err != nil {
								evictErr = err
								break
							}
							if err := removeCandidate(c); err != nil && !errors.Is(err, os.ErrNotExist) {
								evictErr = err
								break
							}
							reclaimed += c.size
							removed++
						}
						uvRep.ReclaimedBytes = reclaimed
						uvRep.ItemsRemoved = removed
						uvRep.BytesAfter = max(int64(0), sz-reclaimed)
						if evictErr != nil {
							uvRep.Error = evictErr.Error()
							errs = append(errs, fmt.Errorf("disk: emergency uv cache fallback: %w", evictErr))
						}
					}
				} else if runErr != nil {
					detail := strings.TrimSpace(string(stderr))
					if detail != "" {
						uvRep.Error = fmt.Sprintf("%v: %s", runErr, detail)
						errs = append(errs, fmt.Errorf("disk: emergency uv cache clean: %w: %s", runErr, detail))
					} else {
						uvRep.Error = runErr.Error()
						errs = append(errs, fmt.Errorf("disk: emergency uv cache clean: %w", runErr))
					}
					uvRep.BytesAfter = sz
				} else {
					after, _ := dirSizeRegular(ctx, paths.UV)
					uvRep.BytesAfter = after
					uvRep.ReclaimedBytes = max(int64(0), sz-after)
				}
			} else {
				uvRep.Skipped = true
				uvRep.SkipReason = "uv not on PATH"
				uvRep.BytesAfter = sz
			}
		} else if errors.Is(err, os.ErrNotExist) {
			uvRep.Skipped = true
			uvRep.SkipReason = "not present"
		}
	} else {
		uvRep.Skipped = true
		uvRep.SkipReason = "path unset"
	}
	reports = append(reports, uvRep)
	if ctx.Err() != nil {
		errs = append(errs, ctx.Err())
		return reports, errors.Join(errs...)
	}

	// 4. npm cache clean --force
	npmRep := CategoryReport{Category: CategoryNPM, Path: paths.NPM}
	if paths.NPM != "" {
		if sz, err := dirSizeRegular(ctx, paths.NPM); err == nil {
			npmRep.BytesBefore = sz
			if dryRun {
				npmRep.ReclaimedBytes = sz
				npmRep.BytesAfter = 0
			} else if _, lpErr := runner.LookPath("npm"); lpErr == nil {
				cmdCtx, cancel := context.WithTimeout(ctx, toolchainCmdTimeout)
				_, _, runErr := runner.Run(cmdCtx, "", []string{"npm_config_cache=" + paths.NPM}, "npm", "cache", "clean", "--force")
				cancel()
				if runErr != nil {
					npmRep.Error = runErr.Error()
					errs = append(errs, fmt.Errorf("disk: emergency npm cache clean: %w", runErr))
					npmRep.BytesAfter = sz
				} else {
					after, _ := dirSizeRegular(ctx, paths.NPM)
					npmRep.BytesAfter = after
					npmRep.ReclaimedBytes = max(int64(0), sz-after)
				}
			} else {
				npmRep.Skipped = true
				npmRep.SkipReason = "npm not on PATH"
				npmRep.BytesAfter = sz
			}
		} else if errors.Is(err, os.ErrNotExist) {
			npmRep.Skipped = true
			npmRep.SkipReason = "not present"
		}
	} else {
		npmRep.Skipped = true
		npmRep.SkipReason = "path unset"
	}
	reports = append(reports, npmRep)
	if ctx.Err() != nil {
		errs = append(errs, ctx.Err())
		return reports, errors.Join(errs...)
	}

	// 5. ~/.cargo/registry/{cache,src} (>1h old only; never touch credentials*, config.toml, bin/)
	cargoRep, err := trimCargoEmergency(ctx, paths.Cargo, dryRun, now)
	reports = append(reports, cargoRep)
	if err != nil {
		errs = append(errs, err)
	}

	return reports, errors.Join(errs...)
}

func trimCargoEmergency(ctx context.Context, cargoHome string, dryRun bool, now time.Time) (CategoryReport, error) {
	rep := CategoryReport{Category: CategoryCargo, Path: cargoHome}
	if err := ctx.Err(); err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	if cargoHome == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}
	info, err := os.Lstat(cargoHome)
	if errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	}
	if err != nil || !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		rep.Skipped = true
		rep.SkipReason = "not a real directory"
		return rep, nil
	}

	totalBytes, _ := dirSizeRegular(ctx, cargoHome)
	rep.BytesBefore = totalBytes
	rep.BytesAfter = totalBytes

	cutoff := now.Add(-minActiveEntryAge)
	var candidates []trimCandidate

	for _, sub := range []string{"cache", "src"} {
		bucket := filepath.Join(cargoHome, "registry", sub)
		bi, err := os.Lstat(bucket)
		if err != nil || !bi.IsDir() || bi.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		indexDirs, err := os.ReadDir(bucket)
		if err != nil {
			continue
		}
		for _, idx := range indexDirs {
			if idx.Type()&fs.ModeSymlink != 0 {
				continue
			}
			idxPath := filepath.Join(bucket, idx.Name())
			if !idx.IsDir() {
				fi, err := idx.Info()
				if err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(cutoff) {
					candidates = append(candidates, trimCandidate{
						path:    idxPath,
						size:    fi.Size(),
						modTime: fi.ModTime(),
					})
				}
				continue
			}
			entries, err := os.ReadDir(idxPath)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.Type()&fs.ModeSymlink != 0 {
					continue
				}
				ep := filepath.Join(idxPath, e.Name())
				sz, maxMod, ok := subtreeStats(ctx, ep)
				if !ok || !maxMod.Before(cutoff) {
					continue
				}
				candidates = append(candidates, trimCandidate{
					path:    ep,
					size:    sz,
					modTime: maxMod,
					isDir:   e.IsDir(),
				})
			}
		}
	}

	// Sort oldest first and remove all eligible >1h registry/{cache,src} items.
	sortCandidatesOldestFirst(candidates)
	var reclaimed int64
	var removed int
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if !dryRun {
			if err := removeCandidate(c); err != nil && !errors.Is(err, os.ErrNotExist) {
				rep.Error = err.Error()
				return rep, fmt.Errorf("disk: cargo emergency remove %s: %w", c.path, err)
			}
		}
		reclaimed += c.size
		removed++
	}
	rep.ReclaimedBytes = reclaimed
	rep.ItemsRemoved = removed
	rep.BytesAfter = max(int64(0), totalBytes-reclaimed)
	return rep, nil
}

func evictCandidates(ctx context.Context, candidates []trimCandidate, totalBytes, capBytes int64, maxAge time.Duration, dryRun bool, now time.Time) (int64, int, error) {
	if len(candidates) == 0 {
		return 0, 0, nil
	}
	sortCandidatesOldestFirst(candidates)

	evict := make([]bool, len(candidates))
	remaining := totalBytes

	if maxAge > 0 {
		cutoff := now.Add(-maxAge)
		for i, c := range candidates {
			if c.modTime.Before(cutoff) {
				evict[i] = true
				remaining -= c.size
			}
		}
	}

	if capBytes > 0 && remaining > capBytes {
		target := int64(float64(capBytes) * LowWatermarkRatio)
		for i, c := range candidates {
			if remaining <= target {
				break
			}
			if evict[i] {
				continue
			}
			evict[i] = true
			remaining -= c.size
		}
	}

	var reclaimed int64
	var removed int
	for i, c := range candidates {
		if !evict[i] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return reclaimed, removed, err
		}
		if !dryRun {
			if err := removeCandidate(c); err != nil && !errors.Is(err, os.ErrNotExist) {
				return reclaimed, removed, err
			}
		}
		reclaimed += c.size
		removed++
	}
	return reclaimed, removed, nil
}

func sortCandidatesOldestFirst(candidates []trimCandidate) {
	slices.SortFunc(candidates, func(a, b trimCandidate) int {
		if a.modTime.Before(b.modTime) {
			return -1
		}
		if a.modTime.After(b.modTime) {
			return 1
		}
		return strings.Compare(a.path, b.path)
	})
}

func removeCandidate(c trimCandidate) error {
	if c.isDir {
		chmodWritable(c.path)
		return os.RemoveAll(c.path)
	}
	return os.Remove(c.path)
}

func isHexShard(name string) bool {
	return len(name) == 2 && isLowerHex(name[0]) && isLowerHex(name[1])
}

func isLowerHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
}

// dirSizeRegular sums regular-file byte sizes under root without following symlinks.
func dirSizeRegular(ctx context.Context, root string) (int64, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return 0, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return 0, nil
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			return info.Size(), nil
		}
		return 0, nil
	}
	var total int64
	err = filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		total += fi.Size()
		return nil
	})
	return total, err
}

// subtreeStats returns the regular-file byte size and newest mtime of path
// (file or directory) without following symlinks.
func subtreeStats(ctx context.Context, path string) (int64, time.Time, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 {
		return 0, time.Time{}, false
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return 0, time.Time{}, false
		}
		return info.Size(), info.ModTime(), true
	}
	var total int64
	maxMod := info.ModTime()
	ok := true
	err = filepath.WalkDir(path, func(_ string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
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
		fi, err := d.Info()
		if err != nil {
			ok = false
			return fs.SkipAll
		}
		if fi.ModTime().After(maxMod) {
			maxMod = fi.ModTime()
		}
		if fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	if err != nil || !ok {
		return 0, time.Time{}, false
	}
	return total, maxMod, true
}

// chmodWritable adds owner read/write/exec bits on directories inside root so
// read-only build/cache trees can be removed without touching non-directory
// file modes (which would corrupt hard-linked files outside the tree).
func chmodWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 || !d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		_ = os.Chmod(p, info.Mode().Perm()|0o700)
		return nil
	})
}
