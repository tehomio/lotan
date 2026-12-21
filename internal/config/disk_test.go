package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

func TestDiskDefaults(t *testing.T) {
	cfg := mustLoad(t, "")
	want := DefaultDisk()
	if cfg.Disk != want {
		t.Fatalf("cfg.Disk = %+v, want %+v", cfg.Disk, want)
	}
	if !cfg.Disk.Enabled ||
		cfg.Disk.HygieneIntervalMinutes != 15 ||
		cfg.Disk.SoftMinFreeGiB != 30.0 ||
		cfg.Disk.SoftMinFreePercent != 15.0 ||
		cfg.Disk.SoftMinFreeInodePercent != 10.0 ||
		cfg.Disk.HardMinFreeGiB != 15.0 ||
		cfg.Disk.HardMinFreePercent != 5.0 ||
		cfg.Disk.HardMinFreeInodePercent != 5.0 ||
		cfg.Disk.RecoveryHysteresisGiB != 2.0 ||
		cfg.Disk.RecoveryHysteresisInodePercent != 1.0 ||
		cfg.Disk.CacheMaxAgeDays != 14 ||
		cfg.Disk.GoCacheMaxGiB != 10.0 ||
		cfg.Disk.GolangCILintCacheMaxGiB != 2.0 ||
		cfg.Disk.UVCacheMaxGiB != 5.0 ||
		cfg.Disk.NPMCacheMaxGiB != 2.0 ||
		cfg.Disk.ArchiveMaxDays != 30 ||
		cfg.Disk.ArchiveMaxGiB != 2.0 ||
		cfg.Disk.BenchMaxRuns != 50 ||
		cfg.Disk.BenchMaxDays != 30 ||
		cfg.Disk.BenchMaxGiB != 1.0 ||
		!cfg.Disk.GitMaintenanceEnabled ||
		cfg.Disk.GitMaintenanceIntervalHours != 24 ||
		cfg.Disk.TmpDir != "" ||
		cfg.Disk.TmpMinAgeMinutes != 120 {
		t.Fatalf("unexpected default [disk] values: %+v", cfg.Disk)
	}
}

func TestDiskDecodesInLocalLayer(t *testing.T) {
	body := `
[disk]
enabled = false
hygiene_interval_minutes = 0
soft_min_free_gib = 40.5
soft_min_free_percent = 20
soft_min_free_inode_percent = 12
hard_min_free_gib = 10.5
hard_min_free_percent = 6
hard_min_free_inode_percent = 4
recovery_hysteresis_gib = 3.5
recovery_hysteresis_inode_percent = 2.5
cache_max_age_days = 7
gocache_max_gib = 8
golangci_lint_cache_max_gib = 1.5
uv_cache_max_gib = 4
npm_cache_max_gib = 1
archive_max_days = 14
archive_max_gib = 1.5
bench_max_runs = 25
bench_max_days = 10
bench_max_gib = 0.5
git_maintenance_enabled = false
git_maintenance_interval_hours = 0
tmp_dir = "~/scratch-tmp"
tmp_min_age_minutes = 60
`
	cfg, _, err := loadLayer(t, LocalConfigRelPath, body)
	if err != nil {
		t.Fatalf("local [disk] layer refused: %v", err)
	}
	if cfg.Disk.Enabled ||
		cfg.Disk.HygieneIntervalMinutes != 0 ||
		cfg.Disk.SoftMinFreeGiB != 40.5 ||
		cfg.Disk.HardMinFreeGiB != 10.5 ||
		cfg.Disk.RecoveryHysteresisGiB != 3.5 ||
		cfg.Disk.RecoveryHysteresisInodePercent != 2.5 ||
		cfg.Disk.CacheMaxAgeDays != 7 ||
		cfg.Disk.GoCacheMaxGiB != 8 ||
		cfg.Disk.GolangCILintCacheMaxGiB != 1.5 ||
		cfg.Disk.UVCacheMaxGiB != 4 ||
		cfg.Disk.NPMCacheMaxGiB != 1 ||
		cfg.Disk.ArchiveMaxDays != 14 ||
		cfg.Disk.ArchiveMaxGiB != 1.5 ||
		cfg.Disk.BenchMaxRuns != 25 ||
		cfg.Disk.BenchMaxDays != 10 ||
		cfg.Disk.BenchMaxGiB != 0.5 ||
		cfg.Disk.GitMaintenanceEnabled ||
		cfg.Disk.GitMaintenanceIntervalHours != 0 ||
		cfg.Disk.TmpDir != "~/scratch-tmp" ||
		cfg.Disk.TmpMinAgeMinutes != 60 {
		t.Fatalf("decoded [disk] = %+v", cfg.Disk)
	}
}

func TestDiskValidationRefusals(t *testing.T) {
	cases := []struct {
		name string
		body string
		key  string
	}{
		{"hard gib exceeds soft gib", "[disk]\nsoft_min_free_gib = 10\nhard_min_free_gib = 20\n", "disk.hard_min_free_gib"},
		{"hard pct exceeds soft pct", "[disk]\nsoft_min_free_percent = 10\nhard_min_free_percent = 12\n", "disk.hard_min_free_percent"},
		{"hard inode pct exceeds soft inode pct", "[disk]\nsoft_min_free_inode_percent = 5\nhard_min_free_inode_percent = 6\n", "disk.hard_min_free_inode_percent"},
		{"interval zero when enabled", "[disk]\nenabled = true\nhygiene_interval_minutes = 0\n", "disk.hygiene_interval_minutes"},
		{"interval negative when disabled", "[disk]\nenabled = false\nhygiene_interval_minutes = -1\n", "disk.hygiene_interval_minutes"},
		{"negative soft gib", "[disk]\nsoft_min_free_gib = -1\n", "disk.soft_min_free_gib"},
		{"nan soft gib", "[disk]\nsoft_min_free_gib = nan\n", "disk.soft_min_free_gib"},
		{"inf gocache gib", "[disk]\ngocache_max_gib = inf\n", "disk.gocache_max_gib"},
		{"percent over 100", "[disk]\nsoft_min_free_percent = 101\n", "disk.soft_min_free_percent"},
		{"hysteresis inode over 50", "[disk]\nrecovery_hysteresis_inode_percent = 51\n", "disk.recovery_hysteresis_inode_percent"},
		{"negative cache_max_age_days", "[disk]\ncache_max_age_days = -1\n", "disk.cache_max_age_days"},
		{"negative bench_max_runs", "[disk]\nbench_max_runs = -1\n", "disk.bench_max_runs"},
		{"git maintenance interval zero when enabled", "[disk]\ngit_maintenance_enabled = true\ngit_maintenance_interval_hours = 0\n", "disk.git_maintenance_interval_hours"},
		{"relative tmp_dir", "[disk]\ntmp_dir = \"relative/tmp\"\n", "disk.tmp_dir"},
		{"control char tmp_dir", "[disk]\ntmp_dir = \"/tmp/a\\u0007b\"\n", "disk.tmp_dir"},
		{"tmp_min_age_minutes negative", "[disk]\ntmp_min_age_minutes = -1\n", "disk.tmp_min_age_minutes"},
		{"tmp_min_age_minutes over max", "[disk]\ntmp_min_age_minutes = 10081\n", "disk.tmp_min_age_minutes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := loadLayer(t, LocalConfigRelPath, tc.body)
			requireRefusalNaming(t, tc.body, err, tc.key)
			var ce *errs.Error
			if !errors.As(err, &ce) || ce.Kind() != errs.KindConfig {
				t.Errorf("error %v is not errs.KindConfig", err)
			}
		})
	}
}

func TestDiskCommittedLayerRefusedWithoutEchoingValue(t *testing.T) {
	body := "[disk]\ntmp_dir = \"/secret-hostile-path\"\n"
	_, path, err := loadLayer(t, NeutralConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, "disk.tmp_dir", "local layer", "~/.lotan/config.toml")
	if strings.Contains(err.Error(), "secret-hostile-path") {
		t.Errorf("refusal echoes committed [disk] value: %v", err)
	}
}
