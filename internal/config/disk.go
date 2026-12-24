// Local-only [disk] table: automatic disk hygiene cadence, two-tier free-space
// and inode floors, recovery hysteresis, ambient cache caps, archive/bench
// retention, Git maintenance, and /tmp cleanup.
//
// All disk.* keys are strictly local-only (omitted from committableKeys in
// enterprise.go) because disk thresholds, cache budgets, and /tmp paths are
// per-workstation decisions.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// Disk is [disk] (local-only): workstation disk hygiene and pressure hold
// policy.
type Disk struct {
	// Gates automatic loop hygiene and disk pressure hold.
	Enabled bool `toml:"enabled"`
	// Minutes between scheduled hygiene passes (>= 1 when enabled).
	HygieneIntervalMinutes int `toml:"hygiene_interval_minutes"`
	// Soft free-space byte floor in GiB (0 disables byte floor).
	SoftMinFreeGiB float64 `toml:"soft_min_free_gib"`
	// Soft free-space percentage floor, 0..100 (0 disables percent floor).
	SoftMinFreePercent float64 `toml:"soft_min_free_percent"`
	// Soft free-inode percentage floor, 0..100 (0 disables inode floor).
	SoftMinFreeInodePercent float64 `toml:"soft_min_free_inode_percent"`
	// Hard free-space byte floor in GiB (<= soft_min_free_gib when both > 0).
	HardMinFreeGiB float64 `toml:"hard_min_free_gib"`
	// Hard free-space percentage floor, 0..100 (<= soft_min_free_percent when both > 0).
	HardMinFreePercent float64 `toml:"hard_min_free_percent"`
	// Hard free-inode percentage floor, 0..100 (<= soft_min_free_inode_percent when both > 0).
	HardMinFreeInodePercent float64 `toml:"hard_min_free_inode_percent"`
	// Recovery hysteresis above the hard byte floor in GiB before clearing hold.
	RecoveryHysteresisGiB float64 `toml:"recovery_hysteresis_gib"`
	// Recovery hysteresis above the hard inode floor in percent (0..50).
	RecoveryHysteresisInodePercent float64 `toml:"recovery_hysteresis_inode_percent"`
	// Max age in whole days for ambient cache entries (0 disables age eviction).
	CacheMaxAgeDays int `toml:"cache_max_age_days"`
	// Max size in GiB for GOCACHE (0 disables cap).
	GoCacheMaxGiB float64 `toml:"gocache_max_gib"`
	// Max size in GiB for golangci-lint cache (0 disables cap).
	GolangCILintCacheMaxGiB float64 `toml:"golangci_lint_cache_max_gib"`
	// Max size in GiB for uv cache (0 disables cap).
	UVCacheMaxGiB float64 `toml:"uv_cache_max_gib"`
	// Max size in GiB for npm cache (0 disables cap).
	NPMCacheMaxGiB float64 `toml:"npm_cache_max_gib"`
	// Max age in whole days for archived runs (0 disables age pruning).
	ArchiveMaxDays int `toml:"archive_max_days"`
	// Max total size in GiB for archived runs (0 disables size cap).
	ArchiveMaxGiB float64 `toml:"archive_max_gib"`
	// Max age in whole days for archived session handoffs under
	// ~/.lotan/handoffs/<project>/archive/ (0 disables age pruning).
	HandoffArchiveMaxDays int `toml:"handoff_archive_max_days"`
	// Max completed runs retained in bench.sqlite (0 disables count cap).
	BenchMaxRuns int `toml:"bench_max_runs"`
	// Max age in whole days for completed bench runs (0 disables age cap).
	BenchMaxDays int `toml:"bench_max_days"`
	// Max size in GiB for bench.sqlite (0 disables size cap).
	BenchMaxGiB float64 `toml:"bench_max_gib"`
	// Enables serialized `git maintenance run --auto`.
	GitMaintenanceEnabled bool `toml:"git_maintenance_enabled"`
	// Hours between git maintenance passes (>= 1 when git_maintenance_enabled).
	GitMaintenanceIntervalHours int `toml:"git_maintenance_interval_hours"`
	// Directory cleaned by /tmp hygiene; empty uses os.TempDir().
	TmpDir string `toml:"tmp_dir"`
	// Minimum age in minutes before a matching /tmp entry is eligible for removal (0..10080).
	TmpMinAgeMinutes int `toml:"tmp_min_age_minutes"`
}

// DefaultDisk returns the built-in [disk] defaults.
func DefaultDisk() Disk {
	return Disk{
		Enabled:                        true,
		HygieneIntervalMinutes:         15,
		SoftMinFreeGiB:                 30.0,
		SoftMinFreePercent:             15.0,
		SoftMinFreeInodePercent:        10.0,
		HardMinFreeGiB:                 15.0,
		HardMinFreePercent:             5.0,
		HardMinFreeInodePercent:        5.0,
		RecoveryHysteresisGiB:          2.0,
		RecoveryHysteresisInodePercent: 1.0,
		CacheMaxAgeDays:                14,
		GoCacheMaxGiB:                  10.0,
		GolangCILintCacheMaxGiB:        2.0,
		UVCacheMaxGiB:                  5.0,
		NPMCacheMaxGiB:                 2.0,
		ArchiveMaxDays:                 30,
		ArchiveMaxGiB:                  2.0,
		HandoffArchiveMaxDays:          30,
		BenchMaxRuns:                   50,
		BenchMaxDays:                   30,
		BenchMaxGiB:                    1.0,
		GitMaintenanceEnabled:          true,
		GitMaintenanceIntervalHours:    24,
		TmpDir:                         "",
		TmpMinAgeMinutes:               120,
	}
}

// MaxDiskRetentionDays bounds the archive, handoff-archive and bench retention
// keys (100 years). A larger TTL would overflow the time.AddDate cutoff into the
// future and delete fresh files, so it is refused at load and clamped at prune.
const MaxDiskRetentionDays = 36500

func validateDisk(d Disk) error {
	if d.HygieneIntervalMinutes < 0 || (d.Enabled && d.HygieneIntervalMinutes < 1) {
		return errs.Configf(
			"disk.hygiene_interval_minutes must be at least 1 when disk.enabled is true (and non-negative), not %d",
			d.HygieneIntervalMinutes,
		)
	}
	for _, f := range []struct {
		name  string
		value float64
	}{
		{"soft_min_free_gib", d.SoftMinFreeGiB},
		{"hard_min_free_gib", d.HardMinFreeGiB},
		{"recovery_hysteresis_gib", d.RecoveryHysteresisGiB},
		{"gocache_max_gib", d.GoCacheMaxGiB},
		{"golangci_lint_cache_max_gib", d.GolangCILintCacheMaxGiB},
		{"uv_cache_max_gib", d.UVCacheMaxGiB},
		{"npm_cache_max_gib", d.NPMCacheMaxGiB},
		{"archive_max_gib", d.ArchiveMaxGiB},
		{"bench_max_gib", d.BenchMaxGiB},
	} {
		if !isFinite(f.value) || f.value < 0 {
			return errs.Configf("disk.%s must be a finite, non-negative number, not %v", f.name, f.value)
		}
	}
	for _, p := range []struct {
		name  string
		value float64
	}{
		{"soft_min_free_percent", d.SoftMinFreePercent},
		{"soft_min_free_inode_percent", d.SoftMinFreeInodePercent},
		{"hard_min_free_percent", d.HardMinFreePercent},
		{"hard_min_free_inode_percent", d.HardMinFreeInodePercent},
	} {
		if !isFinite(p.value) || p.value < 0 || p.value > 100 {
			return errs.Configf("disk.%s must be a finite number between 0 and 100, not %v", p.name, p.value)
		}
	}
	if !isFinite(d.RecoveryHysteresisInodePercent) || d.RecoveryHysteresisInodePercent < 0 || d.RecoveryHysteresisInodePercent > 50 {
		return errs.Configf(
			"disk.recovery_hysteresis_inode_percent must be a finite number between 0 and 50, not %v",
			d.RecoveryHysteresisInodePercent,
		)
	}
	if d.SoftMinFreeGiB > 0 && d.HardMinFreeGiB > 0 && d.HardMinFreeGiB > d.SoftMinFreeGiB {
		return errs.Configf(
			"disk.hard_min_free_gib (%v) must not exceed disk.soft_min_free_gib (%v)",
			d.HardMinFreeGiB, d.SoftMinFreeGiB,
		)
	}
	if d.SoftMinFreePercent > 0 && d.HardMinFreePercent > 0 && d.HardMinFreePercent > d.SoftMinFreePercent {
		return errs.Configf(
			"disk.hard_min_free_percent (%v) must not exceed disk.soft_min_free_percent (%v)",
			d.HardMinFreePercent, d.SoftMinFreePercent,
		)
	}
	if d.SoftMinFreeInodePercent > 0 && d.HardMinFreeInodePercent > 0 && d.HardMinFreeInodePercent > d.SoftMinFreeInodePercent {
		return errs.Configf(
			"disk.hard_min_free_inode_percent (%v) must not exceed disk.soft_min_free_inode_percent (%v)",
			d.HardMinFreeInodePercent, d.SoftMinFreeInodePercent,
		)
	}
	for _, n := range []struct {
		name  string
		value int
	}{
		{"cache_max_age_days", d.CacheMaxAgeDays},
		{"archive_max_days", d.ArchiveMaxDays},
		{"handoff_archive_max_days", d.HandoffArchiveMaxDays},
		{"bench_max_runs", d.BenchMaxRuns},
		{"bench_max_days", d.BenchMaxDays},
	} {
		if n.value < 0 {
			return errs.Configf("disk.%s must not be negative, not %d", n.name, n.value)
		}
	}
	for _, n := range []struct {
		name  string
		value int
	}{
		{"archive_max_days", d.ArchiveMaxDays},
		{"handoff_archive_max_days", d.HandoffArchiveMaxDays},
		{"bench_max_days", d.BenchMaxDays},
	} {
		if n.value > MaxDiskRetentionDays {
			return errs.Configf("disk.%s must be at most %d days, not %d", n.name, MaxDiskRetentionDays, n.value)
		}
	}
	if d.GitMaintenanceIntervalHours < 0 || (d.GitMaintenanceEnabled && d.GitMaintenanceIntervalHours < 1) {
		return errs.Configf(
			"disk.git_maintenance_interval_hours must be at least 1 when disk.git_maintenance_enabled is true (and non-negative), not %d",
			d.GitMaintenanceIntervalHours,
		)
	}
	if d.TmpDir != "" {
		if strings.TrimSpace(d.TmpDir) == "" || hasControl(d.TmpDir) {
			return errs.Configf("disk.tmp_dir must be empty or a path without control characters")
		}
		if !filepath.IsAbs(d.TmpDir) && !strings.HasPrefix(d.TmpDir, "~/") {
			return errs.Configf("disk.tmp_dir must be empty, an absolute path, or start with \"~/\"")
		}
	}
	if d.TmpMinAgeMinutes < 0 || d.TmpMinAgeMinutes > 10080 {
		return errs.Configf("disk.tmp_min_age_minutes must be between 0 and 10080, not %d", d.TmpMinAgeMinutes)
	}
	return nil
}
