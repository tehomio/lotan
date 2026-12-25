package hubsupervisor_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// @spec-drift-reviewed: lotan-cxpa7.20
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Release actions respect the recorded owner
func TestServerRenovateTargetsReleaseOwnerState(t *testing.T) {
	ctx := context.Background()
	setOwner := func(t *testing.T, st hubstore.Store, role string) {
		t.Helper()
		if _, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
			HubRepoID: repoID, OwnerRole: role, OwnerName: "aaron", PRs: []int{7, 9},
		}); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name    string
		prepare func(t *testing.T, st hubstore.Store)
		noRead  bool
		held    bool
		prs     []int
		holdAll bool
	}{
		{name: "admin owner holds its PRs", prepare: func(t *testing.T, st hubstore.Store) { setOwner(t, st, hubserver.RoleAdmin) }, held: true, prs: []int{7, 9}},
		{name: "non-admin owner is not held", prepare: func(t *testing.T, st hubstore.Store) { setOwner(t, st, hubserver.RoleSupervisor) }},
		{name: "no record is not held", prepare: func(*testing.T, hubstore.Store) {}},
		{name: "unreadable record holds every merge", prepare: func(t *testing.T, st hubstore.Store) {
			if err := st.PutFlowState(ctx, hubstore.FlowState{
				FlowName: hubstore.ReleaseOwnerFlowName, StateKey: repoID, SchemaVersion: 1, StateJSON: "{corrupt",
			}); err != nil {
				t.Fatal(err)
			}
		}, holdAll: true},
		{name: "nil reader is not held", prepare: func(t *testing.T, st hubstore.Store) { setOwner(t, st, hubserver.RoleAdmin) }, noRead: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t)
			tc.prepare(t, st)
			targets := &hubsupervisor.ServerRenovateTargets{
				Repos:  st,
				Forge:  supervisorforge.NewFakeClient(),
				Config: config.DefaultSupervisor().Renovate,
			}
			if !tc.noRead {
				targets.Owners = st
			}
			list, err := targets.Targets(ctx)
			if err != nil || len(list) != 1 {
				t.Fatalf("Targets = %+v, %v", list, err)
			}
			got := list[0]
			if got.ReleaseOwnerHeld != tc.held || got.ReleaseOwnerHoldAll != tc.holdAll || !slices.Equal(got.ReleaseOwnerPRs, tc.prs) {
				t.Fatalf("owner state = held %v prs %v holdAll %v, want held %v prs %v holdAll %v",
					got.ReleaseOwnerHeld, got.ReleaseOwnerPRs, got.ReleaseOwnerHoldAll, tc.held, tc.prs, tc.holdAll)
			}
		})
	}
}

type failingRolloutReader struct {
	hubstore.Store
	trainErr error
	soakErr  error
	runsErr  error
}

func (f failingRolloutReader) GetReleaseTrain(ctx context.Context, hubRepoID string) (hubstore.ReleaseTrain, error) {
	if f.trainErr != nil {
		return hubstore.ReleaseTrain{}, f.trainErr
	}
	return f.Store.GetReleaseTrain(ctx, hubRepoID)
}

func (f failingRolloutReader) ActiveDeploySoak(ctx context.Context, hubRepoID string) (hubstore.DeploySoak, bool, error) {
	if f.soakErr != nil {
		return hubstore.DeploySoak{}, false, f.soakErr
	}
	return f.Store.ActiveDeploySoak(ctx, hubRepoID)
}

func (f failingRolloutReader) ListReleaseRuns(ctx context.Context, filter hubstore.ReleaseRunFilter) ([]hubstore.ReleaseRun, error) {
	if f.runsErr != nil {
		return nil, f.runsErr
	}
	return f.Store.ListReleaseRuns(ctx, filter)
}

func TestServerRenovateTargetsRolloutHoldAndDeploysOnMerge(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	const otherRepo = "tehomio/lotan"

	seedOther := func(t *testing.T, st hubstore.Store) {
		t.Helper()
		if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: otherRepo, RepoName: otherRepo}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: "plan-1", HubRepoID: otherRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanActive, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name           string
		prepare        func(t *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader
		rolloutRepoFor func(string) string
		wantHold       bool
	}{
		{
			name:     "clean state does not hold",
			prepare:  func(_ *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader { return st },
			wantHold: false,
		},
		{
			name: "deploy_hold holds renovate merges",
			prepare: func(t *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader {
				if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
					HubRepoID: repoID, Mode: hubstore.ModePatchOnly, DeployHold: true, HoldReason: "freeze", UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				return st
			},
			wantHold: true,
		},
		{
			name: "active deploy soak holds renovate merges",
			prepare: func(t *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader {
				if err := st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
					SoakID: "soak-1", HubRepoID: repoID, Adapter: "k8s", Status: "soaking",
					StartedAt: now, SoakEndsAt: now.Add(15 * time.Minute),
				}); err != nil {
					t.Fatal(err)
				}
				return st
			},
			wantHold: true,
		},
		{
			name: "another repo rolling out into this rollout_repo holds renovate merges",
			prepare: func(t *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader {
				seedOther(t, st)
				if _, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
					RunID: "run-1", PlanID: "plan-1", HubRepoID: otherRepo, State: hubstore.ReleaseRunRollingOut,
					CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				return st
			},
			rolloutRepoFor: func(id string) string {
				if id == otherRepo {
					return repoID
				}
				return ""
			},
			wantHold: true,
		},
		{
			name: "another repo soaking with step targeting this repo holds renovate merges",
			prepare: func(t *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader {
				seedOther(t, st)
				if _, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
					RunID: "run-2", PlanID: "plan-1", HubRepoID: otherRepo, State: hubstore.ReleaseRunSoaking,
					CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := st.CreateReleaseStep(ctx, hubstore.ReleaseStep{
					StepID: "step-1", RunID: "run-2", Attempt: 1, Seq: 1, Kind: "rollout",
					TargetRepo: repoID, Status: hubstore.ReleaseStepSucceeded, CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				return st
			},
			wantHold: true,
		},
		{
			name: "post-merge release run states (updating_fleet, rolling_back, needs_human) hold renovate merges",
			prepare: func(t *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader {
				seedOther(t, st)
				if _, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
					RunID: "run-3", PlanID: "plan-1", HubRepoID: otherRepo, State: hubstore.ReleaseRunUpdatingFleet,
					CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				return st
			},
			rolloutRepoFor: func(id string) string {
				if id == otherRepo {
					return repoID
				}
				return ""
			},
			wantHold: true,
		},
		{
			name: "unreadable release runs fail closed",
			prepare: func(_ *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader {
				return failingRolloutReader{Store: st, runsErr: errors.New("db offline")}
			},
			wantHold: true,
		},
		{
			name: "unreadable deploy soak fails closed",
			prepare: func(_ *testing.T, st hubstore.Store) hubsupervisor.RenovateRolloutReader {
				return failingRolloutReader{Store: st, soakErr: errors.New("db offline")}
			},
			wantHold: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t)
			reader := tc.prepare(t, st)
			targets := &hubsupervisor.ServerRenovateTargets{
				Repos:          st,
				Forge:          supervisorforge.NewFakeClient(),
				Config:         config.DefaultSupervisor().Renovate,
				DeploysOnMerge: func(r hubstore.Repo) bool { return r.HubRepoID == repoID },
				RolloutRepoFor: tc.rolloutRepoFor,
				Rollout:        reader,
			}
			list, err := targets.Targets(ctx)
			if err != nil {
				t.Fatalf("Targets() = %v", err)
			}
			idx := slices.IndexFunc(list, func(tgt supervisorflows.RenovateTarget) bool { return tgt.RepoRoot == repoID })
			if idx < 0 {
				t.Fatalf("target %s not found in %+v", repoID, list)
			}
			if !list[idx].DeploysOnMerge {
				t.Fatalf("DeploysOnMerge = false, want true")
			}
			if list[idx].RolloutHold != tc.wantHold {
				t.Fatalf("RolloutHold = %v (reason %q), want %v", list[idx].RolloutHold, list[idx].RolloutHoldReason, tc.wantHold)
			}
		})
	}
}
