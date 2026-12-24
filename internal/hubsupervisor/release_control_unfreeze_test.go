package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
)

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A person's hold, freeze or ownership stops every release action
// A supervisor freezes the run's own plan during its soak, and the soak
// fails: the rollback waits on the freeze, which only an admin's unfreeze
// lifts; the plan then needs a person and the rollback runs.
func TestReleaseControlAdminUnfreezeLetsTheRollbackOfAFrozenOwnPlanRun(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
	g.editPlan(t, func(p *hubstore.ReleasePlan) {
		p.State, p.FreezeReason = hubstore.ReleasePlanFrozen, "supervisor: error budget burning"
	})
	if _, err := g.c.FailSoak(ctx, run.RunID, "error budget burning", supActor); err != nil {
		t.Fatal(err)
	}
	g.ticks(t, 5)
	if g.f.count("revert") != 0 {
		t.Fatalf("calls = %v, want no revert while the run's plan is frozen", g.f.calls)
	}
	var d map[string]any
	_ = json.Unmarshal([]byte(g.steps(t, run.RunID, 1)["rollback"].DetailJSON), &d)
	if w, _ := d["waiting"].(string); !strings.Contains(w, "frozen") {
		t.Fatalf("rollback detail = %v, want it waiting on the frozen plan", d)
	}

	if _, err := g.c.UnfreezePlan(ctx, repoID, rcPlan, supActor); err == nil {
		t.Fatal("a supervisor unfroze the plan, want refused")
	}
	to, err := g.c.UnfreezePlan(ctx, repoID, rcPlan, adminActor)
	if err != nil || to != hubstore.ReleasePlanNeedsHuman {
		t.Fatalf("admin unfreeze = %q, %v; want needs_human", to, err)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanNeedsHuman || p.FreezeReason != "" {
		t.Fatalf("plan = %s (%q), want needs_human with its freeze reason cleared", p.State, p.FreezeReason)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if g.f.count("revert "+rcTevel) != 1 {
		t.Fatalf("calls = %v, want the revert opened once the plan was unfrozen", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A release run never takes over a person's hold or leaves a freeze behind
// A plan a live run's failed soak froze goes back to the state the run
// recorded for it, whichever admin acts.
func TestReleaseControlAdminUnfreezeReturnsAPlanARunFrozeToItsRecordedState(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	queueOtherPlan(t, g)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("other plan = %s, want frozen behind the failed run", p.State)
	}
	g.adminTakes(t)
	to, err := g.c.UnfreezePlan(ctx, repoID, "plan-2", hubsupervisor.ReleaseActor{Role: releaseplan.ActorAdmin, Name: "bob"})
	if err != nil || to != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("other admin unfreeze = %q, %v; want awaiting_plan_approval", to, err)
	}
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanAwaitingPlanApproval || p.FreezeReason != "" {
		t.Fatalf("other plan = %s (%q), want its recorded state back", p.State, p.FreezeReason)
	}
	// A plan that is not frozen has nothing to undo.
	if _, err := g.c.UnfreezePlan(ctx, repoID, "plan-2", adminActor); err == nil {
		t.Fatal("unfreeze of a plan that is not frozen succeeded, want refused")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#An admin unfreezes any frozen release plan
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A person's hold, freeze or ownership stops every release action
// A frozen plan with a migration collision goes back to plan approval,
// where a person can reject it; without release control, or through
// another release-controlled repository, nothing moves.
func TestReleaseControlAdminUnfreezeSendsACollidingPlanBackToPlanApproval(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	if _, err := g.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-3", HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact), TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanFrozen, FreezeReason: "release run rr-x failed after its rollout: soak failed",
		CollisionError: "migration version 0042 is also in plan-1", CreatedAt: rpStart, UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	g.pol.Enabled = false
	if _, err := g.c.UnfreezePlan(ctx, repoID, "plan-3", adminActor); !errors.Is(err, hubsupervisor.ErrReleaseControlOff) {
		t.Fatalf("unfreeze without release control = %v, want ErrReleaseControlOff", err)
	}
	if p := g.plan(t, "plan-3"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan without release control = %s, want still frozen", p.State)
	}
	g.pol.Enabled = true
	if err := g.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "r2", RepoName: "r2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.c.UnfreezePlan(ctx, "r2", "plan-3", adminActor); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("unfreeze through another repository = %v, want ErrNotFound", err)
	}
	if p := g.plan(t, "plan-3"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("plan unfrozen through another repository = %s, want still frozen", p.State)
	}
	to, err := g.c.UnfreezePlan(ctx, repoID, "plan-3", adminActor)
	if err != nil || to != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("unfreeze of a colliding plan = %q, %v; want awaiting_plan_approval", to, err)
	}
}
