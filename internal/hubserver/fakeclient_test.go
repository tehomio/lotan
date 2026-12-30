package hubserver

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/tehomio/lotan/internal/hubpb"
)

// startServer serves a Server on a loopback port and returns it with the
// base URL; the server stops when the test ends.
func startServer(t *testing.T, opts Options) (*Server, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, l) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return srv, "http://" + l.Addr().String()
}

// dial opens a real gRPC client connection (HTTP/2 prior knowledge) to the
// server's single port.
func dial(t *testing.T, baseURL string) hubpb.HubServiceClient {
	t.Helper()
	cc, err := grpc.NewClient(baseURL[len("http://"):], grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return hubpb.NewHubServiceClient(cc)
}

func registerRequest(repo string) *hubpb.RegisterRequest {
	return &hubpb.RegisterRequest{
		MachineId: "machine-1", RepoKey: repo, RepoRoot: "/src/" + repo,
		StateDir: "/state/" + repo, Host: "host-1", ClientVersion: "dev",
	}
}

// fakeClient is a lotan loop stand-in: it registers, opens Connect, sends
// hello and answers each hub Request with handle.
type fakeClient struct {
	t        *testing.T
	reg      *hubpb.RegisterResponse
	stream   grpc.BidiStreamingClient[hubpb.ConnectRequest, hubpb.ConnectResponse]
	cancel   context.CancelFunc
	sendMu   sync.Mutex
	requests chan *hubpb.Request
	data     chan *hubpb.TerminalData
	resizes  chan *hubpb.TerminalResize
	closes   chan *hubpb.TerminalClosed
	// leases receives DispatchLease, LeaseRenewed and AbortLease messages.
	leases chan *hubpb.ConnectResponse
	// fleet receives the hub's FleetTarget messages.
	fleet chan *hubpb.FleetTarget
	// deployAuth receives the hub's DeployAuthState pushes.
	deployAuth chan *hubpb.DeployAuthState
	// watch receives DispatchWatchJob and AbortWatchJob messages.
	watch chan *hubpb.ConnectResponse
	ended chan error
}

func newFakeClient(t *testing.T, srv *Server, hub hubpb.HubServiceClient, req *hubpb.RegisterRequest, handle func(*hubpb.Request) *hubpb.Reply) *fakeClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	reg, err := hub.Register(ctx, req)
	if err != nil {
		cancel()
		t.Fatalf("Register: %v", err)
	}
	stream, err := hub.Connect(ctx)
	if err != nil {
		cancel()
		t.Fatalf("Connect: %v", err)
	}
	f := &fakeClient{
		t: t, reg: reg, stream: stream, cancel: cancel,
		requests:   make(chan *hubpb.Request, 16),
		data:       make(chan *hubpb.TerminalData, 16),
		resizes:    make(chan *hubpb.TerminalResize, 16),
		closes:     make(chan *hubpb.TerminalClosed, 16),
		leases:     make(chan *hubpb.ConnectResponse, 16),
		fleet:      make(chan *hubpb.FleetTarget, 16),
		deployAuth: make(chan *hubpb.DeployAuthState, 16),
		watch:      make(chan *hubpb.ConnectResponse, 16),
		ended:      make(chan error, 1),
	}
	t.Cleanup(f.Close)
	f.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Hello{Hello: &hubpb.Hello{ClientId: reg.GetClientId(), SessionId: reg.GetSessionId()}}})
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				f.ended <- err
				return
			}
			switch body := msg.GetBody().(type) {
			case *hubpb.ConnectResponse_Request:
				f.requests <- body.Request
				if reply := handle(body.Request); reply != nil {
					reply.RequestId = body.Request.GetRequestId()
					f.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Reply{Reply: reply}})
				}
			case *hubpb.ConnectResponse_TerminalData:
				f.data <- body.TerminalData
			case *hubpb.ConnectResponse_TerminalResize:
				f.resizes <- body.TerminalResize
			case *hubpb.ConnectResponse_TerminalClosed:
				f.closes <- body.TerminalClosed
			case *hubpb.ConnectResponse_DispatchLease, *hubpb.ConnectResponse_LeaseRenewed, *hubpb.ConnectResponse_AbortLease:
				f.leases <- msg
			case *hubpb.ConnectResponse_FleetTarget:
				f.fleet <- body.FleetTarget
			case *hubpb.ConnectResponse_DeployAuthState:
				f.deployAuth <- body.DeployAuthState
			case *hubpb.ConnectResponse_DispatchWatchJob, *hubpb.ConnectResponse_AbortWatchJob:
				f.watch <- msg
			}
		}
	}()
	// Wait until the hub has attached the stream, so relays reach it.
	waitFor(t, func() bool {
		_, err := srv.svc.live(reg.GetClientId())
		return err == nil
	})
	return f
}

func (f *fakeClient) id() string { return f.reg.GetClientId() }

func (f *fakeClient) send(m *hubpb.ConnectRequest) {
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	if err := f.stream.Send(m); err != nil {
		f.t.Logf("fake client send: %v", err)
	}
}

func (f *fakeClient) pushState(st *hubpb.RepoState) {
	f.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_State{State: st}})
}

func (f *fakeClient) terminalOutput(streamID string, p []byte) {
	f.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_TerminalData{TerminalData: &hubpb.TerminalData{StreamId: streamID, Data: p}}})
}

func (f *fakeClient) terminalExit(streamID, reason string, code int32) {
	f.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_TerminalClosed{TerminalClosed: &hubpb.TerminalClosed{StreamId: streamID, Reason: reason, ExitCode: code}}})
}

// Close drops the client's Connect stream.
func (f *fakeClient) Close() { f.cancel() }

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		var zero T
		t.Fatal("nothing received within 5s")
		return zero
	}
}
