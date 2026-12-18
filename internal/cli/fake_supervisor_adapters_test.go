package cli

import (
	"context"
	"net"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/tehomio/lotan/internal/hubpb"
)

// fakePaneDigester scripts paneDigester: it answers every client with Resp or
// Err and records the clients it was asked about.
type fakePaneDigester struct {
	Resp *hubpb.PaneDigestResponse
	Err  error

	mu    sync.Mutex
	Asked []string
}

func (f *fakePaneDigester) PaneDigest(_ context.Context, clientID string) (*hubpb.PaneDigestResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Asked = append(f.Asked, clientID)
	return f.Resp, f.Err
}

// fakeHubService is a HubService whose PaneDigest is scripted; every other
// RPC is Unimplemented, like a hub that predates it.
type fakeHubService struct {
	hubpb.UnimplementedHubServiceServer
	// Digest answers PaneDigest; nil leaves it Unimplemented.
	Digest func(*hubpb.PaneDigestRequest) (*hubpb.PaneDigestResponse, error)

	mu   sync.Mutex
	Auth []string // authorization header of each PaneDigest call
}

func (f *fakeHubService) PaneDigest(ctx context.Context, req *hubpb.PaneDigestRequest) (*hubpb.PaneDigestResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.mu.Lock()
	f.Auth = append(f.Auth, md.Get("authorization")...)
	f.mu.Unlock()
	if f.Digest == nil {
		return f.UnimplementedHubServiceServer.PaneDigest(ctx, req)
	}
	return f.Digest(req)
}

// serveFakeHub serves svc on a loopback port and returns its address.
func serveFakeHub(t *testing.T, svc hubpb.HubServiceServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	hubpb.RegisterHubServiceServer(srv, svc)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}
