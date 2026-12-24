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

func TestSeamsReadOnlyTheSeamEnvironment(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }

	opts, version, err := seams(getenv)
	if err != nil || len(opts) != 0 || version != defaultVersion {
		t.Fatalf("seams of an empty environment = %d options, %q, %v; want none, %q", len(opts), version, err, defaultVersion)
	}

	env[envVersion] = "1.2.3"
	env[envClockOffset] = filepath.Join(t.TempDir(), "offset")
	env[envControlPeriod] = "50ms"
	env[envOIDCJWKS] = "http://127.0.0.1:1/jwks"
	opts, version, err = seams(getenv)
	if err != nil || len(opts) != 3 || version != "1.2.3" {
		t.Fatalf("seams = %d options, %q, %v; want 3 options and version 1.2.3", len(opts), version, err)
	}

	env[envControlPeriod] = "soon"
	if _, _, err := seams(getenv); err == nil {
		t.Fatal("seams accepted an interval that is not a duration")
	}
	env[envControlPeriod] = ""
	writeOffset(t, env[envClockOffset], "-5m")
	if _, _, err := seams(getenv); err == nil {
		t.Fatal("seams accepted a negative clock offset")
	}
}
