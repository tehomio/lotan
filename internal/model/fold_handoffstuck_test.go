package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func stuckCleared(t *testing.T, s RunState, why string) {
	t.Helper()
	if s.HandoffStuck || s.HandoffStuckKind != "" || s.HandoffStuckReason != "" || s.HandoffStuckAt != "" {
		t.Errorf("%s: handoff-stuck latch not cleared: %+v", why, s)
	}
}

func TestHandoffStuckFoldsKindReasonAndAt(t *testing.T) {
	s := Replay("tevel-a1", []events.Event{
		evt(events.RunHandoffStuck, d{"kind": "not-worker-pane", "reason": "r", "pane_id": "p", "tab": "t"}),
	})
	if !s.HandoffStuck || s.HandoffStuckKind != "not-worker-pane" || s.HandoffStuckReason != "r" || s.HandoffStuckAt != foldTS {
		t.Fatalf("got %+v", s)
	}
}

func TestSecondHandoffStuckKeepsReasonTakesKind(t *testing.T) {
	s := Replay("tevel-a1", []events.Event{
		evt(events.RunHandoffStuck, d{"kind": "not-worker-pane", "reason": "r"}),
		evt(events.RunHandoffStuck, d{"kind": "home-pane"}),
	})
	if s.HandoffStuckKind != "home-pane" || s.HandoffStuckReason != "r" {
		t.Fatalf("got kind %q reason %q", s.HandoffStuckKind, s.HandoffStuckReason)
	}
}

func TestHandoffUnstuckClearsAll(t *testing.T) {
	s := Replay("tevel-a1", []events.Event{
		evt(events.RunHandoffStuck, d{"kind": "home-pane", "reason": "r"}),
		evt(events.RunHandoffUnstuck, d{"reason": "gone"}),
	})
	stuckCleared(t, s, "unstuck")
}

func TestHandoffStuckResetsWhereStalledDoes(t *testing.T) {
	for _, name := range []string{events.RunLost, events.RunRevived, events.RunAdopted} {
		s := Replay("tevel-a1", []events.Event{
			evt(events.RunHandoffStuck, d{"kind": "home-pane", "reason": "r"}),
			evt(name, d{"pane_id": "terminal_1"}),
		})
		stuckCleared(t, s, name)
	}
}

func TestHandoffStuckSurvivesUnstalledAndMemoryRecovered(t *testing.T) {
	for _, name := range []string{events.RunUnstalled, events.RunMemoryRecovered} {
		s := Replay("tevel-a1", []events.Event{
			evt(events.RunHandoffStuck, d{"kind": "home-pane", "reason": "r"}),
			evt(name, nil),
		})
		if !s.HandoffStuck || s.HandoffStuckKind != "home-pane" || s.HandoffStuckReason != "r" {
			t.Errorf("%s cleared the latch: %+v", name, s)
		}
	}
}

func TestHandoffStuckRunsListsOnlyActiveStuckRuns(t *testing.T) {
	live := RunState{RunID: "tevel-a1", Lifecycle: LifecycleRunning, HandoffStuck: true}
	clean := RunState{RunID: "tevel-a2", Lifecycle: LifecycleRunning}
	reaped := RunState{RunID: "tevel-a3", Lifecycle: LifecycleReleased, HandoffStuck: true}
	queued := RunState{RunID: "tevel-a4", Lifecycle: LifecycleArchived, HandoffStuck: true}
	b := Board{Runs: boardRuns(live, clean, reaped, queued)}
	got := boardRunIDs(b.HandoffStuckRuns())
	if len(got) != 1 || got[0] != "tevel-a1" {
		t.Fatalf("HandoffStuckRuns = %v, want [tevel-a1]", got)
	}
}

func TestHandoffStuckEventsAreNotWorkerEvidence(t *testing.T) {
	s := Replay("tevel-a1", []events.Event{
		evt(events.RunHandoffStuck, d{"kind": "home-pane"}),
		evt(events.RunHandoffUnstuck, d{"reason": "x"}),
	})
	if s.WorkerStarted || s.LastWorkerEventTS != "" {
		t.Fatalf("scheduler handoff events counted as worker evidence: %+v", s)
	}
}
