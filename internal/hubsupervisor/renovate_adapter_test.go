package hubsupervisor_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

type renovateRepoList []hubstore.Repo

func (l renovateRepoList) GetRepo(_ context.Context, id string) (hubstore.Repo, error) {
	for _, r := range l {
		if r.HubRepoID == id {
			return r, nil
		}
	}
	return hubstore.Repo{}, hubstore.ErrNotFound
}

func (l renovateRepoList) ListRepos(context.Context) ([]hubstore.Repo, error) { return l, nil }

type renovateOwnerRecord struct {
	owner hubstore.ReleaseOwner
	err   error
}

func (r renovateOwnerRecord) GetReleaseOwner(context.Context, string) (hubstore.ReleaseOwner, error) {
	return r.owner, r.err
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Release-actions-respect-the-recorded-owner
func TestServerRenovateTargetsReleaseOwnerState(t *testing.T) {
	cases := []struct {
		name    string
		owners  hubsupervisor.ReleaseOwnerReader
		held    bool
		prs     []int
		holdAll bool
	}{
		{name: "admin owner holds its PRs", owners: renovateOwnerRecord{owner: hubstore.ReleaseOwner{OwnerRole: hubserver.RoleAdmin, PRs: []int{7, 9}}}, held: true, prs: []int{7, 9}},
		{name: "no record is not held", owners: renovateOwnerRecord{err: hubstore.ErrNotFound}},
		{name: "non-admin owner is not held", owners: renovateOwnerRecord{owner: hubstore.ReleaseOwner{OwnerRole: hubserver.RoleSupervisor, PRs: []int{7}}}},
		{name: "read error holds every merge", owners: renovateOwnerRecord{err: errors.New("store down")}, holdAll: true},
		{name: "nil reader is not held"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			targets := &hubsupervisor.ServerRenovateTargets{
				Repos:  renovateRepoList{{HubRepoID: "repo-1"}},
				Forge:  supervisorforge.NewFakeClient(),
				Config: config.DefaultSupervisor().Renovate,
				Owners: tc.owners,
			}
			list, err := targets.Targets(context.Background())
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
