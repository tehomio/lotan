package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
)

const (
	rcAdminToken  = "rc-admin-token"
	rcOperatorWF  = "release_tf_vault_prod.yml"
	rcOperatorRun = "555"
)

// hub serves the rig's store through the real hub routes with the rig's
// controller wired as the release controller, plan source and checker,
// and every bearer token on the release step routes verified as a
// workflow_dispatch run of the operator target's workflow.
func (g *rcRig) hub(t *testing.T) string {
	t.Helper()
	srv := hubserver.New(hubserver.Options{
		AuthToken: rcAdminToken, Store: g.st, Now: g.clk.now,
		ReleasePipelineEnabled: g.c.Controls, ReleaseControlEnabled: g.c.Controls,
		ReleaseRuns: hubsupervisor.NewReleaseRunAPI(g.c), ReleasePlans: g.c,
		ReleaseOIDC: fakeOIDC{claims: hubserver.OIDCClaims{
			Repository: rcTevel, Ref: "refs/heads/main", WorkflowRef: rcTevel + "/.github/workflows/" + rcOperatorWF + "@refs/heads/main",
			EventName: hubserver.ReleaseStepEvent, RunID: rcOperatorRun,
		}},
		ReleaseOperatorTargets: func(name string) (hubserver.ReleaseOperatorTarget, bool) {
			return hubserver.ReleaseOperatorTarget{Repository: rcTevel, Workflow: rcOperatorWF}, name == "tf/vault-prod"
		},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

func rcCall(t *testing.T, method, url, token, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
// @spec-drift-reviewed: lotan-cxpa7.19
func TestTheHubClaimRouteAcceptsTheNonceTheControllerDispatched(t *testing.T) {
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"merge"}],"databaseRollback"`, 1))
	run := g.attach(t)
	for range 10 {
		if g.f.count("dispatch") > 0 {
			break
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if len(g.f.inputs) != 1 {
		t.Fatalf("calls = %v, want the operator workflow dispatched once", g.f.calls)
	}
	in := g.f.inputs[0]
	base := g.hub(t)
	stepURL := base + "/api/v1/release-steps/" + in["step_id"]

	if code, body := rcCall(t, http.MethodPost, stepURL+"/claim", "oidc", `{"nonce":"forged"}`); code != http.StatusUnauthorized {
		t.Fatalf("forged claim = %d %v, want 401", code, body)
	}
	if code, body := rcCall(t, http.MethodPost, stepURL+"/claim", "oidc", `{"nonce":"`+in["nonce"]+`"}`); code != http.StatusOK || body["externalRef"] != rcOperatorRun {
		t.Fatalf("claim with the dispatched nonce = %d %v, want 200", code, body)
	}
	if code, body := rcCall(t, http.MethodPost, stepURL+"/result", "oidc", `{"status":"planned","plan":{"add":1,"change":0,"destroy":0,"addresses":["vault_mount.kv"]}}`); code != http.StatusOK {
		t.Fatalf("planned report = %d %v, want 200", code, body)
	}
	// The job finishes; the controller records that while the step is
	// still running and keeps what the routes wrote.
	g.f.setWorkflowRuns(rcTevel, rcOperatorWF, github.WorkflowRun{DatabaseID: 555, Status: "completed", Conclusion: "success"})
	g.tick(t)
	step := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	var detail map[string]json.RawMessage
	if err := json.Unmarshal([]byte(step.DetailJSON), &detail); err != nil {
		t.Fatal(err)
	}
	if detail["claim"] == nil || detail["plan"] == nil || detail["job_done_at"] == nil {
		t.Fatalf("step detail = %s, want the claim and plan kept beside the controller's job_done_at", step.DetailJSON)
	}
	if code, body := rcCall(t, http.MethodPost, stepURL+"/result", "oidc", `{"status":"succeeded","summary":"applied"}`); code != http.StatusOK {
		t.Fatalf("succeeded report = %d %v, want 200", code, body)
	}

	code, view := rcCall(t, http.MethodGet, base+"/api/v1/repos/"+repoID+"/release-runs/"+run.RunID, rcAdminToken, "")
	if code != http.StatusOK {
		t.Fatalf("run view = %d %v", code, view)
	}
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), hubserver.ReleaseStepNonceHashKey) || !strings.Contains(string(raw), `"claim"`) {
		t.Fatalf("run view = %s, want the claim shown and the nonce hash withheld", raw)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunQualifying, 5)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator claims and release pull request merges read the holds at that moment
// P3-3: When a 409 claim refusal records claim_held and the hold lifts before
// the controller ticks (even past ReleaseOperatorClaimTimeout), awaitClaim reads
// claim_held, returns the step to pending once the job completes, and
// re-dispatches with a fresh nonce instead of failing with 'no job claimed'.
func TestTheHubClaimRefusalWritesClaimHeldAndControllerRedispatchesWithoutActiveHold(t *testing.T) {
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"merge"}],"databaseRollback"`, 1))
	run := g.attach(t)
	for range 10 {
		if g.f.count("dispatch") > 0 {
			break
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if len(g.f.inputs) != 1 {
		t.Fatalf("calls = %v, want the operator workflow dispatched once", g.f.calls)
	}
	in1 := g.f.inputs[0]
	op1 := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	firstNonceHash, _ := stepDetail(t, op1)[hubserver.ReleaseStepNonceHashKey].(string)
	if firstNonceHash == "" {
		t.Fatalf("first dispatch has empty nonce_hash")
	}

	// Brief hold arrives, the dispatched job's claim hits 409 and records claim_held,
	// then the hold lifts before the controller ever ticks.
	base := g.hub(t)
	stepURL := base + "/api/v1/release-steps/" + in1["step_id"]
	setPersonHold(t, g, false, true)
	if code, body := rcCall(t, http.MethodPost, stepURL+"/claim", "oidc", `{"nonce":"`+in1["nonce"]+`"}`); code != http.StatusConflict {
		t.Fatalf("claim while held = %d %v, want 409", code, body)
	}
	if held, _ := stepDetail(t, g.steps(t, run.RunID, 1)["operator:tf/vault-prod"])[hubserver.ReleaseStepClaimHeldKey].(string); held == "" {
		t.Fatalf("step detail missing %q after 409 claim refusal", hubserver.ReleaseStepClaimHeldKey)
	}
	setPersonHold(t, g, false, false)

	// The refused job completes; advance past the 15m claim timeout with NO hold set.
	g.f.setWorkflowRuns(rcTevel, rcOperatorWF, github.WorkflowRun{
		DatabaseID: 555, Event: "workflow_dispatch", Status: "completed", Conclusion: "failure", CreatedAt: g.clk.now(),
	})
	g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseOperatorClaimTimeout + 5*time.Minute)
	g.tick(t)

	// awaitClaim must read claim_held, reset dispatched -> pending, and NOT fail the step.
	opPending := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	if opPending.Status != hubstore.ReleaseStepPending {
		t.Fatalf("operator step after claim_held tick = %s (%s), want pending", opPending.Status, opPending.DetailJSON)
	}
	if d := stepDetail(t, opPending); d[hubserver.ReleaseStepClaimHeldKey] != nil || d[hubserver.ReleaseStepNonceHashKey] != nil || d["failure"] != nil {
		t.Fatalf("pending step detail = %v, want claim_held, nonce_hash, and failure cleared", d)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunMerging {
		t.Fatalf("run = %s after claim_held reset, want merging (not needs_human)", got.State)
	}

	// Next tick re-dispatches with a fresh nonce; the fresh job claims and succeeds.
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if len(g.f.inputs) != 2 {
		t.Fatalf("dispatches = %d (%v), want 2", len(g.f.inputs), g.f.calls)
	}
	in2 := g.f.inputs[1]
	if in2["nonce"] == "" || in2["nonce"] == in1["nonce"] {
		t.Fatalf("second dispatch nonce = %q, want fresh nonce different from %q", in2["nonce"], in1["nonce"])
	}
	op2 := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	secondNonceHash, _ := stepDetail(t, op2)[hubserver.ReleaseStepNonceHashKey].(string)
	if op2.Status != hubstore.ReleaseStepDispatched || secondNonceHash == "" || secondNonceHash == firstNonceHash {
		t.Fatalf("redispatched step = %s (nonce_hash=%q), want dispatched with fresh nonce_hash", op2.Status, secondNonceHash)
	}
	if code, body := rcCall(t, http.MethodPost, stepURL+"/claim", "oidc", `{"nonce":"`+in2["nonce"]+`"}`); code != http.StatusOK {
		t.Fatalf("claim with fresh nonce = %d %v, want 200", code, body)
	}
	if code, body := rcCall(t, http.MethodPost, stepURL+"/result", "oidc", `{"status":"succeeded","summary":"applied"}`); code != http.StatusOK {
		t.Fatalf("succeeded report = %d %v, want 200", code, body)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunQualifying, 5)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// @spec-drift-reviewed: lotan-cxpa7.19
func TestReleaseRunRoutesResumeIntoARetryAndRefuseStaleSteering(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"rollout"}],"databaseRollback"`, 1))
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	// No job claims the operator step: the run asks a person.
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 60)
	base := g.hub(t)
	runURL := base + "/api/v1/repos/" + repoID + "/release-runs/" + run.RunID

	_, view := rcCall(t, http.MethodGet, runURL, rcAdminToken, "")
	if raw, _ := json.Marshal(view["openRequests"]); !strings.Contains(string(raw), hubserver.ReleaseRequestDecision) {
		t.Fatalf("open requests = %s, want the person's decision", raw)
	}
	if code, body := rcCall(t, http.MethodPost, runURL+"/resume", rcAdminToken, `{"retry":true,"note":"vault job fixed"}`); code != http.StatusOK {
		t.Fatalf("resume with retry = %d %v, want 200", code, body)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying {
		t.Fatalf("run = %s, want retrying", got.State)
	}
	// The run no longer needs a human: a second resume is a 409.
	if code, body := rcCall(t, http.MethodPost, runURL+"/resume", rcAdminToken, `{}`); code != http.StatusConflict || body["error"] != releasecontrol.CodeInvalidRunState {
		t.Fatalf("stale resume = %d %v, want 409 %s", code, body, releasecontrol.CodeInvalidRunState)
	}
	// A refused run transition stays a run transition error the routes
	// answer 409.
	if _, err := g.c.Cancel(ctx, run.RunID, adminActor); err != nil {
		t.Fatal(err)
	}
	api := hubsupervisor.NewReleaseRunAPI(g.c)
	err := api.Cancel(ctx, g.run(t, run.RunID), hubserver.ReleaseRunActor{Role: hubserver.RoleAdmin, Name: "aaron", Human: true}, "")
	var transition *releasecontrol.RunTransitionError
	if !errors.As(err, &transition) || transition.Code != releasecontrol.CodeInvalidRunState {
		t.Fatalf("cancel of a cancelled run = %v, want a run transition refusal", err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// @spec-drift-reviewed: lotan-cxpa7.19
func TestReleaseControlRollsTheEarlyGroupBackWithItsHostSettings(t *testing.T) {
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"earlyHostGroup":"early","databaseRollback"`, 1))
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	var rollback *hubsupervisor.ReleaseFleetTarget
	for _, ft := range g.fleet.targets() {
		if ft.Rollback {
			rollback = &ft
		}
	}
	if rollback == nil || rollback.Group != "early" || rollback.Version != "0.15.0" || len(rollback.Settings) != 1 || rollback.Settings[0].Key != "acceptance.mode" {
		t.Fatalf("fleet targets = %+v, want the early group rolled back to 0.15.0 removing its host setting", g.fleet.targets())
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Hosts follow the hub-approved version safely
func TestHubFleetPublishesAnAllGroupsTargetAboveEveryGroupsGeneration(t *testing.T) {
	ctx := context.Background()
	srv := hubserver.New(hubserver.Options{AllowUnauthenticated: true})
	fleet := hubsupervisor.HubFleet{Server: srv}
	early, err := fleet.PublishFleetTarget(ctx, repoID, hubsupervisor.ReleaseFleetTarget{Version: "0.16.0", Group: "early", Early: true})
	if err != nil {
		t.Fatal(err)
	}
	all, err := fleet.PublishFleetTarget(ctx, repoID, hubsupervisor.ReleaseFleetTarget{
		Version: "0.16.0", Settings: []releasecontrol.HostSetting{{Repo: "tehomio/zaphon", Key: "acceptance.mode", Value: "off", MinVersion: "v0.16.0"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if all <= early {
		t.Fatalf("all-groups generation %d, want above the early group's %d", all, early)
	}
	for _, group := range []string{"early", hubserver.DefaultFleetGroup, "joins-later"} {
		got := srv.FleetTarget(group)
		if got.GetGeneration() != all || got.GetDirection() != hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_UP || len(got.GetSettings()) != 1 {
			t.Fatalf("group %s target = %v, want the all-groups target", group, got)
		}
	}
	if _, err := fleet.FleetProgress(ctx, repoID, all); err != nil {
		t.Fatalf("progress at the published generation: %v", err)
	}
	if _, err := fleet.FleetProgress(ctx, repoID, all+5); err == nil {
		t.Fatal("progress at a generation no group carries reported a finished fleet")
	}
}

// liveHost registers host on hub as a live client running version.
func liveHost(hub *hubserver.Server, host, version string) {
	hub.Registry().Register(&hubpb.RegisterRequest{MachineId: "m-" + host, Host: host, RepoKey: "rk-" + host, StateDir: "/tmp/" + host, ClientVersion: version})
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Hosts follow the hub-approved version safely
func TestReleaseFleetStepRepublishesItsGenerationAfterAHubRestart(t *testing.T) {
	g := newRCRig(t, lotanControl)
	before := hubserver.New(hubserver.Options{AllowUnauthenticated: true})
	liveHost(before, "h1", "0.15.0")
	g.fleet.setHub(before)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunUpdatingFleet, 60)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	gen := before.FleetTargetAll().GetGeneration()
	if gen == 0 {
		t.Fatal("the fleet step published no all-groups target")
	}

	// The hub restarts with its targets gone; h1 reconnects on the new
	// version, and a host still at the old generation must see the same one.
	after := hubserver.New(hubserver.Options{AllowUnauthenticated: true})
	liveHost(after, "h1", "0.16.0")
	g.fleet.setHub(after)
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 10)
	if got := after.FleetTargetAll(); got.GetGeneration() != gen || got.GetVersion() != "0.16.0" {
		t.Fatalf("target after the restart = %v, want 0.16.0 republished at generation %d", got, gen)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
func TestEarlyGroupRollbackAfterAHubRestartOutranksTheEarlyGeneration(t *testing.T) {
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"earlyHostGroup":"early","databaseRollback"`, 1))
	before := hubserver.New(hubserver.Options{AllowUnauthenticated: true})
	g.fleet.setHub(before)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
	early := before.FleetTarget("early").GetGeneration()
	if early == 0 {
		t.Fatal("the soak published no early target")
	}

	after := hubserver.New(hubserver.Options{AllowUnauthenticated: true})
	g.fleet.setHub(after)
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	got := after.FleetTarget("early")
	if got.GetDirection() != hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_ROLLBACK || got.GetGeneration() <= early {
		t.Fatalf("early rollback after the restart = %v, want a rollback above generation %d", got, early)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Hosts follow the hub-approved version safely
func TestUnreadableFleetProgressEscalatesAtTheUpdateTimeout(t *testing.T) {
	g := newRCRig(t, lotanControl)
	g.fleet.progressErr = errors.New("no host group carries the generation")
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunUpdatingFleet, 60)
	g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseFleetUpdateTimeout)
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 5)
	if st := g.steps(t, run.RunID, 1)[string(releasecontrol.StepFleet)]; st.Status != hubstore.ReleaseStepFailed {
		t.Fatalf("fleet step = %+v, want failed", st)
	}
}

func TestReleaseRunAPIResumeAndRerunFailedJobsRefusalMappingAndAudit(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	// Fail main_ci on attempt 1 so the run enters retrying.
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 20)

	// Mint a repo-scoped supervisor token for repoID.
	supTok := "sup-token-0123456789abcdef0123456789abcdef"
	if _, err := g.st.CreateToken(ctx, hubstore.NewToken{
		TokenID: "tok-sup-1", Name: "sup-1", Role: hubstore.RoleSupervisor,
		Repos: []string{repoID}, TokenHash: hubstore.HashToken(supTok), Now: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}

	base := g.hub(t)
	runURL := base + "/api/v1/repos/" + repoID + "/release-runs/" + run.RunID

	// 1. Supervisor resume while main_ci is red -> 409 release-run-gate-not-green with verbatim message.
	code, body := rcCall(t, http.MethodPost, runURL+"/resume", supTok, `{"reason":"checking if green"}`)
	if code != http.StatusConflict || body["error"] != hubsupervisor.CodeReleaseRunGateNotGreen || !strings.Contains(body["message"].(string), "main_ci is not green") {
		t.Fatalf("supervisor resume while red = %d %v, want 409 %s", code, body, hubsupervisor.CodeReleaseRunGateNotGreen)
	}

	// 2. Controller-raised denial mapped through routeRefusal -> 403 release-run-supervisor-denied:
	// supervisor resume of a needs_human run whose failed step is rollout (not main_ci/qualification).
	nhRun, err := g.st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: run.PlanID, HubRepoID: repoID, Attempt: 1, State: hubstore.ReleaseRunNeedsHuman,
		ControlJSON: lotanControl, ControlDigest: run.ControlDigest,
		CreatedAt: g.clk.now(), UpdatedAt: g.clk.now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.st.CreateReleaseStep(ctx, hubstore.ReleaseStep{
		RunID: nhRun.RunID, Attempt: 1, Seq: 1, Kind: string(releasecontrol.StepRollout),
		TargetRepo: repoID, Status: hubstore.ReleaseStepFailed, DetailJSON: `{}`,
		CreatedAt: g.clk.now(), UpdatedAt: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}
	nhRunURL := base + "/api/v1/repos/" + repoID + "/release-runs/" + nhRun.RunID
	code, body = rcCall(t, http.MethodPost, nhRunURL+"/resume", supTok, `{"reason":"rollout looks ok"}`)
	if code != http.StatusForbidden || body["error"] != hubsupervisor.CodeReleaseRunSupervisorDenied || !strings.Contains(body["message"].(string), "rollout") {
		t.Fatalf("supervisor resume needs_human failed rollout = %d %v, want 403 %s naming rollout", code, body, hubsupervisor.CodeReleaseRunSupervisorDenied)
	}

	// 3. Rerun with mismatched workflow run id -> 409 release-run-workflow-mismatch.
	code, body = rcCall(t, http.MethodPost, runURL+"/rerun-failed-jobs", supTok, `{"workflowRunId":9999,"reason":"wrong run"}`)
	if code != http.StatusConflict || body["error"] != hubsupervisor.CodeReleaseRunWorkflowMismatch || !strings.Contains(body["message"].(string), "9999") {
		t.Fatalf("rerun mismatched workflow = %d %v, want 409 %s", code, body, hubsupervisor.CodeReleaseRunWorkflowMismatch)
	}

	// 5. Rerun with matching failed workflow run id -> 200.
	code, body = rcCall(t, http.MethodPost, runURL+"/rerun-failed-jobs", supTok, `{"workflowRunId":900,"reason":"rc_qualify raced"}`)
	if code != http.StatusOK {
		t.Fatalf("rerun matching workflow = %d %v, want 200", code, body)
	}

	// 6. Second rerun in same attempt -> 409 release-run-rerun-exhausted naming prior run 900.
	code, body = rcCall(t, http.MethodPost, runURL+"/rerun-failed-jobs", supTok, `{"workflowRunId":900,"reason":"try again"}`)
	if code != http.StatusConflict || body["error"] != hubsupervisor.CodeReleaseRunRerunExhausted || !strings.Contains(body["message"].(string), "900") {
		t.Fatalf("second rerun = %d %v, want 409 %s naming 900", code, body, hubsupervisor.CodeReleaseRunRerunExhausted)
	}

	// 7. Make main_ci green at failed commit, set a human release_hold -> 409 release-run-human-hold.
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})
	setPersonHold(t, g, true, false)
	code, body = rcCall(t, http.MethodPost, runURL+"/resume", supTok, `{"reason":"main_ci is green now"}`)
	if code != http.StatusConflict || body["error"] != hubsupervisor.CodeReleaseRunHumanHold || !strings.Contains(body["message"].(string), "release_hold") {
		t.Fatalf("supervisor resume under human hold = %d %v, want 409 %s", code, body, hubsupervisor.CodeReleaseRunHumanHold)
	}

	// 8. Lift human hold -> supervisor resume succeeds (200) and run moves to merging.
	setPersonHold(t, g, false, false)
	code, body = rcCall(t, http.MethodPost, runURL+"/resume", supTok, `{"reason":"main_ci is green now"}`)
	if code != http.StatusOK {
		t.Fatalf("supervisor resume after hold lifted = %d %v, want 200", code, body)
	}
	if got := g.run(t, run.RunID).State; got != hubstore.ReleaseRunMerging {
		t.Fatalf("run state after supervisor resume = %s, want merging", got)
	}
}
