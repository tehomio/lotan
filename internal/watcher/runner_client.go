package watcher

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubversion"
)

const (
	// ModeWatcherRunner is the HubService.Register mode for dedicated
	// beadless watcher runners.
	ModeWatcherRunner = "watcher-runner"

	defaultRunnerMaxConcurrent = 4
	maxRunnerMaxConcurrent     = 64
	defaultRunnerHeartbeat     = 10 * time.Second
	minRunnerHeartbeat         = 100 * time.Millisecond
	defaultRunnerRegisterWait  = 10 * time.Second
	defaultRunnerBackoffMin    = time.Second
	defaultRunnerBackoffMax    = time.Minute
	defaultRunnerJobTimeout    = 45 * time.Second
)

// RunnerClientOptions configures a gRPC Watcher RunnerClient.
type RunnerClientOptions struct {
	// Address is the hub gRPC address (host:port, http://host:port, or https://host:port).
	Address string
	// RepoName is the repository (e.g. "owner/repo") this runner serves. Required.
	RepoName string
	// RepoKey is the client identity key; defaults to RepoName.
	RepoKey string
	// Host is the runner host label; defaults to os.Hostname().
	Host string
	// ClientVersion is reported during Register; defaults to hubversion.Min().
	ClientVersion string
	// Tags advertised in WatchRunnerCapabilities.
	Tags []string
	// MaxConcurrent bounds concurrent WatchJobs (1..64; defaults to 4).
	MaxConcurrent int32
	// Registry holds the plugins this runner can execute. Required.
	Registry *Registry
	// Secrets resolves logical secret_ref names locally on the runner.
	Secrets SecretResolver
	// Token returns the bearer token on every RPC call so rotated token files
	// take effect without restarting the runner.
	Token func() string
	// Log receives structured operational logs; defaults to discard.
	Log *slog.Logger
	// OnConnected is called after each successful Connect Hello handshake.
	OnConnected func(clientID, sessionID string)
	// BackoffMin and BackoffMax bound reconnect backoff (defaults 1s / 60s).
	BackoffMin time.Duration
	BackoffMax time.Duration
	// HeartbeatInterval overrides the hub-announced heartbeat interval when > 0.
	HeartbeatInterval time.Duration
	// DialOptions are appended to the gRPC dial options (e.g. custom dialers in tests).
	DialOptions []grpc.DialOption
}

// RunnerClient connects to lotan-server over HubService.Register + Connect as
// mode = "watcher-runner", maintains heartbeats and automatic reconnects, and
// executes dispatched WatchJobs using local plugins and SecretResolver.
type RunnerClient struct {
	opts   RunnerClientOptions
	log    *slog.Logger
	caps   *hubpb.WatchRunnerCapabilities
	target string
	useTLS bool
}

// NewRunnerClient validates opts and constructs a RunnerClient.
func NewRunnerClient(opts RunnerClientOptions) (*RunnerClient, error) {
	if strings.TrimSpace(opts.Address) == "" {
		return nil, errors.New("watcher: runner hub address is required")
	}
	target, useTLS, err := parseRunnerHubAddress(opts.Address)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.RepoName) == "" {
		return nil, errors.New("watcher: runner repo_name is required")
	}
	if opts.Registry == nil {
		return nil, errors.New("watcher: runner plugin registry is required")
	}
	if strings.TrimSpace(opts.RepoKey) == "" {
		opts.RepoKey = strings.TrimSpace(opts.RepoName)
	}
	if strings.TrimSpace(opts.Host) == "" {
		h, err := os.Hostname()
		if err != nil || strings.TrimSpace(h) == "" {
			h = "watcher-runner"
		}
		opts.Host = h
	}
	if strings.TrimSpace(opts.ClientVersion) == "" {
		opts.ClientVersion = hubversion.Min()
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = defaultRunnerMaxConcurrent
	}
	if opts.MaxConcurrent > maxRunnerMaxConcurrent {
		opts.MaxConcurrent = maxRunnerMaxConcurrent
	}
	if opts.BackoffMin <= 0 {
		opts.BackoffMin = defaultRunnerBackoffMin
	}
	if opts.BackoffMax <= 0 {
		opts.BackoffMax = defaultRunnerBackoffMax
	}
	if opts.BackoffMax < opts.BackoffMin {
		opts.BackoffMax = opts.BackoffMin
	}
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	tags := make([]string, 0, len(opts.Tags))
	for _, t := range opts.Tags {
		t = strings.TrimSpace(t)
		if t != "" {
			tags = append(tags, t)
		}
	}
	slices.Sort(tags)
	tags = slices.Compact(tags)

	caps := &hubpb.WatchRunnerCapabilities{
		Plugins:       opts.Registry.PluginNames(),
		Tags:          tags,
		MaxConcurrent: opts.MaxConcurrent,
		Os:            runtime.GOOS,
		Arch:          runtime.GOARCH,
	}

	return &RunnerClient{
		opts:   opts,
		log:    log,
		caps:   caps,
		target: target,
		useTLS: useTLS,
	}, nil
}

// Capabilities returns a copy of the runner's advertised capabilities.
func (r *RunnerClient) Capabilities() *hubpb.WatchRunnerCapabilities {
	return &hubpb.WatchRunnerCapabilities{
		Plugins:       slices.Clone(r.caps.GetPlugins()),
		Tags:          slices.Clone(r.caps.GetTags()),
		MaxConcurrent: r.caps.GetMaxConcurrent(),
		Os:            r.caps.GetOs(),
		Arch:          r.caps.GetArch(),
	}
}

// Run keeps the watcher runner registered and connected to the hub until ctx
// is canceled, automatically reconnecting with exponential backoff across hub
// restarts or transient network errors.
func (r *RunnerClient) Run(ctx context.Context) error {
	target, useTLS := r.target, r.useTLS
	creds := insecure.NewCredentials()
	if useTLS {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	dialOpts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithPerRPCCredentials(runnerBearerCreds{token: r.opts.Token}),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  r.opts.BackoffMin,
				Multiplier: 1.6,
				Jitter:     0.2,
				MaxDelay:   min(r.opts.BackoffMax, 10*time.Second),
			},
			MinConnectTimeout: 5 * time.Second,
		}),
	}
	if config.IsLoopbackAddress(target) {
		dialOpts = append(dialOpts, grpc.WithNoProxy())
	}
	dialOpts = append(dialOpts, r.opts.DialOptions...)

	cc, err := grpc.NewClient(target, dialOpts...)
	if err != nil {
		return fmt.Errorf("watcher: dial hub %q: %w", target, err)
	}
	defer func() { _ = cc.Close() }()

	hub := hubpb.NewHubServiceClient(cc)
	r.loop(ctx, hub)
	return nil
}

func (r *RunnerClient) loop(ctx context.Context, hub hubpb.HubServiceClient) {
	wait := r.opts.BackoffMin
	for ctx.Err() == nil {
		rctx, cancel := context.WithTimeout(ctx, defaultRunnerRegisterWait)
		reg, err := hub.Register(rctx, &hubpb.RegisterRequest{
			RepoKey:           r.opts.RepoKey,
			RepoName:          r.opts.RepoName,
			Host:              r.opts.Host,
			ClientVersion:     r.opts.ClientVersion,
			Mode:              ModeWatcherRunner,
			WatchCapabilities: r.Capabilities(),
		})
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.log.Warn("watcher runner register failed; retrying",
				"code", status.Code(err).String(),
				"err", ScrubError(err, KnownSecretsFrom(r.opts.Secrets)...),
			)
			runnerSleep(ctx, runnerJitter(wait))
			wait = min(2*wait, r.opts.BackoffMax)
			continue
		}

		wait = r.opts.BackoffMin
		if err := r.session(ctx, hub, reg); err != nil && ctx.Err() == nil {
			if status.Code(err) != codes.Canceled {
				r.log.Warn("watcher runner stream ended; reconnecting",
					"client_id", reg.GetClientId(),
					"err", ScrubError(err, KnownSecretsFrom(r.opts.Secrets)...),
				)
			}
		}
		if ctx.Err() != nil {
			return
		}
		runnerSleep(ctx, runnerJitter(r.opts.BackoffMin))
	}
}

type runnerSession struct {
	r      *RunnerClient
	stream grpc.BidiStreamingClient[hubpb.ConnectRequest, hubpb.ConnectResponse]
	cancel context.CancelFunc

	sendMu sync.Mutex

	mu         sync.Mutex
	activeJobs map[string]context.CancelFunc
}

func (s *runnerSession) send(msg *hubpb.ConnectRequest) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if err := s.stream.Send(msg); err != nil {
		s.cancel()
		return err
	}
	return nil
}

func (s *runnerSession) sendCapacity() {
	s.mu.Lock()
	activeIDs := make([]string, 0, len(s.activeJobs))
	for id := range s.activeJobs {
		activeIDs = append(activeIDs, id)
	}
	slices.Sort(activeIDs)
	free := max(s.r.opts.MaxConcurrent-int32(len(activeIDs)), 0)
	s.mu.Unlock()

	_ = s.send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_WatchRunnerCapacity{
			WatchRunnerCapacity: &hubpb.WatchRunnerCapacity{
				FreeSlots:    free,
				ActiveJobIds: activeIDs,
				Capabilities: s.r.Capabilities(),
			},
		},
	})
}

func (s *runnerSession) heartbeatLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.send(&hubpb.ConnectRequest{
				Body: &hubpb.ConnectRequest_Heartbeat{
					Heartbeat: &hubpb.Heartbeat{},
				},
			}); err != nil {
				return
			}
		}
	}
}

func (s *runnerSession) cancelAllJobs() {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.activeJobs))
	for _, c := range s.activeJobs {
		cancels = append(cancels, c)
	}
	clear(s.activeJobs)
	s.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func (r *RunnerClient) session(ctx context.Context, hub hubpb.HubServiceClient, reg *hubpb.RegisterResponse) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := hub.Connect(sctx)
	if err != nil {
		return err
	}
	s := &runnerSession{
		r:          r,
		stream:     stream,
		cancel:     cancel,
		activeJobs: make(map[string]context.CancelFunc),
	}
	defer s.cancelAllJobs()

	if err := s.send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_Hello{
			Hello: &hubpb.Hello{
				ClientId:  reg.GetClientId(),
				SessionId: reg.GetSessionId(),
			},
		},
	}); err != nil {
		return err
	}

	hbInterval := r.opts.HeartbeatInterval
	if hbInterval <= 0 {
		if parsed, parseErr := time.ParseDuration(reg.GetHeartbeatInterval()); parseErr == nil && parsed > 0 {
			hbInterval = parsed
		} else {
			hbInterval = defaultRunnerHeartbeat
		}
	}
	if hbInterval < minRunnerHeartbeat {
		hbInterval = minRunnerHeartbeat
	}

	go s.heartbeatLoop(sctx, hbInterval)
	s.sendCapacity()

	if r.opts.OnConnected != nil {
		r.opts.OnConnected(reg.GetClientId(), reg.GetSessionId())
	}

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		resp, err := stream.Recv()
		if err != nil {
			cancel()
			return err
		}
		switch body := resp.GetBody().(type) {
		case *hubpb.ConnectResponse_DispatchWatchJob:
			s.handleDispatch(sctx, &wg, body.DispatchWatchJob)
		case *hubpb.ConnectResponse_AbortWatchJob:
			s.handleAbort(body.AbortWatchJob)
		}
	}
}

func (s *runnerSession) handleDispatch(ctx context.Context, wg *sync.WaitGroup, job *hubpb.WatchJob) {
	if job == nil || strings.TrimSpace(job.GetJobId()) == "" {
		return
	}
	jobID := job.GetJobId()

	s.mu.Lock()
	if _, dup := s.activeJobs[jobID]; dup {
		s.mu.Unlock()
		_ = s.send(&hubpb.ConnectRequest{
			Body: &hubpb.ConnectRequest_WatchJobAck{
				WatchJobAck: &hubpb.WatchJobAck{
					JobId:    jobID,
					Attempt:  job.GetAttempt(),
					Accepted: false,
					Reason:   "job already active on runner",
				},
			},
		})
		return
	}
	if int32(len(s.activeJobs)) >= s.r.opts.MaxConcurrent {
		s.mu.Unlock()
		_ = s.send(&hubpb.ConnectRequest{
			Body: &hubpb.ConnectRequest_WatchJobAck{
				WatchJobAck: &hubpb.WatchJobAck{
					JobId:    jobID,
					Attempt:  job.GetAttempt(),
					Accepted: false,
					Reason:   "runner at max concurrency",
				},
			},
		})
		return
	}
	jctx, jcancel := context.WithCancel(ctx)
	s.activeJobs[jobID] = jcancel
	s.mu.Unlock()

	if err := s.send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_WatchJobAck{
			WatchJobAck: &hubpb.WatchJobAck{
				JobId:    jobID,
				Attempt:  job.GetAttempt(),
				Accepted: true,
			},
		},
	}); err != nil {
		s.mu.Lock()
		delete(s.activeJobs, jobID)
		s.mu.Unlock()
		jcancel()
		return
	}
	s.sendCapacity()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer jcancel()
		defer func() {
			s.mu.Lock()
			delete(s.activeJobs, jobID)
			s.mu.Unlock()
			s.sendCapacity()
		}()

		result := s.r.ExecuteWatchJob(jctx, job)
		_ = s.send(&hubpb.ConnectRequest{
			Body: &hubpb.ConnectRequest_WatchJobResult{
				WatchJobResult: result,
			},
		})
	}()
}

func (s *runnerSession) handleAbort(abort *hubpb.AbortWatchJob) {
	if abort == nil {
		return
	}
	s.mu.Lock()
	cancel, ok := s.activeJobs[abort.GetJobId()]
	s.mu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

// ExecuteWatchJob runs one WatchJob locally against the runner's Registry and
// SecretResolver, returning a scrubbed, size-bounded WatchJobResult.
func (r *RunnerClient) ExecuteWatchJob(ctx context.Context, job *hubpb.WatchJob) *hubpb.WatchJobResult {
	started := time.Now()
	res := &hubpb.WatchJobResult{
		JobId:   job.GetJobId(),
		Attempt: job.GetAttempt(),
	}
	finalize := func() *hubpb.WatchJobResult {
		secrets := KnownSecretsFrom(r.opts.Secrets)
		res.Summary = ScrubSummary(res.Summary, secrets...)
		res.Error = ScrubSummary(res.Error, secrets...)
		res.SilenceReason = ScrubSummary(res.SilenceReason, secrets...)
		if strings.TrimSpace(res.EvidenceJson) == "" {
			res.EvidenceJson = "{}"
		} else {
			ev, trunc := ScrubEvidence(res.EvidenceJson, secrets...)
			res.EvidenceJson = ev
			if trunc {
				res.Truncated = true
			}
		}
		res.DurationMs = int32(time.Since(started).Milliseconds())
		res.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		return res
	}

	spec, err := DecodeJobSpec(job.GetSpecJson())
	if err != nil {
		res.Status = string(StatusRefused)
		res.Error = err.Error()
		res.Summary = "invalid job spec"
		return finalize()
	}

	jctx, cancel := jobTimeoutContext(ctx, job.GetTimeout(), job.GetDeadlineAt())
	defer cancel()

	pluginName := strings.TrimSpace(job.GetPlugin())
	if pluginName == "" {
		pluginName = strings.TrimSpace(spec.Provider)
	}

	switch job.GetKind() {
	case JobKindProbe:
		r.execProbe(jctx, job, spec, pluginName, res)
	case JobKindLogQuery:
		r.execLogQuery(jctx, spec, pluginName, res)
	case JobKindMetricQuery:
		r.execMetricQuery(jctx, spec, pluginName, res)
	case JobKindChangeQuery:
		r.execChangeQuery(jctx, spec, pluginName, res)
	case JobKindSilenceCheck:
		r.execSilenceCheck(jctx, spec, pluginName, res)
	case JobKindRemediate:
		r.execRemediate(jctx, job, spec, pluginName, res)
	default:
		res.Status = string(StatusRefused)
		res.Error = fmt.Sprintf("unsupported watch job kind %q", job.GetKind())
		res.Summary = res.Error
	}
	return finalize()
}

func (r *RunnerClient) execProbe(ctx context.Context, job *hubpb.WatchJob, spec JobSpec, pluginName string, res *hubpb.WatchJobResult) {
	p, ok := r.opts.Registry.Probe(pluginName)
	if !ok {
		res.Status = string(StatusRefused)
		res.Error = fmt.Sprintf("probe plugin %q is not registered on this runner", pluginName)
		res.Summary = res.Error
		return
	}
	params := cloneMap(spec.Params)
	if spec.SecretRef != "" {
		if _, exists := params["secret_ref"]; !exists {
			params["secret_ref"] = spec.SecretRef
		}
	}
	out, err := p.Probe(ctx, ProbeRequest{
		Target:   job.GetTargetName(),
		Endpoint: spec.Endpoint,
		Params:   params,
		Secrets:  r.opts.Secrets,
	})
	if err != nil {
		res.Status = errStatus(ctx, err)
		res.Error = err.Error()
		res.Summary = err.Error()
		return
	}
	res.Status = string(out.Status)
	if res.Status == "" {
		res.Status = string(StatusOK)
	}
	res.Severity = string(out.Severity)
	res.Summary = out.Summary
	res.FingerprintHint = out.FingerprintHint
	res.Truncated = out.Truncated
	if out.EvidenceJSON != "" {
		res.EvidenceJson = out.EvidenceJSON
	} else if len(out.Evidence) > 0 {
		if b, mErr := json.Marshal(out.Evidence); mErr == nil {
			res.EvidenceJson = string(b)
		}
	}
	if res.Status != string(StatusOK) {
		if sev := ClassifySeverity(Severity(res.Severity), []string{job.GetTargetName(), out.Summary, out.FingerprintHint}, out.Evidence, res.EvidenceJson); sev != "" {
			res.Severity = string(sev)
		}
	}

	if spec.Silence != nil && res.Status != string(StatusOK) {
		if sil, sErr := r.checkJobSilence(ctx, spec.Silence); sErr == nil && sil.Silenced {
			res.Silenced = true
			res.SilenceReason = sil.Reason
			res.Status = string(StatusSuppressed)
		}
	}
}

func (r *RunnerClient) execLogQuery(ctx context.Context, spec JobSpec, pluginName string, res *hubpb.WatchJobResult) {
	p, ok := r.opts.Registry.LogQuery(pluginName)
	if !ok {
		res.Status = string(StatusRefused)
		res.Error = fmt.Sprintf("log_query plugin %q is not registered on this runner", pluginName)
		res.Summary = res.Error
		return
	}
	params := cloneMap(spec.Params)
	if spec.SecretRef != "" {
		if _, exists := params["secret_ref"]; !exists {
			params["secret_ref"] = spec.SecretRef
		}
	}
	since, _ := time.Parse(time.RFC3339, spec.Since)
	until, _ := time.Parse(time.RFC3339, spec.Until)
	out, err := p.QueryLogs(ctx, LogQueryRequest{
		Endpoint: spec.Endpoint,
		Query:    spec.Query,
		Start:    since,
		End:      until,
		Params:   params,
		Secrets:  r.opts.Secrets,
	})
	if err != nil {
		res.Status = errStatus(ctx, err)
		res.Error = err.Error()
		res.Summary = err.Error()
		return
	}
	res.Status = string(StatusOK)
	res.Summary = out.Summary
	res.Truncated = out.Truncated
	if out.EvidenceJSON != "" {
		res.EvidenceJson = out.EvidenceJSON
	} else if b, mErr := json.Marshal(map[string]any{"entries": out.Entries}); mErr == nil {
		res.EvidenceJson = string(b)
	}
}

func (r *RunnerClient) execMetricQuery(ctx context.Context, spec JobSpec, pluginName string, res *hubpb.WatchJobResult) {
	p, ok := r.opts.Registry.MetricQuery(pluginName)
	if !ok {
		res.Status = string(StatusRefused)
		res.Error = fmt.Sprintf("metric_query plugin %q is not registered on this runner", pluginName)
		res.Summary = res.Error
		return
	}
	params := cloneMap(spec.Params)
	if spec.SecretRef != "" {
		if _, exists := params["secret_ref"]; !exists {
			params["secret_ref"] = spec.SecretRef
		}
	}
	at, _ := time.Parse(time.RFC3339, spec.Until)
	out, err := p.QueryMetrics(ctx, MetricQueryRequest{
		Endpoint: spec.Endpoint,
		Query:    spec.Query,
		Time:     at,
		Params:   params,
		Secrets:  r.opts.Secrets,
	})
	if err != nil {
		res.Status = errStatus(ctx, err)
		res.Error = err.Error()
		res.Summary = err.Error()
		return
	}
	res.Status = string(StatusOK)
	res.Summary = out.Summary
	res.Truncated = out.Truncated
	if out.EvidenceJSON != "" {
		res.EvidenceJson = out.EvidenceJSON
	} else if b, mErr := json.Marshal(map[string]any{"samples": out.Samples}); mErr == nil {
		res.EvidenceJson = string(b)
	}
}

func (r *RunnerClient) execChangeQuery(ctx context.Context, spec JobSpec, pluginName string, res *hubpb.WatchJobResult) {
	p, ok := r.opts.Registry.ChangeProvider(pluginName)
	if !ok {
		res.Status = string(StatusRefused)
		res.Error = fmt.Sprintf("change_query plugin %q is not registered on this runner", pluginName)
		res.Summary = res.Error
		return
	}
	params := cloneMap(spec.Params)
	if spec.SecretRef != "" {
		if _, exists := params["secret_ref"]; !exists {
			params["secret_ref"] = spec.SecretRef
		}
	}
	since, _ := time.Parse(time.RFC3339, spec.Since)
	until, _ := time.Parse(time.RFC3339, spec.Until)
	out, err := p.QueryChanges(ctx, ChangeQueryRequest{
		Endpoint:   spec.Endpoint,
		Since:      since,
		Until:      until,
		Namespaces: spec.Namespaces,
		Service:    spec.Service,
		Params:     params,
		Secrets:    r.opts.Secrets,
	})
	if err != nil {
		res.Status = errStatus(ctx, err)
		res.Error = err.Error()
		res.Summary = err.Error()
		return
	}
	res.Status = string(StatusOK)
	res.Summary = out.Summary
	res.Truncated = out.Truncated
	if out.EvidenceJSON != "" {
		res.EvidenceJson = out.EvidenceJSON
	} else if b, mErr := json.Marshal(map[string]any{"changes": out.Changes}); mErr == nil {
		res.EvidenceJson = string(b)
	}
}

func (r *RunnerClient) execSilenceCheck(ctx context.Context, spec JobSpec, pluginName string, res *hubpb.WatchJobResult) {
	p, ok := r.opts.Registry.Silence(pluginName)
	if !ok {
		res.Status = string(StatusRefused)
		res.Error = fmt.Sprintf("silence plugin %q is not registered on this runner", pluginName)
		res.Summary = res.Error
		return
	}
	params := cloneMap(spec.Params)
	if spec.SecretRef != "" {
		if _, exists := params["secret_ref"]; !exists {
			params["secret_ref"] = spec.SecretRef
		}
	}
	tagPrefix, _ := params["tag_prefix"].(string)
	labels := map[string]string{}
	if spec.Service != "" {
		labels["service"] = spec.Service
	}
	if spec.Check != "" {
		labels["check"] = spec.Check
	}
	out, err := p.CheckSilence(ctx, SilenceQueryRequest{
		Endpoint:  spec.Endpoint,
		Labels:    labels,
		TagPrefix: tagPrefix,
		Params:    params,
		Secrets:   r.opts.Secrets,
	})
	if err != nil {
		res.Status = errStatus(ctx, err)
		res.Error = err.Error()
		res.Summary = err.Error()
		return
	}
	res.Status = string(StatusOK)
	res.Silenced = out.Silenced
	res.SilenceReason = out.Reason
	res.Summary = out.Summary
	res.Truncated = out.Truncated
	if out.EvidenceJSON != "" {
		res.EvidenceJson = out.EvidenceJSON
	}
}

func (r *RunnerClient) execRemediate(ctx context.Context, job *hubpb.WatchJob, spec JobSpec, pluginName string, res *hubpb.WatchJobResult) {
	if spec.Silence != nil {
		if sil, sErr := r.checkJobSilence(ctx, spec.Silence); sErr == nil && sil.Silenced {
			res.Silenced = true
			res.SilenceReason = sil.Reason
			res.Status = string(StatusSuppressed)
			res.Summary = "remediation suppressed by active silence"
			return
		}
	}
	p, ok := r.opts.Registry.Remediation(pluginName)
	if !ok {
		res.Status = string(StatusRefused)
		res.Error = fmt.Sprintf("remediation plugin %q is not registered on this runner", pluginName)
		res.Summary = res.Error
		return
	}
	validated, err := spec.AllowedParams.Validate(spec.Params)
	if err != nil {
		res.Status = string(StatusRefused)
		res.Error = err.Error()
		res.Summary = "remediation parameters failed allowlist validation"
		return
	}
	fixed := cloneMap(spec.FixedParams)
	if spec.SecretRef != "" {
		if _, exists := fixed["secret_ref"]; !exists {
			fixed["secret_ref"] = spec.SecretRef
		}
	}
	req := RemediationRequest{
		Action:        spec.Action,
		Target:        job.GetTargetName(),
		IncidentID:    job.GetIncidentId(),
		ApprovalID:    job.GetApprovalId(),
		FixedParams:   fixed,
		Params:        validated,
		AllowedParams: spec.AllowedParams,
		Secrets:       r.opts.Secrets,
	}

	pre, err := p.PreCheck(ctx, req)
	if err != nil {
		res.Status = errStatus(ctx, err)
		res.Error = err.Error()
		res.Summary = "pre-check error"
		return
	}
	if !pre.Passed {
		res.Status = string(StatusFailing)
		if pre.Status != "" {
			res.Status = string(pre.Status)
		}
		res.Summary = pre.Summary
		res.EvidenceJson = stepEvidenceJSON(pre)
		return
	}
	res.PreCheckPassed = true

	execOut, err := p.Execute(ctx, req)
	if err != nil {
		res.Status = errStatus(ctx, err)
		res.Error = err.Error()
		res.Summary = "execute error"
		return
	}
	if !execOut.Passed {
		res.Status = string(StatusFailing)
		if execOut.Status != "" {
			res.Status = string(execOut.Status)
		}
		res.Summary = execOut.Summary
		res.EvidenceJson = stepEvidenceJSON(execOut)
		return
	}

	post, err := p.PostVerify(ctx, req)
	if err != nil {
		res.Status = errStatus(ctx, err)
		res.Error = err.Error()
		res.Summary = "post-verify error"
		return
	}
	res.PostVerifyPassed = post.Passed
	if post.Passed {
		res.Status = string(StatusOK)
	} else {
		res.Status = string(StatusFailing)
		if post.Status != "" {
			res.Status = string(post.Status)
		}
	}
	res.Summary = post.Summary
	res.Truncated = pre.Truncated || execOut.Truncated || post.Truncated
	res.EvidenceJson = stepEvidenceJSON(post)
}

func (r *RunnerClient) checkJobSilence(ctx context.Context, js *JobSilence) (SilenceResult, error) {
	if js == nil {
		return SilenceResult{}, nil
	}
	pName := strings.TrimSpace(js.Plugin)
	if pName == "" {
		pName = strings.TrimSpace(js.Provider)
	}
	p, ok := r.opts.Registry.Silence(pName)
	if !ok {
		return SilenceResult{}, fmt.Errorf("silence plugin %q not registered", pName)
	}
	params := map[string]any{}
	if js.SecretRef != "" {
		params["secret_ref"] = js.SecretRef
	}
	return p.CheckSilence(ctx, SilenceQueryRequest{
		Endpoint:  js.Endpoint,
		Labels:    js.Labels,
		TagPrefix: js.TagPrefix,
		Params:    params,
		Secrets:   r.opts.Secrets,
	})
}

func stepEvidenceJSON(s RemediationStepResult) string {
	if s.EvidenceJSON != "" {
		return s.EvidenceJSON
	}
	if len(s.Evidence) > 0 {
		if b, err := json.Marshal(s.Evidence); err == nil {
			return string(b)
		}
	}
	return "{}"
}

func errStatus(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return string(StatusTimeout)
	}
	return string(StatusError)
}

func jobTimeoutContext(parent context.Context, timeoutStr, deadlineStr string) (context.Context, context.CancelFunc) {
	d := defaultRunnerJobTimeout
	if parsed, err := time.ParseDuration(strings.TrimSpace(timeoutStr)); err == nil && parsed > 0 {
		d = parsed
	}
	if dl, err := time.Parse(time.RFC3339, strings.TrimSpace(deadlineStr)); err == nil {
		if rem := time.Until(dl); rem > 0 && rem < d {
			d = rem
		} else if rem <= 0 {
			d = time.Millisecond
		}
	}
	return context.WithTimeout(parent, d)
}

func parseRunnerHubAddress(raw string) (target string, useTLS bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, errors.New("watcher: hub address is empty")
	}
	if strings.Contains(s, "://") {
		u, uErr := url.Parse(s)
		if uErr != nil {
			return "", false, fmt.Errorf("watcher: invalid hub address %q: %w", raw, uErr)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "grpc":
			return u.Host, false, nil
		case "https", "grpcs":
			return u.Host, true, nil
		case "passthrough", "dns", "unix":
			return s, false, nil
		default:
			return "", false, fmt.Errorf("watcher: unsupported hub scheme %q", u.Scheme)
		}
	}
	return s, false, nil
}

type runnerBearerCreds struct{ token func() string }

func (b runnerBearerCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if b.token == nil {
		return nil, nil
	}
	if t := strings.TrimSpace(b.token()); t != "" {
		return map[string]string{"authorization": "Bearer " + t}, nil
	}
	return nil, nil
}

func (runnerBearerCreds) RequireTransportSecurity() bool { return false }

func runnerJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return d/2 + rand.N(d/2+1) //nolint:gosec // backoff jitter, not security
}

func runnerSleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
