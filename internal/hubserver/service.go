package hubserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubversion"
)

// sendBuffer is the per-connection buffer of hub-to-client messages.
const sendBuffer = 256

// ServiceOptions configures a Service.
type ServiceOptions struct {
	// HeartbeatInterval is announced to clients; zero means StaleAfter/3.
	HeartbeatInterval time.Duration
	// StaleAfter is announced to clients; it should match the registry's.
	StaleAfter time.Duration
	// MinVersion is the minimum client version admitted; empty means
	// hubversion.Min().
	MinVersion string
	// Log receives registration and connection events; nil discards them.
	Log *slog.Logger
}

// Service implements hubpb.HubServiceServer over a Registry and relays hub
// requests and terminal streams to connected clients.
type Service struct {
	hubpb.UnimplementedHubServiceServer

	reg           *Registry
	serverVersion string
	opts          ServiceOptions
	log           *slog.Logger

	mu    sync.Mutex
	conns map[string]*conn    // by client id
	sups  map[string]*supConn // by supervisor id
}

// NewService returns a Service registering clients in reg.
func NewService(reg *Registry, serverVersion string, opts ServiceOptions) *Service {
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = opts.StaleAfter / 3
	}
	if opts.MinVersion == "" {
		opts.MinVersion = hubversion.Min()
	}
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{reg: reg, serverVersion: serverVersion, opts: opts, log: log, conns: map[string]*conn{}, sups: map[string]*supConn{}}
}

// Register admits a client whose version the hub supports and returns its
// identity. An older client is refused FAILED_PRECONDITION.
func (s *Service) Register(ctx context.Context, req *hubpb.RegisterRequest) (*hubpb.RegisterResponse, error) {
	if !hubversion.Admits(s.opts.MinVersion, req.GetClientVersion()) {
		s.log.Info("client refused", "repo", req.GetRepoKey(), "host", req.GetHost(), "version", req.GetClientVersion())
		return nil, status.Errorf(codes.FailedPrecondition, "upgrade required (min %s, have %s)", s.opts.MinVersion, req.GetClientVersion())
	}
	if req.GetRepoKey() == "" || req.GetHost() == "" {
		return nil, status.Error(codes.InvalidArgument, "repo_key and host are required")
	}
	if err := authorizeRepo(ctx, req.GetRepoName()); err != nil {
		s.log.Info("client refused", "repo", req.GetRepoName(), "host", req.GetHost(), "err", err)
		return nil, err
	}
	clientID, sessionID := s.reg.Register(req)
	s.log.Info("client registered", "client", clientID, "repo", req.GetRepoKey(), "host", req.GetHost(), "version", req.GetClientVersion())
	return &hubpb.RegisterResponse{
		ClientId:          clientID,
		SessionId:         sessionID,
		ServerVersion:     s.serverVersion,
		MinVersion:        s.opts.MinVersion,
		HeartbeatInterval: s.opts.HeartbeatInterval.String(),
		StaleAfter:        s.opts.StaleAfter.String(),
	}, nil
}

// Connect serves one client's long-lived stream. The first message must be a
// Hello naming the current session; afterwards heartbeats, states, replies and
// terminal traffic flow in, and requests and terminal traffic flow out. The
// stream ends ABORTED when a newer registration supersedes the session.
func (s *Service) Connect(stream grpc.BidiStreamingServer[hubpb.ConnectRequest, hubpb.ConnectResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "first Connect message must be hello")
	}
	done, err := s.reg.Session(hello.GetClientId(), hello.GetSessionId())
	switch {
	case errors.Is(err, ErrSupersededSession):
		return status.Error(codes.Aborted, err.Error())
	case err != nil:
		return status.Error(codes.NotFound, err.Error())
	}
	repoName, err := s.reg.RepoName(hello.GetClientId())
	if err != nil {
		return status.Error(codes.NotFound, err.Error())
	}
	if err := authorizeRepo(stream.Context(), repoName); err != nil {
		return err
	}
	c := newConn(hello.GetClientId(), hello.GetSessionId())
	s.attach(c)
	defer s.detach(c)
	s.log.Info("client connected", "client", c.clientID)

	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			s.handle(c, msg)
		}
	}()
	for {
		select {
		case msg := <-c.out:
			if err := stream.Send(msg); err != nil {
				return err
			}
		case <-done:
			return status.Error(codes.Aborted, ErrSupersededSession.Error())
		case <-c.gone:
			return status.Error(codes.Aborted, "replaced by a newer Connect stream")
		case err := <-recvErr:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

func (s *Service) handle(c *conn, msg *hubpb.ConnectRequest) {
	var err error
	switch body := msg.GetBody().(type) {
	case *hubpb.ConnectRequest_Heartbeat:
		err = s.reg.Touch(c.clientID, c.sessionID)
	case *hubpb.ConnectRequest_State:
		err = s.reg.SetState(c.clientID, c.sessionID, body.State)
	case *hubpb.ConnectRequest_Reply:
		c.deliverReply(body.Reply)
	case *hubpb.ConnectRequest_TerminalData:
		if t := c.stream(body.TerminalData.GetStreamId()); t != nil {
			t.push(body.TerminalData.GetData())
		}
	case *hubpb.ConnectRequest_TerminalClosed:
		if t := c.stream(body.TerminalClosed.GetStreamId()); t != nil {
			t.end(body.TerminalClosed, false)
		}
	case *hubpb.ConnectRequest_TerminalsChanged:
		s.reg.TerminalsChanged(c.clientID)
	}
	if err != nil {
		s.log.Debug("client message dropped", "client", c.clientID, "err", err)
	}
}

// attach makes c the client's connection, ending any previous one.
func (s *Service) attach(c *conn) {
	s.mu.Lock()
	old := s.conns[c.clientID]
	s.conns[c.clientID] = c
	s.mu.Unlock()
	if old != nil {
		old.shutdown()
	}
}

func (s *Service) detach(c *conn) {
	s.mu.Lock()
	if s.conns[c.clientID] == c {
		delete(s.conns, c.clientID)
	}
	s.mu.Unlock()
	c.shutdown()
	s.log.Info("client disconnected", "client", c.clientID)
}

// live returns the connection of a live, connected client.
func (s *Service) live(clientID string) (*conn, error) {
	live, err := s.reg.Live(clientID)
	if err != nil {
		return nil, err
	}
	if !live {
		return nil, fmt.Errorf("%w: client is stale", ErrClientOffline)
	}
	s.mu.Lock()
	c := s.conns[clientID]
	s.mu.Unlock()
	if c == nil {
		return nil, fmt.Errorf("%w: client has no open Connect stream", ErrClientOffline)
	}
	return c, nil
}
