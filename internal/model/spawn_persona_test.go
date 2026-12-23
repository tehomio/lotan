package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// TestSpawnPersonaKeysFold proves the run.spawned persona, model,
// persona_source, fallback_reason and effort keys are journal-only, in both
// generations (label/fallback with fallback_reason, and orchestrator): a
// journal that carries them folds to the same RunState as one that does not.
//
// @spec-ref: openspec/specs/lotan/journal/spec.md#Spawn records the pane persona and model
func TestSpawnPersonaKeysFold(t *testing.T) {
	plain := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "x"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "w1", "spawn_env": true}),
	}
	for name, keys := range map[string]d{
		"label":        {"persona": "senior-engineer", "model": "anthropic/m", "persona_source": "label", "effort": "high"},
		"fallback":     {"persona": "mid-engineer", "model": "anthropic/m", "persona_source": "fallback", "fallback_reason": "unbound", "effort": "high"},
		"orchestrator": {"persona": "build-orchestrator", "model": "anthropic/m", "persona_source": "orchestrator", "effort": "medium"},
	} {
		data := d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "w1", "spawn_env": true}
		for k, v := range keys {
			data[k] = v
		}
		with := []events.Event{plain[0], evt(events.RunSpawned, data)}
		a, b := Replay("tevel-a1", plain), Replay("tevel-a1", with)
		if diff := runStateDiff(a, b); len(diff) != 0 {
			t.Errorf("%s: persona keys changed the fold: %v", name, diff)
		}
	}
}
