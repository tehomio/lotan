package scheduler

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// ultraAllowanceScreen is a Pi pane frozen on Google AI Ultra's spent monthly
// third-party allowance, its error line wrapped at the pane width.
const ultraAllowanceScreen = "● Working on tevel-c1\n" +
	"Error: 429 You've reached your monthly Google AI Ultra allowance in third-party\n" +
	"apps. Switch to a Gemini API key (https://aistudio.google.com/apikey) or wait for it to reset.\n" +
	"> \n"

// stickPane freezes runID's pane on screen and lets its silence pass the
// stall grace, so the next tick's stall check reads it.
func stickPane(w *world, runID, screen string) {
	w.t.Helper()
	pane := w.run(runID).PaneID
	if pane == nil {
		w.t.Fatalf("%s has no pane", runID)
	}
	w.record(runID, events.WorkerStarted, map[string]any{}, events.ActorWorker)
	w.Zellij.Screens[*pane] = []string{screen}
	w.advance(time.Duration(w.S.Config.Stall.GraceSeconds+1) * time.Second)
}

// A pane frozen on a monthly-allowance 429 holds its provider for hours:
// the next bead starts on the healthy provider though the held one has the
// lower usage.
func TestProviderHoldShiftsPanesOffAProviderWhoseAllowanceIsSpent(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	ctx := throttleCtx(*paneProviderOrders(70, 10, false))
	seedWorktree(t, w, "tevel-c1")
	w.ready(seniorBead("tevel-c1"))
	w.tickAs(ctx, nil)
	assertRoute(t, w.spawnedEvent("tevel-c1").Data, paneProviderCodex, true)

	stickPane(w, "tevel-c1", ultraAllowanceScreen)
	seedWorktree(t, w, "tevel-c2")
	w.ready(seniorBead("tevel-c2"))
	report := w.tickAs(ctx, nil)
	if !hasAction(report, ProviderHoldKind) {
		t.Fatalf("no provider hold: actions=%v errors=%v", report.Actions, report.Errors)
	}
	assertRoute(t, w.spawnedEvent("tevel-c2").Data, events.ProviderAnthropic, false)

	// Still held an hour on, when a plain 429's hold would have lapsed.
	w.advance(time.Hour)
	seedWorktree(t, w, "tevel-c3")
	w.ready(seniorBead("tevel-c3"))
	w.tickAs(ctx, nil)
	assertRoute(t, w.spawnedEvent("tevel-c3").Data, events.ProviderAnthropic, false)
}

// When every provider the fleet could start a pane on is held, spawns are
// held rather than dispatched into the 429.
func TestProviderHoldOnEveryProviderHoldsAdmission(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	ctx := throttleCtx(*paneProviderOrders(70, 10, true)) // codex halted: anthropic only
	seedWorktree(t, w, "tevel-c1")
	w.ready(seniorBead("tevel-c1"))
	w.tickAs(ctx, nil)
	assertRoute(t, w.spawnedEvent("tevel-c1").Data, events.ProviderAnthropic, false)

	stickPane(w, "tevel-c1", "Error: 429 Too Many Requests\n> ")
	seedWorktree(t, w, "tevel-c2")
	w.ready(seniorBead("tevel-c2"))
	report := w.tickAs(ctx, nil)
	if !hasAction(report, ProviderHoldKind) || hasAction(report, SpawnedKind) {
		t.Fatalf("want a provider hold and no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}

	w.advance(time.Hour) // a plain 429 holds minutes, not hours
	if report := w.tickAs(ctx, nil); !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn after the short hold: actions=%v errors=%v", report.Actions, report.Errors)
	}
}
