package model

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// NOTE: adding RunState.Tier added one `pass[N].tier str ""` line per pass to
// the corpus goldens under testdata/golden (RunState is projected by
// reflection). The goldens were regenerated once, operator-approved; that was
// the only change, so key-less journals fold exactly as before.

// tierJournal is a claimed run that spawns with the given run.spawned payload
// and then replays the extra records.
func tierJournal(spawn d, more ...events.Event) []events.Event {
	all := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, spawn),
	}
	return append(all, more...)
}

func spawnPayload(extra d) d {
	payload := d{"pane_id": "t1", "spawn": "w1", "provider": "anthropic", "cross_family": true}
	for k, v := range extra {
		payload[k] = v
	}
	return payload
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Tier on run.spawned
func TestSpawnedTierFoldsIntoRunState(t *testing.T) {
	state := Replay("tevel-a1", tierJournal(spawnPayload(d{events.RunSpawnedTierKey: "capable"})))
	if state.Tier != "capable" {
		t.Errorf("Tier = %q, want capable", state.Tier)
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Tier on run.spawned
func TestSpawnedWithoutTierLeavesTierEmptyAndChangesNothingElse(t *testing.T) {
	without := Replay("tevel-a1", tierJournal(spawnPayload(nil)))
	if without.Tier != "" {
		t.Errorf("Tier = %q for a run.spawned without the key, want empty", without.Tier)
	}

	with := Replay("tevel-a1", tierJournal(spawnPayload(d{events.RunSpawnedTierKey: "capable"})))
	if diverged := runStateDiff(without, with); !reflect.DeepEqual(diverged, []string{"Tier"}) {
		t.Errorf("the tier key moved %v, want only Tier", diverged)
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Tier on run.spawned
func TestReviveWithoutTierKeepsTheSpawnedTier(t *testing.T) {
	state := Replay("tevel-a1", tierJournal(
		spawnPayload(d{events.RunSpawnedTierKey: "frontier"}),
		evt(events.RunRevived, d{"pane_id": "t2", "spawn": "w2", "provider": "anthropic"}),
	))
	if state.Tier != "frontier" {
		t.Errorf("Tier = %q after a revive without tier, want frontier", state.Tier)
	}
}

func TestReviveNeverChangesTheTier(t *testing.T) {
	state := Replay("tevel-a1", tierJournal(
		spawnPayload(d{events.RunSpawnedTierKey: "frontier"}),
		evt(events.RunRevived, d{"pane_id": "t2", "spawn": "w2", events.RunSpawnedTierKey: "balanced"}),
	))
	if state.Tier != "frontier" {
		t.Errorf("Tier = %q after a revive carrying balanced, want frontier", state.Tier)
	}
}

func TestNonStringTierIsIgnored(t *testing.T) {
	for name, value := range map[string]any{"number": 3, "bool": true, "list": []any{"frontier"}, "null": nil} {
		state := Replay("tevel-a1", tierJournal(spawnPayload(d{events.RunSpawnedTierKey: value})))
		if state.Tier != "" {
			t.Errorf("%s: Tier = %q, want empty", name, state.Tier)
		}
	}
}

// A released run can be spawned again under the same run id; a persona with no
// tier then must not inherit the previous spawn's.
//
// @spec-ref: openspec/specs/lotan/journal/spec.md#Tier on run.spawned
func TestRespawnWithoutTierDoesNotInheritThePreviousTier(t *testing.T) {
	state := Replay("tevel-a1", tierJournal(
		spawnPayload(d{events.RunSpawnedTierKey: "frontier"}),
		evt(events.RunReleased, d{}),
		evt(events.RunSpawned, spawnPayload(nil)),
	))
	if state.Tier != "" {
		t.Errorf("Tier = %q after a respawn without the key, want empty", state.Tier)
	}
}
