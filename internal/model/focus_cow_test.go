package model

import (
	"reflect"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// snapshotFocuses deep-copies the drain set, every Allowed list included, so a
// later write through a shared backing array shows up as a difference.
func snapshotFocuses(focuses []Focus) []Focus {
	out := make([]Focus, len(focuses))
	for i, f := range focuses {
		out[i] = f
		out[i].Allowed = slices.Clone(f.Allowed)
	}
	return out
}

// roomyState builds a state whose Focuses and every Allowed slice have SPARE
// CAPACITY, so an append that forgets to copy writes into the shared array
// instead of reallocating.
func roomyState() RunState {
	focuses := make([]Focus, 3, 8)
	for i, epic := range []string{"tevel-a", "tevel-b", "tevel-c"} {
		allowed := make([]string, 1, 8)
		allowed[0] = epic + ".1"
		focuses[i] = Focus{Epic: epic, SetBy: "aaron", Allowed: allowed}
	}
	return RunState{Focuses: focuses}
}

// TestFocusFoldsNeverWriteThroughAPriorState chains states directly, so the
// prior state shares its backing arrays with the next one if a fold forgets to
// copy. Each step asserts the prior state, read through its full capacity,
// is exactly what it was before.
func TestFocusFoldsNeverWriteThroughAPriorState(t *testing.T) {
	steps := []struct {
		name  string
		event events.Event
	}{
		{"add-mode set", evt(events.FocusSet, d{"epic": "tevel-d", events.FocusSetModeKey: events.FocusSetModeAdd})},
		{"allowance by epic", evt(events.FocusBeadAllowed, d{"bead": "tevel-b.2", events.FocusAllowedEpicKey: "tevel-b"})},
		{"allowance on first drain", evt(events.FocusBeadAllowed, d{"bead": "tevel-a.2", events.FocusAllowedEpicKey: "tevel-a"})},
		{"named clear of a non-last drain", evt(events.FocusCleared, d{"epic": "tevel-a"})},
		{"bare clear", evt(events.FocusCleared, d{})},
		{"mode-less replace", evt(events.FocusSet, d{"epic": "tevel-z"})},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			prior := roomyState()
			before := snapshotFocuses(prior.Focuses)
			// The full-capacity view catches a write past len that a later
			// reslice would expose.
			wide := prior.Focuses[:cap(prior.Focuses)]
			wideBefore := snapshotFocuses(wide)
			allowedWide := make([][]string, len(prior.Focuses))
			for i, f := range prior.Focuses {
				allowedWide[i] = slices.Clone(f.Allowed[:cap(f.Allowed)])
			}

			next := apply(prior, step.event, &foldState{})

			if reflect.DeepEqual(next.Focuses, before) {
				t.Fatalf("step changed nothing; the test proves nothing: %+v", next.Focuses)
			}
			if !reflect.DeepEqual(snapshotFocuses(prior.Focuses), before) {
				t.Errorf("prior Focuses changed:\n got %+v\nwant %+v", prior.Focuses, before)
			}
			if !reflect.DeepEqual(snapshotFocuses(wide), wideBefore) {
				t.Errorf("prior Focuses backing array changed:\n got %+v\nwant %+v", wide, wideBefore)
			}
			for i, f := range prior.Focuses {
				if got := f.Allowed[:cap(f.Allowed)]; !slices.Equal(got, allowedWide[i]) {
					t.Errorf("prior Focuses[%d].Allowed backing array changed: got %v, want %v", i, got, allowedWide[i])
				}
			}
		})
	}
}
