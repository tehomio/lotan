package conductor

import (
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/throttle"
)

// keptWorld is a throttle world whose fleet reports the run ids *kept holds as the
// ones its reconcile kept, on every tick that succeeds.
func keptWorld(t *testing.T, kept *[]string) *throttleWorld {
	t.Helper()
	tw := newThrottleWorld(t, 6)
	build := tw.seams.MakeScheduler
	tw.seams.MakeScheduler = func(
		cfg config.Config, probe func() *pressure.Snapshot, scope scheduler.ScopeMemoryFunc,
	) (Fleet, error) {
		fleet, err := build(cfg, probe, scope)
		if stub, ok := fleet.(*fleetStub); ok {
			inner := stub.canned
			stub.canned = func(ctx *scheduler.FleetContext, budget *int) (scheduler.TickReport, error) {
				report, err := inner(ctx, budget)
				report.KeptRunIDs = append([]string(nil), *kept...)
				return report, err
			}
		}
		return fleet, err
	}
	return tw
}

// rotatePersistent runs one rotation of c and returns the orders its fleet was ticked with.
func (tw *throttleWorld) rotatePersistent(c *Conductor) *scheduler.ThrottleOrders {
	tw.t.Helper()
	tw.contexts, tw.budgets = nil, nil
	cycleRotate(tw.t, c)
	if len(tw.contexts) == 0 {
		tw.t.Fatal("no fleet was ticked")
	}
	return tw.contexts[0].Throttle
}

func TestRetireTargetsPassOverARunItsFleetReportedKept(t *testing.T) {
	var kept []string
	tw := keptWorld(t, &kept)
	tw.useThrottle(map[string]int{"bead-1": 4, "bead-2": 4, "bead-3": 2, "bead-4": 1, "bead-5": 0, "bead-6": 0})
	tw.runs(6, testFleet)
	tw.obs = level80()
	c := cycleConductor(t, tw.world)

	kept = []string{"run-1"}
	if got := targetRuns(tw.rotatePersistent(c)); !reflect.DeepEqual(got, []string{"run-1", "run-2"}) {
		t.Fatalf("rotation 1 targets = %v, want the two P4 runs", got)
	}
	if got := targetRuns(tw.rotatePersistent(c)); !reflect.DeepEqual(got, []string{"run-2", "run-3"}) {
		t.Fatalf("rotation 2 targets = %v, want run-1 passed over for run-3", got)
	}

	kept = nil
	tw.rotatePersistent(c) // the fleet's report that it no longer keeps run-1 lands here
	if got := targetRuns(tw.rotatePersistent(c)); !reflect.DeepEqual(got, []string{"run-1", "run-2"}) {
		t.Fatalf("targets = %v, want run-1 chosen again once no longer kept", got)
	}
}

func TestRetireTargetsKeptRunsStillCountTowardTheForceCap(t *testing.T) {
	var kept []string
	tw := keptWorld(t, &kept)
	tw.useThrottle(nil)
	tw.runs(2, testFleet)
	tw.obs = throttle.Observation{Known: true, Detected: true, Pct: 97, ResetAt: harnessNow.Add(2 * time.Hour), At: harnessNow}
	c := cycleConductor(t, tw.world)

	kept = []string{"run-1", "run-2"}
	tw.rotatePersistent(c)
	before := tw.ledgerEvents()
	o := tw.rotatePersistent(c)

	if len(o.RequestHandoff) != 0 {
		t.Errorf("targets = %v, want none while every candidate is kept", o.RequestHandoff)
	}
	if got := tw.ledgerEvents(); countOf(got, throttle.EvHardened) != countOf(before, throttle.EvHardened) {
		t.Errorf("ledger = %v, want no hardened while kept runs live", got)
	}
}

func TestRetireTargetsAFailedTickKeepsThePreviousKeptSet(t *testing.T) {
	var kept []string
	tw := keptWorld(t, &kept)
	tw.useThrottle(map[string]int{"bead-1": 4, "bead-2": 4, "bead-3": 2, "bead-4": 1, "bead-5": 0, "bead-6": 0})
	tw.runs(6, testFleet)
	tw.obs = level80()
	c := cycleConductor(t, tw.world)

	kept = []string{"run-1"}
	tw.rotatePersistent(c)
	kept = nil
	tw.failing[testFleet] = true
	tw.contexts = nil
	_ = c.Rotate(nil, 0) // the failing tick reports nothing, so it must not clear the set
	delete(tw.failing, testFleet)

	if got := targetRuns(tw.rotatePersistent(c)); !reflect.DeepEqual(got, []string{"run-2", "run-3"}) {
		t.Fatalf("targets = %v, want run-1 still passed over after a failed tick", got)
	}
}

func TestRetireTargetsIgnoreAndForgetTheKeptSetOfAFleetOutOfTheRotation(t *testing.T) {
	kept := []string{"run-6"}
	tw := keptWorld(t, &kept)
	tw.useThrottle(nil)
	for n := 1; n <= 6; n++ {
		tw.run(n, testFleet)
	}
	tw.obs = level80()
	c := cycleConductor(t, tw.world)

	tw.rotatePersistent(c)
	if !reflect.DeepEqual(c.kept[testFleet], []string{"run-6"}) {
		t.Fatalf("kept = %v, want the fleet's set remembered", c.kept)
	}

	// Called directly: a set kept by a name that is not the one served excludes nothing.
	c.kept["other"] = []string{"run-3"}
	c.kept[testFleet] = nil
	got := c.retireTargets(orderReg(), 4, nil)
	if len(got) != 2 || got[0].RunID != "run-6" || got[1].RunID != "run-5" {
		t.Fatalf("targets = %v, want run-6 and run-5: a set kept by another name excludes nothing", got)
	}

	// The registration leaves: its set is forgotten, so a re-registered fleet starts clean.
	path, err := fleets.RegistrationPath(tw.config.StateDir, testFleet)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	tw.contexts = nil
	cycleRotate(t, c)
	if _, ok := c.kept[testFleet]; ok {
		t.Fatalf("kept = %v, want the entry pruned once the registration left", c.kept)
	}
}
