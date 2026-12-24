package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeOffset(t *testing.T, path, d string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(d+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The seam clock steps forward when the test advances the offset, never goes
// back, and a second clock on the same file (a restarted server) carries on
// from where the first one was.
func TestOffsetClockStepsForwardAndSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offset")
	first := &offsetClock{path: path}
	start := first.Now()
	if d := time.Until(start); d > time.Second || d < -time.Second {
		t.Fatalf("Now without an offset file = %s, want about real time", start)
	}

	writeOffset(t, path, "25m")
	stepped := first.Now()
	if d := stepped.Sub(start); d < 25*time.Minute {
		t.Fatalf("after a 25m step the clock moved %s, want at least 25m", d)
	}

	writeOffset(t, path, "1m")
	if back := first.Now(); back.Before(stepped) {
		t.Fatalf("a smaller offset moved the clock back: %s before %s", back, stepped)
	}
	writeOffset(t, path, "not a duration")
	if bad := first.Now(); bad.Before(stepped) {
		t.Fatalf("an unreadable offset moved the clock back: %s before %s", bad, stepped)
	}

	writeOffset(t, path, "25m")
	restarted := &offsetClock{path: path}
	if after := restarted.Now(); after.Before(stepped) {
		t.Fatalf("a restarted clock reads %s, before %s written by the first", after, stepped)
	}
}

// The seam server reports the default version unless LOTAN_SEAM_VERSION
// states one, and refuses an interval that is not a duration and a negative
// clock offset.
func TestSeamsDefaultVersionAndRefuseBadValues(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }

	if _, version, err := seams(getenv); err != nil || version != defaultVersion {
		t.Fatalf("seams without %s = %q, %v; want %q", envVersion, version, err, defaultVersion)
	}
	env[envVersion] = "1.2.3"
	if _, version, err := seams(getenv); err != nil || version != "1.2.3" {
		t.Fatalf("seams with %s=1.2.3 = %q, %v; want 1.2.3", envVersion, version, err)
	}

	env[envControlPeriod] = "soon"
	if _, _, err := seams(getenv); err == nil {
		t.Fatal("seams accepted an interval that is not a duration")
	}
	env[envControlPeriod] = ""
	env[envClockOffset] = filepath.Join(t.TempDir(), "offset")
	writeOffset(t, env[envClockOffset], "-5m")
	if _, _, err := seams(getenv); err == nil {
		t.Fatal("seams accepted a negative clock offset")
	}
}
