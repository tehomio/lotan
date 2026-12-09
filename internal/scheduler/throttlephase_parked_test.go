// Phase 0.5 never retires a parked run: a blocked or exhausted run keeps its claim, worktree
// and journal for a person, and a forced handoff would hand the bead back to open and archive
// the run. Park (phase 3.5) culls the pane in one tick and reconcile marks the run lost only in
// the next, and a refused cull is never lost at all, so the guard is "blocked or exhausted",
// not model.RunState.Parked.
package scheduler

import (
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/throttle"
)

// parkStates are the two ways a run is parked, each recorded the way the run's agent reports it.
var parkStates = map[string]func(w *world, runID string){
	"exhausted": func(w *world, runID string) {
		w.record(runID, events.RunExhausted, map[string]any{"reason": "verifier REFUTED 3 rounds"}, events.ActorWorker)
	},
	"blocked": func(w *world, runID string) {
		w.record(runID, events.RunBlocked, map[string]any{"reason": "waiting on a credential"}, events.ActorWorker)
	},
}

// assertKeptForAPerson: the run was not retired — still active, never released or archived, its
// bead still in_progress and never handed back, nothing forced.
func assertKeptForAPerson(t *testing.T, w *world, led *fakeHandoffs, runID string) {
	t.Helper()
	if len(led.forced) != 0 {
		t.Errorf("forced a parked run: %v", led.forced)
	}
	if !w.run(runID).Active() {
		t.Error("the parked run is no longer active")
	}
	j := w.journal(runID)
	if hasEvent(j, events.RunReleased) || hasEvent(j, events.RunArchived) {
		t.Error("the parked run was released or archived")
	}
	if slices.Contains(w.Beads.Released, runID) {
		t.Errorf("the parked run's bead was handed back: %v", w.Beads.Released)
	}
	if st, _ := w.Beads.StatusOf(runID); st != "in_progress" {
		t.Errorf("bead status = %q, want in_progress", st)
	}
}

// cullParked parks the headless run and ticks once without throttle orders, so park culls the
// pane; it asserts the window the bug lives in — pane gone, run not yet lost (so not Parked()).
func cullParked(t *testing.T, w *world, pane string, park func(*world, string)) {
	t.Helper()
	park(w, headlessBead)
	w.tickAs(headlessContext(), nil)
	if _, still := w.Zellij.Pane(pane); still {
		t.Fatal("fixture: park did not cull the pane")
	}
	if run := w.run(headlessBead); run.Lost || run.Parked() {
		t.Fatal("fixture: the run must be culled but not yet lost")
	}
}

// Case (2): a handoff pending when the run became blocked or exhausted. The tick after the cull
// sees the pane gone; it must drop the handoff, not force it at once.
func TestThrottlePendingHandoffOfACulledParkedRunIsDroppedNotForced(t *testing.T) {
	for name, park := range parkStates {
		t.Run(name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			asked := w.clock.now
			cullParked(t, w, pane, park)

			// Requested just now, grace 120s: not due, so only paneGone could force it.
			report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 120,
				Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: asked}}}), nil)

			assertKeptForAPerson(t, w, led, headlessBead)
			want := []string{headlessBead + "|" + headlessBead + "|" + handoffDroppedParked}
			if !slices.Equal(led.dropped, want) {
				t.Errorf("dropped = %v, want %v", led.dropped, want)
			}
			if countKind(report, HandoffDroppedKind) != 1 || countKind(report, HandoffForcedKind) != 0 {
				t.Errorf("actions = %v", report.Actions)
			}
		})
	}
}

// Case (1): a rotation between the cull and the tick that marks the run lost asks for its
// handoff. The run has no pane to ask; it must be skipped, not journaled and forced at once.
func TestThrottleHandoffTargetThatIsCulledButNotLostIsSkipped(t *testing.T) {
	for name, park := range parkStates {
		t.Run(name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			cullParked(t, w, pane, park)

			report := w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, GraceSeconds: 120, Halted: true,
				RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), nil)

			assertKeptForAPerson(t, w, led, headlessBead)
			if len(led.requested) != 0 {
				t.Errorf("journaled a request for a parked run: %v", led.requested)
			}
			if countKind(report, HandoffSkippedKind) != 1 || countKind(report, HandoffRequestedKind) != 0 {
				t.Errorf("actions = %v", report.Actions)
			}
		})
	}
}

// Case (3), and the window before park runs: a parked run whose pane is still present. The
// phase is called directly, before park could cull, so the pane is in this fleet's worker tab
// and a forced handoff would close it and archive the run. A due pending handoff is dropped and
// a fresh target is not typed into.
func TestThrottleParkedRunWithAPresentPaneIsNeitherForcedNorAsked(t *testing.T) {
	for name, park := range parkStates {
		t.Run(name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			asked := w.clock.now
			park(w, headlessBead)
			w.advance(10 * time.Minute) // well past the grace: due on time alone
			_, owned, err := w.S.boards(w.S.fleet(headlessDomain))
			if err != nil {
				t.Fatal(err)
			}
			snap, _ := w.S.Mux.Snapshot()
			w.Zellij.Written = nil
			report := &TickReport{}
			orders := throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, GraceSeconds: 60, Halted: true,
				Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: asked}},
				// The same run as a target too: applyThrottle skips targets already pending, so
				// this one only proves the pending path; the target path is the subtest below.
				RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}})
			if err := w.S.applyThrottle(owned, snap, paneTabs(w, pane), nil, orders, report); err != nil {
				t.Fatal(err)
			}
			assertKeptForAPerson(t, w, led, headlessBead)
			if _, still := w.Zellij.Pane(pane); !still {
				t.Error("the throttle closed a parked run's pane")
			}
			if len(led.dropped) != 1 || countKind(*report, HandoffDroppedKind) != 1 {
				t.Errorf("dropped = %v actions = %v", led.dropped, report.Actions)
			}

			report = &TickReport{}
			orders = throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, GraceSeconds: 60, Halted: true,
				RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}})
			if err := w.S.applyThrottle(owned, snap, paneTabs(w, pane), nil, orders, report); err != nil {
				t.Fatal(err)
			}
			if len(w.Zellij.Written) != 0 || len(led.requested) != 0 {
				t.Errorf("asked a parked run: typed %v, requested %v", w.Zellij.Written, led.requested)
			}
			if countKind(*report, HandoffSkippedKind) != 1 {
				t.Errorf("actions = %v", report.Actions)
			}
			assertKeptForAPerson(t, w, led, headlessBead)
		})
	}
}

// Case (3) through a refused cull: park keeps the home pane, so the run is never lost. A due
// pending handoff is dropped, and the run is not listed as a stuck handoff tick after tick.
func TestThrottlePendingHandoffOfAParkedHomePaneRunIsDropped(t *testing.T) {
	w := newWorld(t)
	led := &fakeHandoffs{}
	w.S.Handoffs = led
	paneID := parkRun(t, w)
	asked := w.clock.now
	parkExhaust(w)
	w.advance(10 * time.Minute)
	ctx := &FleetContext{Domain: worldDomain, TabBase: worldHomeTabName, HomePaneID: &paneID,
		Throttle: &ThrottleOrders{Level: "halted", Pct: 97, GraceSeconds: 60, Halted: true,
			Pending: []throttle.PendingHandoff{{RunID: "tevel-a1", BeadID: "tevel-a1", RequestedAt: asked}}}}

	report := w.tickAs(ctx, nil)

	if _, still := w.Zellij.Pane(paneID); !still {
		t.Fatal("fixture: the home pane was closed")
	}
	if w.run("tevel-a1").Lost {
		t.Fatal("fixture: a refused cull must leave the run not lost")
	}
	assertKeptForAPerson(t, w, led, "tevel-a1")
	if len(report.StuckHandoffs) != 0 {
		t.Errorf("listed a parked run as a stuck handoff: %v", report.StuckHandoffs)
	}
	if len(led.dropped) != 1 || countKind(report, HandoffDroppedKind) != 1 {
		t.Errorf("dropped = %v actions = %v", led.dropped, report.Actions)
	}
}

// A handoff already stuck on the home pane when its run is parked: the drop retracts the
// latch, so `shachar status` does not keep showing a handoff that no longer exists.
func TestThrottleDroppingAParkedRunsStuckHandoffRetractsTheLatch(t *testing.T) {
	w := newWorld(t)
	led := &fakeHandoffs{}
	w.S.Handoffs = led
	paneID := parkRun(t, w)
	asked := w.clock.now
	w.advance(10 * time.Minute)
	ctx := &FleetContext{Domain: worldDomain, TabBase: worldHomeTabName, HomePaneID: &paneID,
		Throttle: &ThrottleOrders{Level: "halted", Pct: 97, GraceSeconds: 60, Halted: true,
			Pending: []throttle.PendingHandoff{{RunID: "tevel-a1", BeadID: "tevel-a1", RequestedAt: asked}}}}
	if report := w.tickAs(ctx, nil); len(report.StuckHandoffs) != 1 || !w.run("tevel-a1").HandoffStuck {
		t.Fatalf("fixture: the handoff must be stuck on the home pane first: %v", report.StuckHandoffs)
	}

	parkExhaust(w)
	w.tickAs(ctx, nil)

	if w.run("tevel-a1").HandoffStuck {
		t.Error("the stuck latch outlived the dropped handoff")
	}
	unstuck := findEvent(w.journal("tevel-a1"), events.RunHandoffUnstuck)
	if unstuck == nil || unstuck.Data["reason"] != unstuckParked {
		t.Errorf("run.handoff_unstuck = %+v, want reason %q", unstuck, unstuckParked)
	}
	assertKeptForAPerson(t, w, led, "tevel-a1")
	if len(led.dropped) != 1 {
		t.Errorf("dropped = %v", led.dropped)
	}
}
