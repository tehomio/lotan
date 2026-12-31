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

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain status` is the CLI-owned drain measurement
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#Versioned JSON document schemas and CLI environment variables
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
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain status` is the CLI-owned drain measurement
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#status surfaces active epic closeouts and lifecycle release policy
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

func TestDrainStatusReportsFleetIdleWaitingForDecisions(t *testing.T) {
	t.Run("0 workable with pending question and human-gated park reports fleet idle", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		fake.ChildrenByParent["A"] = []beads.Record{
			beads.Bead("a-q", "Question bead", beads.WithStatus(beads.StatusInProgress)),
			beads.Bead("a-parked", "Parked bead", beads.WithStatus(beads.StatusBlocked), beads.WithLabels([]string{"needs-human"})),
		}
		fake.Statuses["a-q"] = beads.StatusInProgress
		fake.Statuses["a-parked"] = beads.StatusBlocked
		mustDrain(t, opts, "add", "A")

		st := focusLockStoreFor(t, opts)
		// Run waiting on an owner question (active pane, NeedsInput == true).
		if _, err := st.Record("run-q", events.RunClaimed, map[string]any{"bead": "a-q", "title": "Question bead"}, events.ActorScheduler); err != nil {
			t.Fatalf("record claim run-q: %v", err)
		}
		if _, err := st.Record("run-q", events.RunSpawned, map[string]any{"pane_id": "p1"}, events.ActorScheduler); err != nil {
			t.Fatalf("record spawn run-q: %v", err)
		}
		if _, err := st.Record("run-q", events.InputRequested, map[string]any{"question_id": "q-1", "question": "Approve $50 spend?"}, events.ActorWorker); err != nil {
			t.Fatalf("record question: %v", err)
		}
		// Run parked waiting on a person.
		if _, err := st.Record("run-p", events.RunClaimed, map[string]any{"bead": "a-parked", "title": "Parked bead"}, events.ActorScheduler); err != nil {
			t.Fatalf("record claim run-p: %v", err)
		}
		if _, err := st.Record("run-p", events.RunBlocked, map[string]any{"reason": "needs human decision"}, events.ActorScheduler); err != nil {
			t.Fatalf("record block run-p: %v", err)
		}
		if _, err := st.Record("run-p", events.RunLost, map[string]any{}, events.ActorScheduler); err != nil {
			t.Fatalf("record lost run-p: %v", err)
		}
		if _, err := st.Record("run-p", events.RunParked, map[string]any{
			"label":      "needs-human",
			"human_gate": map[string]any{"kind": "needs-spec", "action": "approve waiver", "blockers": []any{}},
		}, events.ActorScheduler); err != nil {
			t.Fatalf("record park run-p: %v", err)
		}

		text := mustDrain(t, opts, "status")
		wantLine := "the fleet is idle, it waits for: a-q: Approve $50 spend?; a-parked: approve waiver\n"
		if !strings.Contains(text, wantLine) {
			t.Fatalf("expected fleet-idle line %q in text output:\n%s", wantLine, text)
		}

		opts.json = true
		var report drainstatus.Report
		if err := json.Unmarshal([]byte(mustDrain(t, opts, "status")), &report); err != nil {
			t.Fatalf("drain status --json: %v", err)
		}
		wantReasons := []string{"a-q: Approve $50 spend?", "a-parked: approve waiver"}
		if !reflect.DeepEqual(report.IdleWaitingFor, wantReasons) {
			t.Fatalf("JSON idle_waiting_for = %#v, want %#v", report.IdleWaitingFor, wantReasons)
		}
	})

	t.Run("active working run omits fleet idle line", func(t *testing.T) {
		// 0 workable beads, but an active working (non-parked, non-input) run exists -> omit line.
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		fake.ChildrenByParent["A"] = []beads.Record{
			beads.Bead("a-wip", "Working bead", beads.WithStatus(beads.StatusInProgress)),
			beads.Bead("a-held", "Held bead", beads.WithStatus(beads.StatusBlocked), beads.WithLabels([]string{"needs-human"})),
		}
		fake.Statuses["a-wip"] = beads.StatusInProgress
		fake.Statuses["a-held"] = beads.StatusBlocked
		mustDrain(t, opts, "add", "A")
		st := focusLockStoreFor(t, opts)
		if _, err := st.Record("run-wip", events.RunClaimed, map[string]any{"bead": "a-wip", "title": "Working bead"}, events.ActorScheduler); err != nil {
			t.Fatalf("record claim run-wip: %v", err)
		}
		if _, err := st.Record("run-wip", events.RunSpawned, map[string]any{"pane_id": "p2"}, events.ActorScheduler); err != nil {
			t.Fatalf("record spawn run-wip: %v", err)
		}
		if got := mustDrain(t, opts, "status"); strings.Contains(got, "the fleet is idle, it waits for:") {
			t.Fatalf("active working run should suppress fleet-idle line:\n%s", got)
		}
	})

	t.Run("filtered drain status judges fleet idleness across all active drains", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		fake.ChildrenByParent["A"] = []beads.Record{
			beads.Bead("a-held", "Held bead", beads.WithStatus(beads.StatusBlocked), beads.WithLabels([]string{"needs-human"})),
		}
		fake.Statuses["a-held"] = beads.StatusBlocked
		fake.ChildrenByParent["B"] = []beads.Record{
			beads.Bead("b-open", "Workable bead", beads.WithStatus(beads.StatusOpen)),
		}
		fake.Statuses["b-open"] = beads.StatusOpen
		mustDrain(t, opts, "add", "A")
		mustDrain(t, opts, "add", "B")

		if got := mustDrain(t, opts, "status", "A"); strings.Contains(got, "the fleet is idle, it waits for:") {
			t.Fatalf("filtered status A must omit fleet-idle line while drain B has workable work:\n%s", got)
		}
		jsonOpts := opts
		jsonOpts.json = true
		var report drainstatus.Report
		if err := json.Unmarshal([]byte(mustDrain(t, jsonOpts, "status", "A")), &report); err != nil {
			t.Fatalf("drain status A --json: %v", err)
		}
		if len(report.Entries) != 1 || report.Entries[0].ID != "A" {
			t.Fatalf("filtered JSON entries = %+v, want only A", report.Entries)
		}
		if len(report.IdleWaitingFor) != 0 {
			t.Fatalf("filtered JSON idle_waiting_for = %#v, want empty while drain B is workable", report.IdleWaitingFor)
		}

		// Once B has no workable work left, filtered status A reports the idle fleet.
		fake.ChildrenByParent["B"] = []beads.Record{
			beads.Bead("b-open", "Workable bead", beads.WithStatus(beads.StatusClosed)),
		}
		fake.Statuses["b-open"] = beads.StatusClosed
		if got := mustDrain(t, opts, "status", "A"); !strings.Contains(got, "the fleet is idle, it waits for: a-held (needs-human)\n") {
			t.Fatalf("filtered status A should report fleet idle once all drains have 0 workable:\n%s", got)
		}

		// If unrelated drain B cannot be read, filtered status A still succeeds
		// (exit 0) and omits the fleet-idle line / idle_waiting_for because
		// idleness across all drains cannot be proved.
		if fake.ShowErrors == nil {
			fake.ShowErrors = map[string]error{}
		}
		fake.ShowErrors["B"] = beads.ErrNotFound
		if got := mustDrain(t, opts, "status", "A"); strings.Contains(got, "the fleet is idle, it waits for:") {
			t.Fatalf("filtered status A must omit fleet-idle line when drain B fails to measure:\n%s", got)
		}
		var unproved drainstatus.Report
		if err := json.Unmarshal([]byte(mustDrain(t, jsonOpts, "status", "A")), &unproved); err != nil {
			t.Fatalf("drain status A --json with unreadable B: %v", err)
		}
		if len(unproved.Entries) != 1 || unproved.Entries[0].ID != "A" {
			t.Fatalf("filtered JSON entries with unreadable B = %+v, want only A", unproved.Entries)
		}
		if len(unproved.IdleWaitingFor) != 0 {
			t.Fatalf("filtered JSON idle_waiting_for with unreadable B = %#v, want empty", unproved.IdleWaitingFor)
		}
	})
}
