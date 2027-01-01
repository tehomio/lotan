package hubserver

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

func enableReleasePipeline(hubstore.Repo) bool { return true }

const sampleMigrationsV9 = `package hubstore

type migration struct {
	version int
}

var migrations = []migration{
	{version: 1},
	{version: 2},
	{version: 3},
}
`

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Deterministic release-plan risk scoring and migration collision gate
// @spec-drift-reviewed: lotan-q1xvd.13
func TestReleasePlanCreateScoringCollisionsAndRBAC(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-repo", RoleSupervisor, actionRepo)
	otherSup := mint(t, st, "sup-other", RoleSupervisor, "org/other")

	// Patch candidate auto-admits into active state with no approval card.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-patch",
		"title": "fix(cli): typo in help",
		"changedFiles": ["internal/cli/help.go"],
		"items": ["#10"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST patch plan = %d %v, want 201", code, body)
	}
	if body["trainKind"] != releaseplan.TrainPatch || body["state"] != hubstore.ReleasePlanActive {
		t.Fatalf("patch plan = %v, want trainKind=patch state=active", body)
	}
	if body["planApprovalId"] != nil && body["planApprovalId"] != "" {
		t.Fatalf("patch plan should not open approval card: %v", body["planApprovalId"])
	}

	// Batchable candidate opens a release-plan-approve card.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-batch",
		"title": "feat(cli): add new flag",
		"changedFiles": ["internal/cli/flags.go"],
		"items": ["#11"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST batch plan = %d %v, want 201", code, body)
	}
	if body["trainKind"] != releaseplan.TrainBatchable || body["state"] != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("batch plan = %v, want batchable/awaiting_plan_approval", body)
	}
	wantApprID := releaseplan.PlanApprovalID(actionRepo, "plan-batch")
	if body["planApprovalId"] != wantApprID {
		t.Fatalf("planApprovalId = %v, want %s", body["planApprovalId"], wantApprID)
	}

	// Multi-candidate migration collision records solo + collisionError + rebaseOrder.
	migPayload := map[string]any{
		"planId":                "plan-collide",
		"mainMigrationVersions": []int{1, 2},
		"candidates": []map[string]any{
			{
				"ref":               "#21",
				"title":             "feat(store): add table a",
				"changedFiles":      []string{"internal/hubstore/migrations.go"},
				"migrationsContent": sampleMigrationsV9,
			},
			{
				"ref":               "#22",
				"title":             "feat(store): add table b",
				"changedFiles":      []string{"internal/hubstore/migrations.go"},
				"migrationsContent": sampleMigrationsV9,
			},
		},
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, jsonOf(t, migPayload))
	if code != http.StatusCreated {
		t.Fatalf("POST colliding plan = %d %v, want 201", code, body)
	}
	if body["trainKind"] != releaseplan.TrainSolo {
		t.Fatalf("colliding plan trainKind = %v, want solo", body["trainKind"])
	}
	if colErr, _ := body["collisionError"].(string); !strings.Contains(colErr, releaseplan.ReasonMigrationVersionCollision) {
		t.Fatalf("collisionError = %q, want %s", colErr, releaseplan.ReasonMigrationVersionCollision)
	}
	if rebase, _ := body["rebaseOrder"].([]any); len(rebase) != 2 {
		t.Fatalf("rebaseOrder = %v, want 2 entries", body["rebaseOrder"])
	}

	// GET list with state filter and GET single plan detail.
	code, listBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-plans?state=active", sup, "")
	if code != http.StatusOK {
		t.Fatalf("GET release-plans = %d %v", code, listBody)
	}
	plans, _ := listBody["plans"].([]any)
	if len(plans) != 1 {
		t.Fatalf("active plans count = %d, want 1 (%v)", len(plans), plans)
	}
	code, detail := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-plans/plan-batch", sup, "")
	if code != http.StatusOK || detail["planId"] != "plan-batch" {
		t.Fatalf("GET release-plan detail = %d %v", code, detail)
	}

	// Supervisor scoped to another repo is refused 403.
	code, _ = apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-plans", otherSup, "")
	if code != http.StatusForbidden {
		t.Fatalf("other-repo supervisor GET = %d, want 403", code)
	}

	// Repo-scoped supervisor can freeze a plan.
	code, frozen := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-patch/freeze", sup, `{"reason":"incident"}`)
	if code != http.StatusOK || frozen["state"] != hubstore.ReleasePlanFrozen {
		t.Fatalf("POST freeze = %d %v, want 200 frozen", code, frozen)
	}

	// Human-only routes (/promote and /waive) refuse RoleSupervisor with 403 + AuditDenied.
	promotePath := actionRepoURL + "/release-plans/plan-batch/promote"
	code, _ = apiJSON(t, http.MethodPost, base+promotePath, sup, `{}`)
	if code != http.StatusForbidden {
		t.Fatalf("supervisor POST /promote = %d, want 403", code)
	}
	waivePath := actionRepoURL + "/release-qualifications/q1/waive"
	code, _ = apiJSON(t, http.MethodPost, base+waivePath, sup, `{"reason":"urgent"}`)
	if code != http.StatusForbidden {
		t.Fatalf("supervisor POST /waive = %d, want 403", code)
	}
	rows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo))
	for _, wantTarget := range []string{
		http.MethodPost + " " + promotePath,
		http.MethodPost + " " + waivePath,
	} {
		if !hasAudit(rows, "api.request", AuditDenied, RoleSupervisor, wantTarget) {
			t.Fatalf("expected AuditDenied for supervisor on %q, got %v", wantTarget, rows)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Pre-release RC qualification gate before stable Release Please merge
// @spec-drift-reviewed: lotan-cxpa7.14
func TestReleaseQualificationCapsSupersedeAndAdminWaive(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-rc", RoleSupervisor, actionRepo)

	// Create a solo plan in active state to link qualifications to.
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID:                  "plan-solo",
		HubRepoID:               actionRepo,
		Archetype:               hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind:               hubstore.ReleaseTrainKindSolo,
		State:                   hubstore.ReleasePlanActive,
		RequiresPlanApproval:    true,
		RequiresPromoteApproval: true,
		MaxRCCycles:             2,
	}); err != nil {
		t.Fatal(err)
	}

	// Cap violations and waived-via-record are rejected 400.
	validSHA := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"layer1-over-20m", fmt.Sprintf(`{"headSha":%q,"status":"passed","layer1DurationMs":1200001}`, validSHA)},
		{"layer2-over-15m", fmt.Sprintf(`{"headSha":%q,"status":"passed","layer2DurationMs":900001}`, validSHA)},
		{"cycle-over-max", fmt.Sprintf(`{"planId":"plan-solo","headSha":%q,"status":"passed","cycle":3}`, validSHA)},
		{"waived-via-record", fmt.Sprintf(`{"headSha":%q,"status":"waived"}`, validSHA)},
	} {
		code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, tc.body)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: POST release-qualifications = %d %v, want 400", tc.name, code, resp)
		}
	}

	// Valid lotan.release.readiness/v1 passing attestation transitions solo plan to awaiting_promotion_approval.
	sha1 := "1111111111111111111111111111111111111111"
	attBody := map[string]any{
		"attestation": map[string]any{
			"schema":             releaseplan.ReadinessSchemaV1,
			"head_sha":           sha1,
			"rc_tag":             "v0.19.0-rc.1.1111111",
			"plan_id":            "plan-solo",
			"cycle":              1,
			"layer1":             "passed",
			"layer1_duration_ms": 60000,
			"layer2":             "passed",
			"layer2_duration_ms": 45000,
			"golden_tier_a":      "passed",
			"golden_tier_b":      "passed",
			"verdict":            "passed",
		},
	}
	code, qual1 := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, jsonOf(t, attBody))
	if code != http.StatusCreated || qual1["status"] != hubstore.ReleaseQualPassed {
		t.Fatalf("POST qual sha1 = %d %v, want 201 passed", code, qual1)
	}
	qual1ID, _ := qual1["qualId"].(string)

	plan, err := st.GetReleasePlan(ctx, "plan-solo")
	if err != nil {
		t.Fatal(err)
	}
	if plan.State != hubstore.ReleasePlanAwaitingPromotionApproval || plan.PromoteApprovalID == "" {
		t.Fatalf("plan after solo RC pass = %+v, want awaiting_promotion_approval with PromoteApprovalID", plan)
	}

	// Recording a new SHA supersedes sha1.
	sha2 := "2222222222222222222222222222222222222222"
	code, qual2 := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, fmt.Sprintf(
		`{"planId":"plan-solo","headSha":%q,"cycle":2,"status":"failed"}`, sha2))
	if code != http.StatusCreated || qual2["status"] != hubstore.ReleaseQualFailed {
		t.Fatalf("POST qual sha2 = %d %v, want 201 failed", code, qual2)
	}
	qual2ID, _ := qual2["qualId"].(string)

	// Plan transitions to needs_human on cycle == maxRcCycles failure.
	plan, _ = st.GetReleasePlan(ctx, "plan-solo")
	if plan.State != hubstore.ReleasePlanNeedsHuman {
		t.Fatalf("plan after cycle 2 failure = %s, want needs_human", plan.State)
	}

	// sha1 qualification is now superseded and cannot be waived.
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/"+qual1ID+"/waive", testToken, `{"reason":"try waive old"}`)
	if code != http.StatusConflict {
		t.Fatalf("waive superseded qual = %d, want 409", code)
	}

	// Waive requires non-empty reason and matching headSha.
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/"+qual2ID+"/waive", testToken, `{"reason":"   "}`)
	if code != http.StatusBadRequest {
		t.Fatalf("waive blank reason = %d, want 400", code)
	}
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/"+qual2ID+"/waive", testToken, fmt.Sprintf(`{"headSha":%q,"reason":"wrong sha"}`, sha1))
	if code != http.StatusConflict {
		t.Fatalf("waive mismatched sha = %d, want 409", code)
	}

	// Valid admin waiver succeeds and is visible via GET list.
	code, waived := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/"+qual2ID+"/waive", testToken, fmt.Sprintf(`{"headSha":%q,"reason":"flake verified"}`, sha2))
	if code != http.StatusOK || waived["status"] != hubstore.ReleaseQualWaived || waived["waiverRole"] != releaseplan.WaiverRoleAdmin {
		t.Fatalf("admin waive = %d %v, want 200 waived/admin", code, waived)
	}

	code, listBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-qualifications?head_sha="+sha2+"&status=waived", sup, "")
	if code != http.StatusOK {
		t.Fatalf("GET quals = %d %v", code, listBody)
	}
	if quals, _ := listBody["qualifications"].([]any); len(quals) != 1 {
		t.Fatalf("waived quals for sha2 = %v, want 1", quals)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Risk-tiered release approval cards and human-only promotion or waiver
func TestReleaseApprovalDecidePreChecksFailClosed(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})

	// 1. release-plan-approve fails closed on collision and release_hold, leaving card pending.
	planID := "plan-approve-test"
	apprID := releaseplan.PlanApprovalID(actionRepo, planID)
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID:               planID,
		HubRepoID:            actionRepo,
		Archetype:            hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind:            hubstore.ReleaseTrainKindBatchable,
		State:                hubstore.ReleasePlanAwaitingPlanApproval,
		CollisionError:       "migration-version-collision: v9 duplicate",
		RequiresPlanApproval: true,
		PlanApprovalID:       apprID,
	}); err != nil {
		t.Fatal(err)
	}
	details, _ := json.Marshal(releaseplan.PlanApprovalDetails{
		Repo: actionRepo, PlanID: planID, TrainKind: releaseplan.TrainBatchable, RiskScore: 25,
	})
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: apprID, HubRepoID: actionRepo, Kind: releaseplan.PlanApproveKind,
		TargetRef: planID, Summary: "approve plan", DetailsJSON: string(details),
	}); err != nil {
		t.Fatal(err)
	}

	code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+apprID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonMigrationVersionCollision {
		t.Fatalf("approve colliding plan = %d %v, want 409 migration-version-collision", code, body)
	}
	if a, _ := st.GetApproval(ctx, apprID); a.Status != hubstore.ApprovalPending {
		t.Fatalf("approval status after 409 = %s, want pending", a.Status)
	}

	// Clear collision, set release_hold -> still 409 and card stays pending.
	p, _ := st.GetReleasePlan(ctx, planID)
	p.CollisionError = ""
	if err := st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, ReleaseHold: true, HoldReason: "freeze"}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+apprID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("approve plan under release_hold = %d %v, want 409 release-train-blocked", code, body)
	}
	if a, _ := st.GetApproval(ctx, apprID); a.Status != hubstore.ApprovalPending {
		t.Fatalf("approval status after hold 409 = %s, want pending", a.Status)
	}

	// Clear release_hold -> approve succeeds, transitions plan to active, opens accepting-capabilities.
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, ReleaseHold: false}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+apprID+"/decide", testToken, `{"decision":"approve","note":"ship it"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved {
		t.Fatalf("approve clean plan = %d %v, want 200 approved", code, body)
	}
	if p, _ = st.GetReleasePlan(ctx, planID); p.State != hubstore.ReleasePlanActive {
		t.Fatalf("plan state after approve = %s, want active", p.State)
	}
	if rt, _ := st.GetReleaseTrain(ctx, actionRepo); rt.Mode != hubstore.ModeAcceptingCapabilities {
		t.Fatalf("release train mode after plan approve = %s, want accepting-capabilities", rt.Mode)
	}

	// 2. release-promote fails closed without passing attestation, leaving card pending.
	headSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	promID := releaseplan.PromoteApprovalID(actionRepo, planID, headSHA)
	p, _ = st.GetReleasePlan(ctx, planID)
	prevState := p.State
	p.State = hubstore.ReleasePlanAwaitingPromotionApproval
	p.PromoteApprovalID = promID
	if err := st.UpdateReleasePlanIfState(ctx, p, prevState); err != nil {
		t.Fatal(err)
	}
	promDetails, _ := json.Marshal(releaseplan.PromoteApprovalDetails{
		Repo: actionRepo, PlanID: planID, HeadSHA: headSHA, TrainKind: releaseplan.TrainSolo,
	})
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: promID, HubRepoID: actionRepo, Kind: releaseplan.PromoteKind,
		TargetRef: planID, Summary: "promote plan", DetailsJSON: string(promDetails),
	}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+promID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonRCQualificationRequired {
		t.Fatalf("approve promote without attestation = %d %v, want 409 rc-qualification-required", code, body)
	}
	if a, _ := st.GetApproval(ctx, promID); a.Status != hubstore.ApprovalPending {
		t.Fatalf("promote approval status after 409 = %s, want pending", a.Status)
	}

	// Record passing attestation for headSHA -> approve succeeds and plan transitions to promoting.
	if _, err := st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		HubRepoID: actionRepo, PlanID: planID, HeadSHA: headSHA, Cycle: 1, Status: hubstore.ReleaseQualPassed,
	}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+promID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved {
		t.Fatalf("approve promote with attestation = %d %v, want 200 approved", code, body)
	}
	if p, _ = st.GetReleasePlan(ctx, planID); p.State != hubstore.ReleasePlanPromoting {
		t.Fatalf("plan state after promote approve = %s, want promoting", p.State)
	}
}

func TestPRMergeReleasePlanAndReadinessGates(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	// Open capability window so release-train mode itself allows capability PRs.
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities,
	}); err != nil {
		t.Fatal(err)
	}

	shaCap := "cccccccccccccccccccccccccccccccccccccccc"
	shaRP := "dddddddddddddddddddddddddddddddddddddddd"
	forge := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 100, Title: "feat(other): unrelated capability", HeadRef: "feat/other", HeadSHA: shaCap, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
			{Number: 101, Title: "feat(solo): planned capability", HeadRef: "feat/solo", HeadSHA: shaCap, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
			{Number: 200, Title: "chore(main): release 0.19.0", HeadRef: "release-please--branches--main", HeadSHA: shaRP, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		},
	}
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		PullRequests:           forge,
		ReleasePipelineEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup-merge", RoleSupervisor, actionRepo)

	// Active solo plan allowing only #101.
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID:                  "plan-active-solo",
		HubRepoID:               actionRepo,
		Archetype:               hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind:               hubstore.ReleaseTrainKindSolo,
		State:                   hubstore.ReleasePlanActive,
		ItemsJSON:               `["#101"]`,
		RequiresPromoteApproval: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Unplanned capability PR #100 is refused with 409 release-plan-blocked.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/100/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaCap))
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonReleasePlanBlocked {
		t.Fatalf("merge unplanned PR #100 = %d %v, want 409 release-plan-blocked", code, body)
	}

	// Planned PR #101 is allowed!
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/101/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaCap))
	if code != http.StatusOK || body["merged"] != true {
		t.Fatalf("merge planned PR #101 = %d %v, want 200 merged", code, body)
	}

	// Collision on plan blocks with 409 migration-version-collision.
	p, _ := st.GetReleasePlan(ctx, "plan-active-solo")
	p.CollisionError = "migration-version-collision: v9"
	if err := st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/101/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaCap))
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonMigrationVersionCollision {
		t.Fatalf("merge under collision = %d %v, want 409 migration-version-collision", code, body)
	}
	p.CollisionError = ""
	if err := st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}

	// Release Please PR #200 without qualification -> 409 rc-qualification-required.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaRP))
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonRCQualificationRequired {
		t.Fatalf("merge unattested RP PR #200 = %d %v, want 409 rc-qualification-required", code, body)
	}

	// Record passing qualification for shaRP -> solo plan still needs promotion approval -> 409 release-promote-approval-required.
	if _, err := st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		HubRepoID: actionRepo, PlanID: "plan-active-solo", HeadSHA: shaRP, Cycle: 1, Status: hubstore.ReleaseQualPassed,
	}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaRP))
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonReleasePromoteApprovalRequired {
		t.Fatalf("merge attested solo RP PR #200 before promote = %d %v, want 409 release-promote-approval-required", code, body)
	}

	// Admin promotes the plan at shaRP -> Release Please PR #200 merges!
	code, promBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-active-solo/promote", testToken, fmt.Sprintf(`{"headSha":%q}`, shaRP))
	if code != http.StatusOK || promBody["state"] != hubstore.ReleasePlanPromoting {
		t.Fatalf("POST /promote = %d %v, want 200 promoting", code, promBody)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaRP))
	if code != http.StatusOK || body["merged"] != true {
		t.Fatalf("merge promoted RP PR #200 = %d %v, want 200 merged", code, body)
	}

	// Existing release_hold still returns 409 release-train-blocked.
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities, ReleaseHold: true, HoldReason: "manual hold",
	}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/101/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaCap))
	if code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("merge under release_hold = %d %v, want 409 release-train-blocked", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Ringed post-release promotion and automatic train freeze on soak failure
// @spec-drift-reviewed: lotan-cxpa7.14
func TestReleasePromotionSoakResultAndSSE(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities,
	}); err != nil {
		t.Fatal(err)
	}

	var callbackCalled bool
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		ReleasePipelineEnabled: enableReleasePipeline,
		OnReleaseSoakFailure: func(_ context.Context, _ hubstore.Repo, _ hubstore.ReleasePromotion, _ string) (ReleaseSoakFailureResult, error) {
			callbackCalled = true
			return ReleaseSoakFailureResult{Status: hubstore.ReleasePromoRolledBack, FixBeadID: "lotan-fix1"}, nil
		},
	})
	sup := mint(t, st, "sup-soak", RoleSupervisor, actionRepo)

	// Open SSE stream to observe release-pipeline and release-train events.
	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, base+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	eventsCh := make(chan string, 32)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if name, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				eventsCh <- name
			}
		}
	}()
	waitEvent := func(want string) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-eventsCh:
				if ev == want {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for SSE event %q", want)
			}
		}
	}
	waitEvent("hub") // initial snapshot received

	// Seed a soaking plan + Ring 1 promotion for healthy test, and a queued plan for failure freeze test.
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-soak-ok", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanSoaking,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-queued", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanActive,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-1", HubRepoID: actionRepo, PlanID: "plan-soak-ok",
		ReleaseTag: "v0.19.0", CommitSHA: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-2", HubRepoID: actionRepo, PlanID: "plan-queued",
		ReleaseTag: "v0.20.0", CommitSHA: "ffffffffffffffffffffffffffffffffffffffff",
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
	}); err != nil {
		t.Fatal(err)
	}

	// Healthy Ring 1 soak opens Ring 2 and transitions plan-soak-ok to released.
	code, okBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-1/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusOK {
		t.Fatalf("POST soak healthy = %d %v", code, okBody)
	}
	if ring2, _ := okBody["ring2"].(map[string]any); ring2["ring"] != hubstore.ReleaseRing2Fleet || ring2["status"] != hubstore.ReleasePromoPending {
		t.Fatalf("ring2 = %v, want ring2_fleet/pending", okBody["ring2"])
	}
	if p, _ := st.GetReleasePlan(ctx, "plan-soak-ok"); p.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan-soak-ok state = %s, want released", p.State)
	}
	waitEvent(string(ChangeReleasePipeline))

	// GET promotions filter.
	code, listBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-promotions?ring=ring2_fleet", sup, "")
	if code != http.StatusOK {
		t.Fatalf("GET promotions = %d %v", code, listBody)
	}
	if promos, _ := listBody["promotions"].([]any); len(promos) != 1 {
		t.Fatalf("ring2 promotions = %v, want 1", promos)
	}

	// Failed Ring 1 soak engages release_hold + patch-only, freezes queued plan, runs callback, and emits SSE.
	code, failBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-2/soak-result", sup, `{"result":"failed","reason":"5xx spike"}`)
	if code != http.StatusOK {
		t.Fatalf("POST soak failed = %d %v", code, failBody)
	}
	if !callbackCalled {
		t.Fatal("expected OnReleaseSoakFailure callback to be invoked")
	}
	if failBody["releaseHold"] != true || failBody["mode"] != hubstore.ModePatchOnly || failBody["fixBeadId"] != "lotan-fix1" {
		t.Fatalf("soak failure response = %v", failBody)
	}
	if rt, _ := st.GetReleaseTrain(ctx, actionRepo); !rt.ReleaseHold || rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train after soak failure = %+v, want release_hold=true mode=patch-only", rt)
	}
	if p, _ := st.GetReleasePlan(ctx, "plan-queued"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan-queued state after soak failure = %s, want frozen", p.State)
	}
	waitEvent(string(ChangeReleaseTrain))
}

func TestReleasePromoteApprovalRefusesNonAwaitingPlanStates(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-prom-state", RoleSupervisor, actionRepo)

	// Create a solo plan, approve it, and record a passing qualification to open release-promote.
	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-solo-frozen",
		"title": "feat(auth): rotate keys",
		"changedFiles": ["internal/hubserver/auth.go"],
		"items": ["#50"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST solo plan = %d %v, want 201", code, created)
	}
	planApprID, _ := created["planApprovalId"].(string)
	code, _ = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+planApprID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusOK {
		t.Fatalf("approve plan card = %d, want 200", code)
	}

	sha1 := "1111111111111111111111111111111111111111"
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, fmt.Sprintf(
		`{"planId":"plan-solo-frozen","headSha":%q,"status":"passed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST qual = %d, want 201", code)
	}
	plan, err := st.GetReleasePlan(ctx, "plan-solo-frozen")
	if err != nil || plan.State != hubstore.ReleasePlanAwaitingPromotionApproval || plan.PromoteApprovalID == "" {
		t.Fatalf("plan after qual = %+v (err=%v), want awaiting_promotion_approval with promoteApprovalId", plan, err)
	}
	promID := plan.PromoteApprovalID

	// Freeze the plan, then try to approve the release-promote card -> 409 invalid-plan-state.
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-solo-frozen/freeze", sup, `{"reason":"incident"}`)
	if code != http.StatusOK {
		t.Fatalf("POST freeze = %d, want 200", code)
	}
	code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+promID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != "invalid-plan-state" {
		t.Fatalf("approve promote on frozen plan = %d %v, want 409 invalid-plan-state", code, body)
	}
	if a, _ := st.GetApproval(ctx, promID); a.Status != hubstore.ApprovalPending {
		t.Fatalf("promote card status after frozen 409 = %s, want pending", a.Status)
	}
	if p, _ := st.GetReleasePlan(ctx, "plan-solo-frozen"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan state after frozen 409 = %s, want frozen", p.State)
	}

	// Cancelled plan with pending promote card -> 409 invalid-plan-state, card stays pending.
	p, _ := st.GetReleasePlan(ctx, "plan-solo-frozen")
	prevState := p.State
	p.State = hubstore.ReleasePlanCancelled
	if err := st.UpdateReleasePlanIfState(ctx, p, prevState); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+promID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != "invalid-plan-state" {
		t.Fatalf("approve promote on cancelled plan = %d %v, want 409 invalid-plan-state", code, body)
	}
	if a, _ := st.GetApproval(ctx, promID); a.Status != hubstore.ApprovalPending {
		t.Fatalf("promote card status after cancelled 409 = %s, want pending", a.Status)
	}
	if p, _ = st.GetReleasePlan(ctx, "plan-solo-frozen"); p.State != hubstore.ReleasePlanCancelled {
		t.Fatalf("plan state after cancelled 409 = %s, want cancelled", p.State)
	}
}

func TestReleasePlanPromoteRefusesUnapprovedPlanStates(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-prom-unapproved", RoleSupervisor, actionRepo)

	// Batchable plan awaiting plan approval cannot be promoted even with a passing qualification.
	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-unapproved",
		"title": "feat(cli): new flag",
		"changedFiles": ["internal/cli/flags.go"],
		"items": ["#60"]
	}`)
	if code != http.StatusCreated || created["state"] != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("POST batchable plan = %d %v, want 201 awaiting_plan_approval", code, created)
	}
	planApprID, _ := created["planApprovalId"].(string)
	sha1 := "3333333333333333333333333333333333333333"
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, fmt.Sprintf(
		`{"planId":"plan-unapproved","headSha":%q,"status":"passed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST qual = %d, want 201", code)
	}

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-unapproved/promote", testToken, fmt.Sprintf(`{"headSha":%q}`, sha1))
	if code != http.StatusConflict || body["error"] != "invalid-plan-state" {
		t.Fatalf("POST /promote on awaiting_plan_approval = %d %v, want 409 invalid-plan-state", code, body)
	}
	if p, _ := st.GetReleasePlan(ctx, "plan-unapproved"); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("plan state after refused promote = %s, want awaiting_plan_approval", p.State)
	}
	if a, _ := st.GetApproval(ctx, planApprID); a.Status != hubstore.ApprovalPending {
		t.Fatalf("plan approval card status = %s, want pending", a.Status)
	}

	// Draft and soaking plans are also refused with 409 invalid-plan-state.
	for _, stVal := range []string{hubstore.ReleasePlanDraft, hubstore.ReleasePlanSoaking} {
		p, _ := st.GetReleasePlan(ctx, "plan-unapproved")
		prevState := p.State
		p.State = stVal
		if err := st.UpdateReleasePlanIfState(ctx, p, prevState); err != nil {
			t.Fatal(err)
		}
		code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-unapproved/promote", testToken, fmt.Sprintf(`{"headSha":%q}`, sha1))
		if code != http.StatusConflict || body["error"] != "invalid-plan-state" {
			t.Fatalf("POST /promote on %s = %d %v, want 409 invalid-plan-state", stVal, code, body)
		}
	}
}

func TestReleasePlanCreateConflictLeavesNoOrphanApprovalCard(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-dup", RoleSupervisor, actionRepo)

	// Create a patch plan (no approval card).
	code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-dup",
		"title": "fix(cli): typo",
		"changedFiles": ["internal/cli/help.go"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST initial plan = %d, want 201", code)
	}

	// Conflicting create of a solo plan with the same planId must return 409 without creating an approval card.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-dup",
		"title": "feat(auth): conflicting solo",
		"changedFiles": ["internal/hubserver/auth.go"]
	}`)
	if code != http.StatusConflict || body["error"] != "release-plan-exists" {
		t.Fatalf("POST conflicting plan = %d %v, want 409 release-plan-exists", code, body)
	}
	apprID := releaseplan.PlanApprovalID(actionRepo, "plan-dup")
	if a, err := st.GetApproval(ctx, apprID); err == nil {
		t.Fatalf("expected no orphan approval card on create conflict, got %+v", a)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePipelineGatedActionsEnforceReleaseOwner(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Now: getNow, ReleasePipelineEnabled: enableReleasePipeline})

	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)
	supTok := mint(t, st, "sup-pipe", RoleSupervisor, actionRepo)

	hasConflictAudit := func(action, target, actorName, wantOwner string) bool {
		t.Helper()
		for _, r := range auditRows(t, base, testToken, "action="+url.QueryEscape(action)) {
			if r["target"] == target && r["actorName"] == actorName && r["outcome"] == AuditOK {
				d, _ := r["detail"].(map[string]any)
				if d["ownerConflict"] == true && d["ownerName"] == wantOwner {
					return true
				}
			}
		}
		return false
	}
	hasDeniedOwnerAudit := func(action, target, actorName, wantOwner string) bool {
		t.Helper()
		for _, r := range auditRows(t, base, testToken, "action="+url.QueryEscape(action)) {
			if r["target"] == target && r["actorName"] == actorName && r["outcome"] == AuditDenied {
				d, _ := r["detail"].(map[string]any)
				if d["ownerName"] == wantOwner {
					return true
				}
			}
		}
		return false
	}
	hasAnyConflictAudit := func(action, target string) bool {
		t.Helper()
		for _, r := range auditRows(t, base, testToken, "action="+url.QueryEscape(action)) {
			if r["target"] == target {
				d, _ := r["detail"].(map[string]any)
				if d["ownerConflict"] != nil {
					return true
				}
			}
		}
		return false
	}

	// Aaron takes ownership of the release.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"manual cut"}`); code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %v", code, body)
	}

	// 1. POST /release-plans: supervisor -> 409 release-owned-by-other (audited denied, no side effect);
	// non-owner admin & supervisor-on-admin-token-file -> 201 + warning + ownerConflict audit;
	// owner -> 201 + no warning + touches lastActiveAt.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", supTok, `{
		"planId": "plan-sup-denied",
		"title": "feat(cli): blocked",
		"changedFiles": ["internal/cli/flags.go"]
	}`)
	if code != http.StatusConflict || body["error"] != codeReleaseOwnedByOther {
		t.Fatalf("supervisor POST release-plans = %d %v, want 409 %s", code, body, codeReleaseOwnedByOther)
	}
	if _, err := st.GetReleasePlan(ctx, "plan-sup-denied"); err == nil {
		t.Fatal("denied supervisor POST release-plans created a plan")
	}
	if _, err := st.GetApproval(ctx, releaseplan.PlanApprovalID(actionRepo, "plan-sup-denied")); err == nil {
		t.Fatal("denied supervisor POST release-plans created an approval card")
	}
	if !hasDeniedOwnerAudit(actionReleasePlanCreate, "plan-sup-denied", "sup-pipe", "aaron") {
		t.Fatal("missing denied release_plan.create audit row with ownerName=aaron")
	}

	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", bobTok, `{
		"planId": "plan-bob",
		"title": "feat(cli): bob plan",
		"changedFiles": ["internal/cli/flags.go"]
	}`)
	if code != http.StatusCreated || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob POST release-plans = %d %v, want 201 with warning", code, body)
	}
	if !hasConflictAudit(actionReleasePlanCreate, "plan-bob", "bob", "aaron") {
		t.Fatal("missing ownerConflict audit for bob POST release-plans")
	}

	code, body = apiJSONWithHeaders(t, http.MethodPost, base+actionRepoURL+"/release-plans", `{
		"planId": "plan-sup-file",
		"title": "fix(cli): typo",
		"changedFiles": ["internal/cli/help.go"]
	}`, map[string]string{
		"Authorization":  "Bearer " + testToken,
		HeaderLotanActor: "supervisor/sup-1",
	})
	if code != http.StatusCreated || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("admin-token-file supervisor POST release-plans = %d %v, want 201 with warning", code, body)
	}
	if !hasConflictAudit(actionReleasePlanCreate, "plan-sup-file", ActorAdminTokenFile, "aaron") {
		t.Fatal("missing ownerConflict audit for admin-token-file POST release-plans")
	}

	advance(5 * time.Minute)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", aaronTok, `{
		"planId": "plan-owner",
		"title": "feat(auth): owner solo",
		"changedFiles": ["internal/hubserver/auth.go"]
	}`)
	if code != http.StatusCreated || body["warnings"] != nil {
		t.Fatalf("owner POST release-plans = %d %v, want 201 with no warnings", code, body)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after plan create = %+v, %v; want %v", rec, err, getNow())
	}

	// 2. release-plan-approve approval decide: bob approve warned, owner approve clean + touches, bob reject unwarned.
	bobPlanAppr := releaseplan.PlanApprovalID(actionRepo, "plan-bob")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+bobPlanAppr+"/decide", bobTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob approve release-plan-approve = %d %v, want 200 with warning", code, body)
	}
	if !hasConflictAudit(actionApprovalDecide, bobPlanAppr, "bob", "aaron") {
		t.Fatal("missing ownerConflict audit for bob approve release-plan-approve")
	}

	advance(5 * time.Minute)
	ownerPlanAppr := releaseplan.PlanApprovalID(actionRepo, "plan-owner")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+ownerPlanAppr+"/decide", aaronTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || body["warnings"] != nil {
		t.Fatalf("owner approve release-plan-approve = %d %v, want 200 with no warnings", code, body)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after plan approve = %+v, %v; want %v", rec, err, getNow())
	}

	// Rejecting a release-plan-approve card is not owner-gated.
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", aaronTok, `{
		"planId": "plan-reject-me",
		"title": "feat(cli): rejectable",
		"changedFiles": ["internal/cli/flags.go"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST rejectable plan = %d", code)
	}
	rejPlanAppr := releaseplan.PlanApprovalID(actionRepo, "plan-reject-me")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+rejPlanAppr+"/decide", bobTok, `{"decision":"reject","note":"nope"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalRejected || body["warnings"] != nil {
		t.Fatalf("bob reject release-plan-approve = %d %v, want 200 rejected with no warnings", code, body)
	}
	if hasAnyConflictAudit(actionApprovalDecide, rejPlanAppr) {
		t.Fatal("reject release-plan-approve should not record ownerConflict")
	}

	// 3 & 4. POST /release-qualifications/{qualId}/waive and /release-plans/{planId}/promote (humanOnlyRoute):
	// supervisor -> 403; bob -> 200 + warning + ownerConflict audit; owner -> 200 + no warning + touches.
	shaA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	code, q1 := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"qualId":"qual-bob","planId":"plan-bob","headSha":%q,"status":"failed"}`, shaA))
	if code != http.StatusCreated {
		t.Fatalf("POST qual-bob = %d %v", code, q1)
	}
	if code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/qual-bob/waive", supTok, `{"reason":"sup try"}`); code != http.StatusForbidden {
		t.Fatalf("supervisor waive = %d, want 403", code)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/qual-bob/waive", bobTok, `{"reason":"bob waive"}`)
	if code != http.StatusOK || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob waive = %d %v, want 200 with warning", code, body)
	}
	if !hasConflictAudit(actionReleaseQualWaive, "qual-bob", "bob", "aaron") {
		t.Fatal("missing ownerConflict audit for bob waive")
	}

	if code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-bob/promote", supTok, fmt.Sprintf(`{"headSha":%q}`, shaA)); code != http.StatusForbidden {
		t.Fatalf("supervisor promote = %d, want 403", code)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-bob/promote", bobTok, fmt.Sprintf(`{"headSha":%q}`, shaA))
	if code != http.StatusOK || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob promote = %d %v, want 200 with warning", code, body)
	}
	if !hasConflictAudit(actionReleasePlanPromote, "plan-bob", "bob", "aaron") {
		t.Fatal("missing ownerConflict audit for bob promote")
	}

	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"qualId":"qual-owner","planId":"plan-owner","headSha":%q,"status":"failed"}`, shaB))
	if code != http.StatusCreated {
		t.Fatalf("POST qual-owner = %d", code)
	}
	advance(5 * time.Minute)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/qual-owner/waive", aaronTok, `{"reason":"owner waive"}`)
	if code != http.StatusOK || body["warnings"] != nil {
		t.Fatalf("owner waive = %d %v, want 200 with no warnings", code, body)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after waive = %+v, %v; want %v", rec, err, getNow())
	}

	advance(5 * time.Minute)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-owner/promote", aaronTok, fmt.Sprintf(`{"headSha":%q}`, shaB))
	if code != http.StatusOK || body["warnings"] != nil {
		t.Fatalf("owner promote = %d %v, want 200 with no warnings", code, body)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after promote = %+v, %v; want %v", rec, err, getNow())
	}

	// 5. release-promote approval decide: bob approve warned, owner approve touches, bob reject unwarned.
	seedPromoteCard := func(planID, sha string) string {
		t.Helper()
		_, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: planID, HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindSolo, State: hubstore.ReleasePlanActive,
			RequiresPromoteApproval: true, MaxRCCycles: 2, CreatedBy: "aaron", CreatedAt: getNow(), UpdatedAt: getNow(),
		})
		if err != nil {
			t.Fatal(err)
		}
		c, b := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
			`{"planId":%q,"headSha":%q,"status":"passed"}`, planID, sha))
		if c != http.StatusCreated {
			t.Fatalf("seed qual %s = %d %v", planID, c, b)
		}
		return releaseplan.PromoteApprovalID(actionRepo, planID, sha)
	}
	promApprBob := seedPromoteCard("plan-prom-bob", "cccccccccccccccccccccccccccccccccccccccc")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+promApprBob+"/decide", bobTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob approve release-promote = %d %v, want 200 with warning", code, body)
	}
	if !hasConflictAudit(actionApprovalDecide, promApprBob, "bob", "aaron") {
		t.Fatal("missing ownerConflict audit for bob approve release-promote")
	}

	advance(5 * time.Minute)
	promApprOwner := seedPromoteCard("plan-prom-owner", "dddddddddddddddddddddddddddddddddddddddd")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+promApprOwner+"/decide", aaronTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || body["warnings"] != nil {
		t.Fatalf("owner approve release-promote = %d %v, want 200 with no warnings", code, body)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after promote approve = %+v, %v; want %v", rec, err, getNow())
	}

	promApprRej := seedPromoteCard("plan-prom-rej", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+promApprRej+"/decide", bobTok, `{"decision":"reject","note":"wait"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalRejected || body["warnings"] != nil {
		t.Fatalf("bob reject release-promote = %d %v, want 200 rejected with no warnings", code, body)
	}
	if hasAnyConflictAudit(actionApprovalDecide, promApprRej) {
		t.Fatal("reject release-promote should not record ownerConflict")
	}

	// 6. POST /release-promotions/{promoId}/soak-result with result=healthy:
	// supervisor -> 409 release-owned-by-other (no side effect); bob -> 200 + warning; owner -> 200 + touches.
	seedPromo := func(id string) {
		t.Helper()
		if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: id, HubRepoID: actionRepo, ReleaseTag: "v1.0.0", CommitSHA: shaA,
			Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
			StartedAt: getNow(), UpdatedAt: getNow(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	seedPromo("promo-sup")
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-sup/soak-result", supTok, `{"result":"healthy"}`)
	if code != http.StatusConflict || body["error"] != codeReleaseOwnedByOther {
		t.Fatalf("supervisor soak-result healthy = %d %v, want 409 %s", code, body, codeReleaseOwnedByOther)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-sup"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promo-sup mutated on 409: %+v, %v", p, err)
	}
	if _, err := st.GetReleasePromotion(ctx, "promo-sup-ring2"); err == nil {
		t.Fatal("denied supervisor soak-result healthy created ring2 promotion")
	}
	if !hasDeniedOwnerAudit(actionReleasePromoSoak, "promo-sup", "sup-pipe", "aaron") {
		t.Fatal("missing denied release_promo.soak audit row with ownerName=aaron")
	}

	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-sup/soak-result", bobTok, `{"result":"healthy"}`)
	if code != http.StatusOK || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob soak-result healthy = %d %v, want 200 with warning", code, body)
	}
	if !hasConflictAudit(actionReleasePromoSoak, "promo-sup", "bob", "aaron") {
		t.Fatal("missing ownerConflict audit for bob soak-result healthy")
	}

	seedPromo("promo-owner")
	advance(5 * time.Minute)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-owner/soak-result", aaronTok, `{"result":"healthy"}`)
	if code != http.StatusOK || body["warnings"] != nil {
		t.Fatalf("owner soak-result healthy = %d %v, want 200 with no warnings", code, body)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after soak healthy = %+v, %v; want %v", rec, err, getNow())
	}

	// 7. All 4 GET routes remain ungated for supervisor and admins while owned.
	for _, path := range []string{
		actionRepoURL + "/release-plans",
		actionRepoURL + "/release-plans/plan-owner",
		actionRepoURL + "/release-qualifications",
		actionRepoURL + "/release-promotions",
	} {
		for _, tok := range []string{supTok, bobTok, aaronTok} {
			if code, body := apiJSON(t, http.MethodGet, base+path, tok, ""); code != http.StatusOK {
				t.Fatalf("GET %s = %d %v, want 200", path, code, body)
			}
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePlanFreezeAllowedForSupervisorWithOwnerAuditAndWake(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, Now: getNow, ReleasePipelineEnabled: enableReleasePipeline})

	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)
	supTok := mint(t, st, "sup-freeze", RoleSupervisor, actionRepo)

	// Connect a fake supervisor stream to observe wakes.
	hubSup, closeSup, err := dialAs(base, supTok)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSup()
	sup := newFakeSupervisor(t, srv, hubSup, &hubpb.SupervisorHello{SupervisorId: "sup-freeze-1", Host: "box"}, ackAll)

	// Aaron takes ownership (drain the release-owner-changed wake).
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"cutting"}`); code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %v", code, body)
	}
	select {
	case <-sup.commands:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out draining release-owner-changed wake")
	}

	seedActivePlan := func(id string) {
		t.Helper()
		if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: id, HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanActive,
			WaitingReason: "waiting: release owned by aaron",
			MaxRCCycles:   2, CreatedBy: "aaron", CreatedAt: getNow(), UpdatedAt: getNow(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Supervisor freeze is NOT refused: 200, audited with ownerName=aaron, wakes owner's side.
	seedActivePlan("plan-sup-freeze")
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-sup-freeze/freeze", supTok, `{"reason":"canary error spike"}`)
	if code != http.StatusOK || body["state"] != hubstore.ReleasePlanFrozen || body["waitingReason"] != nil || body["warnings"] != nil {
		t.Fatalf("supervisor freeze = %d %v, want 200 frozen with no waitingReason and no warnings", code, body)
	}
	if p, err := st.GetReleasePlan(ctx, "plan-sup-freeze"); err != nil || p.WaitingReason != "" {
		t.Fatalf("stored frozen plan waitingReason = %q, %v; want empty", p.WaitingReason, err)
	}
	select {
	case cmd := <-sup.commands:
		w := cmd.GetWake()
		if w == nil || w.GetFlow() != WakeFlowReleaseOwner || w.GetKind() != WakeKindReleasePlanFrozen || w.GetTarget() != "plan-sup-freeze" {
			t.Fatalf("freeze wake = %v, want flow=%s kind=%s target=plan-sup-freeze", w, WakeFlowReleaseOwner, WakeKindReleasePlanFrozen)
		}
		var details map[string]any
		if err := json.Unmarshal([]byte(w.GetDetailsJson()), &details); err != nil {
			t.Fatalf("freeze wake details json: %v", err)
		}
		if details["ownerName"] != "aaron" || details["frozenBy"] != "sup-freeze" || details["severity"] != string(supervisorflows.WakeActionable) {
			t.Fatalf("freeze wake details = %v", details)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for release-plan-frozen wake on supervisor freeze")
	}
	foundSupAudit := false
	for _, r := range auditRows(t, base, testToken, "action="+url.QueryEscape(actionReleasePlanFreeze)) {
		if r["target"] == "plan-sup-freeze" && r["actorName"] == "sup-freeze" && r["outcome"] == AuditOK {
			d, _ := r["detail"].(map[string]any)
			if d["ownerName"] == "aaron" {
				foundSupAudit = true
			}
		}
	}
	if !foundSupAudit {
		t.Fatal("missing release_plan.freeze audit row with ownerName=aaron for supervisor")
	}

	// 2. Non-owner admin freeze: 200, warned, ownerConflict audit, wake delivered.
	seedActivePlan("plan-bob-freeze")
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-bob-freeze/freeze", bobTok, `{"reason":"ops stop"}`)
	if code != http.StatusOK || body["state"] != hubstore.ReleasePlanFrozen || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob freeze = %d %v, want 200 frozen with warning", code, body)
	}
	select {
	case cmd := <-sup.commands:
		if w := cmd.GetWake(); w == nil || w.GetKind() != WakeKindReleasePlanFrozen || w.GetTarget() != "plan-bob-freeze" {
			t.Fatalf("bob freeze wake = %v", w)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for release-plan-frozen wake on bob freeze")
	}
	foundBobAudit := false
	for _, r := range auditRows(t, base, testToken, "action="+url.QueryEscape(actionReleasePlanFreeze)) {
		if r["target"] == "plan-bob-freeze" && r["actorName"] == "bob" && r["outcome"] == AuditOK {
			d, _ := r["detail"].(map[string]any)
			if d["ownerConflict"] == true && d["ownerName"] == "aaron" {
				foundBobAudit = true
			}
		}
	}
	if !foundBobAudit {
		t.Fatal("missing release_plan.freeze ownerConflict audit row for bob")
	}

	// 3. Owner admin freeze: 200, no warning, touches lastActiveAt, no wake.
	seedActivePlan("plan-owner-freeze")
	advance(10 * time.Minute)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-owner-freeze/freeze", aaronTok, `{"reason":"owner pause"}`)
	if code != http.StatusOK || body["state"] != hubstore.ReleasePlanFrozen || body["warnings"] != nil {
		t.Fatalf("owner freeze = %d %v, want 200 frozen with no warnings", code, body)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after freeze = %+v, %v; want %v", rec, err, getNow())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleaseQualificationRecordedUngatedButSuppressesAutoAdvanceWhileOwned(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})

	aaronTok := mint(t, st, "aaron", RoleAdmin)
	supTok := mint(t, st, "sup-qual", RoleSupervisor, actionRepo)

	// Create an active patch plan (RequiresPromoteApproval == false) before taking ownership.
	code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", supTok, `{
		"planId": "plan-patch-owned",
		"title": "fix(cli): small patch",
		"changedFiles": ["internal/cli/help.go"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST patch plan = %d", code)
	}

	// Aaron takes ownership.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"watching patch"}`); code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %v", code, body)
	}

	// Supervisor records passing qualification: 201 Created, evidence saved,
	// plan RCHeadSHA updated, but auto-advance to promoting is SUPPRESSED.
	sha1 := "1111111111111111111111111111111111111111"
	code, qBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"planId":"plan-patch-owned","headSha":%q,"status":"passed"}`, sha1))
	if code != http.StatusCreated || qBody["status"] != hubstore.ReleaseQualPassed {
		t.Fatalf("POST qual while owned = %d %v, want 201 passed", code, qBody)
	}
	p, err := st.GetReleasePlan(ctx, "plan-patch-owned")
	if err != nil {
		t.Fatal(err)
	}
	if p.State != hubstore.ReleasePlanActive {
		t.Fatalf("plan state after qual while owned = %s, want %s (auto-advance suppressed)", p.State, hubstore.ReleasePlanActive)
	}
	if p.RCHeadSHA != sha1 {
		t.Fatalf("plan RCHeadSHA = %q, want %q", p.RCHeadSHA, sha1)
	}

	// Owner can explicitly promote using that already-recorded qualification.
	code, promBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-patch-owned/promote", aaronTok, fmt.Sprintf(`{"headSha":%q}`, sha1))
	if code != http.StatusOK || promBody["state"] != hubstore.ReleasePlanPromoting {
		t.Fatalf("owner explicit promote = %d %v, want 200 promoting", code, promBody)
	}

	// Return ownership to supervisor: a new patch plan auto-advances to promoting on passed qual.
	if code, body := apiJSON(t, http.MethodDelete, base+actionRepoURL+"/release-owner", aaronTok, ""); code != http.StatusOK {
		t.Fatalf("DELETE release-owner = %d %v", code, body)
	}
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", supTok, `{
		"planId": "plan-patch-unowned",
		"title": "fix(cli): another patch",
		"changedFiles": ["internal/cli/help.go"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST unowned patch plan = %d", code)
	}
	sha2 := "2222222222222222222222222222222222222222"
	if code, qBody = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"planId":"plan-patch-unowned","headSha":%q,"status":"passed"}`, sha2)); code != http.StatusCreated {
		t.Fatalf("POST qual unowned = %d %v", code, qBody)
	}
	if p, err := st.GetReleasePlan(ctx, "plan-patch-unowned"); err != nil || p.State != hubstore.ReleasePlanPromoting {
		t.Fatalf("unowned plan state after passed qual = %+v, %v; want promoting", p, err)
	}

	// If the release-owner record cannot be read, qualification evidence is still
	// recorded, but auto-advance stays suppressed (fail closed).
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", supTok, `{
		"planId": "plan-patch-corrupt-owner",
		"title": "fix(cli): patch under corrupt owner",
		"changedFiles": ["internal/cli/help.go"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST patch plan for corrupt owner = %d", code)
	}
	if err := st.PutFlowState(ctx, hubstore.FlowState{
		FlowName: hubstore.ReleaseOwnerFlowName, StateKey: actionRepo, StateJSON: "{corrupt", UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed corrupt release owner: %v", err)
	}
	sha3 := "3333333333333333333333333333333333333333"
	if code, qBody = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"planId":"plan-patch-corrupt-owner","headSha":%q,"status":"passed"}`, sha3)); code != http.StatusCreated || qBody["status"] != hubstore.ReleaseQualPassed {
		t.Fatalf("POST qual with corrupt owner = %d %v, want 201 passed", code, qBody)
	}
	if p, err := st.GetReleasePlan(ctx, "plan-patch-corrupt-owner"); err != nil || p.State != hubstore.ReleasePlanActive || p.RCHeadSHA != sha3 {
		t.Fatalf("plan state with corrupt owner = %+v, %v; want active (fail-closed) with headSha=%q", p, err, sha3)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleasePromotionFailedSoakNeverGatedByReleaseOwner(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	now := time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC)

	var rollbackCalled bool
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
		OnReleaseSoakFailure: func(_ context.Context, _ hubstore.Repo, _ hubstore.ReleasePromotion, _ string) (ReleaseSoakFailureResult, error) {
			rollbackCalled = true
			return ReleaseSoakFailureResult{Status: hubstore.ReleasePromoRolledBack, FixBeadID: "lotan-fix99"}, nil
		},
	})

	aaronTok := mint(t, st, "aaron", RoleAdmin)
	supTok := mint(t, st, "sup-soak-fail", RoleSupervisor, actionRepo)

	// Aaron owns the release.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"prod deploy"}`); code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %v", code, body)
	}

	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-fail-owned", HubRepoID: actionRepo, ReleaseTag: "v2.0.0",
		CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Ring:      hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-queued-fail", HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanAwaitingPlanApproval,
		MaxRCCycles: 2, CreatedBy: "aaron", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Supervisor reports failed soak: MUST succeed (200), invoke OnReleaseSoakFailure rollback,
	// engage release_hold + patch-only, and freeze queued plans despite admin ownership.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-fail-owned/soak-result", supTok, `{"result":"failed","reason":"5xx spike"}`)
	if code != http.StatusOK {
		t.Fatalf("supervisor soak-result failed while owned = %d %v, want 200", code, body)
	}
	if !rollbackCalled {
		t.Fatal("OnReleaseSoakFailure rollback was not invoked")
	}
	if body["releaseHold"] != true || body["mode"] != hubstore.ModePatchOnly || body["fixBeadId"] != "lotan-fix99" {
		t.Fatalf("failed soak response = %v", body)
	}
	if p, err := st.GetReleasePlan(ctx, "plan-queued-fail"); err != nil || p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("queued plan after failed soak = %+v, %v; want frozen", p, err)
	}
}

func TestReleasePromotionSoakHealthyGuards(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)

	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
		OnReleaseSoakFailure: func(_ context.Context, _ hubstore.Repo, _ hubstore.ReleasePromotion, _ string) (ReleaseSoakFailureResult, error) {
			return ReleaseSoakFailureResult{Status: hubstore.ReleasePromoRolledBack}, nil
		},
	})
	sup := mint(t, st, "sup-soak-guard", RoleSupervisor, actionRepo)
	const sha = "1234567890abcdef1234567890abcdef12345678"

	// 1. Healthy after failed (rolled_back) -> 409, no ring2, plan stays frozen.
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-a", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanSoaking, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-a", HubRepoID: actionRepo, PlanID: "plan-a",
		ReleaseTag: "v1.0.0", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-a/soak-result", sup, `{"result":"failed","reason":"5xx spike"}`)
	if code != http.StatusOK {
		t.Fatalf("POST soak failed = %d %v, want 200", code, body)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-a/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusConflict || body["error"] != "release-promotion-conflict" {
		t.Fatalf("healthy after failed = %d %v, want 409 release-promotion-conflict", code, body)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-a"); err != nil || p.Status != hubstore.ReleasePromoRolledBack {
		t.Fatalf("promo-a after rejected healthy = %+v, %v; want rolled_back", p, err)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-a"); err != nil || pl.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan-a after rejected healthy = %+v, %v; want frozen", pl, err)
	}
	if _, err := st.GetReleasePromotion(ctx, "promo-a-ring2"); err == nil {
		t.Fatal("rejected healthy after failed created ring2 promotion")
	}

	// 2. Healthy on a soaking ring1 promo while release_hold is still engaged -> 409 release-train-blocked.
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-hold", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanSoaking, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-hold", HubRepoID: actionRepo, PlanID: "plan-hold",
		ReleaseTag: "v1.0.1", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-hold/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("healthy under release_hold = %d %v, want 409 release-train-blocked", code, body)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-hold"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promo-hold mutated under release_hold: %+v, %v", p, err)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-hold"); err != nil || pl.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("plan-hold mutated under release_hold: %+v, %v", pl, err)
	}
	if _, err := st.GetReleasePromotion(ctx, "promo-hold-ring2"); err == nil {
		t.Fatal("healthy under release_hold created ring2 promotion")
	}

	// Clear release_hold for remaining checks.
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities, ReleaseHold: false,
		UpdatedBy: "aaron", UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Healthy on a non-ring1 promotion -> 409 release-promotion-conflict.
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-staging", HubRepoID: actionRepo,
		ReleaseTag: "v1.0.2", CommitSHA: sha,
		Ring: hubstore.ReleaseRing0Staging, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-staging/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusConflict || body["error"] != "release-promotion-conflict" {
		t.Fatalf("healthy on ring0_staging = %d %v, want 409 release-promotion-conflict", code, body)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-staging"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promo-staging mutated: %+v, %v", p, err)
	}

	// 4. Healthy on a manually frozen plan -> 409 invalid-plan-state; plan stays frozen, promo stays soaking, no ring2.
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-frozen", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanFrozen, FreezeReason: "manual freeze", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-frozen-plan", HubRepoID: actionRepo, PlanID: "plan-frozen",
		ReleaseTag: "v1.0.3", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-frozen-plan/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusConflict || body["error"] != "invalid-plan-state" {
		t.Fatalf("healthy on frozen plan = %d %v, want 409 invalid-plan-state", code, body)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-frozen"); err != nil || pl.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan-frozen mutated: %+v, %v", pl, err)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-frozen-plan"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promo-frozen-plan mutated: %+v, %v", p, err)
	}
	if _, err := st.GetReleasePromotion(ctx, "promo-frozen-plan-ring2"); err == nil {
		t.Fatal("healthy on frozen plan created ring2 promotion")
	}

	// 5. Happy path on a deploying ring1 promo -> 200, creates pending ring2 and releases plan.
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-ok", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanPromoting, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-ok", HubRepoID: actionRepo, PlanID: "plan-ok",
		ReleaseTag: "v1.1.0", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoDeploying,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-ok/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusOK {
		t.Fatalf("healthy on deploying ring1 = %d %v, want 200", code, body)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-ok"); err != nil || pl.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan-ok state = %+v, %v; want released", pl, err)
	}

	// 6. Repeat healthy is idempotent and does NOT reset an in-progress Ring 2 row (deploying -> pending).
	ring2, err := st.GetReleasePromotion(ctx, "promo-ok-ring2")
	if err != nil {
		t.Fatalf("GetReleasePromotion(promo-ok-ring2): %v", err)
	}
	ring2.Status = hubstore.ReleasePromoDeploying
	ring2.UpdatedAt = now.Add(time.Minute)
	if _, err := st.UpsertReleasePromotion(ctx, ring2); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-ok/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusOK {
		t.Fatalf("repeat healthy = %d %v, want 200", code, body)
	}
	if r2, _ := body["ring2"].(map[string]any); r2["status"] != hubstore.ReleasePromoDeploying {
		t.Fatalf("repeat healthy ring2 response = %v, want status=deploying", body["ring2"])
	}
	if r2, err := st.GetReleasePromotion(ctx, "promo-ok-ring2"); err != nil || r2.Status != hubstore.ReleasePromoDeploying {
		t.Fatalf("promo-ok-ring2 after repeat healthy = %+v, %v; want deploying", r2, err)
	}
}

func TestReleasePromotionSoakConcurrentFailedAndHealthySerialized(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)

	now := time.Date(2026, 5, 2, 13, 0, 0, 0, time.UTC)
	cbEntered := make(chan struct{})
	cbRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseCB := func() { releaseOnce.Do(func() { close(cbRelease) }) }
	t.Cleanup(releaseCB)

	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
		OnReleaseSoakFailure: func(cbCtx context.Context, _ hubstore.Repo, _ hubstore.ReleasePromotion, _ string) (ReleaseSoakFailureResult, error) {
			close(cbEntered)
			select {
			case <-cbRelease:
			case <-cbCtx.Done():
				return ReleaseSoakFailureResult{}, cbCtx.Err()
			}
			return ReleaseSoakFailureResult{Status: hubstore.ReleasePromoRolledBack}, nil
		},
	})
	sup := mint(t, st, "sup-soak-race", RoleSupervisor, actionRepo)
	const sha = "1234567890abcdef1234567890abcdef12345678"

	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-race", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanSoaking, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-race", HubRepoID: actionRepo, PlanID: "plan-race",
		ReleaseTag: "v2.0.0", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	type httpRes struct {
		code int
		body map[string]any
		err  error
	}
	doPost := func(reqCtx context.Context, payload string) httpRes {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-race/soak-result", strings.NewReader(payload))
		if err != nil {
			return httpRes{err: err}
		}
		req.Header.Set("Authorization", "Bearer "+sup)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return httpRes{err: err}
		}
		defer func() { _ = resp.Body.Close() }()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return httpRes{code: resp.StatusCode, body: body}
	}

	failedDone := make(chan httpRes, 1)
	go func() {
		failedDone <- doPost(ctx, `{"result":"failed","reason":"5xx spike"}`)
	}()

	select {
	case <-cbEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnReleaseSoakFailure callback")
	}

	healthySent := make(chan struct{})
	var sentOnce sync.Once
	healthyCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			sentOnce.Do(func() { close(healthySent) })
		},
	})
	healthyDone := make(chan httpRes, 1)
	go func() {
		healthyDone <- doPost(healthyCtx, `{"result":"healthy"}`)
	}()

	select {
	case <-healthySent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out sending concurrent healthy soak-result")
	}
	// While failed is still holding the per-repo soak lock inside the callback,
	// healthy must not have completed.
	select {
	case res := <-healthyDone:
		t.Fatalf("healthy completed before failed finished: code=%d body=%v err=%v", res.code, res.body, res.err)
	case <-time.After(300 * time.Millisecond):
	}

	releaseCB()

	var fRes, hRes httpRes
	select {
	case fRes = <-failedDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for failed soak-result response")
	}
	select {
	case hRes = <-healthyDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for healthy soak-result response")
	}

	if fRes.err != nil || fRes.code != http.StatusOK {
		t.Fatalf("failed soak-result = %d %v (err=%v), want 200", fRes.code, fRes.body, fRes.err)
	}
	if hRes.err != nil || hRes.code != http.StatusConflict || hRes.body["error"] != "release-promotion-conflict" {
		t.Fatalf("concurrent healthy soak-result = %d %v (err=%v), want 409 release-promotion-conflict", hRes.code, hRes.body, hRes.err)
	}

	if p, err := st.GetReleasePromotion(ctx, "promo-race"); err != nil || p.Status != hubstore.ReleasePromoRolledBack {
		t.Fatalf("promo-race final state = %+v, %v; want rolled_back", p, err)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-race"); err != nil || pl.State != hubstore.ReleasePlanFrozen || pl.FreezeReason == "" {
		t.Fatalf("plan-race final state = %+v, %v; want frozen with freeze_reason", pl, err)
	}
	if _, err := st.GetReleasePromotion(ctx, "promo-race-ring2"); err == nil {
		t.Fatal("concurrent healthy created promo-race-ring2 despite failed soak")
	}
	if rt, err := st.GetReleaseTrain(ctx, actionRepo); err != nil || !rt.ReleaseHold || rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train final state = %+v, %v; want release_hold=true mode=patch_only", rt, err)
	}
}

func TestReleasePromotionSoakHealthyForeignRing2Collision(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 5, 2, 14, 0, 0, 0, time.UTC)
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
	})
	sup := mint(t, st, "sup-ring2-collision", RoleSupervisor, actionRepo)
	const sha = "1234567890abcdef1234567890abcdef12345678"

	// Seed a foreign-repo promotion occupying "<promo>-ring2".
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-collide-ring2", HubRepoID: "org/other",
		ReleaseTag: "v9.0.0", CommitSHA: sha,
		Ring: hubstore.ReleaseRing2Fleet, Status: hubstore.ReleasePromoPending,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-collide", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanSoaking, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-collide", HubRepoID: actionRepo, PlanID: "plan-collide",
		ReleaseTag: "v1.2.0", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-collide/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusConflict || body["error"] != "release-promotion-conflict" {
		t.Fatalf("healthy with foreign ring2 collision = %d %v, want 409 release-promotion-conflict", code, body)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-collide"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promo-collide mutated on collision: %+v, %v", p, err)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-collide"); err != nil || pl.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("plan-collide mutated on collision: %+v, %v", pl, err)
	}
	if r2, err := st.GetReleasePromotion(ctx, "promo-collide-ring2"); err != nil || r2.HubRepoID != "org/other" {
		t.Fatalf("foreign promo-collide-ring2 mutated: %+v, %v", r2, err)
	}
}

type blockingPlanStore struct {
	hubstore.Store
	blockPlanID string
	entered     chan struct{}
	release     chan struct{}
	once        sync.Once
}

func (b *blockingPlanStore) GetReleasePlan(ctx context.Context, planID string) (hubstore.ReleasePlan, error) {
	if planID == b.blockPlanID {
		first := false
		b.once.Do(func() { first = true })
		if first {
			close(b.entered)
			select {
			case <-b.release:
			case <-ctx.Done():
			}
		}
	}
	return b.Store.GetReleasePlan(ctx, planID)
}

func TestReleasePlanFreezeAndSoakHealthySerialized(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)

	now := time.Date(2026, 5, 2, 15, 0, 0, 0, time.UTC)
	bst := &blockingPlanStore{
		Store:       st,
		blockPlanID: "plan-freeze-race",
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseFreeze := func() { releaseOnce.Do(func() { close(bst.release) }) }
	t.Cleanup(releaseFreeze)

	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  bst,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
	})
	sup := mint(t, st, "sup-freeze-race", RoleSupervisor, actionRepo)
	const sha = "1234567890abcdef1234567890abcdef12345678"

	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-freeze-race", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact, TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanSoaking, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-freeze-race", HubRepoID: actionRepo, PlanID: "plan-freeze-race",
		ReleaseTag: "v2.1.0", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	type httpRes struct {
		code int
		body map[string]any
		err  error
	}
	doPost := func(reqCtx context.Context, path, payload string) httpRes {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+path, strings.NewReader(payload))
		if err != nil {
			return httpRes{err: err}
		}
		req.Header.Set("Authorization", "Bearer "+sup)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return httpRes{err: err}
		}
		defer func() { _ = resp.Body.Close() }()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return httpRes{code: resp.StatusCode, body: body}
	}

	freezeDone := make(chan httpRes, 1)
	go func() {
		freezeDone <- doPost(ctx, actionRepoURL+"/release-plans/plan-freeze-race/freeze", `{"reason":"manual"}`)
	}()

	select {
	case <-bst.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for freeze handler to acquire lock")
	}

	healthySent := make(chan struct{})
	var sentOnce sync.Once
	healthyCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			sentOnce.Do(func() { close(healthySent) })
		},
	})
	healthyDone := make(chan httpRes, 1)
	go func() {
		healthyDone <- doPost(healthyCtx, actionRepoURL+"/release-promotions/promo-freeze-race/soak-result", `{"result":"healthy"}`)
	}()

	select {
	case <-healthySent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out sending concurrent healthy soak-result")
	}
	select {
	case res := <-healthyDone:
		t.Fatalf("healthy completed while freeze held release-state lock: code=%d body=%v err=%v", res.code, res.body, res.err)
	case <-time.After(300 * time.Millisecond):
	}

	releaseFreeze()

	var fRes, hRes httpRes
	select {
	case fRes = <-freezeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for freeze response")
	}
	select {
	case hRes = <-healthyDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for healthy soak-result response")
	}

	if fRes.err != nil || fRes.code != http.StatusOK {
		t.Fatalf("freeze = %d %v (err=%v), want 200", fRes.code, fRes.body, fRes.err)
	}
	if hRes.err != nil || hRes.code != http.StatusConflict || hRes.body["error"] != "invalid-plan-state" {
		t.Fatalf("concurrent healthy soak-result = %d %v (err=%v), want 409 invalid-plan-state", hRes.code, hRes.body, hRes.err)
	}

	if pl, err := st.GetReleasePlan(ctx, "plan-freeze-race"); err != nil || pl.State != hubstore.ReleasePlanFrozen || pl.FreezeReason != "manual" {
		t.Fatalf("plan-freeze-race final state = %+v, %v; want frozen with freeze_reason=manual", pl, err)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-freeze-race"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promo-freeze-race final state = %+v, %v; want soaking", p, err)
	}
	if _, err := st.GetReleasePromotion(ctx, "promo-freeze-race-ring2"); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("promo-freeze-race-ring2 err = %v, want ErrNotFound", err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleaseQualificationNeverTransitionsFrozenOrTerminalPlan(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	now := time.Date(2026, 6, 1, 17, 0, 0, 0, time.UTC)
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
	})

	aaronTok := mint(t, st, "aaron", RoleAdmin)
	supTok := mint(t, st, "sup-qual-freeze", RoleSupervisor, actionRepo)

	// Create an active patch plan and record a passing attestation so it would be
	// promotable if not frozen.
	code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", supTok, `{
		"planId": "pf",
		"title": "fix(cli): patch to freeze",
		"changedFiles": ["internal/cli/help.go"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST patch plan pf = %d, want 201", code)
	}

	// Owner takes ownership and freezes pf.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"holding release"}`); code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %v", code, body)
	}
	sha1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"planId":"pf","headSha":%q,"cycle":1,"status":"passed"}`, sha1)); code != http.StatusCreated {
		t.Fatalf("POST initial passed qual = %d %v, want 201", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/pf/freeze", aaronTok, `{"reason":"owner freeze"}`); code != http.StatusOK || body["state"] != hubstore.ReleasePlanFrozen {
		t.Fatalf("POST freeze pf = %d %v, want 200 frozen", code, body)
	}

	// Supervisor posts cycle=2 failed qualification: evidence MUST be recorded (201)
	// but pf MUST remain frozen (never transition frozen -> needs_human).
	code, qBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"planId":"pf","headSha":%q,"cycle":2,"status":"failed"}`, sha1))
	if code != http.StatusCreated || qBody["status"] != hubstore.ReleaseQualFailed {
		t.Fatalf("POST failed qual on frozen plan = %d %v, want 201 failed", code, qBody)
	}
	code, planBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-plans/pf", aaronTok, "")
	if code != http.StatusOK || planBody["state"] != hubstore.ReleasePlanFrozen {
		t.Fatalf("GET pf after failed qual = %d %v, want 200 frozen", code, planBody)
	}

	// Releasing ownership and attempting promote must still be rejected because pf stayed frozen.
	if code, body := apiJSON(t, http.MethodDelete, base+actionRepoURL+"/release-owner", aaronTok, ""); code != http.StatusOK {
		t.Fatalf("DELETE release-owner = %d %v", code, body)
	}
	code, promBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/pf/promote", aaronTok, fmt.Sprintf(`{"headSha":%q}`, sha1))
	if code != http.StatusConflict || promBody["error"] != "invalid-plan-state" {
		t.Fatalf("POST promote on frozen pf = %d %v, want 409 invalid-plan-state", code, promBody)
	}

	// Terminal plans (released, cancelled) must also record qualification evidence
	// without transitioning state.
	for _, tc := range []struct {
		planID string
		state  string
	}{
		{planID: "plan-released-qual", state: hubstore.ReleasePlanReleased},
		{planID: "plan-cancelled-qual", state: hubstore.ReleasePlanCancelled},
	} {
		if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: tc.planID, HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindPatch, State: tc.state,
			MaxRCCycles: 2, CreatedBy: "aaron", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		for _, status := range []string{hubstore.ReleaseQualFailed, hubstore.ReleaseQualPassed, hubstore.ReleaseQualRunning} {
			code, qResp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
				`{"planId":%q,"headSha":%q,"cycle":2,"status":%q}`, tc.planID, sha1, status))
			if code != http.StatusCreated || qResp["status"] != status {
				t.Fatalf("POST %s qual on %s plan = %d %v, want 201", status, tc.state, code, qResp)
			}
			code, pResp := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-plans/"+tc.planID, aaronTok, "")
			if code != http.StatusOK || pResp["state"] != tc.state {
				t.Fatalf("GET %s after %s qual = %d %v, want 200 %s", tc.planID, status, code, pResp, tc.state)
			}
		}
	}
}

type supersedeHookStore struct {
	hubstore.Store
	mu     sync.Mutex
	onCall func()
}

func (h *supersedeHookStore) SupersedeOldQualifications(ctx context.Context, hubRepoID, component, activeHeadSHA string, now time.Time) (int, error) {
	h.mu.Lock()
	fn := h.onCall
	h.onCall = nil
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
	return h.Store.SupersedeOldQualifications(ctx, hubRepoID, component, activeHeadSHA, now)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleaseQualificationConcurrentFreezeDoesNotOverwritePlan(t *testing.T) {
	ctx := context.Background()
	raw := NewNotifyStore(openTestStore(t))
	hooked := &supersedeHookStore{Store: raw}
	seedRepo(t, raw)
	now := time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  hooked,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
	})

	aaronTok := mint(t, raw, "aaron", RoleAdmin)
	supTok := mint(t, raw, "sup-qual-race", RoleSupervisor, actionRepo)

	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"holding release"}`); code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %v", code, body)
	}

	// Case 1: failed qualification at cycle=maxRcCycles racing with owner freeze must
	// record qualification (201) without overwriting frozen/freezeReason with needs_human.
	if _, err := raw.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "pf-race-fail", HubRepoID: actionRepo,
		Archetype:   hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind:   hubstore.ReleaseTrainKindPatch,
		State:       hubstore.ReleasePlanQualifying,
		MaxRCCycles: 2, CreatedBy: "aaron", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	sha1 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var freezeCode int
	var freezeBody map[string]any
	hooked.mu.Lock()
	hooked.onCall = func() {
		freezeCode, freezeBody = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/pf-race-fail/freeze", aaronTok, `{"reason":"owner freeze mid-qual"}`)
	}
	hooked.mu.Unlock()

	code, qBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"planId":"pf-race-fail","headSha":%q,"cycle":2,"status":"failed"}`, sha1))
	if freezeCode != http.StatusOK || freezeBody["state"] != hubstore.ReleasePlanFrozen {
		t.Fatalf("interleaved POST /freeze = %d %v, want 200 frozen", freezeCode, freezeBody)
	}
	if code != http.StatusCreated || qBody["status"] != hubstore.ReleaseQualFailed {
		t.Fatalf("POST failed qual during freeze race = %d %v, want 201 failed", code, qBody)
	}
	got, err := raw.GetReleasePlan(ctx, "pf-race-fail")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != hubstore.ReleasePlanFrozen || got.FreezeReason != "owner freeze mid-qual" {
		t.Fatalf("plan after freeze race = (%q, %q), want (frozen, owner freeze mid-qual)", got.State, got.FreezeReason)
	}

	// Promote must remain rejected because the plan stayed frozen (not needs_human).
	if code, body := apiJSON(t, http.MethodDelete, base+actionRepoURL+"/release-owner", aaronTok, ""); code != http.StatusOK {
		t.Fatalf("DELETE release-owner = %d %v", code, body)
	}
	code, promBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/pf-race-fail/promote", aaronTok, fmt.Sprintf(`{"headSha":%q}`, sha1))
	if code != http.StatusConflict || promBody["error"] != "invalid-plan-state" {
		t.Fatalf("POST promote on frozen pf-race-fail = %d %v, want 409 invalid-plan-state", code, promBody)
	}

	// Case 2: passed qualification on a plan requiring promote approval racing with
	// freeze must keep the plan frozen and must not open an orphan promote approval card.
	if _, err := raw.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "pf-race-pass", HubRepoID: actionRepo,
		Archetype:               hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind:               hubstore.ReleaseTrainKindSolo,
		State:                   hubstore.ReleasePlanQualifying,
		RequiresPromoteApproval: true,
		MaxRCCycles:             2, CreatedBy: "aaron", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	sha2 := "cccccccccccccccccccccccccccccccccccccccc"
	hooked.mu.Lock()
	hooked.onCall = func() {
		freezeCode, freezeBody = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/pf-race-pass/freeze", aaronTok, `{"reason":"freeze before promote card"}`)
	}
	hooked.mu.Unlock()

	code, qBody = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", supTok, fmt.Sprintf(
		`{"planId":"pf-race-pass","headSha":%q,"cycle":1,"status":"passed"}`, sha2))
	if freezeCode != http.StatusOK || freezeBody["state"] != hubstore.ReleasePlanFrozen {
		t.Fatalf("interleaved POST /freeze (pass) = %d %v, want 200 frozen", freezeCode, freezeBody)
	}
	if code != http.StatusCreated || qBody["status"] != hubstore.ReleaseQualPassed {
		t.Fatalf("POST passed qual during freeze race = %d %v, want 201 passed", code, qBody)
	}
	got2, err := raw.GetReleasePlan(ctx, "pf-race-pass")
	if err != nil {
		t.Fatal(err)
	}
	if got2.State != hubstore.ReleasePlanFrozen || got2.FreezeReason != "freeze before promote card" || got2.PromoteApprovalID != "" {
		t.Fatalf("plan after pass freeze race = (%q, %q, %q), want (frozen, freeze before promote card, empty approval)", got2.State, got2.FreezeReason, got2.PromoteApprovalID)
	}
	apprID := releaseplan.PromoteApprovalID(actionRepo, "pf-race-pass", sha2)
	if a, err := raw.GetApproval(ctx, apprID); !errors.Is(err, hubstore.ErrApprovalNotFound) {
		t.Fatalf("expected no promote approval card after freeze race, got (%+v, %v)", a, err)
	}
}

// TestReleasePipelineDisabledHasZeroEffect verifies that when [release_pipeline]
// is not enabled (either ReleasePipelineEnabled == nil or returning false), an
// active-looking plan has zero effect on PR merges, Release Please PR merges,
// or deploys; writing calls to plan/qualification/promotion routes answer 409
// with an audit row; and reads remain available.
func TestReleasePipelineDisabledHasZeroEffect(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled func(hubstore.Repo) bool
	}{
		{name: "nil callback", enabled: nil},
		{name: "disabled for repo", enabled: func(hubstore.Repo) bool { return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := NewNotifyStore(openTestStore(t))
			seedRepo(t, st)
			now := time.Date(2026, 6, 1, 19, 0, 0, 0, time.UTC)

			shaCap := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			shaRP := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			forge := &fakePullRequests{
				open: []supervisorforge.PRSummary{
					{Number: 100, Title: "feat(cli): unplanned capability", HeadRef: "feat/unplanned", HeadSHA: shaCap, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
					{Number: 200, Title: "chore(main): release 0.20.0", HeadRef: "release-please--branches--main", HeadSHA: shaRP, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
				},
			}
			deployer := &fakeDeployer{}
			_, base := startServer(t, Options{
				AuthToken:              testToken,
				Store:                  st,
				PullRequests:           forge,
				Deployer:               deployer,
				DeployCommitCheck:      onDefaultBranch,
				ReleasePipelineEnabled: tc.enabled,
				Now:                    func() time.Time { return now },
			})
			sup := mint(t, st, "sup-disabled", RoleSupervisor, actionRepo)
			if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities}); err != nil {
				t.Fatal(err)
			}

			// Seed an active-looking solo plan with collision & promote approval, a qualification, and a promotion.
			if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
				PlanID:                  "plan-disabled-active",
				HubRepoID:               actionRepo,
				Archetype:               hubstore.ReleaseArchetypeVersionedArtifact,
				TrainKind:               releaseplan.TrainSolo,
				State:                   hubstore.ReleasePlanActive,
				ItemsJSON:               `["#999"]`,
				CollisionError:          "migration-version-collision: v9",
				RequiresPromoteApproval: true,
				CreatedBy:               "admin",
				CreatedAt:               now,
				UpdatedAt:               now,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
				QualID: "qual-disabled-1", HubRepoID: actionRepo, PlanID: "plan-disabled-active",
				HeadSHA: shaRP, Cycle: 1, Status: hubstore.ReleaseQualFailed, StartedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
				PromoID: "promo-disabled-1", HubRepoID: actionRepo, PlanID: "plan-disabled-active",
				ReleaseTag: "v0.20.0", CommitSHA: shaRP, Ring: hubstore.ReleaseRing1ProdSoak,
				Status: hubstore.ReleasePromoSoaking, StartedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}

			planApprID := releaseplan.PlanApprovalID(actionRepo, "plan-disabled-active")
			if _, err := st.PutApproval(ctx, hubstore.Approval{
				ApprovalID: planApprID, HubRepoID: actionRepo, Kind: releaseplan.PlanApproveKind, TargetRef: "plan-disabled-active",
				Summary:     "Approve plan-disabled-active",
				DetailsJSON: mustJSON(releaseplan.PlanApprovalDetails{Repo: actionRepo, PlanID: "plan-disabled-active", TrainKind: releaseplan.TrainSolo}, "{}"),
				CreatedAt:   now,
			}); err != nil {
				t.Fatal(err)
			}

			// 1. Unplanned capability PR merges normally (not blocked by active solo plan or collision).
			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/100/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaCap))
			if code != http.StatusOK {
				t.Fatalf("merge PR #100 without opt-in = %d %v, want 200", code, body)
			}
			// 2. Release Please PR merges normally without readiness attestation or promote approval.
			code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaRP))
			if code != http.StatusOK {
				t.Fatalf("merge Release Please PR #200 without opt-in = %d %v, want 200", code, body)
			}
			// 3. Deploy runs as on main.
			code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, `{"adapter":"prod","deploySha":"abc1234"}`)
			if code != http.StatusOK {
				t.Fatalf("POST /deploy without opt-in = %d %v, want 200", code, body)
			}

			// 4. All writing calls to plan, qualification, and promotion routes answer 409 + audit row.
			writes := []struct {
				name  string
				path  string
				token string
				body  string
			}{
				{"create plan", actionRepoURL + "/release-plans", sup, `{"planId":"p-new","title":"fix: a"}`},
				{"promote plan", actionRepoURL + "/release-plans/plan-disabled-active/promote", testToken, fmt.Sprintf(`{"headSha":%q}`, shaRP)},
				{"freeze plan", actionRepoURL + "/release-plans/plan-disabled-active/freeze", sup, `{"reason":"stop"}`},
				{"record qual", actionRepoURL + "/release-qualifications", sup, fmt.Sprintf(`{"headSha":%q,"status":"passed"}`, shaRP)},
				{"waive qual", actionRepoURL + "/release-qualifications/qual-disabled-1/waive", testToken, `{"reason":"waive"}`},
				{"soak result", actionRepoURL + "/release-promotions/promo-disabled-1/soak-result", sup, `{"result":"healthy"}`},
				{"approve plan card", "/api/v1/approvals/" + planApprID + "/decide", testToken, `{"decision":"approve"}`},
			}
			for _, w := range writes {
				code, resp := apiJSON(t, http.MethodPost, base+w.path, w.token, w.body)
				if code != http.StatusConflict || resp["error"] != codeReleasePipelineDisabled {
					t.Fatalf("%s without opt-in = %d %v, want 409 %s", w.name, code, resp, codeReleasePipelineDisabled)
				}
			}
			entries, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: actionRepo})
			if err != nil {
				t.Fatal(err)
			}
			denied := 0
			for _, e := range entries {
				if e.Outcome == hubstore.AuditDenied {
					denied++
				}
			}
			if denied < len(writes) {
				t.Fatalf("denied audit rows = %d, want at least %d", denied, len(writes))
			}

			// 5. Read routes stay available.
			for _, path := range []string{
				actionRepoURL + "/release-plans",
				actionRepoURL + "/release-plans/plan-disabled-active",
				actionRepoURL + "/release-qualifications",
				actionRepoURL + "/release-promotions",
			} {
				code, resp := apiJSON(t, http.MethodGet, base+path, sup, "")
				if code != http.StatusOK {
					t.Fatalf("GET %s without opt-in = %d %v, want 200", path, code, resp)
				}
			}
		})
	}
}

// TestReleaseQualificationWaiverProtectedAndSupersededServerOnly verifies that
// a supervisor cannot overwrite a waived qualification row, an admin can, and
// neither supervisor nor admin may set status "superseded".
func TestReleaseQualificationWaiverProtectedAndSupersededServerOnly(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-waive-keep", RoleSupervisor, actionRepo)
	sha1 := "1111111111111111111111111111111111111111"

	// Client-set status "superseded" is rejected with 400 for both supervisor and admin.
	for _, tok := range []string{sup, testToken} {
		code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", tok, fmt.Sprintf(
			`{"headSha":%q,"status":"superseded"}`, sha1))
		if code != http.StatusBadRequest {
			t.Fatalf("POST status=superseded = %d %v, want 400", code, resp)
		}
	}

	// Supervisor records a failed qualification, then admin waives it.
	code, q1 := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, fmt.Sprintf(
		`{"headSha":%q,"component":"lotan","cycle":1,"status":"failed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST failed qual = %d %v, want 201", code, q1)
	}
	qualID, _ := q1["qualId"].(string)
	code, waived := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/"+qualID+"/waive", testToken, fmt.Sprintf(
		`{"headSha":%q,"reason":"verified flake"}`, sha1))
	if code != http.StatusOK || waived["status"] != hubstore.ReleaseQualWaived {
		t.Fatalf("POST waive = %d %v, want 200 waived", code, waived)
	}
	origWaivedBy, _ := waived["waivedBy"].(string)
	if origWaivedBy == "" {
		t.Fatalf("expected non-empty waivedBy, got %v", waived)
	}

	// Supervisor re-posting same sha/component/cycle must be refused and preserve waiver.
	code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, fmt.Sprintf(
		`{"headSha":%q,"component":"lotan","cycle":1,"status":"failed"}`, sha1))
	if code != http.StatusForbidden || resp["error"] != "qualification-waived" {
		t.Fatalf("supervisor overwrite waived qual = %d %v, want 403 qualification-waived", code, resp)
	}
	stored, err := st.GetReleaseQualification(ctx, qualID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != hubstore.ReleaseQualWaived || stored.WaivedBy != origWaivedBy || stored.WaiverReason != "verified flake" {
		t.Fatalf("waived row modified by supervisor: %+v", stored)
	}

	// Admin CAN update the waived row.
	code, updated := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", testToken, fmt.Sprintf(
		`{"headSha":%q,"component":"lotan","cycle":1,"status":"passed"}`, sha1))
	if code != http.StatusCreated || updated["status"] != hubstore.ReleaseQualPassed {
		t.Fatalf("admin update waived qual = %d %v, want 201 passed", code, updated)
	}
}

// TestReleasePipelineInputValidation verifies 400 validation for planId on
// POST /release-plans and headSha on POST /release-qualifications.
func TestReleasePipelineInputValidation(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-validate", RoleSupervisor, actionRepo)

	badPlanIDs := []struct {
		name string
		id   string
	}{
		{"over-long", strings.Repeat("a", maxReleasePlanIDBytes+1)},
		{"newline", "plan\n1"},
		{"del-char", "plan\x7f1"},
		{"slash", "plan/1"},
		{"backslash", `plan\1`},
		{"dotdot", ".."},
		{"blank", "   "},
	}
	for _, tc := range badPlanIDs {
		payload := jsonOf(t, map[string]any{"planId": tc.id, "title": "fix: test"})
		code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, payload)
		if code != http.StatusBadRequest {
			t.Fatalf("bad planId %s (%q) = %d %v, want 400", tc.name, tc.id, code, resp)
		}
	}

	badSHAs := []struct {
		name string
		sha  string
	}{
		{"abbreviated-7", "aaaa111"},
		{"too-long", strings.Repeat("a", 41)},
		{"non-hex-letters", strings.Repeat("g", 40)},
	}
	for _, tc := range badSHAs {
		payload := jsonOf(t, map[string]any{"headSha": tc.sha, "status": "passed"})
		code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, payload)
		if code != http.StatusBadRequest {
			t.Fatalf("bad headSha %s (%q) = %d %v, want 400", tc.name, tc.sha, code, resp)
		}
	}
}

// TestReleasePlanFreezeWinsConcurrentStateChange verifies that POST /freeze
// retries on ErrReleasePlanConflict and still freezes the plan.
func TestReleasePlanFreezeWinsConcurrentStateChange(t *testing.T) {
	ctx := context.Background()
	raw := openTestStore(t)
	seedRepo(t, raw)
	now := time.Date(2026, 6, 1, 20, 0, 0, 0, time.UTC)
	if _, err := raw.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-freeze-wins", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: releaseplan.TrainPatch,
		State:     hubstore.ReleasePlanActive,
		CreatedBy: "admin", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	wrapped := &freezeRetryStore{Store: raw, targetID: "plan-freeze-wins"}
	_, base := startServer(t, Options{AuthToken: testToken, Store: wrapped, Now: func() time.Time { return now }, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, raw, "sup-freeze-win", RoleSupervisor, actionRepo)

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-freeze-wins/freeze", sup, `{"reason":"incident"}`)
	if code != http.StatusOK || body["state"] != hubstore.ReleasePlanFrozen {
		t.Fatalf("POST /freeze with concurrent transition = %d %v, want 200 frozen", code, body)
	}
	got, err := raw.GetReleasePlan(ctx, "plan-freeze-wins")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != hubstore.ReleasePlanFrozen || got.FreezeReason != "incident" {
		t.Fatalf("plan after freeze retry = (%s, %q), want (frozen, incident)", got.State, got.FreezeReason)
	}
}

// TestReleaseQualificationWaiverResistsCaseAliasAndOtherSHA verifies that
// uppercase SHA aliases and recording another SHA cannot supersede or
// overwrite an admin waiver, and the waived Release Please PR merge still
// succeeds.
func TestReleaseQualificationWaiverResistsCaseAliasAndOtherSHA(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	shaB := strings.Repeat("b", 40)
	shaC := strings.Repeat("c", 40)
	sha256 := strings.Repeat("D", 64)
	forge := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 200, Title: "chore(main): release 0.20.0", HeadRef: "release-please--branches--main", HeadSHA: shaB, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		},
	}
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		PullRequests:           forge,
		ReleasePipelineEnabled: enableReleasePipeline,
	})
	sup := mint(t, st, "sup-waiver-alias", RoleSupervisor, actionRepo)

	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"headSha":%q,"status":"failed"}`, shaB))
	if code != http.StatusCreated {
		t.Fatalf("POST /release-qualifications = %d %v, want 201", code, created)
	}
	qualID, _ := created["qualId"].(string)

	code, waived := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications/"+qualID+"/waive", testToken,
		fmt.Sprintf(`{"headSha":%q,"reason":"verified flake"}`, shaB))
	if code != http.StatusOK || waived["status"] != hubstore.ReleaseQualWaived {
		t.Fatalf("admin POST /waive = %d %v, want 200 waived", code, waived)
	}

	// Uppercase alias of the same SHA must be refused 403 qualification-waived.
	code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"headSha":%q,"status":"running"}`, strings.ToUpper(shaB)))
	if code != http.StatusForbidden || resp["error"] != "qualification-waived" {
		t.Fatalf("supervisor uppercase alias POST = %d %v, want 403 qualification-waived", code, resp)
	}

	// Recording a different full SHA must succeed without superseding the waived row.
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"headSha":%q,"status":"running"}`, shaC))
	if code != http.StatusCreated {
		t.Fatalf("supervisor other SHA POST = %d %v, want 201", code, resp)
	}

	// 64-char SHA-256 hex is accepted and normalized to lowercase.
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"headSha":%q,"status":"running"}`, sha256))
	if code != http.StatusCreated || resp["headSha"] != strings.ToLower(sha256) {
		t.Fatalf("supervisor 64-char SHA POST = %d %v, want 201 lowercase", code, resp)
	}

	// The waived row for shaB is still intact and PR #200 at shaB still merges.
	got, err := st.GetReleaseQualification(ctx, qualID)
	if err != nil || got.Status != hubstore.ReleaseQualWaived || got.WaivedBy == "" {
		t.Fatalf("waived qualification after aliases/other SHA = %+v, %v; want waived", got, err)
	}
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup,
		fmt.Sprintf(`{"headSha":%q}`, shaB))
	if code != http.StatusOK {
		t.Fatalf("POST /prs/200/merge at waived head = %d %v, want 200", code, resp)
	}
}

// TestReleasePipelineOptInWithoutAttestationGate verifies that an opted-in
// repository with ReleasePipelineRequireAttestation=false still accepts write
// routes (e.g. freeze) and skips only the Release Please PR attestation gate.
func TestReleasePipelineOptInWithoutAttestationGate(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	now := time.Date(2026, 6, 1, 21, 0, 0, 0, time.UTC)
	shaRP := strings.Repeat("e", 40)
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-no-att", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: releaseplan.TrainBatchable,
		State:     hubstore.ReleasePlanActive,
		CreatedBy: "admin", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	forge := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 201, Title: "chore(main): release 0.21.0", HeadRef: "release-please--branches--main", HeadSHA: shaRP, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		},
	}
	_, base := startServer(t, Options{
		AuthToken:                         testToken,
		Store:                             st,
		PullRequests:                      forge,
		ReleasePipelineEnabled:            enableReleasePipeline,
		ReleasePipelineRequireAttestation: func(hubstore.Repo) bool { return false },
	})
	sup := mint(t, st, "sup-no-att", RoleSupervisor, actionRepo)

	code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/201/merge", sup,
		fmt.Sprintf(`{"headSha":%q}`, shaRP))
	if code != http.StatusOK {
		t.Fatalf("POST /prs/201/merge without attestation gate = %d %v, want 200", code, resp)
	}
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-no-att/freeze", testToken,
		`{"reason":"operator pause"}`)
	if code != http.StatusOK || resp["state"] != hubstore.ReleasePlanFrozen {
		t.Fatalf("POST /freeze with attestation disabled = %d %v, want 200 frozen", code, resp)
	}
}

// TestQualificationDoesNotMovePromotingPlanPastApprovedHead verifies that
// recording a new qualification for a moved PR head does not rewrite a
// promoting/soaking plan's RCHeadSHA and does not bypass the SHA-pinned
// release-promote approval gate on PR merge.
func TestQualificationDoesNotMovePromotingPlanPastApprovedHead(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	forge := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 200, Title: "chore(main): release 0.22.1", HeadRef: "release-please--branches--main", HeadSHA: sha2, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		},
	}
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		PullRequests:           forge,
		ReleasePipelineEnabled: enableReleasePipeline,
	})
	sup := mint(t, st, "sup-promote-pin", RoleSupervisor, actionRepo)

	// 1. Create a solo plan and approve the release-plan-approve card.
	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup,
		`{"planId":"plan-solo-pin","title":"feat(hub)!: breaking proto change","changedFiles":["proto/hub.proto"],"targetVersion":"0.22.1","items":["PR#200"]}`)
	if code != http.StatusCreated || created["trainKind"] != hubstore.ReleaseTrainKindSolo {
		t.Fatalf("POST /release-plans = %d %v, want 201 solo", code, created)
	}
	planApprID, _ := created["planApprovalId"].(string)
	if planApprID == "" {
		t.Fatalf("solo plan missing planApprovalId: %v", created)
	}
	code, resp := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+planApprID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusOK {
		t.Fatalf("approve plan card = %d %v, want 200", code, resp)
	}

	// 2. Record passed qualification at sha1 -> opens release-promote card for sha1.
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-solo-pin","headSha":%q,"rcTag":"v0.22.1-rc.1","cycle":1,"status":"passed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST qualification sha1 = %d %v, want 201", code, resp)
	}
	plan, err := st.GetReleasePlan(ctx, "plan-solo-pin")
	if err != nil || plan.State != hubstore.ReleasePlanAwaitingPromotionApproval || plan.PromoteApprovalID == "" {
		t.Fatalf("plan after sha1 qual = %+v (%v), want awaiting_promotion_approval with PromoteApprovalID", plan, err)
	}

	// 3. Admin approves release-promote at sha1 -> plan enters promoting pinned to sha1.
	code, resp = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+plan.PromoteApprovalID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusOK {
		t.Fatalf("approve promote card sha1 = %d %v, want 200", code, resp)
	}

	// 4. PR head moves to sha2 and supervisor POSTs passed qualification for sha2.
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-solo-pin","headSha":%q,"rcTag":"v0.22.1-rc.2","cycle":2,"status":"passed"}`, sha2))
	if code != http.StatusCreated {
		t.Fatalf("POST qualification sha2 = %d %v, want 201", code, resp)
	}
	plan, err = st.GetReleasePlan(ctx, "plan-solo-pin")
	if err != nil {
		t.Fatal(err)
	}
	if plan.State != hubstore.ReleasePlanPromoting || plan.RCHeadSHA != sha1 {
		t.Fatalf("promoting plan after sha2 qual = (state=%s, rcHeadSha=%s), want (promoting, %s)", plan.State, plan.RCHeadSHA, sha1)
	}

	// 5. Merge at sha2 MUST be refused with 409 release-promote-approval-required.
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, sha2))
	if code != http.StatusConflict || resp["error"] != releasetrain.ReasonReleasePromoteApprovalRequired {
		t.Fatalf("merge at unapproved sha2 (promoting) = %d %v, want 409 %s", code, resp, releasetrain.ReasonReleasePromoteApprovalRequired)
	}

	// 6. Same invariant when the plan is soaking: qualification at sha2 must not
	// rewrite RCHeadSHA, and merge at sha2 must still be refused.
	plan.State = hubstore.ReleasePlanSoaking
	if err := st.UpdateReleasePlanIfState(ctx, plan, hubstore.ReleasePlanPromoting); err != nil {
		t.Fatal(err)
	}
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-solo-pin","headSha":%q,"rcTag":"v0.22.1-rc.2","cycle":2,"status":"passed"}`, sha2))
	if code != http.StatusCreated {
		t.Fatalf("POST qualification sha2 while soaking = %d %v, want 201", code, resp)
	}
	plan, err = st.GetReleasePlan(ctx, "plan-solo-pin")
	if err != nil {
		t.Fatal(err)
	}
	if plan.RCHeadSHA != sha1 {
		t.Fatalf("soaking plan RCHeadSHA after sha2 qual = %s, want %s", plan.RCHeadSHA, sha1)
	}
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, sha2))
	if code != http.StatusConflict || resp["error"] != releasetrain.ReasonReleasePromoteApprovalRequired {
		t.Fatalf("merge at unapproved sha2 (soaking) = %d %v, want 409 %s", code, resp, releasetrain.ReasonReleasePromoteApprovalRequired)
	}

	// 7. Defense in depth: even if RCHeadSHA matched sha2 while PromoteApprovalID
	// points to sha1's approved card, merge at sha2 must still be refused.
	plan.RCHeadSHA = sha2
	if err := st.UpdateReleasePlanIfState(ctx, plan, hubstore.ReleasePlanSoaking); err != nil {
		t.Fatal(err)
	}
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, sha2))
	if code != http.StatusConflict || resp["error"] != releasetrain.ReasonReleasePromoteApprovalRequired {
		t.Fatalf("merge at sha2 with sha1-pinned PromoteApprovalID = %d %v, want 409 %s", code, resp, releasetrain.ReasonReleasePromoteApprovalRequired)
	}

	// 8. Admin direct-promote after a rejected release-promote card must allow
	// merging the explicitly promoted head while still refusing unapproved heads.
	t.Run("admin direct-promote after rejected promote card allows merge at promoted head", func(t *testing.T) {
		st2 := NewNotifyStore(openTestStore(t))
		seedRepo(t, st2)
		forge2 := &fakePullRequests{
			open: []supervisorforge.PRSummary{
				{Number: 200, Title: "chore(main): release 0.22.1", HeadRef: "release-please--branches--main", HeadSHA: sha1, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
			},
		}
		_, base2 := startServer(t, Options{
			AuthToken:              testToken,
			Store:                  st2,
			PullRequests:           forge2,
			ReleasePipelineEnabled: enableReleasePipeline,
		})
		sup2 := mint(t, st2, "sup-direct-promote", RoleSupervisor, actionRepo)

		code, created := apiJSON(t, http.MethodPost, base2+actionRepoURL+"/release-plans", sup2,
			`{"planId":"plan-solo-reject","title":"feat(hub)!: breaking proto change","changedFiles":["proto/hub.proto"],"targetVersion":"0.22.1","items":["PR#200"]}`)
		if code != http.StatusCreated {
			t.Fatalf("POST /release-plans = %d %v, want 201", code, created)
		}
		planApprID, _ := created["planApprovalId"].(string)
		code, resp := apiJSON(t, http.MethodPost, base2+"/api/v1/approvals/"+planApprID+"/decide", testToken, `{"decision":"approve"}`)
		if code != http.StatusOK {
			t.Fatalf("approve plan card = %d %v, want 200", code, resp)
		}

		code, resp = apiJSON(t, http.MethodPost, base2+actionRepoURL+"/release-qualifications", sup2,
			fmt.Sprintf(`{"planId":"plan-solo-reject","headSha":%q,"rcTag":"v0.22.1-rc.1","cycle":1,"status":"passed"}`, sha1))
		if code != http.StatusCreated {
			t.Fatalf("POST qualification sha1 = %d %v, want 201", code, resp)
		}
		p, err := st2.GetReleasePlan(ctx, "plan-solo-reject")
		if err != nil || p.PromoteApprovalID == "" {
			t.Fatalf("plan after sha1 qual = %+v (%v), want PromoteApprovalID", p, err)
		}

		// Reject the release-promote card and move plan to needs_human (as supervisor does).
		code, resp = apiJSON(t, http.MethodPost, base2+"/api/v1/approvals/"+p.PromoteApprovalID+"/decide", testToken, `{"decision":"reject","note":"hold"}`)
		if code != http.StatusOK || resp["status"] != hubstore.ApprovalRejected {
			t.Fatalf("reject promote card = %d %v, want 200 rejected", code, resp)
		}
		p.State = hubstore.ReleasePlanNeedsHuman
		if err := st2.UpdateReleasePlanIfState(ctx, p, hubstore.ReleasePlanAwaitingPromotionApproval); err != nil {
			t.Fatal(err)
		}

		// Admin directly promotes sha1 -> plan enters promoting and clears stale rejected card reference.
		code, resp = apiJSON(t, http.MethodPost, base2+actionRepoURL+"/release-plans/plan-solo-reject/promote", testToken, fmt.Sprintf(`{"headSha":%q}`, sha1))
		if code != http.StatusOK || resp["state"] != hubstore.ReleasePlanPromoting {
			t.Fatalf("admin promote sha1 = %d %v, want 200 promoting", code, resp)
		}

		// Merging the directly promoted sha1 must succeed.
		code, resp = apiJSON(t, http.MethodPost, base2+actionRepoURL+"/prs/200/merge", sup2, fmt.Sprintf(`{"headSha":%q}`, sha1))
		if code != http.StatusOK || resp["merged"] != true {
			t.Fatalf("merge at directly promoted sha1 = %d %v, want 200 merged=true", code, resp)
		}

		// Unapproved sha2 with a passed qualification must still be refused.
		code, resp = apiJSON(t, http.MethodPost, base2+actionRepoURL+"/release-qualifications", sup2,
			fmt.Sprintf(`{"planId":"plan-solo-reject","headSha":%q,"rcTag":"v0.22.1-rc.2","cycle":2,"status":"passed"}`, sha2))
		if code != http.StatusCreated {
			t.Fatalf("POST qualification sha2 = %d %v, want 201", code, resp)
		}
		forge2.open[0].HeadSHA = sha2
		code, resp = apiJSON(t, http.MethodPost, base2+actionRepoURL+"/prs/200/merge", sup2, fmt.Sprintf(`{"headSha":%q}`, sha2))
		if code != http.StatusConflict || resp["error"] != releasetrain.ReasonReleasePromoteApprovalRequired {
			t.Fatalf("merge at unapproved sha2 after direct promote = %d %v, want 409 %s", code, resp, releasetrain.ReasonReleasePromoteApprovalRequired)
		}
	})
}

func TestNonApprovalPromotingPlanFollowsUpdatedQualificationHead(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	forge := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 200, Title: "chore(main): release 0.22.1", HeadRef: "release-please--branches--main", HeadSHA: sha2, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		},
	}
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		PullRequests:           forge,
		ReleasePipelineEnabled: enableReleasePipeline,
	})
	sup := mint(t, st, "sup-patch-follow", RoleSupervisor, actionRepo)

	// 1. Create a patch plan (no promote approval required).
	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup,
		`{"planId":"plan-patch-follow","title":"fix(hub): small bug fix","targetVersion":"0.22.1","items":["PR#200"]}`)
	if code != http.StatusCreated || created["requiresPromoteApproval"] != false {
		t.Fatalf("POST /release-plans = %d %v, want 201 with requiresPromoteApproval=false", code, created)
	}

	// 2. Passed qualification at sha1 auto-advances the patch plan to promoting at sha1.
	code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-patch-follow","headSha":%q,"rcTag":"v0.22.1-rc.1","cycle":1,"status":"passed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST qualification sha1 = %d %v, want 201", code, resp)
	}
	plan, err := st.GetReleasePlan(ctx, "plan-patch-follow")
	if err != nil || plan.State != hubstore.ReleasePlanPromoting || plan.RCHeadSHA != sha1 {
		t.Fatalf("plan after sha1 qual = %+v (%v), want promoting at %s", plan, err, sha1)
	}

	// 3. Passed qualification at sha2 is recorded without mutating the promoting plan.
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-patch-follow","headSha":%q,"rcTag":"v0.22.1-rc.2","cycle":2,"status":"passed"}`, sha2))
	if code != http.StatusCreated {
		t.Fatalf("POST qualification sha2 = %d %v, want 201", code, resp)
	}

	// 4. Merging the release PR at the newly qualified head sha2 succeeds.
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, sha2))
	if code != http.StatusOK || resp["merged"] != true {
		t.Fatalf("merge at sha2 = %d %v, want 200 merged=true", code, resp)
	}

	// 5. Once the plan is soaking, subsequent qualifications must not rewrite RCHeadSHA.
	plan.State = hubstore.ReleasePlanSoaking
	plan.RCHeadSHA = sha2
	if err := st.UpdateReleasePlanIfState(ctx, plan, hubstore.ReleasePlanPromoting); err != nil {
		t.Fatal(err)
	}
	code, resp = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-patch-follow","headSha":%q,"rcTag":"v0.22.1-rc.3","cycle":2,"status":"passed"}`, sha3))
	if code != http.StatusCreated {
		t.Fatalf("POST qualification sha3 while soaking = %d %v, want 201", code, resp)
	}
	plan, err = st.GetReleasePlan(ctx, "plan-patch-follow")
	if err != nil || plan.State != hubstore.ReleasePlanSoaking || plan.RCHeadSHA != sha2 {
		t.Fatalf("soaking plan after sha3 qual = (state=%s, rcHeadSha=%s, err=%v), want (soaking, %s)", plan.State, plan.RCHeadSHA, err, sha2)
	}
}

func TestReleaseQualificationOnlyTransitionsQualifiablePlans(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	now := time.Date(2026, 6, 1, 22, 0, 0, 0, time.UTC)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities,
	}); err != nil {
		t.Fatal(err)
	}

	shaCap := strings.Repeat("a", 40)
	shaQual := strings.Repeat("b", 40)
	forge := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 100, Title: "feat(other): unrelated capability", HeadRef: "feat/other", HeadSHA: shaCap, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		},
	}
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		PullRequests:           forge,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
	})
	sup := mint(t, st, "sup-qual-guard", RoleSupervisor, actionRepo)

	// 1. Create a solo plan (starts in awaiting_plan_approval with a pending release-plan-approve card).
	code, planResp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-solo-unapproved",
		"title": "feat(store): schema migration",
		"changedFiles": ["internal/hubstore/migrations.go"],
		"items": ["#101"]
	}`)
	if code != http.StatusCreated || planResp["state"] != hubstore.ReleasePlanAwaitingPlanApproval || planResp["trainKind"] != releaseplan.TrainSolo {
		t.Fatalf("POST solo plan = %d %v, want 201 solo/awaiting_plan_approval", code, planResp)
	}
	planApprID, _ := planResp["planApprovalId"].(string)
	if planApprID == "" {
		t.Fatalf("expected non-empty planApprovalId, got %v", planResp)
	}

	// Posting failed at cycle=maxRcCycles then passed must record both qualifications (201)
	// without transitioning the unapproved plan or opening a promote card.
	for _, status := range []string{hubstore.ReleaseQualFailed, hubstore.ReleaseQualPassed} {
		code, qResp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, fmt.Sprintf(
			`{"planId":"plan-solo-unapproved","headSha":%q,"cycle":2,"status":%q}`, shaQual, status))
		if code != http.StatusCreated || qResp["status"] != status {
			t.Fatalf("POST %s qual on awaiting_plan_approval = %d %v, want 201 %s", status, code, qResp, status)
		}
	}

	code, gotPlan := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-plans/plan-solo-unapproved", sup, "")
	if code != http.StatusOK || gotPlan["state"] != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("GET plan-solo-unapproved after quals = %d %v, want 200 awaiting_plan_approval", code, gotPlan)
	}
	if gotPlan["promoteApprovalId"] != nil && gotPlan["promoteApprovalId"] != "" {
		t.Fatalf("unexpected promoteApprovalId on unapproved plan: %v", gotPlan["promoteApprovalId"])
	}
	if gotPlan["rcHeadSha"] != nil && gotPlan["rcHeadSha"] != "" {
		t.Fatalf("unexpected rcHeadSha mutation on unapproved plan: %v", gotPlan["rcHeadSha"])
	}
	if cycles, _ := gotPlan["rcCyclesUsed"].(float64); cycles != 0 {
		t.Fatalf("unexpected rcCyclesUsed=%v on unapproved plan, want 0", cycles)
	}
	promoteApprID := releaseplan.PromoteApprovalID(actionRepo, "plan-solo-unapproved", shaQual)
	if _, err := st.GetApproval(ctx, promoteApprID); !errors.Is(err, hubstore.ErrApprovalNotFound) {
		t.Fatalf("GetApproval(%s) err = %v, want ErrApprovalNotFound", promoteApprID, err)
	}
	if appr, err := st.GetApproval(ctx, planApprID); err != nil || appr.Status != hubstore.ApprovalPending {
		t.Fatalf("plan approval card = %+v, err=%v; want pending", appr, err)
	}

	// Unapproved plan must not become an active merge gate blocking unrelated PR #100.
	code, mergeResp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/100/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaCap))
	if code != http.StatusOK || mergeResp["merged"] != true {
		t.Fatalf("merge unrelated PR #100 with unapproved solo plan = %d %v, want 200 merged", code, mergeResp)
	}

	// 2. Plans already in promoting or soaking must not be pulled back to needs_human by failed records.
	for _, tc := range []struct {
		planID string
		state  string
	}{
		{planID: "plan-promoting-qual", state: hubstore.ReleasePlanPromoting},
		{planID: "plan-soaking-qual", state: hubstore.ReleasePlanSoaking},
	} {
		if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: tc.planID, HubRepoID: actionRepo,
			Archetype:   hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind:   hubstore.ReleaseTrainKindBatchable,
			State:       tc.state,
			MaxRCCycles: 2, CreatedBy: "aaron", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		code, qResp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, fmt.Sprintf(
			`{"planId":%q,"headSha":%q,"cycle":2,"status":"failed"}`, tc.planID, shaQual))
		if code != http.StatusCreated || qResp["status"] != hubstore.ReleaseQualFailed {
			t.Fatalf("POST failed qual on %s plan = %d %v, want 201 failed", tc.state, code, qResp)
		}
		code, pResp := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-plans/"+tc.planID, sup, "")
		if code != http.StatusOK || pResp["state"] != tc.state {
			t.Fatalf("GET %s after failed qual = %d %v, want 200 %s", tc.planID, code, pResp, tc.state)
		}
		if cycles, _ := pResp["rcCyclesUsed"].(float64); cycles != 0 {
			t.Fatalf("unexpected rcCyclesUsed=%v on %s plan, want 0", cycles, tc.state)
		}
	}
}

func TestReleaseSoakHealthyRejectsNonReleasablePlanStates(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	now := time.Date(2026, 6, 1, 22, 30, 0, 0, time.UTC)
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
	})
	sup := mint(t, st, "sup-soak-guard", RoleSupervisor, actionRepo)
	sha := strings.Repeat("c", 40)

	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-awaiting-soak", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindSolo,
		State:     hubstore.ReleasePlanAwaitingPlanApproval,
		CreatedBy: "sup-soak-guard", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-awaiting-plan", HubRepoID: actionRepo, PlanID: "plan-awaiting-soak",
		ReleaseTag: "v1.2.0", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-awaiting-plan/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusConflict || body["error"] != "invalid-plan-state" {
		t.Fatalf("healthy soak on awaiting_plan_approval plan = %d %v, want 409 invalid-plan-state", code, body)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-awaiting-soak"); err != nil || pl.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("plan-awaiting-soak mutated: %+v, err=%v", pl, err)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-awaiting-plan"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promo-awaiting-plan mutated: %+v, err=%v", p, err)
	}
	if _, err := st.GetReleasePromotion(ctx, "promo-awaiting-plan-ring2"); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("unexpected ring2 promotion created: err=%v, want ErrNotFound", err)
	}
}

func TestReleaseSoakHealthyRetryAfterPlanAlreadyReleased(t *testing.T) {
	ctx := context.Background()
	baseStore := openTestStore(t)
	wrapped := &failFirstPromoUpsertStore{
		Store:    baseStore,
		targetID: "promo-soak-retry",
		err:      errors.New("injected promotion upsert failure"),
	}
	st := NewNotifyStore(wrapped)
	seedRepo(t, st)
	now := time.Date(2026, 6, 1, 22, 45, 0, 0, time.UTC)
	_, base := startServer(t, Options{
		AuthToken:              testToken,
		Store:                  st,
		Now:                    func() time.Time { return now },
		ReleasePipelineEnabled: enableReleasePipeline,
	})
	sup := mint(t, st, "sup-soak-retry", RoleSupervisor, actionRepo)
	sha := strings.Repeat("d", 40)

	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-soak-retry", HubRepoID: actionRepo,
		Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable,
		State:     hubstore.ReleasePlanSoaking,
		CreatedBy: "sup-soak-retry", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-soak-retry", HubRepoID: actionRepo, PlanID: "plan-soak-retry",
		ReleaseTag: "v1.3.0", CommitSHA: sha,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// First call transitions the plan to released, then fails on UpsertReleasePromotion.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-soak-retry/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("first healthy soak = %d %v, want 500", code, body)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-soak-retry"); err != nil || pl.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan after failed first call = %+v, err=%v; want released", pl, err)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-soak-retry"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promo after failed first call = %+v, err=%v; want soaking", p, err)
	}

	// Retry must accept the already-released plan, mark promotion healthy, and create Ring 2.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-soak-retry/soak-result", sup, `{"result":"healthy"}`)
	if code != http.StatusOK {
		t.Fatalf("retry healthy soak = %d %v, want 200", code, body)
	}
	promoView, _ := body["promotion"].(map[string]any)
	ring2View, _ := body["ring2"].(map[string]any)
	if promoView["status"] != hubstore.ReleasePromoHealthy {
		t.Fatalf("retry response promotion = %v, want status healthy", promoView)
	}
	if ring2View["promoId"] != "promo-soak-retry-ring2" || ring2View["status"] != hubstore.ReleasePromoPending {
		t.Fatalf("retry response ring2 = %v, want promo-soak-retry-ring2 pending", ring2View)
	}
	if p, err := st.GetReleasePromotion(ctx, "promo-soak-retry"); err != nil || p.Status != hubstore.ReleasePromoHealthy {
		t.Fatalf("stored promo after retry = %+v, err=%v; want healthy", p, err)
	}
	if r2, err := st.GetReleasePromotion(ctx, "promo-soak-retry-ring2"); err != nil || r2.Ring != hubstore.ReleaseRing2Fleet || r2.Status != hubstore.ReleasePromoPending {
		t.Fatalf("stored ring2 after retry = %+v, err=%v; want ring2_fleet pending", r2, err)
	}
	if pl, err := st.GetReleasePlan(ctx, "plan-soak-retry"); err != nil || pl.State != hubstore.ReleasePlanReleased {
		t.Fatalf("stored plan after retry = %+v, err=%v; want released", pl, err)
	}
}

func TestReleaseQualificationQualIDValidationAndConflict(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	otherRepo := "tehomio/other-qual-repo"
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{
		HubRepoID:     otherRepo,
		DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("UpsertRepo(other): %v", err)
	}

	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup1 := mint(t, st, "sup-qual-1", RoleSupervisor, actionRepo)
	sha := strings.Repeat("a", 40)

	badQualIDs := []struct {
		name string
		id   string
	}{
		{"dotdot", ".."},
		{"padded-dotdot", " .. "},
		{"slash", "a/b"},
		{"nul-and-dotdot", "../x\u0000y"},
		{"over-long", strings.Repeat("a", 5000)},
		{"blank", "   "},
	}
	for _, tc := range badQualIDs {
		payload := jsonOf(t, map[string]any{
			"qualId":  tc.id,
			"headSha": sha,
			"status":  "passed",
		})
		code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup1, payload)
		if code != http.StatusBadRequest {
			t.Fatalf("bad qualId %s (%q) = %d %v, want 400", tc.name, tc.id, code, resp)
		}
	}

	// Cross-repo qualId conflict must not leak raw database error text.
	const sharedQualID = "qual-shared-cross-repo"
	code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup1, jsonOf(t, map[string]any{
		"qualId":  sharedQualID,
		"headSha": sha,
		"status":  "passed",
	}))
	if code != http.StatusCreated {
		t.Fatalf("seed qual = %d %v, want 201", code, resp)
	}

	otherURL := "/api/v1/repos/" + url.PathEscape(otherRepo) + "/release-qualifications"
	code, resp = apiJSON(t, http.MethodPost, base+otherURL, testToken, jsonOf(t, map[string]any{
		"qualId":  sharedQualID,
		"headSha": sha,
		"status":  "passed",
	}))
	if code != http.StatusConflict {
		t.Fatalf("cross-repo qualId conflict = %d %v, want 409", code, resp)
	}
	msg := fmt.Sprint(resp["error"]) + " " + fmt.Sprint(resp["message"])
	if strings.Contains(msg, "UNIQUE") || strings.Contains(msg, "hub_release_qualifications") {
		t.Fatalf("cross-repo qualId conflict leaked raw DB error: %v", resp)
	}
}

// A Ring 1 promotion superseded by a newer rolled-out Ring 1 promotion of the
// same repository and component cannot be marked healthy, whatever plan it
// belongs to (or none), and nothing is written.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestReleaseSoakHealthyRefusesSupersededRing1Promotion(t *testing.T) {
	for _, oldPlan := range []string{"plan-old", ""} {
		t.Run("old plan "+oldPlan, func(t *testing.T) {
			ctx := context.Background()
			st := NewNotifyStore(openTestStore(t))
			seedRepo(t, st)
			_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
			sup := mint(t, st, "sup-superseded", RoleSupervisor, actionRepo)
			t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
			for _, id := range []string{"plan-old", "plan-new"} {
				if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
					PlanID: id, HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
					TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanSoaking,
				}); err != nil {
					t.Fatal(err)
				}
			}
			for _, p := range []hubstore.ReleasePromotion{
				{PromoID: "promo-old", PlanID: oldPlan, ReleaseTag: "v0.19.0", CommitSHA: strings.Repeat("a", 40), StartedAt: t0},
				{PromoID: "promo-new", PlanID: "plan-new", ReleaseTag: "v0.20.0", CommitSHA: strings.Repeat("b", 40), StartedAt: t0.Add(10 * time.Minute)},
			} {
				p.HubRepoID, p.Ring, p.Status, p.UpdatedAt = actionRepo, hubstore.ReleaseRing1ProdSoak, hubstore.ReleasePromoSoaking, p.StartedAt
				if _, err := st.UpsertReleasePromotion(ctx, p); err != nil {
					t.Fatal(err)
				}
			}

			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-old/soak-result", sup, `{"result":"healthy"}`)
			if code != http.StatusConflict || body["error"] != releaseplan.CodeNotCurrent {
				t.Fatalf("healthy on superseded promo = %d %v, want 409 %s", code, body, releaseplan.CodeNotCurrent)
			}
			if p, err := st.GetReleasePromotion(ctx, "promo-old"); err != nil || p.Status != hubstore.ReleasePromoSoaking {
				t.Fatalf("promo-old = %+v, %v; want soaking", p, err)
			}
			if _, err := st.GetReleasePromotion(ctx, "promo-old-ring2"); !errors.Is(err, hubstore.ErrNotFound) {
				t.Fatalf("ring2 for superseded promo: err = %v, want not found", err)
			}
			if p, err := st.GetReleasePlan(ctx, "plan-old"); err != nil || p.State != hubstore.ReleasePlanSoaking {
				t.Fatalf("plan-old = %+v, %v; want soaking", p, err)
			}

			// The newest promotion is current and is released.
			code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-new/soak-result", sup, `{"result":"healthy"}`)
			if code != http.StatusOK {
				t.Fatalf("healthy on current promo = %d %v, want 200", code, body)
			}
		})
	}
}

type failingReadStore struct {
	hubstore.Store
	err error
}

func (f failingReadStore) GetApproval(ctx context.Context, id string) (hubstore.Approval, error) {
	if id == "appr-promote" {
		return f.Store.GetApproval(ctx, id)
	}
	return hubstore.Approval{}, f.err
}

func (f failingReadStore) ResolveApproval(context.Context, hubstore.ApprovalDecision) error {
	return f.err
}

func (f failingReadStore) ListApprovals(context.Context, hubstore.ApprovalFilter) ([]hubstore.Approval, error) {
	return nil, f.err
}

func (f failingReadStore) GetReleaseTrain(context.Context, string) (hubstore.ReleaseTrain, error) {
	return hubstore.ReleaseTrain{}, f.err
}

// Storage failures behind approval decisions and the release-train routes
// answer 500 "internal error" without the database text.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestApprovalDecideAndReleaseTrainNeverEchoStorageErrors(t *testing.T) {
	const secret = "sqlite: database disk image is malformed at /var/lib/hub.sqlite"
	inner := NewNotifyStore(openTestStore(t))
	seedRepo(t, inner)
	if _, err := inner.PutApproval(context.Background(), hubstore.Approval{
		ApprovalID: "appr-promote", HubRepoID: actionRepo, Kind: releaseplan.PromoteKind, TargetRef: "plan-x",
		Summary: "promote plan-x", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: failingReadStore{Store: inner, err: errors.New(secret)},
		ReleasePipelineEnabled: enableReleasePipeline})

	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/approvals/appr-1/decide", `{"decision":"approve"}`},
		{http.MethodPost, "/api/v1/approvals/appr-promote/decide", `{"decision":"reject"}`},
		{http.MethodGet, "/api/v1/approvals", ""},
		{http.MethodGet, actionRepoURL + "/release-train", ""},
		{http.MethodPost, actionRepoURL + "/release-train/holds", `{"releaseHold":true,"reason":"incident"}`},
	} {
		code, body := apiJSON(t, c.method, base+c.path, testToken, c.body)
		if code != http.StatusInternalServerError || body["message"] != "internal error" {
			t.Fatalf("%s %s = %d %v, want 500 internal error", c.method, c.path, code, body)
		}
		if raw, _ := json.Marshal(body); strings.Contains(string(raw), "sqlite") {
			t.Fatalf("%s %s leaked storage text: %s", c.method, c.path, raw)
		}
	}
}

// A release-promote card for a head the plan has moved past answers
// head-mismatch, even though that head's qualification was superseded.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestStalePromoteCardForSupersededHeadAnswersHeadMismatch(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-stale-card", RoleSupervisor, actionRepo)

	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-stale-card",
		"title": "feat(auth): rotate keys",
		"changedFiles": ["internal/hubserver/auth.go"],
		"items": ["#50"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST plan = %d %v, want 201", code, created)
	}
	planApprID, _ := created["planApprovalId"].(string)
	if code, _ = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+planApprID+"/decide", testToken, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve plan card = %d, want 200", code)
	}
	sha1, sha2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	postQual := func(sha string) {
		t.Helper()
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
			fmt.Sprintf(`{"planId":"plan-stale-card","headSha":%q,"status":"passed"}`, sha))
		if code != http.StatusCreated {
			t.Fatalf("POST qual %s = %d %v, want 201", sha, code, body)
		}
	}
	postQual(sha1)
	plan, err := st.GetReleasePlan(ctx, "plan-stale-card")
	if err != nil || plan.PromoteApprovalID == "" {
		t.Fatalf("plan after SHA1 qual = %+v, %v; want a promote card", plan, err)
	}
	staleCard := plan.PromoteApprovalID
	postQual(sha2)
	if plan, err = st.GetReleasePlan(ctx, "plan-stale-card"); err != nil || plan.RCHeadSHA != sha2 {
		t.Fatalf("plan after SHA2 qual = %+v, %v; want rcHeadSha %s", plan, err, sha2)
	}

	code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+staleCard+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != releaseplan.CodeHeadMismatch {
		t.Fatalf("approve stale SHA1 card = %d %v, want 409 %s", code, body, releaseplan.CodeHeadMismatch)
	}
	if a, _ := st.GetApproval(ctx, staleCard); a.Status != hubstore.ApprovalPending {
		t.Fatalf("stale card status = %s, want pending", a.Status)
	}
	if p, _ := st.GetReleasePlan(ctx, "plan-stale-card"); p.State != plan.State || p.RCHeadSHA != sha2 {
		t.Fatalf("plan after refused stale card = %s@%s, want %s@%s", p.State, p.RCHeadSHA, plan.State, sha2)
	}
}

// A qualification recorded for a newer head never invalidates the head a
// promoting plan was approved at, nor does a newer plan awaiting its own
// promote card displace it: the Release Please PR still merges at the
// approved card's head, and the newer, unapproved head stays refused.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestLaterQualificationKeepsApprovedPromotingHeadMergeable(t *testing.T) {
	sha1, sha2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	cases := []struct {
		name string
		// laterPlan is the plan the SHA2 qualification is recorded for; a
		// plan other than p5 is created and its plan card approved first.
		laterPlan string
		// laterHead is the head of that qualification (SHA2 when empty).
		laterHead string
		// components of p5 and laterPlan, and the PR's Release Please head
		// ref (no component when empty).
		firstComponent, laterComponent, headRef string
		// freezeFirst freezes p5 (an admin, through the route) before the merge.
		freezeFirst bool
		// mergeHead and the wanted answer of POST /prs/200/merge.
		mergeHead string
		wantCode  int
		wantError string
	}{
		{name: "same plan qualifies a newer head", laterPlan: "p5", mergeHead: sha1, wantCode: http.StatusOK},
		{name: "newer plan awaits its own promote card", laterPlan: "p6", mergeHead: sha1, wantCode: http.StatusOK},
		{name: "newer plan's unapproved head stays refused", laterPlan: "p6", mergeHead: sha2,
			wantCode: http.StatusConflict, wantError: releasetrain.ReasonReleasePromoteApprovalRequired},
		{name: "frozen approved plan holds its head", laterPlan: "p6", freezeFirst: true, mergeHead: sha1,
			wantCode: http.StatusConflict, wantError: releasetrain.ReasonRCQualificationRequired},
		{name: "another component's approved card never merges this component's PR", laterPlan: "pb", laterHead: sha1,
			firstComponent: "a", laterComponent: "b", headRef: "release-please--branches--main--components--b", mergeHead: sha1,
			wantCode: http.StatusConflict, wantError: releasetrain.ReasonReleasePromoteApprovalRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := NewNotifyStore(openTestStore(t))
			seedRepo(t, st)
			forge := &fakePullRequests{open: []supervisorforge.PRSummary{
				{Number: 200, Title: "chore(main): release 0.22.1", HeadRef: cmp.Or(tc.headRef, "release-please--branches--main"), HeadSHA: tc.mergeHead,
					Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
			}}
			_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
			sup := mint(t, st, "sup-approved-head", RoleSupervisor, actionRepo)

			postPlan := func(planID, component string) {
				t.Helper()
				code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup,
					fmt.Sprintf(`{"planId":%q,"component":%q,"title":"feat(hub)!: breaking proto change","changedFiles":["proto/hub.proto"],"items":["PR#200"]}`, planID, component))
				if code != http.StatusCreated {
					t.Fatalf("POST plan %s = %d %v, want 201", planID, code, created)
				}
				planApprID, _ := created["planApprovalId"].(string)
				if code, _ = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+planApprID+"/decide", testToken, `{"decision":"approve"}`); code != http.StatusOK {
					t.Fatalf("approve plan %s card = %d, want 200", planID, code)
				}
			}
			postQual := func(planID, component, sha string, cycle int) {
				t.Helper()
				code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
					fmt.Sprintf(`{"planId":%q,"component":%q,"headSha":%q,"cycle":%d,"status":"passed"}`, planID, component, sha, cycle))
				if code != http.StatusCreated {
					t.Fatalf("POST qual %s@%s = %d %v, want 201", planID, sha, code, body)
				}
			}
			firstPlan := "p5"
			if tc.firstComponent != "" {
				firstPlan = "pa"
			}
			postPlan(firstPlan, tc.firstComponent)
			postQual(firstPlan, tc.firstComponent, sha1, 1)
			plan, err := st.GetReleasePlan(ctx, firstPlan)
			if err != nil || plan.PromoteApprovalID == "" {
				t.Fatalf("plan after SHA1 qual = %+v, %v; want a promote card", plan, err)
			}
			if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+plan.PromoteApprovalID+"/decide", testToken, `{"decision":"approve"}`); code != http.StatusOK {
				t.Fatalf("approve promote card = %d %v, want 200", code, body)
			}
			cycle := 2
			if tc.laterPlan != "p5" {
				postPlan(tc.laterPlan, tc.laterComponent)
				cycle = 1
			}
			postQual(tc.laterPlan, tc.laterComponent, cmp.Or(tc.laterHead, sha2), cycle)
			if tc.freezeFirst {
				if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/p5/freeze", testToken, `{"reason":"qa"}`); code != http.StatusOK {
					t.Fatalf("freeze p5 = %d %v, want 200", code, body)
				}
			}

			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/200/merge", sup, fmt.Sprintf(`{"headSha":%q}`, tc.mergeHead))
			if code != tc.wantCode || (tc.wantCode == http.StatusOK && body["merged"] != true) ||
				(tc.wantError != "" && body["error"] != tc.wantError) {
				t.Fatalf("merge at %s = %d %v, want %d %s", tc.mergeHead[:7], code, body, tc.wantCode, tc.wantError)
			}
		})
	}
}

func TestReleasePRMergeApprovalAppliesPipelineGates(t *testing.T) {
	ctx := context.Background()
	const sha1 = "1111111111111111111111111111111111111111"

	putCard := func(t *testing.T, st hubstore.Store, number int, sha string) string {
		t.Helper()
		id := supervisorflows.ReleasePRApprovalID(actionRepo, number, sha)
		raw, err := json.Marshal(supervisorflows.ReleasePRApprovalDetails{
			Repo: actionRepo, PRNumber: number, HeadSHA: sha, MergeMethod: "squash",
			Version: "0.21.0", BumpKind: "minor", Gate: "major-release",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: id, HubRepoID: actionRepo, Kind: supervisorflows.ReleasePRMergeApprovalKind,
			TargetRef: "#" + strconv.Itoa(number), Summary: "Merge release PR", DetailsJSON: string(raw), CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Enabled pipeline: missing RC attestation and frozen plan both block release-pr-merge approval.
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	forge := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 301, Title: "chore(main): release 0.21.0", HeadRef: "release-please--branches--main", HeadSHA: sha1,
			Labels: []string{"autorelease: pending"}, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
	}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
	cardID := putCard(t, st, 301, sha1)

	code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+cardID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonRCQualificationRequired {
		t.Fatalf("approve release-pr-merge without qualification = %d %v, want 409 %s", code, body, releasetrain.ReasonRCQualificationRequired)
	}
	if forge.mergeAttempts() != 0 {
		t.Fatalf("merge attempts without qualification = %d, want 0", forge.mergeAttempts())
	}

	// Record passing qualification tied to a plan, then freeze the plan -> still refused.
	sup := mint(t, st, "sup-rpr-gate", RoleSupervisor, actionRepo)
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup,
		`{"planId":"plan-rpr-frozen","title":"fix: tiny patch","changedFiles":["README.md"]}`)
	if code != http.StatusCreated {
		t.Fatalf("POST plan = %d, want 201", code)
	}
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-rpr-frozen","headSha":%q,"status":"passed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST qual = %d, want 201", code)
	}
	code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-rpr-frozen/freeze", testToken, `{"reason":"hold"}`)
	if code != http.StatusOK {
		t.Fatalf("POST freeze = %d, want 200", code)
	}
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+cardID+"/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonRCQualificationRequired {
		t.Fatalf("approve release-pr-merge on frozen plan = %d %v, want 409 %s", code, body, releasetrain.ReasonRCQualificationRequired)
	}
	if forge.mergeAttempts() != 0 {
		t.Fatalf("merge attempts on frozen plan = %d, want 0", forge.mergeAttempts())
	}
}

type failingQualStore struct {
	hubstore.Store
	err error
}

func (f *failingQualStore) UpsertReleaseQualification(context.Context, hubstore.ReleaseQualification) (hubstore.ReleaseQualification, error) {
	return hubstore.ReleaseQualification{}, f.err
}

func (f *failingQualStore) UpsertReleaseQualificationAdmin(context.Context, hubstore.ReleaseQualification) (hubstore.ReleaseQualification, error) {
	return hubstore.ReleaseQualification{}, f.err
}

func TestReleaseQualificationCheckStatusValidationAndStorageError(t *testing.T) {
	const sha1 = "1111111111111111111111111111111111111111"
	baseSt := openTestStore(t)
	seedRepo(t, baseSt)
	failSt := &failingQualStore{Store: baseSt, err: errors.New("sqlite disk I/O error: /secret/db.sqlite")}
	_, base := startServer(t, Options{AuthToken: testToken, Store: failSt, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, baseSt, "sup-qual-err", RoleSupervisor, actionRepo)

	// Invalid values for any of the five check-status fields fail with 400 before hitting the store.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"layer1Status", fmt.Sprintf(`{"headSha":%q,"status":"running","layer1Status":"bogus"}`, sha1)},
		{"layer2Status", fmt.Sprintf(`{"headSha":%q,"status":"running","layer2Status":"bogus"}`, sha1)},
		{"stagingStatus", fmt.Sprintf(`{"headSha":%q,"status":"running","stagingStatus":"bogus"}`, sha1)},
		{"goldenTierAStatus", fmt.Sprintf(`{"headSha":%q,"status":"running","goldenTierAStatus":"running"}`, sha1)},
		{"goldenTierBStatus", fmt.Sprintf(`{"headSha":%q,"status":"running","goldenTierBStatus":"bogus"}`, sha1)},
	} {
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup, tc.body)
		if code != http.StatusBadRequest || body["error"] != "bad-request" {
			t.Fatalf("%s: POST = %d %v, want 400 bad-request", tc.name, code, body)
		}
	}

	// Valid payload hitting a store failure answers 500 internal error without leaking DB details.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"headSha":%q,"status":"passed","layer1Status":"passed","layer2Status":"passed","stagingStatus":"skipped","goldenTierAStatus":"passed","goldenTierBStatus":"skipped"}`, sha1))
	if code != http.StatusInternalServerError || body["error"] != "internal" || body["message"] != "internal error" {
		t.Fatalf("storage failure POST = %d %v, want 500 internal 'internal error'", code, body)
	}
}

func TestReleaseQualificationRequiresStagingBeforeAutoPromote(t *testing.T) {
	ctx := context.Background()
	const sha1 = "1111111111111111111111111111111111111111"
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-staging-gate", RoleSupervisor, actionRepo)

	// Batchable plan with requiresStaging=true (hubserver surface, score < 50, no solo trigger).
	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-batch-staging",
		"title": "feat: add endpoint",
		"changedFiles": ["internal/hubserver/health.go"]
	}`)
	if code != http.StatusCreated || created["trainKind"] != hubstore.ReleaseTrainKindBatchable || created["requiresStaging"] != true {
		t.Fatalf("POST batchable staging plan = %d %v, want 201 batchable requiresStaging=true", code, created)
	}
	planApprID, _ := created["planApprovalId"].(string)
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+planApprID+"/decide", testToken, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve plan card = %d %v, want 200", code, body)
	}

	// Passed qualification with stagingStatus=skipped must NOT auto-promote to promoting.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-batch-staging","headSha":%q,"status":"passed","stagingStatus":"skipped"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST qual staging skipped = %d %v, want 201", code, body)
	}
	plan, err := st.GetReleasePlan(ctx, "plan-batch-staging")
	if err != nil || plan.State != hubstore.ReleasePlanQualifying {
		t.Fatalf("plan after stagingStatus=skipped = %+v (%v), want qualifying (not promoting)", plan, err)
	}

	// Passed qualification with stagingStatus=passed auto-promotes to promoting.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-batch-staging","headSha":%q,"status":"passed","stagingStatus":"passed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST qual staging passed = %d %v, want 201", code, body)
	}
	plan, err = st.GetReleasePlan(ctx, "plan-batch-staging")
	if err != nil || plan.State != hubstore.ReleasePlanPromoting {
		t.Fatalf("plan after stagingStatus=passed = %+v (%v), want promoting", plan, err)
	}
}

func TestReleaseQualificationIgnoresMismatchedComponentPlan(t *testing.T) {
	ctx := context.Background()
	const sha1 = "1111111111111111111111111111111111111111"
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-comp-mismatch", RoleSupervisor, actionRepo)

	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-web",
		"component": "web",
		"title": "fix: web typo",
		"changedFiles": ["web/README.md"]
	}`)
	if code != http.StatusCreated || created["state"] != hubstore.ReleasePlanActive {
		t.Fatalf("POST web plan = %d %v, want 201 active", code, created)
	}

	// Qualification for component "api" pointing at plan-web must not advance plan-web.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-web","component":"api","headSha":%q,"status":"passed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST api qual = %d %v, want 201", code, body)
	}
	plan, err := st.GetReleasePlan(ctx, "plan-web")
	if err != nil || plan.State != hubstore.ReleasePlanActive || plan.RCHeadSHA != "" {
		t.Fatalf("plan-web after api qual = %+v (%v), want untouched active with empty rcHeadSha", plan, err)
	}
}

func TestReleaseQualificationCollidingQualIDReturns409(t *testing.T) {
	ctx := context.Background()
	const sha1 = "1111111111111111111111111111111111111111"
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-qual-collide", RoleSupervisor, actionRepo)

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"qualId":"qual-a","headSha":%q,"cycle":1,"status":"running"}`, sha1))
	if code != http.StatusCreated || body["qualId"] != "qual-a" {
		t.Fatalf("first POST qual-a = %d %v, want 201 qual-a", code, body)
	}

	// Supplying a different qualId on the same natural key (repo, headSha, component, cycle) answers 409.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"qualId":"qual-b","headSha":%q,"cycle":1,"status":"passed"}`, sha1))
	if code != http.StatusConflict || body["error"] != "qualification-conflict" {
		t.Fatalf("colliding qualId POST = %d %v, want 409 qualification-conflict", code, body)
	}
	if q, err := st.GetReleaseQualification(ctx, "qual-a"); err != nil || q.Status != hubstore.ReleaseQualRunning {
		t.Fatalf("existing qual-a after collision = %+v (%v), want untouched running", q, err)
	}

	// Repeating with the same qualId updates idempotently.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"qualId":"qual-a","headSha":%q,"cycle":1,"status":"passed"}`, sha1))
	if code != http.StatusCreated || body["qualId"] != "qual-a" || body["status"] != hubstore.ReleaseQualPassed {
		t.Fatalf("idempotent POST qual-a = %d %v, want 201 passed", code, body)
	}
}

func TestReleaseQualificationReopensPromoteCardOnHeadMove(t *testing.T) {
	ctx := context.Background()
	const sha1 = "1111111111111111111111111111111111111111"
	const sha2 = "2222222222222222222222222222222222222222"
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	aaron := mint(t, st, "aaron", RoleAdmin)
	sup := mint(t, st, "sup-reopen-card", RoleSupervisor, actionRepo)

	// Create solo plan and approve plan card.
	code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
		"planId": "plan-solo-reopen",
		"title": "feat(hub)!: breaking proto change",
		"changedFiles": ["proto/hub.proto"]
	}`)
	if code != http.StatusCreated {
		t.Fatalf("POST solo plan = %d %v, want 201", code, created)
	}
	planApprID, _ := created["planApprovalId"].(string)
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+planApprID+"/decide", aaron, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve plan card = %d %v, want 200", code, body)
	}

	// Take admin release ownership so waitingReason is also verified.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaron, `{"note":"watching"}`); code != http.StatusOK {
		t.Fatalf("take release owner = %d %v, want 200", code, body)
	}

	// Passed qualification at sha1 opens promote card for sha1.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-solo-reopen","headSha":%q,"cycle":1,"status":"passed"}`, sha1))
	if code != http.StatusCreated {
		t.Fatalf("POST sha1 qual = %d %v, want 201", code, body)
	}
	plan, err := st.GetReleasePlan(ctx, "plan-solo-reopen")
	if err != nil || plan.State != hubstore.ReleasePlanAwaitingPromotionApproval || plan.PromoteApprovalID == "" {
		t.Fatalf("plan after sha1 = %+v (%v), want awaiting_promotion_approval with card", plan, err)
	}
	card1ID := plan.PromoteApprovalID

	// Passed qualification at sha2 while awaiting approval reopens promote card for sha2
	// and records waitingReason under admin ownership (card1 stays pending until a
	// supervisor manager tick withdraws it; approving card1 answers 409 head-mismatch).
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
		fmt.Sprintf(`{"planId":"plan-solo-reopen","headSha":%q,"cycle":2,"status":"passed"}`, sha2))
	if code != http.StatusCreated {
		t.Fatalf("POST sha2 qual = %d %v, want 201", code, body)
	}
	plan, err = st.GetReleasePlan(ctx, "plan-solo-reopen")
	if err != nil {
		t.Fatal(err)
	}
	wantCard2ID := releaseplan.PromoteApprovalID(actionRepo, "plan-solo-reopen", sha2)
	if plan.State != hubstore.ReleasePlanAwaitingPromotionApproval || plan.RCHeadSHA != sha2 ||
		plan.PromoteApprovalID != wantCard2ID || plan.WaitingReason != "waiting: release owned by aaron" {
		t.Fatalf("plan after sha2 = %+v, want awaiting_promotion_approval head=%s card=%s waitingReason='waiting: release owned by aaron'",
			plan, sha2, wantCard2ID)
	}
	// Approving the stale sha1 card still answers 409 head-mismatch, while the new sha2 card is pending.
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+card1ID+"/decide", aaron, `{"decision":"approve"}`)
	if code != http.StatusConflict || body["error"] != releaseplan.CodeHeadMismatch {
		t.Fatalf("approve stale sha1 card = %d %v, want 409 %s", code, body, releaseplan.CodeHeadMismatch)
	}
	card2, err := st.GetApproval(ctx, wantCard2ID)
	if err != nil || card2.Status != hubstore.ApprovalPending {
		t.Fatalf("new sha2 card = %+v (%v), want pending", card2, err)
	}

	// Approving the new sha2 card unblocks and promotes the plan.
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+wantCard2ID+"/decide", aaron, `{"decision":"approve"}`)
	if code != http.StatusOK {
		t.Fatalf("approve sha2 promote card = %d %v, want 200", code, body)
	}
	plan, err = st.GetReleasePlan(ctx, "plan-solo-reopen")
	if err != nil || plan.State != hubstore.ReleasePlanPromoting || plan.RCHeadSHA != sha2 {
		t.Fatalf("plan after sha2 approve = %+v (%v), want promoting at %s", plan, err, sha2)
	}
}

func TestVerifyReleasePRBaseCommitFailClosedAndCheckTip(t *testing.T) {
	ctx := context.Background()
	const baseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const otherSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	repo := hubstore.Repo{HubRepoID: actionRepo, DefaultBranch: "main"}

	// Nil forge fails closed.
	if ok, _, err := VerifyReleasePRBaseCommit(ctx, nil, repo, 1, "", "main", baseSHA, true); err != nil || ok {
		t.Fatalf("nil forge = (%v, %v), want (false, nil)", ok, err)
	}
	forge := &fakePullRequests{
		branchHeads: map[string]string{"main": otherSHA},
		prFiles:     map[int][]string{10: {".release-please-manifest.json", "CHANGELOG.md"}},
	}

	// checkTip=false succeeds even when main has moved past baseSHA.
	ok, reason, err := VerifyReleasePRBaseCommit(ctx, forge, repo, 10, "", "main", baseSHA, false)
	if err != nil || !ok {
		t.Fatalf("checkTip=false = (%v, %q, %v), want (true, \"\", nil)", ok, reason, err)
	}
}

func TestReleasePipelineBaseCommitQualificationMergeGate(t *testing.T) {
	ctx := context.Background()
	const (
		baseSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headSHA  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		otherSHA = "cccccccccccccccccccccccccccccccccccccccc"
	)

	newReleasePR := func(number int, headRef, title string) supervisorforge.PRSummary {
		return supervisorforge.PRSummary{
			Number:           number,
			Title:            title,
			HeadRef:          headRef,
			BaseRef:          "main",
			BaseSHA:          baseSHA,
			HeadSHA:          headSHA,
			Labels:           []string{"autorelease: pending"},
			Mergeable:        "MERGEABLE",
			MergeStateStatus: "CLEAN",
			ChecksState:      "SUCCESS",
		}
	}

	t.Run("merges via POST /prs/{n}/merge once base qual lands", func(t *testing.T) {
		st := NewNotifyStore(openTestStore(t))
		seedRepo(t, st)
		forge := &fakePullRequests{
			open:        []supervisorforge.PRSummary{newReleasePR(401, "release-please--branches--main", "chore(main): release 0.28.0")},
			branchHeads: map[string]string{"main": baseSHA},
			prFiles:     map[int][]string{401: {".release-please-manifest.json", "CHANGELOG.md"}},
		}
		_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
		sup := mint(t, st, "sup-base-merge", RoleSupervisor, actionRepo)

		// Before qualification lands, merge is refused.
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/401/merge", sup,
			fmt.Sprintf(`{"headSha":%q,"method":"squash"}`, headSHA))
		if code != http.StatusConflict || body["error"] != releasetrain.ReasonRCQualificationRequired {
			t.Fatalf("merge without qual = %d %v, want 409 %s", code, body, releasetrain.ReasonRCQualificationRequired)
		}

		// Record passed qualification on baseSHA (main tip) -> merge succeeds.
		code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
			fmt.Sprintf(`{"headSha":%q,"status":"passed"}`, baseSHA))
		if code != http.StatusCreated {
			t.Fatalf("POST qual = %d, want 201", code)
		}
		code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/401/merge", sup,
			fmt.Sprintf(`{"headSha":%q,"method":"squash"}`, headSHA))
		if code != http.StatusOK || body["merged"] != true {
			t.Fatalf("merge with verified base qual = %d %v, want 200 merged", code, body)
		}
		if forge.mergeAttempts() != 1 {
			t.Fatalf("merge attempts = %d, want 1", forge.mergeAttempts())
		}
	})

	t.Run("merges via release-pr-merge approval decide", func(t *testing.T) {
		st := NewNotifyStore(openTestStore(t))
		seedRepo(t, st)
		forge := &fakePullRequests{
			open:        []supervisorforge.PRSummary{newReleasePR(402, "release-please--branches--main", "chore(main): release 0.28.0")},
			branchHeads: map[string]string{"main": baseSHA},
			prFiles:     map[int][]string{402: {".release-please-manifest.json", "CHANGELOG.md"}},
		}
		_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
		sup := mint(t, st, "sup-base-card", RoleSupervisor, actionRepo)

		code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
			fmt.Sprintf(`{"headSha":%q,"status":"passed"}`, baseSHA))
		if code != http.StatusCreated {
			t.Fatalf("POST qual = %d, want 201", code)
		}
		cardID := supervisorflows.ReleasePRApprovalID(actionRepo, 402, headSHA)
		raw, err := json.Marshal(supervisorflows.ReleasePRApprovalDetails{
			Repo: actionRepo, PRNumber: 402, HeadSHA: headSHA, MergeMethod: "squash",
			Version: "0.28.0", BumpKind: "minor", Gate: "major-release",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: cardID, HubRepoID: actionRepo, Kind: supervisorflows.ReleasePRMergeApprovalKind,
			TargetRef: "#402", Summary: "Merge release PR", DetailsJSON: string(raw), CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+cardID+"/decide", testToken, `{"decision":"approve"}`)
		if code != http.StatusOK {
			t.Fatalf("approve release-pr-merge with verified base qual = %d %v, want 200", code, body)
		}
		if forge.mergeAttempts() != 1 {
			t.Fatalf("merge attempts = %d, want 1", forge.mergeAttempts())
		}
	})

	t.Run("extra file, stale base, and missing component config fail closed with 409", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			tip     string
			files   []string
			headRef string
			cfg     map[string][]byte
		}{
			{
				name:    "extra go.mod",
				tip:     baseSHA,
				files:   []string{".release-please-manifest.json", "CHANGELOG.md", "go.mod"},
				headRef: "release-please--branches--main",
			},
			{
				name:    "stale baseSHA != main tip",
				tip:     otherSHA,
				files:   []string{".release-please-manifest.json", "CHANGELOG.md"},
				headRef: "release-please--branches--main",
			},
			{
				name:    "non-empty component with missing release-please-config.json",
				tip:     baseSHA,
				files:   []string{".release-please-manifest.json", "CHANGELOG.md"},
				headRef: "release-please--branches--main--components--api",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st := NewNotifyStore(openTestStore(t))
				seedRepo(t, st)
				forge := &fakePullRequests{
					open:        []supervisorforge.PRSummary{newReleasePR(403, tc.headRef, "chore(main): release 0.28.0")},
					branchHeads: map[string]string{"main": tc.tip},
					prFiles:     map[int][]string{403: tc.files},
					repoFiles:   tc.cfg,
				}
				_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
				sup := mint(t, st, "sup-base-deny", RoleSupervisor, actionRepo)

				comp := releasetrain.ReleasePleaseComponent(tc.headRef)
				code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
					fmt.Sprintf(`{"headSha":%q,"component":%q,"status":"passed"}`, baseSHA, comp))
				if code != http.StatusCreated {
					t.Fatalf("POST qual = %d, want 201", code)
				}
				code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/403/merge", sup,
					fmt.Sprintf(`{"headSha":%q,"method":"squash"}`, headSHA))
				if code != http.StatusConflict || body["error"] != releasetrain.ReasonRCQualificationRequired {
					t.Fatalf("merge = %d %v, want 409 %s", code, body, releasetrain.ReasonRCQualificationRequired)
				}
				if forge.mergeAttempts() != 0 {
					t.Fatalf("merge attempts = %d, want 0", forge.mergeAttempts())
				}
			})
		}
	})

	t.Run("forge read errors fail closed", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			branchErr   error
			prFilesErr  error
			repoFileErr error
		}{
			{"BranchHeadSHA error", errors.New("github 502"), nil, nil},
			{"PRFiles error", nil, errors.New("github 502"), nil},
			{"ReadRepoFile error", nil, nil, errors.New("github 502")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st := NewNotifyStore(openTestStore(t))
				seedRepo(t, st)
				forge := &fakePullRequests{
					open:        []supervisorforge.PRSummary{newReleasePR(404, "release-please--branches--main", "chore(main): release 0.28.0")},
					branchHeads: map[string]string{"main": baseSHA},
					prFiles:     map[int][]string{404: {".release-please-manifest.json", "CHANGELOG.md"}},
					branchErr:   tc.branchErr,
					prFilesErr:  tc.prFilesErr,
					repoFileErr: tc.repoFileErr,
				}
				_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
				sup := mint(t, st, "sup-base-err", RoleSupervisor, actionRepo)

				code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
					fmt.Sprintf(`{"headSha":%q,"status":"passed"}`, baseSHA))
				if code != http.StatusCreated {
					t.Fatalf("POST qual = %d, want 201", code)
				}
				code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/404/merge", sup,
					fmt.Sprintf(`{"headSha":%q,"method":"squash"}`, headSHA))
				if code != http.StatusInternalServerError {
					t.Fatalf("merge on forge error = %d, want 500", code)
				}
				if forge.mergeAttempts() != 0 {
					t.Fatalf("merge attempts = %d, want 0", forge.mergeAttempts())
				}
			})
		}
	})

	t.Run("custom changelog-path read from baseSHA never headSHA", func(t *testing.T) {
		st := NewNotifyStore(openTestStore(t))
		seedRepo(t, st)
		baseCfg := []byte(`{"packages":{".":{"changelog-path":"docs/CHANGES.md"}}}`)
		// Put a permissive config at headSHA to prove headSHA is never read.
		headCfg := []byte(`{"packages":{".":{"changelog-path":"go.mod"}}}`)
		forge := &fakePullRequests{
			open:        []supervisorforge.PRSummary{newReleasePR(405, "release-please--branches--main", "chore(main): release 0.28.0")},
			branchHeads: map[string]string{"main": baseSHA},
			prFiles:     map[int][]string{405: {".release-please-manifest.json", "docs/CHANGES.md"}},
			repoFiles: map[string][]byte{
				baseSHA + ":release-please-config.json": baseCfg,
				headSHA + ":release-please-config.json": headCfg,
			},
		}
		_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
		sup := mint(t, st, "sup-base-cfg", RoleSupervisor, actionRepo)

		code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
			fmt.Sprintf(`{"headSha":%q,"status":"passed"}`, baseSHA))
		if code != http.StatusCreated {
			t.Fatalf("POST qual = %d, want 201", code)
		}
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/405/merge", sup,
			fmt.Sprintf(`{"headSha":%q,"method":"squash"}`, headSHA))
		if code != http.StatusOK || body["merged"] != true {
			t.Fatalf("merge with custom changelog-path at baseSHA = %d %v, want 200 merged", code, body)
		}
		if len(forge.readFileRefs) != 1 || forge.readFileRefs[0] != baseSHA {
			t.Fatalf("ReadRepoFile refs = %v, want [%s]", forge.readFileRefs, baseSHA)
		}
	})

	t.Run("solo promote approval pinned to baseSHA is enforced", func(t *testing.T) {
		st := NewNotifyStore(openTestStore(t))
		seedRepo(t, st)
		forge := &fakePullRequests{
			open:        []supervisorforge.PRSummary{newReleasePR(406, "release-please--branches--main", "chore(main): release 0.28.0")},
			branchHeads: map[string]string{"main": baseSHA},
			prFiles:     map[int][]string{406: {".release-please-manifest.json", "CHANGELOG.md"}},
		}
		_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
		aaron := mint(t, st, "aaron", RoleAdmin)
		sup := mint(t, st, "sup-base-solo", RoleSupervisor, actionRepo)

		// Create solo plan requiring promote approval and approve the plan card.
		code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
			"planId": "plan-solo-base",
			"title": "feat(hub)!: breaking change",
			"changedFiles": ["proto/hub.proto"]
		}`)
		if code != http.StatusCreated {
			t.Fatalf("POST solo plan = %d %v, want 201", code, created)
		}
		planApprID, _ := created["planApprovalId"].(string)
		if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+planApprID+"/decide", aaron, `{"decision":"approve"}`); code != http.StatusOK {
			t.Fatalf("approve plan card = %d %v, want 200", code, body)
		}

		// Record passed qualification at baseSHA -> opens promote card for baseSHA.
		code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
			fmt.Sprintf(`{"planId":"plan-solo-base","headSha":%q,"status":"passed"}`, baseSHA))
		if code != http.StatusCreated {
			t.Fatalf("POST qual = %d, want 201", code)
		}

		// Before promote card approval: refused 409 release-promote-approval-required.
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/406/merge", sup,
			fmt.Sprintf(`{"headSha":%q,"method":"squash"}`, headSHA))
		if code != http.StatusConflict || body["error"] != releasetrain.ReasonReleasePromoteApprovalRequired {
			t.Fatalf("merge before promote approval = %d %v, want 409 %s", code, body, releasetrain.ReasonReleasePromoteApprovalRequired)
		}
		if forge.mergeAttempts() != 0 {
			t.Fatalf("merge attempts before promote approval = %d, want 0", forge.mergeAttempts())
		}

		// Approve promote card pinned to baseSHA -> merge succeeds.
		promoteCardID := releaseplan.PromoteApprovalID(actionRepo, "plan-solo-base", baseSHA)
		if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+promoteCardID+"/decide", aaron, `{"decision":"approve"}`); code != http.StatusOK {
			t.Fatalf("approve promote card = %d %v, want 200", code, body)
		}
		code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/406/merge", sup,
			fmt.Sprintf(`{"headSha":%q,"method":"squash"}`, headSHA))
		if code != http.StatusOK || body["merged"] != true {
			t.Fatalf("merge after promote approval at baseSHA = %d %v, want 200 merged", code, body)
		}
		if forge.mergeAttempts() != 1 {
			t.Fatalf("merge attempts = %d, want 1", forge.mergeAttempts())
		}
	})

	t.Run("frozen plan refuses base-commit qualification", func(t *testing.T) {
		st := NewNotifyStore(openTestStore(t))
		seedRepo(t, st)
		forge := &fakePullRequests{
			open:        []supervisorforge.PRSummary{newReleasePR(408, "release-please--branches--main", "chore(main): release 0.28.0")},
			branchHeads: map[string]string{"main": baseSHA},
			prFiles:     map[int][]string{408: {".release-please-manifest.json", "CHANGELOG.md"}},
		}
		_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
		sup := mint(t, st, "sup-base-frozen", RoleSupervisor, actionRepo)

		code, created := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, `{
			"planId": "plan-frozen-base",
			"title": "fix(cli): typo",
			"changedFiles": ["internal/cli/help.go"],
			"items": ["#10"]
		}`)
		if code != http.StatusCreated {
			t.Fatalf("POST plan = %d %v, want 201", code, created)
		}
		code, _ = apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
			fmt.Sprintf(`{"planId":"plan-frozen-base","headSha":%q,"status":"passed"}`, baseSHA))
		if code != http.StatusCreated {
			t.Fatalf("POST qual = %d, want 201", code)
		}
		code, frozen := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-frozen-base/freeze", sup, `{"reason":"incident"}`)
		if code != http.StatusOK || frozen["state"] != hubstore.ReleasePlanFrozen {
			t.Fatalf("POST freeze = %d %v, want 200 frozen", code, frozen)
		}

		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/408/merge", sup,
			fmt.Sprintf(`{"headSha":%q,"method":"squash"}`, headSHA))
		if code != http.StatusConflict || body["error"] != releasetrain.ReasonRCQualificationRequired {
			t.Fatalf("merge on frozen plan base qual = %d %v, want 409 %s", code, body, releasetrain.ReasonRCQualificationRequired)
		}
		if forge.mergeAttempts() != 0 {
			t.Fatalf("merge attempts = %d, want 0", forge.mergeAttempts())
		}
	})

	t.Run("merges via pr-merge approval decide passing BaseRef and BaseSHA", func(t *testing.T) {
		st := NewNotifyStore(openTestStore(t))
		seedRepo(t, st)
		forge := &fakePullRequests{
			open:        []supervisorforge.PRSummary{newReleasePR(409, "release-please--branches--main", "chore(main): release 0.28.0")},
			branchHeads: map[string]string{"main": baseSHA},
			prFiles:     map[int][]string{409: {".release-please-manifest.json", "CHANGELOG.md"}},
		}
		_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: forge, ReleasePipelineEnabled: enableReleasePipeline})
		sup := mint(t, st, "sup-base-prmerge-card", RoleSupervisor, actionRepo)

		code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-qualifications", sup,
			fmt.Sprintf(`{"headSha":%q,"status":"passed"}`, baseSHA))
		if code != http.StatusCreated {
			t.Fatalf("POST qual = %d, want 201", code)
		}
		const cardID = "renovate-merge-base-409"
		raw, err := json.Marshal(supervisorflows.RenovateApprovalDetails{
			Repo: actionRepo, PRNumber: 409, HeadSHA: headSHA, MergeMethod: "squash",
			Gate: supervisorflows.RenovateWakeGuardrail,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: cardID, HubRepoID: actionRepo, Kind: supervisorflows.RenovateMergeApprovalKind,
			TargetRef: "#409", Summary: "Merge PR via executePRMergeApproval", DetailsJSON: string(raw), CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+cardID+"/decide", testToken, `{"decision":"approve"}`)
		if code != http.StatusOK {
			t.Fatalf("approve pr-merge card with verified base qual = %d %v, want 200", code, body)
		}
		if forge.mergeAttempts() != 1 {
			t.Fatalf("merge attempts = %d, want 1", forge.mergeAttempts())
		}
	})
}

func TestScorePlanRequestStagingRequiredFor(t *testing.T) {
	const solo = `"title":"feat!: x","changedFiles":["internal/hubserver/health.go"]`
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"omitted keeps the default", `{` + solo + `}`, true},
		{"null keeps the default", `{` + solo + `,"stagingRequiredFor":null}`, true},
		{"empty list disables staging", `{` + solo + `,"stagingRequiredFor":[]}`, false},
		{"empty list disables staging for every candidate", `{"stagingRequiredFor":[],"candidates":[{` + solo + `},{` + solo + `}]}`, false},
		{"omitted list keeps the default for candidates", `{"candidates":[{` + solo + `}]}`, true},
		{"selective token, no match", `{` + solo + `,"stagingRequiredFor":["migration"]}`, false},
		{"selective token, match", `{"stagingRequiredFor":["solo"],"candidates":[{` + solo + `}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body releasePlanCreateRequest
			if err := json.Unmarshal([]byte(tc.body), &body); err != nil {
				t.Fatal(err)
			}
			profile, _, _ := scorePlanRequest(body)
			if profile.RequiresStaging != tc.want {
				t.Fatalf("RequiresStaging = %v, want %v (train=%s)", profile.RequiresStaging, tc.want, profile.TrainKind)
			}
		})
	}
}

// A plan that collides with another plan's claimed migration version is
// forced solo; its staging requirement still follows the plan's list.
func TestReleasePlanCrossPlanCollisionHonorsStagingRequiredFor(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, ReleasePipelineEnabled: enableReleasePipeline})
	sup := mint(t, st, "sup-collision-staging", RoleSupervisor, actionRepo)
	mig := func(planID, staging string) string {
		return jsonOf(t, map[string]any{
			"planId": planID, "title": "feat(store): add table",
			"changedFiles":          []string{"internal/cli/x.go"},
			"migrationsContent":     sampleMigrationsV9,
			"mainMigrationVersions": []int{1, 2},
			"stagingRequiredFor":    json.RawMessage(staging),
		})
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, mig("plan-first", `[]`)); code != http.StatusCreated {
		t.Fatalf("POST first plan = %d %v, want 201", code, body)
	}
	for _, tc := range []struct {
		staging string
		want    bool
	}{{`[]`, false}, {`["ui"]`, false}, {`["migration"]`, true}, {`["solo"]`, true}, {`null`, true}} {
		planID := "plan-second-" + strings.NewReplacer("[", "", "]", "", `"`, "", "null", "default").Replace(tc.staging)
		if planID == "plan-second-" {
			planID = "plan-second-empty"
		}
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans", sup, mig(planID, tc.staging))
		if code != http.StatusCreated || body["trainKind"] != releaseplan.TrainSolo || body["requiresStaging"] != tc.want {
			t.Fatalf("POST colliding plan with stagingRequiredFor=%s = %d %v, want 201 solo requiresStaging=%v", tc.staging, code, body, tc.want)
		}
	}
}
