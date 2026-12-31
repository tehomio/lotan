package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const epicID = "lotan-epic1"

// pipelineRig is a release pipeline manager over a real store, the real
// defects bead filer on an in-memory tracker, a recording relay, and a real
// deploy executor (staging and prod adapters) whose commands a fakeRunner
// records.
type pipelineRig struct {
	st      hubstore.Store
	m       *hubsupervisor.ReleasePipelineManager
	tracker *fakeDoltTracker
	relay   *supervisorflows.FakeRelay
	runner  *fakeRunner
}

func pipelinePolicy() hubsupervisor.ReleasePipelineRepoPolicy {
	pol := hubsupervisor.DefaultReleasePipelineRepoPolicy()
	pol.StagingAdapter, pol.ProdSoakAdapter = "staging", "prod"
	return pol
}

func newPipeline(t *testing.T, pol hubsupervisor.ReleasePipelineRepoPolicy) *pipelineRig {
	t.Helper()
	st := newStore(t)
	tracker := newFakeDoltTracker("r1")
	relay := &supervisorflows.FakeRelay{}
	runner := &fakeRunner{}
	exec := &hubdeploy.Executor{
		Adapters: map[string]hubdeploy.DeployAdapterConfig{
			"staging": {Command: []string{"/usr/bin/stage"}},
			"prod":    {Command: []string{"/usr/bin/deploy"}, RollbackCommand: []string{"/usr/bin/rollback"}},
		},
		Runner: runner,
	}
	c := &clock{t: rpStart}
	return &pipelineRig{
		st: st, tracker: tracker, relay: relay, runner: runner,
		m: &hubsupervisor.ReleasePipelineManager{
			Store:  st,
			Policy: func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy { return pol },
			Beads: &hubsupervisor.HubDefectsAdapter{Repos: st, Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) {
				return tracker, nil
			}},
			Deploy:   &hubsupervisor.DeployRunner{Executor: exec, Trains: st},
			Rollback: hubserver.PostDeploy{Exec: exec, Store: st, Now: c.now},
			Relay:    relay,
			Now:      c.now,
		},
	}
}

func putPlan(t *testing.T, st hubstore.Store, p hubstore.ReleasePlan) {
	t.Helper()
	p.HubRepoID = repoID
	if p.Archetype == "" {
		p.Archetype = hubstore.ReleaseArchetypeVersionedArtifact
	}
	if p.TrainKind == "" {
		p.TrainKind = hubstore.ReleaseTrainKindPatch
	}
	if p.ItemsJSON == "" {
		p.ItemsJSON = `["` + epicID + `"]`
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = rpStart.Add(-time.Hour)
	}
	if _, err := st.PutReleasePlan(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func putQual(t *testing.T, st hubstore.Store, q hubstore.ReleaseQualification) hubstore.ReleaseQualification {
	t.Helper()
	q.HubRepoID = repoID
	if q.StartedAt.IsZero() {
		q.StartedAt = rpStart.Add(-time.Minute)
	}
	out, err := st.UpsertReleaseQualification(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func getPlan(t *testing.T, st hubstore.Store, id string) hubstore.ReleasePlan {
	t.Helper()
	p, err := st.GetReleasePlan(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func pipelineTick(t *testing.T, m *hubsupervisor.ReleasePipelineManager) []supervisorflows.WakeException {
	t.Helper()
	wakes, err := m.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	return wakes
}

func wakeKinds(wakes []supervisorflows.WakeException) []string {
	var out []string
	for _, w := range wakes {
		out = append(out, w.Kind)
	}
	return out
}

func openBeads(t *testing.T, tr *fakeDoltTracker) []beads.Record {
	t.Helper()
	recs, err := tr.Unfinished()
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func causedBy(r beads.Record) []string {
	var out []string
	for _, d := range r.Dependencies {
		if d.Type == beads.CausedByDependency {
			out = append(out, d.DependsOnID)
		}
	}
	return out
}

func TestReleasePipelineRCFailuresFileReproBeadsThenEscalateAfterMaxCycles(t *testing.T) {
	rig := newPipeline(t, pipelinePolicy())
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanActive})
	q1 := putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaA, RCTag: "v0.19.0-rc.1.aaaaaaa", Cycle: 1, Status: hubstore.ReleaseQualFailed,
		Layer1Status: hubstore.ReleaseCheckFailed,
	})

	// Cycle 1 fails: one repro-first bug bead, drained, and the plan goes
	// back to active for the fix.
	if kinds := wakeKinds(pipelineTick(t, rig.m)); len(kinds) != 0 {
		t.Fatalf("wakes after cycle 1 = %v, want none", kinds)
	}
	p := getPlan(t, rig.st, "plan-1")
	if p.State != hubstore.ReleasePlanActive || p.RCCyclesUsed != 1 || p.RCHeadSHA != shaA {
		t.Fatalf("plan after cycle 1 = %s used=%d head=%s, want active, 1, %s", p.State, p.RCCyclesUsed, p.RCHeadSHA, shaA)
	}
	recs := openBeads(t, rig.tracker)
	if len(recs) != 1 {
		t.Fatalf("beads = %+v, want one RC bug bead", recs)
	}
	bug := recs[0]
	if bug.IssueType != "bug" || !slices.Contains(bug.Labels, "rc-regression") || !slices.Contains(bug.Labels, "defect:repro-required") ||
		!slices.Equal(causedBy(bug), []string{epicID}) {
		t.Fatalf("RC bead = %+v, want a repro-first rc-regression bug caused-by %s", bug, epicID)
	}
	if got := rig.relay.Calls(); !slices.Equal(got, []string{"drain hub:" + repoID + " " + bug.ID}) {
		t.Fatalf("relay calls = %v, want the bead drained", got)
	}
	q, err := rig.st.GetReleaseQualification(context.Background(), q1.QualID)
	if err != nil || !strings.Contains(q.FiledBeadsJSON, bug.ID) {
		t.Fatalf("qualification filed beads = %q, %v; want %s", q.FiledBeadsJSON, err, bug.ID)
	}

	// The same failure is counted once.
	pipelineTick(t, rig.m)
	if n := len(openBeads(t, rig.tracker)); n != 1 || getPlan(t, rig.st, "plan-1").RCCyclesUsed != 1 {
		t.Fatalf("re-tick filed %d beads, cycles %d; want the failure counted once", n, getPlan(t, rig.st, "plan-1").RCCyclesUsed)
	}

	// The fix's RC fails cycle 2 too: the cycles are spent.
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaB, Cycle: 2, Status: hubstore.ReleaseQualFailed, Layer2Status: hubstore.ReleaseCheckFailed,
	})
	if kinds := wakeKinds(pipelineTick(t, rig.m)); !slices.Equal(kinds, []string{hubsupervisor.WakeRCQualificationExhausted}) {
		t.Fatalf("wakes after cycle 2 = %v, want one %s", kinds, hubsupervisor.WakeRCQualificationExhausted)
	}
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanNeedsHuman || p.RCCyclesUsed != 2 {
		t.Fatalf("plan after cycle 2 = %s used=%d, want needs_human, 2", p.State, p.RCCyclesUsed)
	}
}

func TestReleasePipelineStagesSoloRCThenAwaitsPromoteApproval(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	putPlan(t, rig.st, hubstore.ReleasePlan{
		PlanID: "plan-1", State: hubstore.ReleasePlanQualifying, TrainKind: hubstore.ReleaseTrainKindSolo,
		RequiresStaging: true, RequiresPromoteApproval: true,
	})
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaA, RCTag: "v0.19.0-rc.1.aaaaaaa", Cycle: 1, Status: hubstore.ReleaseQualPassed,
		Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
	})
	pr := rpPR(1, "0.18.1")
	pr.HeadRef, pr.HeadSHA = "release-please--branches--main", shaA
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}}
	prs := newReleaseManager(rig.st, f, &clock{t: rpStart}, autoPolicy())
	prs.Attestation = rig.m
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{ReleasePipeline: rig.m, ReleasePRs: prs, Sink: sink})

	if err := h.SyncReleasePipeline(ctx); err != nil {
		t.Fatal(err)
	}
	if rig.runner.count() != 1 || rig.runner.runs[0][0] != "/usr/bin/stage" {
		t.Fatalf("deploy runs = %v, want the staging adapter once", rig.runner.runs)
	}
	q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
	if err != nil || q.StagingStatus != hubstore.ReleaseCheckPassed {
		t.Fatalf("qualification staging = %q, %v; want passed", q.StagingStatus, err)
	}
	cardID := releaseplan.PromoteApprovalID(repoID, "plan-1", shaA)
	p := getPlan(t, rig.st, "plan-1")
	if p.State != hubstore.ReleasePlanAwaitingPromotionApproval || p.PromoteApprovalID != cardID {
		t.Fatalf("plan = %s (card %s), want awaiting_promotion_approval with %s", p.State, p.PromoteApprovalID, cardID)
	}
	card, err := rig.st.GetApproval(ctx, cardID)
	if err != nil || card.Kind != releaseplan.PromoteKind || card.Status != hubstore.ApprovalPending {
		t.Fatalf("promote card = %+v, %v; want a pending release-promote card", card, err)
	}

	// The attested head still waits for the promotion approval.
	if err := h.SyncReleasePRs(ctx); err != nil {
		t.Fatal(err)
	}
	if row := wantState(t, rig.st, 1, hubstore.ReleasePRHeld); row.LastError != "awaiting release-promote approval for "+shaA[:7] || f.count("merge 1") != 0 {
		t.Fatalf("release PR = %q, calls %v; want it held for the promote approval", row.LastError, f.calls)
	}

	// The Hub's decide route resolves the card, then calls the host's hook,
	// which promotes the plan and releases the PR of that exact head.
	if err := rig.st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: cardID, Status: hubstore.ApprovalApproved, DecidedBy: "alice", Now: rpStart}); err != nil {
		t.Fatal(err)
	}
	h.ApprovalDecided(ctx, card)
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanPromoting {
		t.Fatalf("plan after promote approval = %s, want promoting", p.State)
	}
	if rig.runner.count() != 1 {
		t.Fatalf("deploy runs = %d, want staging not repeated", rig.runner.count())
	}
	if f.count("merge 1") != 1 {
		t.Fatalf("calls = %v, want the promoted head merged", f.calls)
	}
}

func TestReleasePipelineReleasedHeadOpensRing1AndHealthySoakReleasesPlan(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanPromoting, RCHeadSHA: shaA})
	soak := hubstore.DeploySoak{
		SoakID: "soak-1", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaB, PreviousSHA: shaA,
		Status: "soaking", StartedAt: rpStart, SoakEndsAt: rpStart.Add(15 * time.Minute),
	}
	if err := rig.st.UpsertDeploySoak(ctx, soak); err != nil {
		t.Fatal(err)
	}

	// Nothing happens until the ReleasePRManager released the exact head.
	pipelineTick(t, rig.m)
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanPromoting {
		t.Fatalf("plan = %s before the release, want promoting", p.State)
	}
	if err := rig.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: 7, State: hubstore.ReleasePRReleased, HeadSHA: shaA, MergeSHA: shaB,
		Version: "0.19.0", BumpKind: hubstore.ReleasePRBumpMinor,
	}); err != nil {
		t.Fatal(err)
	}
	pipelineTick(t, rig.m)
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("plan = %s after the release, want soaking", p.State)
	}
	ring1, err := rig.st.ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{PlanID: "plan-1", Ring: hubstore.ReleaseRing1ProdSoak})
	if err != nil || len(ring1) != 1 || ring1[0].Status != hubstore.ReleasePromoSoaking || ring1[0].SoakID != "soak-1" ||
		ring1[0].ReleaseTag != "v0.19.0" || ring1[0].OriginEpic != epicID {
		t.Fatalf("ring 1 = %+v, %v; want one soaking v0.19.0 row linked to soak-1 and %s", ring1, err, epicID)
	}

	// lgw5 promotes the deploy soak healthy: Ring 2 opens, the plan is released.
	soak.Status = "healthy"
	if err := rig.st.UpsertDeploySoak(ctx, soak); err != nil {
		t.Fatal(err)
	}
	pipelineTick(t, rig.m)
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan = %s after a healthy soak, want released", p.State)
	}
	ring2, err := rig.st.ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{PlanID: "plan-1", Ring: hubstore.ReleaseRing2Fleet})
	if err != nil || len(ring2) != 1 || ring2[0].Status != hubstore.ReleasePromoDeploying {
		t.Fatalf("ring 2 = %+v, %v; want it open (deploying)", ring2, err)
	}
}

func TestReleasePipelineSoakFailureRollsBackFreezesTrainAndDrainsFixBead(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
		SoakID: "soak-1", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaB, PreviousSHA: shaA,
		Status: "soaking", StartedAt: rpStart, SoakEndsAt: rpStart.Add(15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanSoaking})
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-2", State: hubstore.ReleasePlanActive, ItemsJSON: `["lotan-epic2"]`})
	if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-1", HubRepoID: repoID, PlanID: "plan-1", ReleaseTag: "v0.19.0", CommitSHA: shaB,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-1", OriginEpic: epicID,
		StartedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{ReleasePipeline: rig.m, Sink: sink})

	out, err := h.HandleSoakFailure(ctx, repoID, "promo-1", "error rate 12%")
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != hubstore.ReleasePromoRolledBack || out.FrozenPlans != 2 || out.FixBeadID == "" || !out.Drained {
		t.Fatalf("outcome = %+v, want rolled back, 2 plans frozen, a drained fix bead", out)
	}
	if rig.runner.count() != 1 || rig.runner.runs[0][0] != "/usr/bin/rollback" {
		t.Fatalf("deploy runs = %v, want the lgw5 rollback once", rig.runner.runs)
	}
	rt, err := rig.st.GetReleaseTrain(ctx, repoID)
	if err != nil || !rt.ReleaseHold || rt.Mode != hubstore.ModePatchOnly || !strings.Contains(rt.HoldReason, "soak failure on v0.19.0") {
		t.Fatalf("release train = %+v, %v; want release_hold, patch-only and the soak failure reason", rt, err)
	}
	for _, id := range []string{"plan-1", "plan-2"} {
		if p := getPlan(t, rig.st, id); p.State != hubstore.ReleasePlanFrozen {
			t.Fatalf("%s = %s, want frozen", id, p.State)
		}
	}
	recs := openBeads(t, rig.tracker)
	if len(recs) != 1 || recs[0].ID != out.FixBeadID {
		t.Fatalf("beads = %+v, want the one fix bead %s", recs, out.FixBeadID)
	}
	fix := recs[0]
	for _, l := range []string{"defect", "defect:repro-required", "soak-regression"} {
		if !slices.Contains(fix.Labels, l) {
			t.Fatalf("fix bead labels = %v, want %s", fix.Labels, l)
		}
	}
	if !slices.Equal(causedBy(fix), []string{epicID}) || fix.Priority == nil || *fix.Priority > 1 {
		t.Fatalf("fix bead = %+v, want a P0/P1 bead caused-by %s", fix, epicID)
	}
	if got := rig.relay.Calls(); !slices.Equal(got, []string{"drain hub:" + repoID + " " + fix.ID}) {
		t.Fatalf("relay calls = %v, want the fix bead drained", got)
	}
	var freeze int
	for _, w := range sink.got() {
		if w.GetKind() == hubsupervisor.WakeReleaseSoakFreeze {
			freeze++
			var e supervisorflows.WakeException
			if err := json.Unmarshal([]byte(w.GetDetailsJson()), &e); err != nil || e.Severity != supervisorflows.WakeEscalate {
				t.Fatalf("freeze wake = %s, %v; want an escalation", w.GetDetailsJson(), err)
			}
			// A held train with frozen plans blocks every release: a sev1.
			if sev, _, impact := wakeClass(t, w); sev != supervisorflows.Sev1 || impact == "" {
				t.Fatalf("freeze wake classifies %s %q, want a sev1 with an impact", sev, impact)
			}
		}
	}
	if freeze != 1 {
		t.Fatalf("wakes = %v, want one %s", sink.got(), hubsupervisor.WakeReleaseSoakFreeze)
	}

	// A repeated report is handled once.
	again, err := h.HandleSoakFailure(ctx, repoID, "promo-1", "error rate 12%")
	if err != nil || !again.AlreadyHandled || rig.runner.count() != 1 || len(openBeads(t, rig.tracker)) != 1 {
		t.Fatalf("repeat = %+v, %v (runs %d); want it already handled, no second rollback or bead", again, err, rig.runner.count())
	}
}

func TestReleasePipelineFixCommitRCAfterExhaustedCyclesRequalifies(t *testing.T) {
	rig := newPipeline(t, pipelinePolicy())
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanActive})
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualFailed, StartedAt: rpStart.Add(-3 * time.Minute),
	})
	pipelineTick(t, rig.m)
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaA, Cycle: 2, Status: hubstore.ReleaseQualFailed, StartedAt: rpStart.Add(-2 * time.Minute),
	})
	pipelineTick(t, rig.m)
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanNeedsHuman {
		t.Fatalf("plan = %s, want needs_human after both cycles failed", p.State)
	}

	// A person's fix commit gets a fresh RC (cycle 1 of its own head): the
	// plan qualifies it rather than staying behind the old head's cycle 2.
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaB, Status: hubstore.ReleaseQualQueued, StartedAt: rpStart.Add(-time.Minute),
	})
	pipelineTick(t, rig.m)
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanQualifying || p.RCHeadSHA != shaB {
		t.Fatalf("plan = %s head %s, want qualifying %s", p.State, p.RCHeadSHA, shaB)
	}
}

func TestReleasePipelineNewHeadFailureAtDefaultCycleIsCounted(t *testing.T) {
	rig := newPipeline(t, pipelinePolicy())
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanActive})
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualFailed, StartedAt: rpStart.Add(-2 * time.Minute),
	})
	pipelineTick(t, rig.m)
	fix := putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaB, Status: hubstore.ReleaseQualQueued, StartedAt: rpStart.Add(-time.Minute),
	})
	pipelineTick(t, rig.m)
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanQualifying || p.RCHeadSHA != shaB {
		t.Fatalf("plan = %s head %s, want qualifying %s", p.State, p.RCHeadSHA, shaB)
	}

	fix.Status = hubstore.ReleaseQualFailed
	putQual(t, rig.st, fix)
	if kinds := wakeKinds(pipelineTick(t, rig.m)); !slices.Equal(kinds, []string{hubsupervisor.WakeRCQualificationExhausted}) {
		t.Fatalf("wakes = %v, want one %s", kinds, hubsupervisor.WakeRCQualificationExhausted)
	}
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanNeedsHuman || p.RCCyclesUsed != 2 {
		t.Fatalf("plan = %s used=%d, want needs_human, 2", p.State, p.RCCyclesUsed)
	}
	if n := len(openBeads(t, rig.tracker)); n != 2 {
		t.Fatalf("beads = %d, want one per failed RC", n)
	}
}

func TestReleasePipelineAttestationGateFollowsPlanState(t *testing.T) {
	cases := []struct {
		name          string
		plan          hubstore.ReleasePlan
		class         releasetrain.Classification
		wantSatisfied bool
	}{
		{
			name:  "frozen plan holds a passed head",
			plan:  hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanFrozen, RCHeadSHA: shaA},
			class: releasetrain.ClassReleaseMinor,
		},
		{
			name:  "cancelled plan holds a passed head",
			plan:  hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanCancelled, RCHeadSHA: shaA},
			class: releasetrain.ClassReleaseMinor,
		},
		{
			name: "admin-promoted solo plan releases its head without a card",
			plan: hubstore.ReleasePlan{
				PlanID: "plan-1", State: hubstore.ReleasePlanPromoting, RCHeadSHA: shaA,
				TrainKind: hubstore.ReleaseTrainKindSolo, RequiresPromoteApproval: true,
			},
			class:         releasetrain.ClassReleaseMajor,
			wantSatisfied: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rig := newPipeline(t, pipelinePolicy())
			putPlan(t, rig.st, tc.plan)
			putQual(t, rig.st, hubstore.ReleaseQualification{
				PlanID: "plan-1", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualPassed,
				Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
			})
			v, err := rig.m.CheckReleasePR(ctx, hubstore.Repo{HubRepoID: repoID}, hubsupervisor.ReleasePRCheck{HeadSHA: shaA}, tc.class, rpStart)
			if err != nil {
				t.Fatal(err)
			}
			if v.Satisfied != tc.wantSatisfied || v.Readiness == nil || !v.Readiness.Required {
				t.Fatalf("verdict = %+v, want satisfied=%v with a required readiness gate", v, tc.wantSatisfied)
			}
		})
	}
}

func TestCheckReleasePRKeysPromotionApprovalToApprovedCardHead(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: repoID}
	cardSHA1ID := releaseplan.PromoteApprovalID(repoID, "plan-1", shaA)
	cardDetails, err := json.Marshal(releaseplan.PromoteApprovalDetails{
		Repo: repoID, PlanID: "plan-1", HeadSHA: shaA, TrainKind: hubstore.ReleaseTrainKindSolo,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, class := range []releasetrain.Classification{releasetrain.ClassReleasePatch, releasetrain.ClassReleaseMajor} {
		name := "rcHead=" + shaB[:7] + "/class=" + class.String()
		t.Run(name, func(t *testing.T) {
			rig := newPipeline(t, pipelinePolicy())
			putPlan(t, rig.st, hubstore.ReleasePlan{
				PlanID:                  "plan-1",
				State:                   hubstore.ReleasePlanPromoting,
				TrainKind:               hubstore.ReleaseTrainKindSolo,
				RequiresPromoteApproval: true,
				PromoteApprovalID:       cardSHA1ID,
				RCHeadSHA:               shaB,
			})
			if _, err := rig.st.PutApproval(ctx, hubstore.Approval{
				ApprovalID:  cardSHA1ID,
				HubRepoID:   repoID,
				Kind:        releaseplan.PromoteKind,
				TargetRef:   "plan-1",
				Summary:     "promote shaA",
				DetailsJSON: string(cardDetails),
				CreatedAt:   rpStart,
			}); err != nil {
				t.Fatal(err)
			}
			if err := rig.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
				ApprovalID: cardSHA1ID, Status: hubstore.ApprovalApproved, DecidedBy: "admin", Now: rpStart,
			}); err != nil {
				t.Fatal(err)
			}
			putQual(t, rig.st, hubstore.ReleaseQualification{
				QualID: "q-shaB", PlanID: "plan-1", HeadSHA: shaB, Cycle: 2, Status: hubstore.ReleaseQualPassed,
				Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
				StartedAt: rpStart.Add(time.Minute), UpdatedAt: rpStart.Add(time.Minute),
			})

			v, err := rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{HeadSHA: shaB}, class, rpStart.Add(2*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			wantReason := "awaiting release-promote approval for " + shaB[:7]
			if v.Satisfied || v.Reason != wantReason {
				t.Fatalf("CheckReleasePR(shaB, %s) = %+v, want Satisfied=false Reason=%q", class, v, wantReason)
			}
		})
	}
}

func TestCheckReleasePRResolvesActiveGatingPlanOverQualificationPlanID(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: repoID}
	cardSHA1ID := releaseplan.PromoteApprovalID(repoID, "plan-solo", shaA)
	cardDetails, err := json.Marshal(releaseplan.PromoteApprovalDetails{
		Repo: repoID, PlanID: "plan-solo", HeadSHA: shaA, TrainKind: hubstore.ReleaseTrainKindSolo,
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		qualPlanID     string
		extraPatchPlan bool
	}{
		{name: "planless qualification", qualPlanID: ""},
		{name: "qualification naming different patch plan", qualPlanID: "plan-patch", extraPatchPlan: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPipeline(t, pipelinePolicy())
			putPlan(t, rig.st, hubstore.ReleasePlan{
				PlanID:                  "plan-solo",
				State:                   hubstore.ReleasePlanPromoting,
				TrainKind:               hubstore.ReleaseTrainKindSolo,
				RequiresPromoteApproval: true,
				PromoteApprovalID:       cardSHA1ID,
				RCHeadSHA:               shaA,
			})
			if tc.extraPatchPlan {
				putPlan(t, rig.st, hubstore.ReleasePlan{
					PlanID:                  "plan-patch",
					State:                   hubstore.ReleasePlanActive,
					TrainKind:               hubstore.ReleaseTrainKindPatch,
					RequiresPromoteApproval: false,
				})
			}
			if _, err := rig.st.PutApproval(ctx, hubstore.Approval{
				ApprovalID:  cardSHA1ID,
				HubRepoID:   repoID,
				Kind:        releaseplan.PromoteKind,
				TargetRef:   "plan-solo",
				Summary:     "promote shaA",
				DetailsJSON: string(cardDetails),
				CreatedAt:   rpStart,
			}); err != nil {
				t.Fatal(err)
			}
			if err := rig.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
				ApprovalID: cardSHA1ID, Status: hubstore.ApprovalApproved, DecidedBy: "admin", Now: rpStart,
			}); err != nil {
				t.Fatal(err)
			}
			putQual(t, rig.st, hubstore.ReleaseQualification{
				QualID: "q-shaB", PlanID: tc.qualPlanID, HeadSHA: shaB, Cycle: 1, Status: hubstore.ReleaseQualPassed,
				Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
				StartedAt: rpStart.Add(time.Minute), UpdatedAt: rpStart.Add(time.Minute),
			})

			v, err := rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{HeadSHA: shaB}, releasetrain.ClassReleasePatch, rpStart.Add(2*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			wantReason := "awaiting release-promote approval for " + shaB[:7]
			if v.Satisfied || v.Reason != wantReason {
				t.Fatalf("CheckReleasePR(shaB, release-patch) = %+v, want Satisfied=false Reason=%q", v, wantReason)
			}
		})
	}

	for _, state := range []string{hubstore.ReleasePlanCancelled, hubstore.ReleasePlanFrozen} {
		const comp = "c1"
		t.Run("named "+state+" plan holds despite newer active patch plan", func(t *testing.T) {
			rig := newPipeline(t, pipelinePolicy())
			putPlan(t, rig.st, hubstore.ReleasePlan{
				PlanID:    "plan-x",
				Component: comp,
				State:     state,
				TrainKind: hubstore.ReleaseTrainKindPatch,
				UpdatedAt: rpStart,
			})
			putPlan(t, rig.st, hubstore.ReleasePlan{
				PlanID:    "plan-y",
				Component: comp,
				State:     hubstore.ReleasePlanActive,
				TrainKind: hubstore.ReleaseTrainKindPatch,
				UpdatedAt: rpStart.Add(time.Minute),
			})
			putQual(t, rig.st, hubstore.ReleaseQualification{
				QualID: "q-plan-x", PlanID: "plan-x", Component: comp, HeadSHA: shaB, Cycle: 1,
				Status:       hubstore.ReleaseQualPassed,
				Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
				StartedAt: rpStart.Add(time.Minute), UpdatedAt: rpStart.Add(time.Minute),
			})

			v, err := rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{Component: comp, HeadSHA: shaB}, releasetrain.ClassReleasePatch, rpStart.Add(2*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			wantReason := "release plan plan-x is " + state
			if v.Satisfied || v.Reason != wantReason {
				t.Fatalf("CheckReleasePR(%q, shaB) = %+v, want Satisfied=false Reason=%q", comp, v, wantReason)
			}
		})
	}

	t.Run("unrelated newer active solo plan does not block approved promoting solo head", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID:                  "plan-solo",
			State:                   hubstore.ReleasePlanPromoting,
			TrainKind:               hubstore.ReleaseTrainKindSolo,
			RequiresPromoteApproval: true,
			PromoteApprovalID:       cardSHA1ID,
			RCHeadSHA:               shaA,
			UpdatedAt:               rpStart,
		})
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID:                  "plan-solo-new",
			State:                   hubstore.ReleasePlanActive,
			TrainKind:               hubstore.ReleaseTrainKindSolo,
			RequiresPromoteApproval: true,
			UpdatedAt:               rpStart.Add(time.Minute),
		})
		if _, err := rig.st.PutApproval(ctx, hubstore.Approval{
			ApprovalID:  cardSHA1ID,
			HubRepoID:   repoID,
			Kind:        releaseplan.PromoteKind,
			TargetRef:   "plan-solo",
			Summary:     "promote shaA",
			DetailsJSON: string(cardDetails),
			CreatedAt:   rpStart,
		}); err != nil {
			t.Fatal(err)
		}
		if err := rig.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
			ApprovalID: cardSHA1ID, Status: hubstore.ApprovalApproved, DecidedBy: "admin", Now: rpStart,
		}); err != nil {
			t.Fatal(err)
		}
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-shaA", PlanID: "plan-solo", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualPassed,
			Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
			StartedAt: rpStart.Add(time.Minute), UpdatedAt: rpStart.Add(time.Minute),
		})

		v, err := rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{HeadSHA: shaA}, releasetrain.ClassReleasePatch, rpStart.Add(2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if !v.Satisfied {
			t.Fatalf("CheckReleasePR(shaA) = %+v, want Satisfied=true", v)
		}
	})
}

func TestNonApprovalPromotingPlanAdvancesToSoakingOnUpdatedQualifiedHead(t *testing.T) {
	ctx := context.Background()

	t.Run("non-approval plan follows released latest qualified head", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID:                  "plan-patch",
			State:                   hubstore.ReleasePlanPromoting,
			TrainKind:               hubstore.ReleaseTrainKindPatch,
			RequiresPromoteApproval: false,
			RCHeadSHA:               shaA,
			TargetVersion:           "0.22.1",
		})
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-shaB", PlanID: "plan-patch", HeadSHA: shaB, Cycle: 2, Status: hubstore.ReleaseQualPassed,
			Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
			StartedAt: rpStart.Add(time.Minute), UpdatedAt: rpStart.Add(time.Minute),
		})
		if err := rig.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 200, State: hubstore.ReleasePRReleased,
			HeadSHA: shaB, MergeSHA: shaB, Version: "0.22.1", BumpKind: hubstore.ReleasePRBumpPatch,
		}); err != nil {
			t.Fatal(err)
		}

		pipelineTick(t, rig.m)
		p := getPlan(t, rig.st, "plan-patch")
		if p.State != hubstore.ReleasePlanSoaking || p.RCHeadSHA != shaB {
			t.Fatalf("plan after tick = (state=%s, rcHeadSha=%s), want (soaking, %s)", p.State, p.RCHeadSHA, shaB)
		}
	})

	t.Run("promote-approval plan stays promoting on unapproved released head", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID:                  "plan-solo",
			State:                   hubstore.ReleasePlanPromoting,
			TrainKind:               hubstore.ReleaseTrainKindSolo,
			RequiresPromoteApproval: true,
			PromoteApprovalID:       releaseplan.PromoteApprovalID(repoID, "plan-solo", shaA),
			RCHeadSHA:               shaA,
			TargetVersion:           "0.22.1",
		})
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-shaB", PlanID: "plan-solo", HeadSHA: shaB, Cycle: 2, Status: hubstore.ReleaseQualPassed,
			Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
			StartedAt: rpStart.Add(time.Minute), UpdatedAt: rpStart.Add(time.Minute),
		})
		if err := rig.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 200, State: hubstore.ReleasePRReleased,
			HeadSHA: shaB, MergeSHA: shaB, Version: "0.22.1", BumpKind: hubstore.ReleasePRBumpMajor,
		}); err != nil {
			t.Fatal(err)
		}

		pipelineTick(t, rig.m)
		p := getPlan(t, rig.st, "plan-solo")
		if p.State != hubstore.ReleasePlanPromoting || p.RCHeadSHA != shaA {
			t.Fatalf("solo plan after tick = (state=%s, rcHeadSha=%s), want (promoting, %s)", p.State, p.RCHeadSHA, shaA)
		}
	})
}

func TestReleasePipelineCheckReleasePRStaleObservationDoesNotSupersedeNewerQualification(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: repoID}

	t.Run("stale tick after newer head qualification leaves newer row intact", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		observedAt := rpStart
		// Newer qualification recorded after observedAt (PR moved shaA -> shaB).
		qNew := putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-shaB", PlanID: "plan-1", HeadSHA: shaB, Cycle: 1, Status: hubstore.ReleaseQualFailed,
			Layer1Status: hubstore.ReleaseCheckFailed, Layer2Status: hubstore.ReleaseCheckSkipped,
			StartedAt: observedAt.Add(time.Second), UpdatedAt: observedAt.Add(time.Second),
		})
		// In-flight tick that observed shaA at observedAt reaches CheckReleasePR.
		v, err := rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{HeadSHA: shaA}, releasetrain.ClassReleaseMinor, observedAt)
		if err != nil {
			t.Fatal(err)
		}
		if v.Satisfied {
			t.Fatalf("stale CheckReleasePR(shaA) satisfied = true, want false")
		}
		got, err := rig.st.GetReleaseQualification(ctx, qNew.QualID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != hubstore.ReleaseQualFailed {
			t.Fatalf("newer qualification status = %q, want %q (must not be superseded by stale tick)", got.Status, hubstore.ReleaseQualFailed)
		}
	})

	t.Run("already-superseded head never supersedes newer qualification even with zero observedAt", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-shaA", PlanID: "plan-1", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualSuperseded,
			Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
			StartedAt: rpStart, UpdatedAt: rpStart.Add(time.Second),
		})
		qNew := putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-shaB", PlanID: "plan-1", HeadSHA: shaB, Cycle: 1, Status: hubstore.ReleaseQualFailed,
			Layer1Status: hubstore.ReleaseCheckFailed, Layer2Status: hubstore.ReleaseCheckSkipped,
			StartedAt: rpStart.Add(time.Second), UpdatedAt: rpStart.Add(time.Second),
		})
		v, err := rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{HeadSHA: shaA}, releasetrain.ClassReleaseMinor, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if v.Satisfied {
			t.Fatalf("superseded CheckReleasePR(shaA) satisfied = true, want false")
		}
		got, err := rig.st.GetReleaseQualification(ctx, qNew.QualID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != hubstore.ReleaseQualFailed {
			t.Fatalf("newer qualification status = %q, want %q", got.Status, hubstore.ReleaseQualFailed)
		}
	})

	t.Run("fresh observation supersedes older non-waived qualification and preserves waived", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		qOld := putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-old", PlanID: "plan-1", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualPassed,
			Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
			StartedAt: rpStart, UpdatedAt: rpStart,
		})
		qWaived := putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-waived", PlanID: "plan-1", HeadSHA: "cccccccccccccccccccccccccccccccccccccccc", Cycle: 1,
			Status: hubstore.ReleaseQualWaived, WaivedBy: "alice", WaiverRole: "admin", WaiverReason: "ok",
			StartedAt: rpStart, UpdatedAt: rpStart,
		})
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-shaB", PlanID: "plan-1", HeadSHA: shaB, Cycle: 1, Status: hubstore.ReleaseQualRunning,
			Layer1Status: hubstore.ReleaseCheckRunning, Layer2Status: hubstore.ReleaseCheckPending,
			StartedAt: rpStart.Add(30 * time.Second), UpdatedAt: rpStart.Add(30 * time.Second),
		})
		v, err := rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{HeadSHA: shaB}, releasetrain.ClassReleaseMinor, rpStart.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if v.Satisfied {
			t.Fatalf("running CheckReleasePR(shaB) satisfied = true, want false")
		}
		if got, err := rig.st.GetReleaseQualification(ctx, qOld.QualID); err != nil || got.Status != hubstore.ReleaseQualSuperseded {
			t.Fatalf("old qualification = (%+v, %v), want superseded", got, err)
		}
		if got, err := rig.st.GetReleaseQualification(ctx, qWaived.QualID); err != nil || got.Status != hubstore.ReleaseQualWaived {
			t.Fatalf("waived qualification = (%+v, %v), want waived unchanged", got, err)
		}
	})
}

func TestReleasePipelineLateHealthySoakCannotReleaseRolledBackPromotion(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanFrozen})
	for _, p := range []hubstore.ReleasePromotion{
		{PromoID: "promo-1", Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoRolledBack},
		{PromoID: "promo-2", Ring: hubstore.ReleaseRing2Fleet, Status: hubstore.ReleasePromoPending},
	} {
		p.HubRepoID, p.PlanID, p.ReleaseTag, p.CommitSHA, p.StartedAt = repoID, "plan-1", "v0.19.0", shaB, rpStart
		if _, err := rig.st.UpsertReleasePromotion(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := rig.m.HandleSoakHealthy(ctx, repoID, "promo-1"); err == nil {
		t.Fatal("HandleSoakHealthy on a rolled-back promotion succeeded, want an error")
	}
	for id, want := range map[string]string{"promo-1": hubstore.ReleasePromoRolledBack, "promo-2": hubstore.ReleasePromoPending} {
		got, err := rig.st.GetReleasePromotion(ctx, id)
		if err != nil || got.Status != want {
			t.Fatalf("%s = %q, %v; want %s unchanged", id, got.Status, err, want)
		}
	}
}

func TestReleasePipelineRefusedStagingDoesNotBurnACycle(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	if err := rig.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, DeployHold: true, UpdatedAt: rpStart}); err != nil {
		t.Fatal(err)
	}
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanQualifying, RequiresStaging: true})
	q := putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualRunning, Layer1Status: hubstore.ReleaseCheckPassed,
	})

	if kinds := wakeKinds(pipelineTick(t, rig.m)); !slices.Equal(kinds, []string{hubsupervisor.WakeReleaseStagingBlocked}) {
		t.Fatalf("wakes = %v, want one %s", kinds, hubsupervisor.WakeReleaseStagingBlocked)
	}
	if got, err := rig.st.GetReleaseQualification(ctx, q.QualID); err != nil || got.Status != hubstore.ReleaseQualRunning {
		t.Fatalf("qualification = %q, %v; want it still running", got.Status, err)
	}
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanQualifying || p.RCCyclesUsed != 0 {
		t.Fatalf("plan = %s used=%d, want qualifying with no cycle used", p.State, p.RCCyclesUsed)
	}
	if n := len(openBeads(t, rig.tracker)); n != 0 || rig.runner.count() != 0 {
		t.Fatalf("beads %d, deploy runs %d; want none", n, rig.runner.count())
	}
}

func setReleaseOwner(t *testing.T, st hubstore.Store, name string) {
	t.Helper()
	if _, err := st.SetReleaseOwner(context.Background(), hubstore.ReleaseOwnerUpdate{
		HubRepoID: repoID, OwnerRole: hubserver.RoleAdmin, OwnerName: name, Now: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
}

func assertAuditActorsNonEmpty(t *testing.T, st hubstore.Store, wantMin int) {
	t.Helper()
	entries, err := st.ListAudit(context.Background(), hubstore.AuditFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < wantMin {
		t.Fatalf("audit entries = %d, want >= %d", len(entries), wantMin)
	}
	for _, e := range entries {
		if strings.TrimSpace(e.ActorName) == "" {
			t.Fatalf("audit entry %+v has empty ActorName", e)
		}
		if e.ActorRole == "system" && e.ActorName != hubsupervisor.DefaultActor && e.ActorName != hubserver.ActorHubServer {
			t.Fatalf("system audit entry %q has ActorName %q, want %q or %q", e.Action, e.ActorName, hubsupervisor.DefaultActor, hubserver.ActorHubServer)
		}
	}
}

// @spec-drift-reviewed: lotan-cxpa7.20
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineDraftPatchStaysDraftWithWaitingReasonWhileOwned(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	var changes int
	rig.m.OnChange = func(string) { changes++ }
	setReleaseOwner(t, rig.st, "aaron")

	// Draft patch plan (auto-admissible) stays draft with waiting reason while owned.
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-patch", TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanDraft})
	// Draft batchable plan still opens its approval card and applies human decisions.
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-batch", TrainKind: hubstore.ReleaseTrainKindBatchable, RequiresPlanApproval: true, State: hubstore.ReleasePlanDraft})

	pipelineTick(t, rig.m)
	pPatch := getPlan(t, rig.st, "plan-patch")
	wantWait := hubsupervisor.WaitingReleaseOwnerPrefix + "aaron"
	if pPatch.State != hubstore.ReleasePlanDraft || pPatch.WaitingReason != wantWait || pPatch.FreezeReason != "" {
		t.Fatalf("draft patch while owned = (%s, waiting=%q, freeze=%q), want (draft, %q, \"\")", pPatch.State, pPatch.WaitingReason, pPatch.FreezeReason, wantWait)
	}
	pBatch := getPlan(t, rig.st, "plan-batch")
	if pBatch.State != hubstore.ReleasePlanAwaitingPlanApproval || pBatch.PlanApprovalID == "" {
		t.Fatalf("batch plan while owned = (%s, card=%q), want awaiting_plan_approval with card", pBatch.State, pBatch.PlanApprovalID)
	}

	// Second tick while still owned is idempotent (no redundant writes/SSE).
	beforeChanges := changes
	pipelineTick(t, rig.m)
	if changes != beforeChanges {
		t.Fatalf("OnChange fired %d extra times on idempotent owned tick, want 0", changes-beforeChanges)
	}

	// Human approval decision still applies while owned.
	if err := rig.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: pBatch.PlanApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: "aaron", Now: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	card, err := rig.st.GetApproval(ctx, pBatch.PlanApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rig.m.ApprovalDecided(ctx, card); err != nil {
		t.Fatalf("ApprovalDecided: %v", err)
	}
	if got := getPlan(t, rig.st, "plan-batch"); got.State != hubstore.ReleasePlanActive {
		t.Fatalf("human-approved batch plan while owned = %s, want active", got.State)
	}

	// Return ownership: next tick auto-admits the patch plan and clears the waiting reason.
	if err := rig.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	pipelineTick(t, rig.m)
	pPatch = getPlan(t, rig.st, "plan-patch")
	if pPatch.State != hubstore.ReleasePlanActive || pPatch.WaitingReason != "" || pPatch.FreezeReason != "" {
		t.Fatalf("draft patch after return = (%s, waiting=%q, freeze=%q), want (active, \"\", \"\")", pPatch.State, pPatch.WaitingReason, pPatch.FreezeReason)
	}
	assertAuditActorsNonEmpty(t, rig.st, 2)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineRing0bStagingSkippedWhileOwnedAndRunsOnReturn(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	setReleaseOwner(t, rig.st, "aaron")

	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanActive, RequiresStaging: true})
	q := putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-1", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualPassed,
		Layer1Status: hubstore.ReleaseCheckPassed, StagingStatus: hubstore.ReleaseCheckPending,
	})

	// While owned: no Ring 0b staging deploy runs and plan shows waiting reason.
	pipelineTick(t, rig.m)
	if rig.runner.count() != 0 {
		t.Fatalf("deploy runs while owned = %d, want 0", rig.runner.count())
	}
	wantWait := hubsupervisor.WaitingReleaseOwnerPrefix + "aaron"
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanQualifying || p.RCHeadSHA != shaA || p.WaitingReason != wantWait || p.FreezeReason != "" {
		t.Fatalf("plan while owned = (%s, head=%s, waiting=%q, freeze=%q), want (qualifying, %s, %q, \"\")", p.State, p.RCHeadSHA, p.WaitingReason, p.FreezeReason, shaA, wantWait)
	}
	if promos, err := rig.st.ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{PlanID: "plan-1", Ring: hubstore.ReleaseRing0Staging}); err != nil || len(promos) != 0 {
		t.Fatalf("staging promos while owned = %+v, %v; want none", promos, err)
	}

	// Return ownership: next tick deploys to Ring 0b, marks staging passed, clears waiting reason, and promotes.
	if err := rig.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	pipelineTick(t, rig.m)
	if rig.runner.count() != 1 || rig.runner.runs[0][0] != "/usr/bin/stage" {
		t.Fatalf("deploy runs after return = %v, want /usr/bin/stage once", rig.runner.runs)
	}
	if got, err := rig.st.GetReleaseQualification(ctx, q.QualID); err != nil || got.StagingStatus != hubstore.ReleaseCheckPassed {
		t.Fatalf("qualification after return = %q, %v; want staging passed", got.StagingStatus, err)
	}
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanPromoting || p.WaitingReason != "" || p.FreezeReason != "" {
		t.Fatalf("plan after return = (%s, waiting=%q, freeze=%q), want (promoting, \"\", \"\")", p.State, p.WaitingReason, p.FreezeReason)
	}
	assertAuditActorsNonEmpty(t, rig.st, 2)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineQualifiedAutoAdvanceSkippedWhileOwnedAndResumesOnSameHead(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	setReleaseOwner(t, rig.st, "aaron")

	// plan-same keeps its qualified head across return; plan-stale gets superseded before return.
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-same", Component: "c1", State: hubstore.ReleasePlanActive})
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-stale", Component: "c2", State: hubstore.ReleasePlanActive})
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-same", Component: "c1", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualPassed,
		Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
	})
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-stale", Component: "c2", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualPassed,
		Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckPassed,
	})

	// While owned: neither auto-advances to promoting; both record waiting reason.
	pipelineTick(t, rig.m)
	wantWait := hubsupervisor.WaitingReleaseOwnerPrefix + "aaron"
	for _, id := range []string{"plan-same", "plan-stale"} {
		p := getPlan(t, rig.st, id)
		if p.State != hubstore.ReleasePlanQualifying || p.RCHeadSHA != shaA || p.WaitingReason != wantWait || p.FreezeReason != "" {
			t.Fatalf("%s while owned = (%s, head=%s, waiting=%q, freeze=%q), want (qualifying, %s, %q, \"\")", id, p.State, p.RCHeadSHA, p.WaitingReason, p.FreezeReason, shaA, wantWait)
		}
	}

	// Head moves on c2 so plan-stale's shaA qualification is superseded before return.
	if _, err := rig.st.SupersedeOldQualifications(ctx, repoID, "c2", shaB, rpStart.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Return ownership: plan-same advances to promoting with same-head evidence (no re-qualification);
	// plan-stale does NOT advance because its head is stale, and its waiting reason clears.
	if err := rig.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	pipelineTick(t, rig.m)
	if p := getPlan(t, rig.st, "plan-same"); p.State != hubstore.ReleasePlanPromoting || p.WaitingReason != "" || p.FreezeReason != "" {
		t.Fatalf("plan-same after return = (%s, waiting=%q, freeze=%q), want (promoting, \"\", \"\")", p.State, p.WaitingReason, p.FreezeReason)
	}
	if p := getPlan(t, rig.st, "plan-stale"); p.State != hubstore.ReleasePlanQualifying || p.WaitingReason != "" || p.FreezeReason != "" {
		t.Fatalf("plan-stale after return = (%s, waiting=%q, freeze=%q), want (qualifying, \"\", \"\")", p.State, p.WaitingReason, p.FreezeReason)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineHealthySoakRing2PromotionSkippedWhileOwnedAndPromotesOnReturn(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	setReleaseOwner(t, rig.st, "aaron")

	// Plan in soaking with healthy lgw5 deploy soak.
	if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
		SoakID: "soak-ok", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaB, PreviousSHA: shaA,
		Status: "healthy", StartedAt: rpStart, SoakEndsAt: rpStart.Add(15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-soak", State: hubstore.ReleasePlanSoaking})
	for _, pr := range []hubstore.ReleasePromotion{
		{PromoID: "promo-r1", Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-ok"},
		{PromoID: "promo-r2", Ring: hubstore.ReleaseRing2Fleet, Status: hubstore.ReleasePromoPending},
	} {
		pr.HubRepoID, pr.PlanID, pr.ReleaseTag, pr.CommitSHA, pr.StartedAt = repoID, "plan-soak", "v0.19.0", shaB, rpStart
		if _, err := rig.st.UpsertReleasePromotion(ctx, pr); err != nil {
			t.Fatal(err)
		}
	}

	// Plan in promoting with released PR: promoting() bookkeeping still runs while owned.
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-promo", State: hubstore.ReleasePlanPromoting, RCHeadSHA: shaA, TargetVersion: "0.20.0"})
	if err := rig.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: 9, HeadSHA: shaA, MergeSHA: shaB, Version: "0.20.0",
		State: hubstore.ReleasePRReleased, UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}

	// Failed RC on another plan still files its repro-first fix bead (fileRCBead is not owner-gated).
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-rcfail", State: hubstore.ReleasePlanActive})
	putQual(t, rig.st, hubstore.ReleaseQualification{
		PlanID: "plan-rcfail", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualFailed, Layer1Status: hubstore.ReleaseCheckFailed,
	})

	// While owned: Ring 2 promotion is skipped with waiting reason; promoting() and fileRCBead() still run.
	pipelineTick(t, rig.m)
	wantWait := hubsupervisor.WaitingReleaseOwnerPrefix + "aaron"
	if p := getPlan(t, rig.st, "plan-soak"); p.State != hubstore.ReleasePlanSoaking || p.WaitingReason != wantWait || p.FreezeReason != "" {
		t.Fatalf("soaking plan while owned = (%s, waiting=%q, freeze=%q), want (soaking, %q, \"\")", p.State, p.WaitingReason, p.FreezeReason, wantWait)
	}
	if r2, err := rig.st.GetReleasePromotion(ctx, "promo-r2"); err != nil || r2.Status != hubstore.ReleasePromoPending {
		t.Fatalf("ring 2 while owned = %q, %v; want pending", r2.Status, err)
	}
	if p := getPlan(t, rig.st, "plan-promo"); p.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("promoting() bookkeeping while owned = %s, want soaking", p.State)
	}
	if len(openBeads(t, rig.tracker)) != 1 {
		t.Fatalf("RC failure beads while owned = %d, want 1 (fileRCBead not gated)", len(openBeads(t, rig.tracker)))
	}

	// Return ownership: next tick opens Ring 2, releases plan-soak, and clears the waiting reason.
	if err := rig.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	pipelineTick(t, rig.m)
	if p := getPlan(t, rig.st, "plan-soak"); p.State != hubstore.ReleasePlanReleased || p.WaitingReason != "" || p.FreezeReason != "" {
		t.Fatalf("soaking plan after return = (%s, waiting=%q, freeze=%q), want (released, \"\", \"\")", p.State, p.WaitingReason, p.FreezeReason)
	}
	if r2, err := rig.st.GetReleasePromotion(ctx, "promo-r2"); err != nil || r2.Status != hubstore.ReleasePromoDeploying {
		t.Fatalf("ring 2 after return = %q, %v; want deploying", r2.Status, err)
	}
	assertAuditActorsNonEmpty(t, rig.st, 2)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineHandleSoakHealthyRespectsReleaseOwner(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	setReleaseOwner(t, rig.st, "aaron")

	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-soak", State: hubstore.ReleasePlanSoaking})
	for _, pr := range []hubstore.ReleasePromotion{
		{PromoID: "promo-r1", Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-ok"},
		{PromoID: "promo-r2", Ring: hubstore.ReleaseRing2Fleet, Status: hubstore.ReleasePromoPending},
	} {
		pr.HubRepoID, pr.PlanID, pr.ReleaseTag, pr.CommitSHA, pr.StartedAt = repoID, "plan-soak", "v0.19.0", shaB, rpStart
		if _, err := rig.st.UpsertReleasePromotion(ctx, pr); err != nil {
			t.Fatal(err)
		}
	}

	// While owned: HandleSoakHealthy skips Ring 2 promotion and records the waiting reason.
	if _, err := rig.m.HandleSoakHealthy(ctx, repoID, "promo-r1"); err != nil {
		t.Fatalf("HandleSoakHealthy while owned: %v", err)
	}
	wantWait := hubsupervisor.WaitingReleaseOwnerPrefix + "aaron"
	if p := getPlan(t, rig.st, "plan-soak"); p.State != hubstore.ReleasePlanSoaking || p.WaitingReason != wantWait {
		t.Fatalf("soaking plan while owned = (%s, waiting=%q), want (soaking, %q)", p.State, p.WaitingReason, wantWait)
	}
	if r1, err := rig.st.GetReleasePromotion(ctx, "promo-r1"); err != nil || r1.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("ring 1 while owned = %q, %v; want soaking", r1.Status, err)
	}
	if r2, err := rig.st.GetReleasePromotion(ctx, "promo-r2"); err != nil || r2.Status != hubstore.ReleasePromoPending {
		t.Fatalf("ring 2 while owned = %q, %v; want pending", r2.Status, err)
	}

	// Corrupt owner record fails closed without opening Ring 2.
	if err := rig.st.PutFlowState(ctx, hubstore.FlowState{
		FlowName: hubstore.ReleaseOwnerFlowName, StateKey: repoID, SchemaVersion: 1,
		StateJSON: "{corrupt", UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.m.HandleSoakHealthy(ctx, repoID, "promo-r1"); err == nil || !strings.Contains(err.Error(), "reading release owner") {
		t.Fatalf("HandleSoakHealthy on corrupt owner = %v, want reading release owner error", err)
	}
	if r2, err := rig.st.GetReleasePromotion(ctx, "promo-r2"); err != nil || r2.Status != hubstore.ReleasePromoPending {
		t.Fatalf("ring 2 on corrupt owner = %q, %v; want pending (fail closed)", r2.Status, err)
	}

	// Returning ownership lets HandleSoakHealthy open Ring 2, release the plan, and clear the waiting reason.
	if err := rig.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.m.HandleSoakHealthy(ctx, repoID, "promo-r1"); err != nil {
		t.Fatalf("HandleSoakHealthy after return: %v", err)
	}
	if p := getPlan(t, rig.st, "plan-soak"); p.State != hubstore.ReleasePlanReleased || p.WaitingReason != "" {
		t.Fatalf("soaking plan after return = (%s, waiting=%q), want (released, \"\")", p.State, p.WaitingReason)
	}
	if r1, err := rig.st.GetReleasePromotion(ctx, "promo-r1"); err != nil || r1.Status != hubstore.ReleasePromoHealthy {
		t.Fatalf("ring 1 after return = %q, %v; want healthy", r1.Status, err)
	}
	if r2, err := rig.st.GetReleasePromotion(ctx, "promo-r2"); err != nil || r2.Status != hubstore.ReleasePromoDeploying {
		t.Fatalf("ring 2 after return = %q, %v; want deploying", r2.Status, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineFailedSoakStillRollsBackAndFreezesWhileOwned(t *testing.T) {
	t.Run("HandleSoakFailure while owned", func(t *testing.T) {
		ctx := context.Background()
		rig := newPipeline(t, pipelinePolicy())
		setReleaseOwner(t, rig.st, "aaron")
		if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
			SoakID: "soak-1", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaB, PreviousSHA: shaA,
			Status: "soaking", StartedAt: rpStart, SoakEndsAt: rpStart.Add(15 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID: "plan-1", State: hubstore.ReleasePlanSoaking,
			WaitingReason: hubsupervisor.WaitingReleaseOwnerPrefix + "aaron",
		})
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID: "plan-2", State: hubstore.ReleasePlanDraft,
			WaitingReason: hubsupervisor.WaitingReleaseOwnerPrefix + "aaron",
		})
		if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: "promo-1", HubRepoID: repoID, PlanID: "plan-1", ReleaseTag: "v0.19.0", CommitSHA: shaB,
			Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-1", OriginEpic: epicID,
			StartedAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}

		out, wakes, err := rig.m.HandleSoakFailure(ctx, repoID, "promo-1", "5xx spike")
		if err != nil {
			t.Fatalf("HandleSoakFailure while owned: %v", err)
		}
		if out.Status != hubstore.ReleasePromoRolledBack || out.FrozenPlans != 2 || out.FixBeadID == "" || !out.Drained {
			t.Fatalf("outcome = %+v, want rolled_back, 2 frozen plans, drained fix bead", out)
		}
		if rig.runner.count() != 1 || rig.runner.runs[0][0] != "/usr/bin/rollback" {
			t.Fatalf("rollback runs = %v, want /usr/bin/rollback once", rig.runner.runs)
		}
		if rt, err := rig.st.GetReleaseTrain(ctx, repoID); err != nil || !rt.ReleaseHold || rt.Mode != hubstore.ModePatchOnly {
			t.Fatalf("release train = %+v, %v; want release_hold + patch-only", rt, err)
		}
		for _, id := range []string{"plan-1", "plan-2"} {
			if p := getPlan(t, rig.st, id); p.State != hubstore.ReleasePlanFrozen || p.WaitingReason != "" {
				t.Fatalf("%s = (%s, waiting=%q), want (frozen, \"\")", id, p.State, p.WaitingReason)
			}
		}
		if !slices.Contains(wakeKinds(wakes), hubsupervisor.WakeReleaseSoakFreeze) {
			t.Fatalf("wakes = %v, want %s", wakeKinds(wakes), hubsupervisor.WakeReleaseSoakFreeze)
		}
		assertAuditActorsNonEmpty(t, rig.st, 1)
	})

	t.Run("Tick soaking rolled_back while owned", func(t *testing.T) {
		ctx := context.Background()
		rig := newPipeline(t, pipelinePolicy())
		setReleaseOwner(t, rig.st, "aaron")
		if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
			SoakID: "soak-rb", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaB, PreviousSHA: shaA,
			Status: "rolled_back", RollbackReason: "error budget breached",
			StartedAt: rpStart, SoakEndsAt: rpStart.Add(15 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID: "plan-1", State: hubstore.ReleasePlanSoaking,
			WaitingReason: hubsupervisor.WaitingReleaseOwnerPrefix + "aaron",
		})
		if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: "promo-rb", HubRepoID: repoID, PlanID: "plan-1", ReleaseTag: "v0.19.1", CommitSHA: shaB,
			Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-rb", OriginEpic: epicID,
			StartedAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}

		wakes := pipelineTick(t, rig.m)
		if !slices.Contains(wakeKinds(wakes), hubsupervisor.WakeReleaseSoakFreeze) {
			t.Fatalf("wakes = %v, want %s", wakeKinds(wakes), hubsupervisor.WakeReleaseSoakFreeze)
		}
		if rt, err := rig.st.GetReleaseTrain(ctx, repoID); err != nil || !rt.ReleaseHold || rt.Mode != hubstore.ModePatchOnly {
			t.Fatalf("release train = %+v, %v; want release_hold + patch-only", rt, err)
		}
		if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanFrozen || p.WaitingReason != "" {
			t.Fatalf("plan-1 = (%s, waiting=%q), want (frozen, \"\")", p.State, p.WaitingReason)
		}
		if len(openBeads(t, rig.tracker)) != 1 {
			t.Fatalf("soak fix beads = %d, want 1", len(openBeads(t, rig.tracker)))
		}
		assertAuditActorsNonEmpty(t, rig.st, 1)
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineFailsClosedOnCorruptReleaseOwnerRecord(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	if err := rig.st.PutFlowState(ctx, hubstore.FlowState{
		FlowName: hubstore.ReleaseOwnerFlowName, StateKey: repoID, SchemaVersion: 1,
		StateJSON: "{corrupt", UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-draft", TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanDraft})

	_, err := rig.m.Tick(ctx)
	if err == nil || !strings.Contains(err.Error(), "reading release owner") {
		t.Fatalf("Tick error = %v, want reading release owner error", err)
	}
	if p := getPlan(t, rig.st, "plan-draft"); p.State != hubstore.ReleasePlanDraft {
		t.Fatalf("plan-draft = %s on corrupt owner record, want draft (fail closed)", p.State)
	}
}

// TestReleasePipelineManagerTransitionDoesNotOverwriteConcurrentFreeze verifies
// that ReleasePipelineManager.transition uses conditional CAS
// (UpdateReleasePlanIfState) and treats ErrReleasePlanConflict as "another
// writer moved it", never overwriting a freeze that landed between its read
// and write.
func TestReleasePipelineManagerTransitionDoesNotOverwriteConcurrentFreeze(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	putPlan(t, rig.st, hubstore.ReleasePlan{
		PlanID:    "plan-race-freeze",
		TrainKind: hubstore.ReleaseTrainKindPatch,
		State:     hubstore.ReleasePlanDraft,
	})
	wrapped := &freezeBetweenReadAndWriteStore{
		Store:    rig.st,
		planID:   "plan-race-freeze",
		freezeAt: rpStart.Add(time.Second),
	}
	rig.m.Store = wrapped

	if _, err := rig.m.Tick(ctx); err != nil {
		t.Fatalf("Tick with concurrent freeze returned error: %v", err)
	}
	got := getPlan(t, rig.st, "plan-race-freeze")
	if got.State != hubstore.ReleasePlanFrozen || got.FreezeReason != "emergency freeze" {
		t.Fatalf("plan after manager/freeze race = (%s, %q), want (frozen, emergency freeze)", got.State, got.FreezeReason)
	}
}

// TestReleasePipelineManagerStagingDoesNotOverwriteConcurrentWaiver verifies
// that an admin waiver recorded while RunStaging is in flight survives the
// runner's post-staging UpsertReleaseQualification and stops the manager from
// transitioning the qualification as failed.
func TestReleasePipelineManagerStagingDoesNotOverwriteConcurrentWaiver(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	putPlan(t, rig.st, hubstore.ReleasePlan{
		PlanID:          "plan-stage-waive",
		TrainKind:       hubstore.ReleaseTrainKindPatch,
		State:           hubstore.ReleasePlanQualifying,
		RCHeadSHA:       shaA,
		RequiresStaging: true,
	})
	q := putQual(t, rig.st, hubstore.ReleaseQualification{
		QualID:        "qual-stage-waive",
		PlanID:        "plan-stage-waive",
		HeadSHA:       shaA,
		Cycle:         1,
		Status:        hubstore.ReleaseQualRunning,
		Layer1Status:  hubstore.ReleaseCheckPassed,
		StagingStatus: hubstore.ReleaseCheckPending,
	})
	rig.runner.hook = func(argv []string) (process.CommandResult, error) {
		waivedAt := rpStart.Add(time.Second)
		waived := q
		waived.Status = hubstore.ReleaseQualWaived
		waived.WaivedBy = "aaron"
		waived.WaiverRole = releaseplan.WaiverRoleAdmin
		waived.WaiverReason = "staging flake verified"
		waived.CompletedAt = &waivedAt
		waived.UpdatedAt = waivedAt
		if _, err := rig.st.UpsertReleaseQualificationAdmin(ctx, waived); err != nil {
			t.Errorf("UpsertReleaseQualificationAdmin inside RunStaging: %v", err)
		}
		return process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: "staging failed"}, nil
	}

	if _, err := rig.m.Tick(ctx); err != nil {
		t.Fatalf("Tick with concurrent waiver during staging: %v", err)
	}
	got, err := rig.st.GetReleaseQualification(ctx, q.QualID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != hubstore.ReleaseQualWaived || got.WaivedBy != "aaron" ||
		got.WaiverRole != releaseplan.WaiverRoleAdmin || got.WaiverReason != "staging flake verified" {
		t.Fatalf("qualification after concurrent waiver + failed staging = %+v, want intact admin waiver", got)
	}
	if pl := getPlan(t, rig.st, "plan-stage-waive"); pl.State != hubstore.ReleasePlanQualifying {
		t.Fatalf("plan state = %s, want qualifying (manager must stop transitioning after concurrent waiver)", pl.State)
	}
	if gotBeads := openBeads(t, rig.tracker); len(gotBeads) != 0 {
		t.Fatalf("defect beads filed = %v, want 0", gotBeads)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineLateFailedSoakDoesNotRollBackFinishedOrSupersededRelease(t *testing.T) {
	postSoakFailed := func(t *testing.T, baseURL, token, promoID, reason string) (int, map[string]any) {
		t.Helper()
		u := baseURL + "/api/v1/repos/" + url.PathEscape(repoID) + "/release-promotions/" + promoID + "/soak-result"
		body, _ := json.Marshal(map[string]string{"result": "failed", "reason": reason})
		req, err := http.NewRequest(http.MethodPost, u, strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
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

	newHTTPFixture := func(t *testing.T) (*pipelineRig, *fakeSink, string, string, string) {
		t.Helper()
		rig := newPipeline(t, pipelinePolicy())
		sink := &fakeSink{}
		h := newHost(t, hubsupervisor.Options{ReleasePipeline: rig.m, Sink: sink})
		adminTok := "test-admin-token"
		srv := hubserver.New(hubserver.Options{
			AuthToken: adminTok,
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
		supTok, _, err := hubserver.MintToken(context.Background(), rig.st, "sup-soak", hubserver.RoleSupervisor, []string{"*"}, rpStart)
		if err != nil {
			t.Fatal(err)
		}
		return rig, sink, ts.URL, supTok, adminTok
	}

	// 1. Failed on a healthy old promotion while a newer one is live runs NO
	// rollback command, for supervisor and admin, with and without a release owner.
	for _, actorKind := range []string{"supervisor", "admin"} {
		for _, owned := range []bool{false, true} {
			name := actorKind
			if owned {
				name += "+owned"
			} else {
				name += "+unowned"
			}
			t.Run("healthy old promo while newer live/"+name, func(t *testing.T) {
				ctx := context.Background()
				rig, sink, baseURL, supTok, adminTok := newHTTPFixture(t)
				if owned {
					setReleaseOwner(t, rig.st, "aaron")
				}
				// Seed an old healthy soak + promotion, and a newer live soaking promotion.
				if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
					SoakID: "soak-old", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaA, PreviousSHA: "0000000000000000000000000000000000000000",
					Status: "healthy", StartedAt: rpStart.Add(-2 * time.Hour), SoakEndsAt: rpStart.Add(-time.Hour),
				}); err != nil {
					t.Fatal(err)
				}
				if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
					SoakID: "soak-new", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaB, PreviousSHA: shaA,
					Status: "soaking", StartedAt: rpStart, SoakEndsAt: rpStart.Add(15 * time.Minute),
				}); err != nil {
					t.Fatal(err)
				}
				putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-queued", State: hubstore.ReleasePlanActive})
				if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
					PromoID: "promo-old", HubRepoID: repoID, PlanID: "plan-old", ReleaseTag: "v0.19.0", CommitSHA: shaA,
					Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoHealthy, SoakID: "soak-old", OriginEpic: epicID,
					StartedAt: rpStart.Add(-2 * time.Hour), UpdatedAt: rpStart.Add(-time.Hour),
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
					PromoID: "promo-new", HubRepoID: repoID, PlanID: "plan-new", ReleaseTag: "v0.20.0", CommitSHA: shaB,
					Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-new", OriginEpic: epicID,
					StartedAt: rpStart, UpdatedAt: rpStart,
				}); err != nil {
					t.Fatal(err)
				}

				tok := supTok
				if actorKind == "admin" {
					tok = adminTok
				}
				code, resp := postSoakFailed(t, baseURL, tok, "promo-old", "late alert")
				if code != http.StatusOK {
					t.Fatalf("POST soak-result failed on old promo = %d %v, want 200", code, resp)
				}
				if rig.runner.count() != 0 {
					t.Fatalf("rollback runs = %v, want 0 (late failed must not roll back old healthy release)", rig.runner.runs)
				}
				if p, err := rig.st.GetReleasePromotion(ctx, "promo-old"); err != nil || p.Status != hubstore.ReleasePromoFrozen || p.FailureReason != "late alert" {
					t.Fatalf("promo-old = (%+v, %v), want frozen with failureReason", p, err)
				}
				if rt, err := rig.st.GetReleaseTrain(ctx, repoID); err != nil || !rt.ReleaseHold || rt.Mode != hubstore.ModePatchOnly {
					t.Fatalf("release train = (%+v, %v), want release_hold + patch-only", rt, err)
				}
				if pl := getPlan(t, rig.st, "plan-queued"); pl.State != hubstore.ReleasePlanFrozen {
					t.Fatalf("plan-queued = %s, want frozen", pl.State)
				}
				var sawWake bool
				for _, w := range sink.got() {
					if w.GetKind() == hubsupervisor.WakeReleaseSoakFreeze && strings.Contains(w.GetDetailsJson(), "no automatic rollback") {
						sawWake = true
					}
				}
				if !sawWake {
					t.Fatalf("expected %s wake stating no automatic rollback ran, got %v", hubsupervisor.WakeReleaseSoakFreeze, sink.got())
				}
				// Repeated failed report is idempotent: no second rollback, no second fix bead.
				code2, _ := postSoakFailed(t, baseURL, tok, "promo-old", "late alert repeat")
				if code2 != http.StatusOK || rig.runner.count() != 0 || len(openBeads(t, rig.tracker)) != 1 {
					t.Fatalf("repeat failed: code=%d runs=%d beads=%d; want 200, 0 runs, 1 bead", code2, rig.runner.count(), len(openBeads(t, rig.tracker)))
				}
			})
		}
	}

	// 2. Older promotion still soaking with a newer current Ring 1 promotion
	// present must NOT roll back (isCurrentRing1 is false); status becomes frozen.
	t.Run("superseded soaking promo with newer Ring 1 live does not roll back", func(t *testing.T) {
		ctx := context.Background()
		rig, sink, baseURL, supTok, _ := newHTTPFixture(t)
		if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
			SoakID: "soak-older-soaking", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaA, PreviousSHA: "0000000000000000000000000000000000000000",
			Status: "soaking", StartedAt: rpStart.Add(-30 * time.Minute), SoakEndsAt: rpStart.Add(-15 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
			SoakID: "soak-newer-current", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaB, PreviousSHA: shaA,
			Status: "soaking", StartedAt: rpStart, SoakEndsAt: rpStart.Add(15 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: "promo-older-soaking", HubRepoID: repoID, PlanID: "plan-older", ReleaseTag: "v0.19.0", CommitSHA: shaA,
			Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-older-soaking", OriginEpic: epicID,
			StartedAt: rpStart.Add(-30 * time.Minute), UpdatedAt: rpStart.Add(-30 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: "promo-newer-current", HubRepoID: repoID, PlanID: "plan-newer", ReleaseTag: "v0.20.0", CommitSHA: shaB,
			Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "soak-newer-current", OriginEpic: epicID,
			StartedAt: rpStart, UpdatedAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}

		code, resp := postSoakFailed(t, baseURL, supTok, "promo-older-soaking", "late alert on superseded soak")
		if code != http.StatusOK {
			t.Fatalf("POST soak-result failed on superseded soaking promo = %d %v, want 200", code, resp)
		}
		if rig.runner.count() != 0 {
			t.Fatalf("rollback runs = %v, want 0 (superseded soaking promo must not roll back)", rig.runner.runs)
		}
		if p, err := rig.st.GetReleasePromotion(ctx, "promo-older-soaking"); err != nil || p.Status != hubstore.ReleasePromoFrozen || p.FailureReason != "late alert on superseded soak" {
			t.Fatalf("promo-older-soaking = (%+v, %v), want frozen with failureReason", p, err)
		}
		var sawWake bool
		for _, w := range sink.got() {
			if w.GetKind() == hubsupervisor.WakeReleaseSoakFreeze && strings.Contains(w.GetDetailsJson(), "no automatic rollback") {
				sawWake = true
			}
		}
		if !sawWake {
			t.Fatalf("expected %s wake stating no automatic rollback ran, got %v", hubsupervisor.WakeReleaseSoakFreeze, sink.got())
		}
	})

	// 3. Empty soak id does NOT fall back to prodSoakID(): no rollback, status & wake say human needed.
	t.Run("empty soak id does not guess or roll back", func(t *testing.T) {
		ctx := context.Background()
		rig, sink, baseURL, supTok, _ := newHTTPFixture(t)
		// Even with an active prod deploy soak in the store, an empty promo.SoakID must NOT use it.
		if err := rig.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
			SoakID: "soak-other-active", HubRepoID: repoID, Adapter: "prod", DeploySHA: shaB, PreviousSHA: shaA,
			Status: "soaking", StartedAt: rpStart, SoakEndsAt: rpStart.Add(15 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-nosoak", State: hubstore.ReleasePlanSoaking})
		if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: "promo-nosoak", HubRepoID: repoID, PlanID: "plan-nosoak", ReleaseTag: "v0.20.1", CommitSHA: shaB,
			Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, SoakID: "", OriginEpic: epicID,
			StartedAt: rpStart, UpdatedAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}

		code, resp := postSoakFailed(t, baseURL, supTok, "promo-nosoak", "alert without soak id")
		if code != http.StatusOK {
			t.Fatalf("POST soak-result failed (empty soak id) = %d %v, want 200", code, resp)
		}
		if rig.runner.count() != 0 {
			t.Fatalf("rollback runs = %v, want 0 (empty soak id must not fall back to active soak)", rig.runner.runs)
		}
		if p, err := rig.st.GetReleasePromotion(ctx, "promo-nosoak"); err != nil || p.Status != hubstore.ReleasePromoRollbackFailed {
			t.Fatalf("promo-nosoak = (%+v, %v), want rollback_failed", p, err)
		}
		var sawHumanWake bool
		for _, w := range sink.got() {
			if w.GetKind() == hubsupervisor.WakeReleaseSoakFreeze && strings.Contains(w.GetDetailsJson(), "needs a human") && strings.Contains(w.GetDetailsJson(), "no linked deploy soak id") {
				sawHumanWake = true
			}
		}
		if !sawHumanWake {
			t.Fatalf("expected wake stating no linked deploy soak id and needs a human, got %v", sink.got())
		}
	})
}

// A Ring 1 promotion's currency depends only on other promotions that rolled
// out: the manager's healthy step refuses a promotion superseded by a newer
// rolled-out Ring 1 promotion of another plan (nothing moves, no Ring 2 opens
// for the older tag), and a failed soak of the live promotion still rolls it
// back when another plan with a newer, never-promoted Ring 1 row is frozen by
// the same failure.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestReleasePipelineRing1CurrencyAcrossPlans(t *testing.T) {
	ctx := context.Background()
	t.Run("healthy soak of a promotion superseded by another plan is skipped", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-old", State: hubstore.ReleasePlanSoaking})
		putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-new", State: hubstore.ReleasePlanSoaking})
		for _, p := range []hubstore.ReleasePromotion{
			{PromoID: "promo-old", PlanID: "plan-old", Ring: hubstore.ReleaseRing1ProdSoak, CommitSHA: shaA, StartedAt: rpStart.Add(-10 * time.Minute)},
			{PromoID: "promo-old-r2", PlanID: "plan-old", Ring: hubstore.ReleaseRing2Fleet, CommitSHA: shaA, StartedAt: rpStart.Add(-10 * time.Minute)},
			{PromoID: "promo-new", PlanID: "plan-new", Ring: hubstore.ReleaseRing1ProdSoak, CommitSHA: shaB, StartedAt: rpStart},
		} {
			p.HubRepoID, p.ReleaseTag, p.UpdatedAt = repoID, "v0.19.0", p.StartedAt
			p.Status = hubstore.ReleasePromoSoaking
			if p.Ring == hubstore.ReleaseRing2Fleet {
				p.Status = hubstore.ReleasePromoPending
			}
			if _, err := rig.st.UpsertReleasePromotion(ctx, p); err != nil {
				t.Fatal(err)
			}
		}

		_, _ = rig.m.HandleSoakHealthy(ctx, repoID, "promo-old")
		for id, want := range map[string]string{"promo-old": hubstore.ReleasePromoSoaking, "promo-old-r2": hubstore.ReleasePromoPending} {
			if got, err := rig.st.GetReleasePromotion(ctx, id); err != nil || got.Status != want {
				t.Fatalf("%s = %q, %v; want %s unchanged", id, got.Status, err, want)
			}
		}
		if pl := getPlan(t, rig.st, "plan-old"); pl.State != hubstore.ReleasePlanSoaking {
			t.Fatalf("plan-old = %s, want soaking", pl.State)
		}
	})

	t.Run("failed soak rolls back despite a newer unpromoted plan frozen by it", func(t *testing.T) {
		rig := newTableRig(t)
		const repo = "currency"
		rig.seedCase(t, repo, hubstore.ReleasePlanSoaking, hubstore.ReleasePromoSoaking, false)
		if _, err := rig.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: "plan-other", HubRepoID: repo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanAwaitingPromotionApproval,
			ItemsJSON: `["` + epicID + `"]`, CreatedAt: rpStart.Add(-time.Hour), UpdatedAt: rpStart.Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: "promo-other", HubRepoID: repo, PlanID: "plan-other", ReleaseTag: "v1.1.0", CommitSHA: shaB,
			Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoPending, StartedAt: rpStart, UpdatedAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}

		code, body := rig.post(t, rig.supTok, "/api/v1/repos/"+url.PathEscape(repo)+"/release-promotions/"+tblPromo+"-"+repo+"/soak-result",
			`{"result":"failed","reason":"error budget"}`)
		if code != http.StatusOK {
			t.Fatalf("soak-result failed = %d %v, want 200", code, body)
		}
		if got := rig.promoStatus(t, repo); got != hubstore.ReleasePromoRolledBack && got != hubstore.ReleasePromoRollbackFailed {
			t.Fatalf("promotion = %s, want rolled_back or rollback_failed", got)
		}
		if rig.rollbacks() != 1 {
			t.Fatalf("rollback commands = %d, want 1", rig.rollbacks())
		}
		if pl := getPlan(t, rig.st, "plan-other"); pl.State != hubstore.ReleasePlanFrozen {
			t.Fatalf("plan-other = %s, want frozen", pl.State)
		}
	})
}

func TestReleasePipelinePersonOnlyWakesCarryOwnerDecisionFacts(t *testing.T) {
	ctx := context.Background()
	assertOwnerDecision := func(t *testing.T, wakes []supervisorflows.WakeException, wantKind string) {
		t.Helper()
		if len(wakes) != 1 || wakes[0].Kind != wantKind {
			t.Fatalf("wakes = %v, want one %s", wakeKinds(wakes), wantKind)
		}
		w := wakes[0]
		if got, _ := w.Facts[supervisorflows.FactSuggestedAction].(string); got != supervisorflows.OwnerDecisionAction {
			t.Errorf("%s suggested_action = %q, want %q", wantKind, got, supervisorflows.OwnerDecisionAction)
		}
		if rec, _ := w.Facts[supervisorflows.FactRecommendation].(string); strings.TrimSpace(rec) == "" {
			t.Errorf("%s recommendation is empty, want operator guidance", wantKind)
		}
	}

	t.Run("release-plan-blocked", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		if err := rig.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, ReleaseHold: true, UpdatedAt: rpStart}); err != nil {
			t.Fatal(err)
		}
		appID := releaseplan.PlanApprovalID(repoID, "plan-blocked")
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID: "plan-blocked", State: hubstore.ReleasePlanAwaitingPlanApproval,
			TrainKind: hubstore.ReleaseTrainKindBatchable, PlanApprovalID: appID,
		})
		if _, err := rig.st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: appID, HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, TargetRef: "plan-blocked",
			Summary: "Approve batchable release plan plan-blocked", CreatedAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}
		if err := rig.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
			ApprovalID: appID, Status: hubstore.ApprovalApproved, DecidedBy: "aaron", Now: rpStart,
		}); err != nil {
			t.Fatal(err)
		}
		assertOwnerDecision(t, pipelineTick(t, rig.m), hubsupervisor.WakeReleasePlanBlocked)
	})

	t.Run("release-staging-blocked without adapter", func(t *testing.T) {
		pol := pipelinePolicy()
		pol.StagingAdapter = ""
		rig := newPipeline(t, pol)
		putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-nostage", State: hubstore.ReleasePlanQualifying, RequiresStaging: true})
		putQual(t, rig.st, hubstore.ReleaseQualification{
			PlanID: "plan-nostage", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualRunning, Layer1Status: hubstore.ReleaseCheckPassed,
		})
		assertOwnerDecision(t, pipelineTick(t, rig.m), hubsupervisor.WakeReleaseStagingBlocked)
	})

	t.Run("release-staging-blocked refused deploy", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		if err := rig.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, DeployHold: true, UpdatedAt: rpStart}); err != nil {
			t.Fatal(err)
		}
		putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-heldstage", State: hubstore.ReleasePlanQualifying, RequiresStaging: true})
		putQual(t, rig.st, hubstore.ReleaseQualification{
			PlanID: "plan-heldstage", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualRunning, Layer1Status: hubstore.ReleaseCheckPassed,
		})
		assertOwnerDecision(t, pipelineTick(t, rig.m), hubsupervisor.WakeReleaseStagingBlocked)
	})

	t.Run("rc-qualification-exhausted", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID: "plan-exh", State: hubstore.ReleasePlanQualifying, RCCyclesUsed: 1, MaxRCCycles: 2,
		})
		putQual(t, rig.st, hubstore.ReleaseQualification{
			PlanID: "plan-exh", HeadSHA: shaA, Cycle: 2, Status: hubstore.ReleaseQualFailed, Layer2Status: hubstore.ReleaseCheckFailed,
		})
		assertOwnerDecision(t, pipelineTick(t, rig.m), hubsupervisor.WakeRCQualificationExhausted)
	})

	t.Run("rc-qualification-failed is not owner-decision", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		rig.m.Beads = nil
		putPlan(t, rig.st, hubstore.ReleasePlan{
			PlanID: "plan-retry", State: hubstore.ReleasePlanQualifying, RCCyclesUsed: 0, MaxRCCycles: 2,
		})
		putQual(t, rig.st, hubstore.ReleaseQualification{
			PlanID: "plan-retry", HeadSHA: shaA, Cycle: 1, Status: hubstore.ReleaseQualFailed, Layer2Status: hubstore.ReleaseCheckFailed,
		})
		wakes := pipelineTick(t, rig.m)
		if len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeRCQualificationFailed {
			t.Fatalf("wakes = %v, want one %s", wakeKinds(wakes), hubsupervisor.WakeRCQualificationFailed)
		}
		if got, _ := wakes[0].Facts[supervisorflows.FactSuggestedAction].(string); got != "" {
			t.Errorf("rc-qualification-failed suggested_action = %q, want empty", got)
		}
	})
}

func TestSyncMainQualification(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: repoID, RepoName: repoID, DefaultBranch: "main"}
	plan := hubstore.ReleasePlan{PlanID: "plan-1", HubRepoID: repoID, Archetype: hubstore.ReleaseArchetypeVersionedArtifact, State: hubstore.ReleasePlanQualifying}

	passingJobs := forge.RunJobsResult{Jobs: []forge.ActionsJob{
		{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "success", RunMS: 42000},
		{Name: "rc_attest", Status: "completed", Conclusion: "success", RunMS: 3000},
	}}
	validReport := func(headSHA, rollback string) []byte {
		return []byte(`{"schema":"lotan.release.sandbox/v1","rc_version":"0.27.3-rc.1","head_sha":"` + headSHA + `","verdict":"passed","database_rollback":"` + rollback + `","elapsed_s":40,"stages":[{"name":"golden_tier_a","status":"passed","duration_ms":5000}]}`)
	}

	t.Run("success with passing jobs and sandbox report qualifies with proven rollback", func(t *testing.T) {
		for _, ev := range []string{"push", "workflow_dispatch"} {
			t.Run(ev, func(t *testing.T) {
				rig := newPipeline(t, pipelinePolicy())
				f := newFakeRCForge()
				f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
					DatabaseID: 101, HeadSHA: shaA, HeadBranch: "main", Event: ev,
					Status: "completed", Conclusion: "success", RunAttempt: 1,
					CreatedAt: rpStart, UpdatedAt: rpStart.Add(time.Minute),
				})
				f.setRunJobs(101, passingJobs)
				f.setArtifact(repoID, 101, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaA, "proven"))

				changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
				if err != nil || !changed {
					t.Fatalf("SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
				}
				q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
				if err != nil {
					t.Fatal(err)
				}
				if q.Status != hubstore.ReleaseQualPassed || q.PlanID != plan.PlanID || q.RCTag != "v0.27.3-rc.1" || q.GoldenTierAStatus != hubstore.ReleaseCheckPassed {
					t.Fatalf("qualification = %+v", q)
				}
				rd, err := releaseplan.ParseReadiness([]byte(q.AttestationJSON))
				if err != nil {
					t.Fatalf("ParseReadiness: %v", err)
				}
				if rd.DatabaseRollback != "proven" || rd.WorkflowRunID != 101 || rd.RCTag != "v0.27.3-rc.1" || rd.GoldenTierA != "passed" || rd.PlanID != plan.PlanID {
					t.Fatalf("readiness = %+v", rd)
				}
			})
		}
	})

	t.Run("missing or corrupt sandbox report keeps passed with unproven rollback", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 102, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 1,
		})
		f.setRunJobs(102, passingJobs)
		// No artifact registered -> ErrArtifactNotFound.

		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}
		q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
		if err != nil {
			t.Fatal(err)
		}
		if q.Status != hubstore.ReleaseQualPassed {
			t.Fatalf("status = %q, want passed", q.Status)
		}
		rd, err := releaseplan.ParseReadiness([]byte(q.AttestationJSON))
		if err != nil {
			t.Fatalf("ParseReadiness: %v", err)
		}
		if rd.DatabaseRollback != "unproven" || rd.WorkflowRunID != 102 {
			t.Fatalf("readiness = %+v, want unproven rollback and run 102", rd)
		}

		// Corrupt/unparsable report also counts as unproven without returning an error.
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 103, HeadSHA: shaB, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 1,
		})
		f.setRunJobs(103, passingJobs)
		f.setArtifact(repoID, 103, "rc-sandbox-report", "lotan-rc-sandbox-report.json", []byte("{not-json"))
		changed, err = rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaB)
		if err != nil || !changed {
			t.Fatalf("corrupt report SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}
		qB, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaB, "")
		if err != nil || qB.Status != hubstore.ReleaseQualPassed {
			t.Fatalf("corrupt report qual = (%+v, %v), want passed", qB, err)
		}
		if rdB, err := releaseplan.ParseReadiness([]byte(qB.AttestationJSON)); err != nil || rdB.DatabaseRollback != "unproven" || rdB.WorkflowRunID != 103 {
			t.Fatalf("corrupt report readiness = (%+v, %v), want unproven rollback and run 103", rdB, err)
		}
	})

	t.Run("skipped rc_tag jobs or mismatched branch/event never qualify", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow,
			// Mismatched branch and event: ignored before job fetch even though jobs and report would pass.
			github.WorkflowRun{DatabaseID: 201, HeadSHA: shaA, HeadBranch: "feat/x", Event: "push", Status: "completed", Conclusion: "success", RunAttempt: 1},
			github.WorkflowRun{DatabaseID: 202, HeadSHA: shaA, HeadBranch: "main", Event: "pull_request", Status: "completed", Conclusion: "success", RunAttempt: 1},
			// Skipped conclusion: ignored.
			github.WorkflowRun{DatabaseID: 203, HeadSHA: shaA, HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "skipped"},
			// Success run whose rc_sandbox_layer1 and rc_attest were skipped (rc_tag skipped): ignored.
			github.WorkflowRun{DatabaseID: 204, HeadSHA: shaA, HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success", RunAttempt: 1},
		)
		f.setRunJobs(201, passingJobs)
		f.setArtifact(repoID, 201, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaA, "proven"))
		f.setRunJobs(202, passingJobs)
		f.setArtifact(repoID, 202, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaA, "proven"))
		f.setRunJobs(204, forge.RunJobsResult{Jobs: []forge.ActionsJob{
			{Name: "rc_tag", Status: "completed", Conclusion: "success"},
			{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "skipped"},
			{Name: "rc_attest", Status: "completed", Conclusion: "skipped"},
		}})

		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || changed {
			t.Fatalf("SyncMainQualification = (%v, %v), want (false, nil)", changed, err)
		}
		if _, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, ""); !errors.Is(err, hubstore.ErrNotFound) {
			t.Fatalf("expected no qualification recorded, got err = %v", err)
		}
	})

	t.Run("failed run records failed qualification", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 301, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "failure",
		})
		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}
		q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
		if err != nil {
			t.Fatal(err)
		}
		if q.Status != hubstore.ReleaseQualFailed || q.PlanID != plan.PlanID {
			t.Fatalf("qualification = %+v, want failed for %s", q, plan.PlanID)
		}
		if rd, err := releaseplan.ParseReadiness([]byte(q.AttestationJSON)); err != nil || rd.Verdict != releaseplan.StatusFailed || rd.WorkflowRunID != 301 {
			t.Fatalf("readiness = (%+v, %v), want failed run 301", rd, err)
		}
	})

	t.Run("readable report with mismatched head_sha records failed qualification", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 302, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 1,
		})
		f.setRunJobs(302, passingJobs)
		f.setArtifact(repoID, 302, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaB, "proven"))

		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}
		q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
		if err != nil {
			t.Fatal(err)
		}
		if q.Status != hubstore.ReleaseQualFailed || q.PlanID != plan.PlanID {
			t.Fatalf("qualification = %+v, want failed for %s", q, plan.PlanID)
		}
		if rd, err := releaseplan.ParseReadiness([]byte(q.AttestationJSON)); err != nil || rd.Verdict != releaseplan.StatusFailed || rd.WorkflowRunID != 302 {
			t.Fatalf("readiness = (%+v, %v), want failed run 302", rd, err)
		}
	})

	t.Run("adopts existing non-waived row under its own QualID, is idempotent, and never overwrites waived rows", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		// Pre-existing row under a different QualID and different/empty PlanID.
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "manual-qual-0273", PlanID: "", HeadSHA: shaA, Cycle: 1,
			Status: hubstore.ReleaseQualRunning, Layer1Status: hubstore.ReleaseCheckRunning,
			StartedAt: rpStart, UpdatedAt: rpStart,
		})
		f := newFakeRCForge()
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 401, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 1,
		})
		f.setRunJobs(401, passingJobs)
		f.setArtifact(repoID, 401, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaA, "proven"))

		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("first SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}
		q, err := rig.st.GetReleaseQualification(ctx, "manual-qual-0273")
		if err != nil {
			t.Fatal(err)
		}
		if q.Status != hubstore.ReleaseQualPassed || q.PlanID != plan.PlanID {
			t.Fatalf("adopted qualification = %+v, want passed with plan %s", q, plan.PlanID)
		}

		// Re-polling with the same run is idempotent.
		changed, err = rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || changed {
			t.Fatalf("second SyncMainQualification = (%v, %v), want (false, nil)", changed, err)
		}

		// Admin-waived row is never overwritten.
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "waived-shaB", PlanID: plan.PlanID, HeadSHA: shaB, Cycle: 1,
			Status: hubstore.ReleaseQualWaived, WaivedBy: "alice", WaiverRole: "admin", WaiverReason: "approved",
			StartedAt: rpStart, UpdatedAt: rpStart,
		})
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 402, HeadSHA: shaB, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "failure",
		})
		changed, err = rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaB)
		if err != nil || changed {
			t.Fatalf("waived SyncMainQualification = (%v, %v), want (false, nil)", changed, err)
		}
		if got, err := rig.st.GetReleaseQualification(ctx, "waived-shaB"); err != nil || got.Status != hubstore.ReleaseQualWaived {
			t.Fatalf("waived row = (%+v, %v), want waived preserved", got, err)
		}
	})

	t.Run("non-controlled repo does not ingest", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		rig.m.Control = &fakeControlHooks{controlled: map[string]bool{}}
		f := newFakeRCForge()
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 501, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 1,
		})
		f.setRunJobs(501, passingJobs)

		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || changed {
			t.Fatalf("non-controlled SyncMainQualification = (%v, %v), want (false, nil)", changed, err)
		}
		if _, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, ""); !errors.Is(err, hubstore.ErrNotFound) {
			t.Fatalf("expected no qualification for non-controlled repo, got err = %v", err)
		}
	})

	t.Run("re-run of same workflow run id updates failed to pending then passed", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()

		// Attempt 1 fails.
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 601, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "failure", RunAttempt: 1,
			CreatedAt: rpStart, UpdatedAt: rpStart.Add(time.Minute),
		})
		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("attempt 1 failure SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}
		q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
		if err != nil || q.Status != hubstore.ReleaseQualFailed {
			t.Fatalf("after attempt 1 failure = (%+v, %v), want failed", q, err)
		}

		// Re-polling attempt 1 failure is idempotent.
		changed, err = rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || changed {
			t.Fatalf("repeat attempt 1 failure SyncMainQualification = (%v, %v), want (false, nil)", changed, err)
		}

		// Attempt 2 starts (in_progress): must transition to running (pending), not keep old failure.
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 601, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "in_progress", Conclusion: "", RunAttempt: 2,
			CreatedAt: rpStart, UpdatedAt: rpStart.Add(2 * time.Minute),
		})
		changed, err = rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("attempt 2 in_progress SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}
		q, err = rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
		if err != nil || q.Status != hubstore.ReleaseQualRunning {
			t.Fatalf("after attempt 2 in_progress = (%+v, %v), want running", q, err)
		}

		// Attempt 2 succeeds at the same run ID -> passed.
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 601, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 2,
			CreatedAt: rpStart, UpdatedAt: rpStart.Add(3 * time.Minute),
		})
		f.setRunJobs(601, passingJobs)
		f.setArtifact(repoID, 601, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaA, "proven"))
		changed, err = rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("attempt 2 success SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}
		q, err = rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
		if err != nil || q.Status != hubstore.ReleaseQualPassed {
			t.Fatalf("after attempt 2 success = (%+v, %v), want passed", q, err)
		}
		rd, err := releaseplan.ParseReadiness([]byte(q.AttestationJSON))
		if err != nil || rd.WorkflowRunID != 601 || rd.RunAttempt != 2 || rd.DatabaseRollback != "proven" {
			t.Fatalf("readiness after attempt 2 = (%+v, %v), want run 601 attempt 2 proven", rd, err)
		}
	})

	t.Run("direct jump from attempt 1 failure to attempt 2 success at same run id gives passed", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()

		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 602, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "failure", RunAttempt: 1,
		})
		if changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA); err != nil || !changed {
			t.Fatalf("attempt 1 failure = (%v, %v), want (true, nil)", changed, err)
		}

		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 602, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 2,
		})
		f.setRunJobs(602, passingJobs)
		f.setArtifact(repoID, 602, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaA, "proven"))
		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("attempt 2 success = (%v, %v), want (true, nil)", changed, err)
		}
		q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
		if err != nil || q.Status != hubstore.ReleaseQualPassed {
			t.Fatalf("after attempt 2 success = (%+v, %v), want passed", q, err)
		}
		rd, err := releaseplan.ParseReadiness([]byte(q.AttestationJSON))
		if err != nil || rd.WorkflowRunID != 602 || rd.RunAttempt != 2 {
			t.Fatalf("readiness = (%+v, %v), want run 602 attempt 2", rd, err)
		}

		// Legacy readiness JSON without run_attempt counts as attempt 1:
		// re-polling attempt 1 is idempotent, while attempt 2 is treated as new.
		legacyAtt := `{"schema":"lotan.release.readiness/v1","head_sha":"` + shaB + `","plan_id":"` + plan.PlanID + `","cycle":1,"layer1":"failed","layer2":"skipped","golden_tier_a":"failed","golden_tier_b":"skipped","workflow_run_id":603,"verdict":"failed"}`
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "legacy-603", PlanID: plan.PlanID, HeadSHA: shaB, Cycle: 1,
			Status: hubstore.ReleaseQualFailed, Layer1Status: hubstore.ReleaseCheckFailed,
			AttestationJSON: legacyAtt, StartedAt: rpStart, UpdatedAt: rpStart,
		})
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 603, HeadSHA: shaB, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "failure", RunAttempt: 1,
		})
		if changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaB); err != nil || changed {
			t.Fatalf("legacy attempt 1 re-poll = (%v, %v), want (false, nil)", changed, err)
		}
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 603, HeadSHA: shaB, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 2,
		})
		f.setRunJobs(603, passingJobs)
		f.setArtifact(repoID, 603, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaB, "proven"))
		if changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaB); err != nil || !changed {
			t.Fatalf("legacy attempt 2 success = (%v, %v), want (true, nil)", changed, err)
		}
		if got, err := rig.st.GetReleaseQualification(ctx, "legacy-603"); err != nil || got.Status != hubstore.ReleaseQualPassed {
			t.Fatalf("legacy row after attempt 2 = (%+v, %v), want passed", got, err)
		}
	})

	t.Run("recorded pass is preserved when a re-run is queued, running, or fails", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()

		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 604, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 1,
		})
		f.setRunJobs(604, passingJobs)
		f.setArtifact(repoID, 604, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaA, "proven"))
		if changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA); err != nil || !changed {
			t.Fatalf("attempt 1 success = (%v, %v), want (true, nil)", changed, err)
		}

		for _, rerun := range []github.WorkflowRun{
			{DatabaseID: 604, HeadSHA: shaA, HeadBranch: "main", Event: "push", Status: "queued", RunAttempt: 2},
			{DatabaseID: 604, HeadSHA: shaA, HeadBranch: "main", Event: "push", Status: "in_progress", RunAttempt: 2},
			{DatabaseID: 604, HeadSHA: shaA, HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure", RunAttempt: 2},
			{DatabaseID: 605, HeadSHA: shaA, HeadBranch: "main", Event: "workflow_dispatch", Status: "completed", Conclusion: "failure", RunAttempt: 1},
		} {
			f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, rerun)
			changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
			if err != nil || changed {
				t.Fatalf("re-run (%d %s/%s) = (%v, %v), want (false, nil)", rerun.DatabaseID, rerun.Status, rerun.Conclusion, changed, err)
			}
			q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
			if err != nil || q.Status != hubstore.ReleaseQualPassed {
				t.Fatalf("after re-run (%d %s/%s) status = (%+v, %v), want passed preserved", rerun.DatabaseID, rerun.Status, rerun.Conclusion, q, err)
			}
		}
	})

	t.Run("temporary artifact error returns error and retries instead of recording unproven", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			runID      int64
			conclusion string
			wantStatus string
		}{
			{name: "success", runID: 701, conclusion: "success", wantStatus: hubstore.ReleaseQualPassed},
			{name: "failure", runID: 702, conclusion: "failure", wantStatus: hubstore.ReleaseQualFailed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rig := newPipeline(t, pipelinePolicy())
				f := newFakeRCForge()
				f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
					DatabaseID: tc.runID, HeadSHA: shaA, HeadBranch: "main", Event: "push",
					Status: "completed", Conclusion: tc.conclusion, RunAttempt: 1,
				})
				f.setRunJobs(tc.runID, passingJobs)
				f.setArtifact(repoID, tc.runID, "rc-sandbox-report", "lotan-rc-sandbox-report.json", validReport(shaA, "proven"))
				f.artifactErr = errors.New("github 502 bad gateway")

				changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
				if err == nil || changed {
					t.Fatalf("with transient artifact error: SyncMainQualification = (%v, %v), want (false, err)", changed, err)
				}
				if _, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, ""); !errors.Is(err, hubstore.ErrNotFound) {
					t.Fatalf("expected no qualification recorded on transient artifact error, got err = %v", err)
				}

				// Next pass succeeds when the transient error clears.
				f.artifactErr = nil
				changed, err = rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
				if err != nil || !changed {
					t.Fatalf("retry SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
				}
				q, err := rig.st.LatestQualificationForSHA(ctx, repoID, shaA, "")
				if err != nil || q.Status != tc.wantStatus {
					t.Fatalf("qualification after retry = (%+v, %v), want %s", q, err, tc.wantStatus)
				}
				rd, err := releaseplan.ParseReadiness([]byte(q.AttestationJSON))
				if err != nil || rd.DatabaseRollback != "proven" {
					t.Fatalf("readiness after retry = (%+v, %v), want database_rollback=proven", rd, err)
				}
			})
		}
	})
}

func TestCheckReleasePRAndPromotingBaseCommit(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: repoID, RepoName: repoID, DefaultBranch: "main"}
	const (
		shaX   = "1111111111111111111111111111111111111111"
		shaY   = "2222222222222222222222222222222222222222"
		relSHA = "3333333333333333333333333333333333333333"
	)

	t.Run("CheckReleasePR accepts verified baseSHA and fails closed on extra files, stale base, or forge error", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()
		rig.m.Forge = f
		f.heads[repoID+"/main"] = shaY
		f.addPR(repoID, supervisorforge.PRSummary{Number: 30, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaY},
			".release-please-manifest.json", "CHANGELOG.md")
		putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-y", PlanID: "plan-1", HeadSHA: shaY, Cycle: 1, Status: hubstore.ReleaseQualPassed,
			Layer1Status: hubstore.ReleaseCheckPassed, Layer2Status: hubstore.ReleaseCheckSkipped,
			StartedAt: rpStart, UpdatedAt: rpStart,
		})

		check := hubsupervisor.ReleasePRCheck{Number: 30, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaY}
		v, err := rig.m.CheckReleasePR(ctx, repo, check, releasetrain.ClassReleasePatch, rpStart.Add(time.Minute))
		if err != nil || !v.Satisfied {
			t.Fatalf("CheckReleasePR(valid base) = (%+v, %v), want Satisfied=true", v, err)
		}

		// Extra file fails closed.
		f.addPR(repoID, supervisorforge.PRSummary{Number: 31, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaY},
			".release-please-manifest.json", "CHANGELOG.md", "go.mod")
		v, err = rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{Number: 31, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaY}, releasetrain.ClassReleasePatch, rpStart.Add(time.Minute))
		if err != nil || v.Satisfied {
			t.Fatalf("CheckReleasePR(extra file) = (%+v, %v), want Satisfied=false", v, err)
		}

		// Stale baseSHA (main moved ahead) fails closed.
		f.heads[repoID+"/main"] = shaX
		v, err = rig.m.CheckReleasePR(ctx, repo, check, releasetrain.ClassReleasePatch, rpStart.Add(time.Minute))
		if err != nil || v.Satisfied {
			t.Fatalf("CheckReleasePR(stale base) = (%+v, %v), want Satisfied=false", v, err)
		}
		f.heads[repoID+"/main"] = shaY

		// Forge read error fails closed with error.
		f.readFileErr = errors.New("github 502")
		v, err = rig.m.CheckReleasePR(ctx, repo, check, releasetrain.ClassReleasePatch, rpStart.Add(time.Minute))
		if err == nil || v.Satisfied {
			t.Fatalf("CheckReleasePR(forge error) = (%+v, %v), want error and Satisfied=false", v, err)
		}
	})

	t.Run("stale PR at base X does not supersede qualifying tip Y; moving PR to base Y supersedes X and satisfies", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()
		rig.m.Forge = f
		f.heads[repoID+"/main"] = shaY
		f.addPR(repoID, supervisorforge.PRSummary{Number: 30, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaX},
			".release-please-manifest.json", "CHANGELOG.md")
		qX := putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-x", PlanID: "plan-1", HeadSHA: shaX, Cycle: 1, Status: hubstore.ReleaseQualPassed,
			StartedAt: rpStart, UpdatedAt: rpStart,
		})
		qY := putQual(t, rig.st, hubstore.ReleaseQualification{
			QualID: "q-y", PlanID: "plan-1", HeadSHA: shaY, Cycle: 1, Status: hubstore.ReleaseQualPassed,
			StartedAt: rpStart.Add(time.Second), UpdatedAt: rpStart.Add(time.Second),
		})

		// PR is still based on stale X while main tip is Y: must hold and leave Y intact.
		v, err := rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{Number: 30, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaX}, releasetrain.ClassReleasePatch, rpStart.Add(time.Minute))
		if err != nil || v.Satisfied {
			t.Fatalf("stale PR CheckReleasePR = (%+v, %v), want held", v, err)
		}
		if got, err := rig.st.GetReleaseQualification(ctx, qY.QualID); err != nil || got.Status != hubstore.ReleaseQualPassed {
			t.Fatalf("tip Y qualification = (%+v, %v), want passed preserved", got, err)
		}

		// Once PR rebases onto Y, CheckReleasePR satisfies and supersedes X.
		f.setPR(repoID, 30, func(p *fakeRCPR) { p.pr.BaseSHA = shaY })
		v, err = rig.m.CheckReleasePR(ctx, repo, hubsupervisor.ReleasePRCheck{Number: 30, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaY}, releasetrain.ClassReleasePatch, rpStart.Add(2*time.Minute))
		if err != nil || !v.Satisfied {
			t.Fatalf("rebased PR CheckReleasePR = (%+v, %v), want Satisfied=true", v, err)
		}
		if got, err := rig.st.GetReleaseQualification(ctx, qX.QualID); err != nil || got.Status != hubstore.ReleaseQualSuperseded {
			t.Fatalf("old X qualification = (%+v, %v), want superseded", got, err)
		}
	})

	t.Run("plRun.promoting accepts verified baseSHA and preserves RCHeadSHA, failing closed on extra files", func(t *testing.T) {
		rig := newPipeline(t, pipelinePolicy())
		f := newFakeRCForge()
		rig.m.Forge = f
		if _, err := rig.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: "plan-promo", HubRepoID: repoID, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanPromoting,
			RCHeadSHA: shaY, TargetVersion: "0.27.3", CreatedAt: rpStart, UpdatedAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}
		if err := rig.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 30, HeadRef: "release-please--branches--main", BaseRef: "main",
			HeadSHA: relSHA, BaseSHA: shaY, State: hubstore.ReleasePRReleased,
			Version: "0.27.3", BumpKind: hubstore.ReleasePRBumpPatch,
		}); err != nil {
			t.Fatal(err)
		}

		// Disallowed file -> stays promoting.
		f.addPR(repoID, supervisorforge.PRSummary{Number: 30, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaY},
			".release-please-manifest.json", "CHANGELOG.md", "README.md")
		if _, err := rig.m.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if pl := getPlan(t, rig.st, "plan-promo"); pl.State != hubstore.ReleasePlanPromoting {
			t.Fatalf("plan state with extra file = %q, want promoting", pl.State)
		}

		// Manifest + changelog only -> advances to soaking and preserves RCHeadSHA == shaY.
		f.addPR(repoID, supervisorforge.PRSummary{Number: 30, HeadSHA: relSHA, BaseRef: "main", BaseSHA: shaY},
			".release-please-manifest.json", "CHANGELOG.md")
		if _, err := rig.m.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		pl := getPlan(t, rig.st, "plan-promo")
		if pl.State != hubstore.ReleasePlanSoaking {
			t.Fatalf("plan state = %q, want soaking", pl.State)
		}
		if pl.RCHeadSHA != shaY {
			t.Fatalf("plan RCHeadSHA = %q, want %q preserved", pl.RCHeadSHA, shaY)
		}
	})
}

func TestReconcileReleaseQualificationRoutesWakesAndRespectsFlowLock(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: repoID, RepoName: repoID, DefaultBranch: "main"}

	t.Run("synced failed qualification exhausting RC cycles routes WakeRCQualificationExhausted", func(t *testing.T) {
		pol := pipelinePolicy()
		pol.MaxRCCycles = 1
		rig := newPipeline(t, pol)
		plan := hubstore.ReleasePlan{
			PlanID: "plan-exhaust", HubRepoID: repoID, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			State: hubstore.ReleasePlanQualifying, MaxRCCycles: 1,
		}
		putPlan(t, rig.st, plan)

		f := newFakeRCForge()
		f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 801, HeadSHA: shaA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "failure", RunAttempt: 1,
			CreatedAt: rpStart, UpdatedAt: rpStart.Add(time.Minute),
		})
		changed, err := rig.m.SyncMainQualification(ctx, f, repo, plan, hubsupervisor.DefaultRCQualifyWorkflow, shaA)
		if err != nil || !changed {
			t.Fatalf("SyncMainQualification = (%v, %v), want (true, nil)", changed, err)
		}

		sink := &fakeSink{}
		h := newHost(t, hubsupervisor.Options{ReleasePipeline: rig.m, Sink: sink})
		if err := h.ReconcileReleaseQualification(ctx, repo, plan.PlanID); err != nil {
			t.Fatalf("ReconcileReleaseQualification = %v", err)
		}

		if p := getPlan(t, rig.st, plan.PlanID); p.State != hubstore.ReleasePlanNeedsHuman || p.RCCyclesUsed != 1 {
			t.Fatalf("plan after reconcile = %s used=%d, want needs_human, 1", p.State, p.RCCyclesUsed)
		}
		wakes := sink.got()
		if len(wakes) != 1 || wakes[0].GetKind() != hubsupervisor.WakeRCQualificationExhausted || wakes[0].GetFlow() != hubsupervisor.ReleasePipelineFlowName {
			t.Fatalf("routed wakes = %+v, want one %s wake on %s", wakes, hubsupervisor.WakeRCQualificationExhausted, hubsupervisor.ReleasePipelineFlowName)
		}
	})

	t.Run("skips without running while a pipeline pass holds the flow lock", func(t *testing.T) {
		pol := pipelinePolicy()
		rig := newPipeline(t, pol)
		plan := hubstore.ReleasePlan{
			PlanID: "plan-locked", HubRepoID: repoID, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			State: hubstore.ReleasePlanQualifying,
		}
		putPlan(t, rig.st, plan)

		entered := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		rig.m.Policy = func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			return pol
		}

		h := newHost(t, hubsupervisor.Options{ReleasePipeline: rig.m})
		tickDone := make(chan error, 1)
		go func() {
			tickDone <- h.SyncReleasePipeline(ctx)
		}()
		<-entered

		if err := h.ReconcileReleaseQualification(ctx, repo, plan.PlanID); err != nil {
			t.Fatalf("ReconcileReleaseQualification while locked = %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("Policy calls while pipeline lock held = %d, want 1 (reconcile must not run concurrently)", got)
		}

		close(release)
		if err := <-tickDone; err != nil {
			t.Fatalf("SyncReleasePipeline = %v", err)
		}

		if err := h.ReconcileReleaseQualification(ctx, repo, plan.PlanID); err != nil {
			t.Fatalf("ReconcileReleaseQualification after unlock = %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("Policy calls after unlock = %d, want 2", got)
		}
	})
}
