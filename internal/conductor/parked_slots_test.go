package conductor

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
)

// recordRun records one event on a run, failing the test on error.
func recordRun(t *testing.T, s *store.Store, id, event string, data map[string]any) {
	t.Helper()
	if _, err := s.Record(id, event, data, events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
}

// loseRun marks run-<n> lost, and exhausted when exhaust is set: a parked run
// when exhausted, a lost-but-owed-a-pane run otherwise.
func (tw *throttleWorld) loseRun(n int, exhaust bool) {
	tw.t.Helper()
	id := fmt.Sprintf("run-%d", n)
	recordRun(tw.t, tw.seed, id, events.RunLost, map[string]any{"reason": "pane gone"})
	if exhaust {
		recordRun(tw.t, tw.seed, id, events.RunExhausted, map[string]any{"reason": "gave up"})
	}
}

func TestRunningCountsOnlySlotHolders(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.run(1, testFleet)
	tw.run(2, testFleet)
	tw.run(3, testFleet)
	tw.run(4, testFleet)
	tw.loseRun(3, true)  // parked: lost and exhausted
	tw.loseRun(4, false) // lost, not blocked: still owed a pane
	board, err := tw.seed.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if !board.ForDomain(testFleet).Active()[2].Parked() {
		t.Fatal("fixture: run-3 should be parked")
	}
	c := New(tw.config, tw.store, tw.seams, false, false)
	if got := c.running(&board, orderReg()); got != 3 {
		t.Fatalf("running = %d, want 3 (2 live + the lost-not-blocked; the parked run holds no slot)", got)
	}
}

func TestBudgetIgnoresParkedRuns(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.deriveCeiling("4G", "1G") // derived ceiling 4 under max_panes 6: a capped lone fleet
	for n := 1; n <= 4; n++ {
		tw.run(n, testFleet)
	}
	tw.loseRun(4, true)
	c := New(tw.config, tw.store, tw.seams, false, false)
	if got := c.Ceiling(); got != 4 {
		t.Fatalf("fixture: ceiling = %d, want 4", got)
	}
	got := c.budget(orderReg(), 4, 10)
	if got == nil || *got != 1 {
		t.Fatalf("budget = %s, want 1: 3 slot holders of 4, the parked run consumes none", fmtBudget(got))
	}
}

func TestThrottleNeverRetiresAParkedRun(t *testing.T) {
	t.Run("excess made only by a parked run asks nobody", func(t *testing.T) {
		tw := newThrottleWorld(t, 6)
		tw.useThrottle(map[string]int{"bead-1": 4})
		tw.runs(5, testFleet)
		tw.loseRun(1, true) // lowest priority and oldest: the first pick if it counted
		tw.obs = level80()  // force cap 4: four slot holders sit exactly at it
		tw.rotate()
		if got := targetRuns(tw.contexts[0].Throttle); len(got) != 0 {
			t.Fatalf("targets = %v, want none: only the parked run is over the cap", got)
		}
	})
	t.Run("real excess never reaches the parked run", func(t *testing.T) {
		tw := newThrottleWorld(t, 6)
		tw.useThrottle(map[string]int{"bead-1": 4, "bead-2": 4, "bead-3": 3})
		tw.runs(7, testFleet)
		tw.loseRun(1, true)
		tw.obs = level80() // force cap 4, six slot holders: two retired
		tw.rotate()
		got := targetRuns(tw.contexts[0].Throttle)
		if !reflect.DeepEqual(got, []string{"run-2", "run-3"}) {
			t.Fatalf("targets = %v, want run-2 and run-3 and never the parked run-1", got)
		}
	})
}

// parkRunNotLost marks run-<n> blocked or exhausted without losing it: the window between
// park culling its pane and reconcile marking it lost, and the whole life of a run whose
// cull was refused (the home pane, a pane outside the worker tabs).
func (tw *throttleWorld) parkRunNotLost(n int, state string) {
	tw.t.Helper()
	id := fmt.Sprintf("run-%d", n)
	switch state {
	case "exhausted":
		recordRun(tw.t, tw.seed, id, events.RunExhausted, map[string]any{"reason": "gave up"})
	case "blocked":
		recordRun(tw.t, tw.seed, id, events.RunBlocked, map[string]any{"reason": "waiting on a credential"})
	default:
		tw.t.Fatalf("unknown park state %q", state)
	}
	board, err := tw.seed.LoadBoard()
	if err != nil {
		tw.t.Fatal(err)
	}
	for _, run := range board.SlotHolders() {
		if run.RunID == id {
			return // fixture honesty: still a slot holder, so only the throttle's guard excludes it
		}
	}
	tw.t.Fatalf("fixture: %s should still hold a slot (not lost, so not Parked)", id)
}

func TestThrottleNeverRetiresABlockedOrExhaustedRunThatIsNotYetLost(t *testing.T) {
	for _, state := range []string{"exhausted", "blocked"} {
		t.Run(state+": excess made only by it asks nobody", func(t *testing.T) {
			tw := newThrottleWorld(t, 6)
			tw.useThrottle(map[string]int{"bead-1": 4})
			tw.runs(5, testFleet)
			tw.parkRunNotLost(1, state) // lowest priority and oldest: the first pick if it counted
			tw.obs = level80()          // force cap 4: four working runs sit exactly at it
			tw.rotate()
			if got := targetRuns(tw.contexts[0].Throttle); len(got) != 0 {
				t.Fatalf("targets = %v, want none: only the parked run is over the cap, "+
					"and counting it would retire a working run in its place", got)
			}
		})
		t.Run(state+": real excess never reaches it", func(t *testing.T) {
			tw := newThrottleWorld(t, 6)
			tw.useThrottle(map[string]int{"bead-1": 4, "bead-2": 4, "bead-3": 3})
			tw.runs(7, testFleet)
			tw.parkRunNotLost(1, state)
			tw.obs = level80() // force cap 4, six working runs: two retired
			tw.rotate()
			got := targetRuns(tw.contexts[0].Throttle)
			if !reflect.DeepEqual(got, []string{"run-2", "run-3"}) {
				t.Fatalf("targets = %v, want run-2 and run-3 and never the parked run-1", got)
			}
		})
	}
}
