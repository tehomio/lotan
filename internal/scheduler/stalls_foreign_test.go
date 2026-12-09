package scheduler

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/zellij"
)

// stallWorld is a world with one started run whose pane has been silent past
// the default stall grace, its screen frozen. move, when non-nil, relocates the
// pane before the judged tick.
func stallWorld(t *testing.T, move func(*testing.T, zellij.PaneInfo) zellij.PaneInfo) (*world, string) {
	t.Helper()
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "stall target"))
	w.tick()
	w.record("tevel-a1", events.WorkerStarted, map[string]any{"pid": 42}, events.ActorWorker)
	w.Beads.ReadyBeads = nil
	run := w.run("tevel-a1")
	if run.PaneID == nil {
		t.Fatal("fixture: tevel-a1 has no pane")
	}
	pane := *run.PaneID
	if move != nil {
		p, ok := w.Zellij.Pane(pane)
		if !ok {
			t.Fatalf("fixture: pane %s missing", pane)
		}
		w.Zellij.PutPane(move(t, p))
	}
	w.advance(16 * time.Minute) // past the default 900s stall grace
	return w, pane
}

func stalledTabNames(w *world) []string {
	var marked []string
	for _, tab := range w.Zellij.Tabs {
		if strings.Contains(tab.Name, naming.StalledMarker) {
			marked = append(marked, tab.Name)
		}
	}
	return marked
}

// Control: the same fixture with the pane left in this fleet's worker tab IS
// confirmed stalled and marks the tabs, so the foreign-tab case below is not
// passing because the fixture never stalls.
func TestStallInOwnWorkerTabIsConfirmedAndMarked(t *testing.T) {
	w, pane := stallWorld(t, nil)

	report := w.tick()

	if !w.run("tevel-a1").Stalled {
		t.Fatal("Stalled = false, want true for a frozen pane in this fleet's worker tab")
	}
	if !hasAction(report, "stalled") {
		t.Errorf("report.Actions = %+v, want a stalled action", report.Actions)
	}
	if len(stalledTabNames(w)) == 0 {
		t.Errorf("tabs = %+v, want a %s marker on this fleet's tab names", w.Zellij.Tabs, naming.StalledMarker)
	}
	if p, _ := w.Zellij.Pane(pane); !strings.Contains(p.Title, naming.StalledMarker) {
		t.Errorf("pane title = %q, want the %s marker", p.Title, naming.StalledMarker)
	}
}

// A run kept by reconcile because its pane sits in another fleet's worker tab
// is not judged for a stall: its screen is not read, no stall is journalled,
// the pane in the other fleet's tab is not retitled [STALLED], and this
// fleet's tab names carry no [STALLED] marker for a pane they do not hold.
func TestStallSkipsAPaneKeptInAnotherFleetsWorkerTab(t *testing.T) {
	w, pane := stallWorld(t, moveToOtherFleetWorkerTab)

	report := w.tick()

	run := w.run("tevel-a1")
	if !run.Active() || run.Lost {
		t.Fatalf("run active=%v lost=%v, want kept by reconcile", run.Active(), run.Lost)
	}
	if run.Stalled || hasEvent(w.journal("tevel-a1"), events.RunStalled) {
		t.Error("a stall was journalled for a pane in another fleet's worker tab")
	}
	if hasAction(report, "stalled") {
		t.Errorf("report.Actions = %+v, want no stalled action", report.Actions)
	}
	if slices.Contains(w.Zellij.Dumped, pane) {
		t.Errorf("Dumped = %v, want pane %s left unread", w.Zellij.Dumped, pane)
	}
	if marked := stalledTabNames(w); len(marked) != 0 {
		t.Errorf("tabs carrying %s = %v, want none", naming.StalledMarker, marked)
	}
	if p, _ := w.Zellij.Pane(pane); strings.Contains(p.Title, naming.StalledMarker) {
		t.Errorf("pane title = %q, want no %s marker", p.Title, naming.StalledMarker)
	}
}

// A stall recorded while the pane was in this fleet's tab is retracted once
// the pane is kept in another fleet's worker tab, so this fleet's tab names
// stop carrying the marker.
func TestStallIsRetractedWhenThePaneMovesToAnotherFleetsWorkerTab(t *testing.T) {
	w, pane := stallWorld(t, nil)
	w.tick()
	if !w.run("tevel-a1").Stalled {
		t.Fatal("fixture: run not stalled in its own tab")
	}
	p, _ := w.Zellij.Pane(pane)
	w.Zellij.PutPane(moveToOtherFleetWorkerTab(t, p))

	report := w.tick()

	if w.run("tevel-a1").Stalled {
		t.Fatal("Stalled = true, want the stall retracted")
	}
	found := false
	for _, a := range report.Actions {
		if a.Kind == "unstalled" && a.RunID == "tevel-a1" && a.Detail == stallOutsideWorkerTabs {
			found = true
		}
	}
	if !found {
		t.Errorf("report.Actions = %+v, want unstalled %q", report.Actions, stallOutsideWorkerTabs)
	}
	if marked := stalledTabNames(w); len(marked) != 0 {
		t.Errorf("tabs carrying %s = %v, want none", naming.StalledMarker, marked)
	}
}
