package hubserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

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

func TestReleasePlanCreateScoringCollisionsAndRBAC(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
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

func TestReleaseQualificationCapsSupersedeAndAdminWaive(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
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
	for _, tc := range []struct {
		name string
		body string
	}{
		{"layer1-over-20m", `{"headSha":"aaaa1111","status":"passed","layer1DurationMs":1200001}`},
		{"layer2-over-15m", `{"headSha":"aaaa1111","status":"passed","layer2DurationMs":900001}`},
		{"cycle-over-max", `{"planId":"plan-solo","headSha":"aaaa1111","status":"passed","cycle":3}`},
		{"waived-via-record", `{"headSha":"aaaa1111","status":"waived"}`},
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

func TestReleaseApprovalDecidePreChecksFailClosed(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})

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
	if err := st.UpdateReleasePlan(ctx, p); err != nil {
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
	p.State = hubstore.ReleasePlanAwaitingPromotionApproval
	p.PromoteApprovalID = promID
	if err := st.UpdateReleasePlan(ctx, p); err != nil {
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
	if err := st.UpdateReleasePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/101/merge", sup, fmt.Sprintf(`{"headSha":%q}`, shaCap))
	if code != http.StatusConflict || body["error"] != releasetrain.ReasonMigrationVersionCollision {
		t.Fatalf("merge under collision = %d %v, want 409 migration-version-collision", code, body)
	}
	p.CollisionError = ""
	if err := st.UpdateReleasePlan(ctx, p); err != nil {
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
		AuthToken: testToken,
		Store:     st,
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
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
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
	p.State = hubstore.ReleasePlanCancelled
	if err := st.UpdateReleasePlan(ctx, p); err != nil {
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
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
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
		p.State = stVal
		if err := st.UpdateReleasePlan(ctx, p); err != nil {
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
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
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
