package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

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
