package cli

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/health"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/zellij"
)

const (
	tickSubcommand   = "tick"
	loopSubcommand   = "loop"
	serveSubcommand  = "serve"
	attachSubcommand = "attach"
)

var (
	conductorRun        = conductor.Run
	conductorRotateOnce = conductor.RotateOnce
	seamsFor            = buildSeams
	watchFor            = reload.WatchFor
	usageWiringFor      = buildUsageWiring
	directTick          = func(s *scheduler.Scheduler) (scheduler.TickReport, error) { return s.Tick(nil, nil) }
)

// directHostProbe is the host-wide memory reading behind the direct tick's fleet-wide
// gauges. It is a package var so tests can pin it.
var directHostProbe = func() *pressure.Snapshot { return pressure.Probe("/proc", "") }

type conductFlags struct {
	interval conductOptionalFloat
	maxTicks int
	noRevive bool
	verbose  bool
	noReload bool
	// hubMode is `loop --hub-mode`: "" (use [server] mode), "standalone" or
	// "worker".
	hubMode string
}

type conductTickFlags struct {
	noRevive bool
	verbose  bool
}

type tickExecution struct {
	cfg            config.Config
	commandOptions options
	flags          conductTickFlags
	session        string
	store          *store.Store
	stderr         io.Writer
}

type conductServeFlags struct {
	conductFlags
	tab string
}

type conductAttachFlags struct {
	conductFlags
	maxPriority conductOptionalInt
	run         string
	follow      bool
	steer       string
}

// consumerUnsandboxed reports whether cfg is a consumer repository whose
// workers run without a sandbox.
func consumerUnsandboxed(cfg config.Config) bool {
	b := cfg.Worker.Sandbox.Backend
	if b != "" && b != "none" {
		return false
	}
	if cfg.RepoRoot == "" {
		return false
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	return err == nil && layout.GitCommonDir != "" && !config.IsLotanSource(layout)
}

func runConduct(cfg config.Config, opts options, rawSession string, flags conductFlags,
	registration *fleets.Registration, stderr io.Writer,
) int {
	interval := cfg.PollIntervalSeconds
	if flags.interval.set {
		var err error
		interval, err = config.RequireSleepSeconds(flags.interval.value, "--interval")
		if err != nil {
			return conductError(stderr, err)
		}
	}
	session, err := sessionName(rawSession, cfg)
	if err != nil {
		return conductError(stderr, err)
	}
	if consumerUnsandboxed(cfg) {
		// Best-effort diagnostic; the run proceeds either way.
		_, _ = fmt.Fprintf(stderr, "%s: warning: %s\n", config.Program, consumerUnsandboxedDetail)
	}
	if line, ok := describeMultiplexer(cfg, opts.multiplexer, session, zellij.EnvironMap()); ok {
		stderrQuietly(line)
	}
	watch, err := watchFor(cfg, cfg.Reload.Enabled && !flags.noReload, explicitConfigPath(opts))
	if err != nil {
		return conductError(stderr, fmt.Errorf("reload: %w", err))
	}
	worker, err := hubWorkerMode(cfg, flags.hubMode)
	if err != nil {
		return conductError(stderr, err)
	}
	st := store.New(cfg, nil)
	var hubWorker *scheduler.HubWorker
	if worker {
		hubWorker = scheduler.NewHubWorker()
	}
	// [update] follow = "hub": the release watch steps the follower and the
	// hub client offers it the hub's targets and drains the worker for them.
	fleet := fleetFollowFor(watch, opts, cfg, hubWorker)
	seams := seamsFor(cfg, st, opts, session, !flags.noRevive, releaseWatchFor(watch, opts, cfg, fleet))
	if worker {
		// Before the usage and hub wiring, which compose around these seams.
		applyHubWorker(&seams, hubWorker)
		stderrQuietly(config.Program + ": hub worker mode: running only the leases lotan-server dispatches; no local bead selection")
	}
	// The Antigravity poller exists before the usage wiring, which observes
	// the antigravity-gemini provider through it; it starts only on conduct.
	var agy *conductor.AgyUsage
	if observesAgyUsage(cfg) {
		agy = conductor.NewAgyUsage(cfg, stderrQuietly)
	}
	wiring := usageWiringFor(cfg, agy, stderrQuietly)
	applyUsageWiring(&seams, cfg, wiring)
	applyAgyFallbackWiring(&seams, cfg)
	if wiring != nil {
		// The usage role is decided only once this process wins its local
		// election: PrepareConduct tries the user-wide lease once (the holder
		// is the writer, anyone else follows and retries every poll),
		// OnConduct starts the worker after ConductStart, and Restart drains
		// it before a reload exec.
		seams.PrepareConduct = wiring.prepare
		seams.OnConduct = wiring.start
		seams.Restart = wiring.restart
	}
	if agy != nil {
		seams.AgyCrossFamily = agy.CrossFamily
		onConduct, restart := seams.OnConduct, seams.Restart
		if restart == nil {
			restart = reload.Restart
		}
		seams.OnConduct = func() {
			if onConduct != nil {
				onConduct()
			}
			scheduler.SharedLive(telemetry.Current()).SetAgyQuota(agy.Current)
			agy.Start()
		}
		seams.Restart = func(argv []string) error {
			agy.Stop()
			err := restart(argv)
			agy.Start() // exec returned: keep polling in the surviving conductor
			return err
		}
		defer agy.Stop()
	}
	// The hub client runs only while this process conducts; it is best
	// effort and never changes the run's exit code or ticks.
	stopHub := hubRoleFor(&seams, cfg, hubWorker, fleet, stderrQuietly)
	defer stopHub()
	// Deferred before Run, so every return — a refusal, a ConductStart
	// failure, the end of the run — drains the worker and releases the lease.
	defer wiring.stop()
	code, err := conductorRun(cfg, st, seams, interval, flags.maxTicks, opts.json, flags.verbose, registration)
	if err != nil {
		return conductError(stderr, err)
	}
	return code
}

func runTickSubcommand(argv []string, opts options, rawSession string, stdout, stderr io.Writer) int {
	var flags conductTickFlags
	fs := conductTickFlagSet(&flags)
	if code, ok := parseNoPositional(fs, argv, tickUsage, stdout, stderr); !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return conductError(stderr, err)
	}
	if err := refuseWorkerTick(cfg); err != nil {
		return conductError(stderr, err)
	}
	session, err := sessionName(rawSession, cfg)
	if err != nil {
		return conductError(stderr, err)
	}
	execution := tickExecution{
		cfg: cfg, commandOptions: opts, flags: flags, session: session,
		store: store.New(cfg, nil), stderr: stderr,
	}
	registered, anomalies := fleets.Scan(cfg.StateDir)
	if len(registered) != 0 {
		return execution.runRegistered()
	}
	return execution.runDirect(anomalies)
}

func (e tickExecution) runRegistered() int {
	seams := seamsFor(e.cfg, e.store, e.commandOptions, e.session, !e.flags.noRevive, nil)
	// The one Antigravity probe comes first: the usage wiring observes the
	// antigravity-gemini provider through it. The wiring is built but never
	// started: a one-shot tick has no snapshot observation, so the persisted
	// ledger state applies to the snapshot-backed providers.
	agy := probeAgyOnce(e.cfg)
	applyUsageWiring(&seams, e.cfg, usageWiringFor(e.cfg, agy, stderrQuietly))
	applyAgyFallbackWiring(&seams, e.cfg)
	if agy != nil {
		seams.AgyCrossFamily = agy.CrossFamily
	}
	outcome, err := conductorRotateOnce(e.cfg, e.store, seams, e.commandOptions.json, e.flags.verbose)
	if err != nil {
		return conductError(e.stderr, err)
	}
	for _, owner := range outcome.HealthyOwners {
		health.CloseStaleEpisode(e.store, owner)
	}
	return outcome.Code
}

// directScheduler builds the one-shot tick's scheduler, bound to the
// endpoint (muxEndpoint) the backend, session and env resolve to. It runs no
// multiplexer command.
func (e tickExecution) directScheduler(env map[string]string) (*scheduler.Scheduler, error) {
	env = processEnvIfNil(env)
	backend, err := multiplexer.Detect(e.commandOptions.multiplexer, e.cfg.Multiplexer.Backend, env)
	if err != nil {
		return nil, err
	}
	mux, err := newMultiplexer(e.cfg, backend, e.session, env)
	if err != nil {
		return nil, err
	}
	return buildScheduler(e.cfg, mux, muxEndpoint(backend, e.session, env), e.store, !e.flags.noRevive, explicitConfigPath(e.commandOptions), nil, nil)
}

// diagnose writes one diagnostic line to the stderr the command was handed,
// deliberately ignoring a closed stream. The unregistered tick reports through
// it rather than stderrQuietly so its stream stays the caller's to assert.
func (e tickExecution) diagnose(message string) {
	_, _ = fmt.Fprintln(e.stderr, message)
}

func (e tickExecution) runDirect(anomalies []string) int {
	for _, anomaly := range anomalies {
		e.diagnose("fleet registry: " + anomaly)
	}
	scheduler.SetFleetWideGauges(scheduler.SharedLive(telemetry.Current()), e.store,
		directHostProbe(), events.Utcnow())
	env := zellij.EnvironMap()
	sched, err := e.directScheduler(env)
	if err != nil {
		e.diagnose(err.Error())
		return exitError
	}
	if agy := probeAgyOnce(e.cfg); agy != nil {
		sched.AgyCrossFamily = agy.CrossFamily
	}
	report, err := directTick(sched)
	if err != nil {
		e.diagnose(err.Error())
		return exitError
	}
	health.CloseStaleEpisode(e.store, report.Owns)
	emit(report.Document(), renderReport(report, e.flags.verbose), e.commandOptions.json)
	if len(report.Errors) != 0 {
		return exitTickFailed
	}
	return exitOK
}

func runLoopSubcommand(argv []string, opts options, rawSession string, stdout, stderr io.Writer) int {
	var flags conductFlags
	fs := conductLoopFlagSet(&flags)
	if code, ok := parseNoPositional(fs, argv, loopUsage, stdout, stderr); !ok {
		return code
	}
	cfg, err := buildConductConfig(opts)
	if err != nil {
		return conductError(stderr, err)
	}
	intervalCode := conductValidateInterval(flags, stderr)
	if intervalCode != exitOK {
		return intervalCode
	}
	// Before the fleet registers: a worker that cannot run as one must exit
	// before anything is written or ticked.
	if _, err := hubWorkerMode(cfg, flags.hubMode); err != nil {
		return conductError(stderr, err)
	}
	registration, err := conductLoopRegistration(cfg, opts.multiplexer, rawSession)
	if err != nil {
		return conductError(stderr, err)
	}
	return runConduct(cfg, opts, rawSession, flags, registration, stderr)
}

func runServeSubcommand(argv []string, opts options, rawSession string, stdout, stderr io.Writer) int {
	var parsed conductServeFlags
	fs := conductServeFlagSet(&parsed)
	if code, ok := parseNoPositional(fs, argv, serveUsage, stdout, stderr); !ok {
		return code
	}
	cfg, err := buildConductConfig(opts)
	if err != nil {
		return conductError(stderr, err)
	}
	flags := parsed.conductFlags
	if code := conductValidateInterval(flags, stderr); code != exitOK {
		return code
	}
	session, err := sessionName(rawSession, cfg)
	if err != nil {
		return conductError(stderr, err)
	}
	if err := requireServeSession(cfg, opts.multiplexer, session, zellij.EnvironMap()); err != nil {
		return conductError(stderr, err)
	}
	domain := fleetRegistryName(cfg)
	tab := strings.TrimSpace(parsed.tab)
	if tab == "" {
		tab = conductDefaultTab(cfg, domain)
	}
	reg := conductRegistration(domain, tab, nil, fleets.SourceServe)
	return runConduct(cfg, opts, rawSession, flags, &reg, stderr)
}

func runAttachSubcommand(argv []string, opts options, rawSession string, stdout, stderr io.Writer) int {
	var parsed conductAttachFlags
	fs := conductAttachFlagSet(&parsed)
	if code, ok := parseNoPositional(fs, argv, attachUsage, stdout, stderr); !ok {
		return code
	}
	if handled, code := dispatchWorkerAttach(fs, parsed, opts, stdout, stderr); handled {
		return code
	}
	cfg, err := buildConductConfig(opts)
	if err != nil {
		return conductError(stderr, err)
	}
	flags := parsed.conductFlags
	if code := conductValidateInterval(flags, stderr); code != exitOK {
		return code
	}
	level, err := attachMaxPriorityLevel(parsed.maxPriority)
	if err != nil {
		return conductError(stderr, err)
	}
	session, err := sessionName(rawSession, cfg)
	if err != nil {
		return conductError(stderr, err)
	}
	env := zellij.EnvironMap()
	paneID, bound, err := attachBoundHomePane(cfg, opts.multiplexer, session, env)
	if err != nil {
		return conductError(stderr, err)
	}
	domain := fleetRegistryName(cfg)
	reg := conductRegistration(domain, conductDefaultTab(cfg, domain), &paneID, fleets.SourceAttach)
	reg.HomePaneSession = zellijHomeSession(bound, env)
	reg.MaxPriority = level
	return runConduct(cfg, opts, rawSession, flags, &reg, stderr)
}

// attachMaxPriorityLevel validates the optional --max-priority flag: nil when
// unset, a pointer to the value when in range, else the operator-facing error.
//
// The range rule is fleets.RequireMaxPriority's; only its error is replaced.
// That error names the registry key and wraps fleets.ErrInvalidRegistration,
// where the operator typed the flag, so the message here names the flag
// instead. Its wording is pinned operator output: do not change it.
func attachMaxPriorityLevel(flag conductOptionalInt) (*int, error) {
	if !flag.set {
		return nil, nil
	}
	if err := fleets.RequireMaxPriority(flag.value); err != nil {
		return nil, fmt.Errorf("--max-priority must be an integer %d-%d, got %d",
			fleets.MinPriorityLevel, fleets.MaxPriorityLevel, flag.value)
	}
	level := flag.value
	return &level, nil
}

// singleFleetRegistryName is the name the one fleet's registration is stored
// under when the configuration's single-fleet identity is unnamed (it always is
// today). The registry is still keyed by a name until the fleets registry is
// trimmed; this is the name a loop on a released earlier binary registered
// under for this repository, so that registration is honoured, not orphaned.
const singleFleetRegistryName = config.FleetRegistryName

// fleetRegistryName is the name the repository's one fleet registers under: the
// configuration's resolved single-fleet identity (config.SingleFleet) when it
// carries a name, else singleFleetRegistryName. A tab, workspace or terminal
// name never names the fleet.
func fleetRegistryName(cfg config.Config) string {
	if fleet, _ := cfg.SingleFleet(); fleet.Domain != "" {
		return fleet.Domain
	}
	return singleFleetRegistryName
}

// fleetDomain is the ownership domain the repository's one fleet stamps on the
// runs it owns, read through config.SingleFleet: "" today, the un-scoped fleet
// that owns every run and stamps none.
func fleetDomain(cfg config.Config) string {
	fleet, _ := cfg.SingleFleet()
	return fleet.Domain
}

// conductDefaultTab is the tab base a registration takes when none is stated:
// the repository root's basename (so two repositories on one host never share a
// fleet by default), else the domain's default tab base.
func conductDefaultTab(cfg config.Config, domain string) string {
	return fleets.RepoTabBase(cfg.RepoRoot, domain)
}

func conductRegistration(domain, tab string, paneID *string, source string) fleets.Registration {
	tab = strings.TrimSpace(tab)
	if tab == "" {
		tab = fleets.DefaultTabBase(domain)
	}
	now := events.FormatTS(events.Utcnow())
	return fleets.Registration{Domain: domain, TabBase: tab, HomePaneID: paneID,
		Source: source, RegisteredAt: now, UpdatedAt: now}
}

func conductValidateInterval(flags conductFlags, stderr io.Writer) int {
	if !flags.interval.set {
		return exitOK
	}
	if _, err := config.RequireSleepSeconds(flags.interval.value, "--interval"); err != nil {
		return conductError(stderr, err)
	}
	return exitOK
}

func conductError(stderr io.Writer, err error) int {
	if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
		return exitUsage
	}
	return exitError
}

// agyOnPath reports whether the agy CLI resolves on PATH; a variable so tests
// can stand it in.
var agyOnPath = func() bool {
	_, err := exec.LookPath(config.WorkerHarnessAgy)
	return err == nil
}

// applyAgyFallbackWiring binds the conductor's google-ai-ultra -> agy fallback
// evaluation: the user-wide latch file and the agy availability check. It
// binds nothing when the fallback can never apply (API billing, no
// google-ai-ultra auth key, or agy_fallback = "off"), so the layout is only
// resolved when it matters. An unresolvable layout leaves the latch unread:
// only agy_fallback = "force" can then engage the fallback.
func applyAgyFallbackWiring(seams *conductor.Seams, cfg config.Config) {
	if !agyFallbackApplies(cfg) {
		return
	}
	if layout, err := config.ResolveLayout(cfg.RepoRoot); err == nil {
		seams.AgyFallbackPath = layout.AgyFallbackPath
	} else {
		stderrQuietly("agy fallback: cannot resolve the private layout, the latch file is not read: " + err.Error())
	}
	seams.AgyAvailable = agyOnPath
}

// agyFallbackApplies reports whether the google-ai-ultra -> agy fallback can
// ever apply: subscription billing, a google-ai-ultra auth key, and
// agy_fallback not "off".
func agyFallbackApplies(cfg config.Config) bool {
	u := cfg.Usage
	return !u.APIMode() && slices.Contains(u.AuthKeys, events.ProviderGoogleAIUltra) && u.AgyFallback != config.UsageAgyFallbackOff
}

// agyFallbackLatchPath is the latch file the scheduler feeds rate-limited
// google-ai-ultra exits into, resolved once per scheduler (never per tick):
// "" when the fallback cannot apply or the layout does not resolve.
func agyFallbackLatchPath(cfg config.Config) string {
	if !agyFallbackApplies(cfg) {
		return ""
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		return ""
	}
	return layout.AgyFallbackPath
}

func observesAgyUsage(cfg config.Config) bool {
	return cfg.Usage.Mode != config.UsageModeAPI &&
		(cfg.Antigravity.PublishMixedCache || cfg.Worker.HasHarness(config.WorkerHarnessAgy))
}

func probeAgyOnce(cfg config.Config) *conductor.AgyUsage {
	if !observesAgyUsage(cfg) {
		return nil
	}
	agy := conductor.NewAgyUsage(cfg, stderrQuietly)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	agy.Probe(ctx)
	scheduler.SharedLive(telemetry.Current()).SetAgyQuota(agy.Current)
	return agy
}
