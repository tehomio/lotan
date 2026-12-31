package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
)

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// A supervisor freezes the run's own plan during its soak, and the soak
// fails: the rollback waits on the freeze, which only an admin's unfreeze
// lifts; the plan returns to its recorded pre-freeze state and the rollback runs.
func TestReleaseControlAdminUnfreezeLetsTheRollbackOfAFrozenOwnPlanRun(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
	g.editPlan(t, func(p *hubstore.ReleasePlan) {
		p.State, p.FreezeReason = hubstore.ReleasePlanFrozen, "supervisor: error budget burning"
	})
	if _, err := g.c.FailSoak(ctx, run.RunID, "error budget burning", supActor); err != nil {
		t.Fatal(err)
	}
	g.ticks(t, 5)
	if g.f.count("revert") != 0 {
		t.Fatalf("calls = %v, want no revert while the run's plan is frozen", g.f.calls)
	}
	var d map[string]any
	_ = json.Unmarshal([]byte(g.steps(t, run.RunID, 1)["rollback"].DetailJSON), &d)
	if w, _ := d["waiting"].(string); !strings.Contains(w, "frozen") {
		t.Fatalf("rollback detail = %v, want it waiting on the frozen plan", d)
	}

	if _, err := g.c.UnfreezePlan(ctx, repoID, rcPlan, supActor); err == nil {
		t.Fatal("a supervisor unfroze the plan, want refused")
	}
	to, err := g.c.UnfreezePlan(ctx, repoID, rcPlan, adminActor)
	if err != nil || to != hubstore.ReleasePlanPromoting {
		t.Fatalf("admin unfreeze = %q, %v; want promoting", to, err)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanPromoting || p.FreezeReason != "" {
		t.Fatalf("plan = %s (%q), want promoting with its freeze reason cleared", p.State, p.FreezeReason)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if g.f.count("revert "+rcTevel) != 1 {
		t.Fatalf("calls = %v, want the revert opened once the plan was unfrozen", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run never takes over a person's hold or leaves a freeze behind
// A plan a live run's failed soak froze goes back to the state the run
// recorded for it, whichever admin acts.
func TestReleaseControlAdminUnfreezeReturnsAPlanARunFrozeToItsRecordedState(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	queueOtherPlan(t, g)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("other plan = %s, want frozen behind the failed run", p.State)
	}
	g.adminTakes(t)
	to, err := g.c.UnfreezePlan(ctx, repoID, "plan-2", hubsupervisor.ReleaseActor{Role: releaseplan.ActorAdmin, Name: "bob"})
	if err != nil || to != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("other admin unfreeze = %q, %v; want awaiting_plan_approval", to, err)
	}
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanAwaitingPlanApproval || p.FreezeReason != "" {
		t.Fatalf("other plan = %s (%q), want its recorded state back", p.State, p.FreezeReason)
	}
	// A plan that is not frozen has nothing to undo.
	if _, err := g.c.UnfreezePlan(ctx, repoID, "plan-2", adminActor); err == nil {
		t.Fatal("unfreeze of a plan that is not frozen succeeded, want refused")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// A frozen plan with a migration collision goes back to plan approval,
// where a person can reject it; without release control, or through
// another release-controlled repository, nothing moves.
func TestReleaseControlAdminUnfreezeSendsACollidingPlanBackToPlanApproval(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	if _, err := g.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-3", HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact), TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanFrozen, FreezeReason: "release run rr-x failed after its rollout: soak failed",
		CollisionError: "migration version 0042 is also in plan-1", CreatedAt: rpStart, UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	g.pol.Enabled = false
	if _, err := g.c.UnfreezePlan(ctx, repoID, "plan-3", adminActor); !errors.Is(err, hubsupervisor.ErrReleaseControlOff) {
		t.Fatalf("unfreeze without release control = %v, want ErrReleaseControlOff", err)
	}
	if p := g.plan(t, "plan-3"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan without release control = %s, want still frozen", p.State)
	}
	g.pol.Enabled = true
	if err := g.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "r2", RepoName: "r2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.c.UnfreezePlan(ctx, "r2", "plan-3", adminActor); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("unfreeze through another repository = %v, want ErrNotFound", err)
	}
	if p := g.plan(t, "plan-3"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan unfrozen through another repository = %s, want still frozen", p.State)
	}
	to, err := g.c.UnfreezePlan(ctx, repoID, "plan-3", adminActor)
	if err != nil || to != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("unfreeze of a colliding plan = %q, %v; want awaiting_plan_approval", to, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// P2-1(a): Freezing an awaiting_plan_approval plan through the HTTP route (and
// double-freezing it) preserves awaiting_plan_approval so an admin's unfreeze
// never turns it into needs_human (an active merge gate), and Aaron's rejection
// cancels it whether rejected before or after unfreeze.
func TestReleaseControlAdminUnfreezeRestoresAwaitingPlanApprovalAndAllowsReject(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	supToken := "rc-sup-freeze-token"
	if _, err := g.st.CreateToken(ctx, hubstore.NewToken{
		Name: "sup-freeze", TokenHash: hubstore.HashToken(supToken),
		Role: hubstore.RoleSupervisor, Repos: []string{repoID}, Now: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}
	base := g.hub(t)
	newPendingPlan := func(planID string) string {
		t.Helper()
		apprID := releaseplan.PlanApprovalID(repoID, planID)
		if _, err := g.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: planID, HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact),
			TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanAwaitingPlanApproval,
			RequiresPlanApproval: true, PlanApprovalID: apprID, CreatedAt: g.clk.now(), UpdatedAt: g.clk.now(),
		}); err != nil {
			t.Fatal(err)
		}
		details, _ := json.Marshal(releaseplan.PlanApprovalDetails{Repo: repoID, PlanID: planID, TrainKind: releaseplan.TrainBatchable})
		if _, err := g.st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: apprID, HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, TargetRef: planID,
			Summary: "approve " + planID, DetailsJSON: string(details), CreatedAt: g.clk.now(),
		}); err != nil {
			t.Fatal(err)
		}
		return apprID
	}

	// Case 1: supervisor freezes awaiting_plan_approval plan, freezes again
	// (double-freeze), Aaron rejects the card while frozen, admin unfreezes ->
	// returns to awaiting_plan_approval, and the pipeline cancels it.
	appr1 := newPendingPlan("plan-reject-while-frozen")
	freezeURL1 := base + "/api/v1/repos/" + repoID + "/release-plans/plan-reject-while-frozen/freeze"
	if code, body := rcCall(t, http.MethodPost, freezeURL1, supToken, `{"reason":"pause 1"}`); code != http.StatusOK {
		t.Fatalf("first freeze = %d %v", code, body)
	}
	if code, body := rcCall(t, http.MethodPost, freezeURL1, supToken, `{"reason":"pause 2"}`); code != http.StatusOK {
		t.Fatalf("second freeze = %d %v", code, body)
	}
	if code, body := rcCall(t, http.MethodPost, base+"/api/v1/approvals/"+appr1+"/decide", rcAdminToken, `{"decision":"reject","note":"no"}`); code != http.StatusOK {
		t.Fatalf("reject while frozen = %d %v", code, body)
	}
	if p := g.plan(t, "plan-reject-while-frozen"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan after reject while frozen = %s, want frozen", p.State)
	}
	if code, body := rcCall(t, http.MethodPost, base+"/api/v1/repos/"+repoID+"/release-plans/plan-reject-while-frozen/unfreeze", rcAdminToken, `{}`); code != http.StatusOK {
		t.Fatalf("admin unfreeze = %d %v", code, body)
	}
	if p := g.plan(t, "plan-reject-while-frozen"); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("plan after admin unfreeze = %s, want awaiting_plan_approval (never needs_human)", p.State)
	}
	mgr := &hubsupervisor.ReleasePipelineManager{
		Store: g.st, Policy: func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy {
			return hubsupervisor.ReleasePipelineRepoPolicy{Enabled: true}
		},
		Now: g.clk.now,
	}
	if _, err := mgr.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if p := g.plan(t, "plan-reject-while-frozen"); p.State != hubstore.ReleasePlanCancelled {
		t.Fatalf("plan after pipeline tick with rejected card = %s, want cancelled", p.State)
	}

	// Case 2: supervisor freezes awaiting_plan_approval plan, admin unfreezes ->
	// returns to awaiting_plan_approval, then Aaron rejects the card -> cancelled.
	appr2 := newPendingPlan("plan-reject-after-unfreeze")
	if code, body := rcCall(t, http.MethodPost, base+"/api/v1/repos/"+repoID+"/release-plans/plan-reject-after-unfreeze/freeze", supToken, `{"reason":"pause"}`); code != http.StatusOK {
		t.Fatalf("freeze = %d %v", code, body)
	}
	if code, body := rcCall(t, http.MethodPost, base+"/api/v1/repos/"+repoID+"/release-plans/plan-reject-after-unfreeze/unfreeze", rcAdminToken, `{}`); code != http.StatusOK {
		t.Fatalf("unfreeze = %d %v", code, body)
	}
	if p := g.plan(t, "plan-reject-after-unfreeze"); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("plan after unfreeze = %s, want awaiting_plan_approval", p.State)
	}
	if code, body := rcCall(t, http.MethodPost, base+"/api/v1/approvals/"+appr2+"/decide", rcAdminToken, `{"decision":"reject","note":"no"}`); code != http.StatusOK {
		t.Fatalf("reject after unfreeze = %d %v", code, body)
	}
	if p := g.plan(t, "plan-reject-after-unfreeze"); p.State != hubstore.ReleasePlanCancelled {
		t.Fatalf("plan after reject = %s, want cancelled", p.State)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// P2-1(b): Freezing a run's own no-promote-approval plan during qualifying or
// during soaking and then having an admin unfreeze it returns it to qualifying
// or soaking so qualification auto-promotes and healthy soak releases the plan.
func TestReleaseControlAdminUnfreezeOwnPlanDuringQualifyingAndSoakingDoesNotStall(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	supToken := "rc-sup-own-token"
	if _, err := g.st.CreateToken(ctx, hubstore.NewToken{
		Name: "sup-own", TokenHash: hubstore.HashToken(supToken),
		Role: hubstore.RoleSupervisor, Repos: []string{repoID}, Now: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}
	// Plan does not require promote approval.
	g.editPlan(t, func(p *hubstore.ReleasePlan) { p.RequiresPromoteApproval = false })
	run := g.attach(t)
	g.until(t, run.RunID, hubstore.ReleaseRunQualifying, 20)
	// Qualification starts: plan enters qualifying.
	g.editPlan(t, func(p *hubstore.ReleasePlan) { p.State = hubstore.ReleasePlanQualifying; p.RCHeadSHA = rcRelSHA })

	base := g.hub(t)
	freezeURL := base + "/api/v1/repos/" + repoID + "/release-plans/" + rcPlan + "/freeze"
	unfreezeURL := base + "/api/v1/repos/" + repoID + "/release-plans/" + rcPlan + "/unfreeze"

	// Freeze and unfreeze during qualifying.
	if code, body := rcCall(t, http.MethodPost, freezeURL, supToken, `{"reason":"check qual"}`); code != http.StatusOK {
		t.Fatalf("freeze during qualifying = %d %v", code, body)
	}
	if code, body := rcCall(t, http.MethodPost, unfreezeURL, rcAdminToken, `{}`); code != http.StatusOK {
		t.Fatalf("unfreeze during qualifying = %d %v", code, body)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanQualifying {
		t.Fatalf("plan after unfreeze during qualifying = %s, want qualifying", p.State)
	}

	// Record passed qualification and tick pipeline: must auto-promote
	// qualifying -> promoting (would stall if unfreeze left plan in needs_human).
	done := g.clk.now()
	if _, err := g.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		QualID: "q-pass", HubRepoID: repoID, PlanID: rcPlan, HeadSHA: rcRelSHA,
		Status: hubstore.ReleaseQualPassed, Layer1Status: hubstore.ReleaseCheckPassed,
		Layer2Status: hubstore.ReleaseCheckPassed, GoldenTierAStatus: hubstore.ReleaseCheckPassed,
		StartedAt: done, CompletedAt: &done, UpdatedAt: done,
	}); err != nil {
		t.Fatal(err)
	}
	mgr := &hubsupervisor.ReleasePipelineManager{
		Store: g.st,
		Policy: func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy {
			return hubsupervisor.ReleasePipelineRepoPolicy{Enabled: true}
		},
		Control: g.c,
		Now:     g.clk.now,
	}
	if _, err := mgr.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanPromoting {
		t.Fatalf("plan after qualification passed = %s, want promoting (auto-promoted)", p.State)
	}
	if err := g.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: 77, HeadRef: "release-please--branches--main", HeadSHA: rcRelSHA, Version: "0.16.0",
		State: hubstore.ReleasePRReleased, BumpKind: hubstore.ReleasePRBumpMinor, FirstSeenAt: done, UpdatedAt: done,
	}); err != nil {
		t.Fatal(err)
	}

	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
	if _, err := mgr.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("plan during soaking = %s, want soaking", p.State)
	}

	// Freeze and unfreeze during soaking.
	if code, body := rcCall(t, http.MethodPost, freezeURL, supToken, `{"reason":"check soak"}`); code != http.StatusOK {
		t.Fatalf("freeze during soaking = %d %v", code, body)
	}
	if code, body := rcCall(t, http.MethodPost, unfreezeURL, rcAdminToken, `{}`); code != http.StatusOK {
		t.Fatalf("unfreeze during soaking = %d %v", code, body)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("plan after unfreeze during soaking = %s, want soaking", p.State)
	}

	// Advance soak to healthy: run ends released AND plan transitions to released.
	g.clk.t = g.clk.t.Add(2 * time.Hour)
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 40)
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan after healthy soak = %s, want released (not stuck open)", p.State)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// N3: A plan frozen when its soak ends must not be left open: the soak waits
// while the plan is frozen (without opening Ring 2 or ending the run released),
// and releases the plan and run once an admin unfreezes it.
func TestReleaseControlSoakWaitsWhileOwnPlanIsFrozenAndReleasesAfterUnfreeze(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.pol.Fleet = false
	g.editPlan(t, func(p *hubstore.ReleasePlan) {
		p.RequiresPlanApproval = false
		p.RequiresPromoteApproval = false
		p.RCHeadSHA = rcRelSHA
		p.State = hubstore.ReleasePlanQualifying
	})
	const supToken = "sup-freeze-n3-tok"
	if _, err := g.st.CreateToken(ctx, hubstore.NewToken{
		Name: "supervisor-n3", TokenHash: hubstore.HashToken(supToken),
		Role: hubstore.RoleSupervisor, Repos: []string{repoID}, Now: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}
	base := g.hub(t)
	freezeURL := base + "/api/v1/repos/" + repoID + "/release-plans/" + rcPlan + "/freeze"
	unfreezeURL := base + "/api/v1/repos/" + repoID + "/release-plans/" + rcPlan + "/unfreeze"

	run := g.attach(t)
	done := g.clk.now()
	if _, err := g.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		QualID: "q-pass-n3", HubRepoID: repoID, PlanID: rcPlan, HeadSHA: rcRelSHA,
		Status: hubstore.ReleaseQualPassed, Layer1Status: hubstore.ReleaseCheckPassed,
		Layer2Status: hubstore.ReleaseCheckPassed, GoldenTierAStatus: hubstore.ReleaseCheckPassed,
		StartedAt: done, CompletedAt: &done, UpdatedAt: done,
	}); err != nil {
		t.Fatal(err)
	}
	mgr := &hubsupervisor.ReleasePipelineManager{
		Store: g.st,
		Policy: func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy {
			return hubsupervisor.ReleasePipelineRepoPolicy{Enabled: true}
		},
		Control: g.c,
		Now:     g.clk.now,
	}
	if _, err := mgr.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: 77, HeadRef: "release-please--branches--main", HeadSHA: rcRelSHA, Version: "0.16.0",
		State: hubstore.ReleasePRReleased, BumpKind: hubstore.ReleasePRBumpMinor, FirstSeenAt: done, UpdatedAt: done,
	}); err != nil {
		t.Fatal(err)
	}

	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
	if _, err := mgr.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("plan during soaking = %s, want soaking", p.State)
	}

	// Supervisor freezes the plan during the soak and nobody unfreezes before the soak ends.
	if code, body := rcCall(t, http.MethodPost, freezeURL, supToken, `{"reason":"hold before release"}`); code != http.StatusOK {
		t.Fatalf("freeze during soaking = %d %v", code, body)
	}
	g.clk.t = g.clk.t.Add(2 * time.Hour)
	g.ticks(t, 5)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunSoaking {
		t.Fatalf("run while plan frozen = %s, want soaking (must not end released while plan is frozen)", got.State)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan = %s, want still frozen", p.State)
	}
	ring2s, err := g.st.ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{
		HubRepoID: repoID, PlanID: rcPlan, Ring: hubstore.ReleaseRing2Fleet,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r2 := range ring2s {
		if r2.Status != hubstore.ReleasePromoPending {
			t.Fatalf("Ring 2 promotion = %s while plan frozen, want pending", r2.Status)
		}
	}

	// Admin unfreezes the plan: it returns to soaking, and the next tick finishes both run and plan.
	if code, body := rcCall(t, http.MethodPost, unfreezeURL, rcAdminToken, `{}`); code != http.StatusOK {
		t.Fatalf("unfreeze after soak = %d %v", code, body)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("plan after unfreeze = %s, want soaking", p.State)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 10)
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan after run released = %s, want released", p.State)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// P3: A read error of the freeze record is surfaced instead of silently falling
// back to needs_human.
func TestReleaseControlAdminUnfreezeSurfacesFreezeStateReadError(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.editPlan(t, func(p *hubstore.ReleasePlan) {
		p.State = hubstore.ReleasePlanFrozen
		p.FreezeReason = "supervisor: hold"
	})
	readErr := errors.New("freeze state store unavailable")
	g.ctlStore = &freezeStateErrStore{Store: g.st, err: readErr}
	g.c = g.controller(t)

	to, err := g.c.UnfreezePlan(ctx, repoID, rcPlan, adminActor)
	if !errors.Is(err, readErr) {
		t.Fatalf("UnfreezePlan = (%q, %v), want error wrapping %v", to, err, readErr)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan = %s after freeze state read error, want still frozen (must not fall back to needs_human)", p.State)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// R5: Waiting on a frozen plan after the soak end is bounded and wakes a person,
// keeps sampling so a hub restart is detected, and lets a supervisor fail the soak.
func TestReleaseControlFrozenPlanWaitSamplesAllowsFailAndEscalates(t *testing.T) {
	ctx := context.Background()
	startFrozenAtSoakEnd := func(t *testing.T) (*rcRig, hubstore.ReleaseRun) {
		t.Helper()
		g := newRCRig(t, lotanControl)
		g.pol.Fleet = false
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
		g.editPlan(t, func(p *hubstore.ReleasePlan) {
			p.State = hubstore.ReleasePlanFrozen
			p.FreezeReason = "supervisor: hold before release"
		})
		// Reach the soak's planned end while the plan is frozen.
		g.clk.t = g.clk.t.Add(20 * time.Minute)
		g.ticks(t, 2)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunSoaking {
			t.Fatalf("run while plan frozen = %s, want soaking", got.State)
		}
		return g, run
	}

	t.Run("supervisor can fail soak while waiting on frozen plan", func(t *testing.T) {
		g, run := startFrozenAtSoakEnd(t)
		if _, err := g.c.FailSoak(ctx, run.RunID, "errors detected during freeze", supActor); err != nil {
			t.Fatalf("FailSoak while waiting on frozen plan = %v, want nil", err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunRollingBack, 5)
	})

	t.Run("hub restart during frozen plan wait is detected and rolls back", func(t *testing.T) {
		g, run := startFrozenAtSoakEnd(t)
		g.rt.set("0.16.0", "boot-3", g.clk.now())
		g.clk.t = g.clk.t.Add(time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunRollingBack, 5)
	})

	t.Run("frozen plan wait is bounded and wakes a person", func(t *testing.T) {
		g, run := startFrozenAtSoakEnd(t)
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseFrozenWaitTimeout + time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 5)
		if len(g.woke(hubsupervisor.WakeReleaseNeedsHuman)) == 0 {
			t.Fatalf("want %s wake after frozen plan wait limit", hubsupervisor.WakeReleaseNeedsHuman)
		}
	})

	// A trigger=end soak wake tells the supervisor the soak is over (HubBridge
	// drops the run from its rollout outage watch), so it must not be sent
	// while the run keeps soaking on a held plan, and must be sent once when
	// the soak finishes after the unfreeze.
	t.Run("soak end wake is held while the plan is frozen and sent once after unfreeze", func(t *testing.T) {
		endWakes := func(g *rcRig) int {
			n := 0
			for _, w := range g.woke(hubsupervisor.WakeReleaseSoakCheck) {
				if w.Facts["trigger"] == releasesoak.WakeEnd {
					n++
				}
			}
			return n
		}
		g, run := startFrozenAtSoakEnd(t)
		g.clk.t = g.clk.t.Add(10 * time.Minute)
		g.ticks(t, 2)
		if n := endWakes(g); n != 0 {
			t.Fatalf("trigger=end soak wakes while plan frozen = %d, want 0", n)
		}
		g.editPlan(t, func(p *hubstore.ReleasePlan) {
			p.State = hubstore.ReleasePlanSoaking
			p.FreezeReason = ""
		})
		g.until(t, run.RunID, hubstore.ReleaseRunReleased, 10)
		if n := endWakes(g); n != 1 {
			t.Fatalf("trigger=end soak wakes after unfreeze = %d, want 1", n)
		}
	})

	t.Run("extending soak while frozen resumes soaking wait and unfreeze restores sample interval", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.pol.Fleet = false
		g.pol.SoakMinutes = 180
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
		g.editPlan(t, func(p *hubstore.ReleasePlan) {
			p.State = hubstore.ReleasePlanFrozen
			p.FreezeReason = "supervisor: hold before release"
		})
		g.clk.t = g.clk.t.Add(185 * time.Minute)
		g.ticks(t, 2)
		if _, err := g.c.ExtendSoak(ctx, run.RunID, 3*time.Hour, "watching error rate", supActor); err != nil {
			t.Fatalf("ExtendSoak = %v", err)
		}
		// Advancing past ReleaseFrozenWaitTimeout while the extended soak is
		// still running must NOT fire plan-frozen or claim the soak is healthy.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseFrozenWaitTimeout + time.Minute)
		g.ticks(t, 2)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunSoaking {
			t.Fatalf("run = %s while extended soak is running, want soaking", got.State)
		}
		if w, _ := stepDetail(t, g.steps(t, run.RunID, 1)["soak"])["waiting"].(string); !strings.Contains(w, "soaking until") {
			t.Fatalf("soak waiting = %q, want normal soaking wait while extended", w)
		}

		// Unfreeze while still soaking: one forced sample runs, then a sub-interval
		// tick does not sample again.
		g.editPlan(t, func(p *hubstore.ReleasePlan) {
			p.State = hubstore.ReleasePlanSoaking
			p.FreezeReason = ""
		})
		g.clk.t = g.clk.t.Add(time.Second)
		g.tick(t)
		st1, err := releasesoak.UnmarshalState(g.run(t, run.RunID).SoakJSON)
		if err != nil || st1.LastSampleAt == nil {
			t.Fatalf("soak after unfreeze = %+v, %v", st1, err)
		}
		g.clk.t = g.clk.t.Add(time.Second)
		g.tick(t)
		st2, err := releasesoak.UnmarshalState(g.run(t, run.RunID).SoakJSON)
		if err != nil || st2.LastSampleAt == nil || !st2.LastSampleAt.Equal(*st1.LastSampleAt) {
			t.Fatalf("sub-interval tick sampled again: before=%v after=%v", st1.LastSampleAt, st2.LastSampleAt)
		}
	})
}
