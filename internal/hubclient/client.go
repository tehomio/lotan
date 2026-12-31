package hubclient

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubversion"
)

// Timing defaults.
const (
	defaultHeartbeat = 10 * time.Second
	minHeartbeat     = time.Second
	registerTimeout  = 10 * time.Second
	minBackoff       = time.Second
	maxBackoff       = time.Minute
)

// Options configures Run.
type Options struct {
	// Address is the hub's host:port.
	Address string
	// Identity is the registration sent on every Register.
	Identity *hubpb.RegisterRequest
	// State composes the state to push; nil pushes none.
	State func(ctx context.Context) (*hubpb.RepoState, error)
	// RefreshInterval is how often State runs; zero is
	// DefaultRefreshInterval. A state equal to the last pushed one (ignoring
	// its timestamps) is not pushed again.
	RefreshInterval time.Duration
	// Actions answers backlog, answer and research requests; nil answers
	// them UNAVAILABLE.
	Actions *Actions
	// HC is the local hc core for terminal requests; nil answers them
	// UNAVAILABLE.
	HC *hcrpc.Client
	// Warn receives one-line warnings; nil discards them.
	Warn func(string)
	// OnUnreachable runs, in its own goroutine, after a Register finds the
	// hub unreachable (AutoStart supplies it); nil does nothing.
	OnUnreachable func(ctx context.Context)
	// Token returns the hub's bearer token, sent as "authorization: bearer"
	// metadata on every call. It is asked on every call so a token a freshly
	// auto-started hub creates is picked up; "" (or a nil Token) sends no
	// credentials.
	Token func() string
	// Worker is the lease seam of a worker-mode loop (Identity.Mode =
	// ModeWorker); nil is a standalone loop, which sends no capacity and
	// ignores lease traffic.
	Worker Worker
	// OnFleetTarget receives the hub's fleet version target, from
	// RegisterResponse and from the Connect stream; nil ignores it. It runs
	// on the client's goroutine and must not block.
	OnFleetTarget func(*hubpb.FleetTarget)
	// Drain is the fleet-update work gate of a hub-followed worker: while it
	// drains, the worker advertises no free slot. nil never drains.
	Drain *Drain
	// LeaseRenewInterval overrides the hub-announced lease renewal period
	// ([server] lease_renew_interval); zero uses the hub's.
	LeaseRenewInterval time.Duration

	// BackoffMin and BackoffMax are test seams; zero means the defaults. Only
	// a test build of the CLI sets them (see cli.WithHubBackoff); no flag,
	// environment variable or configuration key reaches them.
	BackoffMin, BackoffMax time.Duration
	// vaultProbeScanInterval and vaultProbeTimeout are test seams; zero means
	// the defaults (100ms scan ticker, 15s probe timeout).
	vaultProbeScanInterval, vaultProbeTimeout time.Duration
}

// client is one Run's shared state.
type client struct {
	o   Options
	cc  grpc.ClientConnInterface
	hub hubpb.HubServiceClient

	warnMu sync.Mutex
	warned map[string]bool
}

// Run keeps the loop connected to the hub until ctx ends. It never panics
// into the caller; run it in its own goroutine.
func Run(ctx context.Context, o Options) {
	c := &client{o: o, warned: map[string]bool{}}
	defer func() {
		if p := recover(); p != nil {
			c.warn(fmt.Sprintf("hub client stopped: %v", p))
		}
	}()
	if c.o.RefreshInterval <= 0 {
		c.o.RefreshInterval = DefaultRefreshInterval
	}
	if c.o.BackoffMin <= 0 {
		c.o.BackoffMin = minBackoff
	}
	if c.o.BackoffMax <= 0 {
		c.o.BackoffMax = maxBackoff
	}
	dialMaxDelay := min(10*time.Second, c.o.BackoffMax)
	dialOpts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(bearerCreds{token: o.Token}),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: c.o.BackoffMin, Multiplier: 1.6, Jitter: 0.2, MaxDelay: dialMaxDelay},
			MinConnectTimeout: 5 * time.Second,
		}),
	}
	if config.IsLoopbackAddress(o.Address) {
		// A corporate HTTPS_PROXY must never carry loopback hub traffic.
		dialOpts = append(dialOpts, grpc.WithNoProxy())
	}
	cc, err := grpc.NewClient(o.Address, dialOpts...)
	if err != nil {
		c.warn(fmt.Sprintf("hub address %s is unusable: %v", o.Address, err))
		return
	}
	defer func() { _ = cc.Close() }()
	c.cc = cc
	c.hub = hubpb.NewHubServiceClient(cc)
	c.loop(ctx)
}

// bearerCreds sends the bearer token as per-call metadata. It works over the
// plaintext transport (the hub is loopback or operator-chosen), so it does not
// require transport security.
type bearerCreds struct{ token func() string }

func (b bearerCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if b.token == nil {
		return nil, nil
	}
	if t := b.token(); t != "" {
		return map[string]string{"authorization": "Bearer " + t}, nil
	}
	return nil, nil
}

func (bearerCreds) RequireTransportSecurity() bool { return false }

func (c *client) warn(msg string) {
	if c.o.Warn != nil {
		c.o.Warn(msg)
	}
}

// warnOnce warns msg the first time it is seen.
func (c *client) warnOnce(msg string) {
	c.warnMu.Lock()
	seen := c.warned[msg]
	c.warned[msg] = true
	c.warnMu.Unlock()
	if !seen {
		c.warn(msg)
	}
}

func (c *client) markDeployAuthDisconnected() {
	if err := MarkDeployAuthDisconnected(c.o.Identity.GetStateDir(), time.Now().UTC()); err != nil {
		c.warnOnce(fmt.Sprintf("could not mark hub deploy authorization disconnected: %v", err))
	}
}

func (c *client) loop(ctx context.Context) {
	c.markDeployAuthDisconnected()
	wait := c.o.BackoffMin
	reachable := true
	for ctx.Err() == nil {
		rctx, cancel := context.WithTimeout(ctx, registerTimeout)
		reg, err := c.hub.Register(rctx, c.o.Identity)
		cancel()
		if err != nil {
			c.markDeployAuthDisconnected()
			if ctx.Err() != nil {
				return
			}
			switch status.Code(err) {
			case codes.FailedPrecondition:
				c.warnOnce(fmt.Sprintf("hub at %s refused this loop: %s", c.o.Address, status.Convert(err).Message()))
			case codes.Unauthenticated:
				c.warnOnce(fmt.Sprintf("hub at %s refused this loop's credentials; check [server] token_file", c.o.Address))
			default:
				if reachable {
					c.warn(fmt.Sprintf("hub at %s is unreachable (%s); the loop continues and keeps retrying", c.o.Address, status.Convert(err).Message()))
					reachable = false
				}
				if c.o.OnUnreachable != nil {
					go c.o.OnUnreachable(ctx)
				}
			}
			sleep(ctx, jitter(wait))
			wait = min(2*wait, c.o.BackoffMax)
			continue
		}
		wait, reachable = c.o.BackoffMin, true
		c.checkHubVersion(reg)
		c.fleetTarget(reg.GetFleetTarget())
		if err := c.session(ctx, reg); err != nil && ctx.Err() == nil && status.Code(err) == codes.Unavailable {
			c.warn(fmt.Sprintf("hub at %s dropped the connection; reconnecting", c.o.Address))
		}
		sleep(ctx, jitter(c.o.BackoffMin))
	}
}

// fleetTarget hands a fleet version target to OnFleetTarget.
func (c *client) fleetTarget(t *hubpb.FleetTarget) {
	if t != nil && c.o.OnFleetTarget != nil {
		c.o.OnFleetTarget(t)
	}
}

// checkHubVersion warns once when the hub runs an older release than this
// loop. The hub is never restarted automatically.
func (c *client) checkHubVersion(reg *hubpb.RegisterResponse) {
	own := c.o.Identity.GetClientVersion()
	if order, ok := hubversion.Compare(reg.GetServerVersion(), own); ok && order < 0 {
		c.warnOnce(fmt.Sprintf("hub at %s runs %s; this loop is %s; restart the hub (%s) to update it",
			c.o.Address, reg.GetServerVersion(), own, ServerBinary))
	}
}

func jitter(d time.Duration) time.Duration {
	return d/2 + rand.N(d/2+1) //nolint:gosec // backoff jitter, not security
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// session is one Connect stream.
type session struct {
	c      *client
	stream grpc.BidiStreamingClient[hubpb.ConnectRequest, hubpb.ConnectResponse]
	cancel context.CancelFunc

	sendMu sync.Mutex

	mu                sync.Mutex
	attaches          map[string]*hcrpc.Attachment
	vaultProbes       map[string]chan *hubpb.VaultProbeResponse
	vaultProbesClosed bool
}

func (s *session) send(m *hubpb.ConnectRequest) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if err := s.stream.Send(m); err != nil {
		s.cancel()
		return err
	}
	return nil
}

// session runs one Connect stream until it ends.
func (c *client) session(ctx context.Context, reg *hubpb.RegisterResponse) error {
	defer c.markDeployAuthDisconnected()
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.hub.Connect(sctx)
	if err != nil {
		return err
	}
	s := &session{
		c:           c,
		stream:      stream,
		cancel:      cancel,
		attaches:    map[string]*hcrpc.Attachment{},
		vaultProbes: map[string]chan *hubpb.VaultProbeResponse{},
	}
	defer s.closeAttaches()
	defer s.closeVaultProbes()
	if err := s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Hello{Hello: &hubpb.Hello{
		ClientId: reg.GetClientId(), SessionId: reg.GetSessionId(),
	}}}); err != nil {
		return err
	}
	interval, err := time.ParseDuration(reg.GetHeartbeatInterval())
	if err != nil || interval <= 0 {
		interval = defaultHeartbeat
	}
	go s.heartbeat(sctx, max(interval, minHeartbeat))
	if c.o.Worker != nil {
		s.startWorker(sctx, reg)
	}
	go s.pushState(sctx)
	go s.watchTerminals(sctx)
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		switch body := msg.GetBody().(type) {
		case *hubpb.ConnectResponse_Request:
			go s.dispatch(sctx, body.Request)
		case *hubpb.ConnectResponse_TerminalData:
			if a := s.attachment(body.TerminalData.GetStreamId()); a != nil {
				_, _ = a.Write(body.TerminalData.GetData())
			}
		case *hubpb.ConnectResponse_TerminalResize:
			r := body.TerminalResize
			if a := s.attachment(r.GetStreamId()); a != nil {
				_ = a.Resize(dim(r.GetCols()), dim(r.GetRows()))
			}
		case *hubpb.ConnectResponse_TerminalClosed:
			if a := s.attachment(body.TerminalClosed.GetStreamId()); a != nil {
				_ = a.Close() // detach; the terminal keeps running
			}
		case *hubpb.ConnectResponse_DispatchLease:
			if c.o.Worker != nil {
				c.o.Worker.Lease(body.DispatchLease)
			}
		case *hubpb.ConnectResponse_LeaseRenewed:
			if c.o.Worker != nil {
				c.o.Worker.Renewed(body.LeaseRenewed)
			}
		case *hubpb.ConnectResponse_AbortLease:
			if c.o.Worker != nil {
				c.o.Worker.Abort(body.AbortLease)
			}
		case *hubpb.ConnectResponse_FleetTarget:
			c.fleetTarget(body.FleetTarget)
		case *hubpb.ConnectResponse_DeployAuthState:
			if err := SaveDeployAuthMirror(c.o.Identity.GetStateDir(), body.DeployAuthState, reg.GetStaleAfter(), time.Now().UTC()); err != nil {
				c.warnOnce(fmt.Sprintf("could not mirror hub deploy authorization state: %v", err))
			}
		case *hubpb.ConnectResponse_VaultProbeResult:
			s.deliverVaultProbe(body.VaultProbeResult)
		}
	}
}

func (s *session) heartbeat(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Heartbeat{Heartbeat: &hubpb.Heartbeat{}}}) != nil {
				return
			}
		}
	}
}

// pushState composes the state now and every RefreshInterval, pushing it
// when it differs from the last one pushed on this stream.
func (s *session) pushState(ctx context.Context) {
	if s.c.o.State == nil {
		return
	}
	var last *hubpb.RepoState
	t := time.NewTicker(s.c.o.RefreshInterval)
	defer t.Stop()
	for {
		st, err := s.c.o.State(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			s.c.warnOnce(fmt.Sprintf("hub state not composed: %v", err))
		case last == nil || !sameState(last, st):
			if s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_State{State: st}}) != nil {
				return
			}
			last = st
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sameState compares two states ignoring their composition timestamps.
func sameState(a, b *hubpb.RepoState) bool {
	strip := func(st *hubpb.RepoState) *hubpb.RepoState {
		st = proto.CloneOf(st)
		st.ComposedAt = ""
		if st.Board != nil {
			st.Board.GeneratedAt = ""
		}
		return st
	}
	return proto.Equal(strip(a), strip(b))
}

func (s *session) attachment(id string) *hcrpc.Attachment {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attaches[id]
}

func (s *session) closeAttaches() {
	s.mu.Lock()
	all := s.attaches
	s.attaches = map[string]*hcrpc.Attachment{}
	s.mu.Unlock()
	for _, a := range all {
		_ = a.Close()
	}
}

func (s *session) registerVaultProbe(requestID string) (chan *hubpb.VaultProbeResponse, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vaultProbesClosed {
		return nil, false
	}
	if _, dup := s.vaultProbes[requestID]; dup {
		return nil, false
	}
	ch := make(chan *hubpb.VaultProbeResponse, 1)
	s.vaultProbes[requestID] = ch
	return ch, true
}

func (s *session) unregisterVaultProbe(requestID string) {
	s.mu.Lock()
	delete(s.vaultProbes, requestID)
	s.mu.Unlock()
}

func (s *session) deliverVaultProbe(resp *hubpb.VaultProbeResponse) {
	if resp == nil || resp.GetRequestId() == "" {
		return
	}
	s.mu.Lock()
	ch, ok := s.vaultProbes[resp.GetRequestId()]
	if ok {
		delete(s.vaultProbes, resp.GetRequestId())
	}
	s.mu.Unlock()
	if ok {
		ch <- resp
		close(ch)
	}
}

func (s *session) closeVaultProbes() {
	s.mu.Lock()
	s.vaultProbesClosed = true
	all := s.vaultProbes
	s.vaultProbes = map[string]chan *hubpb.VaultProbeResponse{}
	s.mu.Unlock()
	for _, ch := range all {
		close(ch)
	}
}

// dim clamps a hub terminal dimension to hc's uint16.
func dim(n uint32) uint16 {
	return uint16(min(n, 65535)) //nolint:gosec // clamped above
}
