//go:build integration

package itest_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
)

// ---- IT-HUB-21 --------------------------------------------------------------

// releaseRunDoc is the part of a release run view (GET
// /api/v1/repos/{repoId}/release-runs/{runId} and `lotan release run status
// --json`) the scenario reads.
type releaseRunDoc struct {
	Schema        string `json:"schema"`
	RunID         string `json:"runId"`
	PlanID        string `json:"planId"`
	Attempt       int    `json:"attempt"`
	State         string `json:"state"`
	ControlDigest string `json:"controlDigest"`
	Steps         []struct {
		StepID string `json:"stepId"`
		Kind   string `json:"kind"`
		Status string `json:"status"`
	} `json:"steps"`
}

func (d releaseRunDoc) step(kind string) (id, status string) {
	for _, s := range d.Steps {
		if s.Kind == kind {
			return s.StepID, s.Status
		}
	}
	return "", ""
}

// TestITHubReleaseControlRun: a real compiled lotan-server with
// [repos."org/app".release_control] over a loopback fake GitHub, a bare
// upstream and its SQLite hubstore drives the reachable legs of a release
// run across process restarts:
//  1. refuses max_attempts = 4 and release control without [release_pipeline]
//     at startup with exit 2;
//  2. refuses the plan approval with 409 naming the item whose coupling is
//     undeclared, then, once declared, binds the approval to the contents
//     through a release-control-approve card;
//  3. after a restart, merges the planned feat: PR in patch-only on the
//     plan's authority (no override, the train stays closed) while an
//     unplanned feat: PR is still refused, and walks on to qualification;
//  4. after another restart, adopts the recorded merge instead of merging
//     again;
//  5. lets a supervisor token post a combined-change review but refuses its
//     soak extension outside a soak, its resume (human only) and its healthy
//     Ring 1 soak result; refuses hub tokens and a forged token on the
//     operator step claim route (audited denied); `lotan release run status
//     --json` names the run, `lotan supervisor self-release run` refuses
//     without a tag, and a host config that follows the hub and updates
//     itself is refused.
//
// Until a route attaches the lotan.release.control/v1 document to a plan
// (lotan-cxpa7.16), the scenario stores the run with its document in the
// hubstore itself; the full journey (rollout, restart mid-rollout, soak,
// rollback, retry through the hold, released, an operator step claimed
// once) is completed by lotan-cxpa7.16.
func TestITHubReleaseControlRun(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-21",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Persisted release runs that survive restarts",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Operator steps run only in authorized CI jobs",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#The hub measures the soak and the supervisor can only be stricter",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Release-train capability gate and PR classification",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Ringed post-release promotion and automatic train freeze on soak failure",
			"openspec/specs/lotan/configuration/spec.md#Trusted per-repository release control settings",
			"openspec/specs/lotan/configuration/spec.md#Local-only choice to follow the hub's version",
			"openspec/specs/lotan/cli/spec.md#`lotan release run` shows and steers release runs",
			"openspec/specs/lotan/cli/spec.md#Local self-release refuses hub-controlled repositories",
			"openspec/specs/lotan/testing/spec.md#Release control integration journey",
		},
		MaxDuration: 15 * time.Second,
	})
	e := NewEnv(t)
	// Poisoned: the hub must never run gh.
	e.InstallShim("gh", &GhState{})
	dolt := StartDolt(t)
	keyPath, pub := writeForgeKey(t, e.Root)
	forgeTable := fmt.Sprintf("[forge]\napp_id = %d\ninstallation_id = %d\nprivate_key_file = %q\n", forgeAppID, forgeInstallationID, keyPath)

	// 1. The trusted table fails closed at startup.
	rcTable := fmt.Sprintf("[repos.%q.release_control]\nenabled = true\n", hubRepoName)
	if res := refuseServe(ctx, e, "rc-attempts", forgeTable+"\n[release_pipeline]\nenabled = true\n\n"+rcTable+"max_attempts = 4\n"); res.Code != 2 || !strings.Contains(res.Stderr, "max_attempts") {
		t.Fatalf("serve with max_attempts = 4: exit %d stderr %q; want exit 2 naming max_attempts", res.Code, res.Stderr)
	}
	if res := refuseServe(ctx, e, "rc-no-pipeline", forgeTable+"\n"+rcTable); res.Code != 2 || !strings.Contains(res.Stderr, "release_pipeline") {
		t.Fatalf("serve with release control and no [release_pipeline]: exit %d stderr %q; want exit 2 naming [release_pipeline]", res.Code, res.Stderr)
	}

	// The planned pull request is a real branch of the upstream, so the hub's
	// mirror can compare both sides of it; main has not moved since.
	e.Git("checkout", "--quiet", "-b", "feat/widget")
	writeFile(t, filepath.Join(e.Repo, "docs", "widget.md"), "# Widget\n", 0o644)
	e.Git("add", "docs/widget.md")
	e.Git("commit", "--quiet", "-m", "feat: ship the widget")
	e.Git("push", "--quiet", "origin", "feat/widget")
	featSHA := e.Git("rev-parse", "HEAD")
	e.Git("checkout", "--quiet", "main")
	otherSHA := fmt.Sprintf("%040x", 0x21000022)
	gh := newFakeGitHub(t, pub, []forgePR{
		{Number: 21, Title: "feat: ship the widget", Ref: "feat/widget", SHA: featSHA, Files: []string{"docs/widget.md"}},
		{Number: 22, Title: "feat: an unplanned capability", Ref: "feat/other", SHA: otherSHA},
	})
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, forgeTable+fmt.Sprintf("api_url = %q\ntimeout = \"10s\"\n\n[release_pipeline]\nenabled = true\n\n", gh.URL)+rcTable, 0o600)
	reposCfg := forgeHubRepos(e, dolt, e.Origin)
	startHub := func() *Server {
		t.Helper()
		srv := e.StartServer("--repos-config", reposCfg, "--supervisor-config", supCfg)
		waitHubRepo(t, srv)
		return srv
	}
	s := startHub()

	code, body := hubCall(t, s, http.MethodPost, "/api/v1/tokens", s.Token, map[string]any{"name": "sup-rc", "role": "supervisor", "repos": []string{hubRepoName}})
	var minted struct {
		Token string `json:"token"`
	}
	if (code != http.StatusOK && code != http.StatusCreated) || json.Unmarshal(body, &minted) != nil || minted.Token == "" {
		t.Fatalf("mint supervisor token = %d %s", code, body)
	}
	supToken := minted.Token

	var plan struct {
		PlanID         string `json:"planId"`
		State          string `json:"state"`
		PlanApprovalID string `json:"planApprovalId"`
	}
	code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/release-plans", s.Token, map[string]any{
		"planId": "plan-rc-21", "archetype": "versioned-artifact", "targetVersion": "0.21.0",
		"title": "feat: ship the widget", "changedFiles": []string{"docs/widget.md"},
	})
	if code != http.StatusCreated || json.Unmarshal(body, &plan) != nil || plan.State != "awaiting_plan_approval" || plan.PlanApprovalID == "" {
		t.Fatalf("POST /release-plans = %d %s; want 201 awaiting_plan_approval with a plan card", code, body)
	}

	// The control document the supervisor proposes, stored as the plan's run
	// (no route attaches it yet: lotan-cxpa7.16).
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: "sqlite", DSN: s.DBPath})
	if err != nil {
		t.Fatalf("open the hub store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC()
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: plan.PlanID, HubRepoID: hubRepoName, Attempt: 1, State: hubstore.ReleaseRunPreparing,
		ControlJSON: `{"items":[{"pr":21}]}`, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("store the release run: %v", err)
	}
	decide := func(srv *Server, approvalID string) (int, []byte) {
		t.Helper()
		return hubCall(t, srv, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(approvalID)+"/decide", srv.Token,
			map[string]string{"decision": "approved", "note": "ship it"})
	}

	// 2. An undeclared coupling blocks the approval; the card stays pending.
	if code, body := decide(s, plan.PlanApprovalID); code != http.StatusConflict || gateError(body) != "undeclared-coupling" || !strings.Contains(string(body), "#21") {
		t.Fatalf("approve a plan with an undeclared coupling = %d %s; want 409 undeclared-coupling naming #21", code, body)
	}
	run.ControlJSON, run.UpdatedAt = `{"items":[{"pr":21,"coupling":"none"}],"databaseRollback":"unproven"}`, time.Now().UTC()
	if err := st.UpdateReleaseRunIfState(ctx, run, hubstore.ReleaseRunPreparing); err != nil {
		t.Fatalf("declare the coupling: %v", err)
	}
	if code, body := decide(s, plan.PlanApprovalID); code != http.StatusOK {
		t.Fatalf("approve the declared plan = %d %s; want 200", code, body)
	}
	// The plan card did not pin the contents, so a person approves them on
	// their own card, bound to their digest.
	var controlCard string
	WaitFor(t, hubWait, "the release-control-approve card of the run", func() bool {
		var out struct {
			Approvals []approvalItem `json:"approvals"`
		}
		hubGetJSON(t, s, "/api/v1/approvals?hub_repo_id="+url.QueryEscape(hubRepoName)+"&kind=release-control-approve&status=pending", &out)
		for _, a := range out.Approvals {
			if a.TargetRef == run.RunID {
				controlCard = a.ApprovalID
				return true
			}
		}
		return false
	})
	if code, body := decide(s, controlCard); code != http.StatusOK {
		t.Fatalf("approve the release contents = %d %s; want 200", code, body)
	}
	runPath := hubRepoPath + "/release-runs/" + url.PathEscape(run.RunID)
	readRun := func(srv *Server) releaseRunDoc {
		t.Helper()
		var d releaseRunDoc
		hubGetJSON(t, srv, runPath, &d)
		return d
	}
	WaitFor(t, hubWait, "the run to bind its approved digest", func() bool { return readRun(s).ControlDigest != "" })
	if merges := mergedPRs(gh); len(merges) != 0 {
		t.Fatalf("merges before the run started a step = %v; want none", merges)
	}
	// The controller runs every minute and at once after any release card is
	// decided; rejecting the card of another plan is that decision here.
	kicks := 0
	kick := func(srv *Server) {
		t.Helper()
		kicks++
		var other struct {
			PlanApprovalID string `json:"planApprovalId"`
		}
		code, body := hubCall(t, srv, http.MethodPost, hubRepoPath+"/release-plans", srv.Token, map[string]any{
			"planId": fmt.Sprintf("plan-other-%d", kicks), "archetype": "versioned-artifact",
			"title": "feat: another capability", "changedFiles": []string{"docs/other.md"},
		})
		if code != http.StatusCreated || json.Unmarshal(body, &other) != nil || other.PlanApprovalID == "" {
			t.Fatalf("POST /release-plans (another plan) = %d %s; want 201 with a plan card", code, body)
		}
		if code, body := hubCall(t, srv, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(other.PlanApprovalID)+"/decide", srv.Token,
			map[string]string{"decision": "rejected", "note": "not in this release"}); code != http.StatusOK {
			t.Fatalf("reject the other plan = %d %s; want 200", code, body)
		}
	}

	// 3. The approved run walks: prepare, merge #21 on the plan's authority in
	// patch-only, main CI, then it waits for qualification.
	kick(s)
	var doc releaseRunDoc
	WaitFor(t, hubWait, "the run to merge #21 and reach qualification", func() bool {
		doc = readRun(s)
		return doc.State == hubstore.ReleaseRunQualifying
	})
	if merges := mergedPRs(gh); !slices.Equal(merges, []string{"21"}) {
		t.Fatalf("merged PRs = %v; want only the planned #21", merges)
	}
	mergeStep, status := doc.step("merge")
	if status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("merge step = %q in %+v; want succeeded", status, doc.Steps)
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/22/merge", s.Token, map[string]string{"headSha": otherSHA}); code != http.StatusConflict {
		t.Fatalf("merge the unplanned feat: PR #22 = %d %s; want 409 while the train is closed", code, body)
	}
	var train struct {
		Mode string `json:"mode"`
	}
	hubGetJSON(t, s, hubRepoPath+"/release-train", &train)
	if train.Mode != "patch-only" {
		t.Fatalf("release train mode = %q after the planned merge; want patch-only", train.Mode)
	}

	// 4. A restarted server looks the merge up instead of merging again.
	filesCall := "GET /repos/org/app/pulls/21/files"
	s.Stop()
	before := gh.count(filesCall)
	s = startHub()
	kick(s)
	WaitFor(t, hubWait, "the restarted controller to read the run again", func() bool { return gh.count(filesCall) > before })
	if merges := mergedPRs(gh); !slices.Equal(merges, []string{"21"}) {
		t.Fatalf("merged PRs after the restart = %v; want #21 once", merges)
	}
	if d := readRun(s); d.State != hubstore.ReleaseRunQualifying || d.Attempt != 1 {
		t.Fatalf("run after the restart = %s attempt %d; want qualifying, attempt 1", d.State, d.Attempt)
	}

	// 5. The supervisor's and the operator jobs' routes.
	if code, body := hubCall(t, s, http.MethodPost, runPath+"/reviews", supToken, map[string]any{"pr": 21, "headSha": featSHA, "verdict": "pass"}); code != http.StatusOK {
		t.Fatalf("supervisor combined-change review = %d %s; want 200", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, runPath+"/soak", supToken, map[string]any{"action": "extend", "minutes": 30, "reason": "borderline"}); code != http.StatusConflict || gateError(body) != "release-run-not-soaking" {
		t.Fatalf("supervisor soak extension outside a soak = %d %s; want 409 release-run-not-soaking", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, runPath+"/resume", supToken, map[string]any{"note": "go"}); code != http.StatusForbidden {
		t.Fatalf("supervisor resume = %d %s; want 403 (human only)", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-promotions/promo-rc-21/soak-result", supToken, map[string]string{"result": "healthy"}); code != http.StatusForbidden || gateError(body) != "release-control-soak" {
		t.Fatalf("supervisor healthy soak result under release control = %d %s; want 403 release-control-soak", code, body)
	}
	claimPath := "/api/v1/release-steps/" + url.PathEscape(mergeStep) + "/claim"
	// A forged token: not RS256, so it is refused before any key lookup.
	forged := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpc3MiOiJodHRwczovL3Rva2VuLmFjdGlvbnMuZ2l0aHVidXNlcmNvbnRlbnQuY29tIn0.c2ln"
	for who, token := range map[string]string{"the admin hub token": s.Token, "the supervisor hub token": supToken, "a forged token": forged} {
		if code, body := hubCall(t, s, http.MethodPost, claimPath, token, map[string]string{"nonce": "guess"}); code != http.StatusUnauthorized {
			t.Fatalf("claim with %s = %d %s; want 401", who, code, body)
		}
	}
	if denied := gateAudit(t, s, "release_step.claim"); len(denied) < 3 || slices.ContainsFunc(denied, func(r gateAuditRow) bool { return r.Outcome != "denied" }) {
		t.Fatalf("release_step.claim audit rows = %+v; want 3 denied", denied)
	}

	// The CLI. A host cannot follow the hub and update itself at once.
	userCfg := filepath.Join(e.Home, ".lotan", "config.toml")
	writeFile(t, userCfg, "[update]\nfollow = \"hub\"\nauto_update = true\n", 0o600)
	if res := e.Run(ctx, e.Repo, bins.Lotan, "config"); res.Code == 0 || !strings.Contains(res.Stderr, "update.follow") || !strings.Contains(res.Stderr, "update.auto_update") {
		t.Fatalf("lotan config with follow = hub and auto_update = true: exit %d stderr %q; want a refusal naming both keys", res.Code, res.Stderr)
	}
	// Status names the run; the local self-release refuses.
	src := filepath.Join(e.Root, "lotan-src")
	e.Run(ctx, e.Root, "git", "init", "--quiet", "-b", "main", src)
	e.Run(ctx, src, "git", "remote", "add", "origin", "git@example.com:"+hubRepoName+".git")
	writeFile(t, userCfg, fmt.Sprintf(
		"[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\n\n[supervisor.self_release]\nenabled = true\nsource_repo = %q\n",
		s.Addr, s.TokenFile, src), 0o600)
	res := e.Run(ctx, e.Repo, bins.Lotan, "release", "run", "status", "--hub-repo", hubRepoName, "--json")
	var view releaseRunDoc
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &view) != nil ||
		view.Schema != "lotan.release.run/v1" || view.RunID != run.RunID || view.Attempt != 1 || view.State != hubstore.ReleaseRunQualifying {
		t.Fatalf("lotan release run status --json: exit %d stdout %s stderr %s; want run %s, attempt 1, qualifying", res.Code, res.Stdout, res.Stderr, run.RunID)
	}
	res = e.Run(ctx, e.Repo, bins.Lotan, "supervisor", "self-release", "run", "--json")
	if res.Code == 0 || !strings.Contains(res.Stderr, "controls releases of "+hubRepoName) || !strings.Contains(res.Stderr, "release run status") {
		t.Fatalf("lotan supervisor self-release run: exit %d stdout %s stderr %s; want a refusal naming the hub's release run", res.Code, res.Stdout, res.Stderr)
	}
	if tags := e.Run(ctx, src, "git", "tag", "--list"); strings.TrimSpace(tags.Stdout) != "" {
		t.Fatalf("self-release created tags %q; want none", tags.Stdout)
	}
	if calls, _, _ := gh.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "unhandled") }) {
		t.Errorf("the hub made REST calls the fake does not serve: %v", calls)
	}
	if out := s.Output(); strings.Contains(out, "panic") {
		t.Errorf("lotan-server output contains a panic:\n%s", out)
	}
}

// mergedPRs is the number of every pull request the fake GitHub merged, in
// order.
func mergedPRs(g *fakeGitHub) []string {
	_, _, merges := g.snapshot()
	out := make([]string, 0, len(merges))
	for _, m := range merges {
		out = append(out, m["number"])
	}
	return out
}
