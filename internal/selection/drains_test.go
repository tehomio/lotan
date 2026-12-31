package selection

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

func drain(epic string, priority, active int, ids ...string) DrainScope {
	return DrainScope{Scope: FocusScope{Epic: epic, Members: set(ids...)}, Priority: priority, Active: active}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Strict work-conserving drain priority
func TestDrainPriorityAndFairness(t *testing.T) {
	records := []beads.Record{bead("a1"), bead("a2"), bead("b1"), bead("b2")}
	tests := []struct {
		name   string
		drains []DrainScope
		want   []string
	}{
		{"strict tiers", []DrainScope{drain("b", 2, 0, "b1", "b2"), drain("a", 1, 3, "a1", "a2")}, []string{"a1", "a2", "b1", "b2"}},
		{"equal active stable", []DrainScope{drain("b", 2, 0, "b1", "b2"), drain("a", 2, 0, "a1", "a2")}, []string{"b1", "a1", "b2", "a2"}},
		{"fewest active first", []DrainScope{drain("a", 2, 3, "a1", "a2"), drain("b", 2, 1, "b1", "b2")}, []string{"b1", "a1", "b2", "a2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := candidateIDs(SelectDrains(records, tt.drains, Options{}).Candidates)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Strict work-conserving drain priority
func TestDrainWorkConservingAndOverlap(t *testing.T) {
	records := []beads.Record{bead("blocked", withStatus("blocked")), bead("held", withLabels("no-auto")), bead("ready"), bead("shared")}
	drains := []DrainScope{drain("low", 2, 0, "ready", "shared"), drain("high", 1, 0, "blocked", "held", "shared")}
	got := SelectDrains(records, drains, Options{ProseBlockers: map[string][]string{"shared": {"dependency"}}})
	if ids := candidateIDs(got.Candidates); !reflect.DeepEqual(ids, []string{"ready"}) {
		t.Fatalf("candidates %v", ids)
	}
	if ids := candidateIDs(got.NeedsConsent); !reflect.DeepEqual(ids, []string{"held"}) {
		t.Fatalf("consent %v", ids)
	}
	if len(got.Rejections) != 2 {
		t.Fatalf("rejections %v", got.Rejections)
	}
	got = SelectDrains(records, drains, Options{})
	if ids := candidateIDs(got.Candidates); !reflect.DeepEqual(ids, []string{"shared", "ready"}) {
		t.Fatalf("overlap %v", ids)
	}
	if got.Candidates[0].FocusEpic != "high" {
		t.Fatalf("overlap assigned to %q", got.Candidates[0].FocusEpic)
	}
}

func TestBeadDrainAndEmpty(t *testing.T) {
	records := []beads.Record{bead("named", withLabels("no-auto"), withDomain("x")), bead("outside", withLabels("auto"))}
	scope := BeadScope("named")
	if scope.Ceiling != nil {
		t.Fatal("bead drain has ceiling")
	}
	cutoff := 0
	got := SelectDrains(records, []DrainScope{{Scope: scope}}, Options{Domain: "other", MaxPriority: &cutoff})
	if ids := candidateIDs(got.Candidates); !reflect.DeepEqual(ids, []string{"named"}) {
		t.Fatalf("candidates %v", ids)
	}
	if len(got.Rejections) != 1 || got.Rejections[0].BeadID != "outside" {
		t.Fatalf("rejections %v", got.Rejections)
	}
	got = SelectDrains(records, nil, Options{ExcludeIDs: []string{"named"}})
	if len(got.Candidates) != 0 || len(got.Rejections) != 2 {
		t.Fatalf("empty selection %+v", got)
	}
	for _, r := range got.Rejections {
		if r.Reason != "not in any drain (the drain list is empty)" {
			t.Fatalf("reason %q", r.Reason)
		}
	}
}
