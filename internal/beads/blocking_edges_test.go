package beads

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

// listPayload is a `bd list --json --limit 0` payload in the shape this
// tracker actually emits (checked against the live tracker): each dependency
// is {issue_id, depends_on_id, type, created_at, created_by, metadata}, and a
// bead's parent shows up as a parent-child dependency beside its blockers.
const listPayload = `[
  {"id": "tevel-a.1", "title": "one", "status": "open", "priority": 2,
   "dependencies": [
     {"issue_id": "tevel-a.1", "depends_on_id": "tevel-a", "type": "parent-child",
      "created_at": "2026-11-02T17:42:08Z", "created_by": "aaron", "metadata": "{}"},
     {"issue_id": "tevel-a.1", "depends_on_id": "tevel-a.3", "type": "blocks",
      "created_at": "2026-11-02T17:42:18Z", "created_by": "aaron", "metadata": "{}"},
     {"issue_id": "tevel-a.1", "depends_on_id": "tevel-a.2", "type": "blocks",
      "created_at": "2026-11-02T17:42:19Z", "created_by": "aaron", "metadata": "{}"}
   ]},
  {"id": "tevel-a.2", "title": "two", "status": "in_progress", "priority": 1,
   "dependencies": [
     {"issue_id": "tevel-a.2", "depends_on_id": "tevel-a", "type": "parent-child",
      "created_at": "2026-11-02T17:42:07Z", "created_by": "aaron", "metadata": "{}"}
   ]},
  {"id": "tevel-a.3", "title": "three", "status": "open", "priority": 3,
   "dependencies": [
     {"issue_id": "tevel-a.3", "depends_on_id": "tevel-a.2", "type": "blocks",
      "created_at": "2026-11-02T17:42:20Z", "created_by": "aaron", "metadata": "{}"}
   ]},
  {"id": "tevel-a", "title": "epic", "status": "open", "issue_type": "epic"}
]`

// unfinishedFrom decodes payload through the real CLI's Unfinished, so the
// edges are read from exactly what the tick holds.
func unfinishedFrom(t *testing.T, payload string) []Record {
	t.Helper()
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "list"}, payload, 0)
	records, err := NewCLI(runner, "").Unfinished()
	if err != nil {
		t.Fatalf("Unfinished err = %v, want nil", err)
	}
	return records
}

func TestBlockingEdgesFromListShape(t *testing.T) {
	records := unfinishedFrom(t, listPayload)

	got := BlockingEdges(records)

	want := map[string][]string{
		"tevel-a.1": {"tevel-a.3", "tevel-a.2"},
		"tevel-a.3": {"tevel-a.2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BlockingEdges = %v, want %v", got, want)
	}
	dep := records[0].Dependencies[1]
	if dep.IssueID != "tevel-a.1" || dep.DependsOnID != "tevel-a.3" || dep.Type != BlockingDependency {
		t.Errorf("decoded list-shape dependency = %+v, want issue_id/depends_on_id/type filled", dep)
	}
}

func TestBlockingEdgesIgnoresNonBlocksTypes(t *testing.T) {
	records := unfinishedFrom(t, `[
	  {"id": "x", "dependencies": [
	    {"issue_id": "x", "depends_on_id": "y", "type": "related"},
	    {"issue_id": "x", "depends_on_id": "y", "type": "parent-child"},
	    {"issue_id": "x", "depends_on_id": "y", "type": "discovered-from"}
	  ]},
	  {"id": "y"}
	]`)

	if got := BlockingEdges(records); len(got) != 0 {
		t.Errorf("BlockingEdges = %v, want no edges for non-blocks types", got)
	}
}

// A blocker that is not in the unfinished listing has closed (or was never
// listed), so it holds nothing up and yields no edge.
func TestBlockingEdgesTreatsAbsentBlockerAsSatisfied(t *testing.T) {
	records := unfinishedFrom(t, `[
	  {"id": "x", "dependencies": [
	    {"issue_id": "x", "depends_on_id": "gone", "type": "blocks"},
	    {"issue_id": "x", "depends_on_id": "y", "type": "blocks"}
	  ]},
	  {"id": "y", "dependencies": [
	    {"issue_id": "y", "depends_on_id": "also-gone", "type": "blocks"}
	  ]}
	]`)

	got := BlockingEdges(records)

	want := map[string][]string{"x": {"y"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BlockingEdges = %v, want %v", got, want)
	}
}

// The additive list-shape fields leave the `bd show` shape decoding as
// before, so BlockersOf still reads id/dependency_type/status.
func TestBlockingEdgesShowShapeUnaffected(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show"}, `[{"id": "x", "status": "open", "dependencies": [
	  {"id": "b1", "dependency_type": "blocks", "status": "open"},
	  {"id": "b2", "dependency_type": "blocks", "status": "closed"},
	  {"id": "b3", "dependency_type": "related", "status": "open"}
	]}]`, 0)
	record, err := NewCLI(runner, "").Show("x")
	if err != nil {
		t.Fatalf("Show err = %v, want nil", err)
	}

	if got := BlockersOf(record); !reflect.DeepEqual(got, []string{"b1"}) {
		t.Errorf("BlockersOf = %v, want [b1]", got)
	}
	// The show shape carries no list-shape fields, so it contributes no
	// listing edge even when the blocker is itself listed.
	if got := BlockingEdges([]Record{record, {ID: "b1"}}); len(got) != 0 {
		t.Errorf("BlockingEdges over a show-shape record = %v, want no edges", got)
	}
}

func TestCausedByNonBlockingAndIDs(t *testing.T) {
	listRec := Record{
		ID:     "defect-1",
		Status: "open",
		Dependencies: []Dependency{
			{IssueID: "defect-1", DependsOnID: "epic-1", Type: CausedByDependency},
		},
	}
	epicRec := Record{ID: "epic-1", Status: "open"}

	if got := BlockingEdges([]Record{listRec, epicRec}); len(got) != 0 {
		t.Errorf("BlockingEdges = %v, want empty (caused-by must be non-blocking)", got)
	}
	if got := CausedByIDs(listRec); !reflect.DeepEqual(got, []string{"epic-1"}) {
		t.Errorf("CausedByIDs(listRec) = %v, want [epic-1]", got)
	}

	showRec := Record{
		ID:     "defect-2",
		Status: "open",
		Dependencies: []Dependency{
			{ID: "epic-2", DependencyType: CausedByDependency, Status: "open"},
			{ID: "b-1", DependencyType: BlockingDependency, Status: "open"},
		},
	}
	if got := BlockersOf(showRec); !reflect.DeepEqual(got, []string{"b-1"}) {
		t.Errorf("BlockersOf(showRec) = %v, want [b-1]", got)
	}
	if got := CausedByIDs(showRec); !reflect.DeepEqual(got, []string{"epic-2"}) {
		t.Errorf("CausedByIDs(showRec) = %v, want [epic-2]", got)
	}
}
