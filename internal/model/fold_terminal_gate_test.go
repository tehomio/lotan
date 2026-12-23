package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// @spec-ref: openspec/specs/lotan/journal/spec.md#Additive run data keys
func TestLifecycleTerminalGateFoldsFromTheClaim(t *testing.T) {
	claim := func(data d) RunState {
		data["bead"] = "tevel-a1"
		return Replay("tevel-a1", []events.Event{evt(events.RunClaimed, data)})
	}
	if got := claim(d{events.RunClaimedTerminalGateKey: "ready-pr"}).TerminalGate; got != "ready-pr" {
		t.Errorf("TerminalGate = %q, want ready-pr", got)
	}
	if got := claim(d{}).TerminalGate; got != "" {
		t.Errorf("a legacy claim folded TerminalGate = %q, want empty", got)
	}
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", events.RunClaimedTerminalGateKey: "commit"}),
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
	})
	if state.TerminalGate != "" {
		t.Errorf("a later claim without the key kept TerminalGate = %q", state.TerminalGate)
	}
}
