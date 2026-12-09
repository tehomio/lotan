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
