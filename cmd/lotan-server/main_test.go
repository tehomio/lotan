package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubcmd"
)

// TestEmbeddedTZDataLoadsWatcherQuietHoursTimezone proves cmd/lotan-server
// embeds Go's stdlib timezone database (time/tzdata) and loads a non-UTC
// IANA watcher.quiet_hours.timezone with ZONEINFO pointing to an empty
// directory, so minimal/distroless container images without /usr/share/zoneinfo
// do not fail at startup (lotan-tswh).
func TestEmbeddedTZDataLoadsWatcherQuietHoursTimezone(t *testing.T) {
	// Verify time/tzdata is actually linked into cmd/lotan-server so this test
	// fails if the blank import is removed, even on hosts that have
	// /usr/share/zoneinfo (which time.LoadLocation falls back to after ZONEINFO).
	out, err := exec.Command("go", "list", "-e", "-deps", "-f", "{{.ImportPath}}", ".").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("go list -deps .: %v\n%s", err, ee.Stderr)
		}
		t.Fatalf("go list -deps .: %v", err)
	}
	if !slices.Contains(strings.Fields(string(out)), "time/tzdata") {
		t.Fatal("cmd/lotan-server does not embed time/tzdata")
	}

	emptyZoneinfo := t.TempDir()
	t.Setenv("ZONEINFO", emptyZoneinfo)

	cfgPath := filepath.Join(t.TempDir(), "supervisor.toml")
	const doc = `
[watcher.quiet_hours]
enabled = true
timezone = "America/Los_Angeles"
start = "23:00"
end = "07:00"
`
	if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
		t.Fatalf("write supervisor config: %v", err)
	}

	cfg, err := hubcmd.LoadSupervisorConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadSupervisorConfig with ZONEINFO=%q: %v", emptyZoneinfo, err)
	}
	if cfg.Watcher.QuietHours.Timezone != "America/Los_Angeles" {
		t.Fatalf("QuietHours.Timezone = %q, want %q", cfg.Watcher.QuietHours.Timezone, "America/Los_Angeles")
	}
	if _, err := time.LoadLocation(cfg.Watcher.QuietHours.Timezone); err != nil {
		t.Fatalf("time.LoadLocation(%q) with ZONEINFO=%q: %v", cfg.Watcher.QuietHours.Timezone, emptyZoneinfo, err)
	}
}
