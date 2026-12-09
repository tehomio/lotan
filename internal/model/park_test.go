package model

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func parkedBase() []events.Event {
	return []events.Event{
		evt(events.RunClaimed, d{}),
		evt(events.RunSpawned, d{"pane_id": "terminal_1"}),
		evt(events.RunBlocked, d{"blocked_by": []any{"x"}}),
	}
}

func TestRunParkedFoldsFlagLabelAndTimestamp(t *testing.T) {
	recs := append(parkedBase(), tsEvt(events.RunParked, events.ActorScheduler, "2026-07-28T13:00:00Z", d{"label": "needs-human"}))
	s := Replay("tevel-a1", recs)
	if !s.ParkFlagged || s.ParkLabel != "needs-human" || s.ParkedAt != "2026-07-28T13:00:00Z" {
		t.Fatalf("got %+v", s)
	}
	s = Replay("tevel-a1", append(recs, evt(events.RunUnparked, d{"label": "needs-human"})))
	if s.ParkFlagged || s.ParkLabel != "" || s.ParkedAt != "" {
		t.Fatalf("unparked did not clear: %+v", s)
	}
}

func TestRunParkedWithoutLabelStillFlags(t *testing.T) {
	for name, data := range map[string]d{"empty": {"label": ""}, "absent": {}} {
		s := Replay("tevel-a1", append(parkedBase(), evt(events.RunParked, data)))
		if !s.ParkFlagged || s.ParkLabel != "" {
			t.Errorf("%s: got %+v", name, s)
		}
	}
}

func TestParkFieldsSurviveLostRevivedUnblockedResumed(t *testing.T) {
	for _, name := range []string{events.RunLost, events.RunRevived, events.RunUnblocked, events.RunResumed} {
		recs := append(parkedBase(), evt(events.RunParked, d{"label": "needs-human", "label_pending": true}), evt(name, d{"pane_id": "terminal_2"}))
		s := Replay("tevel-a1", recs)
		if !s.ParkFlagged || s.ParkLabel != "needs-human" || !s.ParkLabelPending {
			t.Errorf("%s changed park fields: %+v", name, s)
		}
	}
}

func TestParkedAndHoldsSlotTable(t *testing.T) {
	for _, tc := range []struct {
		name         string
		run          RunState
		parked, hold bool
	}{
		{"running blocked", RunState{Lifecycle: LifecycleRunning, Blocked: true}, false, true},
		{"lost blocked", RunState{Lifecycle: LifecycleRunning, Lost: true, Blocked: true}, true, false},
		{"lost exhausted", RunState{Lifecycle: LifecycleRunning, Lost: true, Exhausted: true}, true, false},
		{"lost plain", RunState{Lifecycle: LifecycleRunning, Lost: true}, false, true},
		{"released lost blocked", RunState{Lifecycle: LifecycleReleased, Lost: true, Blocked: true}, false, false},
		{"archived lost blocked", RunState{Lifecycle: LifecycleArchived, Lost: true, Blocked: true}, false, false},
	} {
		if got := tc.run.Parked(); got != tc.parked {
			t.Errorf("%s: Parked = %v, want %v", tc.name, got, tc.parked)
		}
		if got := tc.run.HoldsSlot(); got != tc.hold {
			t.Errorf("%s: HoldsSlot = %v, want %v", tc.name, got, tc.hold)
		}
		if tc.run.Parked() != (tc.run.Active() && tc.run.Lost && tc.run.BlockedOrExhausted()) {
			t.Errorf("%s: Parked != Active && Lost && BlockedOrExhausted", tc.name)
		}
		if tc.run.HoldsSlot() != (tc.run.Active() && !tc.run.Parked()) {
			t.Errorf("%s: HoldsSlot != Active && !Parked", tc.name)
		}
	}
}

func TestSlotHoldersExcludesOnlyParkedRuns(t *testing.T) {
	b := Board{Runs: boardRuns(
		RunState{RunID: "a-running", Lifecycle: LifecycleRunning},
		RunState{RunID: "b-lost", Lifecycle: LifecycleRunning, Lost: true},
		RunState{RunID: "c-lostblocked", Lifecycle: LifecycleRunning, Lost: true, Blocked: true},
		RunState{RunID: "d-lostexhausted", Lifecycle: LifecycleRunning, Lost: true, Exhausted: true},
		RunState{RunID: "e-runblocked", Lifecycle: LifecycleRunning, Blocked: true},
		RunState{RunID: "f-released", Lifecycle: LifecycleReleased},
	)}
	var got []string
	for _, r := range b.SlotHolders() {
		got = append(got, r.RunID)
	}
	if want := []string{"a-running", "b-lost", "e-runblocked"}; !slices.Equal(got, want) {
		t.Fatalf("SlotHolders = %v, want %v", got, want)
	}
}

func TestParkLabelPendingFoldsOnlyWithTheFlagAndALabel(t *testing.T) {
	for name, tc := range map[string]struct {
		data d
		want bool
	}{
		"pending with label":    {d{"label": "needs-human", "label_pending": true}, true},
		"pending without label": {d{"label": "", "label_pending": true}, false},
		"legacy, flag absent":   {d{"label": "needs-human"}, false},
	} {
		s := Replay("tevel-a1", append(parkedBase(), evt(events.RunParked, tc.data)))
		if s.ParkLabelPending != tc.want {
			t.Errorf("%s: ParkLabelPending = %v, want %v", name, s.ParkLabelPending, tc.want)
		}
	}
}

func TestRunParkLabeledConfirmsThePendingLabel(t *testing.T) {
	recs := append(parkedBase(), evt(events.RunParked, d{"label": "needs-human", "label_pending": true}))
	s := Replay("tevel-a1", append(recs, evt(events.RunParkLabeled, d{"label": "needs-human"})))
	if s.ParkLabelPending || !s.ParkFlagged || s.ParkLabel != "needs-human" {
		t.Fatalf("park_labeled: %+v", s)
	}
	s = Replay("tevel-a1", append(parkedBase(), evt(events.RunParkLabeled, d{"label": "needs-human"})))
	if s.ParkFlagged || s.ParkLabel != "" || s.ParkLabelPending || s.ParkedAt != "" {
		t.Fatalf("park_labeled outside an episode folded something: %+v", s)
	}
	s = Replay("tevel-a1", append(recs, evt(events.RunUnparked, d{"label": "needs-human"})))
	if s.ParkLabelPending {
		t.Fatalf("unparked left the label pending: %+v", s)
	}
}

func TestParkLabelPendingAcrossTwoEpisodes(t *testing.T) {
	parked := evt(events.RunParked, d{"label": "needs-human", "label_pending": true})
	labeled := evt(events.RunParkLabeled, d{"label": "needs-human"})
	unparked := evt(events.RunUnparked, d{"label": "needs-human"})
	recs := append(parkedBase(), parked, labeled)
	if s := Replay("tevel-a1", recs); s.ParkLabelPending || !s.ParkFlagged {
		t.Fatalf("after park_labeled: %+v", s)
	}
	recs = append(recs, unparked)
	if s := Replay("tevel-a1", recs); s.ParkFlagged || s.ParkLabelPending || s.ParkLabel != "" {
		t.Fatalf("after unparked: %+v", s)
	}
	s := Replay("tevel-a1", append(recs, parked))
	if !s.ParkFlagged || s.ParkLabel != "needs-human" || !s.ParkLabelPending {
		t.Fatalf("second episode: %+v", s)
	}
}

func TestBlockedOrExhaustedTable(t *testing.T) {
	for name, tc := range map[string]struct {
		run  RunState
		want bool
	}{
		"plain":            {RunState{}, false},
		"blocked":          {RunState{Blocked: true}, true},
		"exhausted":        {RunState{Exhausted: true}, true},
		"both":             {RunState{Blocked: true, Exhausted: true}, true},
		"released blocked": {RunState{Lifecycle: LifecycleReleased, Blocked: true}, true},
	} {
		if got := tc.run.BlockedOrExhausted(); got != tc.want {
			t.Errorf("%s: BlockedOrExhausted = %v, want %v", name, got, tc.want)
		}
	}
}
