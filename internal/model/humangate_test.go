package model

import (
	"maps"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

const (
	gateT1 = "2026-07-28T13:00:00Z"
	gateT2 = "2026-07-28T14:00:00Z"
)

func gateParked(ts string, gate any) events.Event {
	data := d{"label": "needs-human"}
	if gate != nil {
		data["human_gate"] = gate
	}
	return tsEvt(events.RunParked, events.ActorScheduler, ts, data)
}

func gateAlerted(at string) events.Event {
	return evt(events.RunHumanAlerted, d{"parked_at": at, "channel": "home_pane"})
}

func gateCommented(id, at string) events.Event {
	return evt(events.RunBlockerCommented, d{"blocker_id": id, "parked_at": at})
}

func gateReplay(recs ...events.Event) RunState {
	return Replay("tevel-a1", append(parkedBase(), recs...))
}

// gateEq compares two gates field by field; nil equals only nil.
func gateEq(a, b *HumanGate) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Kind == b.Kind && a.Action == b.Action && slices.Equal(a.Blockers, b.Blockers)
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Human-gated park episode events
func TestHumanGateFoldsKindActionBlockers(t *testing.T) {
	kinds := []string{"needs-spec", "excluded-label", "outside-focus", "exhausted", "unnamed-block", "strand"}
	for _, k := range kinds {
		s := gateReplay(gateParked(gateT1, d{"kind": k, "action": "a", "blockers": []any{"b1", "b2"}}))
		want := &HumanGate{Kind: k, Action: "a", Blockers: []string{"b1", "b2"}}
		if !gateEq(s.HumanGate, want) {
			t.Errorf("kind %s: got %+v", k, s.HumanGate)
		}
	}
	for name, tc := range map[string]struct {
		gate any
		want *HumanGate
	}{
		"unknown kind":   {d{"kind": "bogus"}, &HumanGate{}},
		"missing kind":   {d{"action": "x"}, &HumanGate{Action: "x"}},
		"not an object":  {"x", nil},
		"bad blockers":   {d{"blockers": []any{1, "b1", ""}}, &HumanGate{Blockers: []string{"b1"}}},
		"non-string act": {d{"kind": "strand", "action": 3}, &HumanGate{Kind: "strand"}},
	} {
		got := gateReplay(gateParked(gateT1, tc.gate)).HumanGate
		if !gateEq(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Human-gated park episode events
func TestHumanGateAlertedMatchingEpisode(t *testing.T) {
	s := gateReplay(gateParked(gateT1, d{"kind": "strand"}))
	if !s.HumanAlertPending() {
		t.Fatal("want pending before alert")
	}
	s = Replay("tevel-a1", append(parkedBase(), gateParked(gateT1, d{"kind": "strand"}), gateAlerted(gateT1)))
	if s.HumanAlertedAt != gateT1 || s.HumanAlertPending() {
		t.Fatalf("got %+v", s)
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Human-gated park episode events
func TestHumanGateAlertedStaleParkedAtIgnored(t *testing.T) {
	for _, at := range []string{gateT2, ""} {
		s := gateReplay(gateParked(gateT1, d{"kind": "strand"}), gateAlerted(at))
		if s.HumanAlertedAt != "" || !s.HumanAlertPending() {
			t.Errorf("parked_at %q: got %+v", at, s)
		}
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Human-gated park episode events
func TestHumanGateBlockerCommentedAccumulates(t *testing.T) {
	s := gateReplay(gateParked(gateT1, d{"blockers": []any{"b1", "b2"}}), gateCommented("b1", gateT1), gateCommented("b2", gateT1))
	if !s.BlockerWasCommented("b1") || !s.BlockerWasCommented("b2") || s.BlockerWasCommented("b3") {
		t.Fatalf("got %v", s.BlockerCommented)
	}
}

func TestHumanGateBlockerCommentedStaleIgnored(t *testing.T) {
	s := gateReplay(gateParked(gateT1, d{}), gateCommented("b1", gateT2), gateCommented("", gateT1))
	if s.BlockerCommented != nil {
		t.Fatalf("got %v", s.BlockerCommented)
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Human-gated park episode events
func TestHumanGateUnparkedClearsAll(t *testing.T) {
	s := gateReplay(gateParked(gateT1, d{"kind": "strand"}), gateAlerted(gateT1), gateCommented("b1", gateT1),
		evt(events.RunUnparked, d{"label": "needs-human"}))
	if s.HumanGate != nil || s.HumanAlertedAt != "" || s.BlockerCommented != nil {
		t.Fatalf("got %+v", s)
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Human-gated park episode events
func TestHumanGateNewEpisodeResetsAlertAndComments(t *testing.T) {
	s := gateReplay(gateParked(gateT1, d{"kind": "strand"}), gateAlerted(gateT1), gateCommented("b1", gateT1),
		gateParked(gateT2, d{"kind": "strand"}))
	if s.HumanAlertedAt != "" || s.BlockerCommented != nil || !s.HumanAlertPending() {
		t.Fatalf("got %+v", s)
	}
	// same-TS re-park is not a new episode
	s = gateReplay(gateParked(gateT1, d{"kind": "strand"}), gateAlerted(gateT1), gateCommented("b1", gateT1),
		gateParked(gateT1, d{"kind": "exhausted"}))
	if s.HumanAlertedAt != gateT1 || !s.BlockerWasCommented("b1") || s.HumanGate.Kind != "exhausted" {
		t.Fatalf("same-TS re-park: got %+v", s)
	}
}

func TestHumanGateReplayIsIdempotent(t *testing.T) {
	journal := append(parkedBase(), gateParked(gateT1, d{"kind": "strand"}), gateAlerted(gateT1), gateCommented("b1", gateT1))
	once := Replay("tevel-a1", journal)
	twice := Replay("tevel-a1", append(slices.Clone(journal), journal[3:]...))
	if twice.HumanAlertPending() || !maps.Equal(once.BlockerCommented, twice.BlockerCommented) {
		t.Fatalf("once %+v twice %+v", once, twice)
	}
}

func TestHumanGateCommentedIsCopyOnWrite(t *testing.T) {
	s := gateReplay(gateParked(gateT1, d{}), gateCommented("b1", gateT1))
	_ = foldRunBlockerCommented(s, evt(events.RunBlockerCommented, nil), d{"blocker_id": "b2", "parked_at": gateT1}, nil)
	if len(s.BlockerCommented) != 1 || s.BlockerCommented["b2"] {
		t.Fatalf("original mutated: %v", s.BlockerCommented)
	}
}

func TestHumanGateEventsIgnoredWhenNotFlagged(t *testing.T) {
	s := gateReplay(gateAlerted(gateT1), gateCommented("b1", gateT1))
	if s.HumanAlertedAt != "" || s.BlockerCommented != nil {
		t.Fatalf("got %+v", s)
	}
}

func TestHumanGateParkEpisodeKeepsRebaseConflicted(t *testing.T) {
	s := gateReplay(evt(events.RunRebaseConflicted, d{}), gateParked(gateT1, d{"kind": "needs-spec", "blockers": []any{"b1"}}),
		gateAlerted(gateT1), gateCommented("b1", gateT1))
	if !s.RebaseConflicted || s.HumanGate == nil || s.HumanAlertedAt != gateT1 || !s.BlockerWasCommented("b1") || s.HumanAlertPending() {
		t.Fatalf("got %+v", s)
	}
}

func TestHumanGateNotGatedParkIsInert(t *testing.T) {
	s := gateReplay(gateParked(gateT1, nil))
	if s.HumanGate != nil || s.HumanAlertPending() {
		t.Fatalf("got %+v", s)
	}
}

func TestHumanGateReparkWithoutGateClearsGate(t *testing.T) {
	s := gateReplay(gateParked(gateT1, d{"kind": "strand"}), gateParked(gateT2, nil))
	if s.HumanGate != nil || s.HumanAlertPending() {
		t.Fatalf("got %+v", s)
	}
}

func TestHumanGateGuardIsolatedFromParkFlagged(t *testing.T) {
	state := RunState{ParkFlagged: false, ParkedAt: gateT1, HumanGate: &HumanGate{Kind: "strand"}}
	got := foldRunHumanAlerted(state, events.Event{}, d{"parked_at": gateT1}, nil)
	if got.HumanAlertedAt != "" {
		t.Fatalf("alerted folded while unflagged: %+v", got)
	}
	got = foldRunBlockerCommented(state, events.Event{}, d{"parked_at": gateT1, "blocker_id": "b1"}, nil)
	if got.BlockerCommented != nil {
		t.Fatalf("comment folded while unflagged: %+v", got)
	}
}

func TestHumanGateBlockerCommentedEmptyParkedAtIgnored(t *testing.T) {
	s := gateReplay(gateParked(gateT1, d{"kind": "strand"}), gateCommented("b1", ""))
	if s.BlockerCommented != nil || s.BlockerWasCommented("b1") {
		t.Fatalf("got %+v", s)
	}
}
