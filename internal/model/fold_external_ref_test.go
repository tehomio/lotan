package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// @spec-ref: openspec/specs/lotan/journal/spec.md#Additive run data keys
func TestExternalRefFoldsFromTheClaim(t *testing.T) {
	claim := func(data d) RunState {
		data["bead"] = "tevel-a1"
		return Replay("tevel-a1", []events.Event{evt(events.RunClaimed, data)})
	}
	if got := claim(d{events.RunClaimedExternalRefKey: "PROJ-123"}).ExternalRef; got != "PROJ-123" {
		t.Errorf("ExternalRef = %q, want PROJ-123", got)
	}
	if got := claim(d{}).ExternalRef; got != "" {
		t.Errorf("a legacy claim folded ExternalRef = %q, want empty", got)
	}
}
