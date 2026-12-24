package hubcmd

import (
	"context"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
)

// fakeSoakRegistry serves fixed clients, supervisors and board states.
type fakeSoakRegistry struct {
	clients     []*hubpb.ClientInfo
	supervisors []*hubpb.SupervisorInfo
	states      map[string]*hubpb.RepoState
}

var _ soakRegistry = (*fakeSoakRegistry)(nil)

func (f *fakeSoakRegistry) List() *hubpb.ClientList {
	return &hubpb.ClientList{Clients: f.clients}
}

func (f *fakeSoakRegistry) Supervisors() *hubpb.SupervisorList {
	return &hubpb.SupervisorList{Supervisors: f.supervisors}
}

func (f *fakeSoakRegistry) State(id string) (*hubpb.RepoState, error) {
	st, ok := f.states[id]
	if !ok {
		return nil, hubserver.ErrNoState
	}
	return st, nil
}

func liveClient(id, hubRepoID string) *hubpb.ClientInfo {
	return &hubpb.ClientInfo{ClientId: id, HubRepoId: hubRepoID, Status: hubpb.ClientStatus_CLIENT_STATUS_LIVE}
}

// fakeSoakStore serves fixed leases and defects.
type fakeSoakStore struct {
	expired []hubstore.Lease
	leases  []hubstore.Lease
	defects []hubstore.Defect
}

var _ soakStore = (*fakeSoakStore)(nil)

func (f *fakeSoakStore) ExpiredLeases(context.Context, time.Time) ([]hubstore.Lease, error) {
	return f.expired, nil
}

func (f *fakeSoakStore) ListLeases(_ context.Context, flt hubstore.LeaseFilter) ([]hubstore.Lease, error) {
	var out []hubstore.Lease
	for _, l := range f.leases {
		if l.HubRepoID == flt.HubRepoID {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeSoakStore) ListDefects(_ context.Context, flt hubstore.DefectFilter) ([]hubstore.Defect, error) {
	var out []hubstore.Defect
	for _, d := range f.defects {
		if d.HubRepoID == flt.HubRepoID {
			out = append(out, d)
		}
	}
	return out, nil
}
