package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

const testWorkflowRepo = "org/infra"

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator claims and release pull request merges read the holds at that moment
// TestOperatorStepClaimHonoursHoldsFreezesAndCollisions: a person's no that
// arrives between the dispatch and the job's claim stops the job from
// applying anything. Each refusal is audited and leaves the step dispatched;
// the run's own hub-set hold and a frozen colliding plan do not stop it.
func TestOperatorStepClaimHonoursHoldsFreezesAndCollisions(t *testing.T) {
	putTrain := func(f *oidcFixture, rt hubstore.ReleaseTrain) {
		f.t.Helper()
		if rt.UpdatedAt.IsZero() {
			rt.UpdatedAt = f.now
		}
		if err := f.st.UpsertReleaseTrain(context.Background(), rt); err != nil {
			f.t.Fatal(err)
		}
	}
	setPlan := func(f *oidcFixture, edit func(*hubstore.ReleasePlan)) {
		f.t.Helper()
		ctx := context.Background()
		p, err := f.st.GetReleasePlan(ctx, f.run.PlanID)
		if err != nil {
			f.t.Fatal(err)
		}
		from := p.State
		edit(&p)
		if err := f.st.UpdateReleasePlanIfState(ctx, p, from); err != nil {
			f.t.Fatal(err)
		}
	}
	putPlan := func(f *oidcFixture, p hubstore.ReleasePlan) {
		f.t.Helper()
		p.HubRepoID, p.Archetype, p.TrainKind = actionRepo, hubstore.ReleaseArchetypeContinuousGitOps, hubstore.ReleaseTrainKindPatch
		if _, err := f.st.PutReleasePlan(context.Background(), p); err != nil {
			f.t.Fatal(err)
		}
	}
	// onWorkflowRepo re-saves the dispatched step as the controller does when
	// the target's workflow lives in another hub repository.
	onWorkflowRepo := func(f *oidcFixture) {
		f.t.Helper()
		ctx := context.Background()
		if err := f.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: testWorkflowRepo, RepoName: testWorkflowRepo}); err != nil {
			f.t.Fatal(err)
		}
		var d map[string]any
		if err := json.Unmarshal([]byte(f.step.DetailJSON), &d); err != nil {
			f.t.Fatal(err)
		}
		d["workflow_repo"] = testWorkflowRepo
		raw, _ := json.Marshal(d)
		if err := f.st.TransitionReleaseStepStatus(ctx, f.step.StepID, hubstore.ReleaseStepDispatched,
			hubstore.ReleaseStepDispatched, "", string(raw), f.now); err != nil {
			f.t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name     string
		setup    func(f *oidcFixture)
		code     int
		errCode  string
		released bool
	}{
		{
			name: "a person's release_hold",
			setup: func(f *oidcFixture) {
				putTrain(f, hubstore.ReleaseTrain{HubRepoID: actionRepo, ReleaseHold: true, HoldReason: "soak looks wrong", UpdatedBy: "aaron"})
			},
			code: http.StatusConflict, errCode: "release-train-blocked",
		},
		{
			name: "a deploy_hold",
			setup: func(f *oidcFixture) {
				putTrain(f, hubstore.ReleaseTrain{HubRepoID: actionRepo, DeployHold: true, UpdatedBy: "aaron"})
			},
			code: http.StatusConflict, errCode: "release-train-blocked",
		},
		{
			name: "a person's release_hold on the workflow's repository",
			setup: func(f *oidcFixture) {
				onWorkflowRepo(f)
				putTrain(f, hubstore.ReleaseTrain{HubRepoID: testWorkflowRepo, ReleaseHold: true, UpdatedBy: "aaron"})
			},
			code: http.StatusConflict, errCode: "release-train-blocked",
		},
		{
			name: "a deploy_hold on the workflow's repository",
			setup: func(f *oidcFixture) {
				onWorkflowRepo(f)
				putTrain(f, hubstore.ReleaseTrain{HubRepoID: testWorkflowRepo, DeployHold: true, UpdatedBy: "aaron"})
			},
			code: http.StatusConflict, errCode: "release-train-blocked",
		},
		{
			name: "another run's hub-set hold",
			setup: func(f *oidcFixture) {
				putTrain(f, hubstore.ReleaseTrain{HubRepoID: actionRepo, ReleaseHold: true, UpdatedBy: ActorHubSupervisor})
				if err := f.st.SetReleaseTrainHoldRunID(context.Background(), actionRepo, "run-other"); err != nil {
					f.t.Fatal(err)
				}
			},
			code: http.StatusConflict, errCode: "release-train-blocked",
		},
		{
			name: "its own plan frozen",
			setup: func(f *oidcFixture) {
				setPlan(f, func(p *hubstore.ReleasePlan) { p.State, p.FreezeReason = hubstore.ReleasePlanFrozen, "aaron froze it" })
			},
			code: http.StatusConflict, errCode: "release-plan-held",
		},
		{
			name: "its own plan cancelled",
			setup: func(f *oidcFixture) {
				setPlan(f, func(p *hubstore.ReleasePlan) { p.State = hubstore.ReleasePlanCancelled })
			},
			code: http.StatusConflict, errCode: "release-plan-held",
		},
		{
			name: "another open plan with a migration collision",
			setup: func(f *oidcFixture) {
				putPlan(f, hubstore.ReleasePlan{PlanID: "plan-2", State: hubstore.ReleasePlanAwaitingPlanApproval, CollisionError: "migration 42 is in plan-1"})
			},
			code: http.StatusConflict, errCode: "release-plan-held",
		},
		{
			name:  "a release train unreadable",
			setup: func(f *oidcFixture) { f.served.trains.Store(true) },
			code:  http.StatusServiceUnavailable, errCode: "unavailable",
		},
		{
			name:  "the release plans unreadable",
			setup: func(f *oidcFixture) { f.served.plans.Store(true) },
			code:  http.StatusServiceUnavailable, errCode: "unavailable",
		},
		{
			name: "the run's own hub-set hold during a retry",
			setup: func(f *oidcFixture) {
				putTrain(f, hubstore.ReleaseTrain{HubRepoID: actionRepo, ReleaseHold: true, HoldReason: "release run retrying", UpdatedBy: ActorHubSupervisor})
				if err := f.st.SetReleaseTrainHoldRunID(context.Background(), actionRepo, f.run.RunID); err != nil {
					f.t.Fatal(err)
				}
			},
			code: http.StatusOK, released: true,
		},
		{
			name: "a frozen colliding plan and released or cancelled ones",
			setup: func(f *oidcFixture) {
				putPlan(f, hubstore.ReleasePlan{PlanID: "plan-2", State: hubstore.ReleasePlanFrozen, CollisionError: "migration 42 is in plan-1"})
				putPlan(f, hubstore.ReleasePlan{PlanID: "plan-3", State: hubstore.ReleasePlanReleased, CollisionError: "old"})
				putPlan(f, hubstore.ReleasePlan{PlanID: "plan-4", State: hubstore.ReleasePlanCancelled, CollisionError: "old"})
			},
			code: http.StatusOK, released: true,
		},
		{
			name: "a hold lifted and a hold on an unrelated repository",
			setup: func(f *oidcFixture) {
				putTrain(f, hubstore.ReleaseTrain{HubRepoID: actionRepo, UpdatedBy: "aaron", UpdatedAt: f.now.Add(time.Minute)})
				if err := f.st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: testWorkflowRepo, RepoName: testWorkflowRepo}); err != nil {
					f.t.Fatal(err)
				}
				putTrain(f, hubstore.ReleaseTrain{HubRepoID: testWorkflowRepo, ReleaseHold: true, DeployHold: true, UpdatedBy: "aaron"})
			},
			code: http.StatusOK, released: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOIDCFixture(t, testPlannedControl)
			tc.setup(f)
			code, resp := f.post(f.step.StepID, "claim", f.token(f.key, nil), `{"nonce":"`+f.nonce+`"}`)
			if code != tc.code || (tc.errCode != "" && resp["error"] != tc.errCode) {
				t.Fatalf("claim = %d %v, want %d %s", code, resp, tc.code, tc.errCode)
			}
			got := f.stepNow(f.step.StepID)
			if tc.released {
				if got.Status != hubstore.ReleaseStepRunning {
					t.Fatalf("step after the claim = %+v, want running", got)
				}
				return
			}
			if got.Status != hubstore.ReleaseStepDispatched || got.ExternalRef != "" {
				t.Fatalf("step after a refused claim = %+v, want still dispatched", got)
			}
			var detail map[string]any
			if err := json.Unmarshal([]byte(got.DetailJSON), &detail); err != nil {
				t.Fatalf("unmarshal step detail: %v", err)
			}
			claimHeld, _ := detail[ReleaseStepClaimHeldKey].(string)
			if tc.code == http.StatusConflict && claimHeld == "" {
				t.Fatalf("step detail = %v, want %q recorded on 409 hold refusal", detail, ReleaseStepClaimHeldKey)
			}
			if tc.code == http.StatusServiceUnavailable && claimHeld != "" {
				t.Fatalf("step detail = %v, want %q absent on 503 store error", detail, ReleaseStepClaimHeldKey)
			}
			if r := f.runs.reported(); len(r) != 0 {
				t.Fatalf("controller told of %v, want no claimed step", r)
			}
			outcome := AuditDenied
			if tc.code == http.StatusServiceUnavailable {
				outcome = AuditFailed
			}
			if rows := auditRows(t, f.base, testToken, "action=release_step.claim"); !hasAudit(rows, actionReleaseStepClaim, outcome, RoleOIDC, f.step.StepID) {
				t.Fatalf("claim audit = %v, want the refusal recorded as %s", rows, outcome)
			}
		})
	}
}
