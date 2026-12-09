package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/testutil"
)

// drainStatusFake adds to drainFake an epic tree with a closed, a workable and
// a no-auto child, so the report has something to measure.
func drainStatusFake(t *testing.T) *beads.Fake {
	t.Helper()
	fake := drainFake(t)
	fake.ChildrenByParent["A"] = []beads.Record{
		beads.Bead("a-done", "Finished work"),
		beads.Bead("a-todo", "Open work"),
		beads.Bead("a-held", "Held work", beads.WithLabels([]string{"auto", "no-auto"})),
	}
	fake.Statuses["a-done"] = beads.StatusClosed
	return fake
}

func TestDrainStatusTextAndJSON(t *testing.T) {
	opts := drainOptions(t, "drains")
	drainStatusFake(t)
	mustDrain(t, opts, "add", "A", "--max-priority", "2")
	mustDrain(t, opts, "add", "solo")

	text := mustDrain(t, opts, "status")
	testutil.Golden(t, "testdata/drain/status.txt.golden", []byte(text))

	opts.json = true
	doc := mustDrain(t, opts, "status")
	testutil.Golden(t, "testdata/drain/status.json.golden", []byte(doc))
	var report drainstatus.Report
	if err := json.Unmarshal([]byte(doc), &report); err != nil {
		t.Fatalf("status --json: %v", err)
	}
	if report.Schema != drainstatus.Schema || report.Mode != "drains" || len(report.Entries) != 2 {
		t.Fatalf("report = %+v", report)
	}
	if got := mustDrain(t, drainOptions(t, "drains"), "status", "--json"); !strings.Contains(got, drainstatus.Schema) {
		t.Fatalf("status --json after the verb = %q", got)
	}
}

func TestDrainStatusOneEntryAndUnknownID(t *testing.T) {
	opts := drainOptions(t, "")
	drainStatusFake(t)
	mustDrain(t, opts, "add", "A")
	opts.json = true
	var report drainstatus.Report
	if err := json.Unmarshal([]byte(mustDrain(t, opts, "status", "A")), &report); err != nil {
		t.Fatalf("status A --json: %v", err)
	}
	if report.Mode != "drains" || len(report.Entries) != 1 || report.Entries[0].ID != "A" || report.Entries[0].Total != 3 || report.Entries[0].Closed != 1 || report.Entries[0].Workable != 2 || !reflect.DeepEqual(report.Entries[0].NoAuto, []string{"a-held"}) {
		t.Fatalf("report = %+v", report)
	}
	expectDrainRefusal(t, opts, exitError, "status", "B")
}

func TestDrainStatusTrackerFailureAndEmpty(t *testing.T) {
	opts := drainOptions(t, "drains")
	fake := drainStatusFake(t)
	if out := mustDrain(t, opts, "status"); out == "" {
		t.Fatal("empty status printed nothing")
	}
	mustDrain(t, opts, "add", "A")
	fake.ShowErrors = map[string]error{"A": beads.ErrNotFound}
	expectDrainRefusal(t, opts, exitError, "status")
}
