package supervisorrun

import (
	"context"
	"net"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/hubpb"
)

// fakeSink records the Inputs a Dispatcher delivers.
type fakeSink struct{ got chan Input }

func newFakeSink() *fakeSink { return &fakeSink{got: make(chan Input, 16)} }

func (s *fakeSink) Send(_ context.Context, in Input) error {
	s.got <- in
	return nil
}

// fakeHub is a Hub stand-in serving only SupervisorConnect. With wantToken
// set it refuses a stream whose bearer metadata differs; with unsupported set
// it behaves like a Hub that predates the RPC; with down set it refuses new
// streams with codes.Unavailable and drops any open stream.
type fakeHub struct {
	hubpb.UnimplementedHubServiceServer
	wantToken   string
	unsupported bool

	addr     string
	srv      *grpc.Server
	ln       net.Listener
	stopOnce sync.Once
	// in receives every message the runtime sends; out sends commands to it.
	in  chan *hubpb.SupervisorConnectRequest
	out chan *hubpb.SupervisorConnectResponse

	mu       sync.Mutex
	attempts int
	down     bool
	silent   bool
	drop     chan struct{}
}

func startFakeHub(t *testing.T, wantToken string, unsupported bool) *fakeHub {
	t.Helper()
	h := &fakeHub{
		wantToken: wantToken, unsupported: unsupported,
		in:   make(chan *hubpb.SupervisorConnectRequest, 64),
		out:  make(chan *hubpb.SupervisorConnectResponse, 16),
		drop: make(chan struct{}),
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = l.Addr().String()
	h.ln = l
	srv := grpc.NewServer()
	h.srv = srv
	hubpb.RegisterHubServiceServer(srv, h)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(h.Stop)
	return h
}

func (h *fakeHub) Stop() {
	h.stopOnce.Do(func() {
		if h.srv != nil {
			h.srv.Stop()
		}
		if h.ln != nil {
			_ = h.ln.Close()
		}
	})
}

func (h *fakeHub) setDown(down bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.down == down {
		return
	}
	h.down = down
	if down {
		if h.drop != nil {
			close(h.drop)
			h.drop = nil
		}
	} else {
		h.drop = make(chan struct{})
	}
}

func (h *fakeHub) setSilent(silent bool) {
	h.mu.Lock()
	h.silent = silent
	h.mu.Unlock()
}

func (h *fakeHub) attemptCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.attempts
}

func (h *fakeHub) SupervisorConnect(stream grpc.BidiStreamingServer[hubpb.SupervisorConnectRequest, hubpb.SupervisorConnectResponse]) error {
	h.mu.Lock()
	h.attempts++
	down := h.down
	silent := h.silent
	drop := h.drop
	h.mu.Unlock()
	if down {
		return status.Error(codes.Unavailable, "hub down")
	}
	if h.unsupported {
		return status.Error(codes.Unimplemented, "unknown method SupervisorConnect")
	}
	md, _ := metadata.FromIncomingContext(stream.Context())
	if got := md.Get("authorization"); h.wantToken != "" && (len(got) != 1 || got[0] != "Bearer "+h.wantToken) {
		return status.Error(codes.Unauthenticated, "bad token")
	}
	if !silent {
		if err := stream.SendHeader(metadata.MD{}); err != nil {
			return err
		}
	}
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			h.in <- m
		}
	}()
	for {
		select {
		case m := <-h.out:
			if err := stream.Send(m); err != nil {
				return err
			}
		case <-drop:
			return status.Error(codes.Unavailable, "hub down")
		case <-stream.Context().Done():
			return nil
		}
	}
}
