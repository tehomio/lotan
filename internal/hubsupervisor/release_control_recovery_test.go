package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Rollout and rollback move a version and its settings together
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A failed release retries at most twice before a human decides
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A stopped release run always has a card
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
			g.wakes = nil
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if got := escalations(g, hubsupervisor.WakeReleaseNeedsHuman); len(got) != 0 {
				t.Fatalf("wakes on the next pass = %+v, want no duplicate", got)
			}
		})
	}
}

// fluxControl rolls out through Flux's tag-only pull request, with no
// rollout companion.
const fluxControl = `{"items":[{"pr":10,"epic":"lotan-x1","coupling":"none"}],"databaseRollback":"proven"}`

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A stopped release run always has a card
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Rollout and rollback move a version and its settings together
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
