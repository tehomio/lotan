//go:build integration

package itest_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
}

// releaseStepDoc is one step of a release run view with the detail keys the
// scenario reads.
type releaseStepDoc struct {
	StepID string `json:"stepId"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Detail struct {
		Waiting         string `json:"waiting"`
		Failure         string `json:"failure"`
		RolloutPR       int    `json:"rollout_pr"`
		RolloutMergeSHA string `json:"rollout_merge_sha"`
		RevertBranch    string `json:"revert_branch"`
		FixPRs          []int  `json:"fix_prs"`
		Version         string `json:"version"`
	} `json:"detail"`
}

// releaseRunFull is a release run view with its steps' details.
type releaseRunFull struct {
	RunID         string           `json:"runId"`
	Attempt       int              `json:"attempt"`
	State         string           `json:"state"`
	ControlDigest string           `json:"controlDigest"`
	Steps         []releaseStepDoc `json:"steps"`
	Soak          struct {
		StartedAt time.Time `json:"startedAt"`
	} `json:"soak"`
}

// soaking reports a run whose soak started.
func (d releaseRunFull) soaking() bool {
	return d.State == hubstore.ReleaseRunSoaking && !d.Soak.StartedAt.IsZero()
}

func (d releaseRunFull) step(kind string) releaseStepDoc {
	for _, s := range d.Steps {
		if s.Kind == kind {
			return s
		}
	}
	return releaseStepDoc{}
}

// rolloutFile is the rollout file of the GitOps repository with the image
// tag on its marker line.
func rolloutFile(tag string) string {
	return "image:\n  repository: ghcr.io/org/app\n  tag: " + tag + " # lotan-image\n"
}

// TestITHubReleaseControlRun: a real compiled lotan-server (the seam server:
// release control clock, controller cadence, reported version and OIDC key
// source are test seams) with [repos."org/app".release_control] over a
// loopback fake forge, bare upstreams of org/app and of its GitOps rollout
// repository org/gitops, and its SQLite hubstore walks one release run from
// its control document to released, across three server restarts, without
// the test writing the hubstore:
//  1. refuses max_attempts = 4 and release control without [release_pipeline]
//     at startup with exit 2;
//  2. the supervisor attaches the plan's lotan.release.control/v1 document
//     through POST /release-plans/{planId}/control; the plan approval is
//     refused with 409 naming the item whose coupling is undeclared; the
//     declared document is attached again with `lotan release run attach`;
//     the approval binds the contents through a release-control-approve
//     card; then an attach is refused with 409 release-contents-approved
//     and a supervisor of another repository with 403, both audited denied;
//  3. merges the planned feat: PR in patch-only on the plan's authority
//     while an unplanned feat: PR is refused; the supervisor's soak, resume
//     and Ring 1 soak result are refused, hub and forged tokens are refused
//     on the operator step claim route;
//  4. after a passed RC qualification the run's release PR merges and the
//     release is published; the rollout merges Flux's tag-only pull request
//     in org/gitops and waits for the hub to run the new version; a restart
//     on the new version verifies it without merging anything again;
//  5. the supervisor fails the soak: release hold for the run, a revert pull
//     request of the rollout merge opened from the org/gitops mirror and
//     merged, verified by a restart on the old version;
//  6. the run's fix PR merges through the run's hold while an unplanned PR
//     stays refused, and attempt 2 runs the whole table again: a new
//     qualification, release PR and rollout (restart on its version), a
//     healthy soak on the seam clock, and the operator step after the soak
//     dispatched, claimed exactly once by a seam-signed job token (a second
//     claim is 409) and its result reported; the run is released and its
//     hold lifted; `lotan release run status --json` names it, and
//     `lotan supervisor self-release run` refuses, naming the hub's run.
func TestITHubReleaseControlRun(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-21",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Persisted release runs that survive restarts",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#The release control document is attached to a plan through the hub",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Operator steps run only in authorized CI jobs",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#The hub measures the soak and the supervisor can only be stricter",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Release-train capability gate and PR classification",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Ringed post-release promotion and automatic train freeze on soak failure",
			"openspec/specs/lotan/configuration/spec.md#Trusted per-repository release control settings",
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
	mainSHA := e.Git("rev-parse", "main")
	e.Git("checkout", "--quiet", "-b", "feat/widget")
	writeFile(t, filepath.Join(e.Repo, "docs", "widget.md"), "# Widget\n", 0o644)
	e.Git("add", "docs/widget.md")
	e.Git("commit", "--quiet", "-m", "feat: ship the widget")
	e.Git("push", "--quiet", "origin", "feat/widget")
	featSHA := e.Git("rev-parse", "HEAD")
	e.Git("checkout", "--quiet", "main")

	// The GitOps repository: main carries the rollout of the new version as
	// a real commit, so its revert can be made from the hub's mirror.
	gitopsOrigin, gitopsWork := filepath.Join(e.Root, "gitops.git"), filepath.Join(e.Root, "gitops")
	e.run(e.Root, "git", "init", "--quiet", "--bare", gitopsOrigin)
	e.run(e.Root, "git", "clone", "--quiet", gitopsOrigin, gitopsWork)
	const rolloutPath = "apps/lotan/release.yaml"
	commitRollout := func(tag string) string {
		writeFile(t, filepath.Join(gitopsWork, rolloutPath), rolloutFile(tag), 0o644)
		e.run(gitopsWork, "git", "add", rolloutPath)
		e.run(gitopsWork, "git", "commit", "--quiet", "-m", "chore(flux): roll out "+tag)
		e.run(gitopsWork, "git", "push", "--quiet", "origin", "HEAD:main")
		return e.run(gitopsWork, "git", "rev-parse", "HEAD")
	}
	commitRollout("v0.20.0")
	rolloutMerge := commitRollout("v0.21.0")

	otherSHA := fmt.Sprintf("%040x", 0x21000022)
	rel1SHA, rel2SHA := fmt.Sprintf("%040x", 0x21000030), fmt.Sprintf("%040x", 0x21000032)
	flux1SHA, flux2SHA := fmt.Sprintf("%040x", 0x21000005), fmt.Sprintf("%040x", 0x21000006)
	releasePR := func(n int, version, sha string) forgePR {
		return forgePR{Number: n, Title: "chore(main): release " + version, Ref: "release-please--branches--main", SHA: sha,
			Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}, Files: []string{"CHANGELOG.md"}}
	}
	fluxPR := func(n int, tag, sha, mergeSHA string) forgePR {
		return forgePR{Number: n, Title: "chore(flux): update lotan to " + tag, Ref: "flux/lotan-" + tag, SHA: sha, MergeSHA: mergeSHA,
			Author: "fluxcdbot", Files: []string{rolloutPath}}
	}
	forge := newReleaseForge(t, pub, []forgePR{
		{Number: 21, Title: "feat: ship the widget", Ref: "feat/widget", SHA: featSHA, Files: []string{"docs/widget.md"}},
		{Number: 22, Title: "feat: an unplanned capability", Ref: "feat/other", SHA: otherSHA},
		releasePR(30, "0.21.0", rel1SHA),
	}, []forgePR{fluxPR(5, "v0.21.0", flux1SHA, rolloutMerge)}, rolloutFile("v0.20.0"))
	gh := forge.app
	gh.setMain(mainSHA)
	forge.setFile(flux1SHA, rolloutFile("v0.21.0"))

	const smokeWorkflow = "release-smoke.yml"
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, forgeTable+fmt.Sprintf(`api_url = %q
timeout = "10s"

[release_prs]
poll_interval = "50ms"
nudge_after = "10s"

[release_pipeline]
enabled = true

[repos.%[2]q.release]
mode = "release-please"
workflow_name = "release-please"
release_pr_merge = "auto"
merge_method = "squash"

[repos.%[2]q.release_control]
enabled = true
soak_minutes = 15
rollout_repo = %[3]q
rollout_file = %[4]q
rollout_marker = "# lotan-image"

[repos.%[2]q.release_control.operator_targets."ops/smoke"]
workflow = %[5]q
`, gh.URL, hubRepoName, gitopsRepo, rolloutPath, smokeWorkflow), 0o600)
	reposCfg := forgeHubRepos(e, dolt, e.Origin)
	f, err := os.OpenFile(reposCfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "\n[[repos]]\nrepo_name = %q\ngit_remote_url = %q\ndefault_branch = \"main\"\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"app\"\n",
		gitopsRepo, gitopsOrigin, dolt.Port)
	if cerr := f.Close(); err != nil || cerr != nil {
		t.Fatalf("append %s to the repos config: %v %v", gitopsRepo, err, cerr)
	}

	// The seam server: release control on a clock the test steps forward, a
	// fast controller cadence, the version a restart reports, and the test's
	// key for the operator jobs' OIDC tokens.
	oidc := newSeamOIDC(t)
	clockFile := filepath.Join(e.Root, "seam-clock")
	e.Setenv(seamEnvClock, clockFile)
	e.Setenv(seamEnvInterval, "50ms")
	e.Setenv(seamEnvJWKS, oidc.URL)
	// clock steps the release control clock forward by d.
	var offset time.Duration
	clock := func(d time.Duration) {
		offset += d
		writeFile(t, clockFile, offset.String(), 0o600)
	}
	userCfg := filepath.Join(e.Home, ".lotan", "config.toml")
	src := filepath.Join(e.Root, "lotan-src")
	e.run(e.Root, "git", "init", "--quiet", "-b", "main", src)
	e.run(src, "git", "remote", "add", "origin", "git@example.com:"+hubRepoName+".git")
	started := false
	startHub := func(version string) *Server {
		t.Helper()
		e.Setenv(seamEnvVersion, version)
		srv := e.StartSeamServer("--repos-config", reposCfg, "--supervisor-config", supCfg)
		waitHubRepo(t, srv)
		if started {
			// A stopped server may hold the row lock of the step it was in
			// until the lock's TTL (hubstore.DefaultReleaseStepLockTTL)
			// passes; well within the rollout's verify timeout.
			clock(hubstore.DefaultReleaseStepLockTTL + time.Minute)
		}
		started = true
		writeFile(t, userCfg, fmt.Sprintf(
			"[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\n\n[supervisor.self_release]\nenabled = true\nsource_repo = %q\n",
			srv.Addr, srv.TokenFile, src), 0o600)
		return srv
	}
	hubVersion := func(srv *Server) string {
		var info struct {
			ServerVersion string `json:"serverVersion"`
		}
		hubGetJSON(t, srv, "/api/v1/hub", &info)
		return info.ServerVersion
	}
	s := startHub("0.20.0")

	supToken := mintToken(t, s, "sup-rc", "supervisor", hubRepoName)
	supOther := mintToken(t, s, "sup-other", "supervisor", "org/other")

	var plan struct {
		PlanID         string `json:"planId"`
		State          string `json:"state"`
		PlanApprovalID string `json:"planApprovalId"`
	}
	code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-plans", s.Token, map[string]any{
		"planId": "plan-rc-21", "archetype": "versioned-artifact", "targetVersion": "0.21.0",
		"title": "feat: ship the widget", "changedFiles": []string{"docs/widget.md"},
	})
	if code != http.StatusCreated || json.Unmarshal(body, &plan) != nil || plan.State != "awaiting_plan_approval" || plan.PlanApprovalID == "" {
		t.Fatalf("POST /release-plans = %d %s; want 201 awaiting_plan_approval with a plan card", code, body)
	}
	planPath := hubRepoPath + "/release-plans/" + url.PathEscape(plan.PlanID)

	// 2. The supervisor attaches the document it proposes; one item's
	// coupling is undeclared.
	control := map[string]any{
		"items":            []map[string]any{{"pr": 21}},
		"operatorSteps":    []map[string]any{{"target": "ops/smoke", "after": "soak"}},
		"databaseRollback": "proven",
	}
	var attached struct {
		Run     releaseRunDoc `json:"run"`
		Created bool          `json:"created"`
	}
	code, body = hubCall(t, s, http.MethodPost, planPath+"/control", supToken, map[string]any{"control": control})
	if code != http.StatusOK || json.Unmarshal(body, &attached) != nil || !attached.Created || attached.Run.State != hubstore.ReleaseRunPreparing {
		t.Fatalf("supervisor attach = %d %s; want 200 with a new preparing run", code, body)
	}
	runID := attached.Run.RunID
	decide := func(srv *Server, approvalID string) (int, []byte) {
		t.Helper()
		return hubCall(t, srv, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(approvalID)+"/decide", srv.Token,
			map[string]string{"decision": "approved", "note": "ship it"})
	}
	if code, body := decide(s, plan.PlanApprovalID); code != http.StatusConflict || gateError(body) != "undeclared-coupling" || !strings.Contains(string(body), "#21") {
		t.Fatalf("approve a plan with an undeclared coupling = %d %s; want 409 undeclared-coupling naming #21", code, body)
	}
	// The declared document, attached with the CLI.
	control["items"] = []map[string]any{{"pr": 21, "coupling": "none"}}
	controlFile := filepath.Join(e.Root, "control.json")
	raw, _ := json.Marshal(control)
	writeFile(t, controlFile, string(raw), 0o600)
	res := e.Run(ctx, e.Repo, bins.Lotan, "release", "run", "attach", "--plan", plan.PlanID, "--control-file", controlFile, "--hub-repo", hubRepoName, "--json")
	var view releaseRunDoc
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &view) != nil || view.Schema != "lotan.release.run/v1" || view.RunID != runID || view.State != hubstore.ReleaseRunPreparing {
		t.Fatalf("lotan release run attach: exit %d stdout %s stderr %s; want run %s, preparing", res.Code, res.Stdout, res.Stderr, runID)
	}
	if code, body := decide(s, plan.PlanApprovalID); code != http.StatusOK {
		t.Fatalf("approve the declared plan = %d %s; want 200", code, body)
	}
	// The plan card was opened before the document was attached, so a person
	// approves the contents on their own card, bound to their digest.
	var controlCard string
	WaitFor(t, hubWait, "the release-control-approve card of the run", func() bool {
		var out struct {
			Approvals []approvalItem `json:"approvals"`
		}
		hubGetJSON(t, s, "/api/v1/approvals?hub_repo_id="+url.QueryEscape(hubRepoName)+"&kind=release-control-approve&status=pending", &out)
		for _, a := range out.Approvals {
			if a.TargetRef == runID {
				controlCard = a.ApprovalID
				return true
			}
		}
		return false
	})
	if code, body := decide(s, controlCard); code != http.StatusOK {
		t.Fatalf("approve the release contents = %d %s; want 200", code, body)
	}
	runPath := hubRepoPath + "/release-runs/" + url.PathEscape(runID)
	// The last run view read, for the failure log.
	var lastRun []byte
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("last release run view: %s", lastRun)
		}
	})
	readRun := func(srv *Server) releaseRunFull {
		t.Helper()
		var d releaseRunFull
		code, body := hubCall(t, srv, http.MethodGet, runPath, srv.Token, nil)
		if code != http.StatusOK || json.Unmarshal(body, &d) != nil {
			t.Fatalf("GET %s = %d %s", runPath, code, body)
		}
		lastRun = body
		return d
	}
	var doc releaseRunFull
	WaitFor(t, hubWait, "the run to bind its approved digest", func() bool { doc = readRun(s); return doc.ControlDigest != "" })
	digest := doc.ControlDigest

	// Attach refusals: the approved contents are bound; another repository's
	// supervisor reaches nothing.
	if code, body := hubCall(t, s, http.MethodPost, planPath+"/control", supToken, map[string]any{"control": control}); code != http.StatusConflict || gateError(body) != "release-contents-approved" {
		t.Fatalf("attach after the approval = %d %s; want 409 release-contents-approved", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, planPath+"/control", supOther, map[string]any{"control": control}); code != http.StatusForbidden {
		t.Fatalf("attach by another repository's supervisor = %d %s; want 403", code, body)
	}
	if d := readRun(s); d.ControlDigest != digest {
		t.Fatalf("run digest after the refused attaches = %q; want %q unchanged", d.ControlDigest, digest)
	}
	attachAudit := gateAudit(t, s, "release_run.attach")
	outcomes := map[string]int{}
	for _, r := range attachAudit {
		outcomes[r.ActorRole+":"+r.Outcome]++
	}
	if outcomes["supervisor:ok"] != 1 || outcomes["admin:ok"] != 1 || outcomes["supervisor:denied"] != 1 {
		t.Fatalf("release_run.attach audit = %v (%+v); want the supervisor's and the CLI's attach ok and the 409 denied", outcomes, attachAudit)
	}
	// The other repository's supervisor is refused by the route's repository
	// scope, before the handler.
	if !slices.ContainsFunc(gateAudit(t, s, "api.request"), func(r gateAuditRow) bool {
		return r.Outcome == "denied" && r.ActorRole == "supervisor" && strings.HasSuffix(r.Target, "/release-plans/"+plan.PlanID+"/control")
	}) {
		t.Fatalf("api.request audit = %+v; want the other repository's supervisor's attach denied", gateAudit(t, s, "api.request"))
	}

	// 3. The approved run walks: prepare, merge #21 on the plan's authority in
	// patch-only, main CI, then it waits for qualification.
	WaitFor(t, hubWait, "the run to merge #21 and reach qualification", func() bool {
		doc = readRun(s)
		return doc.State == hubstore.ReleaseRunQualifying
	})
	if merges := mergedPRs(gh); !slices.Equal(merges, []string{"21"}) {
		t.Fatalf("merged PRs = %v; want only the planned #21", merges)
	}
	mergeStep := doc.step("merge")
	if mergeStep.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("merge step = %+v; want succeeded", mergeStep)
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/22/merge", s.Token, map[string]string{"headSha": otherSHA}); code != http.StatusConflict || gateError(body) != "release-train-blocked" {
		t.Fatalf("merge the unplanned feat: PR #22 = %d %s; want 409 release-train-blocked while the train is closed", code, body)
	}
	var train struct {
		Mode        string `json:"mode"`
		ReleaseHold bool   `json:"releaseHold"`
	}
	hubGetJSON(t, s, hubRepoPath+"/release-train", &train)
	if train.Mode != "patch-only" {
		t.Fatalf("release train mode = %q after the planned merge; want patch-only", train.Mode)
	}

	// The supervisor's and the operator jobs' limits.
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
	claimPath := func(stepID string) string { return "/api/v1/release-steps/" + url.PathEscape(stepID) + "/claim" }
	// A forged token: not RS256, so it is refused before any key lookup.
	forged := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpc3MiOiJodHRwczovL3Rva2VuLmFjdGlvbnMuZ2l0aHVidXNlcmNvbnRlbnQuY29tIn0.c2ln"
	for who, token := range map[string]string{"the admin hub token": s.Token, "the supervisor hub token": supToken, "a forged token": forged} {
		if code, body := hubCall(t, s, http.MethodPost, claimPath(mergeStep.StepID), token, map[string]string{"nonce": "guess"}); code != http.StatusUnauthorized {
			t.Fatalf("claim with %s = %d %s; want 401", who, code, body)
		}
	}
	if denied := gateAudit(t, s, "release_step.claim"); len(denied) < 3 || slices.ContainsFunc(denied, func(r gateAuditRow) bool { return r.Outcome != "denied" }) {
		t.Fatalf("release_step.claim audit rows = %+v; want 3 denied", denied)
	}

	// qualify passes the RC qualification of head and lets the plan promote;
	// release merges the run's release PR at head and publishes tag.
	qualify := func(srv *Server, head, rcTag string) {
		t.Helper()
		if code, body := hubCall(t, srv, http.MethodPost, hubRepoPath+"/release-qualifications", supToken, map[string]any{
			"planId": plan.PlanID, "headSha": head, "rcTag": rcTag, "cycle": 1, "status": "passed",
			"layer1Status": "passed", "layer1DurationMs": 1000, "layer2Status": "skipped", "goldenTierAStatus": "passed",
		}); code != http.StatusCreated {
			t.Fatalf("POST /release-qualifications (%s) = %d %s; want 201", rcTag, code, body)
		}
	}
	release := func(srv *Server, n int, version string) {
		t.Helper()
		var mergeSHA string
		WaitFor(t, hubWait, fmt.Sprintf("the run's release PR #%d to merge", n), func() bool {
			var out struct {
				ReleasePRs []releasePRItem `json:"releasePrs"`
			}
			hubGetJSON(t, srv, "/api/v1/release-prs?repo="+url.QueryEscape(hubRepoName), &out)
			for _, p := range out.ReleasePRs {
				if p.PRNumber == n && p.MergeSHA != "" {
					mergeSHA = p.MergeSHA
					return true
				}
			}
			return false
		})
		gh.setRuns(mergeSHA, map[string]any{
			"id": 300 + n, "workflow_id": 2, "name": "release-please", "head_sha": mergeSHA, "status": "completed", "conclusion": "success",
			"html_url": "https://github.example/org/app/actions/runs/" + strconv.Itoa(300+n), "created_at": time.Now().UTC().Format(time.RFC3339),
		})
		forge.publish("v" + version)
	}

	// 4. Qualification, release and the rollout of 0.21.0.
	qualify(s, rel1SHA, "v0.21.0-rc.1")
	release(s, 30, "0.21.0")
	WaitFor(t, hubWait, "the rollout to merge Flux's pull request and wait for 0.21.0", func() bool {
		doc = readRun(s)
		ro := doc.step("rollout")
		return doc.State == hubstore.ReleaseRunRollingOut && ro.Detail.RolloutMergeSHA != "" && strings.Contains(ro.Detail.Waiting, "0.21.0")
	})
	if merges := mergedPRs(forge.gitops); !slices.Equal(merges, []string{"5"}) {
		t.Fatalf("org/gitops merges = %v; want Flux's #5", merges)
	}
	// A restart in the middle of the rollout, on the version it rolled out.
	s.Stop()
	s = startHub("0.21.0")
	if v := hubVersion(s); v != "0.21.0" {
		t.Fatalf("restarted hub reports version %q; want 0.21.0", v)
	}
	WaitFor(t, hubWait, "the restarted hub to verify the rollout and soak", func() bool {
		doc = readRun(s)
		return doc.soaking()
	})
	if merges, gitops := mergedPRs(gh), mergedPRs(forge.gitops); !slices.Equal(merges, []string{"21", "30"}) || !slices.Equal(gitops, []string{"5"}) {
		t.Fatalf("merges after the restart: org/app %v, org/gitops %v; want #21 and #30, and #5, each once", merges, gitops)
	}
	if ro := doc.step("rollout"); ro.Status != hubstore.ReleaseStepSucceeded || doc.Attempt != 1 {
		t.Fatalf("rollout after the restart = %+v, attempt %d; want succeeded in attempt 1", ro, doc.Attempt)
	}

	// 5. A failed soak rolls back through a revert of the rollout merge.
	if code, body := hubCall(t, s, http.MethodPost, runPath+"/soak", supToken, map[string]any{"action": "fail", "reason": "p99 latency regressed"}); code != http.StatusOK {
		t.Fatalf("supervisor soak fail = %d %s; want 200", code, body)
	}
	var revertBranch string
	WaitFor(t, hubWait, "the rollback pull request in org/gitops", func() bool {
		doc = readRun(s)
		revertBranch = doc.step("rollback").Detail.RevertBranch
		return doc.State == hubstore.ReleaseRunRollingBack && revertBranch != "" && len(forge.gitops.pullsOf(revertBranch)) == 1
	})
	revertHead := e.run(e.Root, "git", "--git-dir", gitopsOrigin, "rev-parse", "refs/heads/"+revertBranch)
	if msg := e.run(e.Root, "git", "--git-dir", gitopsOrigin, "log", "-1", "--format=%B", revertHead); !strings.Contains(msg, rolloutMerge) {
		t.Fatalf("rollback branch head %s: %q; want the revert of the rollout merge %s", revertHead, msg, rolloutMerge)
	}
	hubGetJSON(t, s, hubRepoPath+"/release-train", &train)
	if !train.ReleaseHold {
		t.Fatalf("release train after the failed soak = %+v; want the run's release hold", train)
	}
	// Its checks pass on the pushed revert.
	forge.gitops.update(revertBranch, func(p *forgePR) { p.SHA = revertHead })
	WaitFor(t, hubWait, "the rollback to merge and wait for 0.20.0", func() bool {
		doc = readRun(s)
		return doc.step("rollback").Detail.RolloutMergeSHA != "" && len(mergedPRs(forge.gitops)) == 2
	})
	s.Stop()
	s = startHub("0.20.0")
	WaitFor(t, hubWait, "the verified rollback to retry", func() bool {
		doc = readRun(s)
		return doc.State == hubstore.ReleaseRunRetrying && doc.step("rollback").Status == hubstore.ReleaseStepSucceeded
	})

	// 6. The run's fix merges through its hold; nothing else does.
	fixSHA := fmt.Sprintf("%040x", 0x21000031)
	gh.add(forgePR{Number: 31, Title: "fix: restore p99 latency", Ref: "fix/latency", SHA: fixSHA,
		Labels: []string{"release-run:" + runID}, Files: []string{"internal/hubserver/latency.go"}})
	WaitFor(t, hubWait, "the run to record its fix pull request", func() bool {
		doc = readRun(s)
		return slices.Contains(doc.step("fix").Detail.FixPRs, 31)
	})
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/22/merge", s.Token, map[string]string{"headSha": otherSHA}); code != http.StatusConflict {
		t.Fatalf("merge the unplanned #22 under the run's hold = %d %s; want 409", code, body)
	}
	// The fix lands on main as GitHub's squash commit.
	writeFile(t, filepath.Join(e.Repo, "docs", "latency.md"), "# Latency\n", 0o644)
	e.Git("add", "docs/latency.md")
	e.Git("commit", "--quiet", "-m", "fix: restore p99 latency (#31)")
	e.Git("push", "--quiet", "origin", "main")
	gh.setMain(e.Git("rev-parse", "HEAD"))
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/31/merge", s.Token, map[string]string{"headSha": fixSHA}); code != http.StatusOK {
		t.Fatalf("merge the run's fix #31 under its hold = %d %s; want 200", code, body)
	}
	WaitFor(t, hubWait, "attempt 2 to wait for its qualification", func() bool {
		doc = readRun(s)
		return doc.Attempt == 2 && doc.State == hubstore.ReleaseRunQualifying
	})

	// Attempt 2: qualification, release and the rollout of 0.21.1.
	gh.add(releasePR(32, "0.21.1", rel2SHA))
	forge.gitops.add(fluxPR(6, "v0.21.1", flux2SHA, ""))
	forge.setFile(flux2SHA, rolloutFile("v0.21.1"))
	qualify(s, rel2SHA, "v0.21.1-rc.1")
	release(s, 32, "0.21.1")
	WaitFor(t, hubWait, "attempt 2 to roll out 0.21.1", func() bool {
		doc = readRun(s)
		ro := doc.step("rollout")
		return doc.State == hubstore.ReleaseRunRollingOut && ro.Detail.RolloutMergeSHA != "" && strings.Contains(ro.Detail.Waiting, "0.21.1")
	})
	s.Stop()
	s = startHub("0.21.1")
	WaitFor(t, hubWait, "attempt 2 to soak", func() bool { return readRun(s).soaking() })
	// The soak's floor (soak_minutes = 15) passes on the seam clock.
	clock(20 * time.Minute)

	// The operator step after the soak: dispatched once, claimed once.
	var dispatch releaseDispatch
	WaitFor(t, hubWait, "the operator step's workflow dispatch", func() bool {
		d := forge.dispatched()
		if len(d) > 0 {
			dispatch = d[0]
		}
		return len(d) > 0
	})
	if dispatch.Workflow != smokeWorkflow || dispatch.Ref != "main" || dispatch.Inputs["step_id"] == "" || dispatch.Inputs["nonce"] == "" {
		t.Fatalf("operator dispatch = %+v; want %s on main with the step id and a nonce", dispatch, smokeWorkflow)
	}
	opStep := dispatch.Inputs["step_id"]
	jobToken := oidc.sign(t, map[string]any{
		"ref": "refs/heads/main", "workflow_ref": hubRepoName + "/.github/workflows/" + smokeWorkflow + "@refs/heads/main",
		"event_name": "workflow_dispatch", "run_id": "7001", "run_attempt": "1", "actor": "release-bot",
	})
	claim := map[string]string{"nonce": dispatch.Inputs["nonce"]}
	if code, body := hubCall(t, s, http.MethodPost, claimPath(opStep), jobToken, claim); code != http.StatusOK {
		t.Fatalf("operator job claim = %d %s; want 200", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, claimPath(opStep), jobToken, claim); code != http.StatusConflict || gateError(body) != "release-step-claimed" {
		t.Fatalf("second claim = %d %s; want 409 release-step-claimed", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/release-steps/"+url.PathEscape(opStep)+"/result", jobToken,
		map[string]string{"status": "succeeded", "summary": "smoke tests passed"}); code != http.StatusOK {
		t.Fatalf("operator job result = %d %s; want 200", code, body)
	}
	WaitFor(t, hubWait, "the run to be released", func() bool {
		doc = readRun(s)
		return doc.State == hubstore.ReleaseRunReleased
	})
	if op := doc.step("operator"); op.StepID != opStep || op.Status != hubstore.ReleaseStepSucceeded || doc.Attempt != 2 {
		t.Fatalf("released run: operator %+v attempt %d; want %s succeeded in attempt 2", op, doc.Attempt, opStep)
	}
	if n := len(forge.dispatched()); n != 1 {
		t.Fatalf("operator dispatches = %d; want 1", n)
	}
	if merges, gitops := mergedPRs(gh), mergedPRs(forge.gitops); !slices.Equal(merges, []string{"21", "30", "31", "32"}) || len(gitops) != 3 || gitops[2] != "6" {
		t.Fatalf("merges: org/app %v, org/gitops %v; want #21, #30, #31, #32 and #5, the revert, #6", merges, gitops)
	}
	hubGetJSON(t, s, hubRepoPath+"/release-train", &train)
	if train.ReleaseHold {
		t.Fatalf("release train after the release = %+v; want the run's hold lifted", train)
	}
	if rows := gateAudit(t, s, "release_step.claim"); !slices.ContainsFunc(rows, func(r gateAuditRow) bool { return r.Outcome == "ok" && r.Target == opStep }) ||
		!slices.ContainsFunc(rows, func(r gateAuditRow) bool { return r.Outcome == "denied" && r.Target == opStep }) {
		t.Fatalf("release_step.claim audit = %+v; want the claim of %s ok and the second denied", rows, opStep)
	}

	// The CLI: status names the run; the local self-release refuses.
	res = e.Run(ctx, e.Repo, bins.Lotan, "release", "run", "status", "--hub-repo", hubRepoName, "--json")
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &view) != nil ||
		view.Schema != "lotan.release.run/v1" || view.RunID != runID || view.Attempt != 2 || view.State != hubstore.ReleaseRunReleased {
		t.Fatalf("lotan release run status --json: exit %d stdout %s stderr %s; want run %s, attempt 2, released", res.Code, res.Stdout, res.Stderr, runID)
	}
	res = e.Run(ctx, e.Repo, bins.Lotan, "supervisor", "self-release", "run", "--json")
	if res.Code == 0 || !strings.Contains(res.Stderr, "controls releases of "+hubRepoName) || !strings.Contains(res.Stderr, "release run status") {
		t.Fatalf("lotan supervisor self-release run: exit %d stdout %s stderr %s; want a refusal naming the hub's release run", res.Code, res.Stdout, res.Stderr)
	}
	if tags := e.Run(ctx, src, "git", "tag", "--list"); strings.TrimSpace(tags.Stdout) != "" {
		t.Fatalf("self-release created tags %q; want none", tags.Stdout)
	}
	for _, g := range []*fakeGitHub{gh, forge.gitops} {
		if calls, _, _ := g.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "unhandled") }) {
			t.Errorf("the hub made REST calls the fake does not serve: %v", calls)
		}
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
