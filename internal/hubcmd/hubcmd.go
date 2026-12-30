// Package hubcmd is the body of the lotan-server binary: the hub lotan loops
// register with over gRPC and the web dashboard reads. `lotan-server serve`
// serves gRPC, the JSON API, the event stream, terminal attach and the
// dashboard on one port; `--version` prints the release version.
// cmd/lotan-server is a thin main package that stamps the release version and
// calls Main.
package hubcmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/hubui"
	"github.com/tehomio/lotan/internal/hubversion"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/oidcrp"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/worker"
)

// version is the build version the thin main package hands to Main (stamped
// there by the release build, -ldflags "-X main.version=...").
var version = "dev"

// program is the binary name in usage and diagnostics.
var program = "lotan-server"

// Program is the binary name Main is given.
const Program = "lotan-server"

// serverEnv is the name of one LOTAN_SERVER_* environment variable that sets
// a serve default. An explicit flag wins over it.
type serverEnv string

func (e serverEnv) get() (value, name string) { return os.Getenv(string(e)), string(e) }

func (e serverEnv) String() string { return string(e) }

// Environment variables that set serve's defaults.
const (
	envListen      serverEnv = "LOTAN_SERVER_LISTEN"
	envUIDir       serverEnv = "LOTAN_SERVER_UI_DIR"
	envStaleAfter  serverEnv = "LOTAN_SERVER_STALE_AFTER"
	envForgetAfter serverEnv = "LOTAN_SERVER_FORGET_AFTER"
	envTokenFile   serverEnv = "LOTAN_SERVER_TOKEN_FILE"

	// The shared Dolt tracker's credentials, read from the environment only
	// (a flag would leak the password into the process list); the TLS mode
	// also has the --dolt-tls flag.
	envDoltUser     serverEnv = "LOTAN_SERVER_DOLT_USER"
	envDoltPassword serverEnv = "LOTAN_SERVER_DOLT_PASSWORD"
	envDoltTLS      serverEnv = "LOTAN_SERVER_DOLT_TLS"
)

// serverServiceName is lotan-server's default OTel service.name.
const serverServiceName = "lotan-server"

// telemetryShutdownTimeout bounds the final OTLP flush on exit.
const telemetryShutdownTimeout = 5 * time.Second

// defaultListen is loopback-only: exposing the hub beyond this machine is an
// explicit --listen choice.
const defaultListen = config.DefaultServerAddress

// Main runs the hub command named name (Program) on the
// process arguments with the build version v, until SIGINT or SIGTERM, and
// returns the process exit code. opts are test seams (see Option);
// cmd/lotan-server passes none.
func Main(name, v string, opts ...Option) int {
	program = name
	if v != "" {
		version = v
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, os.Args[1:], os.Stdout, os.Stderr, nil, opts...)
}

// run is the whole command. ready, when non-nil, receives the listening
// address once serve is listening. opts are Main's test seams.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, ready func(net.Addr), opts ...Option) int {
	if len(args) > 0 && args[0] == "serve" {
		return serve(ctx, args[1:], stderr, ready, newOptions(opts))
	}
	if len(args) > 0 && args[0] == "token" {
		return tokenCmd(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "session" {
		return sessionCmd(ctx, args[1:], stdout, stderr)
	}
	flags := pflag.NewFlagSet(program, pflag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print the version and exit")
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "usage: %[1]s --version\n       %[1]s serve [flags]\n       %[1]s token mint|list|revoke [flags]\n       %[1]s session list|revoke [flags]\n\n"+
			"%[1]s %[2]s hosts %[3]s for clients >= %[4]s.\n",
			program, version, hubpb.HubService_ServiceDesc.ServiceName, hubversion.Min())
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintln(stderr, program+":", err)
		flags.Usage()
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}
	flags.Usage()
	return 2
}

func envDuration(e serverEnv, def time.Duration) (time.Duration, error) {
	v, name := e.get()
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return d, nil
}

func envString(e serverEnv, def string) string {
	if v, _ := e.get(); v != "" {
		return v
	}
	return def
}

func serve(ctx context.Context, args []string, stderr io.Writer, ready func(net.Addr), seams options) int {
	usageErr := func(flags *pflag.FlagSet, err error) int {
		_, _ = fmt.Fprintln(stderr, program+" serve:", err)
		flags.Usage()
		return 2
	}
	flags := pflag.NewFlagSet(program+" serve", pflag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "usage: %s serve [flags]\n\n"+
			"Serve gRPC, the JSON API, the event stream, terminal attach and the dashboard on one port.\n"+
			"Every /api/ request and gRPC call needs the bearer token in --token-file (created 0600 when missing)\n"+
			"unless --insecure-no-auth is given.\n"+
			"The hub also keeps its shared drains, bead leases and per-worker tokens in --db-dsn, dispatches beads to\n"+
			"worker-mode lotan loops and closes finished epics server-side; Dolt credentials come from %s and %s.\n"+
			"Defaults come from %s, %s, %s, %s and %s (and the LOTAN_SERVER_* variable of each dispatch flag); a flag wins.\n",
			program, envDoltUser, envDoltPassword, envListen, envUIDir, envStaleAfter, envForgetAfter, envTokenFile)
		flags.PrintDefaults()
	}
	staleDefault, err := envDuration(envStaleAfter, hubserver.DefaultStaleAfter)
	if err != nil {
		return usageErr(flags, err)
	}
	forgetDefault, err := envDuration(envForgetAfter, 0)
	if err != nil {
		return usageErr(flags, err)
	}
	listen := flags.String("listen", envString(envListen, defaultListen), "address to listen on (host:port)")
	uiDir := flags.String("ui-dir", envString(envUIDir, ""), "directory holding a dashboard bundle (index.html) to serve instead of the embedded one")
	staleAfter := flags.Duration("stale-after", staleDefault, "silence after which a client is stale")
	forgetAfter := flags.Duration("forget-after", forgetDefault, "silence after which a client is dropped (0 keeps stale clients until forgotten)")
	tokenFile := flags.String("token-file", envString(envTokenFile, config.DefaultServerTokenFile()), "private (0600) bearer-token file; created when missing")
	insecureNoAuth := flags.Bool("insecure-no-auth", false, "serve the API and gRPC without authentication (trusted networks only)")
	allowedOrigins := flags.StringSlice("allowed-origins", nil, "extra origins (http(s)://host[:port]) allowed credentialed CORS, cookie-authenticated changes and terminal attach")
	doltTLS := flags.String("dolt-tls", envString(envDoltTLS, ""), "TLS mode for shared Dolt trackers: empty (none), true, skip-verify or preferred")
	dispatchFlags := BindServeFlags(flags)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		return usageErr(flags, err)
	}
	switch {
	case flags.NArg() > 0:
		return usageErr(flags, fmt.Errorf("unexpected argument %q", flags.Arg(0)))
	case *staleAfter <= 0:
		return usageErr(flags, errors.New("--stale-after must be positive"))
	case *forgetAfter < 0 || (*forgetAfter > 0 && *forgetAfter <= *staleAfter):
		return usageErr(flags, errors.New("--forget-after must be 0 or longer than --stale-after"))
	}
	if err := hubserver.ValidateAllowedOrigins(*allowedOrigins); err != nil {
		return usageErr(flags, fmt.Errorf("--allowed-origins: %w", err))
	}
	cfg, err := dispatchFlags.Resolve()
	if err != nil {
		return usageErr(flags, err)
	}
	var supCfg *SupervisorConfig
	if cfg.SupervisorConfig != "" {
		sc, err := LoadSupervisorConfig(cfg.SupervisorConfig)
		if err != nil {
			return usageErr(flags, err)
		}
		supCfg = &sc
	}
	// One configuration source for the server forge: a [forge] table and the
	// --forge-*/LOTAN_SERVER_FORGE_* settings are never merged.
	forgeClient, forgeCfg := cfg.Forge, cfg.ForgeConfig
	if supCfg != nil && supCfg.Forge != nil {
		if forgeClient != nil {
			return usageErr(flags, errors.New("--supervisor-config has a [forge] table and --forge-*/LOTAN_SERVER_FORGE_* settings are also set; configure the server forge in only one place"))
		}
		forgeClient, forgeCfg = supCfg.Forge, supCfg.ForgeConfig
	}
	if supCfg != nil {
		if err := supCfg.ValidateWithRuntime(forgeClient != nil); err != nil {
			return usageErr(flags, err)
		}
	}
	ui := hubui.FS()
	if *uiDir != "" {
		st, err := os.Stat(*uiDir)
		if err != nil || !st.IsDir() {
			return usageErr(flags, fmt.Errorf("--ui-dir %s is not a directory", *uiDir))
		}
		ui = os.DirFS(*uiDir)
	}
	var token string
	if *insecureNoAuth {
		_, _ = fmt.Fprintln(stderr, program+": WARNING: --insecure-no-auth: the API, event stream, terminals and gRPC accept anyone who can reach "+*listen)
	} else {
		if token, err = hubserver.LoadOrCreateToken(*tokenFile); err != nil {
			_, _ = fmt.Fprintln(stderr, program+":", err)
			return 1
		}
	}
	// The soak of a release compares the hub's WARN and ERROR rate with its
	// rate before the rollout, so every line passes the counter.
	logs := NewLogCounter()
	log := slog.New(logs.Wrap(slog.NewTextHandler(stderr, nil)))
	// OTLP export is silent unless OTEL_EXPORTER_OTLP_* (or the user OTLP
	// file) configures it, and never fatal: Install already reported its one
	// line and returned disabled providers on error.
	tel, _ := telemetry.Install(ctx, telemetry.Options{
		Mode: telemetry.LongLived, ServiceName: serverServiceName, Component: telemetry.ComponentServer, Version: version,
	})
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), telemetryShutdownTimeout)
		defer cancel()
		_ = tel.Shutdown(sctx)
	}()
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: cfg.DBDriver, DSN: cfg.DBDSN})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: hub store: %v\n", program, err)
		return 1
	}
	defer func() { _ = st.Close() }()
	store := hubserver.NewNotifyStore(st)
	n, err := hubserver.SyncAuthConfig(ctx, store, cfg.AuthConfig, nil, time.Now())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", program, err)
		return 1
	}
	if cfg.AuthConfig != "" {
		log.Info("synced worker tokens from --auth-config", "workers", n)
	}
	repos := hubdispatch.DefaultReposConfig()
	if cfg.ReposConfig != "" {
		if repos, err = hubdispatch.LoadReposConfig(cfg.ReposConfig); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", program, err)
			return 1
		}
	}
	trackers := hubdispatch.DoltTrackers(os.Getenv(string(envDoltUser)), os.Getenv(string(envDoltPassword)), *doltTLS)
	// The incident engine: a trusted supervisor config hosts the WatchDispatcher
	// the HubService hands watcher runners' jobs to and the WatcherCoordinator
	// (patrols, incident ledger, Tier 1 approvals, NotifierHub) driven by the
	// supervisor host. incidents is read late by the HTTP API.
	var (
		watchDispatcher *hubsupervisor.WatchDispatcher
		incidents       *hubsupervisor.WatcherCoordinator
		// srv is created below (hubserver.New needs these); the approvals hook
		// reads it late, like the closures that follow.
		srv *hubserver.Server
	)
	incidentMetrics := telemetry.NewIncidentRecorder(tel.Meter(), telemetry.NewIncidentLabelLimiter())
	if supCfg != nil {
		watchDispatcher = hubsupervisor.NewWatchDispatcher(hubsupervisor.WatchDispatcherOptions{Metrics: incidentMetrics, Log: log})
		if incidents, err = supCfg.incidentEngine(store, watchDispatcher, trackers, incidentMetrics, func(hubRepoID string) {
			if srv != nil {
				srv.Registry().PublishHubChange(hubserver.ChangeApprovals, hubRepoID)
			}
		}, seams, log); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", program, err)
			return 1
		}
	}
	mirrors := &hubcloseout.Mirrors{Dir: cfg.WorkspaceDir, Log: log}
	mirrorsFor(mirrors, forgeClient, forgeCfg)
	loops, stopLoops := context.WithCancel(ctx)
	defer stopLoops()
	// srv and host are created after hubserver.New (which needs the options
	// that reference them), so the closures below read them late. Both are
	// assigned before srv.Serve and the loops start, ahead of any request or
	// loop that runs them.
	var (
		host     *hubsupervisor.Host
		closer   *hubcloseout.Runner
		epicTips *epicTips
	)
	// A first clone completed: the supervisor's periodic runs, the epic
	// closeout and the acceptance tip reads skipped that repository while it
	// cloned, so they run again now.
	mirrors.OnReady = func(hubRepoID string) {
		if host != nil {
			host.MirrorReady()
		}
		if closer != nil {
			closer.Wake()
		}
		if epicTips != nil {
			epicTips.mirrorReady(hubRepoID)
		}
	}
	effectiveSup := DefaultSupervisorConfig()
	if supCfg != nil {
		effectiveSup = *supCfg
	}
	emitWake := func(ctx context.Context, e supervisorflows.WakeException) {
		switch {
		case host != nil:
			host.EmitWake(ctx, e)
		case srv != nil:
			_, _ = srv.SendSupervisorWake(ctx, hubsupervisor.WakeOf(e.Normalize(cmp.Or(e.Flow, "hub"), time.Now())))
		}
	}
	// The dispatcher does not exist yet; a finished tip read wakes it through
	// wakeDispatch, which is set before its loop (the only tip reader) starts.
	var wakeDispatch func()
	epicTips = newEpicTips(loops, mirrors, func() { wakeDispatch() }, log)
	dispatchOpts := hubdispatch.Options{
		Store: store, Trackers: trackers, Repos: repos, LeaseTTL: cfg.LeaseTTL, AckTimeout: cfg.LeaseAckTimeout,
		Interval: cfg.DispatchInterval, Log: log,
		Acceptance: &hubdispatch.AcceptanceHooks{
			EpicBranchTip:     epicTips.Tip,
			ResolveAcceptance: effectiveSup.acceptanceResolver,
			NeverUnattended:   effectiveSup.neverUnattended,
			EmitWake:          emitWake,
		},
	}
	if supCfg != nil {
		if b := supCfg.vaultBroker(cfg.LeaseTTL); b != nil {
			dispatchOpts.VaultBroker = b
		}
	}
	dispatcher, err := hubdispatch.New(dispatchOpts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", program, err)
		return 1
	}
	wakeDispatch = dispatcher.Wake

	l, err := net.Listen("tcp", *listen)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: listen %s: %v\n", program, *listen, err)
		return 1
	}
	if ready != nil {
		ready(l.Addr())
	}
	_, _ = fmt.Fprintf(stderr, "%s %s listening on %s\n", program, version, l.Addr())
	var releaseLink *releaseControlLink
	if supCfg != nil && supCfg.releaseControlActive() {
		proc, err := newHubProcess(version, l.Addr(), seams.clock())
		if err != nil {
			_ = l.Close()
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", program, err)
			return 1
		}
		releaseLink = newReleaseControlLink(proc, logs)
		releaseLink.Ctx = loops
		releaseLink.Now, releaseLink.Interval = seams.now, seams.releaseControlInterval
	}
	srvOpts := hubserver.Options{
		ServerVersion: version,
		StaleAfter:    *staleAfter,
		ForgetAfter:   *forgetAfter,
		UI:            ui,
		Log:           log,

		AuthToken:            token,
		AllowUnauthenticated: *insecureNoAuth,
		AllowedOrigins:       *allowedOrigins,
		Store:                store,
		StrictWorkerAuth:     cfg.StrictWorkerAuth,
		Dispatcher:           dispatcher,
		Trackers:             trackers,
		Dependencies:         &effectiveSup.Dependencies,
		AcceptanceResolver:   effectiveSup.acceptanceResolver,
		Budgets:              effectiveSup.serverBudgets(),
		Guardrails:           effectiveSup.Guardrails,
		GuardrailsForRepo:    effectiveSup.repoGuardrails,
		NeverUnattended:      effectiveSup.neverUnattended,
		OnSupervisorConnect: func(ctx context.Context) {
			if host != nil {
				host.Replay(ctx)
			}
		},
		ReleaseAllowNoChecks: func(repo hubstore.Repo) bool { return effectiveSup.ReleasePolicy(repo).AllowNoChecks },
		DeployCommitCheck:    deployCommitCheck(mirrors),
		ApprovalDecided: func(_ context.Context, a hubstore.Approval) {
			if host != nil {
				host.QueueApprovalDecided(a)
			}
		},
	}
	srvOpts.IncidentRetention = effectiveSup.incidentRetention()
	if incidents != nil {
		srvOpts.Watch = watchDispatcher
		srvOpts.Incidents = hubsupervisor.IncidentEngine{Coordinator: func() *hubsupervisor.WatcherCoordinator { return incidents }}
	}
	if cfg.OIDC != nil {
		srvOpts.OIDC = oidcrp.New(cfg.OIDC)
		log.Info("OIDC sign-in enabled", "issuer", cfg.OIDC.Issuer, "public_urls", len(cfg.OIDC.PublicURLs))
	}
	var (
		prCloseout       *hubcloseout.PRCloseoutWorker
		webhooks         *hubsupervisor.WebhookRegistry
		defectWebhooks   *hubsupervisor.DefectWebhookRegistry
		devopsTargets    *hubsupervisor.ServerDevOpsTargets
		securityWebhooks *hubsupervisor.SecurityWebhookRegistry
		vaultPreflight   hubdeploy.VaultPreflighter
	)
	if supCfg != nil {
		devopsTargets = supCfg.devopsTargets(store, mirrors, func(hubRepoID string) {
			if srv != nil {
				srv.PublishDevOps(hubRepoID)
			}
		}, log)
		if devopsTargets != nil {
			srvOpts.DevOps = &devopsIngestHandler{
				reg:     &hubsupervisor.DevOpsIngestRegistry{Repos: supCfg.DevOpsIngest},
				targets: devopsTargets,
				host:    func() *hubsupervisor.Host { return host },
			}
		}
		if vaultSvc := supCfg.vaultService(store, log); vaultSvc != nil {
			srvOpts.Vault = vaultSvc
			vaultPreflight = vaultSvc
		}
		srvOpts.RepoPreflightVault = supCfg.repoPreflightVault
		srvOpts.Deployer = supCfg.deployer(vaultPreflight)
		srvOpts.DeploysOnMerge = supCfg.DeploysOnMerge
		srvOpts.RolloutRepoFor = supCfg.RolloutRepoFor
		if supCfg.releasePipelineActive() {
			srvOpts.ReleasePipelineEnabled = func(repo hubstore.Repo) bool {
				return supCfg.ReleasePipelinePolicy(repo).Enabled
			}
			srvOpts.ReleasePipelineRequireAttestation = func(repo hubstore.Repo) bool {
				pol := supCfg.ReleasePipelinePolicy(repo)
				return pol.Enabled && pol.RequireAttestationForReleasePR
			}
		}
		if releaseLink != nil {
			srvOpts.ReleaseControlEnabled = func(repo hubstore.Repo) bool { return supCfg.ReleaseControlPolicy(repo).Enabled }
			srvOpts.ReleaseRuns = releaseLink.API
			srvOpts.ReleasePlans = releaseLink.Plans
			srvOpts.ReleaseOIDC = seams.releaseOIDC()
			srvOpts.ReleaseOperatorTargets = supCfg.releaseOperatorTargets()
		}
		srvOpts.OnReleaseSoakFailure = func(ctx context.Context, repo hubstore.Repo, promo hubstore.ReleasePromotion, reason string) (hubserver.ReleaseSoakFailureResult, error) {
			if host == nil || !supCfg.ReleasePipelinePolicy(repo).Enabled {
				return hubserver.ReleaseSoakFailureResult{}, nil
			}
			out, err := host.HandleSoakFailure(ctx, repo.HubRepoID, promo.PromoID, reason)
			return hubserver.ReleaseSoakFailureResult{Status: out.Status, FixBeadID: out.FixBeadID}, err
		}
		if supCfg.DefectsFlow {
			srvOpts.Defects = hubsupervisor.NewDefectsBackend(func() *hubsupervisor.Host { return host })
		}
		if defectWebhooks = supCfg.defectWebhookRegistry(store); defectWebhooks != nil {
			srvOpts.DefectWebhooks = hubsupervisor.NewDefectWebhookHandler(defectWebhooks, func() *hubsupervisor.Host { return host })
		}
		srvOpts.MaxBranchResets = supCfg.Supervisor.Unblock.MaxBranchResets
		if webhooks = supCfg.webhookRegistry(store); webhooks != nil {
			srvOpts.AlertWebhooks = &alertWebhookHandler{
				reg:  webhooks,
				host: func() *hubsupervisor.Host { return host },
			}
		}
		if rotExec := supCfg.rotateExecutor(); rotExec != nil {
			srvOpts.SecurityRotator = rotExec
		}
		if securityWebhooks = supCfg.securityWebhookRegistry(store); securityWebhooks != nil {
			srvOpts.SecurityWebhooks = &securityWebhookHandler{
				reg:  securityWebhooks,
				host: func() *hubsupervisor.Host { return host },
			}
		}
	}
	srvOpts.SecurityAuditor = &hubsupervisor.HubSecurityAdapter{
		Store:    store,
		Trackers: fixBeadTrackerOpener(trackers),
		Mirrors:  mirrors,
		OnSecurityChange: func(hubRepoID string) {
			if srv != nil {
				srv.Registry().PublishHubChange(hubserver.ChangeSecurity, hubRepoID)
			}
		},
		Log: log,
	}
	if forgeClient != nil {
		// Explicit opt-in: the PR routes exist only with a server forge.
		srvOpts.PullRequests = forgeClient.PullRequests()
		prCloseout = hubcloseout.NewPRCloseoutWorker(hubcloseout.PRCloseoutOptions{
			BaseCtx:  loops,
			Mirrors:  mirrors,
			Beads:    func(repo hubstore.Repo) (beads.Client, error) { return trackers(repo) },
			Audit:    store,
			EmitWake: emitWake,
			Log:      log,
		})
		srvOpts.Closeout = prCloseout
	}
	srv = hubserver.New(srvOpts)
	closer = closeoutRunner(store, srv, trackers, mirrors, forgeClient, effectiveSup, cfg.CloseoutInterval, log)
	if supCfg != nil || forgeClient != nil {
		if host, err = supervisorHost(effectiveSup, supervisorHostDeps{
			Forge:            forgeClient,
			Store:            store,
			Mirrors:          mirrors,
			Trackers:         trackers,
			Dispatcher:       dispatcher,
			ClientVersions:   dispatcher,
			Server:           srv,
			Changes:          srv.Registry(),
			Webhooks:         webhooks,
			DefectWebhooks:   defectWebhooks,
			SecurityWebhooks: securityWebhooks,
			Incidents:        incidents,
			VaultPreflight:   vaultPreflight,
			Host:             func() *hubsupervisor.Host { return host },
			Fleet:            srv,
			ReleaseControl:   releaseLink,
			DevOps:           devopsTargets,
			DevOpsMetrics: &hubsupervisor.MeterDevOpsMetrics{
				Meter: tel.Meter(), Limiter: telemetry.NewDevOpsLabelLimiter(),
			},
			Log: log,
		}); err != nil {
			_ = l.Close()
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", program, err)
			return 1
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = dispatcher.Run(loops) }()
	go func() { defer wg.Done(); closer.Run(loops) }()
	wg.Go(func() {
		runMirrorMaintenance(loops, mirrors, store.ListRepos, hubcloseout.DefaultMirrorMaintainInterval, hubcloseout.MirrorGCOptions{}, log)
	})
	if host != nil {
		wg.Go(func() { host.Run(loops) })
	}
	if incidents != nil && incidents.Notifier() != nil {
		escInterval := escalationNotifyInterval
		if seams.watcherTickInterval > 0 {
			escInterval = seams.watcherTickInterval
		}
		wg.Go(func() { runEscalationNotifier(loops, incidents.Notifier(), srv, escInterval, log) })
	}
	err = srv.Serve(ctx, l)
	stopLoops()
	wg.Wait()
	if prCloseout != nil {
		prCloseout.Wait()
	}
	if incidents != nil && incidents.Notifier() != nil {
		wctx, cancel := context.WithTimeout(context.Background(), notifierShutdownTimeout)
		if werr := incidents.Notifier().Wait(wctx); werr != nil {
			log.Warn("notifier shutdown drain timed out; undelivered rows remain pending", "err", werr)
		}
		cancel()
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, program+":", err)
		return 1
	}
	return 0
}

// closeoutRunner is the server-side epic closeout over the hub store: the
// bare full mirrors, the server's pure-Go GitHub forge (forgeClient; nil
// means none is configured),
// and the trusted release policy of sup, then the built-in and user-global
// release policy (~/.lotan/overlay/lifecycle.toml; the hub holds no checkout,
// so a repository's own files are never read), and sup's epic acceptance
// policy.
func closeoutRunner(st hubstore.Store, pub hubcloseout.Publisher, trackers hubdispatch.TrackerFunc, mirrors *hubcloseout.Mirrors, forgeClient *hubforge.Client, sup SupervisorConfig, interval time.Duration, log *slog.Logger) *hubcloseout.Runner {
	globalDir := ""
	if home, err := os.UserHomeDir(); err == nil {
		globalDir = config.UserLayout(home).UserLayerDir
	}
	return hubcloseout.New(hubcloseout.Options{
		Store:   st,
		Mirrors: mirrors,
		Beads:   func(repo hubstore.Repo) (beads.Client, error) { return trackers(repo) },
		// The pure-Go forge client, or an explicit error: lotan-server never
		// runs gh.
		Forge: func(repo hubstore.Repo, _ string) (forge.Forge, error) {
			if forgeClient == nil {
				return nil, errNoServerForge
			}
			return forgeClient.ForgeFor(repo)
		},
		ReleaseResolver: releaseResolver(sup, globalDir),
		ProbeEnv:        func() map[string]string { return worker.ScrubEnv(os.Environ(), config.DefaultEnvPolicy()) },
		// An archive-only closeout PR is a patch: label it so while the
		// repo's release train only admits patches.
		ArchiveLabels: func(ctx context.Context, repo hubstore.Repo) []string {
			if rt, err := st.GetReleaseTrain(ctx, repo.HubRepoID); err == nil && rt.Mode == hubstore.ModePatchOnly {
				return []string{hubstore.ModePatchOnly}
			}
			return nil
		},
		AcceptanceResolver: sup.acceptanceResolver,
		Publisher:          pub,
		Interval:           interval,
		Log:                log,
	})
}

// releaseResolver resolves the closeout's release policy: the trusted
// [repos."<id>".release] of sup when it sets a mode, else the built-in and
// user-global layers under globalDir. It reads no repository file.
func releaseResolver(sup SupervisorConfig, globalDir string) func(hubstore.Repo, []string) (lifecycleconfig.Release, error) {
	return func(repo hubstore.Repo, labels []string) (lifecycleconfig.Release, error) {
		if p := sup.ReleasePolicy(repo); p.Mode != "" {
			return trustedRelease(p), nil
		}
		return lifecycleconfig.ResolveReleaseLayered(lifecycleconfig.ResolveOptions{GlobalDir: globalDir, Labels: labels})
	}
}

// trustedRelease converts a trusted release policy to the closeout's
// lifecycleconfig.Release; the operator's file is the "global" layer.
func trustedRelease(p hubsupervisor.ReleaseRepoPolicy) lifecycleconfig.Release {
	merge := p.ReleasePRMerge
	if merge != hubsupervisor.ReleasePRMergeAuto {
		merge = hubsupervisor.ReleasePRMergeHuman
	}
	timeout := p.TimeoutMinutes
	if timeout <= 0 {
		timeout = hubsupervisor.DefaultReleaseTimeoutMinutes
	}
	rel := lifecycleconfig.Release{
		Choice: lifecycleconfig.Choice{
			Point:   lifecycleconfig.Point[string]{Value: p.Mode, Source: lifecycleconfig.Global},
			Allowed: []string{p.Mode},
		},
		ReleasePRMerge: lifecycleconfig.Point[string]{Value: merge, Source: lifecycleconfig.Global},
		WorkflowName:   lifecycleconfig.Point[string]{Value: p.WorkflowName, Source: lifecycleconfig.Global},
		TimeoutMinutes: lifecycleconfig.Point[int]{Value: timeout, Source: lifecycleconfig.Global},
	}
	if p.Mode == "workflow" && p.WorkflowName != "" {
		rel.Workflows = lifecycleconfig.Point[[]string]{Value: []string{p.WorkflowName}, Source: lifecycleconfig.Global}
	}
	return rel
}

// runMirrorMaintenance runs Mirrors.Maintain on interval until ctx is
// cancelled. When listRepos fails, activeHubRepoIDs is nil so Maintain skips
// orphan mirror eviction fail-safe while still pruning orphan worktrees and
// running git maintenance on existing mirrors.
func runMirrorMaintenance(
	ctx context.Context,
	mirrors *hubcloseout.Mirrors,
	listRepos func(context.Context) ([]hubstore.Repo, error),
	interval time.Duration,
	opts hubcloseout.MirrorGCOptions,
	log *slog.Logger,
) {
	if mirrors == nil {
		return
	}
	if interval <= 0 {
		interval = hubcloseout.DefaultMirrorMaintainInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var active map[string]struct{}
			if listRepos != nil {
				repos, err := listRepos(ctx)
				if err != nil {
					if log != nil && ctx.Err() == nil {
						log.Warn("mirror maintenance: list repos failed; skipping orphan mirror eviction", "err", err)
					}
					active = nil
				} else {
					active = make(map[string]struct{}, len(repos))
					for _, r := range repos {
						active[r.HubRepoID] = struct{}{}
					}
				}
			}
			res, err := mirrors.Maintain(ctx, active, opts)
			if err != nil {
				if log != nil && ctx.Err() == nil {
					log.Warn("mirror maintenance failed", "err", err)
				}
				continue
			}
			if log != nil && (res.RemovedWorktrees > 0 || res.RemovedMirrors > 0) {
				log.Info("mirror maintenance completed",
					"removed_worktrees", res.RemovedWorktrees,
					"removed_mirrors", res.RemovedMirrors,
					"maintained_mirrors", res.MaintainedMirrors,
					"reclaimed_bytes", res.ReclaimedBytes,
				)
			}
		}
	}
}
