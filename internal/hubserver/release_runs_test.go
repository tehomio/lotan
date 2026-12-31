package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const testHeadSHA = "0123456789abcdef0123456789abcdef01234567"

// seedSoakingRun stores a soaking run with a finished step, a step waiting
// for a person and a dispatched operator step.
func seedSoakingRun(t *testing.T, st hubstore.Store) (hubstore.ReleaseRun, []hubstore.ReleaseStep) {
	t.Helper()
	ctx := context.Background()
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: "plan-1", HubRepoID: actionRepo, State: hubstore.ReleaseRunSoaking,
		ControlJSON: testPlannedControl, ControlDigest: "sha256:approved", SoakJSON: `{"plannedMinutes":60}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	var steps []hubstore.ReleaseStep
	for i, s := range []hubstore.ReleaseStep{
		{Kind: "rollout", Status: hubstore.ReleaseStepSucceeded},
		{Kind: "operator", Status: hubstore.ReleaseStepWaiting},
		{Kind: "operator", Status: hubstore.ReleaseStepDispatched, DetailJSON: `{"target":"` + testOperatorTarget + `","nonce_hash":"sha256:secret"}`},
	} {
		s.RunID, s.Seq = run.RunID, i+1
		out, err := st.CreateReleaseStep(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		steps = append(steps, out)
	}
	return run, steps
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#`lotan release run` shows and steers release runs
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The hub measures the soak and the supervisor can only be stricter
// @spec-drift-reviewed: lotan-cxpa7.16
func TestReleaseRunRoutesLetSupervisorsReadReviewAndJudgeSoaksButKeepSteeringHuman(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	run, steps := seedSoakingRun(t, st)
	runs := &fakeReleaseRuns{requests: []ReleaseRunRequest{{Kind: "review", PR: 1, HeadSHA: testHeadSHA}}}
	var enabled atomic.Bool
	enabled.Store(true)
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return enabled.Load() },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	runURL := base + actionRepoURL + "/release-runs/" + run.RunID

	code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-runs", sup, "")
	if code != http.StatusOK || body["schema"] != ReleaseRunSchema || len(listOf(body, "runs")) != 1 || body["controlEnabled"] != true {
		t.Fatalf("GET release-runs = %d %v, want the one run and controlEnabled", code, body)
	}
	code, body = apiJSON(t, http.MethodGet, runURL, sup, "")
	gotSteps := listOf(body, "steps")
	if code != http.StatusOK || body["state"] != hubstore.ReleaseRunSoaking || len(gotSteps) != 3 {
		t.Fatalf("GET release run = %d %v, want the soaking run with its steps", code, body)
	}
	if detail, _ := gotSteps[2]["detail"].(map[string]any); detail["target"] != testOperatorTarget || detail["nonce_hash"] != nil {
		t.Fatalf("operator step detail = %v, want the target without the nonce hash", detail)
	}
	reqs := listOf(body, "openRequests")
	if len(reqs) != 2 || reqs[0]["kind"] != "confirm" || reqs[0]["stepId"] != steps[1].StepID || reqs[1]["kind"] != "review" {
		t.Fatalf("open requests = %v, want the waiting step and the controller's review", reqs)
	}

	// The supervisor may only make a soak stricter, with a reason.
	for _, bad := range []string{
		`{"action":"pass","reason":"looks fine"}`,
		`{"action":"extend","minutes":30}`,
		`{"action":"extend","minutes":-5,"reason":"r"}`,
		`{"action":"healthy","reason":"r"}`,
	} {
		if code, _ := apiJSON(t, http.MethodPost, runURL+"/soak", sup, bad); code != http.StatusBadRequest {
			t.Fatalf("soak %s = %d, want 400", bad, code)
		}
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/soak", sup, `{"action":"extend","minutes":30,"reason":"error rate borderline"}`); code != http.StatusOK {
		t.Fatalf("supervisor soak extend = %d %v, want 200", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/reviews", sup, `{"pr":1,"headSha":"`+testHeadSHA+`","verdict":"fail"}`); code != http.StatusBadRequest {
		t.Fatalf("failing review without findings = %d %v, want 400", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/reviews", sup, `{"pr":1,"headSha":"`+testHeadSHA+`","verdict":"pass"}`); code != http.StatusOK {
		t.Fatalf("supervisor review = %d %v, want 200", code, body)
	}

	// Cancel and confirm are a person's (resume is scoped for supervisors).
	for _, path := range []string{"/cancel", "/steps/" + steps[1].StepID + "/confirm"} {
		if code, _ := apiJSON(t, http.MethodPost, runURL+path, sup, `{}`); code != http.StatusForbidden {
			t.Fatalf("supervisor %s = %d, want 403", path, code)
		}
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/steps/"+steps[0].StepID+"/confirm", testToken, `{}`); code != http.StatusConflict {
		t.Fatalf("confirm of a finished step = %d %v, want 409", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/steps/"+steps[1].StepID+"/confirm", testToken, `{"note":"ran it by hand"}`); code != http.StatusOK {
		t.Fatalf("admin confirm = %d %v, want 200", code, body)
	}
	runs.mu.Lock()
	runs.err = &ReleaseRunRefusal{Code: releasecontrol.CodeInvalidRunState, Message: "release run is soaking, not needs_human"}
	runs.mu.Unlock()
	if code, body := apiJSON(t, http.MethodPost, runURL+"/resume", testToken, `{"retry":true}`); code != http.StatusConflict || body["error"] != releasecontrol.CodeInvalidRunState {
		t.Fatalf("refused resume = %d %v, want 409 %s", code, body, releasecontrol.CodeInvalidRunState)
	}
	want := []string{
		"soak extend " + run.RunID, "review " + run.RunID, "confirm " + steps[1].StepID + " by " + ActorAdminTokenFile,
		"resume " + run.RunID + " by " + ActorAdminTokenFile + " retry",
	}
	if got := runs.recorded(); !slices.Equal(got, want) {
		t.Fatalf("controller calls = %v, want %v", got, want)
	}
	if runs.soaks[0].By.Role != RoleSupervisor || runs.soaks[0].Minutes != 30 || runs.reviews[0].HeadSHA != testHeadSHA {
		t.Fatalf("soak %+v / review %+v, want the supervisor's request as posted", runs.soaks[0], runs.reviews[0])
	}

	// An admin who takes over the release holds the supervisor's writes.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", testToken, `{"note":"mine"}`); code != http.StatusOK {
		t.Fatalf("take release = %d %v", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/soak", sup, `{"action":"fail","reason":"drains stalled"}`); code != http.StatusConflict || body["error"] != codeReleaseOwnedByOther {
		t.Fatalf("supervisor soak while owned = %d %v, want 409 %s", code, body, codeReleaseOwnedByOther)
	}

	// Without release control the writes are refused and the reads stay.
	enabled.Store(false)
	if code, body := apiJSON(t, http.MethodPost, runURL+"/soak", testToken, `{"action":"fail","reason":"r"}`); code != http.StatusConflict || body["error"] != "release-control-disabled" {
		t.Fatalf("soak without release control = %d %v, want 409", code, body)
	}
	if code, _ := apiJSON(t, http.MethodGet, runURL, sup, ""); code != http.StatusOK {
		t.Fatalf("read without release control = %d, want 200", code)
	}
	if code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-runs", sup, ""); code != http.StatusOK || body["controlEnabled"] != false {
		t.Fatalf("list without release control = %d %v, want controlEnabled false", code, body)
	}
}

func TestReleaseRunGetOmitsApprovalGrantStepButKeepsCIRerun(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	run, _ := seedSoakingRun(t, st)
	if _, err := st.CreateReleaseStep(ctx, hubstore.ReleaseStep{
		StepID: run.RunID + ":grant", RunID: run.RunID, Attempt: 1, Seq: -2,
		Kind: string(releasecontrol.StepApprovalGrant), Status: hubstore.ReleaseStepSucceeded,
		ExternalRef: "relplan-1", DetailJSON: `{"grant":{"plan_approval_id":"relplan-1"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateReleaseStep(ctx, hubstore.ReleaseStep{
		StepID: run.RunID + ":a1:ci-rerun", RunID: run.RunID, Attempt: 1, Seq: -1,
		Kind: string(releasecontrol.StepCIRerun), Status: hubstore.ReleaseStepSucceeded,
		ExternalRef: "99", DetailJSON: `{}`,
	}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: &fakeReleaseRuns{},
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-runs/"+run.RunID, sup, "")
	if code != http.StatusOK {
		t.Fatalf("GET release run = %d %v, want 200", code, body)
	}
	gotSteps := listOf(body, "steps")
	var kinds []string
	for _, s := range gotSteps {
		if k, _ := s["kind"].(string); k != "" {
			kinds = append(kinds, k)
		}
	}
	if slices.Contains(kinds, string(releasecontrol.StepApprovalGrant)) {
		t.Fatalf("GET release run steps = %v, must omit %s", kinds, releasecontrol.StepApprovalGrant)
	}
	if !slices.Contains(kinds, string(releasecontrol.StepCIRerun)) {
		t.Fatalf("GET release run steps = %v, must retain %s", kinds, releasecontrol.StepCIRerun)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestReleaseRunUnfreezeIsAPersonsAndOnlyForAFinishedRun(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	run, _ := seedSoakingRun(t, st)
	runs := &fakeReleaseRuns{}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	runURL := base + actionRepoURL + "/release-runs/" + run.RunID

	if code, _ := apiJSON(t, http.MethodPost, runURL+"/unfreeze", sup, `{}`); code != http.StatusForbidden {
		t.Fatalf("supervisor unfreeze = %d, want 403", code)
	}
	// A live run keeps its freeze for its retry.
	if code, body := apiJSON(t, http.MethodPost, runURL+"/unfreeze", testToken, `{}`); code != http.StatusConflict || body["error"] != releasecontrol.CodeInvalidRunState {
		t.Fatalf("unfreeze of a soaking run = %d %v, want 409 %s", code, body, releasecontrol.CodeInvalidRunState)
	}
	run.State = hubstore.ReleaseRunCancelled
	if err := st.UpdateReleaseRunIfState(ctx, run, hubstore.ReleaseRunSoaking, run.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/unfreeze", testToken, `{"reason":"cancelled after the incident"}`); code != http.StatusOK {
		t.Fatalf("admin unfreeze of a cancelled run = %d %v, want 200", code, body)
	}
	if got := runs.recorded(); !slices.Equal(got, []string{"unfreeze " + run.RunID + " by " + ActorAdminTokenFile}) {
		t.Fatalf("controller calls = %v, want the one unfreeze", got)
	}
	// An unknown run on a write route is refused and audited.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-runs/no-such-run/cancel", testToken, `{}`); code != http.StatusNotFound || body["error"] != "release-run-not-found" {
		t.Fatalf("cancel of an unknown run = %d %v, want 404 release-run-not-found", code, body)
	}
	rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: actionReleaseRunCancel})
	if err != nil || len(rows) != 1 || rows[0].Target != "no-such-run" || rows[0].Outcome != hubstore.AuditDenied {
		t.Fatalf("cancel audit = %+v, %v; want the unknown run's refusal audited", rows, err)
	}
	if rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: actionReleaseRunUnfreeze}); err != nil || len(rows) != 2 {
		t.Fatalf("unfreeze audit = %+v, %v; want the live run's refusal and the unfreeze audited", rows, err)
	}
}

// A person signed in through OIDC steers a release run as oidc:<name>: the
// controller and the audit carry that name, also while the person owns the
// release.
//
// @spec-ref: openspec/specs/lotan/cli/release/spec.md#`lotan release run` shows and steers release runs
func TestOIDCAdminSteersAReleaseRunUnderTheirOwnName(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	run, steps := seedSoakingRun(t, st)
	runs := &fakeReleaseRuns{}
	h := startOIDCHub(t, "", Options{
		Store: st, ReleaseRuns: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	admin := as(h.session(hostA, boss), hostA)
	if r, b := h.call(http.MethodPut, hostA, actionRepoURL+"/release-owner", `{"note":"mine"}`, admin); r.StatusCode != http.StatusOK {
		t.Fatalf("OIDC admin takes the release = %d %s", r.StatusCode, b)
	}
	runURL := actionRepoURL + "/release-runs/" + run.RunID
	for _, path := range []string{"/steps/" + steps[1].StepID + "/confirm", "/resume", "/cancel"} {
		if r, b := h.call(http.MethodPost, hostA, runURL+path, `{"note":"by hand","reason":"by hand"}`, admin); r.StatusCode != http.StatusOK {
			t.Fatalf("OIDC admin POST %s = %d %s, want 200", path, r.StatusCode, b)
		}
	}
	want := []string{"confirm " + steps[1].StepID + " by oidc:boss", "resume " + run.RunID + " by oidc:boss", "cancel " + run.RunID + " by oidc:boss"}
	if got := runs.recorded(); !slices.Equal(got, want) {
		t.Fatalf("controller calls = %v, want %v", got, want)
	}
	for _, action := range []string{actionReleaseRunConfirm, actionReleaseRunResume, actionReleaseRunCancel} {
		if rows := h.audit(action); len(rows) != 1 || rows[0].ActorName != "oidc:boss" || rows[0].Outcome != AuditOK {
			t.Fatalf("%s audit = %+v, want one allowed row by oidc:boss", action, rows)
		}
	}
}

func TestReleaseRunWriteAuditsAnUnknownRunIDBoundedAndPrintable(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: &fakeReleaseRuns{},
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	raw := "run%0Aforged%00" + strings.Repeat("x", 2048)
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-runs/"+raw+"/cancel", testToken, `{}`); code != http.StatusNotFound || body["error"] != "release-run-not-found" {
		t.Fatalf("cancel of a garbage run id = %d %v, want 404 release-run-not-found", code, body)
	}
	rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: actionReleaseRunCancel})
	if err != nil || len(rows) != 1 {
		t.Fatalf("cancel audit = %+v, %v; want the refusal audited", rows, err)
	}
	for _, f := range []string{rows[0].Target, rows[0].Reason} {
		if len(f) > 300 || strings.ContainsAny(f, "\x00\n") {
			t.Fatalf("audit row = %+v, want the run id bounded and without control characters", rows[0])
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
func TestRunHoldAdmitsOnlyItsRunsFixPRsUntilAPersonTouchesTheHold(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, ReleaseHold: true, HoldReason: "soak failed",
		UpdatedBy: hubstore.DefaultHubActor, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetReleaseTrainHoldRunID(ctx, actionRepo, "run-1"); err != nil {
		t.Fatal(err)
	}
	runs := &fakeReleaseRuns{plan: &releasetrain.PlanAuthorization{
		PlanID: "plan-1", RunID: "run-1", Approved: true, ApprovedDigest: "sha256:d", CurrentDigest: "sha256:d",
		FixPRs: []int{9}, FixPRHeads: map[int]string{9: "bbb"},
	}}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 8, Title: "fix: unrelated", HeadSHA: "aaa", ChecksState: "SUCCESS"},
		{Number: 9, Title: "fix: soak regression", HeadSHA: "bbb", ChecksState: "SUCCESS"},
	}}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: prs, ReleasePlans: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	merge := func(n int, sha string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/"+strconv.Itoa(n)+"/merge", sup, `{"headSha":"`+sha+`"}`)
	}
	if code, body := merge(8, "aaa"); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("merge of another PR under the run hold = %d %v, want 409", code, body)
	}
	if code, body := merge(9, "bbb"); code != http.StatusOK {
		t.Fatalf("merge of the run's fix PR under its own hold = %d %v, want 200", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":true,"reason":"I hold it now"}`); code != http.StatusOK {
		t.Fatalf("admin holds = %d %v", code, body)
	}
	if id, err := st.GetReleaseTrainHoldRunID(ctx, actionRepo); err != nil || id != "" {
		t.Fatalf("hold_run_id after the holds route = %q, %v; want cleared", id, err)
	}
	if code, body := merge(9, "bbb"); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("fix PR under a person's hold = %d %v, want 409", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The hub stores a run's hold in one write and keeps a person's hold theirs
// With release control off the holds route behaves as before release
// control: a stale run hold is the person's once they touch the holds, even
// through deploy_hold alone (lotan-cxpa7.25).
func TestHoldsRouteTreatsAStaleRunHoldAsThePersonsWithReleaseControlOff(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, ReleaseHold: true, HoldReason: "soak failed",
		UpdatedBy: hubstore.DefaultHubActor, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetReleaseTrainHoldRunID(ctx, actionRepo, "run-1"); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":true,"reason":"cluster upgrade"}`); code != http.StatusOK {
		t.Fatalf("deploy hold = %d %v", code, body)
	}
	if id, err := st.GetReleaseTrainHoldRunID(ctx, actionRepo); err != nil || id != "" {
		t.Fatalf("hold_run_id = %q, %v; want cleared", id, err)
	}
	rt, err := st.GetReleaseTrain(ctx, actionRepo)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.DeployHold || !rt.ReleaseHold || rt.HoldReason != "cluster upgrade" || rt.UpdatedBy == hubstore.DefaultHubActor || rt.UpdatedBy == "" {
		t.Fatalf("release train = %+v, want both holds the person's with their reason", rt)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-side Release Please PR lifecycle manager
// @spec-drift-reviewed: lotan-cxpa7.14
func TestReleasePRApprovalPassesOnlyTheHoldOfTheRunThatOwnsIt(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, ReleaseHold: true, UpdatedBy: hubstore.DefaultHubActor, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetReleaseTrainHoldRunID(ctx, actionRepo, "run-1"); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(supervisorflows.ReleasePRApprovalDetails{
		Repo: actionRepo, PRNumber: 10, HeadSHA: "sha10", MergeMethod: "squash", Version: "2.0.0", BumpKind: "major", Gate: "major-release",
	})
	id := supervisorflows.ReleasePRApprovalID(actionRepo, 10, "sha10")
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: actionRepo, Kind: supervisorflows.ReleasePRMergeApprovalKind,
		TargetRef: "#10", Summary: "Merge release PR", DetailsJSON: string(raw), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{{
		Number: 10, Title: "chore(main): release 2.0.0", HeadRef: "release-please--branches--main", HeadSHA: "sha10",
		Labels: []string{"autorelease: pending"}, ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
	}}}
	runs := &fakeReleaseRuns{plan: &releasetrain.PlanAuthorization{PlanID: "plan-2", RunID: "run-2", Approved: true, ReleaseStep: true}}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: prs, ReleasePlans: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	decide := func() (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+id+"/decide", testToken, `{"decision":"approve"}`)
	}
	if code, body := decide(); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("approve another run's release PR under the hold = %d %v, want 409", code, body)
	}
	runs.mu.Lock()
	runs.plan = &releasetrain.PlanAuthorization{PlanID: "plan-1", RunID: "run-1", Approved: true, ReleaseStep: true}
	runs.mu.Unlock()
	if code, body := decide(); code != http.StatusOK {
		t.Fatalf("approve the held run's own release PR = %d %v, want 200", code, body)
	}
	if got := prs.merges(); len(got) != 1 || got[0].Number != 10 || got[0].HoldRunID != "run-1" {
		t.Fatalf("merges = %+v, want #10 through run-1's hold", got)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Ringed post-release promotion and automatic train freeze on soak failure
// @spec-drift-reviewed: lotan-cxpa7.20
// Under release control the run measures and fails its own soak: a soak
// result posted to the promotion neither passes it nor records a failure
// the run would not act on.
func TestNobodyPostsASoakResultForAReleaseControlledRepository(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-1", HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanSoaking,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-1", HubRepoID: actionRepo, PlanID: "plan-1", ReleaseTag: "v0.19.0",
		CommitSHA: testHeadSHA, Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
	}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st,
		ReleasePipelineEnabled: func(hubstore.Repo) bool { return true },
		ReleaseControlEnabled:  func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	for _, result := range []string{"healthy", "failed"} {
		for _, tok := range []string{sup, testToken} {
			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-promotions/promo-1/soak-result", tok, `{"result":"`+result+`","reason":"5xx spike"}`)
			if code != http.StatusForbidden || body["error"] != "release-control-soak" {
				t.Fatalf("%s soak result = %d %v, want 403", result, code, body)
			}
		}
	}
	if promo, err := st.GetReleasePromotion(ctx, "promo-1"); err != nil || promo.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("promotion = %+v, %v; want it still soaking", promo, err)
	}
	if plan, err := st.GetReleasePlan(ctx, "plan-1"); err != nil || plan.State != hubstore.ReleasePlanSoaking {
		t.Fatalf("plan = %+v, %v; want it still soaking, not frozen", plan, err)
	}
	if rt, err := st.GetReleaseTrain(ctx, actionRepo); err == nil && rt.ReleaseHold {
		t.Fatalf("release train = %+v, want no hold from a refused soak result", rt)
	}
	rows := auditRows(t, base, testToken, "action="+actionReleasePromoSoak)
	if !hasAudit(rows, actionReleasePromoSoak, AuditDenied, RoleSupervisor, "promo-1") {
		t.Fatalf("audit = %v, want the supervisor's denied healthy", rows)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestPlanApprovalUnderReleaseControlRefusesUndeclaredCouplingAndKeepsPatchOnly(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	plan, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-1", HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanAwaitingPlanApproval,
		RequiresPlanApproval: true, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	details, _ := json.Marshal(map[string]any{"repo": actionRepo, "plan_id": plan.PlanID, "train_kind": "batchable"})
	card, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "relplan-1", HubRepoID: actionRepo, Kind: "release-plan-approve", TargetRef: plan.PlanID,
		Summary: "approve plan", DetailsJSON: string(details), CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// A hub with release control but no plan checker approves nothing.
	_, unchecked := startServer(t, Options{
		AuthToken: testToken, Store: st,
		ReleasePipelineEnabled: func(hubstore.Repo) bool { return true },
		ReleaseControlEnabled:  func(hubstore.Repo) bool { return true },
	})
	if code, body := apiJSON(t, http.MethodPost, unchecked+"/api/v1/approvals/"+card.ApprovalID+"/decide", testToken, `{"decision":"approve"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("approve without a plan checker = %d %v, want 503", code, body)
	}
	runs := &fakeReleaseRuns{planErr: &releasecontrol.Error{Code: releasecontrol.CodeUndeclaredCoupling, Item: "#510"}}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleasePlans: runs,
		ReleasePipelineEnabled: func(hubstore.Repo) bool { return true },
		ReleaseControlEnabled:  func(hubstore.Repo) bool { return true },
	})
	decide := func() (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+card.ApprovalID+"/decide", testToken, `{"decision":"approve"}`)
	}
	code, body := decide()
	if code != http.StatusConflict || body["error"] != releasecontrol.CodeUndeclaredCoupling {
		t.Fatalf("approve with an undeclared coupling = %d %v, want 409 %s", code, body, releasecontrol.CodeUndeclaredCoupling)
	}
	if rows := auditRows(t, base, testToken, "action=approval.decide"); len(rows) == 0 || !strings.Contains(jsonOf(t, rows[0]), "#510") {
		t.Fatalf("decide audit = %v, want the refused item named", rows)
	}
	runs.mu.Lock()
	runs.planErr = nil
	runs.mu.Unlock()
	if code, body := decide(); code != http.StatusOK {
		t.Fatalf("approve a declared plan = %d %v, want 200", code, body)
	}
	rt, err := st.GetReleaseTrain(ctx, actionRepo)
	if err == nil && rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train after the plan approval = %+v, want patch-only (the plan authorizes its PRs)", rt)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestApprovedPlanAdmitsOnlyItsGreenReviewedPRsInPatchOnly(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	runs := &fakeReleaseRuns{}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 11, Title: "feat: planned capability", HeadSHA: "aaa", ChecksState: "SUCCESS"},
		{Number: 12, Title: "feat: unplanned capability", HeadSHA: "bbb", ChecksState: "SUCCESS"},
	}}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: prs, ReleasePlans: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	plan := func(edit func(*releasetrain.PlanAuthorization)) *releasetrain.PlanAuthorization {
		a := &releasetrain.PlanAuthorization{
			PlanID: "plan-1", RunID: "run-1", Approved: true, ApprovedDigest: "sha256:d", CurrentDigest: "sha256:d", PRs: []int{11},
		}
		if edit != nil {
			edit(a)
		}
		return a
	}
	for _, tc := range []struct {
		name     string
		plan     *releasetrain.PlanAuthorization
		pr       int
		head     string
		wantCode int
		wantErr  string
	}{
		{"unplanned feat", plan(nil), 12, "bbb", http.StatusConflict, "release-train-blocked"},
		{"digest changed", plan(func(a *releasetrain.PlanAuthorization) { a.CurrentDigest = "sha256:edited" }), 11, "aaa",
			http.StatusConflict, releasetrain.ReasonPlanDigestChanged},
		{"combined review missing", plan(func(a *releasetrain.PlanAuthorization) {
			a.Reviews = []releasetrain.CombinedReview{{PR: 11, Required: true}}
		}), 11, "aaa", http.StatusConflict, releasetrain.ReasonCombinedReviewRequired},
		{"planned green feat", plan(nil), 11, "aaa", http.StatusOK, ""},
	} {
		runs.mu.Lock()
		runs.plan = tc.plan
		runs.mu.Unlock()
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/"+strconv.Itoa(tc.pr)+"/merge", sup, `{"headSha":"`+tc.head+`"}`)
		if code != tc.wantCode || (tc.wantErr != "" && body["error"] != tc.wantErr) {
			t.Fatalf("%s: merge #%d = %d %v, want %d %s", tc.name, tc.pr, code, body, tc.wantCode, tc.wantErr)
		}
	}
	if got := prs.merges(); len(got) != 1 || got[0].Number != 11 {
		t.Fatalf("merges = %+v, want only the planned #11", got)
	}
	rt, err := releaseTrain(ctx, st, actionRepo)
	if err != nil || rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train after the planned merge = %+v, %v; want patch-only", rt, err)
	}
}

// seedFrozenPlan stores a frozen plan of actionRepo.
func seedFrozenPlan(t *testing.T, st hubstore.Store, planID string) {
	t.Helper()
	if _, err := st.PutReleasePlan(context.Background(), hubstore.ReleasePlan{
		PlanID: planID, HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanFrozen, FreezeReason: "supervisor: stop",
	}); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
func TestReleasePlanUnfreezeIsAnAdminsAuditedActionUnderReleaseControl(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	seedFrozenPlan(t, st, "plan-f")
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-a", HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanActive,
	}); err != nil {
		t.Fatal(err)
	}
	runs := &fakeReleaseRuns{}
	var enabled atomic.Bool
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return enabled.Load() },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	plans := base + actionRepoURL + "/release-plans/"

	// Without release control the route changes nothing.
	if code, body := apiJSON(t, http.MethodPost, plans+"plan-f/unfreeze", testToken, `{"reason":"thaw"}`); code != http.StatusConflict || body["error"] != "release-control-disabled" {
		t.Fatalf("unfreeze without release control = %d %v, want 409 release-control-disabled", code, body)
	}
	enabled.Store(true)
	if code, _ := apiJSON(t, http.MethodPost, plans+"plan-f/unfreeze", sup, `{}`); code != http.StatusForbidden {
		t.Fatalf("supervisor unfreeze = %d, want 403", code)
	}
	if code, body := apiJSON(t, http.MethodPost, plans+"plan-a/unfreeze", testToken, `{}`); code != http.StatusConflict || body["error"] != "invalid-plan-state" {
		t.Fatalf("unfreeze of an active plan = %d %v, want 409 invalid-plan-state", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, plans+"no-such-plan/unfreeze", testToken, `{}`); code != http.StatusNotFound {
		t.Fatalf("unfreeze of an unknown plan = %d %v, want 404", code, body)
	}
	if got := runs.recorded(); len(got) != 0 {
		t.Fatalf("controller calls = %v, want none for refused requests", got)
	}

	// Another admin owns the release: the admin token is warned and audited.
	other := mint(t, st, "aaron", RoleAdmin)
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", other, `{"note":"mine"}`); code != http.StatusOK {
		t.Fatalf("take release = %d %v", code, body)
	}
	code, body := apiJSON(t, http.MethodPost, plans+"plan-f/unfreeze", testToken, `{"reason":"the run needs its plan back"}`)
	if warnings, _ := body["warnings"].([]any); code != http.StatusOK || len(warnings) != 1 || !strings.HasPrefix(warnings[0].(string), "release-owned-by:") {
		t.Fatalf("non-owner admin unfreeze = %d %v, want 200 with an owner warning", code, body)
	}
	if got := runs.recorded(); !slices.Equal(got, []string{"unfreeze plan plan-f by " + ActorAdminTokenFile}) {
		t.Fatalf("controller calls = %v, want the one unfreeze", got)
	}
	all, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: actionReleasePlanUnfreeze})
	var rows, denied []hubstore.AuditEntry
	for _, e := range all {
		switch e.Outcome {
		case hubstore.AuditOK:
			rows = append(rows, e)
		case hubstore.AuditDenied:
			denied = append(denied, e)
		}
	}
	if err != nil || len(rows) != 1 || rows[0].ActorName != ActorAdminTokenFile || rows[0].Target != "plan-f" ||
		rows[0].Reason != "the run needs its plan back" || !strings.Contains(rows[0].DetailJSON, "aaron") || !strings.Contains(rows[0].DetailJSON, `"from":"frozen"`) {
		t.Fatalf("unfreeze audit = %+v, %v; want the actor, reason, owner conflict and from state", rows, err)
	}
	if len(denied) < 3 {
		t.Fatalf("refused unfreeze audits = %+v; want each refusal audited", denied)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Human roles are denied by default
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Dangerous actions need a recent sign-in
func TestOIDCReleasePlanUnfreezeIsAdminOnlyAndNeedsARecentSignIn(t *testing.T) {
	runs := &fakeReleaseRuns{}
	h := startOIDCHub(t, "", Options{ReleaseRuns: runs, ReleaseControlEnabled: func(hubstore.Repo) bool { return true }})
	seedRepo(t, h.st)
	seedFrozenPlan(t, h.st, "plan-f")
	path := actionRepoURL + "/release-plans/plan-f/unfreeze"
	op := h.session(hostA, ada)
	admin := h.session(hostA, boss)

	if r, b := h.call(http.MethodPost, hostA, path, `{}`, as(op, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
		t.Fatalf("operator unfreeze = %d %s, want 403 %s", r.StatusCode, b, codeForbiddenRole)
	}
	h.clock.advance(2 * time.Hour)
	if r, b := h.call(http.MethodPost, hostA, path, `{}`, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("stale admin unfreeze = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	if got := runs.recorded(); len(got) != 0 {
		t.Fatalf("controller calls = %v, want none", got)
	}
	if r, b := h.call(http.MethodPost, hostA, path, `{}`, as(h.session(hostA, boss), hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("recently signed-in admin unfreeze = %d %s, want 200", r.StatusCode, b)
	}
	if got := runs.recorded(); !slices.Equal(got, []string{"unfreeze plan plan-f by oidc:boss"}) {
		t.Fatalf("controller calls = %v, want the admin's unfreeze", got)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// A plan of another repository is not found through this repository's URL.
func TestReleasePlanUnfreezeRefusesAPlanOfAnotherRepository(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: otherRepo, RepoName: otherRepo}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-b", HubRepoID: otherRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanFrozen, FreezeReason: "supervisor: stop",
	}); err != nil {
		t.Fatal(err)
	}
	runs := &fakeReleaseRuns{}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-plans/plan-b/unfreeze", testToken, `{}`)
	if code != http.StatusNotFound || body["error"] != "release-plan-not-found" {
		t.Fatalf("unfreeze of another repository's plan = %d %v, want 404 release-plan-not-found", code, body)
	}
	if got := runs.recorded(); len(got) != 0 {
		t.Fatalf("controller calls = %v, want none", got)
	}
	if p, err := st.GetReleasePlan(ctx, "plan-b"); err != nil || p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("other repository's plan = %+v, %v; want still frozen", p, err)
	}
}

func TestReleaseRunSupervisorResumeAndRerunFailedJobsMatrixAndAudit(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: otherRepo, RepoName: otherRepo}); err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: "plan-1", HubRepoID: actionRepo, Attempt: 1, State: hubstore.ReleaseRunRetrying,
		ControlJSON: testPlannedControl, ControlDigest: "sha256:approved",
	})
	if err != nil {
		t.Fatal(err)
	}
	soakingRun, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: "plan-2", HubRepoID: actionRepo, Attempt: 1, State: hubstore.ReleaseRunSoaking,
		ControlJSON: testPlannedControl, ControlDigest: "sha256:approved",
	})
	if err != nil {
		t.Fatal(err)
	}
	runs := &fakeReleaseRuns{}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup-app", RoleSupervisor, actionRepo)
	otherSup := mint(t, st, "sup-other", RoleSupervisor, otherRepo)
	worker := mint(t, st, "worker-app", RoleWorker, actionRepo)
	runURL := base + actionRepoURL + "/release-runs/" + run.RunID
	soakingURL := base + actionRepoURL + "/release-runs/" + soakingRun.RunID

	// --- Supervisor resume matrix ---
	// 1. retry=true -> 403 audited with reason + refusal detail.
	if code, body := apiJSON(t, http.MethodPost, runURL+"/resume", sup, `{"retry":true,"reason":"want retry"}`); code != http.StatusForbidden || body["error"] != codeReleaseRunSupervisorDenied || body["message"] != "supervisor may not resume with retry=true" {
		t.Fatalf("supervisor resume retry=true = %d %v, want 403 %s with refusal message", code, body, codeReleaseRunSupervisorDenied)
	}
	// 2. missing reason -> 400 audited.
	if code, body := apiJSON(t, http.MethodPost, runURL+"/resume", sup, `{}`); code != http.StatusBadRequest || body["error"] != "bad-request" {
		t.Fatalf("supervisor resume empty reason = %d %v, want 400 bad-request", code, body)
	}
	// 3. wrong state (soaking) -> 403 audited with reason + refusal detail.
	wantSoakingMsg := "release run " + soakingRun.RunID + " is in state soaking (supervisor may resume only from retrying or needs_human)"
	if code, body := apiJSON(t, http.MethodPost, soakingURL+"/resume", sup, `{"reason":"gate green"}`); code != http.StatusForbidden || body["error"] != codeReleaseRunSupervisorDenied || body["message"] != wantSoakingMsg {
		t.Fatalf("supervisor resume soaking = %d %v, want 403 %s with message %q", code, body, codeReleaseRunSupervisorDenied, wantSoakingMsg)
	}
	// 4. wrong repo -> 403; worker -> 403 (audited as api.request).
	if code, _ := apiJSON(t, http.MethodPost, runURL+"/resume", otherSup, `{"reason":"gate green"}`); code != http.StatusForbidden {
		t.Fatalf("foreign supervisor resume = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, runURL+"/resume", worker, `{"reason":"gate green"}`); code != http.StatusForbidden {
		t.Fatalf("worker resume = %d, want 403", code)
	}
	// 5. controller refusal (409) -> verbatim message in body and audit detail.refusal, supervisor reason in ev.Reason.
	runs.mu.Lock()
	runs.err = &ReleaseRunRefusal{Status: http.StatusConflict, Code: "release-run-gate-not-green", Message: "main_ci is not green at failed commit abc1234"}
	runs.mu.Unlock()
	if code, body := apiJSON(t, http.MethodPost, runURL+"/resume", sup, `{"reason":"checked ci"}`); code != http.StatusConflict || body["error"] != "release-run-gate-not-green" || body["message"] != "main_ci is not green at failed commit abc1234" {
		t.Fatalf("supervisor resume gate not green = %d %v, want 409 with verbatim message", code, body)
	}
	// 6. allowed supervisor resume with reason -> 200 audited.
	runs.mu.Lock()
	runs.err = nil
	runs.mu.Unlock()
	if code, body := apiJSON(t, http.MethodPost, runURL+"/resume", sup, `{"reason":"main_ci green at abc1234"}`); code != http.StatusOK {
		t.Fatalf("supervisor resume allowed = %d %v, want 200", code, body)
	}
	// 7. admin resume still allows empty note (A5) and retry=true.
	if code, body := apiJSON(t, http.MethodPost, runURL+"/resume", testToken, `{}`); code != http.StatusOK {
		t.Fatalf("admin resume empty note = %d %v, want 200", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/resume", testToken, `{"retry":true}`); code != http.StatusOK {
		t.Fatalf("admin resume retry=true = %d %v, want 200", code, body)
	}

	resumeRows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: actionReleaseRunResume})
	if err != nil {
		t.Fatal(err)
	}
	if len(resumeRows) != 7 {
		t.Fatalf("resume audit rows = %d, want 7 (4 denials + 3 allows): %+v", len(resumeRows), resumeRows)
	}
	foundRetryRefusal := false
	foundWrongStateRefusal := false
	foundGateRefusal := false
	foundSupOK := false
	for _, row := range resumeRows {
		var detail map[string]any
		_ = json.Unmarshal([]byte(row.DetailJSON), &detail)
		if row.Outcome == AuditDenied && row.Reason == "want retry" && detail["refusal"] == "supervisor may not resume with retry=true" {
			foundRetryRefusal = true
		}
		if row.Outcome == AuditDenied && row.Reason == "gate green" && detail["refusal"] == wantSoakingMsg {
			foundWrongStateRefusal = true
		}
		if row.Outcome == AuditDenied && row.Reason == "checked ci" && detail["refusal"] == "main_ci is not green at failed commit abc1234" {
			foundGateRefusal = true
		}
		if row.Outcome == AuditOK && row.ActorName == "sup-app" && row.Reason == "main_ci green at abc1234" {
			foundSupOK = true
		}
	}
	if !foundRetryRefusal || !foundWrongStateRefusal || !foundGateRefusal {
		t.Fatalf("resume audit missing denied rows (retry=%v wrongState=%v gate=%v): %+v", foundRetryRefusal, foundWrongStateRefusal, foundGateRefusal, resumeRows)
	}
	if !foundSupOK {
		t.Fatalf("resume audit missing ok row for supervisor with reason: %+v", resumeRows)
	}

	// --- rerun-failed-jobs matrix ---
	// 1. strict JSON rejects unknown fields -> 400.
	if code, _ := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", sup, `{"workflowRunId":900,"reason":"flaky","extra":1}`); code != http.StatusBadRequest {
		t.Fatalf("rerun-failed-jobs unknown field = %d, want 400", code)
	}
	// 2. non-positive workflowRunId -> 400 audited.
	if code, _ := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", sup, `{"workflowRunId":0,"reason":"flaky"}`); code != http.StatusBadRequest {
		t.Fatalf("rerun-failed-jobs workflowRunId=0 = %d, want 400", code)
	}
	// 3. missing reason -> 400 audited.
	if code, _ := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", sup, `{"workflowRunId":900,"reason":"  "}`); code != http.StatusBadRequest {
		t.Fatalf("rerun-failed-jobs empty reason = %d, want 400", code)
	}
	// 4. wrong repo -> 403; worker -> 403.
	if code, _ := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", otherSup, `{"workflowRunId":900,"reason":"flaky"}`); code != http.StatusForbidden {
		t.Fatalf("foreign supervisor rerun-failed-jobs = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", worker, `{"workflowRunId":900,"reason":"flaky"}`); code != http.StatusForbidden {
		t.Fatalf("worker rerun-failed-jobs = %d, want 403", code)
	}
	// 5. controller refusal -> 409 audited with reason + detail.refusal.
	runs.mu.Lock()
	runs.err = &ReleaseRunRefusal{Status: http.StatusConflict, Code: "release-run-rerun-exhausted", Message: "attempt 1 already reran workflow run 900"}
	runs.mu.Unlock()
	if code, body := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", sup, `{"workflowRunId":901,"reason":"retry ci"}`); code != http.StatusConflict || body["error"] != "release-run-rerun-exhausted" || body["message"] != "attempt 1 already reran workflow run 900" {
		t.Fatalf("rerun-failed-jobs exhausted = %d %v, want 409 verbatim", code, body)
	}
	// 6. allowed for supervisor and admin -> 200 audited.
	runs.mu.Lock()
	runs.err = nil
	runs.mu.Unlock()
	if code, body := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", sup, `{"workflowRunId":900,"reason":"rc_qualify raced"}`); code != http.StatusOK {
		t.Fatalf("supervisor rerun-failed-jobs allowed = %d %v, want 200", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", testToken, `{"workflowRunId":900,"reason":"admin rerun"}`); code != http.StatusOK {
		t.Fatalf("admin rerun-failed-jobs allowed = %d %v, want 200", code, body)
	}

	rerunRows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: actionReleaseRunRerunFailedJobs})
	if err != nil {
		t.Fatal(err)
	}
	if len(rerunRows) != 5 {
		t.Fatalf("rerun-failed-jobs audit rows = %d, want 5 (3 denials + 2 allows): %+v", len(rerunRows), rerunRows)
	}
	foundRerunRefusal := false
	foundRerunOK := false
	for _, row := range rerunRows {
		var detail map[string]any
		_ = json.Unmarshal([]byte(row.DetailJSON), &detail)
		if row.Outcome == AuditDenied && row.Reason == "retry ci" && detail["refusal"] == "attempt 1 already reran workflow run 900" {
			foundRerunRefusal = true
		}
		if row.Outcome == AuditOK && row.ActorName == "sup-app" && row.Reason == "rc_qualify raced" {
			foundRerunOK = true
		}
	}
	if !foundRerunRefusal || !foundRerunOK {
		t.Fatalf("rerun-failed-jobs audit missing expected refusal/ok rows: %+v", rerunRows)
	}

	// Worker attempts on release steering routes must write denied api.request audit rows.
	reqRows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: "api.request"})
	if err != nil {
		t.Fatal(err)
	}
	foundWorkerResume := false
	foundWorkerRerun := false
	for _, row := range reqRows {
		if row.Outcome != AuditDenied || row.ActorName != "worker-app" || row.ActorRole != RoleWorker || row.HubRepoID != actionRepo {
			continue
		}
		if strings.HasSuffix(row.Target, "/resume") {
			foundWorkerResume = true
		}
		if strings.HasSuffix(row.Target, "/rerun-failed-jobs") {
			foundWorkerRerun = true
		}
	}
	if !foundWorkerResume || !foundWorkerRerun {
		t.Fatalf("worker steering api.request audit missing (resume=%v rerun=%v): %+v", foundWorkerResume, foundWorkerRerun, reqRows)
	}
}

func TestReleaseRunSupervisorEarlyRefusalsPreserveReasonAndRefusalDetail(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: "plan-1", HubRepoID: actionRepo, Attempt: 1, State: hubstore.ReleaseRunRetrying,
		ControlJSON: testPlannedControl, ControlDigest: "sha256:approved",
	})
	if err != nil {
		t.Fatal(err)
	}
	var enabled atomic.Bool
	enabled.Store(true)
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: &fakeReleaseRuns{},
		ReleaseControlEnabled: func(hubstore.Repo) bool { return enabled.Load() },
	})
	sup := mint(t, st, "sup-app", RoleSupervisor, actionRepo)
	ownerAdmin := mint(t, st, "aaron", RoleAdmin)
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", ownerAdmin, `{"note":"taking over"}`); code != http.StatusOK {
		t.Fatalf("take release owner = %d %v", code, body)
	}

	routes := []struct {
		name   string
		suffix string
		action string
		body   func(reason string) string
	}{
		{
			name:   "resume",
			suffix: "/resume",
			action: actionReleaseRunResume,
			body:   func(reason string) string { return `{"reason":"` + reason + `"}` },
		},
		{
			name:   "rerun-failed-jobs",
			suffix: "/rerun-failed-jobs",
			action: actionReleaseRunRerunFailedJobs,
			body:   func(reason string) string { return `{"workflowRunId":900,"reason":"` + reason + `"}` },
		},
	}

	cases := []struct {
		name          string
		runID         string
		controlOn     bool
		wantStatus    int
		wantCode      string
		wantRefusal   string
		wantOwnerName string
	}{
		{
			name:          "owned-by-admin",
			runID:         run.RunID,
			controlOn:     true,
			wantStatus:    http.StatusConflict,
			wantCode:      codeReleaseOwnedByOther,
			wantRefusal:   "owned by aaron",
			wantOwnerName: "aaron",
		},
		{
			name:        "run-not-found",
			runID:       "no-such-run",
			controlOn:   true,
			wantStatus:  http.StatusNotFound,
			wantCode:    "release-run-not-found",
			wantRefusal: "no such release run: no-such-run",
		},
		{
			name:        "control-disabled",
			runID:       run.RunID,
			controlOn:   false,
			wantStatus:  http.StatusConflict,
			wantCode:    "release-control-disabled",
			wantRefusal: "release control is not enabled",
		},
	}

	for _, route := range routes {
		for _, tc := range cases {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				enabled.Store(tc.controlOn)
				reason := "sup reason " + route.name + " " + tc.name
				url := base + actionRepoURL + "/release-runs/" + tc.runID + route.suffix
				code, body := apiJSON(t, http.MethodPost, url, sup, route.body(reason))
				if code != tc.wantStatus || body["error"] != tc.wantCode {
					t.Fatalf("POST %s = %d %v, want %d %s", url, code, body, tc.wantStatus, tc.wantCode)
				}
				rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: route.action})
				if err != nil || len(rows) == 0 {
					t.Fatalf("ListAudit(%s) = %+v, %v", route.action, rows, err)
				}
				var matched *hubstore.AuditEntry
				for i := range rows {
					if rows[i].Reason == reason {
						matched = &rows[i]
						break
					}
				}
				if matched == nil {
					t.Fatalf("no audit row preserved supervisor reason %q; rows=%+v", reason, rows)
				}
				if matched.Outcome != AuditDenied {
					t.Fatalf("outcome = %q, want %q", matched.Outcome, AuditDenied)
				}
				var detail map[string]any
				if err := json.Unmarshal([]byte(matched.DetailJSON), &detail); err != nil {
					t.Fatalf("unmarshal detail %q: %v", matched.DetailJSON, err)
				}
				refusal, _ := detail["refusal"].(string)
				if !strings.Contains(refusal, tc.wantRefusal) {
					t.Fatalf("detail.refusal = %q, want substring %q (detail=%v)", refusal, tc.wantRefusal, detail)
				}
				if tc.wantOwnerName != "" && detail["ownerName"] != tc.wantOwnerName {
					t.Fatalf("detail.ownerName = %v, want %q (detail=%v)", detail["ownerName"], tc.wantOwnerName, detail)
				}
			})
		}
	}
}

func TestReleaseRunSupervisorOversizeNoteIsAudited(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: "plan-1", HubRepoID: actionRepo, Attempt: 1, State: hubstore.ReleaseRunRetrying,
		ControlJSON: testPlannedControl, ControlDigest: "sha256:approved",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: &fakeReleaseRuns{},
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup-app", RoleSupervisor, actionRepo)
	oversize := strings.Repeat("a", maxReleaseReasonBytes+50)
	runURL := base + actionRepoURL + "/release-runs/" + run.RunID

	for _, tc := range []struct {
		name   string
		suffix string
		action string
		body   string
	}{
		{"resume", "/resume", actionReleaseRunResume, `{"reason":"` + oversize + `"}`},
		{"rerun-failed-jobs", "/rerun-failed-jobs", actionReleaseRunRerunFailedJobs, `{"workflowRunId":900,"reason":"` + oversize + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := apiJSON(t, http.MethodPost, runURL+tc.suffix, sup, tc.body)
			if code != http.StatusBadRequest || body["error"] != "bad-request" {
				t.Fatalf("oversize %s = %d %v, want 400 bad-request", tc.name, code, body)
			}
			rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: tc.action})
			if err != nil || len(rows) != 1 {
				t.Fatalf("audit rows for %s = %+v, %v; want 1 denied row", tc.action, rows, err)
			}
			row := rows[0]
			if row.Outcome != AuditDenied || row.Reason == "" || len(row.Reason) > maxReleaseReasonBytes {
				t.Fatalf("audit row = %+v, want denied with bounded non-empty reason", row)
			}
			var detail map[string]any
			if err := json.Unmarshal([]byte(row.DetailJSON), &detail); err != nil {
				t.Fatalf("unmarshal detail %q: %v", row.DetailJSON, err)
			}
			if refusal, _ := detail["refusal"].(string); !strings.Contains(refusal, "over 1024 bytes") {
				t.Fatalf("detail.refusal = %q, want size-limit refusal", refusal)
			}
		})
	}
}

func TestReleaseRunSupervisorReasonSanitizesControlChars(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: "plan-1", HubRepoID: actionRepo, Attempt: 1, State: hubstore.ReleaseRunRetrying,
		ControlJSON: testPlannedControl, ControlDigest: "sha256:approved",
	})
	if err != nil {
		t.Fatal(err)
	}
	runs := &fakeReleaseRuns{}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup-app", RoleSupervisor, actionRepo)
	runURL := base + actionRepoURL + "/release-runs/" + run.RunID
	rawReason := "flaky\x00job\nforged\r\x1b[31mred\u202eoverride"

	resumePayload, _ := json.Marshal(map[string]any{"reason": rawReason})
	if code, body := apiJSON(t, http.MethodPost, runURL+"/resume", sup, string(resumePayload)); code != http.StatusOK {
		t.Fatalf("resume with control chars = %d %v, want 200", code, body)
	}
	rerunPayload, _ := json.Marshal(map[string]any{"workflowRunId": 900, "reason": rawReason})
	if code, body := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", sup, string(rerunPayload)); code != http.StatusOK {
		t.Fatalf("rerun-failed-jobs with control chars = %d %v, want 200", code, body)
	}

	isUnsafe := func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }
	for _, tc := range []struct {
		action string
		passed string
	}{
		{actionReleaseRunResume, runs.resumeNotes[0]},
		{actionReleaseRunRerunFailedJobs, runs.rerunReasons[0]},
	} {
		rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: tc.action})
		if err != nil || len(rows) != 1 {
			t.Fatalf("audit rows for %s = %+v, %v; want 1", tc.action, rows, err)
		}
		got := rows[0].Reason
		if strings.ContainsFunc(got, isUnsafe) || !strings.Contains(got, "flaky") || !strings.Contains(got, "forged") || !strings.Contains(got, "override") {
			t.Fatalf("%s audit Reason = %q, want control/format chars removed and text preserved", tc.action, got)
		}
		if tc.passed != got || strings.ContainsFunc(tc.passed, isUnsafe) {
			t.Fatalf("%s controller reason = %q, audit Reason = %q; want both sanitized identically", tc.action, tc.passed, got)
		}
	}

	// A reason containing only control or format characters sanitizes to empty and is rejected.
	for _, raw := range []string{"\x00\n\x1b", "\u202e"} {
		onlyCtrl, _ := json.Marshal(map[string]any{"reason": raw})
		if code, _ := apiJSON(t, http.MethodPost, runURL+"/resume", sup, string(onlyCtrl)); code != http.StatusBadRequest {
			t.Fatalf("resume control/format-only reason %q = %d, want 400", raw, code)
		}
		onlyCtrlRerun, _ := json.Marshal(map[string]any{"workflowRunId": 900, "reason": raw})
		if code, _ := apiJSON(t, http.MethodPost, runURL+"/rerun-failed-jobs", sup, string(onlyCtrlRerun)); code != http.StatusBadRequest {
			t.Fatalf("rerun-failed-jobs control/format-only reason %q = %d, want 400", raw, code)
		}
	}
}
