package cli

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/scheduler"
)

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Tick report lists drains
func TestRenderDrainsOneLinePerEntry(t *testing.T) {
	drain := func(epic, note string) map[string]any {
		return map[string]any{
			"epic": epic, "title": "T " + epic, "unfinished": 3, "ready": 1, "active": 2, "note": note,
			"awaiting_consent": []map[string]any{{"bead": "b", "title": "Risky"}},
		}
	}
	const awaiting = "  AWAITING YOUR WORD — 1 bead(s) are labelled no-auto; release each one you want worked:"
	const only = "  only drained work is admitted; lotan drain remove <id> ends one"

	t.Run("several drains", func(t *testing.T) {
		lines := drainLines(scheduler.TickReport{Focuses: []map[string]any{drain("ea", "first"), drain("eb", "")}})
		want := []string{
			"drains:",
			"  epic ea: 3 unfinished, 1 workable now, 2 active  (T ea)",
			"  epic eb: 3 unfinished, 1 workable now, 2 active  (T eb)",
			only,
			"  note: first",
			awaiting,
			"    lotan drain allow b    # Risky",
			awaiting,
			"    lotan drain allow b    # Risky",
		}
		if strings.Join(lines, "\n") != strings.Join(want, "\n") {
			t.Errorf("lines =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("a one-bead drain names its kind", func(t *testing.T) {
		entry := drain("b1", "")
		entry["kind"] = "bead"
		lines := drainLines(scheduler.TickReport{Focuses: []map[string]any{entry}})
		if len(lines) < 2 || lines[1] != "  bead b1: 3 unfinished, 1 workable now, 2 active  (T b1)" {
			t.Errorf("lines = %q, want a bead entry line", lines)
		}
	})
	t.Run("no drain", func(t *testing.T) {
		if got := drainLines(scheduler.TickReport{}); got != nil {
			t.Errorf("lines = %v, want none", got)
		}
	})
}

// TestRenderDrainsNeverNamesFocusOrALabelEdit pins that no drain block tells
// the operator to run `focus` or to edit a label by hand: the awaiting hint is
// built from the item's bead id, whatever the scheduler put in clear_with.
func TestRenderDrainsNeverNamesFocusOrALabelEdit(t *testing.T) {
	drain := map[string]any{
		"epic": "ea", "unfinished": 3, "ready": 1, "active": 2,
		"awaiting_consent": []map[string]string{{"bead": "b", "title": "Risky", "clear_with": "bd label remove b no-auto"}},
	}
	out := strings.Join(drainLines(scheduler.TickReport{Focuses: []map[string]any{drain}}), "\n")
	if !strings.Contains(out, "lotan drain allow b") {
		t.Errorf("missing the drain allow hint in:\n%s", out)
	}
	for _, bad := range []string{"focus", "bd label", "clear_with"} {
		if strings.Contains(out, bad) {
			t.Errorf("drain block contains %q:\n%s", bad, out)
		}
	}
}

// TestRenderDrainsAwaitingConsentProductionShapes pins the AWAITING section
// for every shape awaiting_consent reaches the renderer in: the
// []map[string]string the scheduler's fillFocusReport stores on a live tick,
// and the []any of maps a JSON-decoded report carries.
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Tick report lists drains
func TestRenderDrainsAwaitingConsentProductionShapes(t *testing.T) {
	cases := map[string]any{
		"scheduler []map[string]string": []map[string]string{
			{"bead": "b", "title": "Risky", "clear_with": "lotan drain allow b"},
		},
		"decoded []any of map[string]any": []any{
			map[string]any{"bead": "b", "title": "Risky", "clear_with": "lotan drain allow b"},
		},
		"[]any of map[string]string": []any{
			map[string]string{"bead": "b", "title": "Risky", "clear_with": "lotan drain allow b"},
		},
	}
	want := []string{
		"drains:",
		"  epic ea: 3 unfinished, 1 workable now, 2 active",
		"  only drained work is admitted; lotan drain remove <id> ends one",
		"  AWAITING YOUR WORD — 1 bead(s) are labelled no-auto; release each one you want worked:",
		"    lotan drain allow b    # Risky",
	}
	for name, consent := range cases {
		t.Run(name, func(t *testing.T) {
			drain := map[string]any{"epic": "ea", "unfinished": 3, "ready": 1, "active": 2, "awaiting_consent": consent}
			lines := drainLines(scheduler.TickReport{Focuses: []map[string]any{drain}})
			if strings.Join(lines, "\n") != strings.Join(want, "\n") {
				t.Errorf("lines =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// TestRenderDrainsSaysWhenWorkableWasNotEvaluated pins tevel-iw6l22: a tick
// that never ran selection leaves "ready" at its placeholder 0, and the drain
// line must say why rather than claim "0 workable now".
func TestRenderDrainsSaysWhenWorkableWasNotEvaluated(t *testing.T) {
	drain := map[string]any{"epic": "ea", "unfinished": 29, "ready": 0, "active": 8}

	t.Run("not evaluated names the reason", func(t *testing.T) {
		lines := drainLines(scheduler.TickReport{
			Focuses:             []map[string]any{drain},
			WorkableUnevaluated: "no free panes",
		})
		want := "  epic ea: 29 unfinished, workable not evaluated (no free panes), 8 active"
		if len(lines) < 2 || lines[1] != want {
			t.Errorf("lines = %q, want [1] %q", lines, want)
		}
	})
	t.Run("evaluated zero still reads as a count", func(t *testing.T) {
		lines := drainLines(scheduler.TickReport{Focuses: []map[string]any{drain}})
		want := "  epic ea: 29 unfinished, 0 workable now, 8 active"
		if len(lines) < 2 || lines[1] != want {
			t.Errorf("lines = %q, want [1] %q", lines, want)
		}
	})
}
