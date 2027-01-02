// Orchestrator for workstation disk inspection, manual GC, and scheduler
// CheckAndReclaim passes.

package disk

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/config"
)

const (
	// InspectSchema is the JSON schema identifier for `lotan disk --json`.
	InspectSchema = "lotan.disk/v1"
	// GCSchema is the JSON schema identifier for `lotan disk gc --json`.
	GCSchema = "lotan.disk.gc/v1"
)

// WorktreeReclaimFunc is an optional injectable hook for worktree sweeping or
// idle artifact stripping, allowing callers (scheduler/CLI) to wire
// internal/worktreesweep without creating an import cycle.
type WorktreeReclaimFunc func(ctx context.Context, dryRun bool) (CategoryReport, error)

// ManagerConfig configures a Manager with explicit injectable seams so unit
// tests run hermetically with zero global state.
type ManagerConfig struct {
	Disk           config.Disk
	RepoRoot       string
	WorktreeParent string
	StateDir       string
	ArchiveDir     string
	HandoffsDir    string
	BenchDir       string
	HomeDir        string
	Env            func(string) string
	StatFS         StatFSFunc
	Clock          func() time.Time
	Runner         CmdRunner

	// Optional hooks invoked at the start of the tiered reclaim order.
	SweepWorktrees WorktreeReclaimFunc
	StripArtifacts WorktreeReclaimFunc
}

// Manager coordinates disk probing, policy evaluation, host-locked reclaim,
// and state persistence for one repository/workstation context.
type Manager struct {
	cfg ManagerConfig
}

// NewManager constructs a Manager from cfg.
func NewManager(cfg ManagerConfig) *Manager {
	return &Manager{cfg: cfg}
}

// InspectReport is the read-only disk breakdown returned by Manager.Inspect.
type InspectReport struct {
	Schema     string           `json:"schema"`
	CheckedAt  time.Time        `json:"checked_at"`
	Mounts     []MountInfo      `json:"mounts"`
	Decision   PolicyDecision   `json:"decision"`
	State      State            `json:"state"`
	Categories []CategoryReport `json:"categories"`
}

// GCOptions controls Manager.GC.
type GCOptions struct {
	Apply     bool
	Emergency bool
}

// GCReport is the dry-run plan or applied reclaim summary returned by
// Manager.GC.
type GCReport struct {
	Schema              string           `json:"schema"`
	Applied             bool             `json:"applied"`
	Emergency           bool             `json:"emergency"`
	Tier                string           `json:"tier"`
	CheckedAt           time.Time        `json:"checked_at"`
	Before              PolicyDecision   `json:"before"`
	After               PolicyDecision   `json:"after"`
	Categories          []CategoryReport `json:"categories"`
	TotalReclaimedBytes int64            `json:"total_reclaimed_bytes"`
	HoldActive          bool             `json:"hold_active"`
	HoldReason          string           `json:"hold_reason,omitempty"`
	Errors              []string         `json:"errors,omitempty"`
}

// ReclaimResult is the outcome of one scheduler Manager.CheckAndReclaim pass.
type ReclaimResult struct {
	Tier                string           `json:"tier"`
	Outcome             string           `json:"outcome"`
	RanReclaim          bool             `json:"ran_reclaim"`
	SkippedLockBusy     bool             `json:"skipped_lock_busy,omitempty"`
	HoldEntered         bool             `json:"hold_entered,omitempty"`
	HoldCleared         bool             `json:"hold_cleared,omitempty"`
	TotalReclaimedBytes int64            `json:"total_reclaimed_bytes"`
	Mounts              []MountInfo      `json:"mounts"`
	Decision            PolicyDecision   `json:"decision"`
	State               State            `json:"state"`
	Categories          []CategoryReport `json:"categories,omitempty"`
	Errors              []string         `json:"errors,omitempty"`
}

// StatusReport is the cheap read-only snapshot returned by Manager.Status:
// statfs probes and the persisted state, with no directory walk.
type StatusReport struct {
	CheckedAt time.Time      `json:"checked_at"`
	Mounts    []MountInfo    `json:"mounts"`
	Decision  PolicyDecision `json:"decision"`
	State     State          `json:"state"`
}

// Status probes the monitored filesystems, loads the persisted state and
// evaluates policy against it. Unlike Inspect it measures no category and
// walks nothing, so `lotan status` can call it on every invocation. It writes
// nothing.
func (m *Manager) Status() (StatusReport, error) {
	now := m.now().UTC()
	mounts, err := ProbePaths(m.probeTargets(), m.statfs())
	if err != nil {
		return StatusReport{}, err
	}
	prev, err := LoadState(m.cfg.StateDir)
	if err != nil {
		return StatusReport{}, err
	}
	return StatusReport{
		CheckedAt: now,
		Mounts:    mounts,
		Decision:  Evaluate(mounts, m.cfg.Disk, prev.HoldActive),
		State:     prev,
	}, nil
}

// Inspect probes monitored filesystems, evaluates policy against persisted
// state, and measures category byte breakdowns strictly read-only.
func (m *Manager) Inspect(ctx context.Context) (InspectReport, error) {
	now := m.now().UTC()
	mounts, err := ProbePaths(m.probeTargets(), m.statfs())
	if err != nil {
		return InspectReport{}, err
	}
	prev, err := LoadState(m.cfg.StateDir)
	if err != nil {
		return InspectReport{}, err
	}
	decision := Evaluate(mounts, m.cfg.Disk, prev.HoldActive)

	var cats []CategoryReport
	if m.cfg.SweepWorktrees != nil {
		rep, hookErr := m.cfg.SweepWorktrees(ctx, true)
		if rep.Category == "" {
			rep.Category = CategoryWorktree
		}
		if hookErr != nil && rep.Error == "" {
			rep.Error = hookErr.Error()
		}
		cats = append(cats, rep)
	}
	if m.cfg.StripArtifacts != nil {
		rep, hookErr := m.cfg.StripArtifacts(ctx, true)
		if rep.Category == "" {
			rep.Category = CategoryArtifacts
		}
		if hookErr != nil && rep.Error == "" {
			rep.Error = hookErr.Error()
		}
		cats = append(cats, rep)
	}

	cats = append(cats, InspectCaches(ctx, m.cachePaths())...)

	archRep, _ := InspectArchive(ctx, m.archiveDir())
	cats = append(cats, archRep)

	handoffRep, _ := InspectHandoffArchive(ctx, m.handoffsDir())
	cats = append(cats, handoffRep)

	cats = append(cats, m.inspectBench())

	tmpRep, _ := (TmpFS{Root: m.tmpDir(), StatFS: m.statfs()}).Inspect(ctx)
	cats = append(cats, tmpRep)

	return InspectReport{
		Schema:     InspectSchema,
		CheckedAt:  now,
		Mounts:     mounts,
		Decision:   decision,
		State:      prev,
		Categories: cats,
	}, nil
}

// GC plans reclaim read-only when opts.Apply is false, or executes serialized
// reclaim under ~/.lotan/disk-gc.lock when opts.Apply is true.
func (m *Manager) GC(ctx context.Context, opts GCOptions) (GCReport, error) {
	now := m.now().UTC()
	mountsBefore, err := ProbePaths(m.probeTargets(), m.statfs())
	if err != nil {
		return GCReport{}, err
	}
	prev, err := LoadState(m.cfg.StateDir)
	if err != nil {
		return GCReport{}, err
	}
	before := Evaluate(mountsBefore, m.cfg.Disk, prev.HoldActive)
	emergency := opts.Emergency || before.HardPressure

	tier := "manual"
	if emergency {
		tier = "hard"
	} else if before.SoftPressure {
		tier = "soft"
	}

	if opts.Apply {
		home := m.homeDir()
		if home == "" {
			return GCReport{}, errors.New("disk: cannot acquire host gc lock: home directory unknown")
		}
		unlock, lockErr := AcquireLock(ctx, HostLockPath(home), true)
		if lockErr != nil {
			return GCReport{}, lockErr
		}
		defer unlock()
	}

	cats, totalReclaimed, runErrs := m.executeReclaimOrder(ctx, before, !opts.Apply, emergency, true, now)

	after := before
	if opts.Apply {
		mountsAfter, probeErr := ProbePaths(m.probeTargets(), m.statfs())
		if probeErr != nil {
			runErrs = append(runErrs, probeErr)
		} else {
			after = Evaluate(mountsAfter, m.cfg.Disk, prev.HoldActive)
			nextState := m.buildNextState(prev, mountsAfter, after, now, true, totalReclaimed, tier)
			if saveErr := SaveState(m.cfg.StateDir, nextState); saveErr != nil {
				runErrs = append(runErrs, saveErr)
			}
		}
	}

	errStrings := make([]string, 0, len(runErrs))
	for _, e := range runErrs {
		errStrings = append(errStrings, e.Error())
	}

	rep := GCReport{
		Schema:              GCSchema,
		Applied:             opts.Apply,
		Emergency:           emergency,
		Tier:                tier,
		CheckedAt:           now,
		Before:              before,
		After:               after,
		Categories:          cats,
		TotalReclaimedBytes: totalReclaimed,
		HoldActive:          after.HoldActive,
		HoldReason:          after.Reason,
		Errors:              errStrings,
	}
	return rep, errors.Join(runErrs...)
}

// CheckAndReclaim runs one scheduler hygiene pass: probe -> decide whether
// reclaim is due (hard, soft, or scheduled interval) -> host-locked tiered
// reclaim -> re-probe -> hysteresis evaluation -> atomic 0600 disk-state.json.
func (m *Manager) CheckAndReclaim(ctx context.Context) (ReclaimResult, error) {
	now := m.now().UTC()
	mountsBefore, err := ProbePaths(m.probeTargets(), m.statfs())
	if err != nil {
		return ReclaimResult{}, err
	}
	prev, err := LoadState(m.cfg.StateDir)
	if err != nil {
		return ReclaimResult{}, err
	}
	before := Evaluate(mountsBefore, m.cfg.Disk, prev.HoldActive)

	interval := time.Duration(m.cfg.Disk.HygieneIntervalMinutes) * time.Minute
	scheduledDue := prev.LastReclaimAt.IsZero() || (interval > 0 && !now.Before(prev.LastReclaimAt.Add(interval)))

	var tier string
	switch {
	case before.HardPressure:
		tier = "hard"
	case before.SoftPressure:
		tier = "soft"
	case scheduledDue:
		tier = "scheduled"
	default:
		// No reclaim needed this tick; refresh persisted state & hold status.
		nextState := m.buildNextState(prev, mountsBefore, before, now, false, 0, "")
		if err := SaveState(m.cfg.StateDir, nextState); err != nil {
			return ReclaimResult{}, err
		}
		return ReclaimResult{
			Tier:        "ok",
			Outcome:     "ok",
			RanReclaim:  false,
			HoldEntered: !prev.HoldActive && before.HoldActive,
			HoldCleared: prev.HoldActive && !before.HoldActive,
			Mounts:      mountsBefore,
			Decision:    before,
			State:       nextState,
		}, nil
	}

	emergency := tier == "hard"
	home := m.homeDir()
	if home == "" {
		return ReclaimResult{}, errors.New("disk: cannot acquire host gc lock: home directory unknown")
	}
	unlock, lockErr := AcquireLock(ctx, HostLockPath(home), emergency)
	if errors.Is(lockErr, ErrLockBusy) {
		nextState := m.buildNextState(prev, mountsBefore, before, now, false, 0, "")
		if err := SaveState(m.cfg.StateDir, nextState); err != nil {
			return ReclaimResult{}, err
		}
		return ReclaimResult{
			Tier:            tier,
			Outcome:         "skipped_busy",
			RanReclaim:      false,
			SkippedLockBusy: true,
			HoldEntered:     !prev.HoldActive && before.HoldActive,
			HoldCleared:     prev.HoldActive && !before.HoldActive,
			Mounts:          mountsBefore,
			Decision:        before,
			State:           nextState,
		}, nil
	}
	if lockErr != nil {
		return ReclaimResult{}, lockErr
	}

	cats, totalReclaimed, runErrs := m.executeReclaimOrder(ctx, before, false, emergency, emergency, now)
	unlock()

	mountsAfter, err := ProbePaths(m.probeTargets(), m.statfs())
	if err != nil {
		return ReclaimResult{}, err
	}
	after := Evaluate(mountsAfter, m.cfg.Disk, prev.HoldActive)
	nextState := m.buildNextState(prev, mountsAfter, after, now, true, totalReclaimed, tier)
	if err := SaveState(m.cfg.StateDir, nextState); err != nil {
		return ReclaimResult{}, err
	}

	outcome := "ok"
	if len(runErrs) > 0 {
		outcome = "partial"
		if totalReclaimed == 0 && len(runErrs) >= len(cats) && len(cats) > 0 {
			outcome = "error"
		}
	}
	errStrings := make([]string, 0, len(runErrs))
	for _, e := range runErrs {
		errStrings = append(errStrings, e.Error())
	}

	return ReclaimResult{
		Tier:                tier,
		Outcome:             outcome,
		RanReclaim:          true,
		HoldEntered:         !prev.HoldActive && after.HoldActive,
		HoldCleared:         prev.HoldActive && !after.HoldActive,
		TotalReclaimedBytes: totalReclaimed,
		Mounts:              mountsAfter,
		Decision:            after,
		State:               nextState,
		Categories:          cats,
		Errors:              errStrings,
	}, errors.Join(runErrs...)
}

// executeReclaimOrder runs the documented reclaim sequence:
// worktree sweep -> idle artifact strip -> ambient caches -> archive -> handoff archive -> bench -> /tmp -> git maintenance.
func (m *Manager) executeReclaimOrder(
	ctx context.Context,
	before PolicyDecision,
	dryRun bool,
	emergency bool,
	blockingSubLocks bool,
	now time.Time,
) ([]CategoryReport, int64, []error) {
	var cats []CategoryReport
	var totalReclaimed int64
	var errs []error

	addReport := func(rep CategoryReport, err error) {
		if err != nil {
			if rep.Error == "" {
				rep.Error = err.Error()
			}
			errs = append(errs, err)
		}
		totalReclaimed += rep.ReclaimedBytes
		cats = append(cats, rep)
	}

	// 1. Optional worktree sweep hook (T5/T8/T9).
	if ctx.Err() != nil {
		return cats, totalReclaimed, append(errs, ctx.Err())
	}
	if m.cfg.SweepWorktrees != nil {
		rep, err := m.cfg.SweepWorktrees(ctx, dryRun)
		if rep.Category == "" {
			rep.Category = CategoryWorktree
		}
		addReport(rep, err)
	}

	// 2. Optional idle artifact strip hook (T5/T8/T9).
	if ctx.Err() != nil {
		return cats, totalReclaimed, append(errs, ctx.Err())
	}
	if m.cfg.StripArtifacts != nil {
		rep, err := m.cfg.StripArtifacts(ctx, dryRun)
		if rep.Category == "" {
			rep.Category = CategoryArtifacts
		}
		addReport(rep, err)
	}

	// 3. Ambient toolchain caches (proactive 75% trim, or hard-floor emergency clean).
	if ctx.Err() != nil {
		return cats, totalReclaimed, append(errs, ctx.Err())
	}
	cacheReps, cacheErr := TrimCaches(ctx, CacheOptions{
		Paths:     m.cachePaths(),
		Disk:      m.cfg.Disk,
		Emergency: emergency,
		DryRun:    dryRun,
		Now:       now,
		Runner:    m.runner(),
	})
	for _, rep := range cacheReps {
		totalReclaimed += rep.ReclaimedBytes
		cats = append(cats, rep)
	}
	if cacheErr != nil {
		errs = append(errs, cacheErr)
	}

	// 4. Archive retention pruning.
	if ctx.Err() != nil {
		return cats, totalReclaimed, append(errs, ctx.Err())
	}
	archRep, archErr := PruneArchive(ctx, ArchiveOptions{
		ArchiveDir: m.archiveDir(),
		MaxDays:    m.cfg.Disk.ArchiveMaxDays,
		MaxBytes:   gibToInt64(m.cfg.Disk.ArchiveMaxGiB),
		DryRun:     dryRun,
		Now:        now,
	})
	addReport(archRep, archErr)

	// 4b. Archived session handoff TTL pruning.
	handoffRep, handoffErr := PruneHandoffArchive(ctx, HandoffArchiveOptions{
		HandoffsDir: m.handoffsDir(),
		MaxDays:     m.cfg.Disk.HandoffArchiveMaxDays,
		DryRun:      dryRun,
		Now:         now,
	})
	addReport(handoffRep, handoffErr)

	// 5. Bench SQLite pruning with AllowVacuum free-space guard.
	if ctx.Err() != nil {
		return cats, totalReclaimed, append(errs, ctx.Err())
	}
	benchRep, benchErr := m.pruneBench(ctx, before, dryRun, now)
	addReport(benchRep, benchErr)

	// 6. Unified /tmp dead-tree cleanup (host lock is already held by Manager).
	if ctx.Err() != nil {
		return cats, totalReclaimed, append(errs, ctx.Err())
	}
	cutoff := now.Add(-time.Duration(m.cfg.Disk.TmpMinAgeMinutes) * time.Minute)
	tmpRep, tmpErr := (TmpFS{
		Root:      m.tmpDir(),
		StatFS:    m.statfs(),
		Emergency: emergency,
		Now:       func() time.Time { return now },
	}).PruneDetailed(ctx, cutoff, dryRun, false)
	addReport(tmpRep, tmpErr)

	// 7. Serialized Git maintenance.
	if ctx.Err() != nil {
		return cats, totalReclaimed, append(errs, ctx.Err())
	}
	if m.cfg.Disk.GitMaintenanceEnabled && m.cfg.RepoRoot != "" {
		gitRep, gitErr := RunGitMaintenance(ctx, GitMaintOptions{
			RepoRoot:      m.cfg.RepoRoot,
			IntervalHours: m.cfg.Disk.GitMaintenanceIntervalHours,
			Force:         emergency,
			DryRun:        dryRun,
			BlockingLock:  blockingSubLocks,
			Now:           now,
			Runner:        m.runner(),
		})
		addReport(gitRep, gitErr)
	}

	return cats, totalReclaimed, errs
}

func (m *Manager) inspectBench() CategoryReport {
	bdir := m.benchDir()
	path := bench.StorePath(bdir)
	rep := CategoryReport{Category: CategoryBench, Path: path}
	if bdir == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep
	}
	sz := benchStoreDiskBytes(bdir)
	rep.BytesBefore = sz
	rep.BytesAfter = sz
	return rep
}

func (m *Manager) pruneBench(ctx context.Context, before PolicyDecision, dryRun bool, now time.Time) (CategoryReport, error) {
	bdir := m.benchDir()
	path := bench.StorePath(bdir)
	rep := CategoryReport{Category: CategoryBench, Path: path}
	if bdir == "" {
		rep.Skipped = true
		rep.SkipReason = "path unset"
		return rep, nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		rep.Skipped = true
		rep.SkipReason = "not present"
		return rep, nil
	} else if err != nil {
		rep.Error = err.Error()
		return rep, err
	}

	beforeBytes := benchStoreDiskBytes(bdir)
	rep.BytesBefore = beforeBytes
	rep.BytesAfter = beforeBytes

	var st *bench.Store
	var err error
	if dryRun {
		st, err = bench.OpenReadOnly(bdir)
	} else {
		st, err = bench.Open(bdir)
	}
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: open bench store: %w", err)
	}
	defer func() { _ = st.Close() }()

	allowVacuum := false
	if !dryRun {
		if me, ok := findMountEval(before.Mounts, MountState); ok {
			allowVacuum = canVacuum(me.Mount.AvailBytes, me.HardByteFloor, beforeBytes)
		}
	}

	res, err := st.Prune(ctx, bench.PruneOptions{
		MaxRuns:     m.cfg.Disk.BenchMaxRuns,
		MaxDays:     m.cfg.Disk.BenchMaxDays,
		MaxBytes:    gibToInt64(m.cfg.Disk.BenchMaxGiB),
		DryRun:      dryRun,
		AllowVacuum: allowVacuum,
		Now:         now,
	})
	if err != nil {
		rep.Error = err.Error()
		return rep, fmt.Errorf("disk: prune bench store: %w", err)
	}
	if res.SkippedBusy {
		rep.Skipped = true
		rep.SkipReason = "sqlite busy"
		return rep, nil
	}

	rep.ItemsRemoved = res.DeletedRuns
	if dryRun {
		estReclaimed := max(int64(0), res.BytesBefore-res.BytesAfter)
		rep.ReclaimedBytes = min(estReclaimed, beforeBytes)
		rep.BytesAfter = max(int64(0), beforeBytes-rep.ReclaimedBytes)
		return rep, nil
	}

	afterBytes := benchStoreDiskBytes(bdir)
	rep.BytesAfter = afterBytes
	rep.ReclaimedBytes = max(int64(0), beforeBytes-afterBytes)
	return rep, nil
}

func benchStoreDiskBytes(benchDir string) int64 {
	base := bench.StorePath(benchDir)
	var total int64
	for _, p := range []string{base, base + "-wal", base + "-shm"} {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
	}
	return total
}

func findMountEval(evals []MountEval, role string) (MountEval, bool) {
	for _, ev := range evals {
		if ev.Mount.Role == role || slices.Contains(ev.Mount.Roles, role) {
			return ev, true
		}
	}
	if len(evals) > 0 {
		return evals[0], true
	}
	return MountEval{}, false
}

func canVacuum(availBytes, hardByteFloor uint64, dbSize int64) bool {
	if dbSize <= 0 {
		return availBytes >= hardByteFloor
	}
	uSize := uint64(dbSize)
	if uSize > math.MaxUint64/2 {
		return false
	}
	need := addUint64Sat(2*uSize, hardByteFloor)
	return availBytes >= need
}

func (m *Manager) buildNextState(
	prev State,
	mounts []MountInfo,
	dec PolicyDecision,
	now time.Time,
	ranReclaim bool,
	reclaimedBytes int64,
	reclaimTier string,
) State {
	next := State{
		HoldActive:       dec.HoldActive,
		HoldReason:       "",
		Tier:             dec.Tier,
		SoftPressure:     dec.SoftPressure,
		HardPressure:     dec.HardPressure,
		LastCheckedAt:    now,
		LastReclaimAt:    prev.LastReclaimAt,
		LastReclaimBytes: prev.LastReclaimBytes,
		LastReclaimTier:  prev.LastReclaimTier,
		Mounts:           mounts,
	}
	if dec.HoldActive {
		next.HoldReason = dec.Reason
		if prev.HoldActive && prev.HoldEnteredAt != nil {
			t := *prev.HoldEnteredAt
			next.HoldEnteredAt = &t
		} else {
			t := now
			next.HoldEnteredAt = &t
		}
	}
	if ranReclaim {
		next.LastReclaimAt = now
		next.LastReclaimBytes = reclaimedBytes
		next.LastReclaimTier = reclaimTier
	}
	return next
}

func (m *Manager) probeTargets() []ProbeTarget {
	repoPath := m.cfg.WorktreeParent
	if repoPath == "" && m.cfg.RepoRoot != "" {
		repoPath = filepath.Dir(m.cfg.RepoRoot)
	}
	cachePath := m.cachePaths().GoCache
	if cachePath == "" && m.homeDir() != "" {
		cachePath = filepath.Join(m.homeDir(), ".cache")
	}
	return []ProbeTarget{
		{Role: MountRepo, Path: repoPath},
		{Role: MountState, Path: m.cfg.StateDir},
		{Role: MountCache, Path: cachePath},
		{Role: MountTmp, Path: m.tmpDir()},
	}
}

func (m *Manager) cachePaths() CachePaths {
	return ResolveCachePaths(m.homeDir(), m.cfg.Env)
}

func (m *Manager) archiveDir() string {
	if m.cfg.ArchiveDir != "" {
		return m.cfg.ArchiveDir
	}
	if m.cfg.StateDir != "" {
		return filepath.Join(m.cfg.StateDir, "archive")
	}
	return ""
}

func (m *Manager) handoffsDir() string {
	if m.cfg.HandoffsDir != "" {
		return m.cfg.HandoffsDir
	}
	if h := m.homeDir(); h != "" {
		return filepath.Join(h, ".lotan", "handoffs")
	}
	return ""
}

func (m *Manager) benchDir() string {
	if m.cfg.BenchDir != "" {
		return m.cfg.BenchDir
	}
	return m.cfg.StateDir
}

func (m *Manager) tmpDir() string {
	raw := strings.TrimSpace(m.cfg.Disk.TmpDir)
	if raw == "" {
		return os.TempDir()
	}
	if strings.HasPrefix(raw, "~/") {
		if h := m.homeDir(); h != "" {
			return filepath.Join(h, raw[2:])
		}
	}
	return filepath.Clean(raw)
}

func (m *Manager) homeDir() string {
	if m.cfg.HomeDir != "" {
		return m.cfg.HomeDir
	}
	h, _ := os.UserHomeDir()
	return h
}

func (m *Manager) statfs() StatFSFunc {
	if m.cfg.StatFS != nil {
		return m.cfg.StatFS
	}
	return StatFS
}

func (m *Manager) now() time.Time {
	if m.cfg.Clock != nil {
		return m.cfg.Clock()
	}
	return time.Now()
}

func (m *Manager) runner() CmdRunner {
	if m.cfg.Runner != nil {
		return m.cfg.Runner
	}
	return DefaultCmdRunner()
}
