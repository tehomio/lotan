package beads

import "testing"

func TestFakeDetachChildToDiscoveredFromLeavesTheParentsSubtree(t *testing.T) {
	f := NewFake()
	f.ChildrenByParent["epic-1"] = []Record{Bead("chore-1", "Chore"), Bead("chore-2", "Other")}
	f.BlockersByBead["epic-1"] = []string{"chore-1"}
	f.BlockersByBead["chore-1"] = []string{"epic-1"}

	if err := f.DetachChildToDiscoveredFrom("chore-1", "epic-1"); err != nil {
		t.Fatal(err)
	}

	kids, _ := f.Children("epic-1")
	if len(kids) != 1 || kids[0].ID != "chore-2" {
		t.Fatalf("Children(epic-1) = %v, want only chore-2", kids)
	}
	if blockers, _ := f.Blockers("chore-1"); len(blockers) != 0 {
		t.Fatalf("Blockers(chore-1) = %v, want none", blockers)
	}
	rec, _ := f.Show("chore-1")
	var found bool
	for _, d := range rec.Dependencies {
		found = found || (d.ID == "epic-1" && d.DependencyType == DiscoveredFromDependency)
	}
	if !found {
		t.Fatalf("chore-1 deps = %v, want a discovered-from edge to epic-1", rec.Dependencies)
	}
}
