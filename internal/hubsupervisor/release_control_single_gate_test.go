package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// singleGateRig wires ReleaseController, ReleasePipelineManager, and
// ReleasePRManager against one shared in-memory SQLite store and fakeRCForge.
type singleGateRig struct {
	*rcRig
	pl          *hubsupervisor.ReleasePipelineManager
	prMgr       *hubsupervisor.ReleasePRManager
	releaseMode string // ReleasePRMergeHuman or ReleasePRMergeAuto
}

func newSingleGateRig(t *testing.T, control string, approvalMode string) *singleGateRig {
	t.Helper()
	ctx := context.Background()
	st := newStore(t)
	g := newRCRigOn(t, st, control)
	g.pol.ApprovalMode = approvalMode
	g.pol.Fleet = false
	g.pol.RolloutRepo = ""
	g.pol.RolloutFile = ""
	g.pol.RolloutMarker = ""
	g.pol.RequireProbes = new(false)

	// Solo plan requiring both plan approval and promote approval.
	if err := st.UpdateReleasePlanIfState(ctx, hubstore.ReleasePlan{
		PlanID: rcPlan, HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact),
		TrainKind: hubstore.ReleaseTrainKindSolo, State: hubstore.ReleasePlanDraft,
		TargetVersion: "0.16.0", ItemsJSON: `["#10"]`,
		RequiresPlanApproval: true, RequiresPromoteApproval: true,
		CreatedAt: rpStart, UpdatedAt: rpStart,
	}, hubstore.ReleasePlanActive); err != nil {
		t.Fatal(err)
	}

	// Merging a planned PR into repoID advances main to its mergeSHA and sets
	// green main CI runs for that commit.
	origMerge := g.f.onMerge
	g.f.onMerge = func(repo string, n int) {
		if origMerge != nil {
			origMerge(repo, n)
		}
		if repo == repoID {
			sha := fmt.Sprintf("%040x", 0xabc000+n)
			g.f.mu.Lock()
			g.f.heads[repoID+"/main"] = sha
			g.f.shaRuns[sha] = []github.WorkflowRun{{DatabaseID: int64(900 + n), Status: "completed", Conclusion: "success", HeadSHA: sha}}
			g.f.mu.Unlock()
		}
	}

	pl := &hubsupervisor.ReleasePipelineManager{
		Store: st,
		Forge: g.f,
		Now:   g.clk.now,
		Policy: func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy {
			return hubsupervisor.ReleasePipelineRepoPolicy{
				Enabled:                        true,
				RequireAttestationForReleasePR: true,
				MaxRCCycles:                    2,
			}
		},
	}

	sg := &singleGateRig{rcRig: g, pl: pl, releaseMode: hubsupervisor.ReleasePRMergeHuman}
	// Rebuild controller wired to pl.
	g.c = func() *hubsupervisor.ReleaseController {
		o := hubsupervisor.ReleaseControllerOptions{
			Store:      st,
			Forge:      g.f,
			Policy:     func(hubstore.Repo) hubsupervisor.ReleaseControlRepoPolicy { return g.pol },
			Pipeline:   pl,
			Runtime:    g.rt,
			Fleet:      g.fleet,
			Reverter:   noReverter{},
			InstanceID: "hub-sg",
			Now:        g.clk.now,
		}
		c, err := hubsupervisor.NewReleaseController(o)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}()
	pl.Control = g.c

	sg.prMgr = &hubsupervisor.ReleasePRManager{
		Store:       st,
		Forge:       g.f,
		Plans:       g.c,
		Attestation: pl,
		Now:         g.clk.now,
		Policy: func(hubstore.Repo) hubsupervisor.ReleaseRepoPolicy {
			return hubsupervisor.ReleaseRepoPolicy{
				Mode:           hubsupervisor.ReleaseModeReleasePlease,
				ReleasePRMerge: sg.releaseMode,
				MergeMethod:    string(supervisorforge.MergeSquash),
			}
		},
	}
	return sg
}

func (sg *singleGateRig) tickPipeline(t *testing.T) {
	t.Helper()
	if _, err := sg.pl.Tick(context.Background()); err != nil {
		t.Fatalf("pipeline tick: %v", err)
	}
}

func (sg *singleGateRig) tickPRs(t *testing.T) {
	t.Helper()
	if _, err := sg.prMgr.Tick(context.Background()); err != nil {
		t.Fatalf("release PR tick: %v", err)
	}
}

func (sg *singleGateRig) grantStep(t *testing.T, runID string) (hubstore.ReleaseStep, bool) {
	t.Helper()
	row, err := sg.st.GetReleaseStep(context.Background(), runID+":grant")
	if errors.Is(err, hubstore.ErrNotFound) {
		return hubstore.ReleaseStep{}, false
	}
	if err != nil {
		t.Fatalf("GetReleaseStep(%s:grant): %v", runID, err)
	}
	return row, true
}

func (sg *singleGateRig) recordQual(t *testing.T, headSHA, status string, cycle int) {
	t.Helper()
	now := sg.clk.now()
	if _, err := sg.st.UpsertReleaseQualification(context.Background(), hubstore.ReleaseQualification{
		QualID: fmt.Sprintf("q-%d-%s", cycle, headSHA[:6]), HubRepoID: repoID, PlanID: rcPlan,
		HeadSHA: headSHA, Status: status, Cycle: cycle,
		StartedAt: now, CompletedAt: &now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

func (sg *singleGateRig) addReleasePR(n int, title, headSHA, baseSHA string) {
	sg.f.addPR(repoID, supervisorforge.PRSummary{
		Number: n, Title: title,
		HeadRef: "release-please--branches--main", BaseRef: "main",
		HeadSHA: headSHA, BaseSHA: baseSHA,
		Labels:    []string{"autorelease: pending"},
		Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
	}, "CHANGELOG.md")
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateHappyPathBothBindBranches(t *testing.T) {
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`

	for _, attachFirst := range []bool{false, true} {
		name := "BranchB_plan_card_before_run"
		if attachFirst {
			name = "BranchA_plan_card_after_run"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)

			var runID string
			if attachFirst {
				got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
				if err != nil {
					t.Fatal(err)
				}
				runID = got.Run.RunID
			}

			// Pipeline opens relplan-* card; verify approval_mode: "single_gate" is surfaced.
			sg.tickPipeline(t)
			planCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
				HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending,
			})
			if err != nil || len(planCards) != 1 {
				t.Fatalf("plan cards = %+v, %v; want 1 pending relplan-* card", planCards, err)
			}
			var details map[string]any
			if err := json.Unmarshal([]byte(planCards[0].DetailsJSON), &details); err != nil {
				t.Fatal(err)
			}
			if details["approval_mode"] != hubsupervisor.ReleaseApprovalModeSingleGate {
				t.Fatalf("relplan details = %v, want approval_mode=%q", details, hubsupervisor.ReleaseApprovalModeSingleGate)
			}
			if attachFirst && details["control_digest"] == "" {
				t.Fatalf("Branch A relplan card missing control_digest: %v", details)
			}

			// Human approves relplan-* ONCE.
			sg.approve(t, planCards[0].ApprovalID)
			sg.tickPipeline(t)

			if !attachFirst {
				got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
				if err != nil {
					t.Fatal(err)
				}
				runID = got.Run.RunID
			}

			// Tick controller: relctl auto-binds (zero relctl-* cards), PR #10 merges, main CI passes, enters qualifying.
			for range 6 {
				sg.clk.t = sg.clk.t.Add(time.Minute)
				sg.tick(t)
			}
			if ctlCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
				HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind,
			}); len(ctlCards) != 0 {
				t.Fatalf("expected zero relctl-* cards in single_gate mode, got %+v", ctlCards)
			}
			grant, ok := sg.grantStep(t, runID)
			if !ok || grant.Status != hubstore.ReleaseStepSucceeded {
				t.Fatalf("grant step = %+v, ok=%v; want succeeded", grant, ok)
			}
			mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)

			// Record passing RC qualification at mergedMainSHA.
			sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
			sg.tickPipeline(t)

			// Pipeline auto-promotes without opening any relprom-* card.
			plan, err := sg.st.GetReleasePlan(ctx, rcPlan)
			if err != nil {
				t.Fatal(err)
			}
			if plan.State != hubstore.ReleasePlanPromoting {
				t.Fatalf("plan.State = %q, want promoting", plan.State)
			}
			if promCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
				HubRepoID: repoID, Kind: releaseplan.PromoteKind,
			}); len(promCards) != 0 {
				t.Fatalf("expected zero relprom-* cards in single_gate mode, got %+v", promCards)
			}

			// Controller advances qualification -> promote (AutoApproved) -> release step.
			for range 4 {
				sg.clk.t = sg.clk.t.Add(time.Minute)
				sg.tick(t)
			}
			run := sg.run(t, runID)
			if run.State != hubstore.ReleaseRunReleasing {
				t.Fatalf("run.State = %q, want releasing", run.State)
			}

			// Open minor Release Please PR (under release_pr_merge = "human"!) with BaseSHA == mergedMainSHA.
			sg.addReleasePR(20, "chore(main): release 0.16.0", rcRelSHA, mergedMainSHA)
			sg.tickPRs(t)

			// Verify Release PR auto-merged without opening a release-pr-merge card.
			if prCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
				HubRepoID: repoID, Kind: "release-pr-merge",
			}); len(prCards) != 0 {
				t.Fatalf("expected zero release-pr-merge cards for non-major PR in single_gate, got %+v", prCards)
			}
			_, _, merged, err := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 20)
			if err != nil || !merged {
				t.Fatalf("release PR #20 merged=%v, err=%v; want merged", merged, err)
			}

			// Verify audit provenance for all three gates.
			audits, err := sg.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID})
			if err != nil {
				t.Fatal(err)
			}
			var gotApproved, gotAutoPromote, gotPRMerge bool
			for _, a := range audits {
				switch a.Action {
				case hubsupervisor.AuditActionReleaseRunApproved:
					if strings.Contains(a.DetailJSON, `"approval_mode":"single_gate"`) && strings.Contains(a.DetailJSON, planCards[0].ApprovalID) {
						gotApproved = true
					}
				case hubsupervisor.AuditActionReleasePlanAutoApproved:
					if strings.Contains(a.DetailJSON, `"approval_mode":"single_gate"`) && strings.Contains(a.DetailJSON, `"auto_approved":true`) {
						gotAutoPromote = true
					}
				case hubsupervisor.AuditActionReleasePRMerge:
					if strings.Contains(a.DetailJSON, `"authority":"release-plan-single-gate"`) && strings.Contains(a.DetailJSON, `"auto_approved":true`) {
						gotPRMerge = true
					}
				}
			}
			if !gotApproved || !gotAutoPromote || !gotPRMerge {
				t.Fatalf("missing single_gate audit provenance: approved=%v autoPromote=%v prMerge=%v", gotApproved, gotAutoPromote, gotPRMerge)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateHeadChangeAfterBindRevokesGrantBeforePromotion(t *testing.T) {
	ctx := context.Background()
	const ctrlDoc = `{"items":[{"epic":"lotan-ep1","coupling":"none"}],"soakMinutes":15}`
	sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
	if err := sg.st.UpdateReleasePlanIfState(ctx, hubstore.ReleasePlan{
		PlanID: rcPlan, HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact),
		TrainKind: hubstore.ReleaseTrainKindSolo, State: hubstore.ReleasePlanDraft,
		TargetVersion: "0.16.0", ItemsJSON: `["lotan-ep1"]`,
		RequiresPlanApproval: true, RequiresPromoteApproval: true,
		CreatedAt: rpStart, UpdatedAt: rpStart,
	}, hubstore.ReleasePlanDraft); err != nil {
		t.Fatal(err)
	}

	// Epic PR #42 is already open when the grant binds so its head is pinned.
	const initialHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const changedHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	sg.f.addPR(repoID, supervisorforge.PRSummary{
		Number: 42, Title: "feat: epic integration", HeadRef: "epic/lotan-ep1", BaseRef: "main",
		HeadSHA: initialHead, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
	}, "internal/x.go")

	sg.tickPipeline(t)
	planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
	sg.approve(t, planCards[0].ApprovalID)
	sg.tickPipeline(t)

	got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
	if err != nil {
		t.Fatal(err)
	}
	runID := got.Run.RunID

	// Tick once: bindApproval binds the run and creates the single_gate grant pinning #42 at initialHead.
	sg.tick(t)
	if grant, ok := sg.grantStep(t, runID); !ok || grant.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("grant after bind = %+v, ok=%v; want succeeded", grant, ok)
	}

	// A new commit lands on planned epic PR #42 after the grant binds.
	sg.f.setPR(repoID, 42, func(p *fakeRCPR) {
		p.pr.HeadSHA = changedHead
	})

	// The next tick detects the changed head and revokes the grant before promotion.
	sg.tick(t)
	grant, ok := sg.grantStep(t, runID)
	if !ok || grant.Status != hubstore.ReleaseStepCancelled {
		t.Fatalf("grant after head change = %+v, ok=%v; want cancelled", grant, ok)
	}
	if audits, _ := sg.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditActionReleaseRunGrantRevoked}); len(audits) != 1 {
		t.Fatalf("grant_revoked audits = %+v, want 1", audits)
	}

	// Even as the run finishes merging and RC qualifies, the grant stays revoked
	// and promotion requires an explicit human relprom-* card.
	for range 6 {
		sg.clk.t = sg.clk.t.Add(time.Minute)
		sg.tick(t)
	}
	mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+42)
	sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
	sg.tickPipeline(t)
	if plan, _ := sg.st.GetReleasePlan(ctx, rcPlan); plan.State == hubstore.ReleasePlanPromoting {
		t.Fatalf("plan.State = %q; must not auto-promote after prepare head change", plan.State)
	}
	if promCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
	}); len(promCards) != 1 {
		t.Fatalf("promote cards = %+v; want 1 pending human relprom-* card", promCards)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateMajorReleasePRStillRequiresHumanCard(t *testing.T) {
	ctx := context.Background()
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`
	sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)

	sg.tickPipeline(t)
	planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
	sg.approve(t, planCards[0].ApprovalID)
	sg.tickPipeline(t)

	got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		sg.clk.t = sg.clk.t.Add(time.Minute)
		sg.tick(t)
	}
	mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
	sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
	sg.tickPipeline(t)
	for range 4 {
		sg.clk.t = sg.clk.t.Add(time.Minute)
		sg.tick(t)
	}
	if sg.run(t, got.Run.RunID).State != hubstore.ReleaseRunReleasing {
		t.Fatalf("run.State = %q, want releasing", sg.run(t, got.Run.RunID).State)
	}

	// Open a MAJOR Release Please PR; even with an intact single_gate grant, it
	// must NOT auto-merge and must open a human release-pr-merge card.
	// Also grant human promote approval so attestation passes for major class.
	promID := releaseplan.PromoteApprovalID(repoID, rcPlan, mergedMainSHA)
	if _, err := sg.st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: promID, HubRepoID: repoID, Kind: releaseplan.PromoteKind, TargetRef: rcPlan,
		Summary: "promote major", DetailsJSON: `{}`, CreatedAt: sg.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}
	sg.approve(t, promID)

	sg.addReleasePR(25, "chore(main): release 1.0.0", rcRelSHA, mergedMainSHA)
	sg.tickPRs(t)

	_, _, merged, _ := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 25)
	if merged {
		t.Fatal("major Release PR #25 auto-merged under single_gate; must require human card")
	}
	cards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: "release-pr-merge", Status: hubstore.ApprovalPending,
	})
	if err != nil || len(cards) != 1 || !strings.Contains(cards[0].DetailsJSON, `"gate":"major-release"`) {
		t.Fatalf("major release PR cards = %+v, %v; want 1 pending major-release card", cards, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateFailClosedOnSHADrift(t *testing.T) {
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`

	t.Run("new commit on main after merge revokes grant and opens human relprom card", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runID := got.Run.RunID
		for range 6 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}

		// A transient forge error during single_gate evaluation must not fail
		// the tick or revoke the grant; it falls back to opening a human relprom card.
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
		sg.f.mu.Lock()
		sg.f.branchHeadErr = errors.New("github 503")
		sg.f.mu.Unlock()
		if _, err := sg.pl.Tick(ctx); err != nil {
			t.Fatalf("pl.Tick on transient forge error = %v; want nil", err)
		}
		if grant, ok := sg.grantStep(t, runID); !ok || grant.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("grant after transient forge error = %+v, ok=%v; want succeeded", grant, ok)
		}
		if promCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
		}); err != nil || len(promCards) != 1 {
			t.Fatalf("promote cards after transient forge error = %+v, %v; want 1 pending relprom-* card", promCards, err)
		}

		// A new unapproved commit lands on main after planned merge.
		const driftedMain = "dddddddddddddddddddddddddddddddddddddddd"
		sg.f.mu.Lock()
		sg.f.branchHeadErr = nil
		sg.f.heads[repoID+"/main"] = driftedMain
		sg.f.mu.Unlock()

		// Live main drifted -> PromoteCarried revokes grant and pipeline keeps the human relprom-* card.
		sg.tickPipeline(t)

		grant, ok := sg.grantStep(t, runID)
		if !ok || grant.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant status = %+v, ok=%v; want cancelled after main SHA drift", grant, ok)
		}
		promCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
		})
		if err != nil || len(promCards) != 1 {
			t.Fatalf("promote cards = %+v, %v; want 1 pending human relprom-* card", promCards, err)
		}
		if audits, _ := sg.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditActionReleaseRunGrantRevoked}); len(audits) != 1 {
			t.Fatalf("grant_revoked audits = %+v, want 1", audits)
		}
	})

	t.Run("new commit pushed to planned PR after StepPrepare revokes grant", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		// Keep PR #10 checks pending during StepPrepare so StepPrepare succeeds
		// and pins rcItemSHA before StepMerge merges it.
		sg.f.setPR(repoID, 10, func(p *fakeRCPR) {
			p.pr.ChecksState = "PENDING"
		})
		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runID := got.Run.RunID
		// Bind approval, run StepPrepare (succeeds & pins rcItemSHA), enter StepMerge (waits on PENDING).
		for range 3 {
			sg.tick(t)
		}

		// Now a new commit is pushed to PR #10 AFTER StepPrepare succeeded!
		const postPrepareHead = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		sg.f.setPR(repoID, 10, func(p *fakeRCPR) {
			p.pr.HeadSHA = postPrepareHead
			p.pr.ChecksState = "SUCCESS"
		})

		// StepMerge runs and detects PR #10 head drift -> revokes grant.
		for range 5 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		grant, ok := sg.grantStep(t, runID)
		if !ok || grant.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant = %+v, ok=%v; want cancelled after post-prepare PR commit", grant, ok)
		}

		// RC passes -> must open human relprom-* card, NOT auto-promote.
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
		sg.tickPipeline(t)
		if promCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
		}); len(promCards) != 1 {
			t.Fatalf("promote cards = %+v; want 1 human relprom-* card after PR head drift", promCards)
		}

		// A foreign commit on main between bind and StepMerge also revokes the grant
		// (default-branch tip is pinned at bind, before the run's own merge latches it).
		sg2 := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
		sg2.f.setPR(repoID, 10, func(p *fakeRCPR) {
			p.pr.ChecksState = "PENDING"
		})
		sg2.tickPipeline(t)
		planCards2, _ := sg2.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg2.approve(t, planCards2[0].ApprovalID)
		sg2.tickPipeline(t)
		got2, err := sg2.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		sg2.tick(t)
		sg2.f.mu.Lock()
		sg2.f.heads[repoID+"/main"] = "9999999999999999999999999999999999999999"
		sg2.f.mu.Unlock()
		sg2.tick(t)
		sg2.f.setPR(repoID, 10, func(p *fakeRCPR) {
			p.pr.ChecksState = "SUCCESS"
		})
		for range 6 {
			sg2.clk.t = sg2.clk.t.Add(time.Minute)
			sg2.tick(t)
		}
		sg2.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
		sg2.tickPipeline(t)
		if grant2, ok := sg2.grantStep(t, got2.Run.RunID); !ok || grant2.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant2 = %+v, ok=%v; want cancelled after foreign main commit before merge", grant2, ok)
		}
		if audits2, _ := sg2.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditActionReleaseRunGrantRevoked}); len(audits2) != 1 {
			t.Fatalf("grant2 grant_revoked audits = %+v, want 1", audits2)
		}
		if plan2, _ := sg2.st.GetReleasePlan(ctx, rcPlan); plan2.State == hubstore.ReleasePlanPromoting {
			t.Fatalf("plan2.State = %q; must not auto-promote after foreign main commit before merge", plan2.State)
		}
		if promCards2, _ := sg2.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
		}); len(promCards2) != 1 {
			t.Fatalf("promote cards2 = %+v; want 1 human relprom-* card after foreign main commit before merge", promCards2)
		}
	})

	t.Run("base SHA drift or forge error before release-pr-merge fails closed even under release_pr_merge=auto", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
		sg.releaseMode = hubsupervisor.ReleasePRMergeAuto

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		for range 6 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
		sg.tickPipeline(t)
		for range 4 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		if sg.run(t, got.Run.RunID).State != hubstore.ReleaseRunReleasing {
			t.Fatalf("run.State = %q, want releasing", sg.run(t, got.Run.RunID).State)
		}

		// 1) Forge error on BranchHeadSHA fails closed (holds without merging).
		sg.addReleasePR(30, "chore(main): release 0.16.0", rcRelSHA, mergedMainSHA)
		sg.f.mu.Lock()
		sg.f.branchHeadErr = errors.New("github 503 unavailable")
		sg.f.mu.Unlock()
		if _, err := sg.prMgr.Tick(ctx); err == nil {
			t.Fatal("expected error when BranchHeadSHA fails during single-gate verification")
		}
		if _, _, merged, _ := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 30); merged {
			t.Fatal("release PR #30 merged despite BranchHeadSHA error")
		}
		if grant, ok := sg.grantStep(t, got.Run.RunID); !ok || grant.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("grant = %+v, ok=%v; a transient forge error must not revoke the grant", grant, ok)
		}

		// 2) Live main moves to a new commit and Release PR is rebased onto it
		// (even if qualified and promoted at the new commit) -> BaseSHA != SingleGateMainSHA
		// must refuse unattended merge and open a human release-pr-merge card
		// (gate: single-gate-invalidated), even though release_pr_merge = "auto".
		const driftedMain = "ffffffffffffffffffffffffffffffffffffffff"
		sg.f.mu.Lock()
		sg.f.branchHeadErr = nil
		sg.f.heads[repoID+"/main"] = driftedMain
		sg.f.mu.Unlock()
		sg.f.setPR(repoID, 30, func(p *fakeRCPR) {
			p.pr.BaseSHA = driftedMain
		})
		sg.recordQual(t, driftedMain, hubstore.ReleaseQualPassed, 1)
		promDriftDetails, _ := json.Marshal(releaseplan.PromoteApprovalDetails{Repo: repoID, PlanID: rcPlan, HeadSHA: driftedMain})
		promDriftID := releaseplan.PromoteApprovalID(repoID, rcPlan, driftedMain)
		_, _ = sg.st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: promDriftID, HubRepoID: repoID, Kind: releaseplan.PromoteKind, TargetRef: rcPlan,
			Summary: "promote drifted", DetailsJSON: string(promDriftDetails), CreatedAt: sg.clk.now(),
		})
		sg.approve(t, promDriftID)

		sg.tickPRs(t)
		if _, _, merged, _ := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 30); merged {
			t.Fatal("release PR #30 auto-merged despite main SHA drift")
		}
		cards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: "release-pr-merge", Status: hubstore.ApprovalPending,
		})
		if err != nil || len(cards) != 1 || !strings.Contains(cards[0].DetailsJSON, `"gate":"single-gate-invalidated"`) {
			prs, _ := sg.st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{HubRepoID: repoID})
			t.Fatalf("release PR cards = %+v, %v (prs=%+v); want 1 single-gate-invalidated card", cards, err, prs)
		}
		if grant, ok := sg.grantStep(t, got.Run.RunID); !ok || grant.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant = %+v, ok=%v; want cancelled after release PR base drift", grant, ok)
		}
		audits, _ := sg.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditActionReleaseRunGrantRevoked})
		if len(audits) != 1 || !strings.Contains(audits[0].Reason, "invalidated approved head SHA") {
			t.Fatalf("grant_revoked audits = %+v, want 1 naming the invalidated approved head SHA", audits)
		}

		// 3) Approving the pending single-gate-invalidated card through the real
		// hubserver approval path merges PR #30, and tickPRs reconciles it cleanly.
		srv := hubserver.New(hubserver.Options{
			AuthToken:                         "test-admin",
			Store:                             sg.st,
			PullRequests:                      rcForgePullRequests{sg.f},
			ReleasePlans:                      sg.c,
			ReleasePipelineEnabled:            func(hubstore.Repo) bool { return true },
			ReleasePipelineRequireAttestation: func(hubstore.Repo) bool { return true },
			ReleaseControlEnabled:             sg.c.Controls,
			Now:                               sg.clk.now,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/"+cards[0].ApprovalID+"/decide", strings.NewReader(`{"decision":"approve"}`))
		req.Header.Set("Authorization", "Bearer test-admin")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("approve single-gate-invalidated card = %d %s, want 200", rec.Code, rec.Body.String())
		}
		sg.tickPRs(t)
		if _, _, merged, err := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 30); err != nil || !merged {
			t.Fatalf("release PR #30 after approving single-gate-invalidated card: merged=%v, err=%v; want merged", merged, err)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateFailClosedOnRCFailureAndSoakBreach(t *testing.T) {
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`

	t.Run("RC qualification failure revokes grant and Attempt 2 requires human cards", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
		sg.releaseMode = hubsupervisor.ReleasePRMergeAuto

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runID := got.Run.RunID
		for range 6 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)

		// Attempt 1 RC fails -> grant transitions succeeded -> cancelled & audited.
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualFailed, 1)
		sg.tick(t)

		grant, ok := sg.grantStep(t, runID)
		if !ok || grant.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant after RC failure = %+v, ok=%v; want cancelled", grant, ok)
		}
		if audits, _ := sg.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditActionReleaseRunGrantRevoked}); len(audits) != 1 {
			t.Fatalf("grant_revoked audits = %+v, want 1", audits)
		}

		// When a subsequent qualification passes, pipeline MUST open a human
		// relprom-* card (not auto-promote), and any Release PR opens a human
		// release-pr-merge card even under release_pr_merge="auto".
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 2)
		sg.tickPipeline(t)
		promCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
		})
		if err != nil || len(promCards) != 1 {
			t.Fatalf("promote cards after RC failure = %+v, %v; want 1 pending human relprom-* card", promCards, err)
		}
		sg.approve(t, promCards[0].ApprovalID)
		sg.tickPipeline(t)
		sg.addReleasePR(32, "chore(main): release 0.16.0", rcRelSHA, mergedMainSHA)
		sg.tickPRs(t)
		if _, _, merged, _ := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 32); merged {
			t.Fatal("release PR #32 auto-merged after RC-failure revocation under release_pr_merge=auto")
		}
		if prCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: "release-pr-merge", Status: hubstore.ApprovalPending,
		}); err != nil || len(prCards) != 1 || !strings.Contains(prCards[0].DetailsJSON, `"gate":"single-gate-invalidated"`) {
			prs, _ := sg.st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{HubRepoID: repoID})
			t.Fatalf("post-RC-failure release PR cards = %+v, %v (prs=%+v); want 1 single-gate-invalidated card", prCards, err, prs)
		}
	})

	t.Run("soak failure revokes grant and Attempt 2 does not carry AutoApproved promote", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
		sg.releaseMode = hubsupervisor.ReleasePRMergeAuto

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runID := got.Run.RunID
		for range 6 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
		sg.tickPipeline(t)
		for range 4 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}

		// Verify Attempt-1 StepPromote succeeded with AutoApproved=true.
		steps, err := sg.st.ListReleaseSteps(ctx, runID, 1)
		if err != nil {
			t.Fatal(err)
		}
		promIdx := slices.IndexFunc(steps, func(s hubstore.ReleaseStep) bool { return s.Kind == string(releasecontrol.StepPromote) })
		if promIdx < 0 || steps[promIdx].Status != hubstore.ReleaseStepSucceeded || !strings.Contains(steps[promIdx].DetailJSON, `"auto_approved":true`) {
			t.Fatalf("attempt 1 promote step = %+v, want succeeded with auto_approved=true", steps)
		}

		// Put run into soaking state with valid soak JSON, then call FailSoak.
		run := sg.run(t, runID)
		soakState := releasesoak.NewState(sg.clk.now(), 15, releasesoak.ProcessReading{BootID: "boot-2", StartedAt: sg.clk.now()})
		rawSoak, _ := releasesoak.MarshalState(soakState)
		nextRun := run
		nextRun.State = hubstore.ReleaseRunSoaking
		nextRun.SoakJSON = rawSoak
		nextRun.UpdatedAt = sg.clk.now().Add(time.Second)
		if err := sg.st.UpdateReleaseRunIfState(ctx, nextRun, run.State, run.UpdatedAt); err != nil {
			t.Fatal(err)
		}

		if _, err := sg.c.FailSoak(ctx, runID, "error rate spike", supActor); err != nil {
			t.Fatalf("FailSoak: %v", err)
		}
		grant, ok := sg.grantStep(t, runID)
		if !ok || grant.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant after FailSoak = %+v, ok=%v; want cancelled", grant, ok)
		}

		// Move run to Attempt 2 (qualifying): PromoteCarried MUST NOT carry Attempt 1's AutoApproved promote.
		run2 := sg.run(t, runID)
		next2 := run2
		next2.Attempt = 2
		next2.State = hubstore.ReleaseRunQualifying
		next2.UpdatedAt = run2.UpdatedAt.Add(time.Second)
		if err := sg.st.UpdateReleaseRunIfState(ctx, next2, run2.State, run2.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		auth, err := sg.c.PromoteCarried(ctx, hubstore.Repo{HubRepoID: repoID}, rcPlan, rcMainSHA2)
		if err != nil || auth.Authorized {
			t.Fatalf("Attempt 2 PromoteCarried = %+v, %v; must NOT carry AutoApproved attempt-1 promote", auth, err)
		}

		// And any Release PR for the plan opens a human card even with release_pr_merge="auto".
		sg.f.mu.Lock()
		sg.f.heads[repoID+"/main"] = rcMainSHA2
		sg.f.mu.Unlock()
		sg.recordQual(t, rcMainSHA2, hubstore.ReleaseQualPassed, 2)
		promA2Details, _ := json.Marshal(releaseplan.PromoteApprovalDetails{Repo: repoID, PlanID: rcPlan, HeadSHA: rcMainSHA2})
		promID := releaseplan.PromoteApprovalID(repoID, rcPlan, rcMainSHA2)
		_, _ = sg.st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: promID, HubRepoID: repoID, Kind: releaseplan.PromoteKind, TargetRef: rcPlan,
			Summary: "promote a2", DetailsJSON: string(promA2Details), CreatedAt: sg.clk.now(),
		})
		sg.approve(t, promID)
		sg.addReleasePR(31, "chore(main): release 0.16.0", rcRelSHA2, rcMainSHA2)
		sg.tickPRs(t)
		if _, _, merged, _ := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 31); merged {
			t.Fatal("release PR #31 auto-merged after soak revocation under release_pr_merge=auto")
		}
		if cards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: "release-pr-merge", Status: hubstore.ApprovalPending,
		}); len(cards) != 1 || !strings.Contains(cards[0].DetailsJSON, `"gate":"single-gate-invalidated"`) {
			prs, _ := sg.st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{HubRepoID: repoID})
			t.Fatalf("post-soak-revocation release PR cards = %+v (prs=%+v), want 1 single-gate-invalidated card", cards, prs)
		}
	})

	t.Run("controller execSoak breach revokes grant", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
		sg.releaseMode = hubsupervisor.ReleasePRMergeAuto
		sg.pol.RolloutRepo = rcTevel
		sg.pol.RolloutFile = rcFile
		sg.pol.RolloutMarker = rcMarker
		sg.pol.SoakMinutesHighRisk = 15
		sg.pol.RequireProbes = new(true)
		sg.pol.Soak.Probes = quietSignals{}

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runID := got.Run.RunID
		for range 6 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
		sg.tickPipeline(t)
		for range 4 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		if sg.run(t, runID).State != hubstore.ReleaseRunReleasing {
			t.Fatalf("run.State = %q, want releasing", sg.run(t, runID).State)
		}

		// Merge Release PR #20 via single_gate, verify release-please workflow, roll out, enter execSoak.
		sg.addReleasePR(20, "chore(main): release 0.16.0", rcRelSHA, mergedMainSHA)
		sg.tickPRs(t)
		_, relMergeSHA, merged, err := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 20)
		if err != nil || !merged {
			t.Fatalf("release PR #20 merged=%v, err=%v; want merged", merged, err)
		}
		sg.f.setRuns(relMergeSHA, github.WorkflowRun{
			DatabaseID: 999, WorkflowName: "release-please", Status: "completed", Conclusion: "success", HeadSHA: relMergeSHA,
		})
		sg.tickPRs(t)
		// Advance through StepRelease and StepRollout (Flux PR merges -> runtime switches to 0.16.0) into StepSoak.
		for range 10 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
			if sg.run(t, runID).State == hubstore.ReleaseRunSoaking {
				break
			}
			// Simulate Flux deploying v0.16.0 once the Flux rollout PR has merged.
			if _, _, fluxMerged, _ := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: rcTevel}, rcFluxPR); fluxMerged {
				sg.rt.set("0.16.0", "boot-2", sg.clk.now())
			}
		}
		if sg.run(t, runID).State != hubstore.ReleaseRunSoaking {
			t.Fatalf("run.State = %q, want soaking", sg.run(t, runID).State)
		}

		// Probes drop out during soak; drive controller's own execSoak past MaxEndAt
		// so execSoak records an escalated/failed soak verdict (without calling FailSoak).
		sg.pol.Soak.Probes = nil
		for range 12 {
			sg.clk.t = sg.clk.t.Add(5 * time.Minute)
			sg.tick(t)
			if sg.run(t, runID).State != hubstore.ReleaseRunSoaking {
				break
			}
		}
		steps, err := sg.st.ListReleaseSteps(ctx, runID, 1)
		if err != nil {
			t.Fatal(err)
		}
		soakIdx := slices.IndexFunc(steps, func(s hubstore.ReleaseStep) bool { return s.Kind == string(releasecontrol.StepSoak) })
		if soakIdx < 0 || steps[soakIdx].Status != hubstore.ReleaseStepFailed {
			t.Fatalf("execSoak step = %+v, want failed", steps)
		}
		grant, ok := sg.grantStep(t, runID)
		if !ok || grant.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant after execSoak breach = %+v, ok=%v; want cancelled", grant, ok)
		}
		if audits, _ := sg.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditActionReleaseRunGrantRevoked}); len(audits) != 1 {
			t.Fatalf("grant_revoked audits = %+v, want 1", audits)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateCASAndReadOnlyPlanAuthorizationAndPerStepDefault(t *testing.T) {
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`

	t.Run("controller latch never overwrites cancelled grant and PlanAuthorization is strictly read-only", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		// Hold PR #10 checks pending so StepPrepare succeeds and pins rcItemSHA
		// before StepMerge runs its merge + ApprovedHeadSHA latch path.
		sg.f.setPR(repoID, 10, func(p *fakeRCPR) {
			p.pr.ChecksState = "PENDING"
		})
		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runID := got.Run.RunID
		for range 3 {
			sg.tick(t) // bindApproval -> StepPrepare (pins rcItemSHA) -> StepMerge waits
		}

		// Push an unapproved commit to PR #10 and turn checks green: StepMerge
		// revokes the grant on head drift, merges PR #10, then runs its
		// updateSingleGateGrant latch path — which must not resurrect the grant
		// or latch the merged head SHA.
		sg.f.setPR(repoID, 10, func(p *fakeRCPR) {
			p.pr.HeadSHA = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
			p.pr.ChecksState = "SUCCESS"
		})
		for range 4 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
		grant, ok := sg.grantStep(t, runID)
		if !ok || grant.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant after StepMerge latch path = %+v, ok=%v; want cancelled", grant, ok)
		}
		if strings.Contains(grant.DetailJSON, mergedMainSHA) {
			t.Fatalf("cancelled grant latched mergedMainSHA %s: %s", mergedMainSHA, grant.DetailJSON)
		}

		// PlanAuthorization makes zero forge calls and never errors even with corrupted soak JSON.
		run := sg.run(t, runID)
		nextRun := run
		nextRun.SoakJSON = "{not-valid-json"
		nextRun.UpdatedAt = run.UpdatedAt.Add(time.Second)
		if err := sg.st.UpdateReleaseRunIfState(ctx, nextRun, run.State, run.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		sg.f.mu.Lock()
		callsBefore := len(sg.f.calls)
		sg.f.mu.Unlock()

		auth, err := sg.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
		if err != nil {
			t.Fatalf("PlanAuthorization = %v, want nil error", err)
		}
		sg.f.mu.Lock()
		callsAfter := len(sg.f.calls)
		sg.f.mu.Unlock()
		if callsAfter != callsBefore {
			t.Fatalf("PlanAuthorization made %d forge calls, want 0", callsAfter-callsBefore)
		}
		if auth.SingleGate || auth.SingleGateMainSHA != "" || auth.SingleGateRevokedReason == "" {
			t.Fatalf("PlanAuthorization = %+v, want SingleGate=false, SingleGateMainSHA=\"\", and RevokedReason set", auth)
		}
	})

	t.Run("default per_step opens relctl and relprom cards as before", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, "") // default per_step

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		if strings.Contains(planCards[0].DetailsJSON, "single_gate") {
			t.Fatalf("per_step plan card should not advertise single_gate: %s", planCards[0].DetailsJSON)
		}
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		sg.tick(t)
		if ctlCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending,
		}); len(ctlCards) != 1 {
			t.Fatalf("per_step relctl cards = %+v, want 1 pending card", ctlCards)
		}
		if _, ok := sg.grantStep(t, got.Run.RunID); ok {
			t.Fatal("per_step mode must not create approval_grant step")
		}
	})

	t.Run("prior rejected relctl card blocks single-gate auto-bind", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		// Seed a prior human rejection of relctl for this run.
		if _, err := sg.st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: "relctl-prior-reject", HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind,
			TargetRef: got.Run.RunID, Summary: "prior", DetailsJSON: `{}`, CreatedAt: sg.clk.now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := sg.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
			ApprovalID: "relctl-prior-reject", Status: hubstore.ApprovalRejected, DecidedBy: "aaron", Now: sg.clk.now(),
		}); err != nil {
			t.Fatal(err)
		}

		sg.tick(t)
		if sg.run(t, got.Run.RunID).ControlDigest != "" {
			t.Fatal("single_gate auto-bound run despite prior rejected relctl card")
		}
		if _, ok := sg.grantStep(t, got.Run.RunID); ok {
			t.Fatal("grant must not be created when prior relctl card was rejected")
		}
	})

	t.Run("digest change after bind revokes grant and opens human relctl card", func(t *testing.T) {
		ctx := context.Background()
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)

		sg.tickPipeline(t)
		planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runID := got.Run.RunID
		sg.tick(t) // bindApproval creates grant

		// Mutate the plan's migration versions so current digest differs from ControlDigest.
		plan, err := sg.st.GetReleasePlan(ctx, rcPlan)
		if err != nil {
			t.Fatal(err)
		}
		mutated := plan
		mutated.MigrationVersionsJSON = `[999]`
		if err := sg.st.UpdateReleasePlanIfState(ctx, mutated, plan.State); err != nil {
			t.Fatal(err)
		}

		sg.tick(t) // digestStands detects mismatch -> revokes grant and opens human relctl-* card
		grant, ok := sg.grantStep(t, runID)
		if !ok || grant.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("grant after digest mutation = %+v, ok=%v; want cancelled", grant, ok)
		}
		if ctlCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending,
		}); len(ctlCards) != 1 {
			t.Fatalf("relctl cards after digest mutation = %+v, want 1 pending human re-approval card", ctlCards)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateNeverBindsOnASecondRunOfAPlan(t *testing.T) {
	t.Run("admin cancel with intact grant forces per_step on second run", func(t *testing.T) {
		// A new single_gate grant may bind only on the first controlled run of a plan:
		// even if run A had an intact grant and was cancelled by an admin, run B takes per_step.
		ctx := context.Background()
		const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
		sg.tickPipeline(t)
		planCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending,
		})
		if err != nil || len(planCards) != 1 {
			t.Fatalf("admin-cancel plan cards = %+v, %v; want 1", planCards, err)
		}
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)
		gotA, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		sg.tick(t)
		if grantA, ok := sg.grantStep(t, gotA.Run.RunID); !ok || grantA.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("admin-cancel runA grant = %+v, ok=%v; want succeeded", grantA, ok)
		}
		if _, err := sg.c.Cancel(ctx, gotA.Run.RunID, adminActor); err != nil {
			t.Fatal(err)
		}
		gotB, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		sg.tick(t)
		if sg.run(t, gotB.Run.RunID).ControlDigest != "" {
			t.Fatalf("admin-cancel run B ControlDigest = %q, want empty (only first run may bind single_gate)", sg.run(t, gotB.Run.RunID).ControlDigest)
		}
		if grantB, ok := sg.grantStep(t, gotB.Run.RunID); ok {
			t.Fatalf("admin-cancel run B grant = %+v, want none", grantB)
		}
		pendingB, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending,
		})
		if err != nil || !slices.ContainsFunc(pendingB, func(a hubstore.Approval) bool { return a.TargetRef == gotB.Run.RunID }) {
			t.Fatalf("admin-cancel run B pending relctl cards = %+v, %v; want a pending card for %s", pendingB, err, gotB.Run.RunID)
		}
	})

	t.Run("revocation on first run holds across second run release PR even under release_pr_merge=auto", func(t *testing.T) {
		ctx := context.Background()
		const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`
		sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
		sg.releaseMode = hubsupervisor.ReleasePRMergeAuto

		// Approve relplan-* before attaching control contents.
		sg.tickPipeline(t)
		planCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending,
		})
		if err != nil || len(planCards) != 1 {
			t.Fatalf("plan cards = %+v, %v; want 1", planCards, err)
		}
		sg.approve(t, planCards[0].ApprovalID)
		sg.tickPipeline(t)

		// Attach control (run A) and bind single_gate grant.
		gotA, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runA := gotA.Run.RunID
		sg.tick(t)
		if grant, ok := sg.grantStep(t, runA); !ok || grant.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("runA grant = %+v, ok=%v; want succeeded", grant, ok)
		}

		// Revoke run A's grant via digest mutation, then cancel run A.
		plan, err := sg.st.GetReleasePlan(ctx, rcPlan)
		if err != nil {
			t.Fatal(err)
		}
		plan.MigrationVersionsJSON = `[999]`
		if err := sg.st.UpdateReleasePlanIfState(ctx, plan, plan.State); err != nil {
			t.Fatal(err)
		}
		sg.tick(t)
		if grantA, ok := sg.grantStep(t, runA); !ok || grantA.Status != hubstore.ReleaseStepCancelled {
			t.Fatalf("runA grant after digest mutation = %+v, ok=%v; want cancelled", grantA, ok)
		}
		if _, err := sg.c.Cancel(ctx, runA, adminActor); err != nil {
			t.Fatal(err)
		}

		// Attach run B: must not bind a grant and must open a human relctl card.
		gotB, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
		if err != nil {
			t.Fatal(err)
		}
		runB := gotB.Run.RunID
		sg.tick(t)
		if sg.run(t, runB).ControlDigest != "" {
			t.Fatalf("run B ControlDigest = %q, want empty", sg.run(t, runB).ControlDigest)
		}
		if grantB, ok := sg.grantStep(t, runB); ok {
			t.Fatalf("run B grant step = %+v, want none", grantB)
		}
		pendingB, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctlIdx := slices.IndexFunc(pendingB, func(a hubstore.Approval) bool { return a.TargetRef == runB })
		if ctlIdx < 0 {
			t.Fatalf("run B pending relctl cards = %+v; want a pending card for %s", pendingB, runB)
		}

		// Approve run B's human relctl card and drive B through merge, qualification, and promotion.
		sg.approve(t, pendingB[ctlIdx].ApprovalID)
		for range 6 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
		sg.tickPipeline(t)
		promCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
		})
		if err != nil || len(promCards) != 1 {
			t.Fatalf("run B promote cards = %+v, %v; want 1", promCards, err)
		}
		sg.approve(t, promCards[0].ApprovalID)
		sg.tickPipeline(t)
		for range 4 {
			sg.clk.t = sg.clk.t.Add(time.Minute)
			sg.tick(t)
		}
		if sg.run(t, runB).State != hubstore.ReleaseRunReleasing {
			t.Fatalf("run B State = %q, want releasing", sg.run(t, runB).State)
		}

		// Non-major Release PR under release_pr_merge=auto must still open a human
		// release-pr-merge card because the plan's single_gate grant was revoked on run A.
		sg.addReleasePR(30, "chore(main): release 0.16.0", rcRelSHA, mergedMainSHA)
		sg.tickPRs(t)
		if _, _, merged, _ := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 30); merged {
			t.Fatal("release PR #30 auto-merged on run B despite run A's single_gate revocation")
		}
		prCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repoID, Kind: "release-pr-merge", Status: hubstore.ApprovalPending,
		})
		if err != nil || len(prCards) != 1 || !strings.Contains(prCards[0].DetailsJSON, `"gate":"single-gate-invalidated"`) {
			prs, _ := sg.st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{HubRepoID: repoID})
			t.Fatalf("run B release PR cards = %+v, %v (prs=%+v); want 1 single-gate-invalidated card", prCards, err, prs)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateUnpinnedPlanRejectsUnseenAndGuardedContents(t *testing.T) {
	ctx := context.Background()
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"operatorSteps":[{"target":"tf/vault-prod","after":"merge"}],"soakMinutes":15}`
	sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
	sg.pol.OperatorTargets = map[string]hubsupervisor.ReleaseOperatorTarget{
		"tf/vault-prod": {Workflow: "release_tf_vault_prod.yml"},
	}

	// Approve relplan-* BEFORE attaching control (unpinned).
	sg.tickPipeline(t)
	planCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending,
	})
	if err != nil || len(planCards) != 1 {
		t.Fatalf("plan cards = %+v, %v; want 1", planCards, err)
	}
	sg.approve(t, planCards[0].ApprovalID)
	sg.tickPipeline(t)

	got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
	if err != nil {
		t.Fatal(err)
	}
	runID := got.Run.RunID
	sg.tick(t)

	if sg.run(t, runID).ControlDigest != "" {
		t.Fatalf("ControlDigest = %q, want empty (unseen contents must not auto-bind)", sg.run(t, runID).ControlDigest)
	}
	if grant, ok := sg.grantStep(t, runID); ok {
		t.Fatalf("grant step = %+v, want none when unpinned plan encounters unseen contents", grant)
	}
	ctlCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending,
	})
	if err != nil || len(ctlCards) != 1 || ctlCards[0].TargetRef != runID {
		t.Fatalf("pending relctl cards = %+v, %v; want 1 pending card for %s", ctlCards, err, runID)
	}

	// Under a live grant, if a planned PR gains a guarded label after bind,
	// mergeOne revokes the grant before merging so the run follows per_step.
	const cleanCtrl = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`
	sg2 := newSingleGateRig(t, cleanCtrl, hubsupervisor.ReleaseApprovalModeSingleGate)
	sg2.f.setPR(repoID, 10, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
	sg2.tickPipeline(t)
	planCards2, _ := sg2.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending,
	})
	sg2.approve(t, planCards2[0].ApprovalID)
	sg2.tickPipeline(t)
	got2, err := sg2.c.AttachControl(ctx, repoID, rcPlan, []byte(cleanCtrl), supActor)
	if err != nil {
		t.Fatal(err)
	}
	sg2.tick(t)
	if grant2, ok := sg2.grantStep(t, got2.Run.RunID); !ok || grant2.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("guarded-label grant after bind = %+v, ok=%v; want succeeded", grant2, ok)
	}
	sg2.f.setPR(repoID, 10, func(p *fakeRCPR) {
		p.pr.Labels = []string{"needs-human"}
		p.pr.ChecksState = "SUCCESS"
	})
	for range 6 {
		sg2.clk.t = sg2.clk.t.Add(time.Minute)
		sg2.tick(t)
	}
	if grant2, ok := sg2.grantStep(t, got2.Run.RunID); !ok || grant2.Status != hubstore.ReleaseStepCancelled {
		t.Fatalf("guarded-label grant = %+v, ok=%v; want cancelled before merge", grant2, ok)
	}
	if audits2, _ := sg2.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditActionReleaseRunGrantRevoked}); len(audits2) != 1 {
		t.Fatalf("guarded-label grant_revoked audits = %+v, want 1", audits2)
	}
	mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
	sg2.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
	sg2.tickPipeline(t)
	if plan2, _ := sg2.st.GetReleasePlan(ctx, rcPlan); plan2.State == hubstore.ReleasePlanPromoting {
		t.Fatalf("guarded-label plan.State = %q; must not auto-promote", plan2.State)
	}
	if promCards2, _ := sg2.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
	}); len(promCards2) != 1 {
		t.Fatalf("guarded-label promote cards = %+v; want 1 human relprom-* card", promCards2)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub
func TestPerStepUnpinnedPersonApprovedPatchPlanStillBindsWithoutCards(t *testing.T) {
	ctx := context.Background()
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"earlyHostGroup":"early","databaseRollback":"proven"}`
	g := newRCRig(t, ctrlDoc)
	g.pol.Fleet = false
	g.pol.ApprovalMode = "" // default per_step
	g.itemRisk = fakeItemRisk{10: hubstore.ReleaseTrainKindPatch}
	g.c = g.controller(t)
	g.editPlan(t, func(p *hubstore.ReleasePlan) {
		p.Archetype = string(releasecontrol.ArchetypeContinuousGitOps)
		p.TrainKind = hubstore.ReleaseTrainKindPatch
		p.RequiresPlanApproval = false
		p.ItemsJSON = `["#10"]`
	})
	// Person-approved unpinned plan card (DetailsJSON = "{}" has empty control_digest).
	planCardID := releaseplan.PlanApprovalID(repoID, rcPlan)
	if _, err := g.st.PutApproval(ctx, hubstore.Approval{
		ApprovalID:  planCardID,
		HubRepoID:   repoID,
		Kind:        releaseplan.PlanApproveKind,
		TargetRef:   rcPlan,
		Summary:     "Approve patch plan",
		DetailsJSON: `{}`,
		CreatedAt:   g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: planCardID, Status: hubstore.ApprovalApproved, DecidedBy: "aaron", Now: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}

	got, err := g.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
	if err != nil {
		t.Fatal(err)
	}
	g.ticks(t, 2)

	if g.run(t, got.Run.RunID).ControlDigest == "" {
		t.Fatalf("ControlDigest = empty, want bound via patchBindable on per_step")
	}
	cards, err := g.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 0 {
		t.Fatalf("relctl cards = %+v, want 0", cards)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateRejectedReleasePRMergeCardRevokesGrant(t *testing.T) {
	ctx := context.Background()
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`
	sg := newSingleGateRig(t, ctrlDoc, hubsupervisor.ReleaseApprovalModeSingleGate)
	sg.releaseMode = hubsupervisor.ReleasePRMergeAuto

	// Drive single_gate happy path to releasing.
	sg.tickPipeline(t)
	planCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending,
	})
	if err != nil || len(planCards) != 1 {
		t.Fatalf("plan cards = %+v, %v; want 1", planCards, err)
	}
	sg.approve(t, planCards[0].ApprovalID)
	sg.tickPipeline(t)

	got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
	if err != nil {
		t.Fatal(err)
	}
	runID := got.Run.RunID
	for range 6 {
		sg.clk.t = sg.clk.t.Add(time.Minute)
		sg.tick(t)
	}
	mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
	sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
	sg.tickPipeline(t)
	for range 4 {
		sg.clk.t = sg.clk.t.Add(time.Minute)
		sg.tick(t)
	}
	if state := sg.run(t, runID).State; state != hubstore.ReleaseRunReleasing {
		t.Fatalf("run.State = %q, want releasing", state)
	}

	// Open major Release Please PR #25 -> major-release card opens; human rejects it.
	sg.addReleasePR(25, "chore(main): release 1.0.0", rcRelSHA, mergedMainSHA)
	sg.tickPRs(t)
	prCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: "release-pr-merge", Status: hubstore.ApprovalPending,
	})
	if err != nil || len(prCards) != 1 {
		t.Fatalf("major release-pr-merge cards = %+v, %v; want 1", prCards, err)
	}
	sg.clk.t = sg.clk.t.Add(time.Minute)
	if err := sg.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: prCards[0].ApprovalID, Status: hubstore.ApprovalRejected, DecidedBy: "aaron", Now: sg.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Update PR #25 to a minor release on a new head SHA and tick PR manager.
	const newHeadSHA = "dddddddddddddddddddddddddddddddddddddddd"
	sg.f.setPR(repoID, 25, func(p *fakeRCPR) {
		p.pr.Title = "chore(main): release 0.16.0"
		p.pr.HeadSHA = newHeadSHA
	})
	sg.clk.t = sg.clk.t.Add(time.Minute)
	sg.tickPRs(t)

	// Grant must be revoked (succeeded -> cancelled) and audited as release_run.grant_revoked.
	grant, ok := sg.grantStep(t, runID)
	if !ok || grant.Status != hubstore.ReleaseStepCancelled {
		t.Fatalf("grant after release-pr-merge rejection = %+v, ok=%v; want cancelled", grant, ok)
	}
	audits, err := sg.st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(audits, func(a hubstore.AuditEntry) bool {
		return a.Action == hubsupervisor.AuditActionReleaseRunGrantRevoked && a.Target == runID
	}) {
		t.Fatalf("expected %s audit entry for %s", hubsupervisor.AuditActionReleaseRunGrantRevoked, runID)
	}

	// PR #25 must not auto-merge (even under release_pr_merge = "auto") and must open a new human card.
	_, _, merged, err := sg.f.GetPR(ctx, hubstore.Repo{HubRepoID: repoID}, 25)
	if err != nil || merged {
		t.Fatalf("PR #25 merged=%v, err=%v; want not merged after grant revocation", merged, err)
	}
	pendingPRCards, err := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repoID, Kind: "release-pr-merge", Status: hubstore.ApprovalPending,
	})
	if err != nil || len(pendingPRCards) != 1 || !strings.Contains(pendingPRCards[0].DetailsJSON, newHeadSHA) {
		t.Fatalf("pending release-pr-merge cards = %+v, %v; want 1 pending card for %s", pendingPRCards, err, newHeadSHA)
	}
}
