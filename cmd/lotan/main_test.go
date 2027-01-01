package main

import (
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestEmbeddedTZDataLoadsIANATimezone proves cmd/lotan embeds Go's stdlib
// timezone database (time/tzdata) so watcher commands loading non-UTC IANA
// timezones (e.g. watcher.quiet_hours.timezone) work in minimal/distroless
// images such as Dockerfile.watcher-runner without /usr/share/zoneinfo
// (lotan-tswh).
func TestEmbeddedTZDataLoadsIANATimezone(t *testing.T) {
	out, err := exec.Command("go", "list", "-e", "-deps", "-f", "{{.ImportPath}}", ".").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("go list -deps .: %v\n%s", err, ee.Stderr)
		}
		t.Fatalf("go list -deps .: %v", err)
	}
	if !slices.Contains(strings.Fields(string(out)), "time/tzdata") {
		t.Fatal("cmd/lotan does not embed time/tzdata")
	}

	emptyZoneinfo := t.TempDir()
	t.Setenv("ZONEINFO", emptyZoneinfo)

	if _, err := time.LoadLocation("America/Los_Angeles"); err != nil {
		t.Fatalf("time.LoadLocation(America/Los_Angeles) with ZONEINFO=%q: %v", emptyZoneinfo, err)
	}
}
