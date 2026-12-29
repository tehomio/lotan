package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
)

// attachAudits are the release_run.attach audit rows as "role outcome",
// sorted.
func attachAudits(t *testing.T, st hubstore.Store) []string {
	t.Helper()
	rows, err := st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "release_run.attach"})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ActorRole+" "+row.Outcome)
	}
	slices.Sort(out)
	return out
}

func pendingControlCards(t *testing.T, st hubstore.Store) []hubstore.Approval {
	t.Helper()
	cards, err := st.ListApprovals(context.Background(), hubstore.ApprovalFilter{HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending})
	if err != nil {
		t.Fatal(err)
	}
	return cards
}

func controlBody(doc string) string {
	return `{"control":` + doc + `}`
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub
// @spec-drift-reviewed: lotan-cxpa7.19
func TestTheAttachRouteCreatesReplacesAndThenRefusesApprovedContents(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	base := g.hub(t)
	sup, _, err := hubserver.MintToken(ctx, g.st, "sup", hubserver.RoleSupervisor, []string{"*"}, g.clk.now())
	if err != nil {
		t.Fatal(err)
	}
	attachURL := base + "/api/v1/repos/" + repoID + "/release-plans/" + rcPlan + "/control"
	changed := strings.Replace(lotanControl, `"databaseRollback"`, `"soakMinutes":30,"databaseRollback"`, 1)

	// The supervisor's first document creates the plan's run; the same one
	// again changes nothing.
	code, body := rcCall(t, http.MethodPost, attachURL, sup, controlBody(lotanControl))
	view, _ := body["run"].(map[string]any)
	if code != http.StatusOK || body["created"] != true || view["state"] != hubstore.ReleaseRunPreparing || view["schema"] != hubserver.ReleaseRunSchema {
		t.Fatalf("first attach = %d %v, want 200 with a new preparing run", code, body)
	}
	runID, _ := view["runId"].(string)
	if code, body := rcCall(t, http.MethodPost, attachURL, sup, controlBody(lotanControl)); code != http.StatusOK || body["created"] != false || body["unchanged"] != true {
		t.Fatalf("same attach = %d %v, want 200 unchanged", code, body)
	}
	g.tick(t)
	first := pendingControlCards(t, g.st)
	if len(first) != 1 {
		t.Fatalf("contents cards = %+v, want one for the first document", first)
	}

	// A changed document replaces the unapproved contents and withdraws the
	// card that showed the old ones; the next pass opens one for the new.
	if code, body := rcCall(t, http.MethodPost, attachURL, sup, controlBody(changed)); code != http.StatusOK || body["created"] != false || body["unchanged"] != false {
		t.Fatalf("changed attach = %d %v, want 200 replacing the contents", code, body)
	}
	if old, err := g.st.GetApproval(ctx, first[0].ApprovalID); err != nil || old.Status != hubstore.ApprovalWithdrawn {
		t.Fatalf("old contents card = %+v, %v; want withdrawn", old, err)
	}
	g.tick(t)
	second := pendingControlCards(t, g.st)
	if len(second) != 1 || second[0].ApprovalID == first[0].ApprovalID {
		t.Fatalf("contents cards = %+v, want one new card for the changed document", second)
	}
	if runs, _ := g.st.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{PlanID: rcPlan}); len(runs) != 1 {
		t.Fatalf("runs of the plan = %+v, want one", runs)
	}

	// Once a person approved the contents, attaching is refused and the run
	// keeps them.
	g.approve(t, second[0].ApprovalID)
	g.tick(t)
	bound := g.run(t, runID)
	if bound.ControlDigest == "" {
		t.Fatal("the approved card did not bind the run's digest")
	}
	if code, body := rcCall(t, http.MethodPost, attachURL, sup, controlBody(lotanControl)); code != http.StatusConflict || body["error"] != hubsupervisor.CodeReleaseContentsApproved {
		t.Fatalf("attach after approval = %d %v, want 409 %s", code, body, hubsupervisor.CodeReleaseContentsApproved)
	}
	if after := g.run(t, runID); after.ControlJSON != bound.ControlJSON || after.ControlDigest != bound.ControlDigest {
		t.Fatalf("run after the refused attach = %+v, want it unchanged", after)
	}

	// An invalid document and a terminal plan.
	unknownTarget := strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/nope","after":"merge"}],"databaseRollback"`, 1)
	if _, err := g.st.PutReleasePlan(ctx, hubstore.ReleasePlan{PlanID: "plan-done", HubRepoID: repoID, State: hubstore.ReleasePlanReleased, Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable, CreatedAt: g.clk.now(), UpdatedAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	plans := base + "/api/v1/repos/" + repoID + "/release-plans/"
	if code, body := rcCall(t, http.MethodPost, attachURL, sup, controlBody(unknownTarget)); code != http.StatusBadRequest || body["error"] != releasecontrol.CodeUnknownTarget {
		t.Fatalf("unknown operator target = %d %v, want 400 %s", code, body, releasecontrol.CodeUnknownTarget)
	}
	if code, body := rcCall(t, http.MethodPost, plans+"plan-done/control", sup, controlBody(lotanControl)); code != http.StatusConflict || body["error"] != hubsupervisor.CodeReleasePlanState {
		t.Fatalf("released plan = %d %v, want 409 %s", code, body, hubsupervisor.CodeReleasePlanState)
	}

	// Every outcome is audited: three applied, three refused.
	got := attachAudits(t, g.st)
	want := []string{
		"supervisor denied", "supervisor denied", "supervisor denied",
		"supervisor ok", "supervisor ok", "supervisor ok",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("attach audit rows = %v, want %v", got, want)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub
func TestAPlanCardApprovalBindsOnlyTheContentsTheCardShowed(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	p := g.plan(t, rcPlan)
	p.State = hubstore.ReleasePlanDraft
	if err := g.st.UpdateReleasePlanIfState(ctx, p, hubstore.ReleasePlanActive); err != nil {
		t.Fatal(err)
	}
	pm := &hubsupervisor.ReleasePipelineManager{Store: g.st, Now: g.clk.now, Control: g.c,
		Policy: func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy { return pipelinePolicy() }}
	pipelineTick := func() {
		t.Helper()
		if _, err := pm.Tick(ctx); err != nil {
			t.Fatalf("pipeline tick: %v", err)
		}
	}

	got, err := g.c.AttachControl(ctx, repoID, rcPlan, []byte(lotanControl), supActor)
	if err != nil {
		t.Fatal(err)
	}
	pipelineTick()
	cardID := releaseplan.PlanApprovalID(repoID, rcPlan)
	card, err := g.st.GetApproval(ctx, cardID)
	var shown struct {
		ControlDigest string `json:"control_digest"`
	}
	if err != nil || json.Unmarshal([]byte(card.DetailsJSON), &shown) != nil || shown.ControlDigest == "" {
		t.Fatalf("plan card = %+v, %v; want it to pin the attached contents' digest", card, err)
	}

	// The document changes while the plan card is open, then a person
	// approves the plan card: the plan is approved, the new contents are not.
	changed := strings.Replace(lotanControl, `"databaseRollback"`, `"soakMinutes":30,"databaseRollback"`, 1)
	if _, err := g.c.AttachControl(ctx, repoID, rcPlan, []byte(changed), supActor); err != nil {
		t.Fatal(err)
	}
	g.approve(t, cardID)
	pipelineTick()
	if st := g.plan(t, rcPlan).State; st != hubstore.ReleasePlanActive {
		t.Fatalf("plan after its card's approval = %s, want active", st)
	}
	g.tick(t)
	if run := g.run(t, got.Run.RunID); run.ControlDigest != "" {
		t.Fatalf("run digest = %q, want nothing bound by a card that showed older contents", run.ControlDigest)
	}
	cards := pendingControlCards(t, g.st)
	if len(cards) != 1 || strings.Contains(cards[0].DetailsJSON, shown.ControlDigest) {
		t.Fatalf("contents cards = %+v, want one for the new contents", cards)
	}
}

// runAppearsStore plays a concurrent attach: right after the controller
// reads the plan's live runs, another writer creates one.
type runAppearsStore struct {
	hubstore.Store
	planID string
	armed  bool
}

func (s *runAppearsStore) ListReleaseRuns(ctx context.Context, f hubstore.ReleaseRunFilter) ([]hubstore.ReleaseRun, error) {
	runs, err := s.Store.ListReleaseRuns(ctx, f)
	if err != nil || !s.armed || f.PlanID != s.planID {
		return runs, err
	}
	s.armed = false
	if _, err := s.CreateReleaseRunForPlan(ctx, hubstore.ReleaseRun{
		PlanID: s.planID, HubRepoID: repoID, Attempt: 1, State: hubstore.ReleaseRunPreparing,
		ControlJSON: "{}", CreatedAt: rpStart, UpdatedAt: rpStart,
	}, []string{hubstore.ReleaseRunPreparing}); err != nil {
		return nil, err
	}
	return runs, nil
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub
func TestAnAttachRacingAnotherRunCreationIsRefusedAsAConflict(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	racy := &runAppearsStore{Store: g.st, planID: rcPlan, armed: true}
	g.st = racy
	g.c = g.controller(t)
	base := g.hub(t)
	sup, _, err := hubserver.MintToken(ctx, g.st, "sup", hubserver.RoleSupervisor, []string{"*"}, g.clk.now())
	if err != nil {
		t.Fatal(err)
	}
	attachURL := base + "/api/v1/repos/" + repoID + "/release-plans/" + rcPlan + "/control"
	if code, body := rcCall(t, http.MethodPost, attachURL, sup, controlBody(lotanControl)); code != http.StatusConflict || body["error"] != hubsupervisor.CodeReleaseRunConflict {
		t.Fatalf("racing attach = %d %v, want 409 %s", code, body, hubsupervisor.CodeReleaseRunConflict)
	}
	if runs, _ := g.st.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{PlanID: rcPlan}); len(runs) != 1 || runs[0].ControlJSON != "{}" {
		t.Fatalf("runs of the plan = %+v, want only the concurrent writer's", runs)
	}
	if got := attachAudits(t, g.st); !slices.Equal(got, []string{"supervisor denied"}) {
		t.Fatalf("attach audit rows = %v, want one denied", got)
	}
}
