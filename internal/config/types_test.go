package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fleets"
)

// TestDriftMaxTabBaseLengthAgreesWithZellijTitleMaxLength is THE drift test
// the fleets package's MaxTabBaseLength comment promises.
//
// The constant is duplicated there rather than imported from here because
// internal/config imports internal/fleets (to validate a [[fleets]] tab_base
// at load) and a Go import cycle is a compile error. The cost of the
// duplication is that the two can drift apart silently; this test is
// what makes them fail loudly instead.
func TestDriftMaxTabBaseLengthAgreesWithZellijTitleMaxLength(t *testing.T) {
	if fleets.MaxTabBaseLength != DefaultZellij().TitleMaxLength {
		t.Fatalf("fleets.MaxTabBaseLength = %d but DefaultZellij().TitleMaxLength = %d — "+
			"the duplicated cap has drifted; change both or neither",
			fleets.MaxTabBaseLength, DefaultZellij().TitleMaxLength)
	}
}

// TestDeployLabelledBeadsAreWorkableByTheFleet pins that the absence of deploy/production/prod from never_unattended is
// a deliberate policy, so it is asserted rather than left to be "obviously"
// true of a list somebody could extend.
func TestDeployLabelledBeadsAreWorkableByTheFleet(t *testing.T) {
	never := DefaultGuardrails().NeverUnattended
	for _, absent := range []string{"deploy", "production", "prod"} {
		if slicesContains(never, absent) {
			t.Errorf("never_unattended contains %q — a bead accepted into the pool is "+
				"accepted along with the rollout it implies", absent)
		}
	}
	for _, present := range []string{"destructive", "secrets"} {
		if !slicesContains(never, present) {
			t.Errorf("never_unattended is missing %q", present)
		}
	}
}

func slicesContains(haystack []string, needle string) bool {
	for _, item := range haystack {
		if item == needle {
			return true
		}
	}
	return false
}

func TestRequireWorkerCommandNamesHowToSetIt(t *testing.T) {
	_, err := DefaultConfig("/repo").RequireWorkerCommand()
	if err == nil {
		t.Fatal("RequireWorkerCommand() with no command returned no error")
	}
	if !errors.Is(err, errs.ErrConfig) || !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("error is not a config error: %v", err)
	}
	for _, want := range []string{LocalLayerName, WorkerCmdEnv} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message does not name %q: %s", want, err)
		}
	}

	cfg := DefaultConfig("/repo")
	cfg.Worker.Command = []string{"pi", "--flag"}
	got, err := cfg.RequireWorkerCommand()
	if err != nil {
		t.Fatalf("RequireWorkerCommand() with a command: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"pi", "--flag"}) {
		t.Errorf("RequireWorkerCommand() = %v", got)
	}
}

// TestValidRunIDAcceptsOnlyASinglePathComponent pins the shared path-escape
// predicate: every id it refuses would make RunDir leave or collapse onto the
// runs directory, and every id it accepts stays one directory beneath it.
func TestValidRunIDAcceptsOnlyASinglePathComponent(t *testing.T) {
	c := Config{StateDir: "/state"}
	for _, id := range []string{"tevel-a1", "tevel-m9zu6.174", "_scheduler", "..x", "a b"} {
		if !ValidRunID(id) {
			t.Errorf("ValidRunID(%q) = false, want true", id)
		}
		if got, want := c.RunDir(id), "/state/runs/"+id; got != want {
			t.Errorf("RunDir(%q) = %q, want %q", id, got, want)
		}
	}
	for _, id := range []string{"", ".", "..", "../x", "a/b", "/abs", "x/"} {
		if ValidRunID(id) {
			t.Errorf("ValidRunID(%q) = true, want false", id)
		}
	}
}

func TestRequireHarnessCommand(t *testing.T) {
	for _, tc := range []struct {
		name, harness string
		argv          []string
		refusal       string
	}{
		{name: "pi default", harness: "", argv: []string{"pi", "-p"}},
		{name: "pi absolute", harness: WorkerHarnessPi, argv: []string{"/opt/bin/pi"}},
		{name: "pi refuses claude", harness: WorkerHarnessPi, argv: []string{"claude"}, refusal: "must start with pi"},
		{name: "claude bare", harness: WorkerHarnessClaude, argv: []string{"claude", "-p", "{bead}"}},
		{name: "claude relative path", harness: WorkerHarnessClaude, argv: []string{"bin/claude"}, refusal: "must start with claude"},
		{name: "codex absolute", harness: WorkerHarnessCodex, argv: []string{"/usr/local/bin/codex", "exec"}},
		{name: "codex refuses template", harness: WorkerHarnessCodex, argv: []string{"{x}/codex"}, refusal: "must start with codex"},
		{name: "generic any name", harness: WorkerHarnessGeneric, argv: []string{"my-agent", "{bead}"}},
		{name: "generic relative path", harness: WorkerHarnessGeneric, argv: []string{"./bin/agent"}},
		{name: "generic refuses template", harness: WorkerHarnessGeneric, argv: []string{"{agent}"}, refusal: "must be literal"},
		{name: "generic refuses dotdot", harness: WorkerHarnessGeneric, argv: []string{"../agent"}, refusal: "must be literal"},
		{name: "generic refuses empty", harness: WorkerHarnessGeneric, argv: []string{""}, refusal: "must name an executable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig("/repo")
			cfg.Worker.Harness = tc.harness
			cfg.Worker.Command = tc.argv
			cfg.Worker.ResearchCommand = tc.argv
			for _, require := range []func() ([]string, error){cfg.RequireWorkerCommand, cfg.RequireResearchCommand} {
				got, err := require()
				if tc.refusal != "" {
					if err == nil || !strings.Contains(err.Error(), tc.refusal) || !errors.Is(err, errs.ErrConfig) {
						t.Errorf("got %v, want a config refusal naming %q", err, tc.refusal)
					}
					continue
				}
				if err != nil || !reflect.DeepEqual(got, tc.argv) {
					t.Errorf("got %v, %v; want %v", got, err, tc.argv)
				}
			}
		})
	}
}
