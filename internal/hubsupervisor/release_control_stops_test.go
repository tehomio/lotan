package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// collidingPlan stores plan-2 of the repository with an unresolved
// migration collision, in the given state.
func collidingPlan(g *rcRig, t *testing.T, state string) {
	t.Helper()
	if _, err := g.st.PutReleasePlan(context.Background(), hubstore.ReleasePlan{
		PlanID: "plan-2", HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact), TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: state, CollisionError: "migration 14 collides with plan-1",
		CreatedAt: g.clk.now(), UpdatedAt: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func stepDetail(t *testing.T, s hubstore.ReleaseStep) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal([]byte(s.DetailJSON), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A rollback never waits on a migration collision
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// A migration collision never stops the rollback: a plan with the same
// migration version created during the soak is frozen by the failed soak
// and holds nothing, and a collision found on the run's own plan does not
// keep the failed version in production either.
func TestReleaseControlRollsBackPastAMigrationCollision(t *testing.T) {
	for _, tc := range []struct {
		name    string
		collide func(g *rcRig, t *testing.T)
		frozen  bool
	}{
		{name: "plan created during the soak, frozen by it", collide: func(g *rcRig, t *testing.T) {
			collidingPlan(g, t, hubstore.ReleasePlanAwaitingPlanApproval)
		}, frozen: true},
		{name: "the run's own plan", collide: func(g *rcRig, t *testing.T) {
			g.editPlan(t, func(p *hubstore.ReleasePlan) { p.CollisionError = "migration 14 collides with main" })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRCRig(t, lotanControl)
			run := g.attach(t)
			g.qualify(t, rcRelSHA, "0.16.0")
			g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
			tc.collide(g, t)
			soakFailed(t, g, run.RunID)
			g.ticks(t, 5)

			if tc.frozen {
				if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanFrozen {
					t.Fatalf("plan-2 = %s, want frozen by the failed soak", p.State)
				}
			}
			if g.f.count("revert "+rcTevel) != 1 || g.f.count("merge "+rcTevel+"#4001") != 1 {
				t.Fatalf("calls = %v, want the revert opened and merged past the collision", g.f.calls)
			}
			if got := g.run(t, run.RunID); got.State == hubstore.ReleaseRunRollingBack {
				t.Fatalf("run = %s, want the rollback done", got.State)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A rollback never waits on a migration collision
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// Another open plan with an unresolved collision still stops every forward
// merge; a frozen one (the failed soak froze it) holds nothing.
func TestReleaseControlMergesNothingWhileAnotherOpenPlanCollides(t *testing.T) {
	for _, tc := range []struct {
		state string
		merge bool
	}{
		{hubstore.ReleasePlanAwaitingPlanApproval, false},
		{hubstore.ReleasePlanFrozen, true},
	} {
		t.Run(tc.state, func(t *testing.T) {
			g := newRCRig(t, lotanControl)
			collidingPlan(g, t, tc.state)
			g.attach(t)
			g.ticks(t, 10)
			if merged := g.f.count("merge") != 0; merged != tc.merge {
				t.Fatalf("calls = %v, merged = %t, want %t with plan-2 %s and colliding", g.f.calls, merged, tc.merge, tc.state)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run stops at once when a person cancels or resumes it
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// A person's cancel stops the pass in progress: the run merges, dispatches
// and reverts nothing more after it, and writes no wait to the cancelled
// run's steps.
func TestReleaseControlActsNoMoreInThePassAPersonCancelsIt(t *testing.T) {
	cancel := func(g *rcRig, t *testing.T, runID string) {
		t.Helper()
		if _, err := g.c.Cancel(context.Background(), runID, adminActor); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("planned merges", func(t *testing.T) {
		items := `{"pr":11,"coupling":"none"},{"pr":12,"coupling":"none"},{"pr":13,"coupling":"none"},{"pr":14,"coupling":"none"},`
		g := newRCRig(t, strings.Replace(lotanControl, `"items":[`, `"items":[`+items, 1))
		for _, n := range []int{11, 12, 13, 14} {
			g.f.addPR(repoID, supervisorforge.PRSummary{Number: n, Title: "fix(hub): widget", HeadRef: "fix/widget-" + string(rune('a'+n-11)), BaseRef: "main",
				HeadSHA: rcItemSHA, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"}, "internal/hubserver/widget.go")
		}
		var runID string
		onMerge := g.f.onMerge
		g.f.onMerge = func(repo string, n int) {
			if repo == repoID && n == 11 {
				cancel(g, t, runID)
			}
			onMerge(repo, n)
		}
		runID = g.attach(t).RunID
		g.ticks(t, 5)
		if g.f.count("merge") != 1 || g.f.count("merge r1#11") != 1 {
			t.Fatalf("calls = %v, want only #11 merged before the cancel", g.f.calls)
		}
		if w, _ := stepDetail(t, g.steps(t, runID, 1)["merge"])["waiting"].(string); w != "" {
			t.Fatalf("merge step waits on %q, want nothing written to the cancelled run", w)
		}
	})
	t.Run("operator dispatch", func(t *testing.T) {
		g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"merge"}],"databaseRollback"`, 1))
		var runID string
		onMerge := g.f.onMerge
		g.f.onMerge = func(repo string, n int) {
			if repo == repoID && n == 10 {
				cancel(g, t, runID)
			}
			onMerge(repo, n)
		}
		runID = g.attach(t).RunID
		g.ticks(t, 5)
		if g.f.count("dispatch") != 0 {
			t.Fatalf("calls = %v, want no operator dispatch after the cancel", g.f.calls)
		}
		if st := g.steps(t, runID, 1)["operator:tf/vault-prod"]; st.Status != hubstore.ReleaseStepPending {
			t.Fatalf("operator step = %s, want it left pending", st.Status)
		}
	})
	t.Run("revert merge", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		run := g.attach(t)
		g.f.onRevert = func(string, int) { cancel(g, t, run.RunID) }
		g.qualify(t, rcRelSHA, "0.16.0")
		soakFailed(t, g, run.RunID)
		g.ticks(t, 5)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunCancelled {
			t.Fatalf("run = %s, want cancelled", got.State)
		}
		if g.f.count("revert "+rcTevel) != 1 || g.f.count("merge "+rcTevel+"#4001") != 0 {
			t.Fatalf("calls = %v, want the revert opened but not merged after the cancel", g.f.calls)
		}
		if w, _ := stepDetail(t, g.steps(t, run.RunID, 1)["rollback"])["waiting"].(string); w != "" {
			t.Fatalf("rollback step waits on %q, want nothing written to the cancelled run", w)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Only a checked fix pull request passes the run's hold
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// A fix pull request whose files cannot be read is not checked, so it is
// not the run's fix: it never passes the run's hold, and the run waits.
func TestReleaseControlKeepsAnUncheckedFixPROutOfTheRunsFixes(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 12, Title: "fix(ci): widen the gate", HeadRef: "fix/gate", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, ".github/workflows/ci.yml")
	g.f.setPR(repoID, 12, func(p *fakeRCPR) { p.filesErr = errors.New("GitHub is down") })
	g.ticks(t, 3)

	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying {
		t.Fatalf("run = %s, want it still retrying", got.State)
	}
	d := stepDetail(t, g.steps(t, run.RunID, 1)["fix"])
	if prs, _ := d["fix_prs"].([]any); len(prs) != 0 {
		t.Fatalf("fix step = %v, want no unchecked fix pull request stored", d)
	}
	if w, _ := d["waiting"].(string); !strings.Contains(w, "reading the files of #12") {
		t.Fatalf("fix step = %v, want it waiting on #12's files", d)
	}
	auth, err := g.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
	if err != nil || slices.Contains(auth.FixPRs, 12) {
		t.Fatalf("authorization = %+v, %v; want the unchecked #12 kept out of the run's fixes", auth, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Only a checked fix pull request passes the run's hold
// P2-5: A fix PR checked at head A is pinned to head A; if head B touches a gated path
// and PRFiles fails transiently, CheckPlanAuthorization / hubcloseout.CheckMerge refuses head B
// through the run's hold while head A remains allowed.
func TestReleaseControlPinsCheckedFixPRHead(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)

	const headA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const headB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 12, Title: "fix(hub): safe fix", HeadRef: "fix/safe", BaseRef: "main",
		HeadSHA: headA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, "internal/hub/fix.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)

	// Head B modifies a gated path, and PRFiles transiently fails.
	g.f.setPR(repoID, 12, func(p *fakeRCPR) {
		p.pr.HeadSHA = headB
		p.files = []string{"internal/hub/fix.go", ".github/workflows/ci.yml"}
		p.filesErr = errors.New("GitHub is down")
	})
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)

	auth, err := g.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	check := func(sha string) error {
		return hubcloseout.CheckMerge(hubcloseout.MergeRequest{
			Number: 12, HeadSHA: sha, Title: "fix(hub): safe fix", HeadRef: "fix/safe",
			PRLabels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID},
			Mode:     releasetrain.ModePatchOnly, ReleaseHold: true,
			HoldRunID: run.RunID, HoldSetByHub: true,
			Plan: auth, ChecksState: "SUCCESS",
		})
	}
	if err := check(headB); err == nil {
		t.Fatalf("CheckMerge(headB) = nil, want refused (unchecked head B)")
	}
	if err := check(headA); err != nil {
		t.Fatalf("CheckMerge(headA) = %v, want allowed (checked head A)", err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Held time is not counted and a resume restarts a failed rollback
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A stopped release run always has a card
// P3-4: Staged-monorepo rollout with no instance pin PR waits ReleaseMergeWaitTimeout
// (excluding held time), then fails with stopMergeStuck, moves to needs_human, and emits WakeReleaseNeedsHuman.
func TestReleaseControlStopsWhenInstancePinPRNeverOpens(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
	g.pol.Fleet, g.pol.RolloutRepo, g.pol.RolloutFile, g.pol.RolloutMarker = false, "", "", ""
	p := g.plan(t, rcPlan)
	p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeStagedMonorepo), g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if w, _ := stepDetail(t, g.steps(t, run.RunID, 1)["rollout"])["waiting"].(string); !strings.Contains(w, "awaiting the instance pin pull request") {
		t.Fatalf("rollout step waits on %q, want instance pin PR", w)
	}

	// Held time does not count towards the timeout.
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
		t.Fatalf("run = %s before the wait ran out, want still rolling_out", got.State)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
	nh := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
	if len(nh) == 0 || !strings.Contains(nh[len(nh)-1].Summary, "no instance pin pull request of 0.16.0") {
		t.Fatalf("needs-human wakes = %+v, want one about missing instance pin PR", nh)
	}
}
