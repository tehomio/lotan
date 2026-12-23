package model

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// @spec-ref: openspec/specs/lotan/journal/spec.md#Drain entries are focus events
func TestDrainEntryFold(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		bead       bool
	}{{"bead", "bead", true}, {"legacy", "", false}, {"unknown", "future", false}} {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]any{"epic": "x", "mode": "add", "max_priority": 2}
			if tc.kind != "" {
				data[events.FocusSetDrainKindKey] = tc.kind
			}
			set := events.Event{Event: events.FocusSet, Data: data}
			got := Replay("_scheduler", []events.Event{set})
			if len(got.Focuses) != 1 || got.Focuses[0].Bead != tc.bead {
				t.Fatalf("focuses: %+v", got.Focuses)
			}
			if tc.bead {
				if got.Focuses[0].MaxPriority != nil {
					t.Fatal("bead has ceiling")
				}
				update := events.Event{Event: events.FocusSet, Data: map[string]any{"epic": "x", "mode": "add", "update": true, "max_priority": 1, "set_by": "other", "note": "changed"}}
				updated := Replay("_scheduler", []events.Event{set, update})
				if !reflect.DeepEqual(got.Focuses, updated.Focuses) {
					t.Fatalf("bead update changed focuses: before %+v, after %+v", got.Focuses, updated.Focuses)
				}
			} else if got.Focuses[0].MaxPriority == nil || *got.Focuses[0].MaxPriority != 2 {
				t.Fatalf("epic ceiling not retained: %+v", got.Focuses[0])
			}
			clear := events.Event{Event: events.FocusCleared, Data: map[string]any{"epic": "x"}}
			if len(Replay("_scheduler", []events.Event{set, clear}).Focuses) != 0 {
				t.Fatal("clear failed")
			}
		})
	}
}
