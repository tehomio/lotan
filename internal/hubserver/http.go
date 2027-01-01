package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubversion"
	"github.com/tehomio/lotan/internal/oidcrp"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// Defaults for zero Options fields.
const (
	DefaultStaleAfter            = 30 * time.Second
	DefaultSupervisorStaleAfter  = 5 * time.Minute
	DefaultSupervisorForgetAfter = 30 * time.Minute
	DefaultRelayTimeout          = 15 * time.Second
	DefaultKeepAlive             = 15 * time.Second
)

// maxBodyBytes bounds every JSON request body.
const maxBodyBytes = 1 << 20

// maxAnswerBytes bounds an answer's text.
const maxAnswerBytes = 16 * 1024

// maxActionReasonBytes bounds the reason of a relayed supervisor action
// (ClearExhausted, DrainAdd, KillPane).
const maxActionReasonBytes = 256

// maxSupervisorStatusBytes bounds a supervisor's status_text.
const maxSupervisorStatusBytes = 256

// SessionPruneInterval is how often a hub with OIDC sign-in deletes ended
// sessions from hub_sessions.
const SessionPruneInterval = time.Hour

// sessionPruneAfter is how long a revoked or expired OIDC session stays
// listed before the prune deletes it.
const sessionPruneAfter = 24 * time.Hour

// SecurityPruneInterval is how often a hub deletes terminal security history
// (fixed/dismissed findings, finished rotations, finished audits) older than
// securityPruneAfter.
const SecurityPruneInterval = 24 * time.Hour

// IncidentPruneInterval is how often a hub prunes the incident ledger
// (hubstore.IncidentStore.PruneIncidents).
const IncidentPruneInterval = 24 * time.Hour

// securityPruneAfter is how long terminal security records stay in the store
// before periodic pruning deletes them.
const securityPruneAfter = 90 * 24 * time.Hour

// Options configures a Server.
type Options struct {
	// ServerVersion is the hub binary's release version.
	ServerVersion string
	// MinVersion overrides the embedded minimum client version (tests).
	MinVersion string
	// StaleAfter is the silence after which a client is stale.
	StaleAfter time.Duration
	// ForgetAfter is the silence after which a client is dropped; zero keeps
	// stale clients until they are forgotten through the API.
	ForgetAfter time.Duration
	// SupervisorStaleAfter is the silence after which a supervisor is stale.
	SupervisorStaleAfter time.Duration
	// SupervisorForgetAfter is the silence after which a supervisor is dropped.
	SupervisorForgetAfter time.Duration
	// HeartbeatInterval is announced to clients; zero means StaleAfter/3.
	HeartbeatInterval time.Duration
	// RelayTimeout bounds each relayed request.
	RelayTimeout time.Duration
	// KeepAlive is the period of the SSE keepalive comment, and of the
	// re-check of the OIDC session behind an open event stream or terminal
	// attach (session_watch.go).
	KeepAlive time.Duration
	// UI is the dashboard served at /; nil serves a placeholder page.
	UI fs.FS
	// Log receives server events; nil discards them.
	Log *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// AuthToken is the bearer token every gRPC call and /api/ request must
	// present (or, for HTTP, the session cookie derived from it). Empty with
	// AllowUnauthenticated unset refuses every call: the hub fails closed.
	AuthToken string
	// AllowUnauthenticated turns authentication off (--insecure-no-auth).
	// The WebSocket Origin guard still applies.
	AllowUnauthenticated bool
	// AllowedOrigins are extra http(s)://host[:port] origins (exact scheme and
	// host match) allowed credentialed CORS, cookie-authenticated changes and
	// terminal attach besides the hub's own host.
	AllowedOrigins []string
	// OIDC, when set, enables browser sign-in through an OpenID Connect
	// provider (oidc.go): the sign-in and callback routes, OIDC sessions held
	// to the role table (tiers.go) and session administration. nil serves no
	// OIDC route. It is ignored with AllowUnauthenticated.
	OIDC *oidcrp.Client
	// SessionPruneTicks drives the prune of ended OIDC sessions (tests); nil
	// ticks every SessionPruneInterval. It is unused without OIDC sign-in.
	SessionPruneTicks <-chan time.Time
	// SecurityPruneTicks drives the prune of terminal security records (tests);
	// nil ticks every SecurityPruneInterval.
	SecurityPruneTicks <-chan time.Time
	// Store is the hub store holding per-worker tokens; nil disables
	// per-worker credentials and the /api/v1/tokens routes (503).
	Store hubstore.Store
	// StrictWorkerAuth refuses the admin AuthToken as a worker credential on
	// gRPC Register/Connect (--strict-worker-auth); per-worker tokens only.
	StrictWorkerAuth bool
	// Dispatcher, when set, leases beads to worker-mode clients; the caller
	// runs it (hubdispatch.Dispatcher.Run). nil leaves every client standalone.
	Dispatcher *hubdispatch.Dispatcher
	// Watch, when set, routes beadless WatchJobs to watcher runners and
	// watch-capable workers (ServiceOptions.Watch); nil sends none.
	Watch WatchRouter
	// Incidents is the incident engine behind the incident action routes and
	// the runners list (hubsupervisor.IncidentEngine); nil answers the action
	// routes 503 and lists no runners. The incident reads need only Store.
	Incidents IncidentBackend
	// IncidentRetention sets how long the daily prune keeps resolved
	// incidents, check runs and terminal notifications; a zero field takes
	// the hubstore default.
	IncidentRetention hubstore.IncidentRetention
	// IncidentPruneTicks drives the prune of the incident ledger (tests); nil
	// ticks every IncidentPruneInterval.
	IncidentPruneTicks <-chan time.Time
	// Trackers opens a hub repository's tracker, for the repo list's tracker
	// health and the shared drains' progress and admission checks; nil
	// reports no tracker health and refuses drain admission (503).
	Trackers hubdispatch.TrackerFunc

	// The server-backed supervisor action backends (supervisor_actions.go).
	// Each is optional: a route whose backend is nil answers 503.

	// BeadWriters opens a hub repository's tracker for writes (bead create,
	// update, close); nil falls back to Trackers when its client also
	// implements BeadWriter (*doltbeads.Client does).
	BeadWriters BeadWriterFunc
	// PullRequests lists and merges a repository's pull requests (see
	// MirrorPullRequests).
	PullRequests PullRequests
	// Dependencies selects pending dependency-update pull requests for
	// GET /prs and GET /release-train. nil uses releasetrain.DefaultDepMatcher();
	// a non-nil pointer (including an empty matcher) is used as configured.
	Dependencies *releasetrain.DepMatcher
	// ReleaseTrainPRTimeout bounds the forge lookup of GET /release-train;
	// zero means 10 seconds.
	ReleaseTrainPRTimeout time.Duration
	// AcceptanceResolver resolves a repository's [acceptance] policy for the
	// epic merge gate of POST /prs/{number}/merge; nil applies the defaults
	// (mode "required", max_remediation_rounds 2).
	AcceptanceResolver AcceptanceResolverFunc
	// Closeout starts the deterministic archive, conflict-only merge, and push
	// pass for one pull request.
	Closeout CloseoutTrigger
	// Deployer runs trusted server-config deploy adapters
	// (*hubdeploy.Executor).
	Deployer Deployer
	// DeployCommitCheck verifies that a deploy's commit SHA is an ancestor of
	// the repository's default branch. When nil, deploy and deploy-approval
	// routes refuse 503 unavailable (fail closed).
	DeployCommitCheck func(ctx context.Context, repo hubstore.Repo, commit string) error
	// MaxBranchResets caps the ResetBranch relays per repository branch
	// (hub_reset_counters) that a supervisor may make; an admin may
	// override it. Zero means DefaultMaxBranchResets.
	MaxBranchResets int
	// NeverUnattended returns a repository's never_unattended guardrail
	// tokens; a bead carrying one needs an approved decision before bead
	// unblock clears it. nil gates only deploy beads.
	NeverUnattended func(repo hubstore.Repo) []string
	// ReleaseAllowNoChecks reports whether repo's trusted release policy
	// accepts a Release Please PR with no CI checks (allow_no_checks); nil
	// means false for every repository.
	ReleaseAllowNoChecks func(repo hubstore.Repo) bool
	// ReleasePipelineEnabled reports whether repo has [release_pipeline]
	// enabled. When nil or returning false for repo, the release pipeline has
	// no effect on merges, Release Please PRs, approvals or deploys, and
	// writing calls to the release-plan, qualification and promotion routes
	// are refused with 409; read routes remain available.
	ReleasePipelineEnabled func(repo hubstore.Repo) bool
	// ReleasePipelineRequireAttestation reports whether repo requires a
	// head_sha-pinned RC qualification attestation before merging a Release
	// Please PR when ReleasePipelineEnabled is true. When nil, defaults to
	// true for opted-in repositories.
	ReleasePipelineRequireAttestation func(repo hubstore.Repo) bool
	// OnReleaseSoakFailure, when set, is called when a Ring 1 promotion soak
	// reports failed so the host can run the trusted rollback adapter, file a
	// caused-by fix bead, and emit supervisor wakes without hubserver importing
	// hubsupervisor.
	OnReleaseSoakFailure ReleaseSoakFailureFunc
	// ApprovalDecided, when set, is called after a human decides a
	// server-held approval, to wake the server flow waiting on it.
	ApprovalDecided func(ctx context.Context, a hubstore.Approval)
	// OnSupervisorConnect, when set, is called (in its own goroutine) after a
	// supervisor attaches, e.g. to replay undelivered server wakes.
	OnSupervisorConnect func(ctx context.Context)
	// AlertWebhooks, when set, enables POST /api/v1/alerts/webhook/{source}
	// for Grafana Unified Alerting and Alertmanager push webhooks.
	AlertWebhooks AlertWebhookHandler
	// DevOps, when set, authenticates per-repo ingest credentials and
	// persists reports for POST /api/v1/repos/{repoId}/devops/ingest; nil
	// answers that route 503. The read routes (GET .../devops/summary,
	// series, regressions) read Store and answer 501 without one.
	DevOps DevOpsIngester
	// DefectWebhooks, when set, enables POST /api/v1/defects/ingest/{source}
	// for the configured defect webhook sources.
	DefectWebhooks DefectWebhookHandler
	// Defects is the server's escaped-defect flow behind the defect, soak,
	// retro, resume and rollback routes; nil answers them 501.
	Defects DefectsBackend
	// Budgets are the rolling 24h caps on governed supervisor actions
	// (hub_supervisor_budgets); nil means DefaultBudgets.
	Budgets *Budgets
	// Guardrails are the server's [guardrails]: never_unattended labels
	// refuse drain admission and auto-drained bead creation.
	Guardrails config.Guardrails
	// GuardrailsForRepo, when set, adds a repository's own guardrails.
	GuardrailsForRepo func(repo hubstore.Repo) config.Guardrails
	// SecurityWebhooks, when set, authenticates and routes push security
	// scanner webhooks delivered to POST /api/v1/security/ingest/{source}.
	SecurityWebhooks SecurityWebhookHandler
	// SecurityRotator, when set, executes server-side credential rotations
	// (*hubrotate.Executor) for POST /api/v1/repos/{repoId}/security/rotate
	// and approved security-rotate cards.
	SecurityRotator SecurityRotator
	// SecurityAuditor, when set, executes on-demand AppSec audits for
	// POST /api/v1/repos/{repoId}/security/audit.
	SecurityAuditor SecurityAuditor
	// Vault is the server-side Vault diagnostics and mechanical seeding backend
	// behind /api/v1/repos/{repoId}/vault/{status,probe,seed} and the
	// lease-fenced worker VaultProbe Connect handler; nil answers 503.
	Vault VaultService
	// RepoPreflightVault returns a repository's declarative Vault pre-flight
	// checks ([repos.<id>.deploy.preflight_vault]) merged additively into
	// POST /api/v1/repos/{repoId}/deploy; nil adds none.
	RepoPreflightVault func(repo hubstore.Repo) []hubdeploy.VaultPreflightSpec

	// Release control (supervisor-release-control design §6, §7, §10).

	// ReleaseControlEnabled reports whether repo's releases run under release
	// control ([repos.<id>.release_control] enabled). When nil or false the
	// release run write routes answer 409, merges and approvals apply no
	// plan authorization, and the release pipeline behaves as before.
	ReleaseControlEnabled func(repo hubstore.Repo) bool
	// ReleaseRuns is the release controller behind the release run write
	// routes; nil answers them 503.
	ReleaseRuns ReleaseRunController
	// ReleasePlans resolves the approved plan's merge authorization for the
	// merge and approval handlers (and, when it implements
	// ReleasePlanApprovalChecker, checks a plan before its approval); nil
	// authorizes nothing.
	ReleasePlans ReleasePlanSource
	// ReleaseOIDC verifies the GitHub Actions OIDC tokens of the release
	// step claim and result routes (the oidc auth tier), e.g. a *GitHubOIDC
	// over a *JWKSKeySet; nil answers those routes 503.
	ReleaseOIDC OIDCVerifier
	// ReleaseOperatorTargets resolves an operator target to its trusted
	// repository and workflow; nil (or an unknown target) refuses every
	// claim.
	ReleaseOperatorTargets func(target string) (ReleaseOperatorTarget, bool)
	// FleetGroup maps a host to its fleet host group; nil places every host
	// in DefaultFleetGroup.
	FleetGroup FleetGroupFunc
	// DeploysOnMerge reports whether merges to repo's default branch deploy
	// live (continuous-gitops, staged-monorepo, configured deploy adapter, or
	// named as another repository's release_control.rollout_repo). Nil means
	// false.
	DeploysOnMerge func(repo hubstore.Repo) bool
	// RolloutRepoFor returns the configured release_control.rollout_repo for a
	// release run's hubRepoID ("" when none), so an active rollout or soak in
	// one repository holds Renovate merges in its rollout repository.
	RolloutRepoFor func(hubRepoID string) string
}

// Server is the one-port hub: gRPC and HTTP on a single listener.
type Server struct {
	opts Options
	reg  *Registry
	svc  *Service
	grpc *grpc.Server
	mux  *http.ServeMux
	// routeWords is every literal path word of a registered route (api, v1,
	// repos, security, ...): the only path text an api.request target shows
	// for a path that matches no route.
	routeWords map[string]struct{}
	log        *slog.Logger
	auth       *authenticator
	// origins is AllowedOrigins normalized to scheme://host[:port] (origin.go).
	origins map[string]struct{}
	// releaseMergeMu serializes the claim step of a release-pr-merge approval
	// (in-flight re-check, ResolveApproval, row -> merging) across repos; it is
	// never held across forge I/O.
	releaseMergeMu sync.Mutex
	// releaseStateMu guards releaseStateLocks, which serializes per-repository
	// release-plan, soak-result, and release-train hold/window transitions so
	// concurrent writers cannot interleave stale snapshots.
	releaseStateMu    sync.Mutex
	releaseStateLocks map[string]*sync.Mutex
	// sessionsChanged wakes the streams watching OIDC sessions when this hub
	// revokes one (session_watch.go).
	sessionsChanged changeSignal
	// deployCardMu serializes the find-then-open of a deploy card that
	// supersedes a blanket-settled one, so concurrent refused retries open
	// one fresh card; it is held only across the store list and put.
	deployCardMu sync.Mutex
	// elevWG tracks asynchronous deploy-lease Vault elevations spawned from
	// approvalDecided; Serve drains it after srv.Shutdown.
	elevWG sync.WaitGroup
}

// waitElevations blocks until all asynchronous deploy-lease Vault elevations
// spawned by approvalDecided have completed. Used by unit tests.
func (s *Server) waitElevations() {
	s.elevWG.Wait()
}

// New builds a Server with an empty registry.
func New(opts Options) *Server {
	if opts.StaleAfter <= 0 {
		opts.StaleAfter = DefaultStaleAfter
	}
	if opts.SupervisorStaleAfter <= 0 {
		opts.SupervisorStaleAfter = DefaultSupervisorStaleAfter
	}
	if opts.SupervisorForgetAfter <= 0 {
		opts.SupervisorForgetAfter = DefaultSupervisorForgetAfter
	}
	if opts.RelayTimeout <= 0 {
		opts.RelayTimeout = DefaultRelayTimeout
	}
	if opts.KeepAlive <= 0 {
		opts.KeepAlive = DefaultKeepAlive
	}
	if opts.MinVersion == "" {
		opts.MinVersion = hubversion.Min()
	}
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if opts.MaxBranchResets <= 0 {
		opts.MaxBranchResets = DefaultMaxBranchResets
	}
	reg := NewRegistry(opts.StaleAfter, opts.ForgetAfter, opts.Now)
	reg.SetSupervisorTimeouts(opts.SupervisorStaleAfter, opts.SupervisorForgetAfter)
	var repoName func(context.Context, string) (string, error)
	if st := opts.Store; st != nil {
		repoName = func(ctx context.Context, hubRepoID string) (string, error) {
			repo, err := st.GetRepo(ctx, hubRepoID)
			return repo.RepoName, err
		}
	}
	svc := NewService(reg, opts.ServerVersion, ServiceOptions{
		HeartbeatInterval:   opts.HeartbeatInterval,
		StaleAfter:          opts.StaleAfter,
		MinVersion:          opts.MinVersion,
		Log:                 log,
		Dispatch:            opts.Dispatcher,
		RelayTimeout:        opts.RelayTimeout,
		RepoName:            repoName,
		OnSupervisorConnect: opts.OnSupervisorConnect,
		FleetGroup:          opts.FleetGroup,
		DeployAuthState:     deployAuthStateFunc(opts.Store, opts.Now),
		Watch:               opts.Watch,
	})
	auth := newAuthenticator(opts)
	gs := grpc.NewServer(
		grpc.ChainUnaryInterceptor(auth.unary),
		grpc.ChainStreamInterceptor(auth.stream),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	hubpb.RegisterHubServiceServer(gs, svc)
	s := &Server{
		opts: opts, reg: reg, svc: svc, grpc: gs, mux: http.NewServeMux(), routeWords: map[string]struct{}{}, log: log,
		auth: auth, origins: parseAllowedOrigins(opts.AllowedOrigins),
	}
	s.svc.opts.VaultHandler = s.handleWorkerVaultProbe
	s.routes()
	if ns, ok := opts.Store.(*NotifyStore); ok {
		ns.bind(reg.PublishHubChange)
	}
	return s
}

// PublishDrains publishes a `drains` event for hubRepoID: the
// hubcloseout.Publisher the server-side closeout runner reports through.
func (s *Server) PublishDrains(hubRepoID string) { s.reg.PublishHubChange(ChangeDrains, hubRepoID) }

// SendSupervisorWake pushes wake to the connected supervisors allowed to see
// its repository (Service.SendSupervisorWake): the WakeSink of the server
// flows.
func (s *Server) SendSupervisorWake(ctx context.Context, wake *hubpb.SupervisorWake) (int, error) {
	return s.svc.SendSupervisorWake(ctx, wake)
}

// SendSupervisorWakeForRepo pushes wake to the connected supervisors whose
// token allows repoName (Service.SendSupervisorWakeForRepo).
func (s *Server) SendSupervisorWakeForRepo(ctx context.Context, repoName string, wake *hubpb.SupervisorWake) (int, error) {
	return s.svc.SendSupervisorWakeForRepo(ctx, repoName, wake)
}

// Call sends req to clientID and waits for its Reply (Service.Call).
func (s *Server) Call(ctx context.Context, clientID string, req *hubpb.Request) (*hubpb.Reply, error) {
	return s.svc.Call(ctx, clientID, req)
}

// Registry is the server's client registry.
func (s *Server) Registry() *Registry { return s.reg }

// SupervisorEscalations is one managed supervisor's open escalations, as its
// last runtime push reported them.
type SupervisorEscalations struct {
	SupervisorID string
	Escalations  []*hubpb.SupervisorEscalation
}

// OpenEscalations lists the open escalations of every registered supervisor
// that has pushed a runtime state, in Registry.Supervisors order; a
// supervisor with none is left out.
func (s *Server) OpenEscalations() []SupervisorEscalations {
	var out []SupervisorEscalations
	for _, sv := range s.reg.Supervisors().GetSupervisors() {
		st, err := s.reg.SupervisorRuntime(sv.GetSupervisorId())
		if err != nil || len(st.GetEscalations()) == 0 {
			continue
		}
		out = append(out, SupervisorEscalations{SupervisorID: sv.GetSupervisorId(), Escalations: st.GetEscalations()})
	}
	return out
}

// SupervisorCall sends cmd to a managed supervisor and waits for its reply
// (Service.SupervisorCall).
func (s *Server) SupervisorCall(ctx context.Context, supervisorID string, cmd *hubpb.SupervisorCommand) (*hubpb.SupervisorReply, error) {
	return s.svc.SupervisorCall(ctx, supervisorID, cmd)
}

// Handler dispatches gRPC (HTTP/2 with an application/grpc content type) to
// the gRPC server (whose interceptors authenticate every call) and everything
// else to the HTTP mux behind the /api/ authentication guard. It never uses
// http.DefaultServeMux, so the /debug handlers grpc's tracing registers there
// are not served.
func (s *Server) Handler() http.Handler {
	api := s.corsHandler(s.requireAuth(s.mux))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			s.grpc.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}

// Serve serves l until ctx ends, then stops and returns nil. It speaks
// HTTP/1.1 and HTTP/2 without TLS (prior knowledge, as gRPC clients use).
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Handler:           s.Handler(),
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		// Requests share ctx so long-lived SSE and WebSocket handlers end on
		// shutdown instead of holding it open.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	// The sweep also publishes a sev1 whose check grace ran out, so it runs
	// at least a few times per grace.
	sweepEvery := max(min(s.opts.StaleAfter, s.opts.SupervisorStaleAfter, EscalationCheckGrace)/4, 50*time.Millisecond)
	go func() {
		t := time.NewTicker(sweepEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.reg.Sweep()
			}
		}
	}()
	var bg sync.WaitGroup
	// Background work stops with Serve, even when the listener fails first.
	bgCtx, stopBG := context.WithCancel(ctx)
	defer func() {
		stopBG()
		bg.Wait()
	}()
	if s.opts.OIDC != nil && !s.auth.disabled && s.opts.Store != nil {
		bg.Go(func() { s.pruneSessions(bgCtx) })
	}
	if s.opts.Store != nil {
		bg.Go(func() { s.pruneSecurityRecords(bgCtx) })
		bg.Go(func() { s.pruneIncidents(bgCtx) })
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(l) }()
	select {
	case err := <-errc:
		s.grpc.Stop()
		s.elevWG.Wait()
		return err
	case <-ctx.Done():
	}
	s.grpc.Stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
	}
	s.elevWG.Wait()
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// pruneSessions deletes the OIDC sessions that ended more than
// sessionPruneAfter ago, once at start and then on every tick, until ctx ends.
func (s *Server) pruneSessions(ctx context.Context) {
	ticks := s.opts.SessionPruneTicks
	if ticks == nil {
		t := time.NewTicker(SessionPruneInterval)
		defer t.Stop()
		ticks = t.C
	}
	for {
		n, err := s.opts.Store.PruneSessions(ctx, s.auth.now().Add(-sessionPruneAfter))
		switch {
		case err != nil && ctx.Err() == nil:
			s.log.Warn("ended OIDC sessions could not be pruned", "err", err)
		case n > 0:
			s.log.Debug("pruned ended OIDC sessions", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// pruneSecurityRecords deletes terminal security history older than
// securityPruneAfter, once at start and then on every tick, until ctx ends.
func (s *Server) pruneSecurityRecords(ctx context.Context) {
	ticks := s.opts.SecurityPruneTicks
	if ticks == nil {
		t := time.NewTicker(SecurityPruneInterval)
		defer t.Stop()
		ticks = t.C
	}
	for {
		n, err := s.opts.Store.PruneSecurityRecords(ctx, s.auth.now().UTC().Add(-securityPruneAfter))
		switch {
		case err != nil && ctx.Err() == nil:
			s.log.Warn("terminal security records could not be pruned", "err", err)
		case n > 0:
			s.log.Debug("pruned terminal security records", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// pruneIncidents applies the incident retention (resolved and suppressed
// incidents, old check runs, terminal notifications), once at start and then
// on every tick, until ctx ends.
func (s *Server) pruneIncidents(ctx context.Context) {
	ticks := s.opts.IncidentPruneTicks
	if ticks == nil {
		t := time.NewTicker(IncidentPruneInterval)
		defer t.Stop()
		ticks = t.C
	}
	for {
		res, err := s.opts.Store.PruneIncidents(ctx, s.auth.now().UTC(), s.opts.IncidentRetention)
		switch {
		case err != nil && ctx.Err() == nil:
			s.log.Warn("the incident ledger could not be pruned", "err", err)
		case res.Incidents+res.Checks+res.Notifications > 0:
			s.log.Debug("pruned the incident ledger", "incidents", res.Incidents, "checks", res.Checks, "notifications", res.Notifications)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// routeRecorder registers routes on the server's mux and records each literal
// path word of the pattern in routeWords.
type routeRecorder struct{ s *Server }

func (m routeRecorder) record(pattern string) {
	_, path, _ := strings.Cut(pattern, " ")
	for w := range strings.SplitSeq(path, "/") {
		if w != "" && !strings.HasPrefix(w, "{") {
			m.s.routeWords[w] = struct{}{}
		}
	}
}

func (m routeRecorder) Handle(pattern string, h http.Handler) {
	m.record(pattern)
	m.s.mux.Handle(pattern, h)
}

func (m routeRecorder) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	m.record(pattern)
	m.s.mux.HandleFunc(pattern, h)
}
func (s *Server) routes() {
	m := routeRecorder{s}
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	m.HandleFunc("POST /api/v1/auth/session", s.handleSessionCreate)
	m.HandleFunc("DELETE /api/v1/auth/session", s.handleSessionDelete)
	m.HandleFunc("GET /api/v1/auth/methods", s.handleAuthMethods)
	if s.opts.OIDC != nil && !s.auth.disabled {
		// OIDC sign-in and session administration (oidc.go); with no OIDC
		// configuration none of them is served.
		m.HandleFunc("GET /api/v1/auth/oidc/login", s.handleOIDCLogin)
		m.HandleFunc("GET /api/v1/auth/oidc/callback", s.handleOIDCCallback)
		m.HandleFunc("GET /api/v1/sessions", s.handleSessionList)
		m.HandleFunc("POST /api/v1/sessions/revoke", s.handleSessionRevoke)
	}
	m.HandleFunc("GET /api/v1/hub", s.handleHub)
	m.HandleFunc("GET /api/v1/clients", s.handleClients)
	m.HandleFunc("GET /api/v1/clients/{clientId}/state", s.handleState)
	m.HandleFunc("DELETE /api/v1/clients/{clientId}", s.handleForget)
	m.HandleFunc("POST /api/v1/supervisors/heartbeat", s.handleSupervisorHeartbeat)
	m.HandleFunc("GET /api/v1/supervisors", s.handleSupervisors)
	m.HandleFunc("DELETE /api/v1/supervisors/{supervisorId}", s.handleSupervisorDelete)
	m.HandleFunc("GET /api/v1/supervisors/{supervisorId}/runtime", s.handleSupervisorRuntime)
	m.HandleFunc("GET /api/v1/supervisors/{supervisorId}/events", s.handleSupervisorEvents)
	m.HandleFunc("POST /api/v1/supervisors/{supervisorId}/messages", s.handleSupervisorMessage)
	m.HandleFunc("POST /api/v1/supervisors/{supervisorId}/approvals/{approvalId}", s.handleSupervisorApproval)
	m.HandleFunc("POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/resolve", s.handleSupervisorEscalationResolve)
	m.HandleFunc("POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/answer", s.handleSupervisorEscalationAnswer)
	m.HandleFunc("POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/park", s.handleSupervisorEscalationPark)
	m.HandleFunc("POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/unpark", s.handleSupervisorEscalationUnpark)
	m.HandleFunc("POST /api/v1/supervisors/{supervisorId}/control", s.handleSupervisorControl)
	m.HandleFunc("GET /api/v1/tokens", s.handleTokenList)
	m.HandleFunc("POST /api/v1/tokens", s.handleTokenMint)
	m.HandleFunc("DELETE /api/v1/tokens/{tokenId}", s.handleTokenRevoke)
	m.HandleFunc("GET /api/v1/repos", s.handleHubRepoList)
	m.HandleFunc("GET /api/v1/repos/{repoId}/drains", s.handleHubDrainList)
	m.HandleFunc("POST /api/v1/repos/{repoId}/drains", s.handleHubDrainAdd)
	m.HandleFunc("DELETE /api/v1/repos/{repoId}/drains/{beadId}", s.handleHubDrainRemove)
	m.HandleFunc("POST /api/v1/repos/{repoId}/drains/{beadId}/allow", s.handleHubDrainAllow)
	m.HandleFunc("GET /api/v1/leases", s.handleLeaseList)
	m.HandleFunc("POST /api/v1/leases/{leaseId}/abort", s.handleLeaseAbort)
	m.HandleFunc("GET /api/v1/repos/{repoId}/beads", s.handleBeadList)
	m.HandleFunc("POST /api/v1/repos/{repoId}/beads", s.handleBeadCreate)
	m.HandleFunc("GET /api/v1/repos/{repoId}/beads/{beadId}", s.handleBeadShow)
	m.HandleFunc("PATCH /api/v1/repos/{repoId}/beads/{beadId}", s.handleBeadUpdate)
	m.HandleFunc("POST /api/v1/repos/{repoId}/beads/{beadId}/close", s.handleBeadClose)
	m.HandleFunc("POST /api/v1/repos/{repoId}/beads/{beadId}/unblock", s.handleBeadUnblock)
	m.HandleFunc("GET /api/v1/repos/{repoId}/prs", s.handlePRList)
	m.HandleFunc("POST /api/v1/repos/{repoId}/prs/{number}/merge", s.handlePRMerge)
	m.HandleFunc("POST /api/v1/repos/{repoId}/prs/{number}/closeout", s.handlePRCloseout)
	m.HandleFunc("POST /api/v1/repos/{repoId}/prs/{number}/update-branch", s.handlePRUpdateBranch)
	m.HandleFunc("POST /api/v1/repos/{repoId}/prs/{number}/ready", s.handlePRReady)
	m.HandleFunc("POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive", s.handleEpicAcceptanceWaive)
	m.HandleFunc("GET /api/v1/repos/{repoId}/release-train", s.handleReleaseTrain)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-train/open", s.handleReleaseTrainOpen)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-train/holds", s.handleReleaseTrainHolds)
	m.HandleFunc("GET /api/v1/repos/{repoId}/release-plans", s.handleReleasePlanList)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-plans", s.handleReleasePlanCreate)
	m.HandleFunc("GET /api/v1/repos/{repoId}/release-plans/{planId}", s.handleReleasePlanGet)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-plans/{planId}/promote", s.handleReleasePlanPromote)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze", s.handleReleasePlanFreeze)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze", s.handleReleasePlanUnfreeze)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-plans/{planId}/control", s.handleReleaseRunAttach)
	m.HandleFunc("GET /api/v1/repos/{repoId}/release-qualifications", s.handleReleaseQualificationList)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-qualifications", s.handleReleaseQualificationRecord)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive", s.handleReleaseQualificationWaive)
	m.HandleFunc("GET /api/v1/repos/{repoId}/release-promotions", s.handleReleasePromotionList)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result", s.handleReleasePromotionSoakResult)
	m.HandleFunc("GET /api/v1/repos/{repoId}/release-runs", s.handleReleaseRunList)
	m.HandleFunc("GET /api/v1/repos/{repoId}/release-runs/{runId}", s.handleReleaseRunGet)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-runs/{runId}/reviews", s.handleReleaseRunReview)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-runs/{runId}/soak", s.handleReleaseRunSoak)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-runs/{runId}/resume", s.handleReleaseRunResume)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-runs/{runId}/rerun-failed-jobs", s.handleReleaseRunRerunFailedJobs)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-runs/{runId}/cancel", s.handleReleaseRunCancel)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-runs/{runId}/unfreeze", s.handleReleaseRunUnfreeze)
	m.HandleFunc("POST /api/v1/repos/{repoId}/release-runs/{runId}/steps/{stepId}/confirm", s.handleReleaseRunConfirm)
	m.HandleFunc("POST /api/v1/release-steps/{stepId}/claim", s.handleReleaseStepClaim)
	m.HandleFunc("POST /api/v1/release-steps/{stepId}/result", s.handleReleaseStepResult)
	m.HandleFunc("GET /api/v1/repos/{repoId}/release-owner", s.handleReleaseOwnerGet)
	m.HandleFunc("PUT /api/v1/repos/{repoId}/release-owner", s.handleReleaseOwnerPut)
	m.HandleFunc("DELETE /api/v1/repos/{repoId}/release-owner", s.handleReleaseOwnerDelete)
	m.HandleFunc("POST /api/v1/repos/{repoId}/deploy", s.handleDeploy)
	m.HandleFunc("GET /api/v1/repos/{repoId}/deploy-auth", s.handleDeployAuthGet)
	m.HandleFunc("PUT /api/v1/repos/{repoId}/deploy-auth", s.handleDeployAuthPut)
	m.HandleFunc("DELETE /api/v1/repos/{repoId}/deploy-auth", s.handleDeployAuthDelete)
	m.HandleFunc("POST /api/v1/repos/{repoId}/devops/ingest", s.handleDevOpsIngest)
	m.HandleFunc("GET /api/v1/repos/{repoId}/devops/summary", s.handleDevOpsSummary)
	m.HandleFunc("GET /api/v1/repos/{repoId}/devops/series", s.handleDevOpsSeries)
	m.HandleFunc("GET /api/v1/repos/{repoId}/devops/regressions", s.handleDevOpsRegressions)
	m.HandleFunc("GET /api/v1/approvals", s.handleApprovalList)
	m.HandleFunc("POST /api/v1/approvals/{approvalId}/decide", s.handleApprovalDecide)
	m.HandleFunc("GET /api/v1/release-prs", s.handleReleasePRList)
	m.HandleFunc("GET /api/v1/audit", s.handleAuditList)
	m.HandleFunc("GET /api/v1/repos/{repoId}/defects", s.handleDefectList)
	m.HandleFunc("POST /api/v1/repos/{repoId}/defects/resume", s.handleDefectResume)
	m.HandleFunc("GET /api/v1/repos/{repoId}/defects/{defectId}", s.handleDefectGet)
	m.HandleFunc("POST /api/v1/repos/{repoId}/defects/{defectId}/retro", s.handleDefectRetro)
	m.HandleFunc("GET /api/v1/repos/{repoId}/soaks", s.handleSoakList)
	m.HandleFunc("POST /api/v1/repos/{repoId}/rollback", s.handleRollback)
	m.HandleFunc("GET /api/v1/repos/{repoId}/incidents", s.handleIncidentList)
	m.HandleFunc("GET /api/v1/repos/{repoId}/incidents/{incidentId}", s.handleIncidentGet)
	m.HandleFunc("POST /api/v1/repos/{repoId}/incidents/{incidentId}/resolve", s.handleIncidentResolve)
	m.HandleFunc("POST /api/v1/repos/{repoId}/incidents/{incidentId}/suppress", s.handleIncidentSuppress)
	m.HandleFunc("POST /api/v1/repos/{repoId}/incidents/{incidentId}/remediate", s.handleIncidentRemediate)
	m.HandleFunc("GET /api/v1/repos/{repoId}/watcher/checks", s.handleWatcherChecks)
	m.HandleFunc("POST /api/v1/repos/{repoId}/watcher/run-check", s.handleWatcherRunCheck)
	m.HandleFunc("GET /api/v1/watcher/runners", s.handleWatcherRunners)
	if s.opts.DefectWebhooks != nil {
		m.HandleFunc("POST /api/v1/defects/ingest/{source}", s.handleDefectIngest)
	}
	if s.opts.AlertWebhooks != nil {
		m.HandleFunc("POST /api/v1/alerts/webhook/{source}", s.handleAlertWebhook)
	}
	m.HandleFunc("POST /api/v1/security/ingest/{source}", s.handleSecurityIngest)
	m.HandleFunc("GET /api/v1/repos/{repoId}/security/summary", s.handleSecuritySummary)
	m.HandleFunc("GET /api/v1/repos/{repoId}/security/findings", s.handleSecurityFindings)
	m.HandleFunc("GET /api/v1/repos/{repoId}/security/findings/{findingId}", s.handleSecurityFindingGet)
	m.HandleFunc("GET /api/v1/repos/{repoId}/security/rotations", s.handleSecurityRotations)
	m.HandleFunc("POST /api/v1/repos/{repoId}/security/rotate", s.handleSecurityRotate)
	m.HandleFunc("POST /api/v1/repos/{repoId}/security/audit", s.handleSecurityAudit)
	m.HandleFunc("GET /api/v1/repos/{repoId}/vault/status", s.handleVaultStatus)
	m.HandleFunc("POST /api/v1/repos/{repoId}/vault/probe", s.handleVaultProbe)
	m.HandleFunc("POST /api/v1/repos/{repoId}/vault/seed", s.handleVaultSeed)
	m.HandleFunc("GET /api/v1/events", s.handleEvents)
	m.HandleFunc("GET /api/v1/clients/{clientId}/backlog", s.handleBacklog)
	m.HandleFunc("GET /api/v1/clients/{clientId}/benchmarks", s.handleBenchList)
	m.HandleFunc("GET /api/v1/clients/{clientId}/benchmarks/runs/{runId}", s.handleBenchRun)
	m.HandleFunc("GET /api/v1/clients/{clientId}/benchmarks/compare", s.handleBenchCompare)
	m.HandleFunc("POST /api/v1/clients/{clientId}/answers", s.handleAnswer)
	m.HandleFunc("POST /api/v1/clients/{clientId}/research", s.handleResearch)
	m.HandleFunc("POST /api/v1/clients/{clientId}/clear-exhausted", s.handleClearExhausted)
	m.HandleFunc("POST /api/v1/clients/{clientId}/drain-add", s.handleDrainAdd)
	m.HandleFunc("POST /api/v1/clients/{clientId}/kill-pane", s.handleKillPane)
	m.HandleFunc("POST /api/v1/clients/{clientId}/reset-branch", s.handleResetBranch)
	m.HandleFunc("GET /api/v1/clients/{clientId}/pane-digests", s.handlePaneDigests)
	m.HandleFunc("GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail", s.handlePaneTail)
	m.HandleFunc("GET /api/v1/clients/{clientId}/runs/{runId}/events", s.handleRunEvents)
	m.HandleFunc("GET /api/v1/clients/{clientId}/terminals", s.handleTerminalList)
	m.HandleFunc("POST /api/v1/clients/{clientId}/terminals", s.handleTerminalStart)
	m.HandleFunc("POST /api/v1/clients/{clientId}/terminals/kill", s.handleTerminalKill)
	m.HandleFunc("POST /api/v1/clients/{clientId}/terminals/remove", s.handleTerminalRemove)
	m.HandleFunc("GET /api/v1/clients/{clientId}/terminals/attach", s.handleAttach)
	m.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "bad-request", "unknown API route")
	})
	m.Handle("/", s.uiHandler())
}

// placeholderUI is served when no dashboard bundle is configured.
const placeholderUI = `<!doctype html>
<html><head><meta charset="utf-8"><title>lotan-server</title></head>
<body><h1>lotan-server</h1>
<p>No dashboard bundle is configured (lotan-server serve --ui-dir).
The JSON API is under <a href="/api/v1/clients">/api/v1/</a>.</p></body></html>
`

// staticAssetExts are file extensions (lowercase, with dot) that mark a
// request as a static asset. A missing asset gets a 404; any other missing
// path falls back to index.html, so dotted SPA routes such as FQDN supervisor
// IDs or dotted bead IDs still load.
var staticAssetExts = map[string]bool{
	".js": true, ".mjs": true, ".css": true, ".map": true, ".svg": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".ico": true, ".woff": true, ".woff2": true, ".ttf": true, ".eot": true,
	".json": true, ".webmanifest": true, ".xml": true, ".txt": true,
	".wasm": true, ".html": true,
}

// isStaticAssetPath reports whether a missing UI path is a static asset
// request: anything under assets/ or with a known static-asset extension.
func isStaticAssetPath(name string) bool {
	return strings.HasPrefix(name, "assets/") || staticAssetExts[strings.ToLower(path.Ext(name))]
}

// uiHandler serves the dashboard: / is index.html (no-cache), an existing
// file is served as is (assets/ get immutable caching), a missing static
// asset (see isStaticAssetPath) returns 404, and any other missing path falls
// back to index.html so the single-page app can route it.
func (s *Server) uiHandler() http.Handler {
	ui := s.opts.UI
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if ui == nil {
			if name != "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = io.WriteString(w, placeholderUI)
			return
		}
		if name != "" && name != "index.html" {
			if st, err := fs.Stat(ui, name); err == nil && !st.IsDir() {
				if strings.HasPrefix(name, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				http.ServeFileFS(w, r, ui, name)
				return
			}
			if isStaticAssetPath(name) {
				http.NotFound(w, r)
				return
			}
		}
		index, err := fs.ReadFile(ui, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
}

var jsonOut = protojson.MarshalOptions{EmitUnpopulated: true}

func writeProto(w http.ResponseWriter, status int, m proto.Message) {
	b, err := jsonOut.Marshal(m)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{code, message})
}

// errorFor maps a registry or relay error to an HTTP status and error code.
func errorFor(err error) (status int, code, message string) {
	var re *ReplyErr
	switch {
	case errors.Is(err, ErrClientNotFound):
		return http.StatusNotFound, "client-not-found", err.Error()
	case errors.Is(err, ErrSupervisorNotFound):
		return http.StatusNotFound, "supervisor-not-found", err.Error()
	case errors.Is(err, ErrSupervisorNoState):
		return http.StatusNotFound, "no-state", err.Error()
	case errors.Is(err, ErrSupervisorOffline):
		return http.StatusConflict, "supervisor-offline", err.Error()
	case errors.Is(err, ErrNoState):
		return http.StatusNotFound, "no-state", err.Error()
	case errors.Is(err, ErrClientLive):
		return http.StatusConflict, "client-live", err.Error()
	case errors.Is(err, ErrClientTimeout), errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "client-timeout", ErrClientTimeout.Error()
	case errors.Is(err, errUnexpectedReply):
		return http.StatusInternalServerError, "internal", err.Error()
	case errors.As(err, &re):
		switch re.Code {
		case hubpb.ErrorCode_ERROR_CODE_INVALID:
			return http.StatusBadRequest, "bad-request", re.Message
		case hubpb.ErrorCode_ERROR_CODE_NOT_FOUND:
			return http.StatusNotFound, "not-found", re.Message
		case hubpb.ErrorCode_ERROR_CODE_REFUSED:
			return http.StatusConflict, "refused", re.Message
		case hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED:
			return http.StatusNotImplemented, "unsupported", re.Message
		case hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE:
			return http.StatusServiceUnavailable, "unavailable", re.Message
		default:
			return http.StatusInternalServerError, "internal", re.Message
		}
	}
	return http.StatusConflict, "client-offline", err.Error()
}

func writeErr(w http.ResponseWriter, err error) {
	status, code, message := errorFor(err)
	writeError(w, status, code, message)
}

// decodeBody reads a protojson body of at most 1 MiB into m; on failure it
// writes the error response and returns false.
func decodeBody(w http.ResponseWriter, r *http.Request, m proto.Message) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", "request body over 1 MiB")
			return false
		}
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return false
	}
	if err := protojson.Unmarshal(b, m); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// decodeOptionalBody is decodeBody, except an empty or whitespace-only body
// leaves m untouched and succeeds.
func decodeOptionalBody(w http.ResponseWriter, r *http.Request, m proto.Message) bool {
	if r.Body == nil {
		return true
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", "request body over 1 MiB")
			return false
		}
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return false
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return true
	}
	if err := protojson.Unmarshal(b, m); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// relay sends req to clientID bounded by RelayTimeout and returns the reply,
// or writes the error response and returns nil.
func (s *Server) relay(w http.ResponseWriter, r *http.Request, req *hubpb.Request) *hubpb.Reply {
	ctx, cancel := context.WithTimeout(r.Context(), s.opts.RelayTimeout)
	defer cancel()
	reply, err := s.svc.Call(ctx, r.PathValue("clientId"), req)
	if err != nil {
		writeErr(w, err)
		return nil
	}
	return reply
}
