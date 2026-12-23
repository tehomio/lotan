package drains

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
)

func newFoldStore(t *testing.T) *store.Store {
	t.Helper()
	return store.New(config.Config{StateDir: t.TempDir()}, nil)
}

func appendSchedEvent(t *testing.T, st *store.Store, kind string, data map[string]any) {
	t.Helper()
	if _, err := st.Record(config.SchedulerRunID, kind, data, events.ActorHuman); err != nil {
		t.Fatalf("record %s: %v", kind, err)
	}
}

func loadFocuses(t *testing.T, st *store.Store) []model.Focus {
	t.Helper()
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	return board.Focuses
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#Focus is a set of drains
func TestFocusFoldIsASetOfDrains(t *testing.T) {
	st := newFoldStore(t)
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "A", "mode": "add"})
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "B", "mode": "add"})
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "A", "mode": "add"}) // no-op
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "", "mode": "add"})  // ignored

	got := loadFocuses(t, st)
	if len(got) != 2 || got[0].Epic != "A" || got[1].Epic != "B" {
		t.Fatalf("focuses = %+v, want [A B] in set order", got)
	}

	// Legacy replace without mode replaces the set and drops allowances.
	appendSchedEvent(t, st, events.FocusBeadAllowed, map[string]any{"bead": "x", "epic": "A"})
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "C"})
	got = loadFocuses(t, st)
	if len(got) != 1 || got[0].Epic != "C" || len(got[0].Allowed) != 0 {
		t.Fatalf("after legacy replace: focuses = %+v, want [C] with no allowances", got)
	}
	appendSchedEvent(t, st, events.FocusCleared, map[string]any{"epic": "C"})
	if got = loadFocuses(t, st); len(got) != 0 {
		t.Fatalf("after legacy clear: focuses = %+v, want empty", got)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#Clearing ends one drain or every drain
func TestFocusClearingEndsOneOrEveryDrain(t *testing.T) {
	st := newFoldStore(t)
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "A", "mode": "add"})
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "B", "mode": "add"})
	appendSchedEvent(t, st, events.FocusBeadAllowed, map[string]any{"bead": "x", "epic": "A"})
	appendSchedEvent(t, st, events.FocusBeadAllowed, map[string]any{"bead": "y", "epic": "B"})

	// Named clear drops only A and its allowance, keeping B and y.
	appendSchedEvent(t, st, events.FocusCleared, map[string]any{"epic": "A"})
	got := loadFocuses(t, st)
	if len(got) != 1 || got[0].Epic != "B" || !slices.Equal(got[0].Allowed, []string{"y"}) {
		t.Fatalf("after named clear: focuses = %+v, want [B] with allowance [y]", got)
	}

	// Clearing an inactive epic is ignored.
	appendSchedEvent(t, st, events.FocusCleared, map[string]any{"epic": "unknown"})
	if got = loadFocuses(t, st); len(got) != 1 || got[0].Epic != "B" {
		t.Fatalf("after unknown clear: focuses = %+v, want [B]", got)
	}

	// Bare clear ends every drain.
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "A", "mode": "add"})
	appendSchedEvent(t, st, events.FocusCleared, map[string]any{})
	if got = loadFocuses(t, st); len(got) != 0 {
		t.Fatalf("after bare clear: focuses = %+v, want empty", got)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#Allowances belong to one drain
func TestFocusAllowancesBelongToOneDrain(t *testing.T) {
	st := newFoldStore(t)
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "A", "mode": "add"})
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "B", "mode": "add"})
	appendSchedEvent(t, st, events.FocusBeadAllowed, map[string]any{"bead": "x", "epic": "B"})
	appendSchedEvent(t, st, events.FocusBeadAllowed, map[string]any{"bead": "orphan"}) // ignored when 2 drains active
	appendSchedEvent(t, st, events.FocusBeadAllowed, map[string]any{"bead": "ghost", "epic": "C"})

	got := loadFocuses(t, st)
	if len(got) != 2 || len(got[0].Allowed) != 0 || !slices.Equal(got[1].Allowed, []string{"x"}) {
		t.Fatalf("focuses = %+v, want A:[] B:[x]", got)
	}

	// Legacy allowance without epic attaches to the sole active drain.
	st2 := newFoldStore(t)
	appendSchedEvent(t, st2, events.FocusSet, map[string]any{"epic": "A"})
	appendSchedEvent(t, st2, events.FocusBeadAllowed, map[string]any{"bead": "x"})
	got = loadFocuses(t, st2)
	if len(got) != 1 || got[0].Epic != "A" || !slices.Equal(got[0].Allowed, []string{"x"}) {
		t.Fatalf("sole drain focuses = %+v, want A:[x]", got)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#The ceiling folds from the scheduler journal
func TestFocusCeilingFoldsFromSchedulerJournal(t *testing.T) {
	st := newFoldStore(t)
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "E", "mode": "add", "max_priority": 2})
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "BadStr", "mode": "add", "max_priority": "2"})
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "BadRange", "mode": "add", "max_priority": 5})

	got := loadFocuses(t, st)
	if len(got) != 3 {
		t.Fatalf("focuses = %+v, want 3 drains", got)
	}
	if got[0].MaxPriority == nil || *got[0].MaxPriority != 2 {
		t.Errorf("E ceiling = %v, want 2", got[0].MaxPriority)
	}
	if got[1].MaxPriority != nil {
		t.Errorf("BadStr ceiling = %v, want nil", *got[1].MaxPriority)
	}
	if got[2].MaxPriority != nil {
		t.Errorf("BadRange ceiling = %v, want nil", *got[2].MaxPriority)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#A ceiling update folds onto its drain
func TestFocusCeilingUpdateFoldsOntoItsDrain(t *testing.T) {
	st := newFoldStore(t)
	// Update for an unknown epic is ignored.
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "E", "mode": "add", "update": true, "max_priority": 1})
	if got := loadFocuses(t, st); len(got) != 0 {
		t.Fatalf("unknown update focuses = %+v, want empty", got)
	}

	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "E", "mode": "add", "max_priority": 2, "note": "keep"})
	appendSchedEvent(t, st, events.FocusBeadAllowed, map[string]any{"bead": "x", "epic": "E"})
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "E", "mode": "add", "update": true, "max_priority": 1})

	got := loadFocuses(t, st)
	if len(got) != 1 || got[0].MaxPriority == nil || *got[0].MaxPriority != 1 ||
		got[0].Note != "keep" || !slices.Equal(got[0].Allowed, []string{"x"}) {
		t.Fatalf("after update: focuses = %+v, want ceiling 1 with note and allowance kept", got)
	}

	// Update without max_priority removes the ceiling.
	appendSchedEvent(t, st, events.FocusSet, map[string]any{"epic": "E", "mode": "add", "update": true})
	got = loadFocuses(t, st)
	if len(got) != 1 || got[0].MaxPriority != nil || !slices.Equal(got[0].Allowed, []string{"x"}) {
		t.Fatalf("after ceiling removal: focuses = %+v, want nil ceiling with allowance kept", got)
	}
}
