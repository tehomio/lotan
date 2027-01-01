package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// A run that recovers from what stopped it: held time is not counted, a
// resume restarts a failed rollback, a stopped run always gets its card and
// the wait for Flux's pull request is bounded (lotan-cxpa7.25 N6, N7).

const rcRevertPR = 4001

// setPersonHold writes the release train as a person does through the holds
// route.
func setPersonHold(t *testing.T, g *rcRig, release, deploy bool) {
	t.Helper()
	if err := g.st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
		ReleaseHold: release, DeployHold: deploy, HoldReason: "incident in progress", UpdatedBy: "aaron", UpdatedAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Held time is not counted and a resume restarts a failed rollback
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// The time a person holds the rollback does not count towards its merge
// wait: after an hour's hold, one passing merge error is waited out.
func TestReleaseControlDoesNotCountHeldTimeAgainstTheRollback(t *testing.T) {
	g := newRCRig(t, lotanControl)
	g.f.revertChecks = "PENDING"
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRollingBack, 5)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t) // the revert waits for its checks
	if d := stepDetail(t, g.steps(t, run.RunID, 1)["rollback"]); d["merge_since"] == nil {
		t.Fatalf("rollback step = %v, want its merge wait started", d)
	}

	setPersonHold(t, g, true, false)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	g.clk.t = g.clk.t.Add(2 * time.Hour)
	g.tick(t)
	setPersonHold(t, g, false, false)
	g.f.setPR(rcTevel, rcRevertPR, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	g.f.mergeErrs = 1
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)

	if st := g.steps(t, run.RunID, 1)["rollback"]; st.Status == hubstore.ReleaseStepFailed {
		t.Fatalf("rollback step failed after the hold: %s", st.DetailJSON)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 5)
	if g.f.count("merge "+rcTevel+"#4001") != 1 {
		t.Fatalf("calls = %v, want the revert merged after the passing error", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Held time is not counted and a resume restarts a failed rollback
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// A person's resume of a run whose rollback failed restarts the rollback,
// not the failed soak: the same revert merges and is verified.
func TestReleaseControlResumeRestartsAFailedRollback(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.revertChecks = "FAILURE"
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
	if st := g.steps(t, run.RunID, 1)["rollback"]; st.Status != hubstore.ReleaseStepFailed {
		t.Fatalf("rollback step = %s, want failed on its red checks", st.Status)
	}

	// The flaky check passes on a rerun; Aaron resumes the run.
	g.f.setPR(rcTevel, rcRevertPR, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
		t.Fatal(err)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingBack {
		t.Fatalf("run = %s after the resume, want rolling_back", got.State)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 5)
	if g.f.count("revert "+rcTevel) != 1 || g.f.count("merge "+rcTevel+"#4001") != 1 {
		t.Fatalf("calls = %v, want the same revert merged once", g.f.calls)
	}
	steps := g.steps(t, run.RunID, 1)
	if steps["rollback"].Status != hubstore.ReleaseStepSucceeded || steps["soak"].Status != hubstore.ReleaseStepFailed {
		t.Fatalf("rollback = %s, soak = %s; want the rollback verified and the failed soak not restarted",
			steps["rollback"].Status, steps["soak"].Status)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Held time is not counted and a resume restarts a failed rollback
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// The time a person holds the rollout does not count towards its merge
// wait either: after an hour's hold, one passing merge error is waited out.
func TestReleaseControlDoesNotCountHeldTimeAgainstTheRollout(t *testing.T) {
	g := newRCRig(t, lotanControl)
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if d := stepDetail(t, g.steps(t, run.RunID, 1)["rollout"]); d["merge_since"] == nil {
		t.Fatalf("rollout step = %v, want its merge wait started", d)
	}

	setPersonHold(t, g, true, false)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	g.clk.t = g.clk.t.Add(2 * time.Hour)
	g.tick(t)
	setPersonHold(t, g, false, false)
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	g.f.mergeErrs = 1
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)

	if st := g.steps(t, run.RunID, 1)["rollout"]; st.Status == hubstore.ReleaseStepFailed {
		t.Fatalf("rollout step failed after the hold: %s", st.DetailJSON)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 10)
	if g.f.count("merge "+rcTevel+"#3598") != 1 {
		t.Fatalf("calls = %v, want the rollout merged after the passing error", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Held time is not counted and a resume restarts a failed rollback
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// A resumed rollback whose revert merged but whose hub never went back is
// verified again from the resume: the merged revert is not merged again and
// the hub gets a fresh verify window.
func TestReleaseControlResumeVerifiesAMergedRollbackAgain(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.onMerge = func(repo string, n int) {
		if repo == rcTevel && n == rcCompanion {
			g.rt.set("0.16.0", "boot-2", g.clk.now())
		}
	}
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	for range int(hubsupervisor.ReleaseRolloutVerifyTimeout/time.Minute) + 5 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
		t.Fatalf("run = %s, want needs_human on an unverified rollback", got.State)
	}
	if g.f.count("merge "+rcTevel+"#4001") != 1 {
		t.Fatalf("calls = %v, want the revert merged", g.f.calls)
	}

	if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
		t.Fatal(err)
	}
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingBack {
		t.Fatalf("run = %s right after the resume, want rolling_back within a fresh verify window", got.State)
	}
	g.rt.set("0.15.0", "boot-3", g.clk.now())
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 5)
	if g.f.count("merge "+rcTevel+"#4001") != 1 {
		t.Fatalf("calls = %v, want the merged revert not merged again", g.f.calls)
	}
}

// stripRaised removes every stored escalation of the run's attempt, as if
// the hub stopped between storing the run and raising its card.
func stripRaised(t *testing.T, g *rcRig, runID string, attempt int) {
	t.Helper()
	ctx := context.Background()
	rows, err := g.st.ListReleaseSteps(ctx, runID, attempt)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range rows {
		d := stepDetail(t, s)
		if _, ok := d["raised"]; !ok {
			continue
		}
		delete(d, "raised")
		raw, _ := json.Marshal(d)
		if err := g.st.UpdateReleaseStepResult(ctx, s.StepID, s.Status, s.ExternalRef, string(raw), g.clk.now()); err != nil {
			t.Fatal(err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A lost card is rebuilt and the wait for Flux is bounded
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A stopped release run always has a card
// A run stopped for a person without a stored card (the hub stopped
// between storing the run and raising it) gets its card built from its
// stored state, once, with the lost card's dedup key.
func TestReleaseControlRaisesALostNeedsHumanCardFromStoredState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(g *rcRig)
		after func(t *testing.T, g *rcRig, runID string)
	}{
		{name: "a red rollout", setup: func(g *rcRig) {
			g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "FAILURE" })
		}, after: func(*testing.T, *rcRig, string) {}},
		{name: "a failed rollback", setup: func(g *rcRig) { g.f.revertChecks = "FAILURE" }, after: soakFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRCRig(t, lotanControl)
			tc.setup(g)
			run := g.attach(t)
			g.qualify(t, rcRelSHA, "0.16.0")
			tc.after(t, g, run.RunID)
			g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 40)
			lost := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
			if len(lost) == 0 {
				t.Fatalf("wakes = %+v, want a needs-human card", g.wakes)
			}

			stripRaised(t, g, run.RunID, 1)
			g.c, g.wakes = g.controller(t), nil
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			got := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
			if len(got) != 1 || got[0].DedupKey != lost[len(lost)-1].DedupKey {
				t.Fatalf("wakes = %+v, want the lost card %s raised once", got, lost[len(lost)-1].DedupKey)
			}
			if d := stepDetail(t, g.steps(t, run.RunID, 1)["fix"]); d["raised"] == nil {
				t.Fatalf("fix step = %v, want the card stored", d)
			}
			// Another restart raises the stored card again once under the
			// same dedup key (the supervisor merges it), never a second card.
			g.c, g.wakes = g.controller(t), nil
			for range 2 {
				g.clk.t = g.clk.t.Add(time.Minute)
				g.tick(t)
			}
			if got := escalations(g, hubsupervisor.WakeReleaseNeedsHuman); len(got) > 1 || (len(got) == 1 && got[0].DedupKey != lost[len(lost)-1].DedupKey) {
				t.Fatalf("wakes after another restart = %+v, want at most the lost card %s again", got, lost[len(lost)-1].DedupKey)
			}
		})
	}
}

// fluxControl rolls out through Flux's tag-only pull request, with no
// rollout companion.
const fluxControl = `{"items":[{"pr":10,"epic":"lotan-x1","coupling":"none"}],"databaseRollback":"proven"}`

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A lost card is rebuilt and the wait for Flux is bounded
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A stopped release run always has a card
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// The run waits for Flux's pull request of its tag for at most
// ReleaseMergeWaitTimeout, not counting time a person held it, and then
// stops for a person with a card.
func TestReleaseControlStopsWhenFluxOpensNoPullRequest(t *testing.T) {
	g := newRCRig(t, fluxControl)
	for _, n := range []int{rcFluxPR, rcCompanion} {
		g.f.setPR(rcTevel, n, func(p *fakeRCPR) { p.closed = true })
	}
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if w, _ := stepDetail(t, g.steps(t, run.RunID, 1)["rollout"])["waiting"].(string); !strings.Contains(w, "awaiting Flux") {
		t.Fatalf("rollout step waits on %q, want Flux's pull request", w)
	}

	// A person's deploy hold of two hours does not count.
	setPersonHold(t, g, false, true)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	g.clk.t = g.clk.t.Add(2 * time.Hour)
	g.tick(t)
	setPersonHold(t, g, false, false)
	for range int(hubsupervisor.ReleaseMergeWaitTimeout/time.Minute) - 5 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
		t.Fatalf("run = %s before the wait ran out, want still rolling out", got.State)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
	nh := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
	if len(nh) == 0 || !strings.Contains(nh[len(nh)-1].Summary, "no Flux pull request of v0.16.0") {
		t.Fatalf("needs-human wakes = %+v, want one about Flux's missing pull request", nh)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Held time is not counted and a resume restarts a failed rollback
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// A run still stored rolling back after its rollback failed (the hub
// stopped before it stored the run) was not resumed by a person: the
// failure is recorded and the run stops for a person, the rollback is not
// started again.
func TestReleaseControlDoesNotRestartAFailedRollbackWithoutAResume(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.revertChecks = "FAILURE"
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
	rb := g.steps(t, run.RunID, 1)["rollback"]
	if rb.Status != hubstore.ReleaseStepFailed {
		t.Fatalf("rollback step = %s, want failed on its red checks", rb.Status)
	}

	// The hub stopped after storing the failed rollback, before the run.
	stripRaised(t, g, run.RunID, 1)
	rb = g.steps(t, run.RunID, 1)["rollback"]
	stored := g.run(t, run.RunID)
	stored.State, stored.UpdatedAt = hubstore.ReleaseRunRollingBack, rb.UpdatedAt
	if err := g.st.UpdateReleaseRun(ctx, stored); err != nil {
		t.Fatal(err)
	}
	g.f.setPR(rcTevel, rcRevertPR, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	reverts, merges := g.f.count("revert "+rcTevel), g.f.count("merge "+rcTevel+"#4001")
	g.c, g.wakes = g.controller(t), nil
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)

	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
		t.Fatalf("run = %s, want needs_human without a person's resume", got.State)
	}
	if g.f.count("revert "+rcTevel) != reverts || g.f.count("merge "+rcTevel+"#4001") != merges {
		t.Fatalf("calls = %v, want no second revert or merge", g.f.calls)
	}
	if st := g.steps(t, run.RunID, 1)["rollback"]; st.Status != hubstore.ReleaseStepFailed {
		t.Fatalf("rollback step = %s, want still failed", st.Status)
	}
	nh := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
	if len(nh) == 0 || !strings.Contains(strings.Join(nh[len(nh)-1].Facts["stops"].([]string), ","), string(releasecontrol.StopRollbackFailed)) {
		t.Fatalf("needs-human wakes = %+v, want one with the rollback-failed stop", nh)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Held time is not counted and a resume restarts a failed rollback
// P2-2: A person's resume of a failed rollback is not lost when AcquireReleaseStepLock
// bumps updated_at before a crash, nor when restartRollback hits a transient store error.
func TestReleaseControlRollbackResumeSurvivesLockAndStoreError(t *testing.T) {
	t.Run("lock bumps updated_at before crash", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, lotanControl)
		g.f.revertChecks = "FAILURE"
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		soakFailed(t, g, run.RunID)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)

		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		// Simulate hub taking the step lock (which bumps step.updated_at >= run.updated_at)
		// and crashing before restartRollback persists the step.
		rb := g.steps(t, run.RunID, 1)["rollback"]
		g.clk.t = g.clk.t.Add(time.Minute)
		if _, err := g.st.AcquireReleaseStepLock(ctx, rb.StepID, "crashed-hub", g.clk.now(), 5*time.Minute); err != nil {
			t.Fatalf("AcquireReleaseStepLock: %v", err)
		}
		// Lock expires after restart; revert PR is now green.
		g.f.setPR(rcTevel, rcRevertPR, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
		g.rt.set("0.15.0", "boot-3", g.clk.now())
		g.c = g.controller(t)
		g.clk.t = g.clk.t.Add(10 * time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
		if g.f.count("merge "+rcTevel+"#4001") != 1 {
			t.Fatalf("calls = %v, want the revert merged after restart", g.f.calls)
		}
	})
	t.Run("transient store error on restartRollback", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, lotanControl)
		fs, _ := withFaults(t, g)
		g.f.revertChecks = "FAILURE"
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		soakFailed(t, g, run.RunID)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)

		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		rbBefore := g.steps(t, run.RunID, 1)["rollback"]
		wantFailure, _ := stepDetail(t, rbBefore)["failure"].(string)
		if wantFailure == "" {
			t.Fatalf("rollback failure is empty before resume")
		}
		g.f.setPR(rcTevel, rcRevertPR, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
		fs.set(func(s *faultyStore) { s.failStepTransition = true })
		g.clk.t = g.clk.t.Add(time.Minute)
		if _, err := g.c.Tick(ctx); err == nil {
			t.Fatalf("Tick = nil, want transient store error")
		}

		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingBack {
			t.Fatalf("run = %s after transient store error, want rolling_back", got.State)
		}
		rbAfter := g.steps(t, run.RunID, 1)["rollback"]
		if rbAfter.Status != hubstore.ReleaseStepFailed {
			t.Fatalf("rollback step = %s, want failed", rbAfter.Status)
		}
		if gotFail, _ := stepDetail(t, rbAfter)["failure"].(string); gotFail != wantFailure {
			t.Fatalf("rollback failure = %q, want %q preserved", gotFail, wantFailure)
		}
		// Next tick succeeds and completes the rollback.
		g.rt.set("0.15.0", "boot-3", g.clk.now())
		g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	})
	t.Run("resumed rollback gets a fresh verify window and needs a person after a second failure", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, lotanControl)
		g.pol.Fleet = false
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		soakFailed(t, g, run.RunID)
		g.f.onMerge = nil

		// Let the revert PR merge, while runtime stays stuck on 0.16.0 so rollback
		// verification times out and stops for a person.
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 30)
		rbFailed := g.steps(t, run.RunID, 1)["rollback"]
		if rbFailed.Status != hubstore.ReleaseStepFailed {
			t.Fatalf("rollback step = %s, want failed after verify timeout", rbFailed.Status)
		}

		// Resume: verification must get a fresh window instead of immediately timing out.
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)

		rbResumed := g.steps(t, run.RunID, 1)["rollback"]
		if rbResumed.Status != hubstore.ReleaseStepRunning {
			t.Fatalf("rollback step after resume = %s (%s), want running with fresh verify window", rbResumed.Status, rbResumed.DetailJSON)
		}

		// Stay within the fresh verify window: still running.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout - 2*time.Minute)
		g.tick(t)
		if st := g.steps(t, run.RunID, 1)["rollback"]; st.Status != hubstore.ReleaseStepRunning {
			t.Fatalf("rollback step inside fresh verify window = %s (%s), want running", st.Status, st.DetailJSON)
		}

		// Let the fresh verify window expire: fails again and must NOT auto-restart
		// without another person calling Resume.
		g.clk.t = g.clk.t.Add(5 * time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
		for range 3 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("run = %s after second failure without person resume, want needs_human", got.State)
		}
		if st := g.steps(t, run.RunID, 1)["rollback"]; st.Status != hubstore.ReleaseStepFailed {
			t.Fatalf("rollback step = %s after second failure without person resume, want failed", st.Status)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin can always leave a release run, plan or freeze
// P3-2: A failed forward step whose HandledAt was lost (crash right after saveRun)
// is restarted on admin Resume instead of re-handling the same failure.
func TestReleaseControlResumeRestartsForwardStepWhenHandledAtMissing(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "FAILURE" })
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 40)

	// Simulate crash between saveRun(needs_human) and writing s.detail.HandledAt.
	ro := g.steps(t, run.RunID, 1)["rollout"]
	d := stepDetail(t, ro)
	delete(d, "handled_at")
	raw, _ := json.Marshal(d)
	if err := g.st.UpdateReleaseStepResult(ctx, ro.StepID, ro.Status, ro.ExternalRef, string(raw), g.clk.now()); err != nil {
		t.Fatal(err)
	}
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
		t.Fatal(err)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
		t.Fatalf("run = %s right after resume, want rolling_out", got.State)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 10)
	if st := g.steps(t, run.RunID, 1)["rollout"]; st.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("rollout step = %s, want succeeded after resume", st.Status)
	}
	if g.f.count("merge "+rcTevel+"#3598") != 1 {
		t.Fatalf("calls = %v, want rollout companion PR merged once", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// N1: A resumed rollout step keeps its RolloutPR, PreviousVersion and merge
// record across resume: Flux PR and staged-monorepo pin PR are not searched
// only among open PRs after merging, rollback is still offered on a later
// failure, and PreviousVersion is not overwritten by the newly running hub.
func TestReleaseControlResumeKeepsRolloutMergeAndPreviousVersion(t *testing.T) {
	t.Run("flux-pr-keeps-merge-record-and-offers-rollback", func(t *testing.T) {
		ctx := context.Background()
		const fluxControl = `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`
		g := newRCRig(t, fluxControl)
		// Flux PR merges, but hub does not come up on 0.16.0 yet.
		g.f.onMerge = func(repo string, n int) {
			if repo == rcTevel && n > 4000 {
				g.rt.set("0.15.0", "boot-3", g.clk.now())
			}
		}
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
		// Tick once so Flux PR #3597 merges and verifyRuntime starts waiting.
		g.tick(t)
		if g.f.count("merge "+rcTevel+"#3597") != 1 {
			t.Fatalf("calls = %v, want Flux PR #3597 merged", g.f.calls)
		}
		// Hold the release so the verify timeout stops at needs_human instead of auto-rolling back.
		setPersonHold(t, g, true, false)
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)

		// Lift the hold and resume: rollout must keep its merged Flux PR and
		// wait for runtime verification rather than searching open PRs again.
		setPersonHold(t, g, false, false)
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
			t.Fatalf("run after resume = %s, want rolling_out (waiting on verifyRuntime, not failing immediately)", got.State)
		}
		d := stepDetail(t, g.steps(t, run.RunID, 1)["rollout"])
		if pr, _ := d["rollout_pr"].(float64); int(pr) != rcFluxPR {
			t.Fatalf("rollout detail after resume = %v, want rollout_pr=%d kept", d, rcFluxPR)
		}
		if prev, _ := d["previous_version"].(string); prev != "0.15.0" {
			t.Fatalf("rollout detail after resume = %v, want previous_version=0.15.0 kept", d)
		}

		// If the hub still does not come up after another verify timeout, the
		// run must still know the rollout merged and roll it back.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 15)
		if g.f.count("revert "+rcTevel) != 1 {
			t.Fatalf("calls = %v, want rollback revert opened for the kept Flux rollout merge", g.f.calls)
		}
	})

	t.Run("companion-pr-keeps-previous-version-when-hub-already-upgraded", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, lotanControl)
		// Do not immediately upgrade runtime on companion merge so verifyRuntime times out,
		// and keep runtime on 0.16.0 when revert merges to verify rollback does not falsely pass.
		g.f.onMerge = func(string, int) {}
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
		// Companion PR #3598 gets tag committed, then merges.
		g.ticks(t, 3)
		if g.f.count("merge "+rcTevel+"#3598") != 1 {
			t.Fatalf("calls = %v, want companion PR #3598 merged", g.f.calls)
		}
		// Hold release so verify timeout goes to needs_human.
		setPersonHold(t, g, true, false)
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)

		// Now the hub comes up on the NEW version (0.16.0) before Aaron resumes.
		g.rt.set("0.16.0", "boot-2", g.clk.now())
		setPersonHold(t, g, false, false)
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 10)
		d := stepDetail(t, g.steps(t, run.RunID, 1)["rollout"])
		if prev, _ := d["previous_version"].(string); prev != "0.15.0" {
			t.Fatalf("rollout previous_version = %q, want 0.15.0 (must not be overwritten by running 0.16.0)", prev)
		}

		// Fail the soak: rollback must NOT count as verified while hub is still on 0.16.0.
		if _, err := g.c.FailSoak(ctx, run.RunID, "errors spiked", supActor); err != nil {
			t.Fatal(err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunRollingBack, 5)
		g.ticks(t, 3)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingBack {
			t.Fatalf("run = %s while hub still runs 0.16.0, want rolling_back (not falsely verified)", got.State)
		}
		// Once hub actually returns to 0.15.0, rollback verifies and run retries.
		g.rt.set("0.15.0", "boot-3", g.clk.now())
		g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 5)
	})

	t.Run("instance-pin-keeps-merge-record-and-verifies-workflows", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"unproven"}`)
		g.pol.Fleet, g.pol.RolloutRepo, g.pol.RolloutFile, g.pol.RolloutMarker = false, "", "", ""
		g.pol.Soak.Probes = quietSignals{}
		g.editPlan(t, func(p *hubstore.ReleasePlan) {
			p.Archetype = string(releasecontrol.ArchetypeStagedMonorepo)
		})
		const pin = 20
		g.f.addPR(repoID, supervisorforge.PRSummary{
			Number: pin, Title: "chore: pin instances to 0.16.0", HeadRef: "release-pin/0.16.0", BaseRef: "main",
			HeadSHA: "9999999999999999999999999999999999999999", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
		})
		var pinMergeSHA string
		g.f.onMerge = func(repo string, n int) {
			if repo == repoID && n == pin {
				g.f.mu.Lock()
				pinMergeSHA = g.f.prs[repo][n].mergeSHA
				g.f.mu.Unlock()
				// Initial deploy workflow fails.
				g.f.setWorkflowRuns(repoID, "asherah_deploy.yml", github.WorkflowRun{
					DatabaseID: 701, Status: "completed", Conclusion: "failure", HeadSHA: pinMergeSHA, CreatedAt: g.clk.now(),
				})
			}
		}
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		// Database rollback is unproven, so the workflow failure stops at needs_human.
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 40)
		if pinMergeSHA == "" {
			t.Fatal("instance pin PR did not merge")
		}

		// A deploy workflow that succeeded shortly after the original merge
		// (29m before resume) is only found if resume keeps the original
		// MergedAt (rather than resetting it to resume time) and keeps the
		// merge record without re-searching open PRs.
		g.clk.t = g.clk.t.Add(30 * time.Minute)
		g.f.setWorkflowRuns(repoID, "asherah_deploy.yml", github.WorkflowRun{
			DatabaseID: 702, Status: "completed", Conclusion: "success", HeadSHA: pinMergeSHA, CreatedAt: g.clk.now().Add(-29 * time.Minute),
		})
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 10)
		if st := g.steps(t, run.RunID, 1)["rollout"]; st.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("rollout step = %s, want succeeded after resume", st.Status)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
// N1: A soak that stopped for missing data (OutcomeEscalate) clears the stored
// escalate result on resume so the soak runs fresh instead of failing at once.
func TestReleaseControlResumeClearsSoakEscalateOutcome(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.pol.Fleet = false
	logSig := &toggleLogRate{}
	g.pol.Soak.LogRate = logSig

	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	// Set up Ring 1 promotion and soaking plan so Pipeline records the full lifecycle.
	g.editPlan(t, func(p *hubstore.ReleasePlan) {
		p.State = hubstore.ReleasePlanSoaking
	})
	if _, err := g.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-r1-esc", HubRepoID: repoID, PlanID: rcPlan, Ring: hubstore.ReleaseRing1ProdSoak,
		CommitSHA: rcRelSHA, ReleaseTag: "v0.16.0", Status: hubstore.ReleasePromoSoaking, StartedAt: g.clk.now(), UpdatedAt: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)

	// Telemetry goes unreachable during soak: run past twice the planned soak
	// length (2 * 15m = 30m) until missing-data escalation.
	logSig.setErr(errors.New("loki unreachable"))
	for range 35 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if g.run(t, run.RunID).State == hubstore.ReleaseRunNeedsHuman {
			break
		}
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
		t.Fatalf("run = %s, want needs_human after soak missing-data escalation", got.State)
	}

	// Telemetry recovers; admin resumes the run.
	logSig.setErr(nil)
	if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
		t.Fatal(err)
	}
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunSoaking {
		t.Fatalf("run after resume = %s, want soaking (stored escalate result must be cleared)", got.State)
	}

	// Advance through a full fresh soak with healthy signals: run and plan both release.
	for range 20 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if g.run(t, run.RunID).State == hubstore.ReleaseRunReleased {
			break
		}
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunReleased {
		t.Fatalf("run = %s (soak=%s, step=%+v, plan=%s), want released after resumed soak passes",
			got.State, got.SoakJSON, g.steps(t, run.RunID, 1)["soak"], g.plan(t, rcPlan).State)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan = %s, want released after resumed soak passes", p.State)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// R1: A closed, never-merged Flux rollout PR is dropped on resume so the run
// picks the new open Flux PR instead of looping on the closed one.
func TestReleaseControlResumeReplacesClosedUnmergedFluxRolloutPR(t *testing.T) {
	ctx := context.Background()
	const fluxControl = `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`
	g := newRCRig(t, fluxControl)
	// Keep Flux PR #3597 unmerged on the first rollout tick so the hub records it without merging.
	g.f.setPR(rcTevel, rcFluxPR, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
	g.tick(t)
	if pr, _ := stepDetail(t, g.steps(t, run.RunID, 1)["rollout"])["rollout_pr"].(float64); int(pr) != rcFluxPR {
		t.Fatalf("rollout_pr = %v, want %d recorded before close", pr, rcFluxPR)
	}

	// Close #3597 (and the unused companion fixture #3598): run stops for a person.
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.closed = true })
	g.f.setPR(rcTevel, rcFluxPR, func(p *fakeRCPR) { p.closed = true })
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)

	// Open a replacement Flux PR #3700 (tag-only, green) and resume.
	const newFluxPR = 3700
	g.f.addPR(rcTevel, supervisorforge.PRSummary{
		Number: newFluxPR, Title: "flux: 0.16.0 (replacement)", HeadRef: "flux/0.16.0-v2", BaseRef: "main",
		HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", BaseSHA: rcFluxBase, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
	}, rcFile)
	g.f.putFile(rcTevel, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", rcFile, "spec:\n"+markerLine("v0.16.0")+"\n")
	g.f.onMerge = func(repo string, n int) {
		if repo == rcTevel && n == newFluxPR {
			g.rt.set("0.16.0", "boot-2", g.clk.now())
		}
	}

	if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 10)
	if g.f.count(fmt.Sprintf("merge %s#%d", rcTevel, newFluxPR)) != 1 {
		t.Fatalf("calls = %v, want replacement Flux PR #%d merged", g.f.calls, newFluxPR)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// R1 (zaphon): After a failed deploy of pin PR #20 with unproven DB rollback,
// opening a newer pin PR #21 of the same version and resuming takes #21 and
// notes the replacement in the run, while keeping the superseded merge counted
// so a later failure still freezes other plans.
func TestReleaseControlResumeTakesNewerPinPRAfterFailedDeploy(t *testing.T) {
	ctx := context.Background()
	const oldPin, newPin = 20, 21
	startFailedPin := func(t *testing.T) (*rcRig, hubstore.ReleaseRun) {
		t.Helper()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"unproven"}`)
		g.pol.Fleet, g.pol.RolloutRepo, g.pol.RolloutFile, g.pol.RolloutMarker = false, "", "", ""
		g.pol.Soak.Probes = quietSignals{}
		g.editPlan(t, func(p *hubstore.ReleasePlan) {
			p.Archetype = string(releasecontrol.ArchetypeStagedMonorepo)
		})
		g.f.addPR(repoID, supervisorforge.PRSummary{
			Number: oldPin, Title: "chore: pin instances to 0.16.0", HeadRef: "release-pin/0.16.0", BaseRef: "main",
			HeadSHA: "9999999999999999999999999999999999999999", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
		})
		g.f.onMerge = func(repo string, n int) {
			if repo != repoID {
				return
			}
			g.f.mu.Lock()
			sha := g.f.prs[repo][n].mergeSHA
			g.f.mu.Unlock()
			switch n {
			case oldPin:
				g.f.setWorkflowRuns(repoID, "asherah_deploy.yml", github.WorkflowRun{
					DatabaseID: 701, Status: "completed", Conclusion: "failure", HeadSHA: sha, CreatedAt: g.clk.now(),
				})
			case newPin:
				g.f.setWorkflowRuns(repoID, "asherah_deploy.yml", github.WorkflowRun{
					DatabaseID: 702, Status: "completed", Conclusion: "success", HeadSHA: sha, CreatedAt: g.clk.now(),
				})
			}
		}
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 40)
		return g, run
	}

	t.Run("merges newer pin PR and records replacement", func(t *testing.T) {
		g, run := startFailedPin(t)
		g.f.addPR(repoID, supervisorforge.PRSummary{
			Number: newPin, Title: "chore: pin instances to 0.16.0 (fix)", HeadRef: "release-pin/0.16.0-fix", BaseRef: "main",
			HeadSHA: "8888888888888888888888888888888888888888", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
		})
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 10)
		if g.f.count(fmt.Sprintf("merge %s#%d", repoID, newPin)) != 1 {
			t.Fatalf("calls = %v, want newer pin PR #%d merged", g.f.calls, newPin)
		}
		d := stepDetail(t, g.steps(t, run.RunID, 1)["rollout"])
		if pr, _ := d["rollout_pr"].(float64); int(pr) != newPin {
			t.Fatalf("rollout_pr = %v, want %d", pr, newPin)
		}
		note, _ := d["note"].(string)
		if !strings.Contains(note, "#20") || !strings.Contains(note, "#21") {
			t.Fatalf("rollout step note = %q, want mention of replacing #20 with #21", note)
		}
	})

	t.Run("later failure of replacement pin PR still freezes other plans", func(t *testing.T) {
		g, run := startFailedPin(t)
		queueOtherPlan(t, g)
		// Open a replacement pin PR #21 that fails checks before merging.
		g.f.addPR(repoID, supervisorforge.PRSummary{
			Number: newPin, Title: "chore: pin instances to 0.16.0 (fix)", HeadRef: "release-pin/0.16.0-fix", BaseRef: "main",
			HeadSHA: "8888888888888888888888888888888888888888", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "FAILURE",
		})
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
		if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanFrozen {
			t.Fatalf("other plan = %s after replacement pin PR failed, want frozen because superseded pin #20 is live", p.State)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
// R2: After a soak stops for a person and the hub restarts on the same version
// before resume, the resumed soak checks version and health once and uses the
// current process as the new restart reference instead of rolling back.
func TestReleaseControlResumeSoakUsesCurrentProcessAfterHubRestart(t *testing.T) {
	ctx := context.Background()
	startEscalated := func(t *testing.T) (*rcRig, hubstore.ReleaseRun, *toggleLogRate) {
		t.Helper()
		g := newRCRig(t, lotanControl)
		g.pol.Fleet = false
		logSig := &toggleLogRate{}
		g.pol.Soak.LogRate = logSig
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.editPlan(t, func(p *hubstore.ReleasePlan) {
			p.State = hubstore.ReleasePlanSoaking
		})
		if _, err := g.st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
			PromoID: "promo-r2-" + t.Name(), HubRepoID: repoID, PlanID: rcPlan, Ring: hubstore.ReleaseRing1ProdSoak,
			CommitSHA: rcRelSHA, ReleaseTag: "v0.16.0", Status: hubstore.ReleasePromoSoaking, StartedAt: g.clk.now(), UpdatedAt: g.clk.now(),
		}); err != nil {
			t.Fatal(err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
		logSig.setErr(errors.New("loki unreachable"))
		for range 35 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if g.run(t, run.RunID).State == hubstore.ReleaseRunNeedsHuman {
				break
			}
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("run = %s, want needs_human after soak escalation", got.State)
		}
		return g, run, logSig
	}

	t.Run("same version new boot id passes soak without rollback", func(t *testing.T) {
		g, run, logSig := startEscalated(t)
		// Hub restarts on the same version 0.16.0 after config fix.
		logSig.setErr(nil)
		g.rt.set("0.16.0", "boot-3", g.clk.now())
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		for range 20 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if g.run(t, run.RunID).State == hubstore.ReleaseRunReleased {
				break
			}
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunReleased {
			t.Fatalf("run = %s (soak=%s), want released after resumed soak with new boot id", got.State, got.SoakJSON)
		}
		if g.f.count("revert "+rcTevel) != 0 {
			t.Fatalf("calls = %v, want no revert opened", g.f.calls)
		}
	})

	t.Run("subsequent restart after resume is still detected", func(t *testing.T) {
		g, run, logSig := startEscalated(t)
		logSig.setErr(nil)
		g.rt.set("0.16.0", "boot-3", g.clk.now())
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		// Start the resumed soak on boot-3.
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunSoaking {
			t.Fatalf("run = %s, want soaking on boot-3", got.State)
		}
		// Hub restarts again during the resumed soak (boot-3 -> boot-4): must roll back.
		g.rt.set("0.16.0", "boot-4", g.clk.now())
		g.clk.t = g.clk.t.Add(time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunRollingBack, 5)
	})

	t.Run("wrong version on resume stops for a person without rollback", func(t *testing.T) {
		g, run, logSig := startEscalated(t)
		logSig.setErr(nil)
		g.rt.set("0.15.0", "boot-3", g.clk.now())
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 5)
		if g.f.count("revert "+rcTevel) != 0 {
			t.Fatalf("calls = %v, want no revert opened when version mismatches on resume", g.f.calls)
		}
	})

	t.Run("transient soak save error on resume does not roll back", func(t *testing.T) {
		g, run, logSig := startEscalated(t)
		fs, _ := withFaults(t, g)
		logSig.setErr(nil)
		g.rt.set("0.16.0", "boot-3", g.clk.now())
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		fs.set(func(s *faultyStore) { s.failSoakSave = true })
		g.clk.t = g.clk.t.Add(time.Minute)
		if _, err := g.c.Tick(ctx); err == nil {
			t.Fatal("Tick = nil, want transient soak save error")
		}
		for range 20 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if g.run(t, run.RunID).State == hubstore.ReleaseRunReleased {
				break
			}
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunReleased {
			t.Fatalf("run = %s (soak=%s), want released after recovering from soak save error", got.State, got.SoakJSON)
		}
		if g.f.count("revert "+rcTevel) != 0 {
			t.Fatalf("calls = %v, want no revert opened after transient soak save error", g.f.calls)
		}
	})

	t.Run("unreadable runtime on resume stops for a person after timeout", func(t *testing.T) {
		g, run, logSig := startEscalated(t)
		logSig.setErr(nil)
		g.rt.setErr(errors.New("runtime health endpoint unreachable"))
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunSoaking {
			t.Fatalf("run = %s right after first runtime read error, want soaking", got.State)
		}
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 5)
		if len(g.woke(hubsupervisor.WakeReleaseNeedsHuman)) == 0 {
			t.Fatalf("want %s wake after runtime read timeout on soak resume", hubsupervisor.WakeReleaseNeedsHuman)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Held time is not counted and a resume restarts a failed rollback
// R7: After Resume restarts a failed rollback and the restarted revert fails
// again, the run returns to needs_human with a rollback-failed stop, and no
// further revert or merge happens without a second Resume, including after a
// controller restart.
func TestReleaseControlResumedRollbackThatFailsAgainRequiresSecondResume(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.revertChecks = "FAILURE"
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)

	// First Resume restarts the failed rollback, but checks are still red.
	if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
		t.Fatal(err)
	}
	g.wakes = nil
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
	rb := g.steps(t, run.RunID, 1)["rollback"]
	if rb.Status != hubstore.ReleaseStepFailed {
		t.Fatalf("rollback step = %s, want failed on second red check", rb.Status)
	}
	nh := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
	if len(nh) == 0 || !strings.Contains(strings.Join(nh[len(nh)-1].Facts["stops"].([]string), ","), string(releasecontrol.StopRollbackFailed)) {
		t.Fatalf("needs-human wakes = %+v, want rollback-failed stop", nh)
	}

	// Simulate the hub stopping after storing the second failed rollback,
	// before storing the run; even with green checks and a restarted
	// controller, the rollback must not restart without a second Resume.
	stripRaised(t, g, run.RunID, 1)
	rb = g.steps(t, run.RunID, 1)["rollback"]
	stored := g.run(t, run.RunID)
	stored.State, stored.UpdatedAt = hubstore.ReleaseRunRollingBack, rb.UpdatedAt
	if err := g.st.UpdateReleaseRun(ctx, stored); err != nil {
		t.Fatal(err)
	}
	g.f.setPR(rcTevel, rcRevertPR, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	reverts, merges := g.f.count("revert "+rcTevel), g.f.count("merge "+rcTevel+"#4001")
	g.c, g.wakes = g.controller(t), nil
	for range 2 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}

	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
		t.Fatalf("run = %s, want needs_human without a second Resume", got.State)
	}
	if g.f.count("revert "+rcTevel) != reverts || g.f.count("merge "+rcTevel+"#4001") != merges {
		t.Fatalf("calls = %v, want no further revert or merge without a second Resume", g.f.calls)
	}
	if st := g.steps(t, run.RunID, 1)["rollback"]; st.Status != hubstore.ReleaseStepFailed {
		t.Fatalf("rollback step = %s, want still failed", st.Status)
	}
	nh = escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
	if len(nh) == 0 || !strings.Contains(strings.Join(nh[len(nh)-1].Facts["stops"].([]string), ","), string(releasecontrol.StopRollbackFailed)) {
		t.Fatalf("needs-human wakes after restart = %+v, want rollback-failed stop", nh)
	}
}

func TestReleaseControlAutoAdvanceOnGreenMainCI(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	run := g.attach(t)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 15)

	// Pending run at failed SHA must not advance.
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "in_progress", HeadSHA: rcMainSHA})
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying {
		t.Fatalf("pending run: state = %s, want retrying", got.State)
	}

	// Empty runs at failed SHA must not advance.
	g.f.setRuns(rcMainSHA)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying {
		t.Fatalf("empty runs: state = %s, want retrying", got.State)
	}

	// Green run at a different SHA must not advance.
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA2})
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying {
		t.Fatalf("wrong SHA green run: state = %s, want retrying", got.State)
	}

	// Green at exact failed SHA, but admin owns the release -> stays retrying.
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})
	if _, err := g.st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{HubRepoID: repoID, OwnerRole: "admin", OwnerName: "aaron", Now: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying {
		t.Fatalf("admin owns release: state = %s, want retrying", got.State)
	}
	if err := g.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}

	// Green at exact failed SHA, but plan is frozen (plan hold) -> stays retrying.
	plan, err := g.st.GetReleasePlan(ctx, rcPlan)
	if err != nil {
		t.Fatal(err)
	}
	origPlanState := plan.State
	plan.State, plan.FreezeReason, plan.UpdatedAt = hubstore.ReleasePlanFrozen, "manual freeze", g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, plan, origPlanState); err != nil {
		t.Fatal(err)
	}
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying {
		t.Fatalf("frozen plan: state = %s, want retrying", got.State)
	}
	plan.State, plan.FreezeReason, plan.UpdatedAt = origPlanState, "", g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, plan, hubstore.ReleasePlanFrozen); err != nil {
		t.Fatal(err)
	}

	// Green at exact failed SHA, no owner, no hold -> auto-advances on attempt 1.
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	got := g.run(t, run.RunID)
	if got.Attempt != 1 {
		t.Fatalf("attempt = %d, want 1 (re-judged without starting attempt 2)", got.Attempt)
	}
	if got.State != hubstore.ReleaseRunQualifying {
		t.Fatalf("state = %s, want qualifying after main_ci re-judged green", got.State)
	}
	steps := g.steps(t, run.RunID, 1)
	if steps["main_ci"].Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("main_ci status = %s, want succeeded", steps["main_ci"].Status)
	}
	if steps["fix"].Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("fix step status = %s, want succeeded", steps["fix"].Status)
	}

	// Human hold must prevent auto-advance and escalate to needs_human instead.
	t.Run("human hold stops auto-advance", func(t *testing.T) {
		g2 := newRCRig(t, lotanControl)
		g2.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
		r2 := g2.attach(t)
		g2.until(t, r2.RunID, hubstore.ReleaseRunRetrying, 15)
		setPersonHold(t, g2, true, false)
		g2.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})
		g2.clk.t = g2.clk.t.Add(time.Minute)
		g2.tick(t)
		if got := g2.run(t, r2.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("human hold: state = %s, want needs_human", got.State)
		}
	})

	// Failed qualification with green main_ci must not auto-advance.
	t.Run("failed qualification with green main_ci does not auto-advance", func(t *testing.T) {
		g2 := newRCRig(t, lotanControl)
		r2 := g2.attach(t)
		g2.until(t, r2.RunID, hubstore.ReleaseRunQualifying, 15)
		failTime := g2.clk.now().Add(time.Minute)
		g2.clk.t = failTime
		if _, err := g2.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
			QualID: "qual-fail-no-advance", HubRepoID: repoID, PlanID: rcPlan, HeadSHA: rcMainSHA, Cycle: 1,
			Status: hubstore.ReleaseQualFailed, StartedAt: failTime, CompletedAt: new(failTime), UpdatedAt: failTime,
		}); err != nil {
			t.Fatal(err)
		}
		g2.until(t, r2.RunID, hubstore.ReleaseRunRetrying, 10)
		g2.clk.t = g2.clk.t.Add(time.Minute)
		g2.tick(t)
		if got := g2.run(t, r2.RunID); got.State != hubstore.ReleaseRunRetrying {
			t.Fatalf("failed qualification with green CI: state = %s, want retrying", got.State)
		}
	})
}

func TestReleaseControlRerunFailedJobsBoundedAndConcurrent(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.setRuns(rcMainSHA,
		github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA},
		github.WorkflowRun{DatabaseID: 901, Status: "in_progress", HeadSHA: rcMainSHA},
		github.WorkflowRun{DatabaseID: 902, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA},
	)
	g.f.setRuns(rcMainSHA2, github.WorkflowRun{DatabaseID: 999, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA2})
	run := g.attach(t)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 15)

	// Refusals: workflow mismatch (non-positive, wrong commit, pending, green).
	for _, tc := range []struct {
		name  string
		wfID  int64
		match error
	}{
		{"non-positive id", 0, hubsupervisor.ErrReleaseRunWorkflowMismatch},
		{"different commit", 999, hubsupervisor.ErrReleaseRunWorkflowMismatch},
		{"in progress run", 901, hubsupervisor.ErrReleaseRunWorkflowMismatch},
		{"green run", 902, hubsupervisor.ErrReleaseRunWorkflowMismatch},
	} {
		if _, err := g.c.RerunFailedJobs(ctx, run.RunID, tc.wfID, "flaky race", supActor); !errors.Is(err, tc.match) {
			t.Errorf("%s: got err %v, want %v", tc.name, err, tc.match)
		}
	}

	// Refusal: admin owns release.
	if _, err := g.st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{HubRepoID: repoID, OwnerRole: "admin", OwnerName: "aaron", Now: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.c.RerunFailedJobs(ctx, run.RunID, 900, "flaky race", supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunOwned) {
		t.Fatalf("admin owned: got %v, want ErrReleaseRunOwned", err)
	}
	if err := g.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}

	// Refusal: human hold.
	setPersonHold(t, g, true, false)
	if _, err := g.c.RerunFailedJobs(ctx, run.RunID, 900, "flaky race", supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunHumanHold) || !strings.Contains(err.Error(), "release_hold") {
		t.Fatalf("human hold: got %v, want ErrReleaseRunHumanHold naming release_hold", err)
	}
	setPersonHold(t, g, false, false)

	// Concurrent calls: exactly one succeeds, all others fail with ErrReleaseRunRerunExhausted naming 900.
	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = g.c.RerunFailedJobs(ctx, run.RunID, 900, "flaky race", supActor)
		}(i)
	}
	wg.Wait()
	succeeded, exhausted := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, hubsupervisor.ErrReleaseRunRerunExhausted):
			if !strings.Contains(err.Error(), "900") {
				t.Errorf("exhausted error %q does not name prior workflow run 900", err.Error())
			}
			exhausted++
		default:
			t.Errorf("unexpected concurrent error: %v", err)
		}
	}
	if succeeded != 1 || exhausted != workers-1 {
		t.Fatalf("concurrent rerun: succeeded=%d exhausted=%d, want 1 and %d", succeeded, exhausted, workers-1)
	}
	if n := g.f.count("rerun-failed-jobs " + repoID + " 900"); n != 1 {
		t.Fatalf("forge RerunFailedJobs called %d times, want 1", n)
	}
	step := g.steps(t, run.RunID, 1)["ci_rerun"]
	if step.Kind != string(releasecontrol.StepCIRerun) || step.ExternalRef != "900" || step.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("ci-rerun step = %+v, want kind=ci_rerun ref=900 status=succeeded", step)
	}

	// Attempt 2 gets a fresh rerun slot.
	fixSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 77, Title: "fix(ci): race", HeadRef: "fix/race", BaseRef: "main",
		HeadSHA: fixSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"}, "internal/hubsupervisor/release_control.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t) // controller records the open fix PR
	g.f.setPR(repoID, 77, func(p *fakeRCPR) { p.merged, p.mergeSHA = true, rcMainSHA2 })
	g.f.heads[repoID+"/main"] = rcMainSHA2
	g.f.setRuns(rcMainSHA2, github.WorkflowRun{DatabaseID: 950, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA2})
	g.until(t, run.RunID, hubstore.ReleaseRunPreparing, 5)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 20)
	if got := g.run(t, run.RunID); got.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", got.Attempt)
	}
	if _, err := g.c.RerunFailedJobs(ctx, run.RunID, 950, "attempt 2 flake", supActor); err != nil {
		t.Fatalf("attempt 2 first rerun: %v", err)
	}
	if _, err := g.c.RerunFailedJobs(ctx, run.RunID, 950, "attempt 2 second", supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunRerunExhausted) || !strings.Contains(err.Error(), "950") {
		t.Fatalf("attempt 2 second rerun = %v, want ErrReleaseRunRerunExhausted naming 950", err)
	}

	t.Run("state outside allowed and post-rollout refused", func(t *testing.T) {
		g2 := newRCRig(t, lotanControl)
		g2.f.revertChecks = "FAILURE"
		attached, err := g2.c.AttachControl(ctx, repoID, rcPlan, []byte(g2.control), supActor)
		if err != nil {
			t.Fatal(err)
		}
		if attached.Run.State != hubstore.ReleaseRunPreparing {
			t.Fatalf("attached state = %s, want preparing", attached.Run.State)
		}

		// Run in preparing (outside allowlist, no rollout merged) -> ErrReleaseRunState naming allowed states, no forge call.
		if _, err := g2.c.RerunFailedJobs(ctx, attached.Run.RunID, 900, "flaky", supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunState) || !strings.Contains(err.Error(), "must be merging, qualifying, releasing, retrying, or needs_human") {
			t.Fatalf("preparing rerun: got %v, want ErrReleaseRunState naming allowed states", err)
		}
		if n := g2.f.count("rerun-failed-jobs "); n != 0 {
			t.Fatalf("preparing rerun: forge called %d times, want 0", n)
		}

		// Advance through rollout and fail soak -> rollback fails -> needs_human after merged rollout -> refused, no forge call.
		r2 := g2.attach(t)
		g2.qualify(t, rcRelSHA, "0.16.0")
		g2.until(t, r2.RunID, hubstore.ReleaseRunSoaking, 40)
		if _, err := g2.c.FailSoak(ctx, r2.RunID, "errors spiked", supActor); err != nil {
			t.Fatal(err)
		}
		g2.until(t, r2.RunID, hubstore.ReleaseRunNeedsHuman, 15)
		if _, err := g2.c.RerunFailedJobs(ctx, r2.RunID, 900, "flaky", supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunState) || !strings.Contains(err.Error(), "already rolled out") {
			t.Fatalf("post-rollout needs_human rerun: got %v, want ErrReleaseRunState naming already rolled out", err)
		}
		if n := g2.f.count("rerun-failed-jobs "); n != 0 {
			t.Fatalf("post-rollout needs_human rerun: forge called %d times, want 0", n)
		}
	})

	t.Run("forge error marks ci_rerun failed and exhausts attempt slot", func(t *testing.T) {
		g2 := newRCRig(t, lotanControl)
		g2.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
		r2 := g2.attach(t)
		g2.until(t, r2.RunID, hubstore.ReleaseRunRetrying, 15)

		forgeErr := errors.New("github 502 bad gateway")
		g2.f.rerunFailedErr = forgeErr
		if _, err := g2.c.RerunFailedJobs(ctx, r2.RunID, 900, "flaky", supActor); !errors.Is(err, forgeErr) {
			t.Fatalf("forge error rerun: got %v, want %v", err, forgeErr)
		}
		step := g2.steps(t, r2.RunID, 1)["ci_rerun"]
		if step.Kind != string(releasecontrol.StepCIRerun) || step.ExternalRef != "900" || step.Status != hubstore.ReleaseStepFailed {
			t.Fatalf("ci-rerun step after forge error = %+v, want kind=ci_rerun ref=900 status=failed", step)
		}

		// Slot was claimed before the forge call, so a second call in the same attempt is exhausted.
		g2.f.rerunFailedErr = nil
		if _, err := g2.c.RerunFailedJobs(ctx, r2.RunID, 900, "retry after 502", supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunRerunExhausted) || !strings.Contains(err.Error(), "900") {
			t.Fatalf("second call after forge error = %v, want ErrReleaseRunRerunExhausted naming 900", err)
		}
		if n := g2.f.count("rerun-failed-jobs " + repoID + " 900"); n != 1 {
			t.Fatalf("forge RerunFailedJobs called %d times, want 1", n)
		}
	})
}

func TestReleaseControlAdminResumeFromRetrying(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	run := g.attach(t)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 15)

	// Admin retry=true from retrying is refused (retrying -> retrying is not allowed).
	if _, err := g.c.Resume(ctx, run.RunID, true, adminActor); !errors.Is(err, hubsupervisor.ErrReleaseRunState) {
		t.Fatalf("admin retry=true from retrying: got %v, want ErrReleaseRunState", err)
	}

	// Admin retry=false from retrying moves to merging on attempt 1 and marks fix succeeded.
	if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
		t.Fatalf("admin retry=false from retrying: %v", err)
	}
	got := g.run(t, run.RunID)
	if got.State != hubstore.ReleaseRunMerging || got.Attempt != 1 {
		t.Fatalf("after admin resume from retrying: state=%s attempt=%d, want merging attempt 1", got.State, got.Attempt)
	}
	if st := g.steps(t, run.RunID, 1)["fix"]; st.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("fix step = %s, want succeeded", st.Status)
	}
}

func TestReleaseControlSupervisorResume(t *testing.T) {
	ctx := context.Background()

	t.Run("main_ci from needs_human and refusals", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.pol.MaxAttempts = 1
		g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
		run := g.attach(t)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 15)

		// retry=true refused for supervisor.
		if _, err := g.c.Resume(ctx, run.RunID, true, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunSupervisorDenied) || !strings.Contains(err.Error(), "retry") {
			t.Fatalf("retry=true: got %v, want ErrReleaseRunSupervisorDenied naming retry", err)
		}

		// Gate still red -> ErrReleaseRunGateNotGreen.
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunGateNotGreen) || !strings.Contains(err.Error(), "main_ci is not green at failed commit "+rcMainSHA[:12]) {
			t.Fatalf("red gate: got %v, want ErrReleaseRunGateNotGreen naming main_ci and failed commit", err)
		}

		// Make gate green at exact SHA, test transient blocks.
		g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})

		// Admin owns release -> ErrReleaseRunOwned.
		if _, err := g.st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{HubRepoID: repoID, OwnerRole: "admin", OwnerName: "aaron", Now: g.clk.now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunOwned) {
			t.Fatalf("admin owned: got %v, want ErrReleaseRunOwned", err)
		}
		if err := g.st.DeleteReleaseOwner(ctx, repoID); err != nil {
			t.Fatal(err)
		}

		// Human hold -> ErrReleaseRunHumanHold.
		setPersonHold(t, g, true, false)
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunHumanHold) || !strings.Contains(err.Error(), "release_hold") {
			t.Fatalf("human hold: got %v, want ErrReleaseRunHumanHold naming release_hold", err)
		}
		setPersonHold(t, g, false, false)

		// Plan frozen -> ErrReleaseRunHumanHold.
		plan, err := g.st.GetReleasePlan(ctx, rcPlan)
		if err != nil {
			t.Fatal(err)
		}
		origState := plan.State
		plan.State, plan.FreezeReason, plan.UpdatedAt = hubstore.ReleasePlanFrozen, "paused", g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, plan, origState); err != nil {
			t.Fatal(err)
		}
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunHumanHold) || !strings.Contains(err.Error(), "frozen") {
			t.Fatalf("frozen plan: got %v, want ErrReleaseRunHumanHold naming frozen", err)
		}
		plan.State, plan.FreezeReason, plan.UpdatedAt = origState, "", g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, plan, hubstore.ReleasePlanFrozen); err != nil {
			t.Fatal(err)
		}

		// Clean green main_ci -> supervisor resumes successfully from needs_human.
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); err != nil {
			t.Fatalf("supervisor resume green main_ci: %v", err)
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunMerging {
			t.Fatalf("state after resume = %s, want merging", got.State)
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunQualifying || got.Attempt != 1 {
			t.Fatalf("after tick: state=%s attempt=%d, want qualifying attempt 1", got.State, got.Attempt)
		}

		// State outside {retrying, needs_human} -> ErrReleaseRunSupervisorDenied.
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunSupervisorDenied) || !strings.Contains(err.Error(), "state") {
			t.Fatalf("wrong state (qualifying): got %v, want ErrReleaseRunSupervisorDenied naming state", err)
		}
	})

	t.Run("main_ci from retrying", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
		run := g.attach(t)
		g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 15)

		g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); err != nil {
			t.Fatalf("supervisor resume main_ci from retrying: %v", err)
		}
		got := g.run(t, run.RunID)
		if got.State != hubstore.ReleaseRunMerging || got.Attempt != 1 {
			t.Fatalf("state=%s attempt=%d, want merging attempt 1", got.State, got.Attempt)
		}
		if st := g.steps(t, run.RunID, 1)["fix"]; st.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("fix step = %s, want succeeded", st.Status)
		}
	})

	t.Run("qualification from retrying", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		// Require staging on the plan so we can verify stagingSatisfied.
		plan, err := g.st.GetReleasePlan(ctx, rcPlan)
		if err != nil {
			t.Fatal(err)
		}
		plan.RequiresStaging, plan.UpdatedAt = true, g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, plan, plan.State); err != nil {
			t.Fatal(err)
		}
		run := g.attach(t)
		g.until(t, run.RunID, hubstore.ReleaseRunQualifying, 15)

		// Record a failed qualification at rcMainSHA.
		failTime := g.clk.now().Add(time.Minute)
		g.clk.t = failTime
		if _, err := g.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
			QualID: "qual-1", HubRepoID: repoID, PlanID: rcPlan, HeadSHA: rcMainSHA, Cycle: 1,
			Status: hubstore.ReleaseQualFailed, StartedAt: failTime, CompletedAt: new(failTime), UpdatedAt: failTime,
		}); err != nil {
			t.Fatal(err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)

		// Failed qualification -> ErrReleaseRunGateNotGreen.
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunGateNotGreen) {
			t.Fatalf("failed qual: got %v, want ErrReleaseRunGateNotGreen", err)
		}

		// Waived qualification at exact SHA -> still ErrReleaseRunGateNotGreen (never waived).
		t2 := g.clk.now().Add(time.Minute)
		if _, err := g.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
			QualID: "qual-waived", HubRepoID: repoID, PlanID: rcPlan, HeadSHA: rcMainSHA, Cycle: 2,
			Status: hubstore.ReleaseQualWaived, StagingStatus: hubstore.ReleaseCheckPassed, WaivedBy: "aaron",
			StartedAt: t2, CompletedAt: new(t2), UpdatedAt: t2,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunGateNotGreen) || !strings.Contains(err.Error(), "waiv") {
			t.Fatalf("waived qual: got %v, want ErrReleaseRunGateNotGreen naming waiver", err)
		}

		// Passed qualification at exact SHA, but staging not passed -> ErrReleaseRunGateNotGreen.
		t3 := t2.Add(time.Minute)
		if _, err := g.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
			QualID: "qual-nostaging", HubRepoID: repoID, PlanID: rcPlan, HeadSHA: rcMainSHA, Cycle: 3,
			Status: hubstore.ReleaseQualPassed, StagingStatus: hubstore.ReleaseCheckFailed,
			StartedAt: t3, CompletedAt: new(t3), UpdatedAt: t3,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunGateNotGreen) || !strings.Contains(err.Error(), "staging") {
			t.Fatalf("staging not satisfied: got %v, want ErrReleaseRunGateNotGreen naming staging", err)
		}

		// Passed qualification at a DIFFERENT SHA -> ErrReleaseRunGateNotGreen.
		t4 := t3.Add(time.Minute)
		if _, err := g.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
			QualID: "qual-wrongsha", HubRepoID: repoID, PlanID: rcPlan, HeadSHA: rcMainSHA2, Cycle: 4,
			Status: hubstore.ReleaseQualPassed, StagingStatus: hubstore.ReleaseCheckPassed,
			StartedAt: t4, CompletedAt: new(t4), UpdatedAt: t4,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunGateNotGreen) {
			t.Fatalf("wrong sha qual: got %v, want ErrReleaseRunGateNotGreen", err)
		}

		// Passed qualification at exact SHA with staging passed -> supervisor resumes from retrying!
		t5 := t4.Add(time.Minute)
		if _, err := g.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
			QualID: "qual-ok", HubRepoID: repoID, PlanID: rcPlan, HeadSHA: rcMainSHA, Cycle: 5,
			Status: hubstore.ReleaseQualPassed, StagingStatus: hubstore.ReleaseCheckPassed,
			StartedAt: t5, CompletedAt: new(t5), UpdatedAt: t5,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); err != nil {
			t.Fatalf("supervisor resume passed qual: %v", err)
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunQualifying {
			t.Fatalf("state after qual resume = %s, want qualifying", got.State)
		}
		if st := g.steps(t, run.RunID, 1)["fix"]; st.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("fix step = %s, want succeeded", st.Status)
		}
	})

	t.Run("non-gate step before rollout refused for supervisor", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "FAILURE" })
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 40)
		// Companion PR failed checks before merging: rollout step failed with no rollout merged.
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunSupervisorDenied) || !strings.Contains(err.Error(), "failed step is rollout") {
			t.Fatalf("non-gate step resume by supervisor: got %v, want ErrReleaseRunSupervisorDenied naming failed step rollout", err)
		}
	})

	t.Run("post-rollout refused for supervisor", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.f.revertChecks = "FAILURE"
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		soakFailed(t, g, run.RunID)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
		// Rollout merged and rollback failed -> supervisor refused.
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunSupervisorDenied) || !strings.Contains(err.Error(), "rollout already merged") {
			t.Fatalf("post-rollout resume by supervisor: got %v, want ErrReleaseRunSupervisorDenied naming rollout already merged", err)
		}
	})
}

func TestReleaseControlSupervisorResumeSyncsRerunGreenQualification(t *testing.T) {
	ctx := context.Background()

	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.until(t, run.RunID, hubstore.ReleaseRunQualifying, 15)

	// Attempt 1 of rc_qualify.yml fails at rcMainSHA; controller ingests it and parks the run in retrying.
	failAt := g.clk.now().Add(time.Minute)
	g.clk.t = failAt
	g.f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
		DatabaseID: 801, HeadSHA: rcMainSHA, HeadBranch: "main", Event: "push",
		Status: "completed", Conclusion: "failure", RunAttempt: 1,
		CreatedAt: failAt, UpdatedAt: failAt,
	})
	g.f.setRunJobs(801, forge.RunJobsResult{Jobs: []forge.ActionsJob{
		{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "failure", RunMS: 5000},
	}})
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)

	// While attempt 1 is still failed, supervisor resume is refused with ErrReleaseRunGateNotGreen.
	if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunGateNotGreen) {
		t.Fatalf("failed qual resume: got %v, want ErrReleaseRunGateNotGreen", err)
	}

	// Rerun of rc_qualify.yml goes green on the forge (attempt 2), without any manual DB update or tick.
	passAt := failAt.Add(time.Minute)
	g.clk.t = passAt
	g.f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
		DatabaseID: 801, HeadSHA: rcMainSHA, HeadBranch: "main", Event: "push",
		Status: "completed", Conclusion: "success", RunAttempt: 2,
		CreatedAt: failAt, UpdatedAt: passAt,
	})
	g.f.setRunJobs(801, forge.RunJobsResult{Jobs: []forge.ActionsJob{
		{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "success", RunMS: 12000},
		{Name: "rc_attest", Status: "completed", Conclusion: "success", RunMS: 2000},
	}})
	g.f.setArtifact(repoID, 801, "rc-sandbox-report", "lotan-rc-sandbox-report.json",
		[]byte(`{"schema":"lotan.release.sandbox/v1","rc_version":"0.16.0-rc.1","head_sha":"`+rcMainSHA+`","verdict":"passed","database_rollback":"proven","elapsed_s":12,"stages":[{"name":"golden_tier_a","status":"passed","duration_ms":1000}]}`))

	// Supervisor resume must sync the rerun-green qualification before reading latestQual.
	if _, err := g.c.Resume(ctx, run.RunID, false, supActor); err != nil {
		t.Fatalf("supervisor resume after rerun-green qual: %v", err)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunQualifying {
		t.Fatalf("state after qual resume = %s, want qualifying", got.State)
	}
	if st := g.steps(t, run.RunID, 1)["fix"]; st.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("fix step = %s, want succeeded", st.Status)
	}
	q, err := g.st.LatestQualificationForSHA(ctx, repoID, rcMainSHA, "")
	if err != nil {
		t.Fatalf("LatestQualificationForSHA: %v", err)
	}
	if q.Status != hubstore.ReleaseQualPassed {
		t.Fatalf("qualification status = %s, want passed", q.Status)
	}
}

func TestReleaseControlReleaseWorkflowTransientFailureRecovery(t *testing.T) {
	ctx := context.Background()
	const relMergeSHA = "7777777777777777777777777777777777777777"
	const wfRunID int64 = 52928733335

	setupFailedRelease := func(t *testing.T, maxAttempts int) (*rcRig, hubstore.ReleaseRun) {
		t.Helper()
		g := newRCRig(t, lotanControl)
		g.pol.MaxAttempts = maxAttempts
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		merged := g.clk.now()
		if err := g.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 77, HeadRef: "release-please--branches--main", HeadSHA: rcRelSHA,
			Version: "0.16.0", State: hubstore.ReleasePRFailed, LastError: "release workflow release-please concluded failure",
			MergeSHA: relMergeSHA, MergedAt: &merged, ReleaseRunID: "52928733335",
			BumpKind: hubstore.ReleasePRBumpMinor, FirstSeenAt: merged, UpdatedAt: merged,
		}); err != nil {
			t.Fatal(err)
		}
		g.f.setRuns(relMergeSHA, github.WorkflowRun{
			DatabaseID: wfRunID, WorkflowName: "release-please", HeadSHA: relMergeSHA,
			Status: "completed", Conclusion: "failure", RunAttempt: 1,
			URL: "https://example.test/run/52928733335", CreatedAt: merged,
		})
		return g, run
	}

	t.Run("transient publish failure -> rerun -> ReleasePRReleased -> advances to rollout", func(t *testing.T) {
		g, run := setupFailedRelease(t, 3)
		// Controller reaches step 6, re-verifies workflow (still failed), and parks in retrying.
		g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 20)

		// Supervisor triggers rerun-failed-jobs for the failed release workflow run.
		if _, err := g.c.RerunFailedJobs(ctx, run.RunID, wfRunID, "HTTP 408 upload timeout", supActor); err != nil {
			t.Fatalf("RerunFailedJobs in retrying for release workflow: %v", err)
		}
		if n := g.f.count("rerun-failed-jobs " + repoID + " 52928733335"); n != 1 {
			t.Fatalf("forge RerunFailedJobs calls = %d, want 1", n)
		}

		// While the rerun is in progress, supervisor resume is refused and retrying does not advance.
		g.f.setRuns(relMergeSHA, github.WorkflowRun{
			DatabaseID: wfRunID, WorkflowName: "release-please", HeadSHA: relMergeSHA,
			Status: "in_progress", RunAttempt: 2, URL: "https://example.test/run/52928733335", CreatedAt: g.clk.now(),
		})
		if _, err := g.c.Resume(ctx, run.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunGateNotGreen) {
			t.Fatalf("supervisor resume while release workflow in_progress: got %v, want ErrReleaseRunGateNotGreen", err)
		}
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying {
			t.Fatalf("state while rerun in_progress = %s, want retrying", got.State)
		}

		// Rerun attempt 2 succeeds: release_prs transitions ReleasePRFailed -> ReleasePRReleased
		// and controller advances from retrying -> releasing -> rolling_out (and soaking).
		greenRun := github.WorkflowRun{
			DatabaseID: wfRunID, WorkflowName: "release-please", HeadSHA: relMergeSHA,
			Status: "completed", Conclusion: "success", RunAttempt: 2,
			URL: "https://example.test/run/52928733335", CreatedAt: g.clk.now(),
		}
		g.f.setRuns(relMergeSHA, greenRun)
		prMgr := &hubsupervisor.ReleasePRManager{
			Store: g.st,
			Forge: &fakeReleaseForge{runs: map[string][]github.WorkflowRun{relMergeSHA: {greenRun}}},
			Policy: func(hubstore.Repo) hubsupervisor.ReleaseRepoPolicy {
				return hubsupervisor.ReleaseRepoPolicy{Mode: hubsupervisor.ReleaseModeReleasePlease, ReleasePRMerge: hubsupervisor.ReleasePRMergeAuto}
			},
			Now: g.clk.now,
		}
		if _, err := prMgr.Tick(ctx); err != nil {
			t.Fatalf("release_prs tick: %v", err)
		}
		prRow, err := g.st.GetReleasePR(ctx, repoID, 77)
		if err != nil {
			t.Fatal(err)
		}
		if prRow.State != hubstore.ReleasePRReleased || prRow.LastError != "" {
			t.Fatalf("release PR after rerun = %+v, want released with empty last_error", prRow)
		}
		if audits, _ := g.st.ListAudit(ctx, hubstore.AuditFilter{Action: hubsupervisor.AuditActionReleasePRReleased}); len(audits) != 1 {
			t.Fatalf("release_pr.released audits = %d, want 1", len(audits))
		}

		// Next ticks auto-advance retrying -> releasing -> rolling_out -> soaking on attempt 1.
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 20)
		got := g.run(t, run.RunID)
		if got.Attempt != 1 {
			t.Fatalf("attempt after recovery = %d, want 1", got.Attempt)
		}
		steps := g.steps(t, run.RunID, 1)
		if steps["release"].Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("release step = %s, want succeeded", steps["release"].Status)
		}
		if steps["rollout"].Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("rollout step = %s, want succeeded", steps["rollout"].Status)
		}
	})

	t.Run("rerun-failed-jobs in releasing and execRelease direct re-verification", func(t *testing.T) {
		g, run := setupFailedRelease(t, 3)
		// Stop right when the run enters releasing (before execRelease fails it) by keeping the PR verifying_release first.
		merged := g.clk.now()
		if err := g.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 77, HeadRef: "release-please--branches--main", HeadSHA: rcRelSHA,
			Version: "0.16.0", State: hubstore.ReleasePRVerifyingRelease,
			MergeSHA: relMergeSHA, MergedAt: &merged, BumpKind: hubstore.ReleasePRBumpMinor, FirstSeenAt: merged, UpdatedAt: merged,
		}); err != nil {
			t.Fatal(err)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunReleasing, 20)

		// Now mark the PR failed (simulating release_prs seeing attempt 1 fail) while run is still in releasing.
		if err := g.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 77, HeadRef: "release-please--branches--main", HeadSHA: rcRelSHA,
			Version: "0.16.0", State: hubstore.ReleasePRFailed, LastError: "release workflow release-please concluded failure",
			MergeSHA: relMergeSHA, MergedAt: &merged, ReleaseRunID: "52928733335",
			BumpKind: hubstore.ReleasePRBumpMinor, FirstSeenAt: merged, UpdatedAt: merged,
		}); err != nil {
			t.Fatal(err)
		}

		// Supervisor can call RerunFailedJobs directly while run.State == releasing.
		if _, err := g.c.RerunFailedJobs(ctx, run.RunID, wfRunID, "transient 408", supActor); err != nil {
			t.Fatalf("RerunFailedJobs in releasing: %v", err)
		}

		// While rerun is in_progress, execRelease waits instead of diagnosing into retrying.
		g.f.setRuns(relMergeSHA, github.WorkflowRun{
			DatabaseID: wfRunID, WorkflowName: "release-please", HeadSHA: relMergeSHA,
			Status: "in_progress", RunAttempt: 2, CreatedAt: merged,
		})
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunReleasing {
			t.Fatalf("state while rerun in_progress in releasing = %s, want releasing", got.State)
		}

		// Once rerun succeeds, execRelease re-verifies directly even before release_prs ticks,
		// transitions hub_release_prs to released, and advances to rollout.
		g.f.setRuns(relMergeSHA, github.WorkflowRun{
			DatabaseID: wfRunID, WorkflowName: "release-please", HeadSHA: relMergeSHA,
			Status: "completed", Conclusion: "success", RunAttempt: 2,
			URL: "https://example.test/run/52928733335", CreatedAt: merged,
		})
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 20)
		prRow, err := g.st.GetReleasePR(ctx, repoID, 77)
		if err != nil {
			t.Fatal(err)
		}
		if prRow.State != hubstore.ReleasePRReleased {
			t.Fatalf("release PR state = %s, want released", prRow.State)
		}
	})

	t.Run("supervisor resume from needs_human and admin resume from retrying to releasing", func(t *testing.T) {
		// max_attempts=1 parks failed release step in needs_human.
		g1, run1 := setupFailedRelease(t, 1)
		g1.until(t, run1.RunID, hubstore.ReleaseRunNeedsHuman, 20)
		if _, err := g1.c.Resume(ctx, run1.RunID, false, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunGateNotGreen) {
			t.Fatalf("supervisor resume while release workflow failed: got %v, want ErrReleaseRunGateNotGreen", err)
		}
		g1.f.setRuns(relMergeSHA, github.WorkflowRun{
			DatabaseID: wfRunID, WorkflowName: "release-please", HeadSHA: relMergeSHA,
			Status: "completed", Conclusion: "success", RunAttempt: 2,
			URL: "https://example.test/run/52928733335", CreatedAt: g1.clk.now(),
		})
		if _, err := g1.c.Resume(ctx, run1.RunID, false, supActor); err != nil {
			t.Fatalf("supervisor resume from needs_human to releasing: %v", err)
		}
		if got := g1.run(t, run1.RunID); got.State != hubstore.ReleaseRunReleasing {
			t.Fatalf("state after supervisor resume = %s, want releasing", got.State)
		}
		g1.until(t, run1.RunID, hubstore.ReleaseRunSoaking, 20)

		// Admin resume from retrying -> releasing marks fix succeeded.
		g2, run2 := setupFailedRelease(t, 3)
		g2.until(t, run2.RunID, hubstore.ReleaseRunRetrying, 20)
		if _, err := g2.c.Resume(ctx, run2.RunID, false, adminActor); err != nil {
			t.Fatalf("admin resume from retrying to releasing: %v", err)
		}
		if got := g2.run(t, run2.RunID); got.State != hubstore.ReleaseRunReleasing || got.Attempt != 1 {
			t.Fatalf("after admin resume: state=%s attempt=%d, want releasing attempt 1", got.State, got.Attempt)
		}
		if st := g2.steps(t, run2.RunID, 1)["fix"]; st.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("fix step = %s, want succeeded", st.Status)
		}
	})
}
