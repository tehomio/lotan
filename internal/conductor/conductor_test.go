package conductor

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/store"
)

// The compile-time assertions the two interfaces exist FOR: they were shaped
// around the production types, and an interface that no longer matches one is
// a break Go reports here rather than at the CLI binder that has not been
// written yet.
var (
	_ Fleet     = SchedulerFleet{}
	_ Compactor = (*compact.Compactor)(nil)
)

func TestReportsStreamPathPutsAStreamInsideItsDomainsRegistryDirectory(t *testing.T) {
	// Composed from RegistryDir rather than spelled out, so a change to the
	// registry's own layout moves this expectation with it instead of
	// pinning a literal that then disagrees with the registry.
	want := fleets.RegistryDir("/s") + "/" + testFleet + "/" + ReportsFilename
	if got := ReportsStreamPath("/s", testFleet); got != want {
		t.Fatalf("ReportsStreamPath = %q, want %q", got, want)
	}
	if !strings.HasSuffix(want, "/fleets/"+testFleet+"/reports.jsonl") {
		t.Fatalf("the registry layout moved out from under this test: %q", want)
	}
}

// TestHealthyOwnersNamesTheOwnerOfAServiceThatReturned: the fleet's owner is
// healthy exactly when its last service returned, and a fleet this conductor
// never served has no owner on record and is absent rather than assumed healthy.
func TestHealthyOwnersNamesTheOwnerOfAServiceThatReturned(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	c := New(cfg, store.New(cfg, nil), Seams{}, false, false)

	if got := c.HealthyOwners(); len(got) != 0 {
		t.Fatalf("HealthyOwners before any service = %#v, want none", got)
	}
	c.lastFailed[testFleet] = false
	if got := c.HealthyOwners(); len(got) != 0 {
		t.Fatalf("HealthyOwners with no owner on record = %#v, want none", got)
	}
	c.owners[testFleet] = "owner-a"
	if got, want := c.HealthyOwners(), []string{"owner-a"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("HealthyOwners = %#v, want %#v", got, want)
	}
	c.lastFailed[testFleet] = true
	if got := c.HealthyOwners(); len(got) != 0 {
		t.Fatalf("HealthyOwners after a failed service = %#v, want none", got)
	}
}

func TestReachedIsNeverTrueWithoutATickCeiling(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	c := New(cfg, store.New(cfg, nil), Seams{}, false, false)
	for _, services := range []int{0, 1, 99} {
		c.services = services
		if c.Reached(0) {
			t.Fatalf("Reached(0) is true after %d services; 0 means no ceiling", services)
		}
	}
}

func TestReachedFlipsExactlyAtTheCeiling(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	c := New(cfg, store.New(cfg, nil), Seams{}, false, false)
	for services, want := range map[int]bool{0: false, 1: false, 2: true, 3: true} {
		c.services = services
		if got := c.Reached(2); got != want {
			t.Fatalf("Reached(2) after %d services = %v, want %v", services, got, want)
		}
	}
}

func TestExitCodeIsOneIfAndOnlyIfTheLastServiceFailed(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	c := New(cfg, store.New(cfg, nil), Seams{}, false, false)
	if c.ExitCode() != 0 {
		t.Fatal("a conductor that served nothing must exit 0")
	}
	c.lastFailed[testFleet] = false
	if c.ExitCode() != 0 {
		t.Fatalf("ExitCode = %d with the fleet healthy, want 0", c.ExitCode())
	}
	c.lastFailed[testFleet] = true
	if c.ExitCode() != 1 {
		t.Fatalf("ExitCode = %d with the fleet failing, want 1", c.ExitCode())
	}
}

// -- the harness itself ------------------------------------------------------
// These rows exist because harness_test.go is FROZEN once this package lands
// and its helpers are specified against by arms that do not exist yet. A
// helper nothing calls is a helper nothing has proven, so each is exercised
// here at least once rather than shipped on inspection.

// -- the scope_memory seam ----------------------------------------------
