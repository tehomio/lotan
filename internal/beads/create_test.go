package beads

import (
	"errors"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

func TestCLICreateChildArgvAndDecode(t *testing.T) {
	p1 := 1
	var gotArgv []string
	runner := stubRunner(func(argv []string, _ process.Options) (process.CommandResult, error) {
		gotArgv = append([]string(nil), argv...)
		return process.CommandResult{
			Argv:   argv,
			Stdout: `{"id":"lotan-64ns.9","title":"Fix missing gate","description":"acceptance-dedup: acceptance:lotan-64ns:abc123:g1","status":"open","issue_type":"task","priority":1,"labels":["acceptance-remediation","persona:senior-engineer"]}`,
		}, nil
	})

	rec, err := NewCLI(runner, "").CreateChild(CreateRequest{
		Title:       "  Fix missing gate ",
		Description: "acceptance-dedup: acceptance:lotan-64ns:abc123:g1",
		Priority:    &p1,
		Labels:      []string{"acceptance-remediation", "persona:senior-engineer", "acceptance-remediation", " "},
		Parent:      "lotan-64ns",
		Blockers:    []string{"lotan-64ns.1", "lotan-64ns.1"},
	})
	if err != nil {
		t.Fatalf("CreateChild() err = %v, want nil", err)
	}
	wantArgv := []string{
		"bd", "create",
		"--json",
		"--type=task",
		"--parent=lotan-64ns",
		"--priority=1",
		"--description=acceptance-dedup: acceptance:lotan-64ns:abc123:g1",
		"--labels=acceptance-remediation,persona:senior-engineer",
		"--deps=blocked-by:lotan-64ns.1",
		"--",
		"Fix missing gate",
	}
	if !reflect.DeepEqual(gotArgv, wantArgv) {
		t.Errorf("argv = %q, want %q", gotArgv, wantArgv)
	}
	if rec.ID != "lotan-64ns.9" || rec.Parent != "lotan-64ns" || rec.Description != "acceptance-dedup: acceptance:lotan-64ns:abc123:g1" {
		t.Errorf("record = %+v", rec)
	}
}

func TestCLICreateChildValidationRefusesInvalidInputsWithoutRunningBd(t *testing.T) {
	badP := 9
	cases := []struct {
		name string
		req  CreateRequest
	}{
		{"empty title", CreateRequest{Title: "   "}},
		{"invalid parent", CreateRequest{Title: "ok", Parent: "--evil"}},
		{"invalid priority", CreateRequest{Title: "ok", Priority: &badP}},
		{"invalid blocker", CreateRequest{Title: "ok", Blockers: []string{"-bad"}}},
		{"label with comma", CreateRequest{Title: "ok", Labels: []string{"a,b"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			_, err := NewCLI(runner, "").CreateChild(tc.req)
			if !errors.Is(err, errs.ErrBeads) {
				t.Errorf("err = %v, want errs.ErrBeads", err)
			}
			if len(runner.Calls) != 0 {
				t.Errorf("ran bd on invalid request: %v", runner.Calls)
			}
		})
	}
}

func TestFakeCreateChildRecordsAndStoresChild(t *testing.T) {
	fake := NewFake()
	p1 := 1
	rec, err := fake.CreateChild(CreateRequest{
		Title:       "Remediate gap",
		Description: "acceptance-dedup: acceptance:epic-1:abcd1234:g1",
		Parent:      "epic-1",
		Priority:    &p1,
		Labels:      []string{"acceptance-remediation"},
		Blockers:    []string{"epic-1.2"},
	})
	if err != nil {
		t.Fatalf("CreateChild() err = %v", err)
	}
	if rec.ID != "epic-1.c1" || rec.Parent != "epic-1" || rec.Status != StatusOpen || rec.IssueType != "task" {
		t.Fatalf("unexpected record: %+v", rec)
	}
	if len(fake.Created) != 1 || fake.Created[0].Title != "Remediate gap" {
		t.Fatalf("Created = %+v", fake.Created)
	}
	shown, err := fake.Show(rec.ID)
	if err != nil || shown.Description != rec.Description {
		t.Fatalf("Show(%s) = (%+v, %v)", rec.ID, shown, err)
	}
	children, err := fake.Children("epic-1")
	if err != nil || len(children) != 1 || children[0].ID != rec.ID {
		t.Fatalf("Children(epic-1) = (%+v, %v)", children, err)
	}

	wantErr := errs.Beadsf("create boom")
	fake.CreateError = wantErr
	if _, err := fake.CreateChild(CreateRequest{Title: "should fail", Parent: "epic-1"}); !errors.Is(err, wantErr) {
		t.Fatalf("CreateChild with CreateError = %v, want %v", err, wantErr)
	}
	if len(fake.Created) != 1 {
		t.Errorf("CreateError should not record request, len(Created) = %d", len(fake.Created))
	}
}
