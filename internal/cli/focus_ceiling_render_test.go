package cli

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
)

// ceilingDrain is a tick report drain entry for a drain with ceiling P2,
// in the shape the scheduler's ceilingDrainScope stores on a live tick.
func ceilingDrain() map[string]any {
	return map[string]any{
		"epic": "ea", "title": "Drain A", "unfinished": 4, "ready": 2, "active": 1,
		"max_priority": 2, "above_ceiling": 3,
		"pulled_in": []map[string]any{
			{"id": "out-1", "title": "Outside blocker", "priority": 3, "rank": 1},
			{"id": "out-2", "title": "Unprioritised", "priority": nil, "rank": 2},
		},
		"awaiting_consent": []map[string]string{},
	}
}

// TestFocusCeilingRenderTickBlock pins the tick text drains block of a
// ceiling drain: the ceiling and above-ceiling count on the drain line and
// one line per blocker pulled in from outside the epic, for both the live
// report shape and the JSON-decoded one, which the tick JSON passes through
// unchanged.
// @spec-ref: openspec/specs/lotan/cli/spec.md#The text reports show each drain's ceiling
// @spec-ref: openspec/specs/lotan/cli/spec.md#The tick report shows each drain's ceiling
func TestFocusCeilingRenderTickBlock(t *testing.T) {
	want := []string{
		"drains:",
		"  epic ea: 4 unfinished, 2 workable now, 1 active, ceiling P2, 3 above it left untouched  (Drain A)",
		"    pulled in from outside: out-1 (P3, ranks P1) Outside blocker",
		"    pulled in from outside: out-2 (P?, ranks P2) Unprioritised",
		"  only drained work is admitted; lotan drain remove <id> ends one",
	}
	live := scheduler.TickReport{Focuses: []map[string]any{ceilingDrain()}}
	if got := drainLines(live); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("live lines =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	raw, err := json.Marshal(live)
	if err != nil {
		t.Fatal(err)
	}
	var decoded scheduler.TickReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	entry := decoded.Focuses[0]
	if entry["max_priority"] != float64(2) || entry["above_ceiling"] != float64(3) {
		t.Errorf("tick JSON ceiling keys = %v/%v, want 2/3", entry["max_priority"], entry["above_ceiling"])
	}
	if pulled, ok := entry["pulled_in"].([]any); !ok || len(pulled) != 2 {
		t.Errorf("tick JSON pulled_in = %#v, want both entries", entry["pulled_in"])
	}
	if got := drainLines(decoded); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("decoded lines =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	t.Run("ceiling with nothing pulled in", func(t *testing.T) {
		drain := ceilingDrain()
		drain["pulled_in"] = []map[string]any{}
		drain["above_ceiling"] = 0
		lines := drainLines(scheduler.TickReport{Focuses: []map[string]any{drain}})
		wantLine := "  epic ea: 4 unfinished, 2 workable now, 1 active, ceiling P2, 0 above it left untouched  (Drain A)"
		if len(lines) != 3 || lines[1] != wantLine {
			t.Errorf("lines = %q, want %q and no pulled-in line", lines, wantLine)
		}
	})
}

// TestFocusCeilingRenderNoCeilingUnchanged pins that a ceiling-less drain,
// carrying the keys a live tick now always sets (max_priority null,
// above_ceiling 0, pulled_in []), renders exactly the lines it did before
// the ceiling existed.
// @spec-ref: openspec/specs/lotan/cli/spec.md#The text reports show each drain's ceiling
func TestFocusCeilingRenderNoCeilingUnchanged(t *testing.T) {
	before := map[string]any{"epic": "ea", "title": "Drain A", "unfinished": 4, "ready": 2, "active": 1, "note": "n"}
	after := map[string]any{
		"epic": "ea", "title": "Drain A", "unfinished": 4, "ready": 2, "active": 1, "note": "n",
		"max_priority": nil, "above_ceiling": 0, "pulled_in": []map[string]any{},
	}
	want := []string{
		"drains:",
		"  epic ea: 4 unfinished, 2 workable now, 1 active  (Drain A)",
		"  only drained work is admitted; lotan drain remove <id> ends one",
		"  note: n",
	}
	for name, entry := range map[string]map[string]any{"keys absent": before, "ceiling-less keys": after} {
		t.Run(name, func(t *testing.T) {
			got := drainLines(scheduler.TickReport{Focuses: []map[string]any{entry}})
			if !reflect.DeepEqual(got, want) {
				t.Errorf("lines =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// TestFocusCeilingRenderStatusBoardBlock pins the status board drains block
// of a ceiling drain: one ceiling line read from the folded board alone
// (boardDrainLines and renderBoard take only the board, so no tracker is
// read), a ceiling-less block without it, and a status JSON document that
// carries the ceiling in the drain entry's max_priority.
// @spec-ref: openspec/specs/lotan/cli/spec.md#The text reports show each drain's ceiling
func TestFocusCeilingRenderStatusBoardBlock(t *testing.T) {
	two := 2
	ceilingLess := model.Focus{Epic: "A", SetBy: "u", SetAt: "t", Note: "n"}
	withCeiling := ceilingLess
	withCeiling.MaxPriority = &two

	want := []string{
		"drains:",
		"  epic A: set by u at t",
		"    ceiling: P2 (only P0-P2 plus their blockers are worked)",
		"    note: n",
		"  only drained work is admitted; lotan drain remove <id> ends one",
	}
	if got := boardDrainLines([]model.Focus{withCeiling}, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("ceiling block =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	wantPlain := []string{
		"drains:",
		"  epic A: set by u at t",
		"    note: n",
		"  only drained work is admitted; lotan drain remove <id> ends one",
	}
	if got := boardDrainLines([]model.Focus{ceilingLess}, nil); !reflect.DeepEqual(got, wantPlain) {
		t.Errorf("ceiling-less block =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantPlain, "\n"))
	}

	board := model.Board{Runs: map[string]model.RunState{}, Focuses: []model.Focus{withCeiling}}
	if rendered := renderBoard(board); !strings.Contains(rendered, "    ceiling: P2 (only P0-P2 plus their blockers are worked)") {
		t.Errorf("renderBoard lacks the ceiling line:\n%s", rendered)
	}

	statusJSON := func(entry model.Focus) []byte {
		var out, errOut bytes.Buffer
		emitTo(&out, &errOut, newStatusPayload(model.Board{Runs: map[string]model.RunState{}, Focuses: []model.Focus{entry}}, nil, 0), "", true)
		return out.Bytes()
	}
	var doc struct {
		Drains []struct {
			ID          string `json:"id"`
			Kind        string `json:"kind"`
			MaxPriority *int   `json:"max_priority"`
		} `json:"drains"`
	}
	for entry, wantCeiling := range map[string]*int{"with": &two, "without": nil} {
		focus := ceilingLess
		if wantCeiling != nil {
			focus = withCeiling
		}
		if err := json.Unmarshal(statusJSON(focus), &doc); err != nil {
			t.Fatalf("%s: bad status JSON: %v", entry, err)
		}
		if len(doc.Drains) != 1 || doc.Drains[0].ID != "A" || doc.Drains[0].Kind != "epic" ||
			!reflect.DeepEqual(doc.Drains[0].MaxPriority, wantCeiling) {
			t.Errorf("%s ceiling: status drains = %+v, want one epic drain A with max_priority %v", entry, doc.Drains, wantCeiling)
		}
	}
}
