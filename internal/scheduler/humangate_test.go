// Tests for the HumanGate classifier: which blocked or exhausted runs need a person, and what to tell them.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// gateFixtures are the labels and drainOf the EffectiveGateSelection tests pass through.
func gateFixtures() (map[string][]string, map[string]string) {
	return map[string][]string{"b": {"no-auto"}}, map[string]string{"b": "A"}
}

func TestEffectiveGateSelectionNoFocus(t *testing.T) {
	labels, drainOf := gateFixtures()
	cfg := config.DefaultSelection()
	cfg.ExcludeLabels = []string{"On-Hold", "NO-AUTO"}
	sel := EffectiveGateSelection(cfg, nil, labels, drainOf)
	want := map[string]struct{}{"on-hold": {}, "no-auto": {}}
	if sel.Focused || !reflect.DeepEqual(sel.ExcludeLabels, want) {
		t.Fatalf("got focused=%v exclude=%v", sel.Focused, sel.ExcludeLabels)
	}
	if sel.Allowed == nil || len(sel.Allowed) != 0 || sel.Epics != nil {
		t.Fatalf("allowed=%v epics=%v", sel.Allowed, sel.Epics)
	}
	if !reflect.DeepEqual(sel.Labels, labels) {
		t.Fatalf("labels=%v", sel.Labels)
	}
}

func TestEffectiveGateSelectionTwoFocuses(t *testing.T) {
	labels, drainOf := gateFixtures()
	focuses := []model.Focus{
		{Epic: "A", Allowed: []string{"a1", "a2"}},
		{Epic: "B", Allowed: []string{"b1"}},
	}
	sel := EffectiveGateSelection(config.DefaultSelection(), focuses, labels, drainOf)
	if !sel.Focused || !reflect.DeepEqual(sel.ExcludeLabels, map[string]struct{}{"no-auto": {}}) {
		t.Fatalf("focused=%v exclude=%v", sel.Focused, sel.ExcludeLabels)
	}
	wantAllowed := map[string]map[string]struct{}{
		"A": {"a1": {}, "a2": {}},
		"B": {"b1": {}},
	}
	if !reflect.DeepEqual(sel.Allowed, wantAllowed) {
		t.Fatalf("allowed=%v", sel.Allowed)
	}
	if !slices.Equal(sel.Epics, []string{"A", "B"}) || !reflect.DeepEqual(sel.DrainOf, drainOf) {
		t.Fatalf("epics=%v drainOf=%v", sel.Epics, sel.DrainOf)
	}
}

func TestEffectiveGateSelectionSameEpicMerges(t *testing.T) {
	sel := EffectiveGateSelection(config.DefaultSelection(), []model.Focus{
		{Epic: "A", Allowed: []string{"x"}}, {Epic: "B"}, {Epic: "A", Allowed: []string{"y"}},
	}, nil, nil)
	want := map[string]map[string]struct{}{"A": {"x": {}, "y": {}}, "B": {}}
	if !reflect.DeepEqual(sel.Allowed, want) {
		t.Fatalf("allowed=%v", sel.Allowed)
	}
	if !slices.Equal(sel.Epics, []string{"A", "B"}) {
		t.Fatalf("epics=%v; want each epic once, first-occurrence order", sel.Epics)
	}
}

func TestEffectiveGateSelectionNoAliasing(t *testing.T) {
	focuses := []model.Focus{{Epic: "A", Allowed: []string{"a1"}}}
	sel := EffectiveGateSelection(config.DefaultSelection(), focuses, nil, nil)
	sel.ExcludeLabels["zzz"] = struct{}{}
	if _, ok := selection.ConsentLabels["zzz"]; ok {
		t.Fatal("ExcludeLabels aliases selection.ConsentLabels")
	}
	sel.Allowed["A"]["zzz"] = struct{}{}
	if !slices.Equal(focuses[0].Allowed, []string{"a1"}) {
		t.Fatal("Allowed mutated the input focus")
	}
}

func TestHumanGate(t *testing.T) {
	cfg := config.DefaultSelection()
	noFocus := func(labels map[string][]string) GateSelection {
		return EffectiveGateSelection(cfg, nil, labels, nil)
	}
	focused := func(labels map[string][]string, drainOf map[string]string, focuses ...model.Focus) GateSelection {
		return EffectiveGateSelection(cfg, focuses, labels, drainOf)
	}
	blockedBy := func(ids ...string) model.RunState {
		return model.RunState{RunID: "r1", Blocked: true, BlockedBy: ids}
	}
	focusA := model.Focus{Epic: "A"}
	remove := func(label, ids string) string {
		return "remove the " + label + " label from " + ids + " or work it by hand"
	}
	wantOutside := func(ids, epics string) string {
		return "work " + ids + " by hand, or widen the focus (shachar focus <epic-id>) or end it (shachar focus --clear)" +
			" — it lies outside every focused epic: " + epics
	}
	exhaustedRun := model.RunState{RunID: "r1", Exhausted: true}

	tests := []struct {
		name     string
		run      model.RunState
		board    model.Board
		sel      GateSelection
		gated    bool
		action   string // exact unless empty with gated
		blockers []string
		kind     string
		setup    func(*GateSelection)     // adjusts sel before the call, when set
		check    func(*testing.T, string) // replaces the exact action assertion, when set
	}{
		{name: "needs-spec no focus", run: blockedBy("b"), sel: noFocus(map[string][]string{"b": {"needs-spec"}}),
			gated: true, action: ResearchAction, blockers: []string{"b"}, kind: GateKindNeedsSpec},
		{name: "needs-spec allowed still gated", run: blockedBy("b"),
			sel: focused(map[string][]string{"b": {"needs-spec"}}, map[string]string{"b": "A"},
				model.Focus{Epic: "A", Allowed: []string{"b"}}),
			gated: true, action: ResearchAction, blockers: []string{"b"}, kind: GateKindNeedsSpec},
		{name: "needs-human", run: blockedBy("b"), sel: noFocus(map[string][]string{"b": {"needs-human"}}),
			gated: true, action: remove("needs-human", "b"), blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "on-hold", run: blockedBy("b"), sel: noFocus(map[string][]string{"b": {"on-hold"}}),
			gated: true, action: remove("on-hold", "b"), blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "no-auto no focus", run: blockedBy("b"), sel: noFocus(map[string][]string{"b": {"no-auto"}}),
			gated: true, action: remove("no-auto", "b"), blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "dimension label", run: blockedBy("b"), sel: noFocus(map[string][]string{"b": {"domain:on-hold"}}),
			gated: true, action: remove("domain:on-hold", "b"), blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "focus on-hold inside drain", run: blockedBy("b"),
			sel: focused(map[string][]string{"b": {"on-hold"}}, map[string]string{"b": "A"}, focusA)},
		{name: "focus no-auto inside drain not allowed", run: blockedBy("b"),
			sel:   focused(map[string][]string{"b": {"no-auto"}}, map[string]string{"b": "A"}, focusA),
			gated: true, action: remove("no-auto", "b") + ", or allow it (shachar focus --allow b)",
			blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "focus two no-auto inside drains", run: blockedBy("b", "a"),
			sel: focused(map[string][]string{"a": {"no-auto"}, "b": {"no-auto"}},
				map[string]string{"a": "A", "b": "A"}, focusA),
			gated: true, action: remove("no-auto", "a, b") + ", or allow it (shachar focus --allow a --allow b)",
			blockers: []string{"a", "b"}, kind: GateKindExcludedLabel},
		{name: "focus no-auto allowed", run: blockedBy("b"),
			sel: focused(map[string][]string{"b": {"no-auto"}}, map[string]string{"b": "A"},
				model.Focus{Epic: "A", Allowed: []string{"b"}})},
		{name: "per-drain allowance", run: blockedBy("b"),
			sel: focused(map[string][]string{"b": {"no-auto"}}, map[string]string{"b": "A"},
				focusA, model.Focus{Epic: "B", Allowed: []string{"b"}}),
			gated: true, action: remove("no-auto", "b") + ", or allow it (shachar focus --allow b)",
			blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "focus no-auto outside drains", run: blockedBy("b"),
			sel:   focused(map[string][]string{"b": {"no-auto"}}, map[string]string{}, focusA),
			gated: true, action: remove("no-auto", "b") + "; " + wantOutside("b", "A"),
			blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "focus unlabelled outside", run: blockedBy("b"),
			sel:   focused(nil, map[string]string{}, focusA, model.Focus{Epic: "B"}),
			gated: true, action: wantOutside("b", "A, B"), blockers: []string{"b"}, kind: GateKindOutsideFocus},
		{name: "focus unlabelled inside", run: blockedBy("b"), sel: focused(nil, map[string]string{"b": "A"}, focusA)},
		{name: "plain open blocker", run: blockedBy("b"), sel: noFocus(nil)},
		{name: "mixed", run: blockedBy("b", "c"), sel: noFocus(map[string][]string{"b": {"needs-spec"}}),
			gated: true, action: ResearchAction, blockers: []string{"b"}, kind: GateKindNeedsSpec},
		{name: "two on-hold one clause", run: blockedBy("z", "y"), sel: noFocus(map[string][]string{"z": {"on-hold"}, "y": {"on-hold"}}),
			gated: true, action: remove("on-hold", "y, z"), blockers: []string{"y", "z"}, kind: GateKindExcludedLabel},
		{name: "two labels two clauses", run: blockedBy("a", "b"),
			sel:   noFocus(map[string][]string{"a": {"on-hold"}, "b": {"needs-human"}}),
			gated: true, action: remove("needs-human", "b") + "; " + remove("on-hold", "a"),
			blockers: []string{"a", "b"}, kind: GateKindExcludedLabel},
		{name: "molecule and ignored real blocker", run: blockedBy("tevel-mol-abc", "ig"),
			board: model.Board{IgnoredBeads: []string{"ig"}},
			sel:   noFocus(map[string][]string{"tevel-mol-abc": {"needs-spec"}, "ig": {"needs-spec"}}),
			gated: true, action: ResearchAction, blockers: []string{"ig"}, kind: GateKindNeedsSpec},
		{name: "exhausted only", run: exhaustedRun, sel: noFocus(nil),
			gated: true, action: "run `shachar exhausted --run r1 --clear`", kind: GateKindExhausted},
		{name: "exhausted run id scrubbed", run: model.RunState{RunID: "r\n1\x1b[31m", Exhausted: true}, sel: noFocus(nil),
			gated: true, kind: GateKindExhausted,
			check: func(t *testing.T, action string) {
				t.Helper()
				if strings.ContainsAny(action, "\n\x1b") || !strings.HasPrefix(action, "run `shachar exhausted --run r1") {
					t.Fatalf("exhausted run id not scrubbed: %q", action)
				}
			}},
		{name: "unnamed agent block", run: model.RunState{RunID: "r1", Blocked: true, BlockedSource: events.ActorWorker},
			sel:   noFocus(nil),
			gated: true, action: "run `shachar blocked --run r1 --clear`", kind: GateKindUnnamedBlock},
		{name: "strand", run: model.RunState{RunID: "r1", Blocked: true, BlockedSource: events.ActorScheduler},
			sel:   noFocus(nil),
			gated: true, action: "fix the cause, then run `shachar release --run r1` to hand the bead back", kind: GateKindStrand},
		{name: "exhausted plus unnamed block",
			run:   model.RunState{RunID: "r1", Exhausted: true, Blocked: true, BlockedSource: events.ActorWorker},
			sel:   noFocus(nil),
			gated: true, action: "run `shachar exhausted --run r1 --clear`; run `shachar blocked --run r1 --clear`",
			kind: GateKindUnnamedBlock},
		{name: "exhausted plus needs-spec blocker",
			run:   model.RunState{RunID: "r1", Exhausted: true, Blocked: true, BlockedBy: []string{"b"}},
			sel:   noFocus(map[string][]string{"b": {"needs-spec"}}),
			gated: true, action: ResearchAction, blockers: []string{"b"}, kind: GateKindNeedsSpec},
		{name: "not blocked ignores BlockedBy", run: model.RunState{RunID: "r1", BlockedBy: []string{"b"}},
			sel: noFocus(map[string][]string{"b": {"needs-spec"}})},
		{name: "duplicate blockers deduped", run: blockedBy("b", "b"), sel: noFocus(map[string][]string{"b": {"on-hold"}}),
			gated: true, action: remove("on-hold", "b"), blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "needs-spec plus excluded label", run: blockedBy("b"),
			sel:   noFocus(map[string][]string{"b": {"needs-spec", "no-auto"}}),
			gated: true, action: ResearchAction + "; " + remove("no-auto", "b"), blockers: []string{"b"}, kind: GateKindNeedsSpec},
		{name: "scrubbed", run: blockedBy("b\nx"), sel: noFocus(map[string][]string{"b\nx": {"on-hold\x1b[31m"}}),
			gated: true, blockers: []string{"b\nx"}, kind: GateKindExcludedLabel,
			setup: func(sel *GateSelection) { sel.ExcludeLabels["on-hold\x1b[31m"] = struct{}{} },
			check: func(t *testing.T, action string) {
				t.Helper()
				if strings.ContainsAny(action, "\n\x1b") || action == "" {
					t.Fatalf("action not scrubbed: %q", action)
				}
			}},
		{name: "allowed-in-drain no-auto plus outside unlabelled", run: blockedBy("a", "c"),
			sel:   focused(map[string][]string{"a": {"no-auto"}}, map[string]string{"a": "A"}, focusA),
			gated: true, action: remove("no-auto", "a") + ", or allow it (shachar focus --allow a); " + wantOutside("c", "A"),
			blockers: []string{"a", "c"}, kind: GateKindExcludedLabel},
		{name: "exhausted plus scheduler strand", run: model.RunState{RunID: "r1", Exhausted: true, Blocked: true, BlockedSource: events.ActorScheduler},
			sel:   noFocus(nil),
			gated: true, action: "run `shachar exhausted --run r1 --clear`; fix the cause, then run `shachar release --run r1` to hand the bead back",
			kind: GateKindStrand},
		{name: "exhausted with only molecule and ignored blockers",
			run:   model.RunState{RunID: "r1", Exhausted: true, Blocked: true, BlockedBy: []string{"tevel-mol-x", "ig"}},
			board: model.Board{IgnoredBeads: []string{"ig"}}, sel: noFocus(nil),
			gated: true, action: "run `shachar exhausted --run r1 --clear`", kind: GateKindExhausted},
		{name: "earliest drain without allowance gates", run: blockedBy("b"),
			sel: focused(map[string][]string{"b": {"no-auto"}}, map[string]string{"b": "B"},
				model.Focus{Epic: "A", Allowed: []string{"b"}}, model.Focus{Epic: "B"}),
			gated: true, action: remove("no-auto", "b") + ", or allow it (shachar focus --allow b)",
			blockers: []string{"b"}, kind: GateKindExcludedLabel},
		{name: "earliest drain mirrored allowed", run: blockedBy("b"),
			sel: focused(map[string][]string{"b": {"no-auto"}}, map[string]string{"b": "B"},
				model.Focus{Epic: "A"}, model.Focus{Epic: "B", Allowed: []string{"b"}})},
		{name: "option-shaped id gets no allow suffix", run: blockedBy("-x"),
			sel:   focused(map[string][]string{"-x": {"no-auto"}}, map[string]string{"-x": "A"}, focusA),
			gated: true, action: remove("no-auto", "-x"), blockers: []string{"-x"}, kind: GateKindExcludedLabel},
		{name: "colon id gets no allow suffix", run: blockedBy("b:x"),
			sel:   focused(map[string][]string{"b:x": {"no-auto"}}, map[string]string{"b:x": "A"}, focusA),
			gated: true, action: remove("no-auto", "b:x"), blockers: []string{"b:x"}, kind: GateKindExcludedLabel},
		{name: "dotted id keeps allow suffix", run: blockedBy("tevel-ab.1"),
			sel:   focused(map[string][]string{"tevel-ab.1": {"no-auto"}}, map[string]string{"tevel-ab.1": "A"}, focusA),
			gated: true, action: remove("no-auto", "tevel-ab.1") + ", or allow it (shachar focus --allow tevel-ab.1)",
			blockers: []string{"tevel-ab.1"}, kind: GateKindExcludedLabel},
		{name: "unsafe id gets no allow suffix", run: blockedBy("b`;x"),
			sel:   focused(map[string][]string{"b`;x": {"no-auto"}}, map[string]string{"b`;x": "A"}, focusA),
			gated: true, action: remove("no-auto", "b`;x"), blockers: []string{"b`;x"}, kind: GateKindExcludedLabel},
		{name: "scrubbed outside id and epic", run: blockedBy("b\nx"),
			sel:   focused(nil, map[string]string{}, model.Focus{Epic: "A\x1b[31m"}),
			gated: true, blockers: []string{"b\nx"}, kind: GateKindOutsideFocus,
			check: func(t *testing.T, action string) {
				t.Helper()
				if strings.ContainsAny(action, "\n\x1b") || action == "" {
					t.Fatalf("action not scrubbed: %q", action)
				}
			}},
		{name: "shared epic named once", run: blockedBy("b"),
			sel:   focused(nil, map[string]string{}, focusA, model.Focus{Epic: "A", Allowed: []string{"x"}}),
			gated: true, action: wantOutside("b", "A"), blockers: []string{"b"}, kind: GateKindOutsideFocus},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sel := tc.sel
			if tc.setup != nil {
				tc.setup(&sel)
			}
			gated, action, blockers, kind := HumanGate(tc.run, tc.board, sel)
			if gated != tc.gated || kind != tc.kind || !slices.Equal(blockers, tc.blockers) {
				t.Fatalf("gated=%v kind=%q blockers=%v; want %v %q %v", gated, kind, blockers, tc.gated, tc.kind, tc.blockers)
			}
			checkGateAction(t, action, tc.action, tc.check)
			assertGateInvariants(t, gated, action, blockers, kind)
		})
	}
}

// checkGateAction runs check on the action when set, else compares it with want exactly.
func checkGateAction(t *testing.T, action, want string, check func(*testing.T, string)) {
	t.Helper()
	if check != nil {
		check(t, action)
	} else if action != want {
		t.Fatalf("action = %q\nwant     %q", action, want)
	}
}

// assertGateInvariants checks what holds for every HumanGate result: an ungated result is
// all zero, a gated one carries one of the six kinds, and a blocker-level action never
// holds the run-level exhausted remedy.
func assertGateInvariants(t *testing.T, gated bool, action string, blockers []string, kind string) {
	t.Helper()
	kinds := []string{GateKindNeedsSpec, GateKindExcludedLabel, GateKindOutsideFocus,
		GateKindExhausted, GateKindUnnamedBlock, GateKindStrand}
	if !gated && (blockers != nil || action != "" || kind != "") {
		t.Fatalf("ungated must be zero")
	}
	if gated && !slices.Contains(kinds, kind) {
		t.Fatalf("kind %q not a gate kind", kind)
	}
	if gated && len(blockers) > 0 && strings.Contains(action, "exhausted --run") {
		t.Fatalf("blocker-level action holds run-level remedy: %q", action)
	}
}
