package hubsupervisor_test

import (
	"context"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// @spec-drift-reviewed: lotan-cxpa7.20
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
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
