package beads

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

// This file pins the typed decode in decode.go: real-shaped bd payloads land
// in the right Record fields, a field of the wrong JSON type fails the call
// loudly instead of being coerced, and the Fake's builder agrees with the
// decoder field for field.

// realShowPayload is a `bd show --json` body in the shape bd emits: its
// dependencies carry id / dependency_type / status, alongside fields Record
// does not decode (which must be ignored, not refused).
//
// HAND-WRITTEN ON PURPOSE. Generating it from a Record would make the
// Fake-agreement test below a tautology.
const realShowPayload = `[
  {
    "id": "tevel-l61",
    "title": "Wire the thing",
    "description": "long text",
    "external_ref": "gh-358",
    "notes": "openspec=epic-x",
    "status": "in_progress",
    "priority": 2,
    "issue_type": "task",
    "assignee": "someone",
    "owner": null,
    "created_at": "2026-03-04T05:06:07Z",
    "updated_at": "2026-03-05T00:00:00Z",
    "labels": ["auto", "domain:rust"],
    "parent": "tevel-e1",
    "dependency_count": 4,
    "dependencies": [
      {"id": "tevel-open", "title": "x", "status": "open", "priority": 1, "dependency_type": "blocks"},
      {"id": "tevel-done", "title": "x", "status": "closed", "priority": 1, "dependency_type": "blocks"},
      {"id": "tevel-wip", "title": "x", "status": "in_progress", "priority": 1, "dependency_type": "blocks"},
      {"id": "tevel-e1", "title": "x", "status": "open", "priority": 1, "dependency_type": "parent-child"},
      {"id": "tevel-rel", "title": "x", "status": "open", "priority": 1, "dependency_type": "related"}
    ]
  }
]`

// realListPayload is a `bd list --json` body: its dependencies carry the
// OTHER shape bd uses (issue_id / depends_on_id / type), which decodes into
// IssueID / DependsOnID / Type (what BlockingEdges reads), leaves the
// show-shape fields empty so BlockersOf sees no edge, and must NOT fail the
// decode.
const realListPayload = `[
  {
    "id": "tevel-a",
    "title": "A",
    "status": "open",
    "priority": 0,
    "issue_type": "epic",
    "created_at": "2026-01-01T00:00:00Z",
    "dependencies": [
      {"issue_id": "tevel-a", "depends_on_id": "tevel-z", "type": "blocks", "created_at": "2026-01-01T00:00:00Z"}
    ]
  },
  {
    "id": "tevel-a.1",
    "title": "A child",
    "status": "open",
    "priority": 3,
    "issue_type": "task",
    "labels": null,
    "parent": "tevel-a",
    "created_at": "2026-01-02T00:00:00Z"
  }
]`

func intp(n int) *int { return &n }

func TestCLIShowDecodesARealShowPayload(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-l61"}, realShowPayload, 0)

	got, err := NewCLI(runner, "").Show("tevel-l61")
	if err != nil {
		t.Fatalf("Show err = %v, want nil", err)
	}
	want := Record{
		ID:          "tevel-l61",
		Title:       "Wire the thing",
		Description: "long text",
		ExternalRef: "gh-358",
		Notes:       "openspec=epic-x",
		Status:      "in_progress",
		IssueType:   "task",
		Priority:    intp(2),
		Labels:      []string{"auto", "domain:rust"},
		CreatedAt:   "2026-03-04T05:06:07Z",
		Parent:      "tevel-e1",
		Dependencies: []Dependency{
			{ID: "tevel-open", DependencyType: "blocks", Status: "open"},
			{ID: "tevel-done", DependencyType: "blocks", Status: "closed"},
			{ID: "tevel-wip", DependencyType: "blocks", Status: "in_progress"},
			{ID: "tevel-e1", DependencyType: "parent-child", Status: "open"},
			{ID: "tevel-rel", DependencyType: "related", Status: "open"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Show =\n%+v\nwant\n%+v", got, want)
	}
}

// Only unsatisfied "blocks" edges hold a bead up: closed blockers, the
// parent-child edge and the related edge are all excluded.
func TestCLIBlockersFromARealShowPayloadAreOnlyTheOpenBlocksEdges(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-l61"}, realShowPayload, 0)

	got, err := NewCLI(runner, "").Blockers("tevel-l61")
	if err != nil {
		t.Fatalf("Blockers err = %v, want nil", err)
	}
	if want := []string{"tevel-open", "tevel-wip"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Blockers = %v, want %v", got, want)
	}
}

func TestCLIUnfinishedDecodesARealListPayload(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "list"}, realListPayload, 0)

	got, err := NewCLI(runner, "").Unfinished()
	if err != nil {
		t.Fatalf("Unfinished err = %v, want nil (the list-shape dependency must not fail the decode)", err)
	}
	want := []Record{
		{
			ID: "tevel-a", Title: "A", Status: "open", IssueType: "epic", Priority: intp(0),
			CreatedAt:    "2026-01-01T00:00:00Z",
			Dependencies: []Dependency{{IssueID: "tevel-a", DependsOnID: "tevel-z", Type: "blocks"}},
		},
		{
			ID: "tevel-a.1", Title: "A child", Status: "open", IssueType: "task", Priority: intp(3),
			Parent: "tevel-a", CreatedAt: "2026-01-02T00:00:00Z",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Unfinished =\n%+v\nwant\n%+v", got, want)
	}
	if blockers := BlockersOf(got[0]); len(blockers) != 0 {
		t.Errorf("BlockersOf(list-shape record) = %v, want none (list-shape deps leave the show-shape fields empty)", blockers)
	}
}

// Absent and null fields are the zero value: nil Priority, nil Labels, "".
func TestCLIAbsentAndNullFieldsDecodeToZeroValues(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "ready"},
		`[{"id":"a"},{"id":"b","title":null,"priority":null,"labels":null,"parent":null,"dependencies":null,"metadata":null}]`, 0)

	got, err := NewCLI(runner, "").Ready()
	if err != nil {
		t.Fatalf("Ready err = %v, want nil", err)
	}
	if want := []Record{{ID: "a"}, {ID: "b"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("Ready = %+v, want %+v", got, want)
	}
}

// A field of the wrong JSON type is NOT coerced (the map era iterated a
// string labels value per rune, and read a fractional priority as 99): the
// whole call fails as errs.ErrBeads naming the bd command.
func TestCLIAWrongTypedFieldFailsTheCallNamingTheCommand(t *testing.T) {
	cases := map[string]string{
		"string labels":          `{"id":"x","labels":"abc"}`,
		"labels with a number":   `[{"id":"x","labels":["a",1]}]`,
		"fractional priority":    `[{"id":"x","priority":1.5}]`,
		"string priority":        `[{"id":"x","priority":"1"}]`,
		"bool priority":          `[{"id":"x","priority":true}]`,
		"numeric id":             `[{"id":7}]`,
		"numeric description":    `[{"id":"x","description":7}]`,
		"numeric external_ref":   `[{"id":"x","external_ref":7}]`,
		"numeric notes":          `[{"id":"x","notes":7}]`,
		"object status":          `[{"id":"x","status":{"a":1}}]`,
		"string dependencies":    `[{"id":"x","dependencies":"tevel-b"}]`,
		"string dependency item": `[{"id":"x","dependencies":["tevel-b"]}]`,
		"bad record after good":  `[{"id":"ok"},{"id":"x","labels":"abc"}]`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"bd", "ready"}, payload, 0)

			got, err := NewCLI(runner, "").Ready()
			if err == nil {
				t.Fatalf("Ready = %+v, err = nil; want errs.ErrBeads", got)
			}
			if !errors.Is(err, errs.ErrBeads) {
				t.Errorf("errors.Is(err, errs.ErrBeads) = false (err = %v)", err)
			}
			if want := "bd ready --json --limit 0 returned a record shachar cannot read"; !strings.Contains(err.Error(), want) {
				t.Errorf("err = %q, want it to contain %q", err.Error(), want)
			}
		})
	}
}

// Every bare top-level scalar is the loud "bare top-level <kind>" refusal,
// with the kind classified from the value's first byte.
func TestCLIBareTopLevelScalarsNameTheirKind(t *testing.T) {
	cases := map[string]string{
		"null":  "null",
		"true":  "bool",
		"false": "bool",
		"42":    "number",
		"-1":    "number",
		"1.5e3": "number",
	}
	for payload, kind := range cases {
		t.Run(payload, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"bd", "ready"}, payload, 0)

			_, err := NewCLI(runner, "").Ready()
			if !errors.Is(err, errs.ErrBeads) {
				t.Fatalf("err = %v, want errs.ErrBeads", err)
			}
			if want := "returned a bare top-level " + kind + ","; !strings.Contains(err.Error(), want) {
				t.Errorf("err = %q, want it to contain %q", err.Error(), want)
			}
		})
	}
}

// The same bead, as bd's JSON and as the Fake's builder, must be the SAME
// Record — the Fake is a faithful double only if a consumer cannot tell the
// two apart.
func TestCLIAndFakeBeadAgree(t *testing.T) {
	const payload = `[{
	  "id": "tevel-a1",
	  "title": "Do a thing",
	  "status": "in_progress",
	  "priority": 2,
	  "labels": ["auto", "domain:agentic"],
	  "created_at": "2020-01-01",
	  "parent": "tevel-e1",
	  "issue_type": "task",
	  "assignee": {"id": "tevel-b"},
	  "dependencies": [
	    {"id": "tevel-b", "dependency_type": "blocks", "status": "open"}
	  ]
	}]`
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show"}, payload, 0)
	fromCLI, err := NewCLI(runner, "").Show("tevel-a1")
	if err != nil {
		t.Fatalf("Show err = %v", err)
	}

	fromFake := Bead("tevel-a1", "Do a thing",
		WithStatus(StatusInProgress),
		WithPriority(2),
		WithLabels([]string{"auto", "domain:agentic"}),
		WithCreatedAt("2020-01-01"),
		WithField("parent", "tevel-e1"),
		WithField("issue_type", "task"),
		WithField("dependencies", []Dependency{{ID: "tevel-b", DependencyType: "blocks", Status: "open"}}),
	)
	if !reflect.DeepEqual(fromCLI, fromFake) {
		t.Errorf("CLI and Fake disagree:\nCLI  %+v\nFake %+v", fromCLI, fromFake)
	}

	// And the defaults: bd's JSON for a bead carrying exactly Bead's
	// defaults decodes to Bead(id, title) unmodified.
	runner = &process.RecordingRunner{}
	runner.Register([]string{"bd", "show"},
		`{"id":"x","title":"t","status":"open","priority":1,"labels":["auto"],"created_at":"2026-01-01"}`, 0)
	fromCLI, err = NewCLI(runner, "").Show("x")
	if err != nil {
		t.Fatalf("Show err = %v", err)
	}
	if want := Bead("x", "t"); !reflect.DeepEqual(fromCLI, want) {
		t.Errorf("CLI defaults = %+v, want Bead defaults %+v", fromCLI, want)
	}

	// An empty label list stays empty (not nil) on both sides.
	runner = &process.RecordingRunner{}
	runner.Register([]string{"bd", "show"}, `{"id":"x","title":"t","status":"open","priority":1,"labels":[],"created_at":"2026-01-01"}`, 0)
	fromCLI, err = NewCLI(runner, "").Show("x")
	if err != nil {
		t.Fatalf("Show err = %v", err)
	}
	if want := Bead("x", "t", WithLabels([]any{})); !reflect.DeepEqual(fromCLI, want) {
		t.Errorf("CLI empty labels = %#v, want %#v", fromCLI.Labels, want.Labels)
	}
}

func TestCLIMetadataNeverFailsTheDecode(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "ready"}, `[
{"id":"m1"},
{"id":"m2","metadata":null},
{"id":"m3","metadata":{"deploy_run":"tevel-run1"}},
{"id":"m4","metadata":{"deploy_run":7}},
{"id":"m5","metadata":{"deploy_run":null}},
{"id":"m6","metadata":"text"},
{"id":"m7","metadata":[1,2]},
{"id":"m8","metadata":3}]`, 0)

	got, err := NewCLI(runner, "").Ready()
	if err != nil {
		t.Fatalf("Ready err = %v, want nil", err)
	}
	if len(got) != 8 {
		t.Fatalf("len = %d, want 8", len(got))
	}
	for _, r := range got {
		want := ""
		if r.ID == "m3" {
			want = "tevel-run1"
		}
		if r.DeployRun() != want {
			t.Errorf("%s DeployRun() = %q, want %q", r.ID, r.DeployRun(), want)
		}
	}
	if got[0].Metadata != nil || got[1].Metadata != nil {
		t.Errorf("absent/null metadata = %q / %q, want nil", got[0].Metadata, got[1].Metadata)
	}
}

func TestCLIAndFakeAgreeOnDeployRun(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show"}, `{"id":"x","metadata":{"deploy_run":"tevel-run1"}}`, 0)
	fromCLI, err := NewCLI(runner, "").Show("x")
	if err != nil {
		t.Fatalf("Show err = %v", err)
	}
	if fromFake := Bead("x", "t", WithDeployRun("tevel-run1")); fromCLI.DeployRun() != fromFake.DeployRun() || fromCLI.DeployRun() != "tevel-run1" {
		t.Errorf("CLI %q, Fake %q, want both tevel-run1", fromCLI.DeployRun(), fromFake.DeployRun())
	}
}
