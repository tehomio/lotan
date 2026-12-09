package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/store"
)

// stubConductorRun replaces conductorRun with fn, capturing nothing else.
func stubConductorRun(t *testing.T, fn func(conductor.Seams)) {
	t.Helper()
	oldRun, oldWatch, oldSeams := conductorRun, watchFor, seamsFor
	t.Cleanup(func() { conductorRun, watchFor, seamsFor = oldRun, oldWatch, oldSeams })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	conductorRun = func(_ config.Config, _ *store.Store, s conductor.Seams, _ float64, _ int, _ bool, _ bool, _ *fleets.Registration) (int, error) {
		fn(s)
		return 0, nil
	}
}

func runServeWith(t *testing.T, usageBody string) (int, string, string) {
	t.Helper()
	cfgPath := writeUsageConfig(t, usageBody)
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"), "--config", cfgPath,
		"--session", "probe-not-real", "serve", "--max-ticks", "1", "--no-reload"}, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// usageToml is a [usage] table over a fresh auth store, under a private HOME
// whose published snapshot holds a 10% reading for the base account. api
// sets [usage] mode = "api"; otherwise mode is omitted (subscription).
func usageToml(t *testing.T, api bool) string {
	t.Helper()
	auth := wiringAuthFile(t)
	publishSnapshot(t, usageHome(t), rotationsOf(acctBase), map[string]stateEntry{
		acctBase: {fetchedAt: time.Now(), five: win(10, time.Now().Add(time.Hour))},
	}, 15*time.Minute, time.Now())
	mode := ""
	if api {
		mode = "mode = \"api\"\n"
	}
	return fmt.Sprintf("[usage]\n%sauth_file = %q\npoll_seconds = 0.05\n", mode, auth)
}

func TestFollowerNeverReadsUsage(t *testing.T) {
	reads := useCountingUsageWiring(t)
	stubConductorRun(t, func(conductor.Seams) {})
	code, _, stderr := runServeWith(t, usageToml(t, false))
	if code != exitOK {
		t.Fatalf("exit %d stderr=%s", code, stderr)
	}
	time.Sleep(200 * time.Millisecond)
	if n := reads.count(); n != 0 {
		t.Fatalf("a non-conductor read the usage snapshot %d times", n)
	}
}

func TestConductorReadsUsageOnConduct(t *testing.T) {
	reads := useCountingUsageWiring(t)
	var nonNil bool
	stubConductorRun(t, func(s conductor.Seams) {
		nonNil = s.PrepareConduct != nil && s.OnConduct != nil && s.Restart != nil
		if !nonNil {
			return
		}
		if err := s.PrepareConduct(); err != nil {
			t.Errorf("PrepareConduct: %v", err)
			return
		}
		s.OnConduct()
		waitFor(t, "first usage read", func() bool { return reads.count() > 0 })
	})
	code, _, stderr := runServeWith(t, usageToml(t, false))
	if code != exitOK {
		t.Fatalf("exit %d stderr=%s", code, stderr)
	}
	if !nonNil || reads.count() == 0 {
		t.Fatalf("PrepareConduct/OnConduct/Restart non-nil=%v reads=%d", nonNil, reads.count())
	}
}

func TestAPIModeLeavesOnConductNil(t *testing.T) {
	reads := useCountingUsageWiring(t)
	called, nonNil := false, true
	stubConductorRun(t, func(s conductor.Seams) {
		called, nonNil = true, s.OnConduct != nil || s.PrepareConduct != nil || s.Restart != nil
	})
	code, _, stderr := runServeWith(t, usageToml(t, true))
	if code != exitOK || !called {
		t.Fatalf("exit %d called=%v stderr=%s", code, called, stderr)
	}
	if nonNil {
		t.Fatal("a usage conductor seam was set in API mode")
	}
	if n := reads.count(); n != 0 {
		t.Fatalf("API mode read the usage snapshot %d times", n)
	}
}
