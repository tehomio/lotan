package selection

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

func withListDeps(rec beads.Record, blockers ...string) beads.Record {
	for _, b := range blockers {
		rec.Dependencies = append(rec.Dependencies, beads.Dependency{
			IssueID:     rec.ID,
			DependsOnID: b,
			Type:        beads.BlockingDependency,
		})
	}
	return rec
}

func withShowDeps(rec beads.Record, blockers ...string) beads.Record {
	for _, b := range blockers {
		rec.Dependencies = append(rec.Dependencies, beads.Dependency{
			ID:             b,
			DependencyType: beads.BlockingDependency,
			Status:         "open",
		})
	}
	return rec
}

func TestPostMergeSetDirectSubEpicAndTransitiveBlocks(t *testing.T) {
	// Tree under E:
	// - E.pre (pre-merge task)
	// - E.preblocker (pre-merge task blocking E.pm2 in list shape — NOT post-merge)
	// - E.preblocker2 (pre-merge task blocking E.pm3 in show shape — NOT post-merge)
	// - E.pm (direct post-merge)
	// - E.pm2 (direct post-merge, list-shape blocked by E.preblocker)
	// - E.pm3 (direct post-merge, show-shape blocked by E.preblocker2)
	// - E.dep1 (list-shape blocked by E.pm)
	// - E.dep2 (show-shape blocked by E.dep1)
	// - E.sub (sub-epic labelled phase:post-merge)
	//   - E.sub.child (unlabelled descendant of post-merge sub-epic)
	// - E.aftersub (list-shape blocked by E.sub.child)
	// - E.closedpm (closed post-merge bead — ignored)
	// - E.afterclosed (blocked by E.closedpm — NOT post-merge)
	// - OTHER.pm (post-merge outside E — not included)
	unfinished := []beads.Record{
		epicBead("E", ""),
		taskBead("E.pre", "E", withNullLabels()),
		taskBead("E.preblocker", "E", withNullLabels()),
		taskBead("E.preblocker2", "E", withNullLabels()),
		taskBead("E.pm", "E", withLabels("post-merge")),
		withListDeps(taskBead("E.pm2", "E", withLabels("post-merge")), "E.preblocker"),
		withShowDeps(taskBead("E.pm3", "E", withLabels("post-merge")), "E.preblocker2"),
		withListDeps(taskBead("E.dep1", "E", withNullLabels()), "E.pm"),
		withShowDeps(taskBead("E.dep2", "E", withNullLabels()), "E.dep1"),
		epicBead("E.sub", "E", withLabels("Phase:Post-Merge")),
		taskBead("E.sub.child", "E.sub", withNullLabels()),
		withListDeps(taskBead("E.aftersub", "E", withNullLabels()), "E.sub.child"),
		taskBead("E.closedpm", "E", withLabels("post-merge"), withStatus("closed")),
		withListDeps(taskBead("E.afterclosed", "E", withNullLabels()), "E.closedpm"),
		taskBead("OTHER.pm", "OTHER", withLabels("post-merge")),
	}

	got := sortedKeys(PostMergeSet("E", unfinished))
	want := []string{"E.aftersub", "E.dep1", "E.dep2", "E.pm", "E.pm2", "E.pm3", "E.sub", "E.sub.child"}
	if !slices.Equal(got, want) {
		t.Fatalf("PostMergeSet = %v, want %v", got, want)
	}
}

func TestPostMergeSetTerminatesOnParentAndBlockingCycles(t *testing.T) {
	unfinished := []beads.Record{
		epicBead("E", ""),
		withListDeps(taskBead("E.a", "E", withLabels("post-merge")), "E.b"),
		withListDeps(taskBead("E.b", "E", withNullLabels()), "E.a"),
		epicBead("E.sub1", "E", withLabels("post-merge")),
		epicBead("E.sub2", "E.sub1", withNullLabels()),
		epicBead("E.sub1", "E.sub2", withNullLabels()),
	}

	got := sortedKeys(PostMergeSet("E", unfinished))
	want := []string{"E.a", "E.b", "E.sub1", "E.sub2"}
	if !slices.Equal(got, want) {
		t.Fatalf("PostMergeSet = %v, want %v", got, want)
	}
}

func TestPostMergeChoreClassification(t *testing.T) {
	for _, label := range []string{"post-merge-chore", "Phase:Post-Merge-Chore"} {
		if !IsPostMergeChore(Candidate{Labels: []string{label}}) {
			t.Errorf("IsPostMergeChore(%q) = false, want true", label)
		}
		if IsPostMerge(Candidate{Labels: []string{label}}) {
			t.Errorf("IsPostMerge(%q) = true, want false", label)
		}
	}
	if IsPostMergeChore(Candidate{Labels: []string{"post-merge", "chore"}}) {
		t.Error("IsPostMergeChore matched a label without the post-merge-chore token")
	}

	unfinished := []beads.Record{
		epicBead("E", ""),
		taskBead("E.pre", "E", withNullLabels()),
		taskBead("E.pm", "E", withLabels("post-merge")),
		taskBead("E.chore", "E", withLabels("post-merge-chore")),
		taskBead("E.both", "E", withLabels("post-merge-chore", "post-merge")),
		withListDeps(taskBead("E.afterchore", "E", withNullLabels()), "E.chore"),
		withListDeps(taskBead("E.chorebehindpm", "E", withLabels("phase:post-merge-chore")), "E.pm"),
		taskBead("OTHER.chore", "OTHER", withLabels("post-merge-chore")),
	}
	blocking := sortedKeys(PostMergeBlockingSet("E", unfinished))
	if want := []string{"E.both", "E.chorebehindpm", "E.pm"}; !slices.Equal(blocking, want) {
		t.Errorf("PostMergeBlockingSet = %v, want %v", blocking, want)
	}
	chores := sortedKeys(PostMergeChoreSet("E", unfinished))
	if want := []string{"E.afterchore", "E.chore"}; !slices.Equal(chores, want) {
		t.Errorf("PostMergeChoreSet = %v, want %v", chores, want)
	}
	all := sortedKeys(PostMergeSet("E", unfinished))
	if want := []string{"E.afterchore", "E.both", "E.chore", "E.chorebehindpm", "E.pm"}; !slices.Equal(all, want) {
		t.Errorf("PostMergeSet = %v, want %v", all, want)
	}
}
