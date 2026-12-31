package scheduler

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
)

// TestZellijSpawnJournalsIntegerTabID pins the byte shape of the zellij
// journal: the neutral TabID travels as a decimal string, but run.spawned
// still journals tab_id as an integer, and the scheduler's own note spells the
// id the same way.
// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#The zellij layout is unchanged (R2)
// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Journal tab_id (R8)
func TestZellijSpawnJournalsIntegerTabID(t *testing.T) {
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	if w.S.Mux.Layout().Grouped {
		t.Fatalf("the zellij world must present an ungrouped layout")
	}
	w.tick()

	tab, ok := w.Zellij.TabNamed(worldSlavesTab)
	if !ok {
		t.Fatalf("no tab named %q after the tick", worldSlavesTab)
	}

	var spawned *events.Event
	for _, ev := range w.journal("tevel-a1") {
		if ev.Event == events.RunSpawned {
			spawned = &ev
			break
		}
	}
	if spawned == nil {
		t.Fatalf("no %s event in the journal", events.RunSpawned)
	}
	raw := spawned.Data["tab_id"]
	if _, isString := raw.(string); isString {
		t.Fatalf("tab_id = %#v, want an integer, not a string", raw)
	}
	n, ok := events.IntValue(raw)
	if !ok {
		t.Fatalf("tab_id = %#v is not an integer", raw)
	}
	if n != tab.TabID {
		t.Errorf("tab_id = %d, want the zellij tab id %d", n, tab.TabID)
	}

	records, err := journal.Read(w.Store.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read the scheduler's own journal: %v", err)
	}
	want := fmt.Sprintf(`created tab "Agentic-slaves" (id %s)`, strconv.FormatInt(tab.TabID, 10))
	found := false
	for _, r := range records {
		if got, _ := r.Data["message"].(string); got == want {
			found = true
		}
	}
	if !found {
		t.Errorf("scheduler journal = %v, want a note %q", records, want)
	}
}

// TestZellijReviveJournalsIntegerTabID pins the same journal byte shape for
// run.revived: tab_id is an integer, so the fold (which ignores strings)
// takes the revived run's tab id.
func TestZellijReviveJournalsIntegerTabID(t *testing.T) {
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil

	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	report := w.tick()
	if !hasAction(report, "revived") {
		t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	tab, ok := w.Zellij.TabNamed(worldSlavesTab)
	if !ok {
		t.Fatalf("no tab named %q", worldSlavesTab)
	}

	var revived *events.Event
	for _, ev := range w.journal("tevel-a1") {
		if ev.Event == events.RunRevived {
			revived = &ev
		}
	}
	if revived == nil {
		t.Fatalf("no %s event in the journal", events.RunRevived)
	}
	raw := revived.Data["tab_id"]
	if _, isString := raw.(string); isString {
		t.Fatalf("tab_id = %#v, want an integer, not a string", raw)
	}
	if n, ok := events.IntValue(raw); !ok || n != tab.TabID {
		t.Errorf("tab_id = %#v, want integer %d", raw, tab.TabID)
	}
	if got := w.run("tevel-a1").TabID; got == nil || *got != tab.TabID {
		t.Errorf("folded run TabID = %v, want %d", got, tab.TabID)
	}
}

// TestZellijAdoptJournalsIntegerTabID pins the same journal byte shape for
// run.adopted from an orphan pane: tab_id is an integer, so the fold takes the
// adopted run's tab id.
func TestZellijAdoptJournalsIntegerTabID(t *testing.T) {
	w := newWorld(t)
	w.tick() // creates the slaves tab
	tab, ok := w.Zellij.TabNamed(worldSlavesTab)
	if !ok {
		t.Fatalf("no tab named %q", worldSlavesTab)
	}
	w.Zellij.AddPane(tab.TabID, "tevel-a1 · Adopted work")
	w.tick()

	var adopted *events.Event
	for _, ev := range w.journal("tevel-a1") {
		if ev.Event == events.RunAdopted {
			adopted = &ev
		}
	}
	if adopted == nil {
		t.Fatalf("no %s event in the journal", events.RunAdopted)
	}
	raw := adopted.Data["tab_id"]
	if _, isString := raw.(string); isString {
		t.Fatalf("tab_id = %#v, want an integer, not a string", raw)
	}
	if n, ok := events.IntValue(raw); !ok || n != tab.TabID {
		t.Errorf("tab_id = %#v, want integer %d", raw, tab.TabID)
	}
	if got := w.run("tevel-a1").TabID; got == nil || *got != tab.TabID {
		t.Errorf("folded run TabID = %v, want %d", got, tab.TabID)
	}
}
