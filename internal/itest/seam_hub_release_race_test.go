//go:build integration

package itest_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// ---- IT-HUB-25 --------------------------------------------------------------

// TestITHubReleaseControlCIRace drives the main_ci race, bounded failed-jobs
// rerun, and supervisor resume journey on a real compiled lotan-server and
// lotan CLI over the loopback release fake forge:
//
//	a. Race case (default max_attempts): main_ci fails at commit S -> retrying.
//	   Supervisor resume while red is refused with 409 naming main_ci (audited
//	   with reason and refusal); retry=true is 403; another repo's supervisor is
//	   403. Supervisor rerun-failed-jobs for an unrelated workflow run is
//	   refused (409 mismatch); for the failed run through `lotan release run
//	   rerun-failed-jobs --reason` it succeeds (200), is audited, and the fake
//	   forge records the rerun; a second rerun in the same attempt is 409
//	   exhausted. Once the fake forge turns every run at S green, the hub auto
//	   re-reads while retrying and advances to qualifying on attempt 1 with no
//	   waiver and no release hold.
//	b. needs_human case (max_attempts = 1): main_ci fails -> needs_human.
//	   Supervisor resume while red is 409; after an admin sets release_hold,
//	   supervisor resume is 409 naming the hold; once the hold is lifted and
//	   main_ci is green at the exact failed commit, `lotan release run resume
//	   --reason` succeeds (200), is audited, and the run advances to qualifying
//	   on attempt 1.
func TestITHubReleaseControlCIRace(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-25",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/spec.md#A failed release retries at most twice before a human decides",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#A release run never takes over a person's hold or leaves a freeze behind",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Dedicated `RoleSupervisor` authentication and durable action audit",
			"openspec/specs/lotan/cli/spec.md#`lotan release run` shows and steers release runs",
		},
		RegressionBead: "lotan-q81xw.19",
		MaxDuration:    15 * time.Second,
	})
	e := NewEnv(t)
	// Poisoned: the hub must never run gh.
	e.InstallShim("gh", &GhState{})
	dolt := StartDolt(t)
	w := newRCWorld(t, e, dolt, rcWorldOptions{})
	gh, forge := w.gh, w.forge

	feat1SHA := w.featureBranch("feat/race-a", "docs/race-a.md")
	feat2SHA := w.featureBranch("feat/race-b", "docs/race-b.md")
	mainSHA := e.Git("rev-parse", "main")
	gh.add(forgePR{Number: 21, Title: "feat: race a", Ref: "feat/race-a", SHA: feat1SHA, Files: []string{"docs/race-a.md"}})
	gh.add(forgePR{Number: 23, Title: "feat: race b", Ref: "feat/race-b", SHA: feat2SHA, Files: []string{"docs/race-b.md"}})

	wfRun := func(id int64, sha, conclusion string) map[string]any {
		return map[string]any{
			"id": id, "workflow_id": 1, "name": "ci", "head_sha": sha,
			"status": "completed", "conclusion": conclusion,
			"html_url":   fmt.Sprintf("https://github.example/org/app/actions/runs/%d", id),
			"created_at": time.Now().UTC().Format(time.RFC3339),
		}
	}
	const failedRunA int64 = 401
	forge.setWorkflowRuns(mainSHA, wfRun(failedRunA, mainSHA, "failure"))

	s := w.start("0.20.0")
	supToken := w.supToken
	supOther := mintToken(t, s, "sup-other", "supervisor", "org/other")

	supTokenFile := filepath.Join(e.Root, "sup-token")
	writeFile(t, supTokenFile, supToken+"\n", 0o600)
	userCfg := filepath.Join(e.Home, ".lotan", "config.toml")
	writeUserCfg := func(srv *Server) {
		t.Helper()
		writeFile(t, userCfg, fmt.Sprintf(
			"[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\nsupervisor_token_file = %q\n",
			srv.Addr, srv.TokenFile, supTokenFile), 0o600)
	}
	writeUserCfg(s)
	// Drive `lotan release run` CLI commands as the repo-scoped supervisor.
	e.Setenv(supervisorrun.EnvSupervisorRuntime, "1")

	hasAudit := func(action, role, outcome, target, reasonSub, refusalSub string) bool {
		t.Helper()
		for _, r := range gateAudit(t, s, action) {
			if r.ActorRole != role || r.Outcome != outcome || r.Target != target {
				continue
			}
			if reasonSub != "" && !strings.Contains(r.Reason, reasonSub) {
				continue
			}
			if refusalSub != "" {
				var detail map[string]any
				_ = json.Unmarshal(r.Detail, &detail)
				ref, _ := detail["refusal"].(string)
				if !strings.Contains(ref, refusalSub) {
					continue
				}
			}
			return true
		}
		return false
	}

	// ---- (a) Race case: main_ci fails at commit S -> retrying ----
	run1 := w.approvedRun("plan-rc-25-race", "0.25.0", "feat: race a", map[string]any{
		"items":            []map[string]any{{"pr": 21, "coupling": "none"}},
		"databaseRollback": "proven",
	})
	var doc releaseRunFull
	WaitFor(t, hubWait, "run1 main_ci failure to enter retrying", func() bool {
		doc = w.readRun(run1)
		return doc.State == hubstore.ReleaseRunRetrying && doc.step("main_ci").Status == hubstore.ReleaseStepFailed
	})

	// Supervisor resume while red -> 409 naming main_ci not green, audited with reason + refusal.
	const redReason = "checking if main_ci recovered"
	if code, body := hubCall(t, s, http.MethodPost, run1.RunPath+"/resume", supToken, map[string]any{"reason": redReason}); code != http.StatusConflict || gateError(body) != "release-run-gate-not-green" || !strings.Contains(string(body), "main_ci") {
		t.Fatalf("supervisor resume while main_ci red = %d %s; want 409 release-run-gate-not-green naming main_ci", code, body)
	}
	if !hasAudit("release_run.resume", "supervisor", "denied", run1.RunID, redReason, "main_ci") {
		t.Fatalf("release_run.resume audit = %+v; want supervisor denied row with reason %q and refusal naming main_ci", gateAudit(t, s, "release_run.resume"), redReason)
	}

	// Supervisor resume with retry=true -> 403, audited denied.
	const retryReason = "attempting retry=true"
	if code, body := hubCall(t, s, http.MethodPost, run1.RunPath+"/resume", supToken, map[string]any{"retry": true, "reason": retryReason}); code != http.StatusForbidden || gateError(body) != "release-run-supervisor-denied" {
		t.Fatalf("supervisor resume retry=true = %d %s; want 403 release-run-supervisor-denied", code, body)
	}
	if !hasAudit("release_run.resume", "supervisor", "denied", run1.RunID, retryReason, "retry=true") {
		t.Fatalf("release_run.resume audit = %+v; want supervisor denied row for retry=true", gateAudit(t, s, "release_run.resume"))
	}

	// Wrong-repo supervisor -> 403, audited denied on api.request.
	if code, body := hubCall(t, s, http.MethodPost, run1.RunPath+"/resume", supOther, map[string]any{"reason": "wrong repo"}); code != http.StatusForbidden {
		t.Fatalf("wrong-repo supervisor resume = %d %s; want 403", code, body)
	}
	if !slices.ContainsFunc(gateAudit(t, s, "api.request"), func(r gateAuditRow) bool {
		return r.Outcome == "denied" && r.ActorRole == "supervisor" && strings.Contains(r.Target, "/release-runs/") && strings.HasSuffix(r.Target, "/resume")
	}) {
		t.Fatalf("api.request audit = %+v; want wrong-repo supervisor resume denied", gateAudit(t, s, "api.request"))
	}

	// Supervisor rerun-failed-jobs for an unrelated workflow run -> 409 mismatch.
	const mismatchReason = "unrelated workflow run"
	if code, body := hubCall(t, s, http.MethodPost, run1.RunPath+"/rerun-failed-jobs", supToken, map[string]any{"workflowRunId": 999999, "reason": mismatchReason}); code != http.StatusConflict || gateError(body) != "release-run-workflow-mismatch" {
		t.Fatalf("rerun-failed-jobs for unrelated workflow run = %d %s; want 409 release-run-workflow-mismatch", code, body)
	}
	if !hasAudit("release_run.rerun_failed_jobs", "supervisor", "denied", run1.RunID, mismatchReason, "999999") {
		t.Fatalf("release_run.rerun_failed_jobs audit = %+v; want supervisor denied row for mismatch", gateAudit(t, s, "release_run.rerun_failed_jobs"))
	}

	// Supervisor rerun-failed-jobs for the failed run via CLI -> 200, audited, fake forge records it.
	const rerunReason = "transient runner flake on main_ci"
	res := e.Run(ctx, e.Repo, bins.Lotan, "release", "run", "rerun-failed-jobs",
		"--workflow-run", fmt.Sprintf("%d", failedRunA),
		"--reason", rerunReason,
		"--hub-repo", hubRepoName,
		"--run", run1.RunID,
		"--json")
	var cliRun releaseRunDoc
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &cliRun) != nil || cliRun.Schema != "lotan.release.run/v1" || cliRun.RunID != run1.RunID {
		t.Fatalf("lotan release run rerun-failed-jobs: exit %d stdout %s stderr %s; want 0 with run %s", res.Code, res.Stdout, res.Stderr, run1.RunID)
	}
	if got := forge.reranFailedJobs(); !slices.Equal(got, []int64{failedRunA}) {
		t.Fatalf("fake forge reranFailedJobs = %v; want [%d]", got, failedRunA)
	}
	if !hasAudit("release_run.rerun_failed_jobs", "supervisor", "ok", run1.RunID, rerunReason, "") {
		t.Fatalf("release_run.rerun_failed_jobs audit = %+v; want supervisor ok row with reason %q", gateAudit(t, s, "release_run.rerun_failed_jobs"), rerunReason)
	}

	// Second rerun in the same attempt -> 409 exhausted, no second forge call.
	const secondRerunReason = "trying a second rerun"
	if code, body := hubCall(t, s, http.MethodPost, run1.RunPath+"/rerun-failed-jobs", supToken, map[string]any{"workflowRunId": failedRunA, "reason": secondRerunReason}); code != http.StatusConflict || gateError(body) != "release-run-rerun-exhausted" {
		t.Fatalf("second rerun-failed-jobs same attempt = %d %s; want 409 release-run-rerun-exhausted", code, body)
	}
	if got := forge.reranFailedJobs(); !slices.Equal(got, []int64{failedRunA}) {
		t.Fatalf("fake forge reranFailedJobs after exhausted attempt = %v; want still [%d]", got, failedRunA)
	}
	if !hasAudit("release_run.rerun_failed_jobs", "supervisor", "denied", run1.RunID, secondRerunReason, fmt.Sprintf("%d", failedRunA)) {
		t.Fatalf("release_run.rerun_failed_jobs audit = %+v; want supervisor denied row for exhausted rerun", gateAudit(t, s, "release_run.rerun_failed_jobs"))
	}

	// Fake forge turns every run at S green -> hub auto re-reads while retrying
	// and advances to qualifying on attempt 1 (no waiver, no hold).
	forge.setWorkflowRuns(mainSHA, wfRun(failedRunA, mainSHA, "success"))
	WaitFor(t, hubWait, "run1 to auto-advance to qualifying on attempt 1", func() bool {
		doc = w.readRun(run1)
		return doc.State == hubstore.ReleaseRunQualifying && doc.Attempt == 1 && doc.step("main_ci").Status == hubstore.ReleaseStepSucceeded
	})
	var train struct {
		ReleaseHold bool `json:"releaseHold"`
	}
	hubGetJSON(t, s, hubRepoPath+"/release-train", &train)
	if train.ReleaseHold {
		t.Fatal("release_hold active after auto-advance from main_ci race; want no hold")
	}

	// ---- (b) needs_human on max_attempts = 1 ----
	// Cancel run1 as admin, reconfigure max_attempts = 1, and restart the hub.
	if code, body := hubCall(t, s, http.MethodPost, run1.RunPath+"/cancel", s.Token, map[string]any{"reason": "finish part a"}); code != http.StatusOK {
		t.Fatalf("cancel run1 = %d %s; want 200", code, body)
	}
	f, err := os.OpenFile(w.supCfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open supervisor config: %v", err)
	}
	_, werr := fmt.Fprint(f, "max_attempts = 1\n")
	if cerr := f.Close(); werr != nil || cerr != nil {
		t.Fatalf("append max_attempts = 1: %v %v", werr, cerr)
	}
	const failedRunB int64 = 402
	forge.setWorkflowRuns(mainSHA, wfRun(failedRunB, mainSHA, "failure"))
	s = w.restart("0.20.0")
	writeUserCfg(s)

	run2 := w.approvedRun("plan-rc-25-nh", "0.25.1", "feat: race b", map[string]any{
		"items":            []map[string]any{{"pr": 23, "coupling": "none"}},
		"databaseRollback": "proven",
	})
	WaitFor(t, hubWait, "run2 main_ci failure on max_attempts=1 to enter needs_human", func() bool {
		doc = w.readRun(run2)
		return doc.State == hubstore.ReleaseRunNeedsHuman && doc.step("main_ci").Status == hubstore.ReleaseStepFailed
	})

	// Supervisor resume while red -> 409 gate-not-green.
	if code, body := hubCall(t, s, http.MethodPost, run2.RunPath+"/resume", supToken, map[string]any{"reason": "still red"}); code != http.StatusConflict || gateError(body) != "release-run-gate-not-green" {
		t.Fatalf("supervisor resume from needs_human while red = %d %s; want 409 release-run-gate-not-green", code, body)
	}

	// Person sets release_hold -> supervisor resume refused naming the hold.
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/holds", s.Token, map[string]any{"releaseHold": true, "reason": "operator freeze"}); code != http.StatusOK {
		t.Fatalf("admin set release_hold = %d %s; want 200", code, body)
	}
	const holdReason = "resume under hold"
	if code, body := hubCall(t, s, http.MethodPost, run2.RunPath+"/resume", supToken, map[string]any{"reason": holdReason}); code != http.StatusConflict || gateError(body) != "release-run-human-hold" || !strings.Contains(string(body), "release_hold") {
		t.Fatalf("supervisor resume under release_hold = %d %s; want 409 release-run-human-hold naming release_hold", code, body)
	}
	if !hasAudit("release_run.resume", "supervisor", "denied", run2.RunID, holdReason, "release_hold") {
		t.Fatalf("release_run.resume audit = %+v; want supervisor denied row naming release_hold", gateAudit(t, s, "release_run.resume"))
	}

	// Hold lifted + main_ci green at exact commit -> supervisor resume via CLI
	// (retry=false with --reason) succeeds (200), is audited, and run advances.
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/holds", s.Token, map[string]any{"releaseHold": false, "reason": "freeze lifted"}); code != http.StatusOK {
		t.Fatalf("admin lift release_hold = %d %s; want 200", code, body)
	}
	forge.setWorkflowRuns(mainSHA, wfRun(failedRunB, mainSHA, "success"))

	const greenResumeReason = "main_ci green at exact commit after rerun"
	res = e.Run(ctx, e.Repo, bins.Lotan, "release", "run", "resume",
		"--reason", greenResumeReason,
		"--hub-repo", hubRepoName,
		"--run", run2.RunID,
		"--json")
	var resumed releaseRunDoc
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &resumed) != nil || resumed.Schema != "lotan.release.run/v1" || resumed.RunID != run2.RunID {
		t.Fatalf("lotan release run resume --reason: exit %d stdout %s stderr %s; want 0 with run %s", res.Code, res.Stdout, res.Stderr, run2.RunID)
	}
	if !hasAudit("release_run.resume", "supervisor", "ok", run2.RunID, greenResumeReason, "") {
		t.Fatalf("release_run.resume audit = %+v; want supervisor ok row for %s with reason %q", gateAudit(t, s, "release_run.resume"), run2.RunID, greenResumeReason)
	}
	WaitFor(t, hubWait, "run2 to advance to qualifying on attempt 1 after supervisor resume", func() bool {
		doc = w.readRun(run2)
		return doc.State == hubstore.ReleaseRunQualifying && doc.Attempt == 1 && doc.step("main_ci").Status == hubstore.ReleaseStepSucceeded
	})
}
