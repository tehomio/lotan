package hubclient

import (
	"context"
	"maps"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/worker"
)

// fakeDispatchHub is an in-process HubService that records what a worker
// sends, and pushes lease traffic to it.
type fakeDispatchHub struct {
	hubpb.UnimplementedHubServiceServer
	resp *hubpb.RegisterResponse

	mu           sync.Mutex
	received     []*hubpb.ConnectRequest
	out          chan *hubpb.ConnectResponse
	drop         chan struct{}
	onVaultProbe func(*hubpb.VaultProbeRequest) *hubpb.VaultProbeResponse
}

func newFakeDispatchHub(resp *hubpb.RegisterResponse) *fakeDispatchHub {
	return &fakeDispatchHub{
		resp: resp,
		out:  make(chan *hubpb.ConnectResponse, 16),
		drop: make(chan struct{}, 1),
	}
}

func (h *fakeDispatchHub) Register(context.Context, *hubpb.RegisterRequest) (*hubpb.RegisterResponse, error) {
	return h.resp, nil
}

func (h *fakeDispatchHub) Connect(stream grpc.BidiStreamingServer[hubpb.ConnectRequest, hubpb.ConnectResponse]) error {
	errc := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				errc <- err
				return
			}
			h.mu.Lock()
			h.received = append(h.received, msg)
			cb := h.onVaultProbe
			h.mu.Unlock()
			if vp := msg.GetVaultProbe(); vp != nil && cb != nil {
				if resp := cb(vp); resp != nil {
					h.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_VaultProbeResult{VaultProbeResult: resp}}
				}
			}
		}
	}()
	for {
		select {
		case m := <-h.out:
			if err := stream.Send(m); err != nil {
				return err
			}
		case <-h.drop:
			return nil
		case err := <-errc:
			return err
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

// messages is everything the worker sent, in order.
func (h *fakeDispatchHub) messages() []*hubpb.ConnectRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.received)
}

// serveFakeHub serves hub on address ("" picks a loopback port) until the
// test ends, returning the address.
func serveFakeHub(t *testing.T, hub *fakeDispatchHub, address string) string {
	t.Helper()
	if address == "" {
		address = "127.0.0.1:0"
	}
	l, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	hubpb.RegisterHubServiceServer(srv, hub)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	return l.Addr().String()
}

// fakeWorker is a Worker recording what the client hands it.
type fakeWorker struct {
	mu            sync.Mutex
	leases        []*hubpb.DispatchLease
	aborts        []*hubpb.AbortLease
	renewed       []*hubpb.LeaseRenewed
	capacity      *hubpb.WorkerCapacity
	renew         []string
	vaultExpiries map[string]string
	heldDirs      []worker.HeldLeaseDir
	outbox        []*hubpb.ConnectRequest
	changed       chan struct{}
}

func newFakeWorker() *fakeWorker {
	return &fakeWorker{capacity: &hubpb.WorkerCapacity{FreeSlots: 2}, changed: make(chan struct{}, 1)}
}

func (w *fakeWorker) Lease(l *hubpb.DispatchLease) {
	w.mu.Lock()
	w.leases = append(w.leases, l)
	w.mu.Unlock()
}
func (w *fakeWorker) Abort(a *hubpb.AbortLease) {
	w.mu.Lock()
	w.aborts = append(w.aborts, a)
	w.mu.Unlock()
}
func (w *fakeWorker) Renewed(r *hubpb.LeaseRenewed) {
	w.mu.Lock()
	w.renewed = append(w.renewed, r)
	w.mu.Unlock()
}

func (w *fakeWorker) Capacity() *hubpb.WorkerCapacity {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.capacity
}

func (w *fakeWorker) RenewIDs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.renew)
}

func (w *fakeWorker) VaultTokenExpiries() map[string]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.vaultExpiries) == 0 {
		return nil
	}
	return maps.Clone(w.vaultExpiries)
}

func (w *fakeWorker) HeldLeaseDirs() []worker.HeldLeaseDir {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.heldDirs)
}

func (w *fakeWorker) TakeOutbox() []*hubpb.ConnectRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.outbox
	w.outbox = nil
	return out
}

func (w *fakeWorker) Requeue(msgs []*hubpb.ConnectRequest) {
	w.mu.Lock()
	w.outbox = append(slices.Clone(msgs), w.outbox...)
	w.mu.Unlock()
}

func (*fakeWorker) Sent(*hubpb.ConnectRequest) {}

func (w *fakeWorker) Changed() <-chan struct{} { return w.changed }

// queue adds a message to the outbox and signals the change.
func (w *fakeWorker) queue(m *hubpb.ConnectRequest) {
	w.mu.Lock()
	w.outbox = append(w.outbox, m)
	w.mu.Unlock()
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

// runWorkerClient runs a worker-mode client against address until the test
// ends.
func runWorkerClient(t *testing.T, address string, w Worker, stateDir string, warns *lines, opts ...func(*Options)) {
	t.Helper()
	o := Options{
		Address: address,
		Identity: &hubpb.RegisterRequest{
			MachineId: "m1", RepoKey: "repo-key", Host: "box", ClientVersion: "dev", RepoName: "org/app",
			StateDir: stateDir, Mode: ModeWorker,
			Capabilities: &hubpb.WorkerCapabilities{Os: "linux", Arch: "amd64", Tags: []string{"gpu"}, MaxSlots: 2},
			Tracker:      &hubpb.RepoTrackerInfo{DoltHost: "dolt.lan", DoltPort: 3306, DoltDatabase: "app"},
		},
		Worker:     w,
		Warn:       warns.add,
		backoffMin: 20 * time.Millisecond,
		backoffMax: 50 * time.Millisecond,
	}
	for _, fn := range opts {
		fn(&o)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Run(ctx, o); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
}
