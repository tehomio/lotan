// The `disk` subcommand: a thin CLI over internal/disk, plus the one place
// the production *disk.Manager is built (the scheduler's DiskHygiene seam
// and `lotan status` share it).
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/disk"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worktrees"
	"github.com/tehomio/lotan/internal/worktreesweep"
)

const diskSubcommand = "disk"

// diskEngine is the part of *disk.Manager this command uses; it is declared
// here so a test stands in for the package.
type diskEngine interface {
	Inspect(ctx context.Context) (disk.InspectReport, error)
	GC(ctx context.Context, opts disk.GCOptions) (disk.GCReport, error)
}

// newDiskEngine builds the engine the command runs; a seam for tests.
var newDiskEngine = func(cfg config.Config) diskEngine {
	return newDiskManager(cfg, store.New(cfg, lifecycleClock), beads.NewCLIWithDir(nil, trackerDirFor(cfg)), true)
}

// diskManagerConfig is the engine configuration every caller shares: the
// probe targets, the retention directories and the [disk] policy of cfg,
// with no worktree hook. HomeDir stays empty, so the engine resolves the
// user's home (and the host lock under it) itself.
func diskManagerConfig(cfg config.Config) disk.ManagerConfig {
	parent, err := worktrees.SiblingRoot(&cfg)
	if err != nil {
		parent = filepath.Dir(cfg.RepoRoot)
	}
	return disk.ManagerConfig{
		Disk:           cfg.Disk,
		RepoRoot:       cfg.RepoRoot,
		WorktreeParent: parent,
		StateDir:       cfg.StateDir,
		ArchiveDir:     cfg.ArchiveDir(),
		BenchDir:       cfg.StateDir,
	}
}

// newDiskManager is the production *disk.Manager for one repository, with the
// idle artifact strip wired in. sweep also wires the worktree sweep: the
// scheduler passes false because its own tick already runs that sweep (phase
// 10.5) before the hygiene pass, while the manual `lotan disk gc` wants the
// whole documented reclaim order.
func newDiskManager(cfg config.Config, st *store.Store, bc beads.Client, sweep bool) *disk.Manager {
	mc := diskManagerConfig(cfg)
	if sweep {
		sweeper := newWorktreeSweeper(worktreesweep.Deps{Config: &cfg, Store: st, Beads: bc})
		mc.SweepWorktrees = diskSweepHook(&cfg, sweeper)
	}
	mc.StripArtifacts = diskStripHook(&cfg, st)
	return disk.NewManager(mc)
}

// diskSweepHook runs the worktree sweep as the engine's first reclaim step.
// It plans first so the bytes about to go are measured before they are gone,
// and acts (with Apply) only outside a dry run. A sweep turned off with
// [worktree] sweep_enabled is skipped, as the loop would skip it.
func diskSweepHook(cfg *config.Config, sweeper worktreeSweeper) disk.WorktreeReclaimFunc {
	return func(ctx context.Context, dryRun bool) (disk.CategoryReport, error) {
		rep := disk.CategoryReport{Category: disk.CategoryWorktree}
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if !cfg.Worktree.SweepEnabled {
			rep.Skipped, rep.SkipReason = true, "[worktree] sweep_enabled is off"
			return rep, nil
		}
		plan, err := sweeper.Plan()
		if err != nil {
			return rep, fmt.Errorf("worktree sweep plan: %w", err)
		}
		sizes := map[string]int64{}
		for _, e := range plan.Entries {
			if e.Verdict != worktreesweep.VerdictReap || e.Kind == worktreesweep.KindHiddenRef {
				continue
			}
			sizes[e.Path] = dirBytes(e.Path)
			rep.BytesBefore += sizes[e.Path]
		}
		removed := plan
		if !dryRun {
			if removed, err = sweeper.Apply(); err != nil {
				return rep, fmt.Errorf("worktree sweep: %w", err)
			}
		}
		var failed []string
		for _, e := range removed.Entries {
			switch {
			case e.Outcome == worktreesweep.OutcomeFailed:
				failed = append(failed, e.Path+": "+e.Err)
			case dryRun && e.Verdict == worktreesweep.VerdictReap && e.Kind != worktreesweep.KindHiddenRef,
				e.Outcome == worktreesweep.OutcomeRemoved && e.Kind != worktreesweep.KindHiddenRef:
				rep.ItemsRemoved++
				rep.ReclaimedBytes += sizes[e.Path]
			}
		}
		rep.BytesAfter = max(0, rep.BytesBefore-rep.ReclaimedBytes)
		if len(failed) > 0 {
			return rep, fmt.Errorf("worktree sweep failed to remove: %s", strings.Join(failed, "; "))
		}
		return rep, nil
	}
}

// diskStripHook strips gitignored build artifacts from the linked worktrees
// no live run is working in. The cwd probe failing closed skips the step
// rather than failing the pass; a directory the strip could not judge or
// remove is a failure.
func diskStripHook(cfg *config.Config, st *store.Store) disk.WorktreeReclaimFunc {
	return func(ctx context.Context, dryRun bool) (disk.CategoryReport, error) {
		rep := disk.CategoryReport{Category: disk.CategoryArtifacts}
		if err := ctx.Err(); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if !cfg.Worktree.StripArtifactsEnabled || len(cfg.Worktree.ArtifactDirs) == 0 {
			rep.Skipped, rep.SkipReason = true, "[worktree] strip_artifacts_enabled is off"
			return rep, nil
		}
		trees, err := worktreesweep.EligibleArtifactWorktrees(cfg, st, nil, "")
		if err != nil {
			rep.Skipped, rep.SkipReason = true, err.Error()
			return rep, nil
		}
		var failed []string
		for _, tree := range trees {
			if err := ctx.Err(); err != nil {
				rep.BytesBefore = rep.ReclaimedBytes
				rep.Error = err.Error()
				return rep, err
			}
			res := worktreesweep.StripWorktreeArtifacts(worktreesweep.ArtifactStripOptions{
				Tree: tree.Path, RepoRoot: cfg.RepoRoot, ArtifactDirs: cfg.Worktree.ArtifactDirs, DryRun: dryRun,
			})
			rep.ItemsRemoved += len(res.Stripped)
			rep.ReclaimedBytes += res.Bytes
			failed = append(failed, res.Errors...)
			if res.Err != nil {
				failed = append(failed, res.Err.Error())
			}
		}
		rep.BytesBefore = rep.ReclaimedBytes
		if len(failed) > 0 {
			return rep, fmt.Errorf("artifact strip: %s", strings.Join(failed, "; "))
		}
		return rep, nil
	}
}

// dirBytes is the total size of the regular files under dir, symlinks not
// followed; an unreadable part counts as nothing.
func dirBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func diskUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] disk [--json] | disk gc [--apply] [--json]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "disk       report monitored filesystems, the hold state and per-category bytes; changes nothing."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "disk gc    plan reclaim without changing anything; with --apply, reclaim now under the host-wide ~/.lotan/disk-gc.lock (exits 2 if any reclaim action fails)."); err != nil {
		return
	}
}

// runDiskSubcommand dispatches `disk` and `disk gc`.
func runDiskSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 && argv[0] == "gc" {
		return runDiskGC(argv[1:], opts, stdout, stderr)
	}
	asJSON := opts.json
	flags := newSubcommandFlags(diskSubcommand)
	flags.BoolVar(&asJSON, "json", opts.json, "machine-readable output")
	if code, ok := parseNoPositional(flags, argv, diskUsage, stdout, stderr); !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return diskError(stderr, "%s: %v\n", config.Program, err)
	}
	report, err := newDiskEngine(cfg).Inspect(context.Background())
	if err != nil {
		return diskError(stderr, "%s: %s: %v\n", config.Program, diskSubcommand, err)
	}
	emitTo(stdout, stderr, report, renderDisk(report), asJSON)
	return exitOK
}

// runDiskGC plans reclaim, or with --apply performs it. A failed reclaim
// action still prints the report (what was freed, what failed) and exits
// exitError (2), like `worktrees --apply`.
func runDiskGC(argv []string, opts options, stdout, stderr io.Writer) int {
	var apply bool
	asJSON := opts.json
	flags := newSubcommandFlags(diskSubcommand + " gc")
	flags.BoolVar(&apply, "apply", false, "reclaim now instead of only planning")
	flags.BoolVar(&asJSON, "json", opts.json, "machine-readable output")
	if code, ok := parseNoPositional(flags, argv, diskUsage, stdout, stderr); !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return diskError(stderr, "%s: %v\n", config.Program, err)
	}
	report, err := newDiskEngine(cfg).GC(context.Background(), disk.GCOptions{Apply: apply})
	if report.Schema == "" {
		if err == nil {
			err = errors.New("the disk engine returned no report")
		}
		return diskError(stderr, "%s: %s gc: %v\n", config.Program, diskSubcommand, err)
	}
	emitTo(stdout, stderr, report, renderDiskGC(report), asJSON)
	if err != nil || len(report.Errors) > 0 {
		if !asJSON {
			return diskError(stderr, "%s: %s gc: %d reclaim action(s) failed\n", config.Program, diskSubcommand, max(1, len(report.Errors)))
		}
		return exitError
	}
	return exitOK
}

// diskError writes one diagnostic line to stderr and returns exitError, or
// exitUsage when stderr itself cannot be written.
func diskError(stderr io.Writer, format string, args ...any) int {
	if _, err := fmt.Fprintf(stderr, format, args...); err != nil {
		return exitUsage
	}
	return exitError
}

// renderDisk is the human rendering of `lotan disk`, scrubbed once because
// paths and the hold reason are untrusted text.
func renderDisk(r disk.InspectReport) string {
	lines := diskMountLines(r.Decision.Mounts)
	lines = append(lines, diskHoldLine(r.State.HoldActive, r.State.HoldReason, r.Decision))
	lines = append(lines, "categories:")
	lines = append(lines, diskCategoryLines(r.Categories, false)...)
	return term.ScrubTerminalText(strings.Join(lines, "\n"))
}

// renderDiskGC is the human rendering of `lotan disk gc`.
func renderDiskGC(r disk.GCReport) string {
	verb := "planned (no --apply, nothing changed)"
	if r.Applied {
		verb = "applied"
	}
	lines := []string{fmt.Sprintf("disk gc %s: tier %s%s", verb, r.Tier, map[bool]string{true: ", emergency", false: ""}[r.Emergency])}
	lines = append(lines, diskMountLines(r.After.Mounts)...)
	lines = append(lines, diskHoldLine(r.HoldActive, r.HoldReason, r.After))
	lines = append(lines, "categories:")
	lines = append(lines, diskCategoryLines(r.Categories, true)...)
	total := "reclaimed"
	if !r.Applied {
		total = "reclaimable"
	}
	lines = append(lines, fmt.Sprintf("total %s: %s", total, diskBytes(r.TotalReclaimedBytes)))
	for _, e := range r.Errors {
		lines = append(lines, "error: "+e)
	}
	return term.ScrubTerminalText(strings.Join(lines, "\n"))
}

func diskMountLines(evals []disk.MountEval) []string {
	lines := []string{"filesystems:"}
	for _, ev := range evals {
		m, state := ev.Mount, "ok"
		switch {
		case ev.HardTriggered:
			state = "HARD FLOOR"
		case ev.SoftTriggered:
			state = "soft warning"
		}
		lines = append(lines, fmt.Sprintf("  %-22s %s free of %s (%.1f%%)%s  %s  [%s]",
			diskMountLabel(m), diskBytes(int64(m.AvailBytes)), diskBytes(int64(m.TotalBytes)), m.FreePercent(), //nolint:gosec // capacities fit int64
			diskInodeText(m), m.Path, state))
	}
	return lines
}

func diskMountLabel(m disk.MountInfo) string {
	if len(m.Roles) > 0 {
		return strings.Join(m.Roles, "+")
	}
	return m.Role
}

func diskInodeText(m disk.MountInfo) string {
	if !m.InodesMeasured {
		return ", inodes n/a"
	}
	return fmt.Sprintf(", %.1f%% inodes free", m.FreeInodePercent())
}

func diskHoldLine(active bool, reason string, dec disk.PolicyDecision) string {
	if !active {
		return "hold: none"
	}
	if reason == "" {
		reason = dec.Reason
	}
	return "hold: ACTIVE — new spawns are held until free space recovers past the hard floor plus hysteresis: " + reason
}

func diskCategoryLines(cats []disk.CategoryReport, withReclaim bool) []string {
	lines := make([]string, 0, len(cats))
	for _, c := range cats {
		line := fmt.Sprintf("  %-14s %10s", c.Category, diskBytes(c.BytesBefore))
		if withReclaim {
			line += fmt.Sprintf("  -> %10s  reclaimed %s, %d item(s)", diskBytes(c.BytesAfter), diskBytes(c.ReclaimedBytes), c.ItemsRemoved)
		}
		if c.Path != "" {
			line += "  " + c.Path
		}
		switch {
		case c.Error != "":
			line += "  ERROR: " + c.Error
		case c.Skipped:
			line += "  (skipped: " + c.SkipReason + ")"
		}
		lines = append(lines, line)
	}
	return lines
}

// diskBytes renders n in the largest binary unit that keeps it >= 1.
func diskBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
