// Whole-tick suite for the epic close engine wired into drain resolution and
// the tick: drains close their finished epics bottom-up and then end, a drain
// held only by held epics ends naming them, a failing close keeps the drain
// until the bound parks it, and the backlog pass closes admitted epics, on a
// paused tick too.
package scheduler

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// ecfDrain journals a drain on epic (mode add) with no ceiling.
func ecfDrain(w *world, epic string) { ceilingSet(w, epic, nil) }

// ecfClearedReasons is every focus.cleared reason on the scheduler's run,
// keyed by epic.
func ecfClearedReasons(w *world) map[string]string {
	got := map[string]string{}
	for _, ev := range w.journal(config.SchedulerRunID) {
		if ev.Event == events.FocusCleared {
			epic, _ := ev.Data["epic"].(string)
			reason, _ := ev.Data["reason"].(string)
			got[epic] = reason
		}
	}
	return got
}

// ecfFocused reports whether report carries a focuses entry for epic.
func ecfFocused(report TickReport, epic string) bool {
	for _, f := range report.Focuses {
		if f["epic"] == epic {
			return true
		}
	}
	return false
}

// ecfClosedActions is the subjects of every epic-closed action, in order.
func ecfClosedActions(report TickReport) []string {
	var out []string
	for _, a := range report.Actions {
		if a.Kind == EpicClosedKind {
			out = append(out, a.RunID)
		}
	}
	return out
}

// ecfAssertHeldEnd fails unless the drain on epic ended this tick with
// reason, nothing was closed, and the focus-cleared detail starts with it.
func ecfAssertHeldEnd(t *testing.T, w *world, report TickReport, epic, reason string) {
	t.Helper()
	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
	if got := ecfClearedReasons(w)[epic]; got != reason {
		t.Errorf("focus.cleared reason = %q, want %q", got, reason)
	}
	if got := clearedDetails(report)[epic]; !strings.HasPrefix(got, reason+"; ") {
		t.Errorf("focus-cleared detail = %q, want it to start %q", got, reason)
	}
}

// TestTickDrainClosesFinishedSubEpicsThenEpic pins that one tick closes a
// drain's finished sub-epics, then the drain epic, journals and reports each,
// and ends the drain with the ordinary empty-subtree reason.
func TestTickDrainClosesFinishedSubEpicsThenEpic(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e":   {ecEpic("tevel-e.1"), ecEpic("tevel-e.2")},
		"tevel-e.2": {ecTask("tevel-e.2.1")},
	})
	w.Beads.Statuses["tevel-e.2.1"] = beads.StatusClosed
	ecfDrain(w, "tevel-e")

	report := w.tick()

	want := []string{"tevel-e.1", "tevel-e.2", "tevel-e"}
	if !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
	evs := ecClosedEvents(w)
	if len(evs) != 3 {
		t.Fatalf("epic.closed events = %v, want three", evs)
	}
	for _, ev := range evs {
		if ev.Data[events.EpicClosedFocusEpicKey] != "tevel-e" {
			t.Errorf("epic.closed %v, want focus_epic tevel-e", ev.Data)
		}
	}
	if got := ecfClosedActions(report); !slices.Equal(got, want) {
		t.Errorf("epic-closed actions = %v, want %v", got, want)
	}
	if got := ecfClearedReasons(w)["tevel-e"]; got != "nothing unfinished is left under it" {
		t.Errorf("focus.cleared reason = %q", got)
	}
	if _, ok := clearedDetails(report)["tevel-e"]; !ok {
		t.Errorf("no focus-cleared action for tevel-e: %v", report.Actions)
	}
}

// TestTickDrainHeldOnlyByNoAutoEnds pins that a drain whose only unfinished
// bead is a no-auto sub-epic closes nothing and ends naming the held epics.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Each drain ends and fails on its own
func TestTickDrainHeldOnlyByNoAutoEnds(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-n", beads.WithLabels([]any{"no-auto"}))},
	})
	ecfDrain(w, "tevel-e")

	report := w.tick()

	ecfAssertHeldEnd(t, w, report, "tevel-e",
		"only held epics are left under it: tevel-n, tevel-e; tevel-n: labelled no-auto")
	for _, id := range []string{"tevel-e", "tevel-n"} {
		if st := w.Beads.Statuses[id]; st == beads.StatusClosed {
			t.Errorf("%s is closed, want it open", id)
		}
	}
}

// TestTickDrainHeldOnlyByNeedsHumanEnds pins that a needs-human sub-epic is
// held, never closed, and a drain held only by it ends naming it.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Each drain ends and fails on its own
func TestTickDrainHeldOnlyByNeedsHumanEnds(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-s", beads.WithLabels([]any{ParkLabel}))},
	})
	ecfDrain(w, "tevel-e")

	report := w.tick()

	ecfAssertHeldEnd(t, w, report, "tevel-e",
		"only held epics are left under it: tevel-s, tevel-e; tevel-s: labelled needs-human")
}

// TestTickDrainHeldOnlyByActiveOpenSpecChangeEnds pins that a sub-epic whose
// OpenSpec change is still active holds the drain, which ends naming it.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Each drain ends and fails on its own
func TestTickDrainHeldOnlyByActiveOpenSpecChangeEnds(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-c", beads.WithField("metadata", `{"openspec_change":"foo"}`))},
	})
	w.Runner.Register(lsTreeArgv(w, w.S.Config.Worktree.BaseRef, "foo"), "openspec/changes/foo\n", 0)
	ecfDrain(w, "tevel-e")

	report := w.tick()

	ecfAssertHeldEnd(t, w, report, "tevel-e",
		"only held epics are left under it: tevel-c, tevel-e; tevel-c: openspec change foo is still active on origin/main")
}

// TestTickDrainOnHeldCapabilityEpicEnds pins that a drain on a capability
// epic whose children are all closed but whose change is still active keeps
// the epic open and ends naming the hold.
func TestTickDrainOnHeldCapabilityEpicEnds(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-c", beads.WithField("metadata", `{"openspec_change":"foo"}`))},
		map[string][]beads.Record{"tevel-c": {ecTask("tevel-c.1")}})
	w.Beads.Statuses["tevel-c.1"] = beads.StatusClosed
	w.Runner.Register(lsTreeArgv(w, w.S.Config.Worktree.BaseRef, "foo"), "openspec/changes/foo\n", 0)
	ecfDrain(w, "tevel-c")

	report := w.tick()

	ecfAssertHeldEnd(t, w, report, "tevel-c",
		"nothing unfinished is left under it; held open: tevel-c; tevel-c: openspec change foo is still active on origin/main")
}

// TestTickDrainFailedCloseKeepsDrainThenParks pins that a failing close of
// the drain epic keeps the drain active for two ticks, reporting each
// failure, and the third consecutive failure ends it and parks the epic.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#A failing epic close is retried and then parked
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#The third consecutive close failure parks the epic
func TestTickDrainFailedCloseKeepsDrainThenParks(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, nil)
	w.Beads.CloseErr["tevel-e"] = errors.New("boom")
	ecfDrain(w, "tevel-e")

	for tick := 1; tick <= 2; tick++ {
		report := w.tick()
		if !ecfFocused(report, "tevel-e") {
			t.Errorf("tick %d: focuses = %v, want the drain still active", tick, report.Focuses)
		}
		if !slices.ContainsFunc(report.Errors, func(e string) bool {
			return strings.HasPrefix(e, "epic tevel-e: bd close failed (")
		}) {
			t.Errorf("tick %d: errors = %v, want the close failure", tick, report.Errors)
		}
		if _, ended := ecfClearedReasons(w)["tevel-e"]; ended {
			t.Fatalf("tick %d: the drain ended", tick)
		}
	}

	report := w.tick()

	want := "closing epic tevel-e failed 3 consecutive times; labelled needs-human"
	if got := ecfClearedReasons(w)["tevel-e"]; got != want {
		t.Errorf("focus.cleared reason = %q, want %q", got, want)
	}
	if ecfFocused(report, "tevel-e") {
		t.Errorf("focuses = %v, want the drain ended", report.Focuses)
	}
	if !slices.Contains(w.Beads.LabelsAdded["tevel-e"], ParkLabel) {
		t.Errorf("labels added = %v, want %s", w.Beads.LabelsAdded["tevel-e"], ParkLabel)
	}
}

// TestTickCeilingDrainClosesSubEpicKeepsEpic pins that a ceiling drain closes
// a finished sub-epic, keeps its epic while above-ceiling work remains, and
// ends with the existing ceiling reason.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#A ceiling drain keeps its epic open while work above the ceiling remains
func TestTickCeilingDrainClosesSubEpicKeepsEpic(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecEpic("tevel-e.1"), ecTask("tevel-e.2", beads.WithPriority(3))},
	})
	ceiling := 1
	ceilingSet(w, "tevel-e", &ceiling)

	w.tick()

	if want := []string{"tevel-e.1"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
	want := "nothing unfinished at or above P1 is left under it; 1 bead(s) above the ceiling left untouched"
	if got := ecfClearedReasons(w)["tevel-e"]; got != want {
		t.Errorf("focus.cleared reason = %q, want %q", got, want)
	}
}

// TestTickBacklogClosesAdmittedFinishedEpic pins that with no drain an
// admitted childless epic is closed in one tick, with no focus_epic.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#The backlog closes the finished epics this fleet admits
func TestTickBacklogClosesAdmittedFinishedEpic(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{backlogEpic("tevel-a")}, nil)

	report := w.tick()

	if want := []string{"tevel-a"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
	evs := ecClosedEvents(w)
	if len(evs) != 1 {
		t.Fatalf("epic.closed events = %v, want one", evs)
	}
	if _, present := evs[0].Data[events.EpicClosedFocusEpicKey]; present {
		t.Errorf("epic.closed data = %v, want no focus_epic", evs[0].Data)
	}
	if got := ecfClosedActions(report); !slices.Equal(got, []string{"tevel-a"}) {
		t.Errorf("epic-closed actions = %v", got)
	}
}

// TestTickPausedFleetStillClosesFinishedEpics pins that a paused tick still
// closes a finished admitted epic: closing one admits no work.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#Epic closes run on every tick
func TestTickPausedFleetStillClosesFinishedEpics(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{backlogEpic("tevel-a")}, nil)
	pauseSet(w, "", "")

	report := w.tick()

	if want := []string{"tevel-a"}; !slices.Equal(w.Beads.Closed, want) {
		t.Errorf("Closed = %v, want %v", w.Beads.Closed, want)
	}
	if report.WorkableUnevaluated != workablePaused {
		t.Errorf("WorkableUnevaluated = %q, want the tick paused", report.WorkableUnevaluated)
	}
}

// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#An epic whose OpenSpec change is still active is never closed
func TestTickBacklogCapabilityEpicTerminalGate(t *testing.T) {
	for _, tc := range []struct {
		name, gate   string // gate is raw JSON; empty means absent
		closesActive bool
		invalid      bool
	}{
		{name: "unstamped"},
		{name: "merged", gate: `"merged-pr"`},
		{name: "commit", gate: `"commit"`, closesActive: true},
		{name: "draft", gate: `"draft-pr"`, closesActive: true},
		{name: "ready", gate: `"ready-pr"`, closesActive: true},
		{name: "wrong type", gate: `42`, invalid: true},
		{name: "null", gate: `null`, invalid: true},
		{name: "blank", gate: `" "`, invalid: true},
		{name: "unknown", gate: `"future-gate"`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const epic = "tevel-c"
			w := newWorld(t)
			metadata := `{"openspec_change":"foo"`
			if tc.gate != "" {
				metadata += `,"terminal_gate":` + tc.gate
			}
			ecTree(w, []beads.Record{backlogEpic(epic, beads.WithField("metadata", metadata+"}"))}, nil)
			argv := lsTreeArgv(w, w.S.Config.Worktree.BaseRef, "foo")
			w.Runner.Register(argv, "openspec/changes/foo\n", 0)

			assertTick := func(wantClosed bool) {
				t.Helper()
				report := w.tick()
				var want []string
				if wantClosed {
					want = []string{epic}
				}
				if !slices.Equal(w.Beads.Closed, want) || len(ecClosedEvents(w)) != len(want) {
					t.Errorf("Closed = %v, epic.closed events = %v; want closed %v", w.Beads.Closed, ecClosedEvents(w), want)
				}
				if got := ecfClosedActions(report); !slices.Equal(got, want) {
					t.Errorf("epic-closed actions = %v, want %v", got, want)
				}
				if tc.invalid {
					if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], epic) || !strings.Contains(report.Errors[0], "terminal_gate") {
						t.Errorf("tick errors = %v, want one naming the epic and invalid terminal_gate", report.Errors)
					}
				} else if len(report.Errors) != 0 {
					t.Errorf("tick errors = %v, want none", report.Errors)
				}
			}

			assertTick(tc.closesActive)
			if !tc.closesActive {
				w.Runner.Register(argv, "", 0)
				assertTick(!tc.invalid)
			}
		})
	}
}

// TestTickBacklogFailedCloseParksAfterThree pins the backlog's failure bound:
// a sub-epic beneath an admitted epic that fails to close three ticks running
// is parked, and once parked neither it nor its admitted parent is closed.
// @spec-ref: openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#The third consecutive close failure parks the epic
func TestTickBacklogFailedCloseParksAfterThree(t *testing.T) {
	w := newWorld(t)
	ecTree(w, []beads.Record{backlogEpic("tevel-a")}, map[string][]beads.Record{
		"tevel-a": {ecEpic("tevel-s")},
	})
	w.Beads.CloseErr["tevel-s"] = errors.New("boom")

	for tick := 1; tick <= 3; tick++ {
		report := w.tick()
		want := "epic tevel-s: bd close failed (" + string(rune('0'+tick)) + "/3 consecutive): boom"
		if !slices.Contains(report.Errors, want) {
			t.Errorf("tick %d: errors = %v, want %q", tick, report.Errors, want)
		}
	}
	if !slices.Contains(w.Beads.LabelsAdded["tevel-s"], ParkLabel) {
		t.Fatalf("labels added = %v, want %s", w.Beads.LabelsAdded["tevel-s"], ParkLabel)
	}
	// bd's listing now shows the label the scheduler added.
	w.Beads.ChildrenByParent["tevel-a"] = []beads.Record{ecEpic("tevel-s", beads.WithLabels([]any{ParkLabel}))}

	report := w.tick()

	if slices.ContainsFunc(report.Errors, func(e string) bool { return strings.Contains(e, "bd close failed") }) {
		t.Errorf("tick 4: errors = %v, want no close attempted", report.Errors)
	}
	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want none", w.Beads.Closed)
	}
}
