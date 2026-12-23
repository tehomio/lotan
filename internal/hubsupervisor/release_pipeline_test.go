package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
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
			v, err := rig.m.CheckReleasePR(ctx, hubstore.Repo{HubRepoID: repoID}, "", shaA, tc.class)
			if err != nil {
				t.Fatal(err)
			}
			if v.Satisfied != tc.wantSatisfied || v.Readiness == nil || !v.Readiness.Required {
				t.Fatalf("verdict = %+v, want satisfied=%v with a required readiness gate", v, tc.wantSatisfied)
			}
		})
	}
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
