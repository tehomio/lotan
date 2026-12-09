package model

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func TestRetirementAndGenerationReplay(t *testing.T) {
	for _, event := range []string{events.RunWorktreeReady, events.RunSpawned} {
		for _, tc := range []struct {
			value any
			want  int
		}{{2, 2}, {1, 1}, {0, 0}, {-1, 0}, {"2", 0}, {2.5, 0}, {nil, 0}} {
			state := Replay("run", []events.Event{evt(event, d{"generation": tc.value})})
			if state.Generation != tc.want {
				t.Errorf("%s generation %v = %d, want %d", event, tc.value, state.Generation, tc.want)
			}
		}
	}
	for _, event := range []string{events.RunWorktreeReady, events.RunSpawned, events.RunRetired} {
		for _, tc := range []struct {
			name string
			data d
		}{
			{"omitted", d{}}, {"null", d{"generation": nil}},
			{"zero", d{"generation": 0}}, {"negative", d{"generation": -1}},
			{"string", d{"generation": "2"}}, {"float", d{"generation": 2.5}},
			{"fraction", d{"generation": json.Number("2.0")}},
			{"exponent", d{"generation": json.Number("2e0")}},
			{"overflow", d{"generation": json.Number("9223372036854775808")}},
			{"malformed", d{"generation": json.Number("oops")}},
		} {
			t.Run(event+"/"+tc.name, func(t *testing.T) {
				state := Replay("run", []events.Event{evt(events.RunSpawned, d{"generation": 3}), evt(event, tc.data)})
				if state.Generation != 3 {
					t.Fatalf("generation = %d, want preserved 3", state.Generation)
				}
			})
		}
	}
	state := Replay("run", []events.Event{evt(events.RunSpawned, d{"pane_id": "p"}), evt(events.RunRebaseConflicted, nil), evt(events.RunRetired, d{"root": "old", "generation": 2, "archived_to": "/archive"})})
	if !state.Retired || state.RetiredRoot != "old" || state.Generation != 2 || state.ArchivePath != "/archive" || state.PaneID != nil || state.Lifecycle != LifecycleArchived || state.Stage() != "retired" || !state.RebaseConflicted {
		t.Fatalf("retired state: %+v", state)
	}
	sched := Replay("_scheduler", []events.Event{evt(events.MoleculePoured, d{"root": "old", "poured_by": "run", "beads": []any{"child"}}), evt(events.MoleculeRetired, d{"root": "old", "bead": "b", "generation": 2, "reason": "why", "policy_base": "base", "pin": "pin", "worktree": "wt", "branch": "branch"}), tsEvt(events.MoleculeRetired, events.ActorScheduler, "later", d{"root": "old", "bead": "other", "generation": 9, "reason": "other", "policy_base": "other", "pin": "other", "worktree": "other", "branch": "other"}), evt(events.MoleculePoured, d{"root": "new", "poured_by": "run"})})
	wantRetired := []RetiredMolecule{{Root: "old", Bead: "b", Generation: 2, Reason: "why", PolicyBase: "base", Pin: "pin", Worktree: "wt", Branch: "branch", RetiredAt: foldTS}}
	if !reflect.DeepEqual(sched.RetiredMolecules, wantRetired) {
		t.Fatalf("retired molecules = %+v, want %+v", sched.RetiredMolecules, wantRetired)
	}
	slices.Sort(sched.IgnoredBeads)
	if !reflect.DeepEqual(sched.IgnoredBeads, []string{"child", "new", "old"}) {
		t.Fatalf("ignored beads = %v, want child, new, old", sched.IgnoredBeads)
	}
	board := (Board{}).WithMoleculeDeclarations(sched.MoleculeDeclarations).WithRetiredMolecules(sched.RetiredMolecules).ForDomain("other")
	if !board.IsMoleculeRetired("old") || !board.MoleculeDeclaredBy("run") || len(board.RetiredMoleculesOf("b")) != 1 || len(board.MoleculeRootsDeclaredBy("run")) != 1 || board.MoleculeRootsDeclaredBy("run")[0] != "new" {
		t.Fatalf("board: %+v", board)
	}
}

func TestForgetKeepsRetiredMoleculeMembers(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		evt(events.MoleculePoured, d{"root": "retired", "beads": []any{"retired-child"}}),
		evt(events.MoleculePoured, d{"root": "active", "beads": []any{"active-child"}}),
		evt(events.MoleculeRetired, d{"root": "retired"}),
		evt(events.MoleculeForgotten, d{"root": "retired"}),
		evt(events.MoleculeForgotten, d{"root": "active"}),
	})
	slices.Sort(state.IgnoredBeads)
	if !reflect.DeepEqual(state.IgnoredBeads, []string{"retired", "retired-child"}) {
		t.Fatalf("ignored after forget = %v", state.IgnoredBeads)
	}
}
