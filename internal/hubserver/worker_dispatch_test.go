package hubserver

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

func TestWorkerModeClientIsLeasedBeadsOverConnect(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tracker := beads.NewFake()
	tracker.ReadyBeads = []beads.Record{beads.Bead("b1", "work")}
	d, err := hubdispatch.New(hubdispatch.Options{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Repos:    hubdispatch.DefaultReposConfig(),
		LeaseTTL: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, base := startServer(t, Options{AllowUnauthenticated: true, Dispatcher: d})
	hub := dial(t, base)

	standalone, err := hub.Register(ctx, registerRequest("plain"))
	if err != nil || standalone.GetDispatchMode() != "standalone" || standalone.GetHubRepoId() != "" {
		t.Fatalf("standalone Register = %v, %v; want dispatch_mode standalone", standalone, err)
	}

	req := registerRequest("tevel")
	req.RepoName, req.Mode = "Org/Repo", "worker"
	req.Capabilities = &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, Os: "linux", MaxSlots: 1}
	req.Tracker = &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "repo"}
	w := newFakeClient(t, srv, hub, req, func(*hubpb.Request) *hubpb.Reply { return nil })
	if w.reg.GetDispatchMode() != "hub" || w.reg.GetHubRepoId() != "org/repo" || w.reg.GetLeaseTtl() != "1m0s" {
		t.Fatalf("worker Register = %v; want dispatch_mode hub for org/repo with a 1m lease TTL", w.reg)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: "org/repo", BeadID: "b1", Kind: "bead", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Capacity{Capacity: &hubpb.WorkerCapacity{FreeSlots: 1}}})

	var lease *hubpb.DispatchLease
	waitFor(t, func() bool {
		if err := d.Tick(ctx); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		select {
		case m := <-w.leases:
			lease = m.GetDispatchLease()
		default:
		}
		return lease != nil
	})
	if lease.GetBeadId() != "b1" || lease.GetFencingToken() != 1 || lease.GetHubRepoId() != "org/repo" {
		t.Fatalf("DispatchLease = %v; want b1, fencing 1, org/repo", lease)
	}
	w.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseAck{LeaseAck: &hubpb.LeaseAck{
		LeaseId: lease.GetLeaseId(), FencingToken: 1, Accepted: true,
	}}})
	waitFor(t, func() bool {
		l, err := st.GetLease(ctx, lease.GetLeaseId())
		return err == nil && l.State == hubstore.LeaseActive
	})
	for _, c := range srv.Registry().List().GetClients() {
		if c.GetClientId() == w.id() && (c.GetMode() != "worker" || c.GetHubRepoId() != "org/repo" || c.GetCapabilities().GetOs() != "linux") {
			t.Fatalf("client info = %v; want the worker's mode, hub repo and capabilities", c)
		}
	}
}
