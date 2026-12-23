package selection

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

func gatedIDs(records []beads.Record, blockedIDs ...string) []string {
	gated := GatedByAncestor(records, func(id string) bool { return slices.Contains(blockedIDs, id) })
	ids := make([]string, 0, len(gated))
	for id := range gated {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func TestGatedByAncestorGatesEveryDescendantOfABlockedRecord(t *testing.T) {
	records := []beads.Record{
		{ID: "s", Parent: "root"},
		{ID: "child", Parent: "s"},
		{ID: "grandchild", Parent: "child"},
		{ID: "sibling", Parent: "root"},
	}
	if got, want := gatedIDs(records, "s"), []string{"child", "grandchild"}; !slices.Equal(got, want) {
		t.Fatalf("gated = %v, want %v", got, want)
	}
}

func TestGatedByAncestorEvaluatesAnAbsentRootThenStops(t *testing.T) {
	records := []beads.Record{
		{ID: "a", Parent: "root"},
		{ID: "b", Parent: "a"},
		{ID: "c", Parent: "above"},
	}
	if got, want := gatedIDs(records, "root"), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("gated = %v, want %v", got, want)
	}
	// "above" is the parent of root, which is not in records: never reached from a, b.
	if got := gatedIDs(records, "above"); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("gated = %v, want [c]", got)
	}
}

func TestGatedByAncestorTerminatesOnAParentCycle(t *testing.T) {
	records := []beads.Record{{ID: "a", Parent: "b"}, {ID: "b", Parent: "a"}}
	if got := gatedIDs(records, "nobody"); len(got) != 0 {
		t.Fatalf("gated = %v, want none", got)
	}
}

func TestGatedByAncestorNilRecordsGiveAnEmptyMap(t *testing.T) {
	got := GatedByAncestor(nil, func(string) bool { return true })
	if got == nil || len(got) != 0 {
		t.Fatalf("got %v, want empty non-nil map", got)
	}
}
