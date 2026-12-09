package scheduler

import (
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
)

// The spawn_env marker: run.spawned and run.revived record spawn_env true
// for a token-bearing spawn, and the marker folds to RunState.SpawnEnv.
func TestSpawnEnvMarkedOnSpawn(t *testing.T) {
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()

	records := w.journal("tevel-a1")
	spawned := findEvent(records, events.RunSpawned)
	if spawned == nil {
		t.Fatal("journal missing run.spawned")
	}
	token, ok := spawned.Data["spawn"].(string)
	if !ok || token == "" {
		t.Fatalf("run.spawned spawn = %v, want a non-empty string", spawned.Data["spawn"])
	}
	if spawned.Data["spawn_env"] != true {
		t.Errorf("run.spawned spawn_env = %v, want true", spawned.Data["spawn_env"])
	}
	// A Build spawn journals its route beside the marker (no orders / no Agy
	// signal fails closed: anthropic, cross_family=false).
	if spawned.Data[events.RunSpawnedProviderKey] != events.ProviderAnthropic || spawned.Data[events.RunSpawnedCrossFamilyKey] != false {
		t.Errorf("run.spawned provider/cross_family = %v/%v, want anthropic/false", spawned.Data[events.RunSpawnedProviderKey], spawned.Data[events.RunSpawnedCrossFamilyKey])
	}
	argv := w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv

	run := w.run("tevel-a1")
	if !run.SpawnEnv {
		t.Error("RunState.SpawnEnv = false, want true after a token-bearing spawn")
	}
	if run.SpawnToken != token {
		t.Errorf("RunState.SpawnToken = %q, want the journal spawn %q", run.SpawnToken, token)
	}
	if got := argvValueAfter(argv, "--spawn"); got != token {
		t.Errorf("argv --spawn = %q, want the journal spawn %q", got, token)
	}
}

func TestSpawnEnvMarkedOnRevive(t *testing.T) {
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	first := w.run("tevel-a1").SpawnToken

	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	w.tick()

	revived := findEvent(w.journal("tevel-a1"), events.RunRevived)
	if revived == nil {
		t.Fatal("journal missing run.revived")
	}
	token, ok := revived.Data["spawn"].(string)
	if !ok || token == "" || token == first {
		t.Fatalf("run.revived spawn = %v, want a non-empty token != %q", revived.Data["spawn"], first)
	}
	if revived.Data["spawn_env"] != true {
		t.Errorf("run.revived spawn_env = %v, want true", revived.Data["spawn_env"])
	}

	run := w.run("tevel-a1")
	if !run.SpawnEnv {
		t.Error("RunState.SpawnEnv = false, want true after a token-bearing revive")
	}
	if run.SpawnToken != token {
		t.Errorf("RunState.SpawnToken = %q, want the revived spawn %q", run.SpawnToken, token)
	}
	argv := w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv
	if got := argvValueAfter(argv, "--spawn"); got != token {
		t.Errorf("argv --spawn = %q, want the revived token %q", got, token)
	}
}

func TestSpawnEnvNeverMarksAdoption(t *testing.T) {
	w := newWorld(t)
	w.Beads.ReadyBeads = []beads.Record{agenticBead("tevel-a1", "one")}
	w.tick()
	w.Beads.ReadyBeads = nil
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	w.tick()

	for _, ev := range w.journal("tevel-a1") {
		if ev.Event != events.RunAdopted {
			continue
		}
		if _, has := ev.Data["spawn_env"]; has {
			t.Errorf("run.adopted carries spawn_env: %v", ev.Data)
		}
	}
}
