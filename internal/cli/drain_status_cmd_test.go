package cli

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/events"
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

// @spec-ref: openspec/specs/lotan/cli/spec.md#`drain status` is the CLI-owned drain measurement
// @spec-ref: openspec/specs/lotan/cli/spec.md#Versioned JSON document schemas and CLI environment variables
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

// TestCloseoutSurfacesInDrainStatusAndStatus: a drain whose epic has a
// closeout in flight reads active in `drain status` and shows its stage and
// URLs there and in `status`, in text and JSON alike.
// @spec-ref: openspec/specs/lotan/cli/spec.md#`drain status` is the CLI-owned drain measurement
// @spec-ref: openspec/specs/lotan/cli/spec.md#status surfaces active epic closeouts and lifecycle release policy
func TestCloseoutSurfacesInDrainStatusAndStatus(t *testing.T) {
	opts := drainOptions(t, "drains")
	fake := drainStatusFake(t)
	fake.Statuses["a-todo"] = beads.StatusClosed
	fake.Statuses["a-held"] = beads.StatusClosed
	mustDrain(t, opts, "add", "A")
	if _, err := focusLockStoreFor(t, opts).Record(config.SchedulerRunID, events.EpicCloseoutUpdated, map[string]any{
		"epic": "A", "stage": "awaiting-release-pr", "pr_number": 7, "pr_url": "https://example.test/pr/7",
		"release_pr_number": 9, "release_pr_url": "https://example.test/pr/9", "detail": "needs a human",
	}, events.ActorScheduler); err != nil {
		t.Fatalf("record closeout: %v", err)
	}
	const line = "closeout: awaiting-release-pr (PR #7 https://example.test/pr/7, release PR #9 https://example.test/pr/9) \u2014 needs a human"

	text := mustDrain(t, opts, "status")
	if !strings.Contains(text, "  "+line+"\n") || strings.Contains(text, ", done") {
		t.Fatalf("drain status text:\n%s", text)
	}
	code, out, errOut := drainRun(opts, "status")
	if code != exitOK || !strings.Contains(out, "\n    "+line+"\n") {
		t.Fatalf("status = %d, %q:\n%s", code, errOut, out)
	}
	opts.json = true
	var report drainstatus.Report
	if err := json.Unmarshal([]byte(mustDrain(t, opts, "status")), &report); err != nil {
		t.Fatalf("drain status --json: %v", err)
	}
	if e := report.Entries[0]; e.Done || e.Closeout == nil || e.Closeout.Stage != "awaiting-release-pr" || e.Closeout.PRURL != "https://example.test/pr/7" || e.Closeout.ReleasePRURL != "https://example.test/pr/9" {
		t.Fatalf("drain status --json entry = %+v closeout = %+v", e, e.Closeout)
	}
	code, out, errOut = drainRun(opts, "status")
	if code != exitOK {
		t.Fatalf("status --json = %d: %q", code, errOut)
	}
	var doc struct {
		Drains []struct {
			ID       string `json:"id"`
			Closeout *struct {
				Stage        string `json:"stage"`
				PRURL        string `json:"pr_url"`
				ReleasePRURL string `json:"release_pr_url"`
			} `json:"closeout"`
		} `json:"drains"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("status --json: %v", err)
	}
	if len(doc.Drains) != 1 || doc.Drains[0].Closeout == nil || doc.Drains[0].Closeout.Stage != "awaiting-release-pr" || doc.Drains[0].Closeout.PRURL != "https://example.test/pr/7" || doc.Drains[0].Closeout.ReleasePRURL != "https://example.test/pr/9" {
		t.Fatalf("status --json drains = %+v", doc.Drains)
	}
}
