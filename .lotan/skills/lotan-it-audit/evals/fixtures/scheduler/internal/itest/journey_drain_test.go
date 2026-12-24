//go:build integration

package itest_test

import (
	"testing"

	"example.com/sched/internal/itest"
)

func TestITDrnResumeOldestParked(t *testing.T) {
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-DRN-01",
		Boundary: "drain",
		SpecRefs: []string{"openspec/specs/lotan/drain/spec.md#Resume picks the oldest parked bead"},
	})
	w := newDrainWorld(t, ctx)
	w.park("a-1", "a-2")
	w.resume()
	w.expectNext("a-1")
}

func TestITDrnResumeAfterCrash(t *testing.T) {
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-DRN-02",
		Boundary:  "drain",
		Invariant: "durability:drain-survives-conductor-crash",
	})
	w := newDrainWorld(t, ctx)
	w.park("a-1")
	w.killConductor()
	w.restartConductor()
	w.expectNext("a-1")
}
