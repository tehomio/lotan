package hubserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubversion"
)

// Dispatch modes a RegisterResponse announces.
const (
	dispatchStandalone = "standalone"
	dispatchHub        = "hub"
)

// dispatchSendTimeout bounds how long a dispatcher message waits for room on
// a worker's Connect stream.
const dispatchSendTimeout = 2 * time.Second

// sendBuffer is the per-connection buffer of hub-to-client messages.
const sendBuffer = 256

// maxWorkerVaultProbes bounds the number of concurrent lease-fenced worker
// VaultProbe requests executing off the Connect receive loop.
const maxWorkerVaultProbes = 32

// DefaultDeployAuthRefresh is how often a hub-dispatched worker's Connect
// stream is re-sent its repository's DeployAuthState, so the worker's mirror
// stays fresh (observed_at) between grant, revoke and deploy_hold changes.
const DefaultDeployAuthRefresh = 30 * time.Second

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
	// Dispatch, when set, leases beads to worker-mode clients of shared-Dolt
	// repositories; nil leaves every client standalone.
	Dispatch *hubdispatch.Dispatcher
	// RelayTimeout bounds a request relayed to a client by a HubService call
	// (PaneDigest); zero means DefaultRelayTimeout.
	RelayTimeout time.Duration
	// RepoName resolves a hub repo id to its owner/repo name, so
	// SendSupervisorWake reaches a repository-scoped supervisor only for
	// its own repositories; nil (or a failed lookup) delivers a
	// repository wake to wildcard-scoped supervisors only.
	RepoName func(ctx context.Context, hubRepoID string) (string, error)
	// OnSupervisorConnect, when set, is called in its own goroutine after a
	// supervisor attaches.
	OnSupervisorConnect func(ctx context.Context)
	// FleetGroup maps a host to its fleet host group; nil places every host
	// in DefaultFleetGroup.
	FleetGroup FleetGroupFunc
	// DeployAuthState evaluates a hub repository's deploy authorization for
	// the push to its dispatched workers; nil pushes nothing.
	DeployAuthState func(ctx context.Context, hubRepoID string) (*hubpb.DeployAuthState, error)
	// DeployAuthRefresh is the period of the DeployAuthState re-push to a
	// connected dispatched worker; zero means DefaultDeployAuthRefresh.
	DeployAuthRefresh time.Duration
	// VaultHandler handles a worker's lease-fenced VaultProbeRequest on a
	// bounded goroutine off the Connect receive loop; nil answers
	// ERROR_CODE_UNAVAILABLE.
	VaultHandler func(ctx context.Context, c *conn, req *hubpb.VaultProbeRequest)
	// Watch, when set, routes beadless WatchJobs to watcher runners
	// (mode "watcher-runner") and to workers advertising watch_capabilities;
	// nil leaves both without watch jobs.
	Watch WatchRouter
}

// WatchRunner is one Connect stream able to run WatchJobs: a dedicated
// watcher runner or a worker advertising watch_capabilities.
type WatchRunner struct {
	ClientID  string
	SessionID string
	// Mode is the registered mode, "watcher-runner" or "worker".
	Mode string
	// RepoName is the owner/repo the runner registered for (and its token
	// was authorized for); a runner only runs that repository's jobs.
	RepoName     string
	Host         string
	Capabilities *hubpb.WatchRunnerCapabilities
	// Send queues one message on the runner's Connect stream, bounded by
	// dispatchSendTimeout.
	Send func(msg *hubpb.ConnectResponse) error
}

// WatchRouter is the hub's watch job dispatcher behind the Connect streams
// (hubsupervisor.WatchDispatcher). Every method but AttachRunner is called on
// the stream's own off-loop queue, in order, so watch processing never
// delays heartbeats; none is called for a bead lease.
type WatchRouter interface {
	// AttachRunner registers a connected runner; the returned func detaches
	// it when the stream ends.
	AttachRunner(r WatchRunner) (detach func())
	// RunnerCapacity records a runner's free slots, held jobs and
	// capabilities.
	RunnerCapacity(ctx context.Context, clientID, sessionID string, c *hubpb.WatchRunnerCapacity)
	// JobAck records a runner's acceptance or refusal of a WatchJob.
	JobAck(ctx context.Context, clientID, sessionID string, a *hubpb.WatchJobAck)
	// JobResult records a WatchJob's final outcome.
	JobResult(ctx context.Context, clientID, sessionID string, r *hubpb.WatchJobResult)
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

	// fleet holds the per-group fleet version targets (fleet_target.go).
	fleet fleetTargets

	vaultProbeSem chan struct{}
}

// NewService returns a Service registering clients in reg.
func NewService(reg *Registry, serverVersion string, opts ServiceOptions) *Service {
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = opts.StaleAfter / 3
	}
	if opts.MinVersion == "" {
		opts.MinVersion = hubversion.Min()
	}
	if opts.RelayTimeout <= 0 {
		opts.RelayTimeout = DefaultRelayTimeout
	}
	if opts.DeployAuthRefresh <= 0 {
		opts.DeployAuthRefresh = DefaultDeployAuthRefresh
	}
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{
		reg: reg, serverVersion: serverVersion, opts: opts, log: log,
		conns: map[string]*conn{}, sups: map[string]*supConn{},
		vaultProbeSem: make(chan struct{}, maxWorkerVaultProbes),
	}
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
	worker := req.GetMode() == modeWorker
	if req.GetMode() == modeWatcherRunner && strings.TrimSpace(req.GetRepoName()) == "" {
		// A watcher runner is repository-scoped, whatever its token's scope:
		// it runs only the jobs of the repository it names.
		return nil, status.Error(codes.InvalidArgument, "repo_name is required for a watcher runner")
	}
	var hubRepoID string
	if worker && s.opts.Dispatch != nil {
		id, err := s.opts.Dispatch.ResolveRepo(ctx, req.GetRepoName(), req.GetTracker())
		if err != nil {
			s.log.Info("worker refused", "repo", req.GetRepoName(), "host", req.GetHost(), "err", err)
			return nil, status.Errorf(codes.FailedPrecondition, "hub dispatch: %v", err)
		}
		hubRepoID = id
	}
	// A scoped token may only re-register a client already recorded under a
	// repository it covers: the check runs under the registry lock, so a
	// foreign client's session is never superseded or renamed into scope.
	// The refusal names only the caller-derived client id.
	var admit func(string) bool
	if p, _ := PrincipalFrom(ctx); !p.AllowsRepo("") {
		admit = p.AllowsRepo
	}
	clientID, sessionID, ok := s.reg.RegisterDispatchedAs(req, hubRepoID, admit)
	if !ok {
		s.log.Info("client refused", "repo", req.GetRepoName(), "host", req.GetHost(), "client", clientID)
		return nil, status.Errorf(codes.PermissionDenied, "token is not authorized for the repository of client %q", clientID)
	}
	s.log.Info("client registered", "client", clientID, "repo", req.GetRepoKey(), "host", req.GetHost(),
		"version", req.GetClientVersion(), "hub_repo", hubRepoID)
	resp := &hubpb.RegisterResponse{
		ClientId:          clientID,
		SessionId:         sessionID,
		ServerVersion:     s.serverVersion,
		MinVersion:        s.opts.MinVersion,
		HeartbeatInterval: s.opts.HeartbeatInterval.String(),
		StaleAfter:        s.opts.StaleAfter.String(),
		// A host that was offline when the target changed gets it here.
		FleetTarget: s.fleetTargetFor(req.GetHost()),
	}
	switch {
	case hubRepoID != "":
		resp.DispatchMode = dispatchHub
		resp.LeaseTtl = s.opts.Dispatch.LeaseTTL().String()
		resp.LeaseRenewInterval = s.opts.Dispatch.RenewInterval().String()
		resp.HubRepoId = hubRepoID
	case req.GetMode() == modeWatcherRunner:
		// A watcher runner selects no beads: it only runs the watch jobs the
		// hub pushes, so it gets no bead dispatch mode at all.
	case !worker:
		resp.DispatchMode = dispatchStandalone
		// A worker on a hub without dispatch gets no mode, as from a hub that
		// predates dispatch: it waits rather than selecting locally.
	}
	return resp, nil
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
	// A scoped token is checked before the session lookup, so it cannot
	// probe client ids outside its scope (NotFound vs Aborted): an unknown
	// client and a foreign one answer the same PermissionDenied.
	if err := authorizeClient(stream.Context(), s.reg, hello.GetClientId()); err != nil {
		return err
	}
	done, err := s.reg.Session(hello.GetClientId(), hello.GetSessionId())
	switch {
	case errors.Is(err, ErrSupersededSession):
		return status.Error(codes.Aborted, err.Error())
	case err != nil:
		return status.Error(codes.NotFound, err.Error())
	}
	c := newConn(hello.GetClientId(), hello.GetSessionId())
	s.attach(c)
	defer s.detach(c)
	s.log.Info("client connected", "client", c.clientID)
	leases, detachDispatch := s.attachDispatch(stream.Context(), c)
	defer detachDispatch()
	watch, detachWatch := s.attachWatch(stream.Context(), c)
	defer detachWatch()
	if _, host, _, herr := s.reg.Dispatched(c.clientID); herr == nil {
		if t := s.fleetTargetFor(host); t != nil {
			c.trySend(fleetConnectMsg(t))
		}
	}

	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			s.handle(c, msg, leases, watch)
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

// attachDispatch attaches a hub-dispatched worker's stream to the
// dispatcher and starts the goroutine that feeds it the worker's lease
// messages in order, off the receive loop so a dispatch tick never delays
// heartbeats. It sends the worker its repository's DeployAuthState at once,
// again after every LeaseRenew and every DeployAuthRefresh. It returns that
// goroutine's queue and the func detaching the stream; the queue is nil for a
// client the hub does not dispatch to.
func (s *Service) attachDispatch(ctx context.Context, c *conn) (chan<- *hubpb.ConnectRequest, func()) {
	d := s.opts.Dispatch
	if d == nil {
		return nil, func() {}
	}
	hubRepoID, host, caps, err := s.reg.Dispatched(c.clientID)
	if err != nil || hubRepoID == "" {
		return nil, func() {}
	}
	version, _ := s.reg.ClientVersion(c.clientID)
	detach := d.Attach(hubdispatch.Worker{
		ClientID: c.clientID, SessionID: c.sessionID, HubRepoID: hubRepoID, Capabilities: caps, Host: host,
		ClientVersion: version,
		Send: func(msg *hubpb.ConnectResponse) error {
			sctx, cancel := context.WithTimeout(ctx, dispatchSendTimeout)
			defer cancel()
			return c.send(sctx, msg)
		},
	})
	s.pushDeployAuth(ctx, hubRepoID, c)
	q := make(chan *hubpb.ConnectRequest, sendBuffer)
	go func() {
		refresh := time.NewTicker(s.opts.DeployAuthRefresh)
		defer refresh.Stop()
		for {
			select {
			case msg := <-q:
				s.dispatchMessage(ctx, c, msg)
				if msg.GetLeaseRenew() != nil {
					s.pushDeployAuth(ctx, hubRepoID, c)
				}
			case <-refresh.C:
				s.pushDeployAuth(ctx, hubRepoID, c)
			case <-c.gone:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return q, detach
}

// deployAuthMessage evaluates hubRepoID's DeployAuthState as a Connect
// message; nil when the hub has no evaluator or the evaluation failed.
func (s *Service) deployAuthMessage(ctx context.Context, hubRepoID string) *hubpb.ConnectResponse {
	if s.opts.DeployAuthState == nil {
		return nil
	}
	st, err := s.opts.DeployAuthState(ctx, hubRepoID)
	if err != nil || st == nil {
		if err != nil {
			s.log.Warn("deploy auth state unavailable for worker push", "hub_repo", hubRepoID, "err", err)
		}
		return nil
	}
	return &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_DeployAuthState{DeployAuthState: st}}
}

// pushDeployAuth sends hubRepoID's current DeployAuthState to the given
// connections, bounded by dispatchSendTimeout each.
func (s *Service) pushDeployAuth(ctx context.Context, hubRepoID string, conns ...*conn) {
	if len(conns) == 0 {
		return
	}
	msg := s.deployAuthMessage(ctx, hubRepoID)
	if msg == nil {
		return
	}
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sctx, cancel := context.WithTimeout(ctx, dispatchSendTimeout)
			defer cancel()
			if err := c.send(sctx, msg); err != nil {
				s.log.Debug("deploy auth push dropped", "client", c.clientID, "err", err)
			}
		}()
	}
	wg.Wait()
}

// BroadcastDeployAuth pushes hubRepoID's current DeployAuthState to every
// connected worker the hub dispatches that repository to. It returns how
// many connections were targeted.
func (s *Service) BroadcastDeployAuth(ctx context.Context, hubRepoID string) int {
	if hubRepoID == "" {
		return 0
	}
	s.mu.Lock()
	all := make([]*conn, 0, len(s.conns))
	for _, c := range s.conns {
		all = append(all, c)
	}
	s.mu.Unlock()
	var targets []*conn
	for _, c := range all {
		if id, _, _, err := s.reg.Dispatched(c.clientID); err == nil && id == hubRepoID {
			targets = append(targets, c)
		}
	}
	s.pushDeployAuth(ctx, hubRepoID, targets...)
	return len(targets)
}

// dispatchMessage hands one worker lease message to the dispatcher.
func (s *Service) dispatchMessage(ctx context.Context, c *conn, msg *hubpb.ConnectRequest) {
	d := s.opts.Dispatch
	switch body := msg.GetBody().(type) {
	case *hubpb.ConnectRequest_Capacity:
		d.Capacity(ctx, c.clientID, c.sessionID, body.Capacity)
	case *hubpb.ConnectRequest_LeaseAck:
		d.LeaseAck(ctx, c.clientID, c.sessionID, body.LeaseAck)
	case *hubpb.ConnectRequest_LeaseRenew:
		d.LeaseRenew(ctx, c.clientID, c.sessionID, body.LeaseRenew)
	case *hubpb.ConnectRequest_LeaseReport:
		d.LeaseReport(ctx, c.clientID, c.sessionID, body.LeaseReport)
	}
}

// attachWatch attaches a watcher runner's stream, or a worker's that
// advertised watch_capabilities, to the watch router and starts the goroutine
// that feeds the router the client's watch messages in order, off the
// receive loop. A watcher runner never reaches attachDispatch's dispatcher:
// it registers without a hub repository, so it is never leased a bead. It
// returns that goroutine's queue (nil for a client without watch jobs) and
// the func detaching the stream.
func (s *Service) attachWatch(ctx context.Context, c *conn) (chan<- *hubpb.ConnectRequest, func()) {
	w := s.opts.Watch
	if w == nil {
		return nil, func() {}
	}
	mode, repoName, host, caps, err := s.reg.Watched(c.clientID)
	if err != nil || (mode != modeWatcherRunner && (mode != modeWorker || caps == nil)) {
		return nil, func() {}
	}
	if mode == modeWorker && strings.TrimSpace(repoName) == "" {
		// A worker runs only its own repository's watch jobs.
		return nil, func() {}
	}
	detach := w.AttachRunner(WatchRunner{
		ClientID: c.clientID, SessionID: c.sessionID, Mode: mode, RepoName: repoName, Host: host, Capabilities: caps,
		Send: func(msg *hubpb.ConnectResponse) error {
			sctx, cancel := context.WithTimeout(ctx, dispatchSendTimeout)
			defer cancel()
			return c.send(sctx, msg)
		},
	})
	q := make(chan *hubpb.ConnectRequest, sendBuffer)
	go func() {
		for {
			select {
			case msg := <-q:
				switch body := msg.GetBody().(type) {
				case *hubpb.ConnectRequest_WatchRunnerCapacity:
					w.RunnerCapacity(ctx, c.clientID, c.sessionID, body.WatchRunnerCapacity)
				case *hubpb.ConnectRequest_WatchJobAck:
					w.JobAck(ctx, c.clientID, c.sessionID, body.WatchJobAck)
				case *hubpb.ConnectRequest_WatchJobResult:
					w.JobResult(ctx, c.clientID, c.sessionID, body.WatchJobResult)
				}
			case <-c.gone:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return q, detach
}

// handle applies one client message. leases is the client's dispatcher
// queue (nil when the hub does not dispatch to it, and lease messages are
// dropped); watch is its watch router queue, likewise.
func (s *Service) handle(c *conn, msg *hubpb.ConnectRequest, leases, watch chan<- *hubpb.ConnectRequest) {
	var err error
	switch body := msg.GetBody().(type) {
	case *hubpb.ConnectRequest_Heartbeat:
		err = s.reg.Touch(c.clientID, c.sessionID)
	case *hubpb.ConnectRequest_State:
		var added []NewQuestion
		added, err = s.reg.SetStateQuestions(c.clientID, c.sessionID, body.State)
		if len(added) > 0 {
			go s.pushQuestions(added)
		}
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
	case *hubpb.ConnectRequest_Capacity:
		err = s.reg.SetCapacity(c.clientID, c.sessionID, body.Capacity)
		s.queueLease(c, leases, msg)
	case *hubpb.ConnectRequest_LeaseAck, *hubpb.ConnectRequest_LeaseRenew, *hubpb.ConnectRequest_LeaseReport:
		s.queueLease(c, leases, msg)
	case *hubpb.ConnectRequest_VaultProbe:
		s.dispatchVaultProbe(c, body.VaultProbe)
	case *hubpb.ConnectRequest_WatchRunnerCapacity:
		err = s.reg.SetWatchCapacity(c.clientID, c.sessionID, body.WatchRunnerCapacity)
		s.queueOn(c, watch, msg, "watch")
	case *hubpb.ConnectRequest_WatchJobAck, *hubpb.ConnectRequest_WatchJobResult:
		s.queueOn(c, watch, msg, "watch")
	}
	if err != nil {
		s.log.Debug("client message dropped", "client", c.clientID, "err", err)
	}
}

// dispatchVaultProbe runs a worker's VaultProbeRequest on a semaphore-bounded
// goroutine so slow Vault I/O never blocks the Connect receive loop.
func (s *Service) dispatchVaultProbe(c *conn, req *hubpb.VaultProbeRequest) {
	if s.opts.VaultHandler == nil {
		c.trySend(&hubpb.ConnectResponse{
			Body: &hubpb.ConnectResponse_VaultProbeResult{
				VaultProbeResult: &hubpb.VaultProbeResponse{
					RequestId:    req.GetRequestId(),
					ErrorCode:    hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE,
					ErrorMessage: "vault is not configured on this hub",
				},
			},
		})
		return
	}
	select {
	case s.vaultProbeSem <- struct{}{}:
	default:
		c.trySend(&hubpb.ConnectResponse{
			Body: &hubpb.ConnectResponse_VaultProbeResult{
				VaultProbeResult: &hubpb.VaultProbeResponse{
					RequestId:    req.GetRequestId(),
					ErrorCode:    hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE,
					ErrorMessage: "vault probe concurrency limit reached",
				},
			},
		})
		return
	}
	go func() {
		defer func() { <-s.vaultProbeSem }()
		ctx, cancel := context.WithTimeout(context.Background(), s.opts.RelayTimeout)
		defer cancel()
		go func() {
			select {
			case <-c.gone:
				cancel()
			case <-ctx.Done():
			}
		}()
		s.opts.VaultHandler(ctx, c, req)
	}()
}

// queueLease hands a lease message to the client's dispatcher queue, waiting
// for room unless the stream ends.
func (s *Service) queueLease(c *conn, leases chan<- *hubpb.ConnectRequest, msg *hubpb.ConnectRequest) {
	s.queueOn(c, leases, msg, "lease")
}

// queueOn hands msg to one of the client's off-loop queues, waiting for room
// unless the stream ends; a nil queue drops it.
func (s *Service) queueOn(c *conn, q chan<- *hubpb.ConnectRequest, msg *hubpb.ConnectRequest, kind string) {
	if q == nil {
		s.log.Debug("message from a client the hub does not route it for", "client", c.clientID, "kind", kind)
		return
	}
	select {
	case q <- msg:
	case <-c.gone:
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

// PaneDigest relays req to its client and returns the screen digests of the
// client's active runs. Relay failures map to gRPC codes: an unknown client is
// NOT_FOUND, an offline one UNAVAILABLE, a silent one DEADLINE_EXCEEDED, and a
// client that predates PaneDigest (ERROR_CODE_UNSUPPORTED) UNIMPLEMENTED. A
// repository-scoped token gets PERMISSION_DENIED for a client outside its
// scope and for an unknown one alike.
func (s *Service) PaneDigest(ctx context.Context, req *hubpb.PaneDigestRequest) (*hubpb.PaneDigestResponse, error) {
	if req.GetClientId() == "" {
		return nil, status.Error(codes.InvalidArgument, "client_id is required")
	}
	if err := authorizeClient(ctx, s.reg, req.GetClientId()); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.RelayTimeout)
	defer cancel()
	reply, err := s.Call(ctx, req.GetClientId(), &hubpb.Request{Kind: &hubpb.Request_PaneDigest{PaneDigest: req}})
	if err != nil {
		return nil, relayStatus(err)
	}
	res := reply.GetPaneDigest()
	if res == nil {
		return nil, status.Error(codes.Internal, errUnexpectedReply.Error())
	}
	return res, nil
}

// relayStatus maps a Call error to a gRPC status error.
func relayStatus(err error) error {
	var re *ReplyErr
	switch {
	case errors.Is(err, ErrClientNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, ErrClientOffline):
		return status.Error(codes.Unavailable, err.Error())
	case errors.Is(err, ErrClientTimeout), errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, ErrClientTimeout.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.As(err, &re):
		switch re.Code {
		case hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED:
			return status.Error(codes.Unimplemented, re.Message)
		case hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE:
			return status.Error(codes.Unavailable, re.Message)
		case hubpb.ErrorCode_ERROR_CODE_INVALID:
			return status.Error(codes.InvalidArgument, re.Message)
		case hubpb.ErrorCode_ERROR_CODE_NOT_FOUND:
			return status.Error(codes.NotFound, re.Message)
		case hubpb.ErrorCode_ERROR_CODE_REFUSED:
			return status.Error(codes.FailedPrecondition, re.Message)
		}
		return status.Error(codes.Internal, re.Message)
	}
	return status.Error(codes.Internal, err.Error())
}
