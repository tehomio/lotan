package model

// Tests for the per-drain priority ceiling folded out of focus.set.

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func ip(n int) *int { return &n }

func ceilingSet(epic string, extra d) events.Event {
	data := d{"epic": epic, "mode": events.FocusSetModeAdd}
	for k, v := range extra {
		data[k] = v
	}
	return evt(events.FocusSet, data)
}

func ceilingOf(f Focus) any {
	if f.MaxPriority == nil {
		return nil
	}
	return *f.MaxPriority
}

// TestFocusCeilingAddSetsMaxPriority pins that a mode-add set reads
// max_priority with strict integer coercion (0..4) and that the legacy replace
// never reads it.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#The ceiling folds from the scheduler journal
func TestFocusCeilingAddSetsMaxPriority(t *testing.T) {
	cases := []struct {
		name string
		val  any
		want *int
	}{}
	for n := 0; n <= 4; n++ {
		cases = append(cases,
			struct {
				name string
				val  any
				want *int
			}{"json.Number " + string(rune('0'+n)), json.Number(string(rune('0' + n))), ip(n)},
			struct {
				name string
				val  any
				want *int
			}{"int " + string(rune('0'+n)), n, ip(n)},
		)
	}
	for _, bad := range []struct {
		name string
		val  any
	}{
		{"nil", nil}, {"minus one", json.Number("-1")}, {"five", json.Number("5")},
		{"fraction", json.Number("2.5")}, {"float64", float64(2.5)},
		{"string", "2"}, {"bool", true},
	} {
		cases = append(cases, struct {
			name string
			val  any
			want *int
		}{bad.name, bad.val, nil})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := apply(RunState{}, ceilingSet("tevel-e", d{"max_priority": tc.val}), &foldState{})
			if len(got.Focuses) != 1 || !reflect.DeepEqual(got.Focuses[0].MaxPriority, tc.want) {
				t.Fatalf("focuses = %+v, want one drain with ceiling %v", got.Focuses, tc.want)
			}
		})
	}
	t.Run("absent", func(t *testing.T) {
		got := apply(RunState{}, ceilingSet("tevel-e", nil), &foldState{})
		if len(got.Focuses) != 1 || got.Focuses[0].MaxPriority != nil {
			t.Fatalf("focuses = %+v, want no ceiling", got.Focuses)
		}
	})
	t.Run("legacy no-mode replace ignores it", func(t *testing.T) {
		got := apply(RunState{}, evt(events.FocusSet,
			d{"epic": "tevel-e", "max_priority": json.Number("2")}), &foldState{})
		if len(got.Focuses) != 1 || got.Focuses[0].MaxPriority != nil {
			t.Fatalf("focuses = %+v, want no ceiling", got.Focuses)
		}
	})
}

// TestFocusCeilingUpdateReplacesOnlyCeiling pins that update:true replaces an
// active drain's ceiling and nothing else, and that an absent ceiling removes it.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A ceiling update folds onto its drain
func TestFocusCeilingUpdateReplacesOnlyCeiling(t *testing.T) {
	st := RunState{}
	steps := []events.Event{
		tsEvt(events.FocusSet, events.ActorScheduler, "2026-01-01T00:00:01Z",
			d{"epic": "tevel-a", "mode": "add", "set_by": "aaron", "note": "first"}),
		tsEvt(events.FocusSet, events.ActorScheduler, "2026-01-01T00:00:02Z",
			d{"epic": "tevel-e", "mode": "add", "max_priority": 2, "set_by": "aaron", "note": "why"}),
		tsEvt(events.FocusSet, events.ActorScheduler, "2026-01-01T00:00:03Z",
			d{"epic": "tevel-z", "mode": "add"}),
		tsEvt(events.FocusBeadAllowed, events.ActorScheduler, "2026-01-01T00:00:04Z",
			d{"bead": "tevel-e.1", "epic": "tevel-e"}),
	}
	for _, ev := range steps {
		st = apply(st, ev, &foldState{})
	}
	before := cloneFocuses(st.Focuses)

	st = apply(st, tsEvt(events.FocusSet, events.ActorScheduler, "2026-01-01T00:00:09Z",
		d{"epic": "tevel-e", "mode": "add", "update": true, "max_priority": 1,
			"set_by": "bob", "note": "other"}), &foldState{})
	check := func(want any) {
		t.Helper()
		if len(st.Focuses) != 3 || st.Focuses[0].Epic != "tevel-a" ||
			st.Focuses[1].Epic != "tevel-e" || st.Focuses[2].Epic != "tevel-z" {
			t.Fatalf("order changed: %+v", st.Focuses)
		}
		e := st.Focuses[1]
		if ceilingOf(e) != want || e.SetAt != "2026-01-01T00:00:02Z" || e.SetBy != "aaron" ||
			e.Note != "why" || !reflect.DeepEqual(e.Allowed, []string{"tevel-e.1"}) {
			t.Fatalf("e = %+v (ceiling %v), want ceiling %v and the rest unchanged", e, ceilingOf(e), want)
		}
		if !reflect.DeepEqual(st.Focuses[0], before[0]) || !reflect.DeepEqual(st.Focuses[2], before[2]) {
			t.Fatalf("other drains changed: %+v", st.Focuses)
		}
	}
	check(1)

	st = apply(st, ceilingSet("tevel-e", d{"update": true}), &foldState{})
	check(nil)
}

// TestFocusCeilingUpdateOnUnknownEpicIsNoop pins that update never creates a drain.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A ceiling update folds onto its drain
func TestFocusCeilingUpdateOnUnknownEpicIsNoop(t *testing.T) {
	upd := ceilingSet("tevel-e", d{"update": true, "max_priority": 1})
	if got := apply(RunState{}, upd, &foldState{}); got.Focuses != nil {
		t.Fatalf("focuses = %+v, want nil", got.Focuses)
	}
	st := apply(RunState{}, ceilingSet("tevel-a", nil), &foldState{})
	before := cloneFocuses(st.Focuses)
	got := apply(st, upd, &foldState{})
	if !reflect.DeepEqual(got.Focuses, before) {
		t.Fatalf("focuses = %+v, want %+v", got.Focuses, before)
	}
}

// TestFocusCeilingAddWithoutUpdateOnExistingEpicIsNoop pins that mode add on an
// active drain stays a no-op unless update is a real bool true.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A ceiling update folds onto its drain
func TestFocusCeilingAddWithoutUpdateOnExistingEpicIsNoop(t *testing.T) {
	st := apply(RunState{}, ceilingSet("tevel-e", d{"max_priority": 2}), &foldState{})
	before := cloneFocuses(st.Focuses)
	for _, extra := range []d{
		{"max_priority": 0},
		{"update": "true", "max_priority": 0},
		{"update": json.Number("1"), "max_priority": 0},
		{"update": false, "max_priority": 0},
	} {
		got := apply(st, ceilingSet("tevel-e", extra), &foldState{})
		if !reflect.DeepEqual(got.Focuses, before) || ceilingOf(got.Focuses[0]) != 2 {
			t.Fatalf("%v: focuses = %+v, want %+v", extra, got.Focuses, before)
		}
	}
}

func assertNoSharedCeiling(t *testing.T, prior, next RunState) {
	t.Helper()
	for _, p := range prior.Focuses {
		for _, n := range next.Focuses {
			if p.MaxPriority != nil && n.MaxPriority != nil && p.MaxPriority == n.MaxPriority {
				t.Errorf("drains %s (prior) and %s (next) share a ceiling pointer", p.Epic, n.Epic)
			}
		}
	}
}

// TestFocusCeilingFoldNeverAliasesMaxPriority pins that every fold that copies
// the drain set allocates fresh ceiling pointers, so writing through the new
// state never changes the prior one.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#The ceiling folds from the scheduler journal
func TestFocusCeilingFoldNeverAliasesMaxPriority(t *testing.T) {
	prior := RunState{}
	for i, epic := range []string{"tevel-a", "tevel-e", "tevel-z"} {
		prior = apply(prior, ceilingSet(epic, d{"max_priority": []int{0, 2, 3}[i]}), &foldState{})
	}
	snapshot := func(s RunState) map[string]int {
		m := map[string]int{}
		for _, f := range s.Focuses {
			if f.MaxPriority != nil {
				m[f.Epic] = *f.MaxPriority
			}
		}
		return m
	}
	snap := snapshot(prior)
	cases := []struct {
		name string
		ev   events.Event
		want map[string]int
	}{
		{"add", ceilingSet("tevel-n", d{"max_priority": 1}),
			map[string]int{"tevel-a": 0, "tevel-e": 2, "tevel-z": 3, "tevel-n": 1}},
		{"update", ceilingSet("tevel-e", d{"update": true, "max_priority": 1}),
			map[string]int{"tevel-a": 0, "tevel-e": 1, "tevel-z": 3}},
		{"bead allowed", evt(events.FocusBeadAllowed, d{"bead": "tevel-e.1", "epic": "tevel-e"}),
			map[string]int{"tevel-a": 0, "tevel-e": 2, "tevel-z": 3}},
		{"cleared other", evt(events.FocusCleared, d{"epic": "tevel-a"}),
			map[string]int{"tevel-e": 2, "tevel-z": 3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := apply(prior, tc.ev, &foldState{})
			assertNoSharedCeiling(t, prior, next)
			if got := snapshot(next); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("values = %v, want %v", got, tc.want)
			}
			for _, f := range next.Focuses {
				if f.MaxPriority != nil {
					*f.MaxPriority = 4
				}
			}
			if got := snapshot(prior); !reflect.DeepEqual(got, snap) {
				t.Fatalf("prior changed to %v, want %v", got, snap)
			}
		})
	}
}

// TestFocusCeilingNoModeUpdateReplacesWholeSet pins that update is ignored
// without mode add: the legacy replace swaps the set for one ceiling-free drain.
func TestFocusCeilingNoModeUpdateReplacesWholeSet(t *testing.T) {
	st := apply(RunState{}, ceilingSet("tevel-a", d{"max_priority": 1}), &foldState{})
	st = apply(st, ceilingSet("tevel-b", d{"max_priority": 2}), &foldState{})
	got := apply(st, evt(events.FocusSet, d{"epic": "tevel-c", "update": true, "max_priority": 0}), &foldState{})
	if len(got.Focuses) != 1 || got.Focuses[0].Epic != "tevel-c" || got.Focuses[0].MaxPriority != nil {
		t.Fatalf("focuses = %+v, want one ceiling-free tevel-c", got.Focuses)
	}
}
