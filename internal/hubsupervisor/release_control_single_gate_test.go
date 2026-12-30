package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
	"github.com/tehomio/lotan/internal/releasetrain"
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan
func TestSingleGatePrepareRepinAndEpicItem(t *testing.T) {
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

	// Open and approve plan card BEFORE epic PR exists.
	sg.tickPipeline(t)
	planCards, _ := sg.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, Status: hubstore.ApprovalPending})
	sg.approve(t, planCards[0].ApprovalID)
	sg.tickPipeline(t)

	got, err := sg.c.AttachControl(ctx, repoID, rcPlan, []byte(ctrlDoc), supActor)
	if err != nil {
		t.Fatal(err)
	}
	runID := got.Run.RunID

	// Bind approval and enter prepare (waiting because epic PR is not open yet).
	sg.tick(t)
	sg.tick(t)
	if grant, ok := sg.grantStep(t, runID); !ok || grant.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("grant = %+v, ok=%v; want succeeded", grant, ok)
	}

	// Epic PR #42 opens with a conflict initially, then gets a prepare-time fix commit at newHead.
	const initialHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const preparedHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	sg.f.addPR(repoID, supervisorforge.PRSummary{
		Number: 42, Title: "feat: epic integration", HeadRef: "epic/lotan-ep1", BaseRef: "main",
		HeadSHA: initialHead, Mergeable: "CONFLICTING", MergeStateStatus: "DIRTY", ChecksState: "SUCCESS",
	}, "internal/x.go")
	sg.tick(t) // prepare sees PR #42 conflicting and waits

	// Conflict resolved via run-made commit during prepare.
	sg.f.setPR(repoID, 42, func(p *fakeRCPR) {
		p.pr.HeadSHA = preparedHead
		p.pr.Mergeable = "MERGEABLE"
		p.pr.MergeStateStatus = "CLEAN"
	})

	// Prepare succeeds (re-pinning ItemHeads["42"] = preparedHead), merges #42, main CI passes.
	for range 6 {
		sg.clk.t = sg.clk.t.Add(time.Minute)
		sg.tick(t)
	}
	grant, ok := sg.grantStep(t, runID)
	if !ok || grant.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("grant after prepare re-pin = %+v, ok=%v; want succeeded (not self-revoked)", grant, ok)
	}
	if !strings.Contains(grant.DetailJSON, preparedHead) {
		t.Fatalf("grant DetailJSON = %s, want re-pinned preparedHead %s", grant.DetailJSON, preparedHead)
	}

	mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+42)
	sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
	sg.tickPipeline(t)
	if plan, _ := sg.st.GetReleasePlan(ctx, rcPlan); plan.State != hubstore.ReleasePlanPromoting {
		t.Fatalf("plan.State = %q, want promoting via single_gate after prepare re-pin", plan.State)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan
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

		// A new unapproved commit lands on main after planned merge.
		const driftedMain = "dddddddddddddddddddddddddddddddddddddddd"
		sg.f.mu.Lock()
		sg.f.heads[repoID+"/main"] = driftedMain
		sg.f.mu.Unlock()

		// RC qualifies at mergedMainSHA (or driftedMain), but live main drifted ->
		// PromoteCarried revokes grant and pipeline opens a human relprom-* card.
		mergedMainSHA := fmt.Sprintf("%040x", 0xabc000+10)
		sg.recordQual(t, mergedMainSHA, hubstore.ReleaseQualPassed, 1)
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

		// 3) Approving the human card merges cleanly with HumanOverride: true.
		auth, err := sg.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
		if err != nil {
			t.Fatal(err)
		}
		if err := hubcloseout.CheckMerge(hubcloseout.MergeRequest{
			Number: 30, HeadSHA: rcRelSHA, BaseRef: "main", BaseSHA: mergedMainSHA,
			Title: "chore(main): release 0.16.0", HeadRef: "release-please--branches--main",
			PRLabels: []string{"autorelease: pending"}, HumanOverride: true,
			Plan: auth, ChecksState: "SUCCESS",
		}); err != nil {
			t.Fatalf("HumanOverride CheckMerge after single-gate invalidation = %v, want nil", err)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan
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

		// Even if a later qualification passes, PromoteCarried returns Authorized=false
		// and pipeline opens a human relprom-* card.
		auth, err := sg.c.PromoteCarried(ctx, hubstore.Repo{HubRepoID: repoID}, rcPlan, mergedMainSHA)
		if err != nil || auth.Authorized {
			t.Fatalf("PromoteCarried after RC failure = %+v, %v; want Authorized=false", auth, err)
		}
		planAuth, err := sg.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
		if err != nil {
			t.Fatal(err)
		}
		if planAuth.SingleGate || planAuth.SingleGateRevokedReason == "" {
			t.Fatalf("PlanAuthorization after RC failure = %+v, want SingleGate=false and RevokedReason set", planAuth)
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
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan
func TestSingleGateCASAndReadOnlyPlanAuthorizationAndPerStepDefault(t *testing.T) {
	const ctrlDoc = `{"items":[{"pr":10,"coupling":"none"}],"soakMinutes":15}`

	t.Run("CAS prevents latch from overwriting cancelled grant and PlanAuthorization is strictly read-only", func(t *testing.T) {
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

		// Revoke grant atomically via CAS (succeeded -> cancelled).
		if err := sg.st.TransitionReleaseStepStatus(ctx, runID+":grant", hubstore.ReleaseStepSucceeded, hubstore.ReleaseStepCancelled, planCards[0].ApprovalID, `{"grant":{"revoked_reason":"manual test revoke"}}`, sg.clk.now()); err != nil {
			t.Fatal(err)
		}
		// A subsequent latch attempt expecting succeeded must fail with ErrReleaseStepConflict.
		err = sg.st.TransitionReleaseStepStatus(ctx, runID+":grant", hubstore.ReleaseStepSucceeded, hubstore.ReleaseStepSucceeded, planCards[0].ApprovalID, `{"grant":{"approved_head_sha":"abc"}}`, sg.clk.now())
		if !errors.Is(err, hubstore.ErrReleaseStepConflict) {
			t.Fatalf("CAS latch over cancelled grant = %v, want ErrReleaseStepConflict", err)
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
		if auth.SingleGate || auth.SingleGateRevokedReason == "" {
			t.Fatalf("PlanAuthorization = %+v, want SingleGate=false and RevokedReason set", auth)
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

// Keep unused-import guard clean.
var _ = releasetrain.PlanRoleRelease
