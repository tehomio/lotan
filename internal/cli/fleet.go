package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/budget"
	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/headless"
	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/notify"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/tmux"
	"github.com/tehomio/lotan/internal/worktreesweep"
	"github.com/tehomio/lotan/internal/zellij"
)

// herdrRunner runs the CLI of every herdr client constructMultiplexer builds,
// session-bound (newMultiplexer) and ambient (newAmbientMultiplexer) alike. Nil
// means the real process runner; tests replace it so no herdr is ever spawned.
var herdrRunner process.Runner

// zellijRunner runs the CLI of every zellij client constructMultiplexer builds,
// session-bound (newMultiplexer) and ambient (newAmbientMultiplexer) alike. Nil
// is the real runner (process.Default); tests install a scripted one.
var zellijRunner process.Runner

// herdrCoreRunner runs the hc CLI of every herdr-core client
// constructMultiplexer builds. Nil means the real process runner
// (process.Default); tests install herdrcore.NewFakeHC() so no hc is ever
// spawned. herdr-core takes no session: no session reaches this runner's argv,
// and the client's endpoint is herdrcore.Endpoint(env).
var herdrCoreRunner process.Runner

// tmuxRunner runs the CLI of every tmux client constructMultiplexer builds. Nil
// is the real runner (process.Default); tests install a scripted one.
var tmuxRunner process.Runner

// headlessEndpoint is the scheduler's MuxEndpoint on the headless backend,
// which has no server to identify: the panes are subprocesses of the host.
const headlessEndpoint = "headless"

// muxEndpoint identifies the multiplexer server a backend's client drives, the
// scheduler's MuxEndpoint. herdr-core takes no session, so its endpoint is
// herdrcore.Endpoint(env) and session is ignored; tmux's is the server socket
// $TMUX names; headless has no server; zellij and herdr keep
// herdr.Endpoint(session, env), byte for byte what they always recorded.
func muxEndpoint(backend multiplexer.Backend, session string, env map[string]string) string {
	switch backend {
	case multiplexer.BackendHerdrCore:
		return herdrcore.Endpoint(env)
	case multiplexer.BackendTmux:
		return tmux.Endpoint(env)
	case multiplexer.BackendHeadless:
		return headlessEndpoint
	}
	return herdr.Endpoint(session, env)
}

// buildMultiplexer resolves the backend the flag, the [multiplexer] backend
// and env select, then constructs its client. It is for call sites that need
// one client; a site that needs several resolves once with multiplexer.Detect
// and calls newMultiplexer (or newAmbientMultiplexer) per client, so every
// client shares one backend. An empty session leaves session discovery to env.
func buildMultiplexer(cfg config.Config, flag, session string, env map[string]string) (multiplexer.Client, error) {
	env = processEnvIfNil(env)
	backend, err := multiplexer.Detect(flag, cfg.Multiplexer.Backend, env)
	if err != nil {
		return nil, err
	}
	return newMultiplexer(cfg, backend, session, env)
}

// processEnvIfNil returns env, or the process environment when env is nil, so a
// client is validated against exactly the map it is constructed with (herdr.NewCLI
// and zellij.NewCLI fall back to the process environment on nil themselves).
func processEnvIfNil(env map[string]string) map[string]string {
	if env == nil {
		return zellij.EnvironMap()
	}
	return env
}

// newMultiplexer constructs the real client for an already-resolved backend.
// A nil env means the process environment.
// Its one failure is an env-derived herdr session: with session empty, this
// client runs verbs and herdr would receive env[herdr.EnvSession] as
// `--session`, so a value config.RequireSessionName rejects is refused here.
// The check is herdr's alone: herdr-core has no sessions, so on herdr-core any
// session (flag, [zellij] session or env) is accepted and never reaches hc.
func newMultiplexer(cfg config.Config, backend multiplexer.Backend, session string, env map[string]string) (multiplexer.Client, error) {
	env = processEnvIfNil(env)
	if backend == multiplexer.BackendHerdr && session == "" {
		if _, err := config.RequireSessionName(env[herdr.EnvSession], herdr.EnvSession); err != nil {
			return nil, err
		}
	}
	return constructMultiplexer(cfg, backend, session, env), nil
}

// ambientMultiplexer is the only thing an ambient client may answer: whether
// this process was launched inside the multiplexer. Both answers read env
// alone and run no multiplexer verb, so no session ever reaches an argv.
type ambientMultiplexer interface {
	Inside() bool
	RequireInside() error
}

// ambientClient is what newAmbientMultiplexer returns: the backend client is held in an
// unexported field and only Inside and RequireInside are exposed, so no type assertion can
// widen an ambient value back into a client whose unchecked env session would reach
// herdr's "--session". That guarantee holds only OUTSIDE package main: code in this
// package can still read a.client directly, so nothing but Inside and RequireInside may.
type ambientClient struct{ client multiplexer.Client }

func (a ambientClient) Inside() bool         { return a.client.Inside() }
func (a ambientClient) RequireInside() error { return a.client.RequireInside() }

// newAmbientMultiplexer constructs the client that answers "are we inside?"
// for an already-resolved backend. It skips the env-session check
// newMultiplexer applies: the returned ambientClient type cannot run a verb
// (the narrow TYPE, not just the interface, is the guarantee), so an env
// session it carries never becomes herdr's "--session", and an operator's
// explicit session must not be refused over an env value it overrides.
func newAmbientMultiplexer(cfg config.Config, backend multiplexer.Backend, env map[string]string) ambientMultiplexer {
	return ambientClient{client: constructMultiplexer(cfg, backend, "", env)}
}

// seamMultiplexers holds buildSeams' ambient and session-bound clients, or the error that
// kept them from being built. Its accessors are the only way to reach the clients and
// return that error instead of a nil client, so a seam that forgets to check it fails
// with the error rather than a nil-pointer panic.
type seamMultiplexers struct {
	backend multiplexer.Backend
	ambient ambientMultiplexer
	bound   multiplexer.Client
	err     error
}

func resolveSeamMultiplexers(cfg config.Config, flag, session string, env map[string]string) seamMultiplexers {
	backend, err := multiplexer.Detect(flag, cfg.Multiplexer.Backend, env)
	if err != nil {
		return seamMultiplexers{err: err}
	}
	bound, err := newMultiplexer(cfg, backend, session, env)
	if err != nil {
		return seamMultiplexers{err: err}
	}
	return seamMultiplexers{backend: backend, ambient: newAmbientMultiplexer(cfg, backend, env), bound: bound}
}

// scheduler returns the client the scheduler drives: inside checks answered by the
// ambient client, every operation by the session-bound one.
func (m seamMultiplexers) scheduler() (buildSessionClient, error) {
	if m.err != nil {
		return buildSessionClient{}, m.err
	}
	return buildSessionClient{ambient: m.ambient, operations: m.bound}, nil
}

// operations returns the session-bound client.
func (m seamMultiplexers) operations() (multiplexer.Client, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.bound, nil
}

// constructMultiplexer builds the backend's client with no validation; callers
// go through newMultiplexer or newAmbientMultiplexer. The herdr client keeps
// its fresh root panes in cfg.StateDir (herdr.FreshStateFilename). The
// herdr-core client takes no session — session is dropped, never passed to
// any hc command — and its endpoint is herdrcore.Endpoint(env) (muxEndpoint).
// The tmux client is bound to session when one is named; the headless client
// keeps its panes under cfg.StateDir and runs no multiplexer command at all.
func constructMultiplexer(cfg config.Config, backend multiplexer.Backend, session string, env map[string]string) multiplexer.Client {
	switch backend {
	case multiplexer.BackendHerdr:
		return herdr.NewCLIWithState(herdrRunner, session, env, cfg.Multiplexer.PanesPerTab, cfg.StateDir)
	case multiplexer.BackendHerdrCore:
		return herdrcore.NewCLI(herdrCoreRunner, env, cfg.Multiplexer.PanesPerTab, scheduler.MarkersOf(cfg).Known()).
			WithSpace(cfg.Multiplexer.Space)
	case multiplexer.BackendTmux:
		return tmux.NewCLI(tmuxRunner, session, env, cfg.Multiplexer.PanesPerTab)
	case multiplexer.BackendHeadless:
		return headless.NewClient(cfg.StateDir, conductDefaultTab(cfg, fleetRegistryName(cfg)))
	}
	return zellij.Adapt(zellij.NewCLI(zellijRunner, session, env))
}

// buildSessionClient keeps the two meanings of "inside" separate when an
// operator names a detached session. Only the ambient client may answer
// whether this process was launched inside the multiplexer; every operation
// is routed to the explicitly session-bound client.
type buildSessionClient struct {
	ambient    ambientMultiplexer
	operations multiplexer.Client
}

var _ multiplexer.Client = buildSessionClient{}

func (c buildSessionClient) Inside() bool                { return c.ambient.Inside() }
func (c buildSessionClient) RequireInside() error        { return c.ambient.RequireInside() }
func (c buildSessionClient) HomePaneID() (string, error) { return c.operations.HomePaneID() }
func (c buildSessionClient) PaneIDFromEnv(env map[string]string) string {
	return c.operations.PaneIDFromEnv(env)
}
func (c buildSessionClient) Snapshot() (multiplexer.Snapshot, error) {
	return c.operations.Snapshot()
}
func (c buildSessionClient) Layout() multiplexer.Layout { return c.operations.Layout() }
func (c buildSessionClient) DumpScreen(paneID string) (string, error) {
	return c.operations.DumpScreen(paneID)
}
func (c buildSessionClient) NewGroup(name, cwd string) (multiplexer.GroupID, error) {
	return c.operations.NewGroup(name, cwd)
}
func (c buildSessionClient) NewTab(group multiplexer.GroupID, name, cwd string) (multiplexer.TabID, error) {
	return c.operations.NewTab(group, name, cwd)
}
func (c buildSessionClient) NewPane(
	tabID multiplexer.TabID, name string, argv []string, cwd string, closeOnExit bool,
) (string, error) {
	return c.operations.NewPane(tabID, name, argv, cwd, closeOnExit)
}
func (c buildSessionClient) RenamePane(paneID, name string) error {
	return c.operations.RenamePane(paneID, name)
}
func (c buildSessionClient) RenameTab(tabID multiplexer.TabID, name string) error {
	return c.operations.RenameTab(tabID, name)
}
func (c buildSessionClient) RenameHome(paneID, name string) error {
	return c.operations.RenameHome(paneID, name)
}
func (c buildSessionClient) FocusPane(paneID string) error {
	return c.operations.FocusPane(paneID)
}
func (c buildSessionClient) WriteChars(paneID, text string) error {
	return c.operations.WriteChars(paneID, text)
}

// ServerInstance is the instance of the server operations reach, never ambient.
func (c buildSessionClient) ServerInstance(reuse bool) (string, error) {
	return c.operations.ServerInstance(reuse)
}

func (c buildSessionClient) ClosePane(paneID, restoreFocusTo string) error {
	return c.operations.ClosePane(paneID, restoreFocusTo)
}

// buildScheduler constructs the bare production scheduler used both by the
// conductor seam and by one-shot commands.
func buildScheduler(
	cfg config.Config,
	mux multiplexer.Client,
	muxEndpoint string,
	st *store.Store,
	revive bool,
	explicitConfig string,
	memoryProbe func() *pressure.Snapshot,
	scopeMemory scheduler.ScopeMemoryFunc,
) (*scheduler.Scheduler, error) {
	paths, err := reload.WatchedPaths(cfg, explicitConfig)
	if err != nil {
		return nil, fmt.Errorf("build scheduler source fingerprint: %w", err)
	}
	muxName, muxGroupNoun := muxWording(mux)
	bc := beads.NewCLIWithDir(nil, trackerDirFor(cfg))
	// An unresolvable layout leaves Roots nil: the committed checkout.
	var roots *assetroots.Roots
	if r, err := assetroots.Load(cfg); err == nil {
		roots = &r
	}
	return scheduler.New(scheduler.Options{
		Config:            cfg,
		Prices:            loadBudgetPrices(cfg),
		Roots:             roots,
		Mux:               mux,
		MuxEndpoint:       muxEndpoint,
		MuxName:           muxName,
		MuxGroupNoun:      muxGroupNoun,
		Beads:             bc,
		Forge:             forge.NewGitHub(cfg.Forge, nil, cfg.RepoRoot),
		Notifier:          notify.New(cfg.Notifications, emitErr),
		Store:             st,
		Revive:            &revive,
		Lifecycle:         scheduler.RepoLifecycle(cfg.RepoRoot),
		SourceFingerprint: reload.Fingerprint(paths),
		MemoryProbe:       memoryProbe,
		ScopeMemory:       scopeMemory,
		AgyFallbackPath:   agyFallbackLatchPath(cfg),
		// Always wired: the scheduler gates the sweep on [worktree] sweep_enabled,
		// so a hot config reload turns it on without rebuilding the scheduler.
		Sweeper: worktreesweep.New(worktreesweep.Deps{
			Config: &cfg,
			Store:  st,
			Beads:  bc,
		}),
		// Always wired: the scheduler gates the pass on [disk] enabled. The
		// worktree sweep is not a hook here (the tick's own sweep, phase 10.5,
		// has just run); the idle artifact strip is.
		Disk: newDiskManager(cfg, st, bc, false),
	}), nil
}

// loadBudgetPrices is the price table API spend caps price with: the embedded
// table under ~/.lotan/prices.toml and the repository's
// ~/.lotan/repos/<key>/prices.toml. It reads nothing unless a cap is active.
// An unreadable override is reported and the embedded table used, so a typo in
// a price file cannot stop the fleet; token caps do not depend on it.
func loadBudgetPrices(cfg config.Config) *pricing.PriceTable {
	if !budget.Enabled(cfg.Usage) {
		return nil
	}
	var paths []string
	if layout, err := config.ResolveLayout(cfg.RepoRoot); err == nil {
		paths = []string{filepath.Join(filepath.Dir(layout.UserConfigPath), "prices.toml"), filepath.Join(layout.RepoDir, "prices.toml")}
	}
	table, err := pricing.LoadPricesWithOverrides(paths...)
	if err != nil {
		_, _ = fmt.Fprintf(emitErr, "shachar: price overrides ignored: %v\n", err)
		if table, err = pricing.LoadPrices(); err != nil {
			return nil
		}
	}
	return &table
}

// muxWording is the scheduler's MuxName and MuxGroupNoun for the client mux:
// "herdr-core" and "fleet group" when it drives herdr-core (directly or as a
// buildSessionClient's operations), else both empty — the herdr wording the
// grouped-path messages always had, which zellij never reaches.
func muxWording(mux multiplexer.Client) (name, groupNoun string) {
	if c, ok := mux.(buildSessionClient); ok {
		mux = c.operations
	}
	if _, ok := mux.(*herdrcore.CLI); ok {
		return string(multiplexer.BackendHerdrCore), "fleet group"
	}
	return "", ""
}

// The production compactor is what MakeCompactor hands the conductor, so it
// must satisfy the conductor's per-domain Compactor (AfterTick and
// AlertHumanGated) at compile time, not only in a test.
var _ conductor.Compactor = (*compact.Compactor)(nil)

// buildCompactor constructs the production supervisor-pane compactor. The
// same instance resets the home pane (AfterTick) and delivers the human-gate
// alert (AlertHumanGated) into the pane it is bound to; under the conductor
// that is always the registry's home pane for the fleet. An empty homePaneID
// is the hand-run mode (the compact subcommand, which only resets): only an
// enabled compactor consults the launching pane environment.
func buildCompactor(
	cfg config.Config,
	mux multiplexer.Client,
	st *store.Store,
	homePaneID, domain string,
	env map[string]string,
) (*compact.Compactor, error) {
	if homePaneID == "" && cfg.Compact.Enabled {
		var err error
		homePaneID, err = mux.HomePaneID()
		if err != nil {
			return nil, err
		}
	}

	// Pass the whole scheduler process environment, inherited credentials
	// included. The compactor passes it to a subprocess through its runner
	// options; that program is selected by [compact] tokens_command and a
	// relative program is resolved against the repository root. Neither the
	// module-wide process.Options environment guard nor its taint analysis
	// covers this sink: the guard binds only the process package's own Options
	// type, and taint does not cross a call argument into a parameter (an
	// accepted false negative recorded by that guard).
	return compact.New(cfg, mux, st, compact.Options{
		HomePaneID: homePaneID,
		Domain:     domain,
		Env:        env,
		Notify:     stderrQuietly,
	})
}

// sessionName applies the CLI's session precedence. A whitespace-only flag is
// absent; a present flag is validated at this argv-producing boundary. The
// [zellij] session fallback is backend-independent: on herdr it is passed as
// --session and so outranks HERDR_SESSION (see docs/scheduler-multiplexer-herdr.md).
func sessionName(flagSession string, cfg config.Config) (string, error) {
	flagSession = strings.TrimSpace(flagSession)
	if flagSession != "" {
		return config.RequireSessionName(flagSession, "--session")
	}
	return strings.TrimSpace(cfg.Zellij.Session), nil
}

// explicitConfigPath returns the expanded extra configuration path, or empty
// when no extra layer was requested. buildConfig has already refused an
// unexpandable value before production reaches this helper.
func explicitConfigPath(opts options) string {
	if opts.config == "" {
		return ""
	}
	expanded, ok := expandUser(opts.config)
	if !ok {
		return opts.config
	}
	return expanded
}

// stderrQuietly writes one diagnostic to the package's replaceable stderr
// boundary and deliberately ignores a closed stream.
func stderrQuietly(message string) {
	_, _ = fmt.Fprintln(emitErr, message)
}

// notifyAlsoLogged returns a Notify that writes message through write and also emits it
// as a WARN log record through the providers current at call time
// (journalotel.LogNotify). domain is the one fleet's resolved identity
// (fleetDomain), "" for the un-scoped fleet; the notification is the fleet's, not a
// per-domain alert.
func notifyAlsoLogged(write func(string), domain string) func(string) {
	return func(message string) {
		write(message)
		journalotel.LogNotify(context.Background(), telemetry.Current(), domain, message)
	}
}

// buildSeams binds the conductor to production collaborators. Configuration
// and store are captured so every maker in one conductor shares one resolved
// world; the maker parameters are still accepted because they are part of the
// conductor capability.
func buildSeams(
	cfg config.Config,
	st *store.Store,
	opts options,
	session string,
	revive bool,
	watch reload.Poller,
) conductor.Seams {
	env := zellij.EnvironMap()
	mux := resolveSeamMultiplexers(cfg, opts.multiplexer, session, env)
	started := time.Now()
	// The conductor's session is the bound client's own (zellijHomeSession).
	// When the clients could not be built (mux.err) it stays "", but that is
	// not a silent "no session": the same error is what MakeScheduler and
	// MakeCompactor return, so no fleet is ever driven on the empty session.
	var homeSession string
	if bound, err := mux.operations(); err == nil {
		if s := zellijBoundSession(bound); s != nil {
			homeSession = *s
		}
	}

	return conductor.Seams{
		Session: homeSession,
		Signal:  fleets.KillSignal(),
		MakeScheduler: func(
			_ config.Config,
			memoryProbe func() *pressure.Snapshot,
			scopeMemory scheduler.ScopeMemoryFunc,
		) (conductor.Fleet, error) {
			schedulerMux, err := mux.scheduler()
			if err != nil {
				return nil, err
			}
			built, err := buildScheduler(
				cfg, schedulerMux, muxEndpoint(mux.backend, session, env), st, revive, explicitConfigPath(opts), memoryProbe, scopeMemory,
			)
			if err != nil {
				return nil, err
			}
			return conductor.SchedulerFleet{Scheduler: built}, nil
		},
		MakeCompactor: func(
			_ config.Config, _ *store.Store, homePaneID, domain string,
		) (conductor.Compactor, error) {
			bound, err := mux.operations()
			if err != nil {
				return nil, err
			}
			return buildCompactor(cfg, bound, st, homePaneID, domain, env)
		},
		Render: renderReport,
		Emit:   emit,
		Sleep: func(seconds float64) {
			time.Sleep(time.Duration(seconds * float64(time.Second)))
		},
		Clock:    func() float64 { return time.Since(started).Seconds() },
		Notify:   notifyAlsoLogged(stderrQuietly, fleetDomain(cfg)),
		Watch:    watch,
		Platform: limits.DefaultPlatform(),
		// Briefs live same-host supervisors when the supervisor skill surface changes.
		NotifySupervisorSkill: supervisorSkillNotifier(cfg, mux, homeSession, env),
	}
}

// trackerDirFor is where bd runs for cfg's repository: the externalized
// ~/.lotan/repos/<hash>/tracker of a consumer repository whose checkout has no
// .beads/, else the checkout (assetroots.Roots.TrackerDir, config.TrackerDir).
// A layout failure keeps the checkout.
func trackerDirFor(cfg config.Config) string {
	roots, err := assetroots.Load(cfg)
	if err != nil {
		return cfg.RepoRoot
	}
	return roots.TrackerDir
}
