package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// tableRig is one hub (HTTP routes, release pipeline manager, rollback
// runner) over a real store. Each case runs in its own repository so cases
// never share a plan, an owner, a release train or a promotion.
type tableRig struct {
	*pipelineRig
	base string
	// rcBase is the same hub with release control on, for the routes that
	// exist only under it (a plan's admin unfreeze).
	rcBase             string
	supTok             string
	ownerTok, otherTok string
	ownerTokenID       string
}

func newTableRig(t *testing.T) *tableRig {
	t.Helper()
	rig := newPipeline(t, pipelinePolicy())
	h := newHost(t, hubsupervisor.Options{ReleasePipeline: rig.m, Sink: &fakeSink{}})
	srv := hubserver.New(hubserver.Options{
		AuthToken: "test-admin-token",
		Store:     rig.st,
		Now:       func() time.Time { return rpStart },
		ReleasePipelineEnabled: func(hubstore.Repo) bool {
			return true
		},
		OnReleaseSoakFailure: func(ctx context.Context, repo hubstore.Repo, promo hubstore.ReleasePromotion, reason string) (hubserver.ReleaseSoakFailureResult, error) {
			out, err := h.HandleSoakFailure(ctx, repo.HubRepoID, promo.PromoID, reason)
			return hubserver.ReleaseSoakFailureResult{Status: out.Status, FixBeadID: out.FixBeadID}, err
		},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	rc, err := hubsupervisor.NewReleaseController(hubsupervisor.ReleaseControllerOptions{
		Store: rig.st, Forge: newFakeRCForge(), Now: func() time.Time { return rpStart },
		Policy: func(hubstore.Repo) hubsupervisor.ReleaseControlRepoPolicy {
			return hubsupervisor.ReleaseControlRepoPolicy{Enabled: true}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rcSrv := httptest.NewServer(hubserver.New(hubserver.Options{
		AuthToken: "test-admin-token", Store: rig.st, Now: func() time.Time { return rpStart },
		ReleasePipelineEnabled: func(hubstore.Repo) bool { return true },
		ReleaseControlEnabled:  func(hubstore.Repo) bool { return true },
		ReleaseRuns:            hubsupervisor.NewReleaseRunAPI(rc),
	}).Handler())
	t.Cleanup(rcSrv.Close)
	ctx := context.Background()
	sup, _, err := hubserver.MintToken(ctx, rig.st, "sup", hubserver.RoleSupervisor, []string{"*"}, rpStart)
	if err != nil {
		t.Fatal(err)
	}
	owner, ownerTok, err := hubserver.MintToken(ctx, rig.st, "aaron", hubserver.RoleAdmin, nil, rpStart)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := hubserver.MintToken(ctx, rig.st, "bob", hubserver.RoleAdmin, nil, rpStart)
	if err != nil {
		t.Fatal(err)
	}
	return &tableRig{pipelineRig: rig, base: ts.URL, rcBase: rcSrv.URL, supTok: sup, ownerTok: owner, otherTok: other, ownerTokenID: ownerTok.TokenID}
}

func (r *tableRig) post(t *testing.T, tok, path, body string) (int, map[string]any) {
	t.Helper()
	return r.postTo(t, r.base, tok, path, body)
}

func (r *tableRig) postTo(t *testing.T, base, tok, path, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

const (
	tblHead  = "cccccccccccccccccccccccccccccccccccccccc"
	tblPromo = "promo-t"
)

// caseRole is who causes the event: a supervisor token, the release owner,
// another admin, or the hub itself.
type caseRole string

const (
	roleSupervisor caseRole = "supervisor"
	roleOwner      caseRole = "owner"
	roleOtherAdmin caseRole = "other-admin"
	roleHub        caseRole = "hub"
)

// tblPlan is the plan id of a case's repository (plan ids are global).
func tblPlan(repo string) string { return "plan-" + repo }

var caseRoles = []caseRole{roleSupervisor, roleOwner, roleOtherAdmin, roleHub}

func (r *tableRig) token(role caseRole) string {
	switch role {
	case roleOwner:
		return r.ownerTok
	case roleOtherAdmin:
		return r.otherTok
	}
	return r.supTok
}

func actorOf(role caseRole) releaseplan.Actor {
	switch role {
	case roleSupervisor:
		return releaseplan.ActorSupervisor
	case roleHub:
		return releaseplan.ActorHub
	}
	return releaseplan.ActorAdmin
}

// seedCase seeds repository repo with a solo plan in planState at head
// tblHead (its passed qualification, its plan and promote cards pending), a
// Ring 1 promotion in promoStatus linked to a running deploy soak, and an
// admin release owner when owned. An empty state or status seeds no row.
func (r *tableRig) seedCase(t *testing.T, repo, planState, promoStatus string, owned bool) {
	t.Helper()
	ctx := context.Background()
	st := r.st
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repo, RepoName: repo}); err != nil {
		t.Fatal(err)
	}
	if owned {
		if _, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
			HubRepoID: repo, OwnerRole: hubserver.RoleAdmin, OwnerName: "aaron", OwnerTokenID: r.ownerTokenID, Now: rpStart,
		}); err != nil {
			t.Fatal(err)
		}
	}
	planApproval := releaseplan.PlanApprovalID(repo, tblPlan(repo))
	promoteApproval := releaseplan.PromoteApprovalID(repo, tblPlan(repo), tblHead)
	if planState != releaseplan.PlanNone {
		p := hubstore.ReleasePlan{
			PlanID: tblPlan(repo), HubRepoID: repo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindSolo, State: planState, ItemsJSON: `["` + epicID + `"]`,
			RequiresPlanApproval: true, RequiresPromoteApproval: true, PlanApprovalID: planApproval,
			RCHeadSHA: tblHead, RCCyclesUsed: 1, MaxRCCycles: 2,
			CreatedAt: rpStart.Add(-time.Hour), UpdatedAt: rpStart.Add(-time.Hour),
		}
		planDecided, promoteDecided := false, false
		switch planState {
		case hubstore.ReleasePlanFrozen:
			// An already-approved plan frozen with no recorded pre-freeze state
			// falls back to needs_human on admin unfreeze.
			planDecided = true
		case hubstore.ReleasePlanAwaitingPromotionApproval:
			p.PromoteApprovalID = promoteApproval
		case hubstore.ReleasePlanPromoting, hubstore.ReleasePlanSoaking, hubstore.ReleasePlanReleased:
			// A plan past promotion got there through a person's approval of
			// its head.
			p.PromoteApprovalID, promoteDecided = promoteApproval, true
		}
		if _, err := st.PutReleasePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
		planDetails, _ := json.Marshal(releaseplan.PlanApprovalDetails{Repo: repo, PlanID: tblPlan(repo), TrainKind: releaseplan.TrainSolo})
		promoteDetails, _ := json.Marshal(releaseplan.PromoteApprovalDetails{Repo: repo, PlanID: tblPlan(repo), HeadSHA: tblHead, TrainKind: releaseplan.TrainSolo})
		for _, a := range []hubstore.Approval{
			{ApprovalID: planApproval, HubRepoID: repo, Kind: releaseplan.PlanApproveKind, TargetRef: tblPlan(repo), Summary: "plan", DetailsJSON: string(planDetails), CreatedAt: rpStart},
			{ApprovalID: promoteApproval, HubRepoID: repo, Kind: releaseplan.PromoteKind, TargetRef: tblPlan(repo), Summary: "promote", DetailsJSON: string(promoteDetails), CreatedAt: rpStart},
		} {
			if _, err := st.PutApproval(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		if planDecided {
			if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
				ApprovalID: planApproval, Status: hubstore.ApprovalApproved, DecidedBy: "aaron", Now: rpStart,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if promoteDecided {
			if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
				ApprovalID: promoteApproval, Status: hubstore.ApprovalApproved, DecidedBy: "aaron", Now: rpStart,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
			QualID: "q-" + repo, HubRepoID: repo, PlanID: tblPlan(repo), HeadSHA: tblHead, Cycle: 1, Status: hubstore.ReleaseQualPassed,
			Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed, StagingStatus: hubstore.ReleaseCheckPassed,
			StartedAt: rpStart.Add(-30 * time.Minute), UpdatedAt: rpStart.Add(-30 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if promoStatus != releaseplan.PromoNone {
		soakID := "soak-" + repo
		if err := st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
			SoakID: soakID, HubRepoID: repo, Adapter: "prod", DeploySHA: tblHead, PreviousSHA: shaA,
			Status: "soaking", StartedAt: rpStart.Add(-time.Minute), SoakEndsAt: rpStart.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		planID := tblPlan(repo)
		if planState == releaseplan.PlanNone {
			planID = ""
		}
		if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: tblPromo + "-" + repo, HubRepoID: repo, PlanID: planID, ReleaseTag: "v1.0.0", CommitSHA: tblHead,
			Ring: hubstore.ReleaseRing1ProdSoak, Status: promoStatus, SoakID: soakID, OriginEpic: epicID,
			StartedAt: rpStart.Add(-time.Minute), UpdatedAt: rpStart.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *tableRig) planState(t *testing.T, repo string) string {
	t.Helper()
	p, err := r.st.GetReleasePlan(context.Background(), tblPlan(repo))
	if err != nil {
		return releaseplan.PlanNone
	}
	return p.State
}

// plan reads repo's plan.
func (r *tableRig) plan(t *testing.T, repo string) (hubstore.ReleasePlan, bool) {
	t.Helper()
	p, err := r.st.GetReleasePlan(context.Background(), tblPlan(repo))
	return p, err == nil
}

func (r *tableRig) promoStatus(t *testing.T, repo string) string {
	t.Helper()
	p, err := r.st.GetReleasePromotion(context.Background(), tblPromo+"-"+repo)
	if err != nil {
		return releaseplan.PromoNone
	}
	return p.Status
}

func (r *tableRig) rollbacks() int {
	r.runner.mu.Lock()
	defer r.runner.mu.Unlock()
	n := 0
	for _, argv := range r.runner.runs {
		if len(argv) > 0 && argv[0] == "/usr/bin/rollback" {
			n++
		}
	}
	return n
}

func (r *tableRig) deploys() int {
	r.runner.mu.Lock()
	defer r.runner.mu.Unlock()
	n := 0
	for _, argv := range r.runner.runs {
		if len(argv) > 0 && (argv[0] == "/usr/bin/deploy" || argv[0] == "/usr/bin/stage") {
			n++
		}
	}
	return n
}

// gateOpen reports whether the merge gate lets the Release Please PR of
// repo's plan head merge.
func (r *tableRig) gateOpen(t *testing.T, repo string) bool {
	t.Helper()
	v, err := r.m.CheckReleasePR(context.Background(), hubstore.Repo{HubRepoID: repo, RepoName: repo}, hubsupervisor.ReleasePRCheck{HeadSHA: tblHead}, releasetrain.ClassReleaseMinor, time.Time{})
	if err != nil {
		t.Fatalf("CheckReleasePR(%s): %v", repo, err)
	}
	return v.Satisfied
}

// promoteApproved reports whether a person approved the release-promote card
// of exactly tblHead.
func (r *tableRig) promoteApproved(t *testing.T, repo string) bool {
	t.Helper()
	a, err := r.st.GetApproval(context.Background(), releaseplan.PromoteApprovalID(repo, tblPlan(repo), tblHead))
	return err == nil && a.Status == hubstore.ApprovalApproved && a.DecidedBy != ""
}

// planEventRoute drives one plan event through its public route.
type planEventRoute struct {
	event releaseplan.Event
	to    string
	call  func(t *testing.T, r *tableRig, repo, tok string) int
	// evidence routes record facts; the plan follow-up is the hub's.
	evidence bool
}

func repoPath(repo string) string { return "/api/v1/repos/" + url.PathEscape(repo) }

func qualRoute(event releaseplan.Event, status string, cycle int) planEventRoute {
	return planEventRoute{event: event, evidence: true, call: func(t *testing.T, r *tableRig, repo, tok string) int {
		code, _ := r.post(t, tok, repoPath(repo)+"/release-qualifications",
			fmt.Sprintf(`{"qualId":"q2-%s","planId":%q,"headSha":%q,"cycle":%d,"status":%q,"stagingStatus":"passed"}`, repo, tblPlan(repo), tblHead, cycle, status))
		return code
	}}
}

var planRoutes = []planEventRoute{
	{event: releaseplan.EventCreate, to: hubstore.ReleasePlanActive, call: func(t *testing.T, r *tableRig, repo, tok string) int {
		code, _ := r.post(t, tok, repoPath(repo)+"/release-plans",
			fmt.Sprintf(`{"planId":%q,"title":"fix(cli): typo","changedFiles":["internal/cli/help.go"]}`, tblPlan(repo)))
		return code
	}},
	{event: releaseplan.EventPromote, to: hubstore.ReleasePlanPromoting, call: func(t *testing.T, r *tableRig, repo, tok string) int {
		code, _ := r.post(t, tok, repoPath(repo)+"/release-plans/"+tblPlan(repo)+"/promote", fmt.Sprintf(`{"headSha":%q}`, tblHead))
		return code
	}},
	{event: releaseplan.EventFreeze, to: hubstore.ReleasePlanFrozen, call: func(t *testing.T, r *tableRig, repo, tok string) int {
		code, _ := r.post(t, tok, repoPath(repo)+"/release-plans/"+tblPlan(repo)+"/freeze", `{"reason":"stop"}`)
		return code
	}},
	// A frozen plan no release run froze and without a collision needs a
	// person once an admin unfreezes it (release control only).
	{event: releaseplan.EventAdminUnfreeze, to: hubstore.ReleasePlanNeedsHuman, call: func(t *testing.T, r *tableRig, repo, tok string) int {
		code, _ := r.postTo(t, r.rcBase, tok, repoPath(repo)+"/release-plans/"+tblPlan(repo)+"/unfreeze", `{"reason":"thaw"}`)
		return code
	}},
	{event: releaseplan.EventApprovePlan, to: hubstore.ReleasePlanActive, call: func(t *testing.T, r *tableRig, repo, tok string) int {
		code, _ := r.post(t, tok, "/api/v1/approvals/"+releaseplan.PlanApprovalID(repo, tblPlan(repo))+"/decide", `{"decision":"approve"}`)
		return code
	}},
	{event: releaseplan.EventRejectPlan, to: hubstore.ReleasePlanCancelled, call: func(t *testing.T, r *tableRig, repo, tok string) int {
		code, _ := r.post(t, tok, "/api/v1/approvals/"+releaseplan.PlanApprovalID(repo, tblPlan(repo))+"/decide", `{"decision":"reject"}`)
		return code
	}},
	{event: releaseplan.EventApprovePromote, to: hubstore.ReleasePlanPromoting, call: func(t *testing.T, r *tableRig, repo, tok string) int {
		code, _ := r.post(t, tok, "/api/v1/approvals/"+releaseplan.PromoteApprovalID(repo, tblPlan(repo), tblHead)+"/decide", `{"decision":"approve"}`)
		return code
	}},
	qualRoute(releaseplan.EventQualificationRunning, hubstore.ReleaseQualRunning, 1),
	qualRoute(releaseplan.EventQualificationPassed, hubstore.ReleaseQualPassed, 1),
	qualRoute(releaseplan.EventQualificationFailed, hubstore.ReleaseQualFailed, 1),
	qualRoute(releaseplan.EventQualificationExhausted, hubstore.ReleaseQualFailed, 2),
}

// hubOnlyPlanEvents are caused only by the hub's own steps (the manager's
// tick, its soak handlers), never by a route.
var hubOnlyPlanEvents = []releaseplan.Event{
	releaseplan.EventRequestPlanApproval, releaseplan.EventAutoAdmit, releaseplan.EventAutoPromote,
	releaseplan.EventRejectPromote, releaseplan.EventReleased, releaseplan.EventRecordWaiting,
	releaseplan.EventRetry, releaseplan.EventCarryPromote, releaseplan.EventUnfreeze,
}

// soakEvents are driven by POST soak-result (supervisor and admins) or the
// manager's soak handlers (hub); each moves a promotion and its plan.
var soakEvents = []releaseplan.Event{releaseplan.EventSoakHealthy, releaseplan.EventSoakFailed}

// TestReleaseTransitionTableIsComplete fails when a stored state, status or
// event has no entry in the transition table.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestReleaseTransitionTableIsComplete(t *testing.T) {
	covered := map[releaseplan.Event]bool{}
	for _, r := range planRoutes {
		covered[r.event] = true
	}
	for _, e := range slices.Concat(hubOnlyPlanEvents, soakEvents) {
		covered[e] = true
	}
	for _, e := range releaseplan.PlanEvents {
		if !covered[e] {
			t.Errorf("plan event %s is not driven by the exhaustive test", e)
		}
		if !slices.ContainsFunc(releaseplan.PlanTransitions, func(tr releaseplan.Transition) bool { return tr.Event == e }) {
			t.Errorf("plan event %s has no transition table entry", e)
		}
	}
	for _, e := range releaseplan.PromoEvents {
		if !slices.ContainsFunc(releaseplan.PromoTransitions, func(tr releaseplan.Transition) bool { return tr.Event == e }) {
			t.Errorf("promotion event %s has no transition table entry", e)
		}
	}
	ctx := context.Background()
	st := newStore(t)
	for i, state := range releaseplan.PlanStates {
		if !slices.ContainsFunc(releaseplan.PlanTransitions, func(tr releaseplan.Transition) bool { return tr.From == state || tr.To == state }) {
			t.Errorf("plan state %s has no transition table entry", state)
		}
		// Every state the store accepts is a table state, and back.
		if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: fmt.Sprintf("p%d", i), HubRepoID: repoID, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindPatch, State: state,
		}); err != nil {
			t.Errorf("store refuses table plan state %s: %v", state, err)
		}
	}
	for _, status := range releaseplan.PromoStatuses {
		if !slices.ContainsFunc(releaseplan.PromoTransitions, func(tr releaseplan.Transition) bool { return tr.From == status || tr.To == status }) {
			t.Errorf("promotion status %s has no transition table entry", status)
		}
		if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: "p-" + status, HubRepoID: repoID, ReleaseTag: "v1", CommitSHA: shaA, Ring: hubstore.ReleaseRing1ProdSoak, Status: status,
		}); err != nil {
			t.Errorf("store refuses table promotion status %s: %v", status, err)
		}
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "p-unknown", HubRepoID: repoID, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindPatch, State: "not_a_table_state",
	}); err == nil {
		t.Error("store accepts a plan state the table does not know")
	}
}

// TestReleaseTransitionTableExhaustive drives every plan state, every
// promotion state, every event and every role (supervisor, owner, other
// admin, hub), owned and not owned, through the public routes and the
// manager, and checks the stored rows, the merge gate and the number of
// deploy and rollback commands against the transition table.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestReleaseTransitionTableExhaustive(t *testing.T) {
	planStates := append([]string{releaseplan.PlanNone}, releaseplan.PlanStates...)
	promoStatuses := append([]string{releaseplan.PromoNone}, releaseplan.PromoStatuses...)
	ctx := context.Background()
	var cases int

	// Plan events: every plan state x event x role x owned.
	for _, state := range planStates {
		for _, owned := range []bool{false, true} {
			r := newTableRig(t)
			for _, route := range planRoutes {
				for _, role := range caseRoles {
					if role == roleHub {
						continue // the hub causes no route event; its steps run below
					}
					cases++
					name := fmt.Sprintf("%s/%s/%s/owned=%v", stateLabel(state), route.event, role, owned)
					repo := fmt.Sprintf("r%d", cases)
					r.seedCase(t, repo, state, releaseplan.PromoNone, owned)
					rollbacks, deploys := r.rollbacks(), r.deploys()
					approvedBefore := r.promoteApproved(t, repo)
					code := route.call(t, r, repo, r.token(role))
					after := r.planState(t, repo)
					r.checkPlanOutcome(t, name, repo, state, after, route, role, owned, code, approvedBefore)
					if r.deploys() != deploys || r.rollbacks() != rollbacks {
						t.Errorf("%s: deploy/rollback commands ran: %v", name, r.runner.runs)
					}
					r.checkGate(t, name, repo)
				}
			}
			// Hub steps: one manager tick; every change it makes is a table
			// transition the hub may cause.
			cases++
			r = newTableRig(t)
			repo := repoID
			r.seedCase(t, repo, state, releaseplan.PromoNone, owned)
			before := r.planState(t, repo)
			if _, err := r.m.Tick(ctx); err != nil {
				t.Errorf("tick %s: %v", stateLabel(state), err)
			}
			after := r.planState(t, repo)
			if before != after && !hubMayCause(before, after, owned) {
				t.Errorf("hub/%s/owned=%v: manager moved plan %s -> %s, not a hub transition of the table", stateLabel(state), owned, before, after)
			}
			if before == releaseplan.PlanFrozen && after != before {
				t.Errorf("hub: frozen plan left frozen without a person: %s", after)
			}
			r.checkGate(t, "hub/"+stateLabel(state), repo)
		}
	}

	// Soak events: every plan state x promotion state x event x role x owned.
	for _, state := range planStates {
		for _, status := range promoStatuses {
			r := newTableRig(t)
			for _, owned := range []bool{false, true} {
				for _, event := range soakEvents {
					for _, role := range caseRoles {
						cases++
						name := fmt.Sprintf("%s/%s/%s/%s/owned=%v", stateLabel(state), stateLabel(status), event, role, owned)
						repo := fmt.Sprintf("r%d", cases)
						r.seedCase(t, repo, state, status, owned)
						r.runSoakCase(t, name, repo, state, status, event, role, owned)
					}
				}
			}
		}
	}
	t.Logf("%d cases", cases)
}

func stateLabel(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// hubMayCause reports whether some table event lets the hub move a plan from
// from to to.
func hubMayCause(from, to string, owned bool) bool {
	for _, tr := range releaseplan.PlanTransitions {
		if tr.From != from || tr.To != to {
			continue
		}
		if _, err := releaseplan.CheckPlan(releaseplan.Request{
			From: from, To: to, Event: tr.Event, Actor: releaseplan.ActorHub, Owned: owned, PersonDecided: true,
			CardHeadSHA: tblHead, PlanHeadSHA: tblHead,
		}); err == nil {
			return true
		}
	}
	return false
}

func (r *tableRig) checkPlanOutcome(t *testing.T, name, repo, from, after string, route planEventRoute, role caseRole, owned bool, code int, approvedBefore bool) {
	t.Helper()
	if route.evidence {
		// Recording evidence always succeeds for a known plan; the plan moves
		// only along a table transition the hub may cause, and never past an
		// approval.
		if from != after {
			if !hubMayCause(from, after, owned) {
				t.Errorf("%s: evidence moved plan %s -> %s, not a table transition", name, from, after)
			}
			if after == hubstore.ReleasePlanPromoting || after == hubstore.ReleasePlanReleased {
				t.Errorf("%s: evidence moved plan past its promote approval to %s", name, after)
			}
		}
		if from == releaseplan.PlanFrozen || from == releaseplan.PlanCancelled || from == releaseplan.PlanReleased {
			if after != from {
				t.Errorf("%s: evidence changed a %s plan to %s", name, from, after)
			}
		}
		if !approvedBefore && r.promoteApproved(t, repo) {
			t.Errorf("%s: evidence approved the release-promote card", name)
		}
		return
	}
	req := releaseplan.Request{
		From: from, To: route.to, Event: route.event, Actor: actorOf(role),
		Owned: owned, IsOwner: owned && role == roleOwner, ApprovalRequired: route.event != releaseplan.EventCreate,
		CardHeadSHA: tblHead, PlanHeadSHA: tblHead,
	}
	_, terr := releaseplan.CheckPlan(req)
	allowed := terr == nil
	// Routes refuse a supervisor outright where a person is required, and the
	// owner check refuses a supervisor while owned before the table runs.
	if allowed {
		if code < 200 || code > 299 || after != route.to {
			t.Errorf("%s: table allows %s -> %s, got HTTP %d and plan %s", name, stateLabel(from), route.to, code, stateLabel(after))
		}
		return
	}
	if after != from {
		t.Errorf("%s: table refuses (%v) but plan moved %s -> %s (HTTP %d)", name, terr, stateLabel(from), stateLabel(after), code)
	}
	if code >= 200 && code <= 299 && route.event != releaseplan.EventRejectPlan {
		t.Errorf("%s: table refuses (%v) but route answered %d", name, terr, code)
	}
}

// checkGate checks the merge gate opens only with a person's approval of
// exactly the plan's head (a release-promote card for that head, or an
// admin's direct promotion that pinned it).
func (r *tableRig) checkGate(t *testing.T, name, repo string) {
	t.Helper()
	if !r.gateOpen(t, repo) {
		return
	}
	if r.promoteApproved(t, repo) {
		return
	}
	p, ok := r.plan(t, repo)
	if ok && p.HubRepoID == repo && p.PromoteApprovalID == "" && strings.EqualFold(p.RCHeadSHA, tblHead) &&
		p.State == hubstore.ReleasePlanPromoting {
		if entries, _ := r.st.ListAudit(context.Background(), hubstore.AuditFilter{HubRepoID: repo}); slices.ContainsFunc(entries, func(e hubstore.AuditEntry) bool {
			return e.Action == "release_plan.promote" && e.Outcome == hubstore.AuditOK && e.ActorRole == hubserver.RoleAdmin
		}) {
			return
		}
	}
	t.Errorf("%s: merge gate open for %s without a person's approval at that head", name, tblHead)
}

func (r *tableRig) runSoakCase(t *testing.T, name, repo, planFrom, promoFrom string, event releaseplan.Event, role caseRole, owned bool) {
	t.Helper()
	ctx := context.Background()
	promoID := tblPromo + "-" + repo
	result := "healthy"
	if event == releaseplan.EventSoakFailed {
		result = "failed"
	}
	rollbacksBefore, deploysBefore := r.rollbacks(), r.deploys()
	code := 0
	if role == roleHub {
		var err error
		if promoFrom != releaseplan.PromoNone {
			if result == "healthy" {
				_, err = r.m.HandleSoakHealthy(ctx, repo, promoID)
			} else {
				_, _, err = r.m.HandleSoakFailure(ctx, repo, promoID, "alert")
			}
		}
		_ = err // a refused step answers an error; the stored rows are checked below
	} else {
		code, _ = r.post(t, r.token(role), repoPath(repo)+"/release-promotions/"+promoID+"/soak-result", `{"result":"`+result+`","reason":"alert"}`)
	}
	planAfter, promoAfter := r.planState(t, repo), r.promoStatus(t, repo)
	actor := actorOf(role)
	isOwner := owned && role == roleOwner

	// Promotion: any change is a table transition of the event.
	promoEvent := releaseplan.EventPromoHealthy
	if result == "failed" {
		promoEvent = releaseplan.EventPromoSoakFailed
	}
	if promoFrom != promoAfter || result == "failed" && promoFrom != releaseplan.PromoNone && code == http.StatusOK {
		if _, err := releaseplan.CheckPromo(releaseplan.Request{
			From: promoFrom, To: promoAfter, Event: promoEvent, Actor: actor, Owned: owned, IsOwner: isOwner,
			Current: true, RollbackRan: r.rollbacks() > rollbacksBefore,
		}); err != nil && promoFrom != promoAfter {
			t.Errorf("%s: promotion moved %s -> %s, refused by the table: %v", name, stateLabel(promoFrom), stateLabel(promoAfter), err)
		}
	}
	// Rollback commands: exactly one for a failed soak of the current Ring 1
	// promotion while deploying or soaking; none otherwise.
	wantRollbacks := 0
	if result == "failed" && (promoFrom == hubstore.ReleasePromoSoaking || promoFrom == hubstore.ReleasePromoDeploying) {
		wantRollbacks = 1
	}
	if got := r.rollbacks() - rollbacksBefore; got != wantRollbacks {
		t.Errorf("%s: %d rollback commands, want %d", name, got, wantRollbacks)
	}
	if r.deploys() != deploysBefore {
		t.Errorf("%s: deploy commands ran: %v", name, r.runner.runs)
	}
	if promoAfter == hubstore.ReleasePromoRollbackFailed && promoFrom != promoAfter && wantRollbacks == 0 {
		t.Errorf("%s: rollback_failed recorded although no rollback was due", name)
	}
	if promoAfter == hubstore.ReleasePromoRolledBack && promoFrom != promoAfter && r.rollbacks() == rollbacksBefore {
		t.Errorf("%s: rolled_back recorded although no rollback ran", name)
	}

	// Plan: a failed soak freezes exactly the table's queued states; a
	// healthy soak releases the plan only along the table.
	switch result {
	case "failed":
		want := planFrom
		if promoFrom != releaseplan.PromoNone && slices.Contains(releaseplan.FreezeOnSoakFailureStates(), planFrom) {
			want = hubstore.ReleasePlanFrozen
		}
		if planAfter != want {
			t.Errorf("%s: plan %s after failed soak, want %s", name, stateLabel(planAfter), stateLabel(want))
		}
	case "healthy":
		if planAfter != planFrom {
			if _, err := releaseplan.CheckPlan(releaseplan.Request{
				From: planFrom, To: planAfter, Event: releaseplan.EventSoakHealthy, Actor: actor, Owned: owned, IsOwner: isOwner,
			}); err != nil {
				t.Errorf("%s: healthy soak moved plan %s -> %s, refused by the table: %v", name, planFrom, planAfter, err)
			}
		}
		if promoAfter == hubstore.ReleasePromoHealthy && promoFrom != promoAfter {
			if _, err := releaseplan.CheckPromo(releaseplan.Request{
				From: promoFrom, To: promoAfter, Event: releaseplan.EventPromoHealthy, Actor: actor, Owned: owned, IsOwner: isOwner, Current: true,
			}); err != nil {
				t.Errorf("%s: promotion became healthy against the table: %v", name, err)
			}
		}
		if planFrom == releaseplan.PlanFrozen && planAfter != planFrom {
			t.Errorf("%s: frozen plan left frozen on a healthy soak", name)
		}
	}
	r.checkGate(t, name, repo)
}

// TestAdminWaiverHoldsAgainstLaterNonAdminRow checks that an admin waiver
// holds for its exact head until an admin changes it: a later supervisor row
// for the same head is recorded but neither closes the merge gate nor moves
// the plan, and only an admin's change of the waived row ends it.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestAdminWaiverHoldsAgainstLaterNonAdminRow(t *testing.T) {
	ctx := context.Background()
	r := newTableRig(t)
	const promoting, awaiting = "rw-promoting", "rw-awaiting"
	r.seedCase(t, promoting, hubstore.ReleasePlanPromoting, releaseplan.PromoNone, false)
	r.seedCase(t, awaiting, hubstore.ReleasePlanAwaitingPromotionApproval, releaseplan.PromoNone, false)
	for _, repo := range []string{promoting, awaiting} {
		if code, out := r.post(t, r.ownerTok, repoPath(repo)+"/release-qualifications/q-"+repo+"/waive",
			fmt.Sprintf(`{"headSha":%q,"reason":"verified flake"}`, tblHead)); code != http.StatusOK {
			t.Fatalf("%s: admin waive = %d %v", repo, code, out)
		}
		code, out := r.post(t, r.supTok, repoPath(repo)+"/release-qualifications",
			fmt.Sprintf(`{"qualId":"late-%s","planId":%q,"headSha":%q,"cycle":2,"status":"failed"}`, repo, tblPlan(repo), tblHead))
		if code != http.StatusCreated {
			t.Fatalf("%s: later supervisor row = %d %v, want 201 (recorded)", repo, code, out)
		}
		if _, err := r.st.GetReleaseQualification(ctx, "late-"+repo); err != nil {
			t.Fatalf("%s: later supervisor row not recorded: %v", repo, err)
		}
		latest, err := r.st.LatestQualificationForSHA(ctx, repo, tblHead, "")
		if err != nil || latest.QualID != "q-"+repo || latest.Status != hubstore.ReleaseQualWaived {
			t.Fatalf("%s: effective qualification = (%+v, %v), want the admin waiver q-%s", repo, latest, err, repo)
		}
	}
	if _, err := r.m.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.planState(t, awaiting); got != hubstore.ReleasePlanAwaitingPromotionApproval {
		t.Errorf("later supervisor row shadowed the waiver: plan %s, want %s", got, hubstore.ReleasePlanAwaitingPromotionApproval)
	}
	if !r.gateOpen(t, promoting) {
		t.Fatal("later supervisor row shadowed the waiver: merge gate closed")
	}

	// An admin changes the waived row: the waiver no longer holds.
	if code, out := r.post(t, r.ownerTok, repoPath(promoting)+"/release-qualifications",
		fmt.Sprintf(`{"qualId":"q-%s","planId":%q,"headSha":%q,"cycle":1,"status":"failed"}`, promoting, tblPlan(promoting), tblHead)); code != http.StatusCreated {
		t.Fatalf("admin change of the waived row = %d %v", code, out)
	}
	if r.gateOpen(t, promoting) {
		t.Fatal("merge gate open after an admin withdrew the waiver and the head failed")
	}
}

// TestOnlyCurrentRing1PromotionAndApprovedHeadMoveForward checks two table
// guards the exhaustive test meets only with a single promotion and a single
// head: a superseded Ring 1 promotion neither becomes healthy nor rolls back,
// and a release-promote card for another head never promotes the plan.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestOnlyCurrentRing1PromotionAndApprovedHeadMoveForward(t *testing.T) {
	ctx := context.Background()
	r := newTableRig(t)
	const repo = "rc-current"
	r.seedCase(t, repo, hubstore.ReleasePlanSoaking, hubstore.ReleasePromoSoaking, false)
	old := tblPromo + "-" + repo
	if _, err := r.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "newer-" + repo, HubRepoID: repo, PlanID: tblPlan(repo), ReleaseTag: "v1.1.0", CommitSHA: tblHead,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-" + repo,
		StartedAt: rpStart, UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	code, out := r.post(t, r.supTok, repoPath(repo)+"/release-promotions/"+old+"/soak-result", `{"result":"healthy"}`)
	if code != http.StatusConflict || out["error"] != releaseplan.CodeNotCurrent {
		t.Errorf("healthy soak of a superseded promotion = %d %v, want 409 %s", code, out, releaseplan.CodeNotCurrent)
	}
	if got := r.promoStatus(t, repo); got != hubstore.ReleasePromoSoaking {
		t.Errorf("superseded promotion %s after a refused healthy report, want soaking", got)
	}
	if got := r.planState(t, repo); got != hubstore.ReleasePlanSoaking {
		t.Errorf("plan %s after a refused healthy report of a superseded promotion, want soaking", got)
	}
	// The manager skips the step and records the table's reason.
	_, _ = r.m.HandleSoakHealthy(ctx, repo, old)
	if got := r.promoStatus(t, repo); got != hubstore.ReleasePromoSoaking {
		t.Errorf("superseded promotion %s after the manager's healthy step, want soaking", got)
	}
	if got := r.planState(t, repo); got != hubstore.ReleasePlanSoaking {
		t.Errorf("plan %s after the manager's healthy step on a superseded promotion, want soaking", got)
	}
	entries, err := r.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repo})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(entries, func(e hubstore.AuditEntry) bool {
		return e.Action == hubsupervisor.AuditActionReleaseTransitionSkipped && e.Target == old
	}) {
		t.Error("manager skipped a superseded promotion's healthy step without recording the reason")
	}
	rollbacks := r.rollbacks()
	r.post(t, r.supTok, repoPath(repo)+"/release-promotions/"+old+"/soak-result", `{"result":"failed","reason":"alert"}`)
	if r.rollbacks() != rollbacks {
		t.Error("failed soak of a superseded promotion ran a rollback")
	}
	if got := r.promoStatus(t, repo); got == hubstore.ReleasePromoRollbackFailed || got == hubstore.ReleasePromoRolledBack || got == hubstore.ReleasePromoHealthy {
		t.Errorf("superseded promotion %s after a failed report, want frozen", got)
	}

	// A promote card for another head never promotes the plan.
	const plan = "rc-head"
	r.seedCase(t, plan, hubstore.ReleasePlanAwaitingPromotionApproval, releaseplan.PromoNone, false)
	other := strings.Repeat("d", 40)
	details, _ := json.Marshal(releaseplan.PromoteApprovalDetails{Repo: plan, PlanID: tblPlan(plan), HeadSHA: other, TrainKind: releaseplan.TrainSolo})
	card := releaseplan.PromoteApprovalID(plan, tblPlan(plan), other)
	if _, err := r.st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: card, HubRepoID: plan, Kind: releaseplan.PromoteKind, TargetRef: tblPlan(plan), Summary: "promote", DetailsJSON: string(details), CreatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	code, out = r.post(t, r.ownerTok, "/api/v1/approvals/"+card+"/decide", `{"decision":"approve"}`)
	if code != http.StatusConflict {
		t.Errorf("approving a promote card for another head = %d %v, want 409", code, out)
	}
	if got := r.planState(t, plan); got != hubstore.ReleasePlanAwaitingPromotionApproval {
		t.Errorf("plan %s after approving another head's card, want %s", got, hubstore.ReleasePlanAwaitingPromotionApproval)
	}
	if a, err := r.st.GetApproval(ctx, card); err != nil || a.Status != hubstore.ApprovalPending {
		t.Errorf("another head's card = (%+v, %v), want pending", a, err)
	}
	if _, err := r.m.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.planState(t, plan); got == hubstore.ReleasePlanPromoting {
		t.Error("manager promoted the plan on another head's card")
	}
	r.checkGate(t, "other head card", plan)
}
