package model

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// @spec-ref: openspec/specs/lotan/journal/spec.md#Worker sandbox event
func TestWorkerSandboxIsAWrapperOnlyDeliberateNoOp(t *testing.T) {
	if _, ok := deliberateNoOps[events.WorkerSandbox]; !ok {
		t.Error("worker.sandbox is not a deliberate no-op")
	}
	if _, ok := wrapperOnlyEvents[events.WorkerSandbox]; !ok {
		t.Error("worker.sandbox is not a wrapper-only event")
	}
	state := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_1", "tab_id": 1}),
		workerEvt(events.WorkerStarted, nil),
		workerEvt(events.WorkerSandbox, d{"backend": "bwrap", "network": "full", "active": true, "spawn": "w1"}),
	})
	if !state.AwaitingFirstReport {
		t.Error("worker.sandbox before the agent starts cleared AwaitingFirstReport")
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#API budget and backoff events
func TestBudgetWarnFoldsOnceAndItsSiblingsFoldNothing(t *testing.T) {
	claimed := evt(events.RunClaimed, d{"bead": "tevel-a1"})
	base := Replay("tevel-a1", []events.Event{claimed})
	if base.BudgetWarned {
		t.Fatal("a fresh run folds BudgetWarned = true")
	}

	warned := Replay("tevel-a1", []events.Event{claimed, evt(events.BudgetWarn, d{"spend_usd": 4.1})})
	if !warned.BudgetWarned {
		t.Error("budget.warn did not set BudgetWarned")
	}
	again := Replay("tevel-a1", []events.Event{claimed, evt(events.BudgetWarn, nil), evt(events.BudgetWarn, nil)})
	if !again.BudgetWarned {
		t.Error("a repeated budget.warn cleared BudgetWarned")
	}

	for _, name := range []string{events.BudgetExceeded, events.UsageAPIBackoff} {
		if _, ok := deliberateNoOps[name]; !ok {
			t.Errorf("%s is not a deliberate no-op", name)
		}
		got := Replay("tevel-a1", []events.Event{claimed, evt(name, d{"provider": "anthropic", "reason": "cap"})})
		got.LastEventTS = base.LastEventTS
		if diff := runStateDiff(base, got); len(diff) != 0 {
			t.Errorf("%s changed the folded run: %v", name, diff)
		}
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#epic.closed records every epic the scheduler closes
// @spec-ref: openspec/specs/lotan/journal/spec.md#Targeted worker sync journals `run.synced`
func TestEpicClosedAndRunSyncedAreHistoryTheFoldIgnores(t *testing.T) {
	claimed := evt(events.RunClaimed, d{"bead": "tevel-a1"})
	for _, tc := range []struct {
		run   string
		extra events.Event
	}{
		{schedulerRun, evt(events.EpicClosed, d{"epic": "tevel-e1", "reason": "nothing unfinished is left under it", "focus_epic": "tevel-e0"})},
		{schedulerRun, evt(events.EpicClosed, d{"epic": "tevel-e2", "reason": "nothing unfinished is left under it"})},
		{"tevel-a1", evt(events.RunSynced, d{"base": "origin/main", "base_sha": "B", "head": "H", "updated": []any{".lotan/skills/a.md"}, "skipped": []any{".lotan/skills/b.md"}})},
	} {
		before := []events.Event{claimed}
		if tc.run == schedulerRun {
			before = []events.Event{evt(events.FocusSet, d{"epic": "tevel-e0", "mode": "add"})}
		}
		without := Replay(tc.run, before)
		with := Replay(tc.run, append(append([]events.Event{}, before...), tc.extra))
		with.LastEventTS = without.LastEventTS
		if !reflect.DeepEqual(without, with) {
			t.Errorf("%s changed the folded state: %v", tc.extra.Event, runStateDiff(without, with))
		}
	}
}
