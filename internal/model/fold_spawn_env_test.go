package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func spawnEnvOf(records ...events.Event) bool {
	all := append([]events.Event{evt(events.RunClaimed, d{"bead": "tevel-a1"})}, records...)
	return Replay("tevel-a1", all).SpawnEnv
}

func TestSpawnEnvFoldsOnlyFromStrictTrue(t *testing.T) {
	cases := map[string]struct {
		data d
		want bool
	}{
		"true":     {d{"pane_id": "t1", "spawn": "w1", "spawn_env": true}, true},
		"absent":   {d{"pane_id": "t1", "spawn": "w1"}, false},
		"false":    {d{"pane_id": "t1", "spawn": "w1", "spawn_env": false}, false},
		"string":   {d{"pane_id": "t1", "spawn": "w1", "spawn_env": "true"}, false},
		"one":      {d{"pane_id": "t1", "spawn": "w1", "spawn_env": 1}, false},
		"no-token": {d{"pane_id": "t1", "spawn_env": true}, false},
	}
	for name, c := range cases {
		if got := spawnEnvOf(evt(events.RunSpawned, c.data)); got != c.want {
			t.Errorf("%s: SpawnEnv = %v, want %v", name, got, c.want)
		}
	}
}

func TestReviveSetsSpawnEnvAfresh(t *testing.T) {
	marked := d{"pane_id": "t2", "spawn": "w2", "spawn_env": true}
	legacy := d{"pane_id": "t2", "spawn": "w2"}
	if spawnEnvOf(
		evt(events.RunSpawned, d{"pane_id": "t1", "spawn": "w1", "spawn_env": true}),
		evt(events.RunRevived, legacy)) {
		t.Error("legacy revive after marked spawn kept SpawnEnv")
	}
	if !spawnEnvOf(
		evt(events.RunSpawned, d{"pane_id": "t1", "spawn": "w1"}),
		evt(events.RunRevived, marked)) {
		t.Error("marked revive after legacy spawn lost SpawnEnv")
	}
}

func TestAdoptionKeepsSpawnEnvOnlyForTheSameWrapper(t *testing.T) {
	spawn := evt(events.RunSpawned, d{"pane_id": "t1", "spawn": "w1", "spawn_env": true})
	// Moved to another pane (which this journal re-launched into), then back.
	other := evt(events.RunSpawned, d{"pane_id": "t2", "spawn": "w2"})
	if !spawnEnvOf(spawn, evt(events.RunAdopted, d{"pane_id": "t1"})) {
		t.Error("same-pane adoption dropped SpawnEnv")
	}
	if spawnEnvOf(spawn, evt(events.RunAdopted, d{"pane_id": "t9"})) {
		t.Error("adoption of an unknown pane kept SpawnEnv")
	}
	if spawnEnvOf(spawn, other, evt(events.RunAdopted, d{"pane_id": "t1"})) {
		t.Error("adoption of a different wrapper's pane kept SpawnEnv")
	}
}

func TestALegacyJournalFoldsIdenticallyExceptSpawnEnv(t *testing.T) {
	legacy := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "x"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "w1"}),
		evt(events.RunAdopted, d{"pane_id": "terminal_11"}),
	}
	marked := append([]events.Event{}, legacy...)
	marked[1] = evt(events.RunSpawned, d{"pane_id": "terminal_11", "tab_id": 5, "spawn": "w1", "spawn_env": true})
	a, b := Replay("tevel-a1", legacy), Replay("tevel-a1", marked)
	if a.SpawnEnv {
		t.Fatal("legacy journal folded SpawnEnv=true")
	}
	b.SpawnEnv = false
	if diff := runStateDiff(a, b); len(diff) != 0 {
		t.Errorf("states differ beyond SpawnEnv: %v", diff)
	}
}

func providerOf(records ...events.Event) RunState { return Replay("tevel-a1", records) }

// @spec-ref: openspec/specs/lotan/journal/spec.md#Spawn records the pane provider and review family
func TestProviderFoldsFromFreshProcessOnly(t *testing.T) {
	spawn := evt(events.RunSpawned, d{"pane_id": "t1", "spawn": "w1", "provider": "openai-codex", "cross_family": true})
	got := providerOf(spawn)
	if got.Provider != "openai-codex" || !got.CrossFamily || got.EffectiveProvider() != "openai-codex" {
		t.Errorf("spawn: %q %v", got.Provider, got.CrossFamily)
	}
	got = providerOf(spawn, evt(events.RunAdopted, d{"pane_id": "t1"}))
	if got.Provider != "openai-codex" || !got.CrossFamily {
		t.Error("adoption changed provider/cross_family")
	}
	got = providerOf(spawn, evt(events.RunRevived, d{"pane_id": "t2", "spawn": "w2", "provider": 5, "cross_family": "true"}))
	if got.Provider != "5" || got.CrossFamily {
		t.Errorf("revive: %q %v", got.Provider, got.CrossFamily)
	}
	got = providerOf(evt(events.RunSpawned, d{"pane_id": "t1", "spawn": "w1"}))
	if got.Provider != "" || got.EffectiveProvider() != events.ProviderAnthropic {
		t.Errorf("legacy: %q", got.Provider)
	}
}

func agyFallbackOf(records ...events.Event) bool {
	all := append([]events.Event{evt(events.RunClaimed, d{"bead": "tevel-a1"})}, records...)
	return Replay("tevel-a1", all).AgyFallback
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Fallback lifecycle events and spawn marker
func TestAgyFallbackFoldsFromSpawnAndRevive(t *testing.T) {
	on := d{"pane_id": "t1", "spawn": "w1", "provider": events.ProviderGoogleAIUltra, events.RunSpawnedAgyFallbackKey: true}
	off := d{"pane_id": "t1", "spawn": "w1", "provider": events.ProviderGoogleAIUltra}
	cases := map[string]struct {
		records []events.Event
		want    bool
	}{
		"spawn true":           {[]events.Event{evt(events.RunSpawned, on)}, true},
		"spawn absent":         {[]events.Event{evt(events.RunSpawned, off)}, false},
		"spawn string":         {[]events.Event{evt(events.RunSpawned, d{"pane_id": "t1", "spawn": "w1", events.RunSpawnedAgyFallbackKey: "true"})}, false},
		"revive true":          {[]events.Event{evt(events.RunSpawned, off), evt(events.RunRevived, on)}, true},
		"legacy revive resets": {[]events.Event{evt(events.RunSpawned, on), evt(events.RunRevived, off)}, false},
	}
	for name, c := range cases {
		if got := agyFallbackOf(c.records...); got != c.want {
			t.Errorf("%s: AgyFallback = %v, want %v", name, got, c.want)
		}
	}
}
