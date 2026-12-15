package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/store"
)

// TestConductWarnsOnlyForUnsandboxedStealth: the conductors (loop, serve and
// attach all run runConduct) write exactly one warning line for explicit
// stealth mode with no sandbox, and nothing for a sandboxed stealth repo, a
// committed repo or the default repo.mode = "auto".
func TestConductWarnsOnlyForUnsandboxedStealth(t *testing.T) {
	oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
	t.Cleanup(func() { conductorRun, seamsFor, watchFor = oldRun, oldSeams, oldWatch })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		return exitOK, nil
	}
	conductRemoveZellijEnv(t)
	for _, tc := range []struct {
		name, mode, backend string
		warn                bool
	}{
		{"stealth unset", config.RepoModeStealth, "", true},
		{"stealth none", config.RepoModeStealth, "none", true},
		{"stealth auto", config.RepoModeStealth, "auto", false},
		{"stealth bwrap", config.RepoModeStealth, "bwrap", false},
		{"auto mode none", "auto", "none", false},
		{"committed none", config.RepoModeCommitted, "none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig(t.TempDir())
			cfg.Repo.Mode, cfg.Worker.Sandbox.Backend = tc.mode, tc.backend
			var stderr bytes.Buffer
			code := runConduct(cfg, options{stateDir: t.TempDir(), json: true}, "sandbox-warn", conductFlags{noReload: true}, nil, &stderr)
			if code != exitOK {
				t.Fatalf("exit = %d, stderr %q", code, stderr.String())
			}
			got := stderr.String()
			if !tc.warn {
				if got != "" {
					t.Fatalf("stderr = %q, want silence", got)
				}
				return
			}
			if strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, "shachar: warning: stealth mode is running with [worker.sandbox] backend = \"none\"") {
				t.Fatalf("stderr = %q", got)
			}
		})
	}
}
