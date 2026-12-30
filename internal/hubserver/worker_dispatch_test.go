package hubserver

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

// TestWatcherRunnerRunsWatchJobsAndIsNeverLeasedABead pins the watcher-runner
// mode: it registers without a hub repository (so never in hubdispatch),
// its stream reaches the watch router, and a drained bead of its repository
// is never leased to it; a watch-capable worker attaches to both.
func TestWatcherRunnerRunsWatchJobsAndIsNeverLeasedABead(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tracker := beads.NewFake()
	tracker.ReadyBeads = []beads.Record{beads.Bead("b1", "work")}
	d, err := hubdispatch.New(hubdispatch.Options{
		Store: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Repos: hubdispatch.DefaultReposConfig(), LeaseTTL: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	router := newFakeWatchRouter()
	srv, base := startServer(t, Options{AllowUnauthenticated: true, Dispatcher: d, Watch: router})
	hub := dial(t, base)

	nameless := registerRequest("nameless")
	nameless.Mode = "watcher-runner"
	if _, err := hub.Register(ctx, nameless); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("watcher runner without repo_name: %v; want InvalidArgument", err)
	}

	req := registerRequest("runner")
	req.RepoName, req.Mode = "Org/Repo", "watcher-runner"
	req.WatchCapabilities = &hubpb.WatchRunnerCapabilities{Plugins: []string{"http"}, Tags: []string{"in-cluster"}, MaxConcurrent: 2}
	w := newFakeClient(t, srv, hub, req, func(*hubpb.Request) *hubpb.Reply { return nil })
	if w.reg.GetDispatchMode() != "" || w.reg.GetHubRepoId() != "" {
		t.Fatalf("watcher runner Register = %v; want no bead dispatch mode", w.reg)
	}
	var runner WatchRunner
	waitFor(t, func() bool { var ok bool; runner, ok = router.runner(w.id()); return ok })
	if runner.Mode != "watcher-runner" || runner.RepoName != "Org/Repo" || runner.Capabilities.GetTags()[0] != "in-cluster" {
		t.Fatalf("attached runner = %+v; want the watcher runner's repo and capabilities", runner)
	}
	if err := runner.Send(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_DispatchWatchJob{DispatchWatchJob: &hubpb.WatchJob{JobId: "j1", Attempt: 1, Kind: "probe"}}}); err != nil {
		t.Fatal(err)
	}
	if job := recv(t, w.watch).GetDispatchWatchJob(); job.GetJobId() != "j1" {
		t.Fatalf("runner received %v; want watch job j1", job)
	}
	w.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_WatchJobResult{WatchJobResult: &hubpb.WatchJobResult{JobId: "j1", Attempt: 1, Status: "ok"}}})
	waitFor(t, func() bool { return router.resultCount() == 1 })

	// A watch-capable worker attaches to both dispatchers; the drained bead
	// of the shared repository goes to it, never to the watcher runner.
	worker := registerRequest("worker")
	worker.RepoName, worker.Mode = "Org/Repo", "worker"
	worker.Capabilities = &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, Os: "linux", MaxSlots: 1}
	worker.Tracker = &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "repo"}
	worker.WatchCapabilities = &hubpb.WatchRunnerCapabilities{Plugins: []string{"http"}, Tags: []string{"lan"}, MaxConcurrent: 1}
	ww := newFakeClient(t, srv, hub, worker, func(*hubpb.Request) *hubpb.Reply { return nil })
	if ww.reg.GetDispatchMode() != "hub" {
		t.Fatalf("watch-capable worker Register = %v; want bead dispatch too", ww.reg)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: "org/repo", BeadID: "b1", Kind: "bead", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*fakeClient{w, ww} {
		c.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Capacity{Capacity: &hubpb.WorkerCapacity{FreeSlots: 1}}})
	}
	var lease *hubpb.DispatchLease
	waitFor(t, func() bool {
		if err := d.Tick(ctx); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		select {
		case m := <-ww.leases:
			lease = m.GetDispatchLease()
		default:
		}
		return lease != nil
	})
	select {
	case m := <-w.leases:
		t.Fatalf("watcher runner was sent %v; want no bead lease", m)
	default:
	}
	waitFor(t, func() bool { r, ok := router.runner(ww.id()); return ok && r.Mode == "worker" })
}
