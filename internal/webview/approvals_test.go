package webview

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
)

// researchRun journals a Research run for bead in domain, then sets its phase
// and the extra events.
func (f *fixture) researchRun(runID, bead, domain, phase string, extra ...ev) {
	f.t.Helper()
	evs := []ev{
		{event: events.RunClaimed, data: map[string]any{
			"bead": bead, "title": "title of " + bead, "domain": domain,
			events.RunClaimedWorkflowKey: events.WorkflowResearch,
		}},
		spawned("pane-" + runID),
		{event: events.WorkerPhase, actor: events.ActorWorker, data: map[string]any{"phase": phase}},
	}
	f.journal(runID, append(evs, extra...)...)
}

// approvalFixture is alpha with run-r, a Research run on g-r (root root-r) at
// the approval step asking q-a.
func approvalFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.registration = reg("alpha", nil)
	f.researchRun("run-r", "g-r", "alpha", PhaseResearchApproval, question("q-a", "approve?", "approve", "abandon"))
	f.goals["g-r"] = "root-r"
	return f
}

func finding(id, key string, opts ...beads.BeadOption) beads.Record {
	return beads.Bead(id, "finding "+id, append([]beads.BeadOption{
		beads.WithField("metadata", `{"offload_key":"`+key+`"}`),
	}, opts...)...)
}

func findingIDs(fs []FindingView) (ids, severities []string) {
	for _, f := range fs {
		ids = append(ids, f.ID)
		severities = append(severities, f.Severity)
	}
	return ids, severities
}

// @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Research approval queue view
func TestResearchApprovalListsOnlyOpenFindings(t *testing.T) {
	f := approvalFixture(t)
	in := f.inputs()
	in.ResearchFindings = []beads.Record{
		// Ids run against severity order, and the two highs arrive in reverse id
		// order, so only severity-then-id sorting yields the expected list.
		finding("a-low", "root-r:research:F2", beads.WithStatus("in_progress"), beads.WithPriority(3)),
		finding("m-high2", "root-r:research:F4", beads.WithField("description", "- severity: high")),
		finding("f-done", "root-r:research:F3", beads.WithStatus(beads.StatusClosed)),
		finding("f-decoy", "other-root:research:F9"),
		finding("z-crit", "root-r:research:F1", beads.WithField("description", "intro\n- severity: critical\n")),
		finding("b-high1", "root-r:research:F5", beads.WithField("description", "- severity: high")),
	}
	before := slices.Clone(in.ResearchFindings)

	alpha := Compose(in).Fleet
	if len(alpha.ResearchApprovals) != 1 {
		t.Fatalf("approvals = %+v, want one", alpha.ResearchApprovals)
	}
	a := alpha.ResearchApprovals[0]
	asked := in.Board.Runs["run-r"].PendingQuestions()
	if len(asked) != 1 || asked[0].AskedAt == "" {
		t.Fatalf("board questions = %+v", asked)
	}
	if a.RunID != "run-r" || a.Root != "root-r" || a.Title != "title of g-r" || a.WaitingSince != asked[0].AskedAt {
		t.Fatalf("approval = %+v, want run-r/root-r/title of g-r/%s", a, asked[0].AskedAt)
	}
	ids, sev := findingIDs(a.Findings)
	wantIDs := []string{"z-crit", "b-high1", "m-high2", "a-low"}
	wantSev := []string{"critical", "high", "high", "low"}
	if !slices.Equal(ids, wantIDs) || !slices.Equal(sev, wantSev) {
		t.Fatalf("findings = %v %v, want %v %v", ids, sev, wantIDs, wantSev)
	}
	if a.Findings[3].Status != "in_progress" || a.Findings[0].Title != "finding z-crit" {
		t.Fatalf("finding fields = %+v", a.Findings)
	}
	if !slices.EqualFunc(in.ResearchFindings, before, func(x, y beads.Record) bool { return x.ID == y.ID }) {
		t.Fatal("Compose reordered Inputs.ResearchFindings")
	}
}

// @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Research approval queue view
func TestResearchApprovalSkipsOtherSteps(t *testing.T) {
	f := newFixture(t)
	f.registration = reg("alpha", nil)
	f.researchRun("run-pub", "g-p", "alpha", "research.publish", question("q-p", "publish?"))
	f.run("run-build", "g-b", "alpha", spawned("pane-b"),
		ev{event: events.WorkerPhase, actor: events.ActorWorker, data: map[string]any{"phase": PhaseResearchApproval}})
	f.researchRun("run-beta", "g-x", "beta", PhaseResearchApproval)
	f.goals["g-p"], f.goals["g-x"] = "root-p", "root-x"

	v := Compose(f.inputs())
	approvals := v.Fleet.ResearchApprovals
	if len(approvals) != 1 || approvals[0].RunID != "run-beta" || approvals[0].Root != "root-x" || approvals[0].WaitingSince != "" {
		t.Fatalf("approvals = %+v, want run-beta only, not waiting", approvals)
	}
}

func TestResearchApprovalsEmptyBoardNonNil(t *testing.T) {
	f := newFixture(t)
	f.registration = reg("alpha", nil)
	alpha := Compose(f.inputs()).Fleet
	if alpha.ResearchApprovals == nil || len(alpha.ResearchApprovals) != 0 {
		t.Fatalf("approvals = %#v, want non-nil empty", alpha.ResearchApprovals)
	}
	raw, err := json.Marshal(alpha)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"research_approvals":[]`) {
		t.Fatalf("fleet JSON lacks empty research_approvals: %s", raw)
	}

	listed := Compose(approvalFixture(t).inputs()).Fleet
	raw, err = json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.ResearchApprovals) != 1 || !strings.Contains(string(raw), `"findings":[]`) {
		t.Fatalf("listed run without findings marshals %s", raw)
	}
}

// @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Research approval queue view
func TestResearchApprovalTrackerErrorKeepsRun(t *testing.T) {
	in := approvalFixture(t).inputs()
	in.ResearchFindings = []beads.Record{finding("f-1", "root-r:research:F1")}
	in.TrackerErr = errors.New("x")
	got := Compose(in).Fleet.ResearchApprovals
	if len(got) != 1 || got[0].RunID != "run-r" || got[0].Findings == nil || len(got[0].Findings) != 0 {
		t.Fatalf("approvals = %#v, want run-r with non-nil empty findings", got)
	}
}

func TestFindingRoot(t *testing.T) {
	for _, tc := range []struct {
		name, metadata, want string
	}{
		{"valid", `{"offload_key":"root-r:research:F1"}`, "root-r"},
		{"padded", `{"offload_key":"  root-r:research:F1:x "}`, "root-r"},
		{"nil metadata", "", ""},
		{"array metadata", `[]`, ""},
		{"malformed", `{`, ""},
		{"absent key", `{"other":"root-r:research:F1"}`, ""},
		{"non-string key", `{"offload_key":7}`, ""},
		{"build gate", `{"offload_key":"root-r:build:F1"}`, ""},
		{"empty root", `{"offload_key":":research:F1"}`, ""},
		{"two parts", `{"offload_key":"root-r:research"}`, ""},
		{"empty finding id", `{"offload_key":"root-r:research:"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := beads.Bead("f", "t")
			if tc.metadata != "" {
				rec.Metadata = json.RawMessage(tc.metadata)
			}
			if got := FindingRoot(rec); got != tc.want {
				t.Fatalf("FindingRoot(%s) = %q, want %q", tc.metadata, got, tc.want)
			}
		})
	}
}

func TestFindingRecords(t *testing.T) {
	recs := []beads.Record{
		finding("f-2", "root-a:research:F2"),
		beads.Bead("plain", "not a finding"),
		finding("f-1", "root-b:research:F1"),
		finding("f-build", "root-a:build:F3"),
	}
	var ids []string
	for _, r := range FindingRecords(recs) {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"f-2", "f-1"}) {
		t.Fatalf("FindingRecords = %v, want [f-2 f-1]", ids)
	}
	if got := FindingRecords([]beads.Record{beads.Bead("plain", "x")}); got == nil || len(got) != 0 {
		t.Fatalf("FindingRecords of none = %#v, want non-nil empty", got)
	}
	if got := FindingRecords(nil); got == nil {
		t.Fatal("FindingRecords(nil) = nil")
	}
}

func TestFindingSeverity(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  beads.Record
		want string
	}{
		{"description wins", beads.Bead("f", "t", beads.WithPriority(3),
			beads.WithField("description", "- severity: High")), "high"},
		{"unknown falls back to priority", beads.Bead("f", "t", beads.WithPriority(2),
			beads.WithField("description", "- severity: urgent")), "medium"},
		{"neither", beads.Record{ID: "f", Description: "no severity here"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := findingSeverity(tc.rec); got != tc.want {
				t.Fatalf("findingSeverity = %q, want %q", got, tc.want)
			}
		})
	}
}
