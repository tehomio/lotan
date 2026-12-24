package cli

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

// TestConductWarnsOnlyForUnsandboxedConsumer: the conductors (loop, serve and
// attach all run runConduct) write exactly one warning line for a consumer
// repository with no sandbox, and nothing for a sandboxed consumer repo or the
// source repository.
func TestConductWarnsOnlyForUnsandboxedConsumer(t *testing.T) {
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
		name    string
		source  bool
		backend string
		warn    bool
	}{
		{"consumer unset", false, "", true},
		{"consumer none", false, "none", true},
		{"consumer auto", false, "auto", false},
		{"consumer bwrap", false, "bwrap", false},
		{"source none", true, "none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			if tc.source {
				makeSourceRepo(t, repo)
			} else {
				updateGit(t, repo, "init", "--quiet", "-b", "main")
			}
			cfg := config.DefaultConfig(repo)
			cfg.Worker.Sandbox.Backend = tc.backend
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
			if strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, config.Program+": warning: consumer repository is running with [worker.sandbox] backend = \"none\"") {
				t.Fatalf("stderr = %q", got)
			}
		})
	}
}
