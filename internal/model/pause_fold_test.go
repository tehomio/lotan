// The pause fold: pause.set and pause.cleared folded out of the `_scheduler`
// journal into RunState.Pauses.
package model

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Pauses fold from the scheduler journal
func TestFoldPauseSetAddsAGlobalPause(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.PauseSet, d{"set_by": "aaron", "note": "release freeze"}),
	})

	want := []Pause{{Domain: "", SetAt: foldTS, SetBy: "aaron", Note: "release freeze"}}
	if !reflect.DeepEqual(state.Pauses, want) {
		t.Errorf("Pauses = %+v, want %+v", state.Pauses, want)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Pauses fold from the scheduler journal
func TestFoldPauseSetAddsADomainPause(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.PauseSet, d{events.PauseDomainKey: "Infra", "set_by": "aaron", "note": "cluster upgrade"}),
	})

	want := []Pause{{Domain: "infra", SetAt: foldTS, SetBy: "aaron", Note: "cluster upgrade"}}
	if !reflect.DeepEqual(state.Pauses, want) {
		t.Errorf("Pauses = %+v, want %+v (the domain folds lower-cased)", state.Pauses, want)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Pauses fold from the scheduler journal
func TestFoldPauseSetIsIdempotentPerScope(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		tsEvt(events.PauseSet, events.ActorScheduler, "2026-07-28T12:00:00Z",
			d{events.PauseDomainKey: "infra", "set_by": "aaron", "note": "first"}),
		tsEvt(events.PauseSet, events.ActorScheduler, "2026-07-28T13:00:00Z",
			d{events.PauseDomainKey: "INFRA", "set_by": "someone-else", "note": "second"}),
	})

	want := []Pause{{Domain: "infra", SetAt: "2026-07-28T12:00:00Z", SetBy: "aaron", Note: "first"}}
	if !reflect.DeepEqual(state.Pauses, want) {
		t.Errorf("Pauses = %+v, want %+v (the first set's SetAt and SetBy survive a repeat)",
			state.Pauses, want)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Pauses fold from the scheduler journal
func TestFoldPauseClearedBareEndsEveryPause(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.PauseSet, d{"set_by": "aaron"}),
		evt(events.PauseSet, d{events.PauseDomainKey: "infra", "set_by": "aaron"}),
		evt(events.PauseSet, d{events.PauseDomainKey: "rust", "set_by": "aaron"}),
		evt(events.PauseCleared, d{"reason": "cleared by hand"}),
	})

	if state.Pauses != nil {
		t.Errorf("Pauses = %+v, want nil after a bare clear", state.Pauses)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Pauses fold from the scheduler journal
func TestFoldPauseClearedNamedEndsOnlyThatDomain(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.PauseSet, d{events.PauseDomainKey: "infra", "set_by": "aaron"}),
		evt(events.PauseSet, d{events.PauseDomainKey: "rust", "set_by": "aaron"}),
		evt(events.PauseCleared, d{events.PauseDomainKey: "infra", "reason": "done"}),
	})

	want := []Pause{{Domain: "rust", SetAt: foldTS, SetBy: "aaron"}}
	if !reflect.DeepEqual(state.Pauses, want) {
		t.Errorf("Pauses = %+v, want %+v", state.Pauses, want)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Pauses fold from the scheduler journal
func TestFoldPauseClearedNamedKeepsTheGlobalPause(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.PauseSet, d{"set_by": "aaron"}),
		evt(events.PauseSet, d{events.PauseDomainKey: "infra", "set_by": "aaron"}),
		evt(events.PauseCleared, d{events.PauseDomainKey: "infra", "reason": "done"}),
	})

	// Positive control: the named clear DID remove the infra entry, so the
	// surviving global entry is the rule at work rather than a clear that
	// changed nothing.
	want := []Pause{{Domain: "", SetAt: foldTS, SetBy: "aaron"}}
	if !reflect.DeepEqual(state.Pauses, want) {
		t.Errorf("Pauses = %+v, want %+v (the global pause survives, the infra pause is gone)",
			state.Pauses, want)
	}
}
