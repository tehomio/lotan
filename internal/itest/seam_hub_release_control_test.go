//go:build integration

package itest_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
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
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/releaseplan"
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
		EarlyGeneration uint32 `json:"early_generation"`
		Generation      uint32 `json:"generation"`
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

// rcWorld is the world of a release run journey (IT-HUB-21, IT-HUB-24 and the
// release control leg of IT-HUB-12): org/app with
// [repos."org/app".release_control] on the seam server, over the release
// fake forge, the bare upstreams of org/app and of its GitOps rollout
// repository org/gitops, and its SQLite hub store.
type rcWorld struct {
	t *testing.T
	e *Env
	// forge is the fake forge; gh is its org/app.
	forge *releaseForge
	gh    *fakeGitHub
	// gitopsOrigin is org/gitops's bare upstream; gitopsWork a clone.
	gitopsOrigin, gitopsWork string
	reposCfg, supCfg         string
	// forgeTable is the [forge] table of the supervisor config.
	forgeTable string
	oidc       *seamOIDC
	clockFile  string
	offset     time.Duration
	// s is the running hub; addr its address, kept across restarts.
	s    *Server
	addr string
	// supToken is the supervisor token of org/app.
	supToken string
	// lastRun is the last release run view read, for the failure log.
	lastRun []byte
}

// rcRolloutPath is the rollout file of org/gitops.
const rcRolloutPath = "apps/lotan/release.yaml"

// rcWorldOptions are the release settings of org/app beyond the journey's
// defaults.
type rcWorldOptions struct {
	// ReleasePRMerge is [repos."org/app".release] release_pr_merge; "" is
	// "auto".
	ReleasePRMerge string
	// Control is appended to [repos."org/app".release_control]: further
	// keys, then further tables.
	Control string
}

// newRCWorld builds the world on e and dolt: org/gitops with the rollout of
// v0.20.0 on main, the forge, the repos and supervisor configs and the seam
// server's environment. The hub starts with start.
func newRCWorld(t *testing.T, e *Env, dolt *DoltServer, o rcWorldOptions) *rcWorld {
	t.Helper()
	keyPath, pub := writeForgeKey(t, e.Root)
	w := &rcWorld{
		t: t, e: e,
		gitopsOrigin: filepath.Join(e.Root, "gitops.git"), gitopsWork: filepath.Join(e.Root, "gitops"),
		forgeTable: fmt.Sprintf("[forge]\napp_id = %d\ninstallation_id = %d\nprivate_key_file = %q\n", forgeAppID, forgeInstallationID, keyPath),
		clockFile:  filepath.Join(e.Root, "seam-clock"),
	}
	// The GitOps repository: main carries the rollout of each version as a
	// real commit, so its revert can be made from the hub's mirror.
	e.run(e.Root, "git", "init", "--quiet", "--bare", w.gitopsOrigin)
	e.run(e.Root, "git", "clone", "--quiet", w.gitopsOrigin, w.gitopsWork)
	w.commitRollout("v0.20.0")
	w.forge = newReleaseForge(t, pub, nil, nil, rolloutFile("v0.20.0"))
	w.gh = w.forge.app
	w.gh.setMain(e.Git("rev-parse", "main"))

	w.supCfg = filepath.Join(e.Root, "supervisor.toml")
	w.writeSupCfg(o)
	w.reposCfg = forgeHubRepos(e, dolt, e.Origin)
	f, err := os.OpenFile(w.reposCfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "\n[[repos]]\nrepo_name = %q\ngit_remote_url = %q\ndefault_branch = \"main\"\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"app\"\n",
		gitopsRepo, w.gitopsOrigin, dolt.Port)
	if cerr := f.Close(); err != nil || cerr != nil {
		t.Fatalf("append %s to the repos config: %v %v", gitopsRepo, err, cerr)
	}

	// The seam server: release control on a clock the test steps forward, a
	// fast controller cadence, the version a start reports, and the test's
	// key for the operator jobs' OIDC tokens.
	w.oidc = newSeamOIDC(t)
	e.Setenv(seamEnvClock, w.clockFile)
	e.Setenv(seamEnvInterval, "25ms")
	e.Setenv(seamEnvJWKS, w.oidc.URL)
	t.Cleanup(func() {
		if t.Failed() && w.lastRun != nil {
			t.Logf("last release run view: %s", w.lastRun)
		}
	})
	return w
}

// writeSupCfg writes supervisor.toml for org/app using o so any release_control
// overrides land directly in [repos."org/app".release_control].
func (w *rcWorld) writeSupCfg(o rcWorldOptions) {
	w.t.Helper()
	writeFile(w.t, w.supCfg, w.forgeTable+fmt.Sprintf(`api_url = %q
timeout = "10s"

[release_prs]
poll_interval = "25ms"
nudge_after = "10s"

[release_pipeline]
enabled = true

[repos.%[2]q.release]
mode = "release-please"
workflow_name = "release-please"
release_pr_merge = %[3]q
merge_method = "squash"

[repos.%[2]q.release_control]
enabled = true
soak_minutes = 15
rollout_repo = %[4]q
rollout_file = %[5]q
rollout_marker = "# lotan-image"
%[6]s`, w.gh.URL, hubRepoName, cmp.Or(o.ReleasePRMerge, "auto"), gitopsRepo, rcRolloutPath, o.Control), 0o600)
}

// commitRollout commits and pushes the rollout of tag on org/gitops's main
// and returns the commit.
func (w *rcWorld) commitRollout(tag string) string {
	w.t.Helper()
	writeFile(w.t, filepath.Join(w.gitopsWork, rcRolloutPath), rolloutFile(tag), 0o644)
	w.e.run(w.gitopsWork, "git", "add", rcRolloutPath)
	w.e.run(w.gitopsWork, "git", "commit", "--quiet", "-m", "chore(flux): roll out "+tag)
	w.e.run(w.gitopsWork, "git", "push", "--quiet", "origin", "HEAD:main")
	return w.e.run(w.gitopsWork, "git", "rev-parse", "HEAD")
}

// featureBranch pushes branch with one commit adding file to org/app's
// upstream, as a pull request's head the hub's mirror can compare, and
// returns its head; main does not move.
func (w *rcWorld) featureBranch(branch, file string) string {
	w.t.Helper()
	e := w.e
	e.Git("checkout", "--quiet", "-b", branch)
	writeFile(w.t, filepath.Join(e.Repo, file), "# "+branch+"\n", 0o644)
	e.Git("add", file)
	e.Git("commit", "--quiet", "-m", "feat: "+branch)
	e.Git("push", "--quiet", "origin", branch)
	sha := e.Git("rev-parse", "HEAD")
	e.Git("checkout", "--quiet", "main")
	return sha
}

// step steps the release control clock forward by d.
func (w *rcWorld) step(d time.Duration) {
	w.offset += d
	writeFile(w.t, w.clockFile, w.offset.String(), 0o600)
}

// start starts the hub reporting version, on the address of the hub before
// it, if any, so a connected client finds it again. A stopped server may
// hold the row lock of the step it was in until the lock's TTL
// (hubstore.DefaultReleaseStepLockTTL) passes, so a restart steps the clock
// past it; well within the rollout's verify timeout.
func (w *rcWorld) start(version string) *Server {
	w.t.Helper()
	w.e.Setenv(seamEnvVersion, version)
	args := []string{"--repos-config", w.reposCfg, "--supervisor-config", w.supCfg}
	restart := w.addr != ""
	if restart {
		args = append(args, "--listen", w.addr)
	}
	w.s = w.e.StartSeamServer(args...)
	w.addr = w.s.Addr
	waitHubRepo(w.t, w.s)
	if restart {
		w.step(hubstore.DefaultReleaseStepLockTTL + time.Minute)
	} else {
		w.supToken = mintToken(w.t, w.s, "sup-rc", "supervisor", hubRepoName)
	}
	return w.s
}

// restart stops the hub and starts it again reporting version.
func (w *rcWorld) restart(version string) *Server {
	w.t.Helper()
	w.s.Stop()
	return w.start(version)
}

// version is the build version the hub reports.
func (w *rcWorld) version() string {
	w.t.Helper()
	var info struct {
		ServerVersion string `json:"serverVersion"`
	}
	hubGetJSON(w.t, w.s, "/api/v1/hub", &info)
	return info.ServerVersion
}

// decide approves card approvalID as the admin.
func (w *rcWorld) decide(approvalID string) (int, []byte) {
	w.t.Helper()
	return hubCall(w.t, w.s, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(approvalID)+"/decide", w.s.Token,
		map[string]string{"decision": "approved", "note": "ship it"})
}

// cards is the approval cards of org/app of kind with status ("" is any).
func (w *rcWorld) cards(kind, status string) []approvalItem {
	w.t.Helper()
	var out struct {
		Approvals []approvalItem `json:"approvals"`
	}
	path := "/api/v1/approvals?hub_repo_id=" + url.QueryEscape(hubRepoName) + "&kind=" + url.QueryEscape(kind)
	if status != "" {
		path += "&status=" + status
	}
	hubGetJSON(w.t, w.s, path, &out)
	return out.Approvals
}

// waitCard waits for the pending card of kind on targetRef and returns its id.
func (w *rcWorld) waitCard(kind, targetRef string) string {
	w.t.Helper()
	var id string
	WaitFor(w.t, hubWait, "the pending "+kind+" card of "+targetRef, func() bool {
		for _, a := range w.cards(kind, "pending") {
			if a.TargetRef == targetRef {
				id = a.ApprovalID
				return true
			}
		}
		return false
	})
	return id
}

// rcPlan is a release plan with its run.
type rcPlan struct {
	PlanID, RunID string
	// Path is the plan's route and RunPath its run's.
	Path, RunPath string
}

// approvedRun proposes plan planID of title for version with the control
// document, attached by the supervisor, and approves the plan and the run's
// contents; it returns once the run bound the approved digest.
func (w *rcWorld) approvedRun(planID, version, title string, control map[string]any) rcPlan {
	w.t.Helper()
	t, s := w.t, w.s
	var plan struct {
		PlanID         string `json:"planId"`
		PlanApprovalID string `json:"planApprovalId"`
	}
	code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-plans", s.Token, map[string]any{
		"planId": planID, "archetype": "versioned-artifact", "targetVersion": version, "title": title,
		"changedFiles": []string{"docs/widget.md"},
	})
	if code != http.StatusCreated || json.Unmarshal(body, &plan) != nil || plan.PlanApprovalID == "" {
		t.Fatalf("POST /release-plans %s = %d %s; want 201 with a plan card", planID, code, body)
	}
	p := rcPlan{PlanID: plan.PlanID, Path: hubRepoPath + "/release-plans/" + url.PathEscape(plan.PlanID)}
	var attached struct {
		Run releaseRunDoc `json:"run"`
	}
	code, body = hubCall(t, s, http.MethodPost, p.Path+"/control", w.supToken, map[string]any{"control": control})
	if code != http.StatusOK || json.Unmarshal(body, &attached) != nil || attached.Run.RunID == "" {
		t.Fatalf("supervisor attach to %s = %d %s; want 200 with its run", planID, code, body)
	}
	p.RunID = attached.Run.RunID
	p.RunPath = hubRepoPath + "/release-runs/" + url.PathEscape(p.RunID)
	if code, body := w.decide(plan.PlanApprovalID); code != http.StatusOK {
		t.Fatalf("approve plan %s = %d %s; want 200", planID, code, body)
	}
	if code, body := w.decide(w.waitCard("release-control-approve", p.RunID)); code != http.StatusOK {
		t.Fatalf("approve the contents of run %s = %d %s; want 200", p.RunID, code, body)
	}
	WaitFor(t, hubWait, "run "+p.RunID+" to bind its approved digest", func() bool { return w.readRun(p).ControlDigest != "" })
	return p
}

// readRun reads p's run view.
func (w *rcWorld) readRun(p rcPlan) releaseRunFull {
	w.t.Helper()
	var d releaseRunFull
	code, body := hubCall(w.t, w.s, http.MethodGet, p.RunPath, w.s.Token, nil)
	if code != http.StatusOK || json.Unmarshal(body, &d) != nil {
		w.t.Fatalf("GET %s = %d %s", p.RunPath, code, body)
	}
	w.lastRun = body
	return d
}

// releaseQualItem is one row returned by GET /api/v1/repos/{repoId}/release-qualifications.
type releaseQualItem struct {
	QualID      string          `json:"qualId"`
	PlanID      string          `json:"planId"`
	HeadSHA     string          `json:"headSha"`
	RCTag       string          `json:"rcTag"`
	Status      string          `json:"status"`
	Attestation json.RawMessage `json:"attestation"`
}

// qualifications lists recorded qualifications for org/app, optionally filtered by headSHA.
func (w *rcWorld) qualifications(headSHA string) []releaseQualItem {
	w.t.Helper()
	var out struct {
		Qualifications []releaseQualItem `json:"qualifications"`
	}
	path := hubRepoPath + "/release-qualifications"
	if headSHA != "" {
		path += "?head_sha=" + url.QueryEscape(headSHA)
	}
	hubGetJSON(w.t, w.s, path, &out)
	return out.Qualifications
}

// qualify passes the RC qualification of head and lets p's plan promote;
// extra adds fields to the qualification (such as its staging status).
func (w *rcWorld) qualify(p rcPlan, head, rcTag string, extra ...map[string]any) {
	w.t.Helper()
	qual := map[string]any{
		"planId": p.PlanID, "headSha": head, "rcTag": rcTag, "cycle": 1, "status": "passed",
		"layer1Status": "passed", "layer1DurationMs": 1000, "layer2Status": "skipped", "goldenTierAStatus": "passed",
	}
	for _, x := range extra {
		maps.Copy(qual, x)
	}
	if code, body := hubCall(w.t, w.s, http.MethodPost, hubRepoPath+"/release-qualifications", w.supToken, qual); code != http.StatusCreated {
		w.t.Fatalf("POST /release-qualifications (%s) = %d %s; want 201", rcTag, code, body)
	}
}

// releasePR is the Release Please pull request n of version.
func releasePR(n int, version, sha string) forgePR {
	return forgePR{Number: n, Title: "chore(main): release " + version, Ref: "release-please--branches--main", SHA: sha,
		Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}, Files: []string{"CHANGELOG.md"}}
}

// fluxPR is Flux's pull request n rolling out tag in org/gitops.
func fluxPR(n int, tag, sha, mergeSHA string) forgePR {
	return forgePR{Number: n, Title: "chore(flux): update lotan to " + tag, Ref: "flux/lotan-" + tag, SHA: sha, MergeSHA: mergeSHA,
		Author: "fluxcdbot", Files: []string{rcRolloutPath}}
}

// releaseMerge waits for the run's release PR n to merge and returns its
// merge commit.
func (w *rcWorld) releaseMerge(n int) string {
	w.t.Helper()
	var mergeSHA string
	WaitFor(w.t, hubWait, fmt.Sprintf("the run's release PR #%d to merge", n), func() bool {
		var out struct {
			ReleasePRs []releasePRItem `json:"releasePrs"`
		}
		hubGetJSON(w.t, w.s, "/api/v1/release-prs?repo="+url.QueryEscape(hubRepoName), &out)
		for _, p := range out.ReleasePRs {
			if p.PRNumber == n && p.MergeSHA != "" {
				mergeSHA = p.MergeSHA
				return true
			}
		}
		return false
	})
	return mergeSHA
}

// release waits for the run's release PR n to merge, passes its release
// workflow and publishes v<version>.
func (w *rcWorld) release(n int, version string) {
	w.t.Helper()
	mergeSHA := w.releaseMerge(n)
	w.gh.setRuns(mergeSHA, map[string]any{
		"id": 300 + n, "workflow_id": 2, "name": "release-please", "head_sha": mergeSHA, "status": "completed", "conclusion": "success",
		"html_url": "https://github.example/org/app/actions/runs/" + strconv.Itoa(300+n), "created_at": time.Now().UTC().Format(time.RFC3339),
	})
	w.forge.publish("v" + version)
}

// waitRollout waits for the run to merge Flux's pull request and wait for
// the hub to run version.
func (w *rcWorld) waitRollout(p rcPlan, version string) releaseRunFull {
	w.t.Helper()
	var doc releaseRunFull
	WaitFor(w.t, hubWait, "the rollout to merge Flux's pull request and wait for "+version, func() bool {
		doc = w.readRun(p)
		ro := doc.step("rollout")
		return doc.State == hubstore.ReleaseRunRollingOut && ro.Detail.RolloutMergeSHA != "" && strings.Contains(ro.Detail.Waiting, version)
	})
	return doc
}

// failSoak has the supervisor fail p's soak and waits for the rollback pull
// request of the rollout merge in org/gitops; it returns its branch.
func (w *rcWorld) failSoak(p rcPlan) string {
	w.t.Helper()
	if code, body := hubCall(w.t, w.s, http.MethodPost, p.RunPath+"/soak", w.supToken, map[string]any{"action": "fail", "reason": "p99 latency regressed"}); code != http.StatusOK {
		w.t.Fatalf("supervisor soak fail = %d %s; want 200", code, body)
	}
	var branch string
	WaitFor(w.t, hubWait, "the rollback pull request in org/gitops", func() bool {
		doc := w.readRun(p)
		branch = doc.step("rollback").Detail.RevertBranch
		return doc.State == hubstore.ReleaseRunRollingBack && branch != "" && len(w.forge.gitops.pullsOf(branch)) == 1
	})
	return branch
}

// passRollback passes the checks of the rollback pull request on branch at
// its pushed revert, so the run merges it; it returns the revert commit.
func (w *rcWorld) passRollback(branch string) string {
	w.t.Helper()
	head := w.e.run(w.e.Root, "git", "--git-dir", w.gitopsOrigin, "rev-parse", "refs/heads/"+branch)
	w.forge.gitops.update(branch, func(p *forgePR) { p.SHA = head })
	return head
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
	// itaudit:drift-reviewed=lotan-cxpa7.19
	// itaudit:drift-reviewed=lotan-cxpa7.20
	// itaudit:drift-reviewed=lotan-zrlc
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-21",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The hub measures the soak and the supervisor can only be stricter",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release-train capability gate and PR classification",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Ringed post-release promotion and automatic train freeze on soak failure",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Trusted per-repository release control settings",
			"openspec/specs/lotan/cli/release/spec.md#`lotan release run` shows and steers release runs",
			"openspec/specs/lotan/cli/release/spec.md#Local self-release refuses hub-controlled repositories",
			"openspec/specs/lotan/testing/spec.md#Release control integration journey",
		},
		MaxDuration: 15 * time.Second,
	})
	e := NewEnv(t)
	// Poisoned: the hub must never run gh.
	e.InstallShim("gh", &GhState{})
	dolt := StartDolt(t)
	const smokeWorkflow = "release-smoke.yml"
	w := newRCWorld(t, e, dolt, rcWorldOptions{Control: fmt.Sprintf("\n[repos.%q.release_control.operator_targets.\"ops/smoke\"]\nworkflow = %q\n", hubRepoName, smokeWorkflow)})
	gh, forge := w.gh, w.forge

	// 1. The trusted table fails closed at startup.
	rcTable := fmt.Sprintf("[repos.%q.release_control]\nenabled = true\n", hubRepoName)
	if res := refuseServe(ctx, e, "rc-attempts", w.forgeTable+"\n[release_pipeline]\nenabled = true\n\n"+rcTable+"max_attempts = 4\n"); res.Code != 2 || !strings.Contains(res.Stderr, "max_attempts") {
		t.Fatalf("serve with max_attempts = 4: exit %d stderr %q; want exit 2 naming max_attempts", res.Code, res.Stderr)
	}
	if res := refuseServe(ctx, e, "rc-no-pipeline", w.forgeTable+"\n"+rcTable); res.Code != 2 || !strings.Contains(res.Stderr, "release_pipeline") {
		t.Fatalf("serve with release control and no [release_pipeline]: exit %d stderr %q; want exit 2 naming [release_pipeline]", res.Code, res.Stderr)
	}

	// The planned pull request is a real branch of the upstream, so the hub's
	// mirror can compare both sides of it; main has not moved since. The
	// GitOps repository's main carries the rollout of the new version.
	main1SHA := e.Git("rev-parse", "main")
	featSHA := w.featureBranch("feat/widget", "docs/widget.md")
	rolloutMerge := w.commitRollout("v0.21.0")

	otherSHA := fmt.Sprintf("%040x", 0x21000022)
	rel1SHA, rel2SHA := fmt.Sprintf("%040x", 0x21000030), fmt.Sprintf("%040x", 0x21000032)
	flux1SHA, flux2SHA := fmt.Sprintf("%040x", 0x21000005), fmt.Sprintf("%040x", 0x21000006)
	gh.add(forgePR{Number: 21, Title: "feat: ship the widget", Ref: "feat/widget", SHA: featSHA, Files: []string{"docs/widget.md"}})
	gh.add(forgePR{Number: 22, Title: "feat: an unplanned capability", Ref: "feat/other", SHA: otherSHA})
	pr30 := releasePR(30, "0.21.0", rel1SHA)
	pr30.BaseSHA = main1SHA
	pr30.Files = []string{".release-please-manifest.json", "CHANGELOG.md"}
	gh.add(pr30)
	pr5 := fluxPR(5, "v0.21.0", flux1SHA, rolloutMerge)
	pr5.CI = "unknown"
	forge.gitops.add(pr5)
	forge.setFile(flux1SHA, rolloutFile("v0.21.0"))

	userCfg := filepath.Join(e.Home, ".lotan", "config.toml")
	src := filepath.Join(e.Root, "lotan-src")
	e.run(e.Root, "git", "init", "--quiet", "-b", "main", src)
	e.run(src, "git", "remote", "add", "origin", "git@example.com:"+hubRepoName+".git")
	// startHub starts or restarts the hub on version and points the CLI at it.
	startHub := func(version string) *Server {
		t.Helper()
		var srv *Server
		if w.s == nil {
			srv = w.start(version)
		} else {
			srv = w.restart(version)
		}
		writeFile(t, userCfg, fmt.Sprintf(
			"[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\n\n[supervisor.self_release]\nenabled = true\nsource_repo = %q\n",
			srv.Addr, srv.TokenFile, src), 0o600)
		return srv
	}
	s := startHub("0.20.0")
	supToken := w.supToken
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
	run := rcPlan{PlanID: plan.PlanID, RunID: runID, Path: planPath, RunPath: hubRepoPath + "/release-runs/" + url.PathEscape(runID)}
	if code, body := w.decide(plan.PlanApprovalID); code != http.StatusConflict || gateError(body) != "undeclared-coupling" || !strings.Contains(string(body), "#21") {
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
	if code, body := w.decide(plan.PlanApprovalID); code != http.StatusOK {
		t.Fatalf("approve the declared plan = %d %s; want 200", code, body)
	}
	// The plan card was opened before the document was attached, so a person
	// approves the contents on their own card, bound to their digest.
	if code, body := w.decide(w.waitCard("release-control-approve", runID)); code != http.StatusOK {
		t.Fatalf("approve the release contents = %d %s; want 200", code, body)
	}
	var doc releaseRunFull
	WaitFor(t, hubWait, "the run to bind its approved digest", func() bool { doc = w.readRun(run); return doc.ControlDigest != "" })
	digest := doc.ControlDigest

	// Attach refusals: the approved contents are bound; another repository's
	// supervisor reaches nothing.
	if code, body := hubCall(t, s, http.MethodPost, planPath+"/control", supToken, map[string]any{"control": control}); code != http.StatusConflict || gateError(body) != "release-contents-approved" {
		t.Fatalf("attach after the approval = %d %s; want 409 release-contents-approved", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, planPath+"/control", supOther, map[string]any{"control": control}); code != http.StatusForbidden {
		t.Fatalf("attach by another repository's supervisor = %d %s; want 403", code, body)
	}
	if d := w.readRun(run); d.ControlDigest != digest {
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
		doc = w.readRun(run)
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
	if code, body := hubCall(t, s, http.MethodPost, run.RunPath+"/reviews", supToken, map[string]any{"pr": 21, "headSha": featSHA, "verdict": "pass"}); code != http.StatusOK {
		t.Fatalf("supervisor combined-change review = %d %s; want 200", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, run.RunPath+"/soak", supToken, map[string]any{"action": "extend", "minutes": 30, "reason": "borderline"}); code != http.StatusConflict || gateError(body) != "release-run-not-soaking" {
		t.Fatalf("supervisor soak extension outside a soak = %d %s; want 409 release-run-not-soaking", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, run.RunPath+"/resume", supToken, map[string]any{"note": "go"}); code != http.StatusForbidden || gateError(body) != "release-run-supervisor-denied" {
		t.Fatalf("supervisor resume in qualifying state = %d %s; want 403 release-run-supervisor-denied (wrong state)", code, body)
	}
	for _, result := range []string{"healthy", "failed"} {
		if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-promotions/promo-rc-21/soak-result", supToken, map[string]string{"result": result}); code != http.StatusForbidden || gateError(body) != "release-control-soak" {
			t.Fatalf("supervisor %s soak result under release control = %d %s; want 403 release-control-soak", result, code, body)
		}
	}
	hubGetJSON(t, s, hubRepoPath+"/release-train", &train)
	if train.ReleaseHold {
		t.Fatal("a refused failed soak result set release_hold; want no hold")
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

	// 4. Qualification (ingested from rc_qualify.yml at main1SHA), base-commit
	// release PR merge, and Flux rollout with one-time empty commit trigger.
	// First, a success rc_qualify.yml run whose rc_tag skipped must never qualify.
	forge.addQualifyRun(t, qualifyRun{
		ID:         9101,
		HeadSHA:    main1SHA,
		HeadBranch: "main",
		Event:      "push",
		RunAttempt: 1,
		Status:     "completed",
		Conclusion: "success",
		Jobs: []qualifyJob{
			{Name: "rc_tag", Status: "completed", Conclusion: "skipped"},
			{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "skipped"},
			{Name: "rc_attest", Status: "completed", Conclusion: "skipped"},
		},
	})
	WaitFor(t, hubWait, "the hub to inspect the skipped rc_qualify.yml run", func() bool {
		return gh.count("GET /repos/org/app/actions/runs/9101/attempts/1/jobs") >= 2
	})
	doc = w.readRun(run)
	if doc.State != hubstore.ReleaseRunQualifying || doc.step("qualification").Status == hubstore.ReleaseStepSucceeded {
		t.Fatalf("skipped rc_qualify.yml run qualified attempt 1: state=%s qual=%+v", doc.State, doc.step("qualification"))
	}
	for _, q := range w.qualifications(main1SHA) {
		if q.Status == hubstore.ReleaseQualPassed {
			t.Fatalf("skipped rc_qualify.yml run recorded passed qualification: %+v", q)
		}
	}

	// Now serve a real passing rc_qualify.yml run at main1SHA with its sandbox report.
	forge.addQualifyRun(t, qualifyRun{
		ID:         9102,
		HeadSHA:    main1SHA,
		HeadBranch: "main",
		Event:      "push",
		RunAttempt: 1,
		Status:     "completed",
		Conclusion: "success",
		Jobs: []qualifyJob{
			{Name: "rc_tag", Status: "completed", Conclusion: "success"},
			{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "success"},
			{Name: "rc_attest", Status: "completed", Conclusion: "success"},
		},
		Report: map[string]any{
			"schema":            releaseplan.SandboxReportSchemaV1,
			"rc_version":        "0.21.0-rc.1",
			"head_sha":          main1SHA,
			"verdict":           "passed",
			"database_rollback": "proven",
			"elapsed_s":         12,
			"stages": []map[string]any{
				{"name": "golden_tier_a", "status": "passed", "duration_ms": 1200},
			},
		},
	})
	w.release(30, "0.21.0")
	var q1 *releaseQualItem
	for _, q := range w.qualifications(main1SHA) {
		if q.PlanID == plan.PlanID && strings.EqualFold(q.HeadSHA, main1SHA) && q.Status == hubstore.ReleaseQualPassed {
			cp := q
			q1 = &cp
			break
		}
	}
	if q1 == nil {
		t.Fatalf("attempt 1 qualifications for %s = %+v; want passed qualification with planId=%s headSha=%s", main1SHA, w.qualifications(main1SHA), plan.PlanID, main1SHA)
	}
	rd1, err := releaseplan.ParseReadiness(q1.Attestation)
	if err != nil || rd1.DatabaseRollback != "proven" || !strings.EqualFold(rd1.HeadSHA, main1SHA) || rd1.PlanID != plan.PlanID {
		t.Fatalf("attempt 1 readiness = %+v (err=%v); want valid readiness with database_rollback=proven headSha=%s planId=%s", rd1, err, main1SHA, plan.PlanID)
	}
	// Flux PR #5 started with no checks: after ReleaseFluxChecksGrace, the hub
	// pushes exactly one empty commit to trigger checks and then merges PR #5.
	WaitFor(t, hubWait, "the rollout to wait for Flux PR #5 checks before grace elapses", func() bool {
		doc = w.readRun(run)
		ro := doc.step("rollout")
		return doc.State == hubstore.ReleaseRunRollingOut && strings.Contains(ro.Detail.Waiting, "waits for green checks")
	})
	if commits := forge.gitopsEmptyCommits(); len(commits) != 0 {
		t.Fatalf("empty commits on org/gitops before grace = %+v; want 0", commits)
	}
	w.step(hubsupervisor.ReleaseFluxChecksGrace + 5*time.Second)
	w.waitRollout(run, "0.21.0")
	if commits := forge.gitopsEmptyCommits(); len(commits) != 1 {
		t.Fatalf("empty commits on org/gitops after grace = %+v; want exactly 1", commits)
	}
	if merges := mergedPRs(forge.gitops); !slices.Equal(merges, []string{"5"}) {
		t.Fatalf("org/gitops merges = %v; want Flux's #5", merges)
	}
	// A restart after Flux PR #5 is merged, on the version it rolled out:
	// confirms the restarted hub verifies the rollout without pushing a second
	// empty commit or re-merging (the pre-merge crash case for the Flux check
	// trigger is covered by unit tests).
	s = startHub("0.21.0")
	if v := w.version(); v != "0.21.0" {
		t.Fatalf("restarted hub reports version %q; want 0.21.0", v)
	}
	WaitFor(t, hubWait, "the restarted hub to verify the rollout and soak", func() bool {
		doc = w.readRun(run)
		return doc.soaking()
	})
	if commits := forge.gitopsEmptyCommits(); len(commits) != 1 {
		t.Fatalf("empty commits on org/gitops after server restart = %+v; want still 1", commits)
	}
	if merges, gitops := mergedPRs(gh), mergedPRs(forge.gitops); !slices.Equal(merges, []string{"21", "30"}) || !slices.Equal(gitops, []string{"5"}) {
		t.Fatalf("merges after the restart: org/app %v, org/gitops %v; want #21 and #30, and #5, each once", merges, gitops)
	}
	if ro := doc.step("rollout"); ro.Status != hubstore.ReleaseStepSucceeded || doc.Attempt != 1 {
		t.Fatalf("rollout after the restart = %+v, attempt %d; want succeeded in attempt 1", ro, doc.Attempt)
	}

	// 5. A failed soak rolls back through a revert of the rollout merge.
	revertBranch := w.failSoak(run)
	hubGetJSON(t, s, hubRepoPath+"/release-train", &train)
	if !train.ReleaseHold {
		t.Fatalf("release train after the failed soak = %+v; want the run's release hold", train)
	}
	revertHead := w.passRollback(revertBranch)
	if msg := e.run(e.Root, "git", "--git-dir", w.gitopsOrigin, "log", "-1", "--format=%B", revertHead); !strings.Contains(msg, rolloutMerge) {
		t.Fatalf("rollback branch head %s: %q; want the revert of the rollout merge %s", revertHead, msg, rolloutMerge)
	}
	WaitFor(t, hubWait, "the rollback to merge and wait for 0.20.0", func() bool {
		doc = w.readRun(run)
		return doc.step("rollback").Detail.RolloutMergeSHA != "" && len(mergedPRs(forge.gitops)) == 2
	})
	s = startHub("0.20.0")
	WaitFor(t, hubWait, "the verified rollback to retry", func() bool {
		doc = w.readRun(run)
		return doc.State == hubstore.ReleaseRunRetrying && doc.step("rollback").Status == hubstore.ReleaseStepSucceeded
	})

	// 6. The run's fix merges through its hold; nothing else does.
	fixSHA := fmt.Sprintf("%040x", 0x21000031)
	gh.add(forgePR{Number: 31, Title: "fix: restore p99 latency", Ref: "fix/latency", SHA: fixSHA,
		Labels: []string{"release-run:" + runID}, Files: []string{"internal/hubserver/latency.go"}})
	WaitFor(t, hubWait, "the run to record its fix pull request", func() bool {
		doc = w.readRun(run)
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
	main2SHA := e.Git("rev-parse", "HEAD")
	gh.setMain(main2SHA)
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/31/merge", s.Token, map[string]string{"headSha": fixSHA}); code != http.StatusOK {
		t.Fatalf("merge the run's fix #31 under its hold = %d %s; want 200", code, body)
	}
	WaitFor(t, hubWait, "attempt 2 to wait for its qualification", func() bool {
		doc = w.readRun(run)
		return doc.Attempt == 2 && doc.State == hubstore.ReleaseRunQualifying
	})

	// Attempt 2: qualification (passing rc_qualify.yml at main2SHA with no
	// rc-sandbox-report artifact -> database_rollback "unproven"), release and
	// the rollout of 0.21.1.
	pr32 := releasePR(32, "0.21.1", rel2SHA)
	pr32.BaseSHA = main2SHA
	pr32.Files = []string{".release-please-manifest.json", "CHANGELOG.md"}
	gh.add(pr32)
	forge.gitops.add(fluxPR(6, "v0.21.1", flux2SHA, ""))
	forge.setFile(flux2SHA, rolloutFile("v0.21.1"))
	forge.addQualifyRun(t, qualifyRun{
		ID:         9201,
		HeadSHA:    main2SHA,
		HeadBranch: "main",
		Event:      "push",
		RunAttempt: 1,
		Status:     "completed",
		Conclusion: "success",
		Jobs: []qualifyJob{
			{Name: "rc_tag", Status: "completed", Conclusion: "success"},
			{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "success"},
			{Name: "rc_attest", Status: "completed", Conclusion: "success"},
		},
	})
	w.release(32, "0.21.1")
	var q2 *releaseQualItem
	for _, q := range w.qualifications(main2SHA) {
		if q.PlanID == plan.PlanID && strings.EqualFold(q.HeadSHA, main2SHA) && q.Status == hubstore.ReleaseQualPassed {
			cp := q
			q2 = &cp
			break
		}
	}
	if q2 == nil {
		t.Fatalf("attempt 2 qualifications for %s = %+v; want passed qualification with planId=%s headSha=%s", main2SHA, w.qualifications(main2SHA), plan.PlanID, main2SHA)
	}
	rd2, err := releaseplan.ParseReadiness(q2.Attestation)
	if err != nil || rd2.DatabaseRollback != "unproven" || !strings.EqualFold(rd2.HeadSHA, main2SHA) || rd2.PlanID != plan.PlanID {
		t.Fatalf("attempt 2 readiness = %+v (err=%v); want valid readiness with database_rollback=unproven headSha=%s planId=%s", rd2, err, main2SHA, plan.PlanID)
	}
	w.waitRollout(run, "0.21.1")
	s = startHub("0.21.1")
	WaitFor(t, hubWait, "attempt 2 to soak", func() bool { return w.readRun(run).soaking() })
	// The soak's floor (soak_minutes = 15) passes on the seam clock.
	w.step(20 * time.Minute)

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
	jobToken := w.oidc.sign(t, map[string]any{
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
		doc = w.readRun(run)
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
