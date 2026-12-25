package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/update"
)

const supervisorRunVerb = "run"

// supervisorHarness builds the harness driver for [supervisor.runtime]: the
// `agy acp` driver for harness "agy", the `pi --mode rpc` driver for "pi" and
// for any other value (config validation rejects one before this point). repoRoot
// is the enclosing repository, or "" outside one; the agy session is rooted at
// home either way. A package var so tests can substitute a scripted driver.
var supervisorHarness = func(rt config.SupervisorRuntime, home, repoRoot string) supervisorrun.HarnessDriver {
	if rt.Harness == config.SupervisorHarnessAgy {
		return supervisorrun.NewAgyACPDriver(supervisorrun.AgyACPConfigFromRuntime(rt, home, home, supervisorSkillAppend(home, repoRoot)))
	}
	return supervisorrun.NewPiRPCDriver(supervisorrun.PiRPCConfigFromRuntime(rt, home))
}

// supervisorSkillRel is the supervisor skill's path below a scope root.
const supervisorSkillRel = ".lotan/skills/lotan-supervisor.md"

// supervisorSkillPath resolves the lotan-supervisor.md an agy session reads
// below the core root (assetroots.Roots.CoreRoot): the Lotan source checkout's
// own copy, else the user core (~/.lotan/user-assets; a consumer checkout's
// copy is never read), else the legacy home-root user install, whichever
// exists first; when none does, the user core's path, where `lotan init`
// installs it.
func supervisorSkillPath(home, repoRoot string) string {
	userCore := filepath.Join(config.UserLayout(home).UserCoreRoot, supervisorSkillRel)
	var candidates []string
	if repoRoot != "" {
		if layout, err := config.ResolveLayout(repoRoot); err == nil && config.IsLotanSource(layout) {
			candidates = append(candidates, filepath.Join(layout.RepoRoot, supervisorSkillRel))
		}
	}
	candidates = append(candidates, userCore, filepath.Join(home, supervisorSkillRel))
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return userCore
}

// supervisorSkillAppend is the agy session's SystemPromptAppend: the harness
// has no slash-command skill loader at cwd = ~, so it names the skill file to
// follow and the plugin gate to consult.
func supervisorSkillAppend(home, repoRoot string) string {
	return fmt.Sprintf("You are the lotan supervisor. Read and follow the supervisor skill at %s. "+
		"Run `%s supervisor plugins --json` to learn which plugin skills are enabled, and use only those.",
		supervisorSkillPath(home, repoRoot), config.Program)
}

// supervisorSignalContext is the context a long-lived supervisor verb runs
// under: it ends on SIGINT or SIGTERM. A package var so tests can end it
// without signalling the test process.
var supervisorSignalContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// defaultSupervisorID is the id `supervisor run` and `supervisor attach` share
// when --id is omitted: this host's name, as for `supervisor heartbeat`.
func defaultSupervisorID() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	return host
}

// supervisorRunnerInputs is what buildSupervisorRunnerConfig composes the
// production runner from.
type supervisorRunnerInputs struct {
	Opts options
	Home string
	ID   string
	// Server is the user-global [server] table.
	Server config.Server
	// Config is supervisorFlowConfig's result: the layered config inside a
	// repository, else the user-global [supervisor] table alone.
	Config config.Config
	Driver supervisorrun.HarnessDriver
	Logf   func(string, ...any)
	Stderr io.Writer
}

// buildSupervisorRunnerConfig is the production RunnerConfig of `supervisor
// run`, shared with the contract test: the cadences, Vault and host-hygiene
// settings from Config.Supervisor, a Vault renewer and tmp cleaner when those
// plugins are enabled, the status collector, a live plugin registry in either
// scope, the full deterministic flow kit and the interactive prompt panes
// (supervisorPromptLauncher; nil when they are off). It fails only on static defects
// (an unusable Vault address, a path that cannot be expanded) and never dials
// anything. The heartbeats and the feed hooks are the caller's.
//
// With [server] enabled the supervisor is thin (the deterministic flows, the
// approvals and the Vault token live in lotan-server): the runner carries no
// flow, no ApprovalStore and, by default, no local Vault renewer (unless
// [supervisor.vault] local_renew_in_hub_mode = true is explicitly set), and
// reads fleet state from the Hub alone. Only the optional host-hygiene tmp
// cleaner stays local.
func buildSupervisorRunnerConfig(in supervisorRunnerInputs) (supervisorrun.RunnerConfig, error) {
	sup := in.Config.Supervisor
	store := supervisorrun.NewStore(in.Home)

	hub, err := newHubAPIClientFor(in.Server, true /* inRuntime */, in.ID, in.Logf, in.Stderr)
	if err != nil {
		return supervisorrun.RunnerConfig{}, err
	}
	thin := hub != nil
	var (
		targets targetResolver
		flows   supervisorFlowKit
	)
	if thin {
		targets = &hubClientTargets{hub: hub}
	} else {
		// The scope is already resolved in in.Config, so the resolver is bound to
		// it: left to its defaults it would call discoverRepo/runGit from the flow
		// goroutines, and runGit shares unsynchronised package state.
		local := &supervisorTargetResolver{
			opts: in.Opts, home: in.Home, hub: hub, logf: in.Logf,
			inRepo:      func(options) bool { return in.Config.RepoRoot != "" },
			resolveRepo: func(options) (config.Config, error) { return in.Config, nil },
		}
		if flows, err = newSupervisorFlowKitWithStore(in.Config, in.Home, in.Server, in.Logf, store, local, hub); err != nil {
			return supervisorrun.RunnerConfig{}, err
		}
		targets = local
	}

	promptLauncher := supervisorPromptLauncher(in.Config, in.Home, in.ID, in.Logf)
	// A question reaches the LLM through its triage wake whenever a pane or
	// the headless triage handles it, so the status loop does not wake for it.
	questionsHandled := promptLauncher != nil || sup.Runtime.QuestionTriageTimeoutSeconds >= 0
	rc := supervisorrun.RunnerConfig{
		SupervisorID: in.ID,
		Runtime:      sup.Runtime,
		Driver:       in.Driver,
		Store:        store,
		Plugins:      supervisorPluginRegistry(in.Opts, in.Home, in.Config.RepoRoot),
		HostHygiene:  sup.HostHygiene,
		Status:       &prodStatusCollector{targets: targets, hub: hub, logf: in.Logf, skipQuestionAnomalies: questionsHandled},
		Flows:        flows.Registry,
		FlowEnv:      flows.Env,
		Logf:         in.Logf,
		Prompts: supervisorrun.PromptConfig{
			Launcher:  promptLauncher,
			Questions: &prodPendingQuestions{targets: targets, hub: hub, logf: in.Logf},
			Command:   sup.Runtime.PromptCommand(),
			Program:   config.Program,
			Cwd:       in.Home,
			Harness:   sup.Runtime.Harness,
		},
	}
	// Test hook (Tier-1 integration suite) to shorten supervisorrun.FlowPollInterval.
	if raw := os.Getenv("LOTAN_SUPERVISOR_FLOW_POLL_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			rc.FlowPollInterval = d
		}
	}
	if (!thin || sup.Vault.LocalRenewInHubMode) && sup.Vault.Enabled {
		rc.VaultConfig = sup.Vault
		tokenFile := ""
		if sup.Vault.TokenFile != "" {
			if tokenFile, err = expandSupervisorPath("supervisor.vault.token_file", sup.Vault.TokenFile); err != nil {
				return supervisorrun.RunnerConfig{}, err
			}
		}
		renewer, err := supervisorrun.NewHTTPVaultRenewer(supervisorrun.HTTPVaultConfig{
			Address: sup.Vault.Address, TokenFile: tokenFile, Home: in.Home,
		})
		if err != nil {
			return supervisorrun.RunnerConfig{}, err
		}
		rc.Vault = renewer
	}
	if sup.HostHygiene.Enabled {
		dir := sup.HostHygiene.TmpDir
		if dir == "" {
			dir = os.TempDir()
		}
		if dir, err = expandSupervisorPath("supervisor.host_hygiene.tmp_dir", dir); err != nil {
			return supervisorrun.RunnerConfig{}, err
		}
		rc.Tmp = supervisorrun.NewTmpFSAt(dir)
	}
	return rc, nil
}

// hubClientTargets is the targetResolver of a thin supervisor: the live Hub
// clients and nothing local, so no repository, tracker or forge is ever read
// from this host.
type hubClientTargets struct{ hub *hubAPIClient }

func (r *hubClientTargets) Resolve(ctx context.Context) ([]supervisorTarget, error) {
	ctx, cancel := context.WithTimeout(ctx, supervisorHubQueryTimeout)
	defer cancel()
	list, err := r.hub.Clients(ctx)
	if err != nil {
		return nil, err
	}
	var out []supervisorTarget
	for _, c := range list.GetClients() {
		if c.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE {
			continue
		}
		out = append(out, supervisorTarget{RepoRoot: c.GetRepoRoot(), RepoKey: c.GetRepoKey(), ClientID: c.GetClientId(), Host: c.GetHost()})
	}
	return out, nil
}

// supervisorPluginRegistry is the live plugin registry of either scope: with a
// repoRoot it reloads that repository's layered config, with none the
// user-global [supervisor] table, so a plugin change recycles the session in
// both. The registry polls on the runner's goroutine while flows run, so the
// reload pins the repository instead of rediscovering it through runGit.
func supervisorPluginRegistry(opts options, home, repoRoot string) supervisorrun.PluginRegistry {
	if repoRoot != "" {
		if opts.repo == "" {
			opts.repo = repoRoot
		}
		return supervisorrun.NewLivePluginRegistry(func(context.Context) (config.Config, error) { return resolveConfig(opts) })
	}
	return supervisorrun.NewLivePluginRegistry(func(context.Context) (config.Config, error) {
		sup, err := config.LoadSupervisor(home)
		return config.Config{Supervisor: sup}, err
	})
}

// validateSupervisorStartup is the startup invariant: every enabled custom
// plugin's skill file resolves, and every enabled built-in plugin has its
// production backing wired into rc. Both are static checks on configuration
// and wiring; neither dials anything.
//
// A thin supervisor (thin) runs no flow, so the only built-in plugins it
// checks are host_hygiene and (when opted in via local_renew_in_hub_mode)
// vault; the others are server-side and are not checked here.
//
// A standalone supervisor started without a repository (repoRoot == "") must
// configure target_repo or channel_repos on every enabled mcp or http alert
// source so alerts cannot fail silently; repo-scoped configs inherit --repo.
func validateSupervisorStartup(rc supervisorrun.RunnerConfig, cfg config.Config, thin bool) error {
	if err := config.ValidateCustomPluginSkills(cfg.Supervisor, cfg.RepoRoot); err != nil {
		return err
	}
	if thin {
		sup := config.Supervisor{HostHygiene: cfg.Supervisor.HostHygiene}
		if cfg.Supervisor.Vault.LocalRenewInHubMode {
			sup.Vault = cfg.Supervisor.Vault
		}
		return supervisorrun.ValidateRunnerWiring(rc, sup)
	}
	if cfg.RepoRoot == "" && cfg.Supervisor.Alerts.Enabled {
		for _, name := range slices.Sorted(maps.Keys(cfg.Supervisor.Alerts.Sources)) {
			src := cfg.Supervisor.Alerts.Sources[name]
			if !src.Enabled || (src.Transport != "mcp" && src.Transport != "http") {
				continue
			}
			if strings.TrimSpace(src.TargetRepo) == "" && len(src.ChannelRepos) == 0 {
				return fmt.Errorf("supervisor.alerts.sources.%s: target_repo or channel_repos is required for transport %q without a repository", name, src.Transport)
			}
		}
	}
	return supervisorrun.ValidateRunnerWiring(rc, cfg.Supervisor)
}

// supervisorFleetRestart re-execs the supervisor onto the binary the fleet updater
// installed; a package var so tests never exec.
var supervisorFleetRestart = reload.Restart

// supervisorFollower is the supervisor's hub follow when the user-global
// [update] follow = "hub" and this is a release build; nil otherwise. The
// supervisor restarts last: after every following loop on the host runs the
// settled target, or, with no loop on the host, after it installed the target
// itself.
func supervisorFollower(home string, up config.Update, logf func(string, ...any)) *update.Follower {
	if up.Follow != config.UpdateFollowHub {
		return nil
	}
	if !update.WatchEligible(version) {
		logf("hub follow off: lotan %s is not a release build", version)
		return nil
	}
	// With no loop on the host the supervisor is the updater, and the user
	// assets are its to update: it has no repository of its own.
	user, err := install.Resolve(true, "")
	if err != nil {
		logf("hub follow off: %v", err)
		return nil
	}
	return update.NewFollower(update.FollowOptions{
		Dir:  fspath.PrivateRootUnder(home),
		Role: update.FollowSupervisor,
		Request: update.Request{
			Current: version, Targets: []install.Target{user}, KeepSnapshots: up.RollbackKeepSnapshots,
		},
		Notify:   func(m string) { logf("%s", m) },
		Interval: followInterval,
	})
}

// followFleet steps f every follow interval (f.Interval) until ctx ends or f says
// the supervisor restarts now; it then calls restart.
func followFleet(ctx context.Context, f *update.Follower, restart func()) {
	t := time.NewTicker(f.Interval())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if f.Step() {
				restart()
				return
			}
		}
	}
}

// reconcileStartupAlertMCPServers tidies the alert-source escalations at
// startup without raising any. Configuration alone never proves a source
// unreadable: a harness may get an MCP server from its own configuration (agy
// does), so a server absent from [supervisor.runtime.mcp_servers] is only
// logged. An alert source is reported unavailable when a poll really fails:
// the flow's poll-failed and stale-watermark wakes, or the supervisor LLM's
// record after its MCP poll failed, and that escalation is sev1. Startup
// resolves pre-upgrade three-segment `alerts|alert-source-unavailable|<source>`
// keys, and an open `<source>|mcp-server-missing` escalation when alerts are
// disabled, the source is no longer an enabled mcp source, or, under agy, the
// server is now configured in [supervisor.runtime.mcp_servers] or the record is
// one the startup config check of older versions raised (its recommendation
// names that table); a real poll failure is re-raised by the poll. Otherwise,
// and under other harnesses such as pi, an open mcp-server-missing escalation
// stays open: the LLM raised it after its poll failed.
func reconcileStartupAlertMCPServers(ctx context.Context, store *supervisorrun.Store, sup config.Supervisor, logf func(string, ...any)) {
	if store == nil {
		return
	}
	configured := make(map[string]bool, len(sup.Runtime.MCPServers))
	for _, s := range sup.Runtime.MCPServers {
		if name := strings.TrimSpace(s.Name); name != "" {
			configured[name] = true
		}
	}
	if sup.Alerts.Enabled && sup.Runtime.Harness == config.SupervisorHarnessAgy {
		for _, name := range slices.Sorted(maps.Keys(sup.Alerts.Sources)) {
			src := sup.Alerts.Sources[name]
			if src.Enabled && src.Transport == "mcp" && strings.TrimSpace(src.Server) != "" && !configured[src.Server] {
				logf("alerts: mcp source %q uses MCP server %q, which is not in [supervisor.runtime.mcp_servers]; the harness must provide it, and a failed poll will be reported", name, src.Server)
			}
		}
	}

	esc := supervisorrun.NewEscalationStore(store, nil)
	open, err := esc.List(ctx)
	if err != nil {
		logf("alerts: reading open escalations at startup: %v", err)
		return
	}
	const (
		// legacyStartupHint marks the records older startup checks raised
		// from configuration alone.
		legacyStartupHint  = "[[supervisor.runtime.mcp_servers]]"
		suffix             = "|" + supervisorflows.AlertsReasonMCPServerMissing
		legacySourcePrefix = supervisorflows.AlertsFlowName + "|" + supervisorflows.AlertsWakeSourceDown + "|"
	)
	for _, rec := range open {
		if rec.Flow != supervisorflows.AlertsFlowName {
			continue
		}
		// Prune pre-upgrade 3-segment `alerts|alert-source-unavailable|<source>`
		// keys (which lack `|<reason>`) so upgrades neither orphan them nor
		// duplicate alongside the current 4-segment keys.
		if rec.Kind == supervisorflows.AlertsWakeSourceDown &&
			strings.HasPrefix(rec.DedupKey, legacySourcePrefix) &&
			strings.Count(rec.DedupKey, "|") == 2 {
			if _, err := esc.Resolve(ctx, rec.ID, "legacy pre-upgrade key", true); err != nil {
				logf("alerts: resolving legacy alert-source-unavailable escalation %s: %v", rec.ID, err)
			} else {
				logf("alerts: resolved legacy pre-upgrade escalation %s (%s)", rec.ID, rec.DedupKey)
			}
			continue
		}
		if rec.Kind != supervisorflows.AlertsWakeSourceDown || !strings.HasSuffix(rec.Target, suffix) {
			continue
		}
		srcName := strings.TrimSuffix(rec.Target, suffix)
		why := ""
		switch src, ok := sup.Alerts.Sources[srcName]; {
		case !sup.Alerts.Enabled:
			why = "alerts are disabled"
		case !ok || !src.Enabled || src.Transport != "mcp":
			why = "the source is no longer an enabled mcp source"
		case sup.Runtime.Harness != config.SupervisorHarnessAgy:
		case strings.TrimSpace(src.Server) != "" && configured[src.Server]:
			why = "the MCP server is configured"
		case strings.Contains(rec.Recommendation, legacyStartupHint):
			why = "configuration alone does not make a source unavailable; a failed poll re-raises it"
		}
		if why == "" {
			continue
		}
		if _, err := esc.Resolve(ctx, rec.ID, "startup: "+why, true); err != nil {
			logf("alerts: resolving startup escalation %s for source %q: %v", rec.ID, srcName, err)
		} else {
			logf("alerts: resolved escalation %s for source %q: %s", rec.ID, srcName, why)
		}
	}
}

// runSupervisorRun implements `supervisor run [--id ID]`: the managed
// supervisor runtime. It runs the harness and the deterministic loops, serves
// the local attach socket, connects outbound to the hub when [server] is
// enabled, and on SIGINT/SIGTERM stops the harness, closes the socket and
// deregisters from the local supervisor registry. A supervisor that follows
// the hub's version shuts down the same way and re-execs itself onto the new
// binary once its follower says so.
func runSupervisorRun(argv []string, opts options, stdout, stderr io.Writer) int {
	code, restart := runSupervisorRunOnce(argv, opts, stdout, stderr)
	if !restart {
		return code
	}
	_, _ = fmt.Fprintf(stderr, "%s: supervisor run: restarting onto the fleet target\n", config.Program)
	if err := supervisorFleetRestart(nil); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor run: restart failed: %v\n", config.Program, term.ScrubTerminalText(err.Error()))
		return exitError
	}
	return code
}

// runSupervisorRunOnce is one supervisor run; restart reports that its
// follower asked for a restart onto the fleet target after a clean shutdown.
func runSupervisorRunOnce(argv []string, opts options, stdout, stderr io.Writer) (int, bool) {
	var id string
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorRunVerb)
	fs.StringVar(&id, "id", "", "stable supervisor id (default: the host name)")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code, false
	}
	fail := func(err error) (int, bool) {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor run: %v\n", config.Program, term.ScrubTerminalText(err.Error()))
		return exitError, false
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fail(err)
	}
	server, err := config.LoadServer(home)
	if err != nil {
		return fail(err)
	}
	// An invalid [update] table (such as follow = "hub" with auto_update =
	// true) ends the start, as it fails `lotan status`.
	up, err := config.LoadUpdate(home)
	if err != nil {
		return fail(err)
	}
	// flowCfg is the layered configuration inside a repository (its own
	// [supervisor.*] over the user-global one), else the user-global [supervisor]
	// table. Everything the runner reads from [supervisor] comes from it, so a
	// per-repo [supervisor.runtime] override takes effect. It is read once at
	// start: a change takes effect on the next `supervisor run`. A server-backed
	// (thin) supervisor never looks for a repository: it reads the user-global
	// table alone.
	var flowCfg config.Config
	if server.Enabled {
		sup, err := config.LoadSupervisor(home)
		if err != nil {
			return fail(err)
		}
		flowCfg.Supervisor = sup
	} else {
		if supervisorInRepoScope(opts) {
			migrateUserLayoutQuietly(opts)
		}
		if flowCfg, err = supervisorFlowConfig(opts, home); err != nil {
			return fail(err)
		}
	}
	if id == "" {
		id = defaultSupervisorID()
	}
	logf := func(format string, args ...any) {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor run: %s\n", config.Program, fmt.Sprintf(format, args...))
	}

	// Static config, wiring and skill-file defects end the start here, before
	// the harness or the socket exist. Nothing below dials Vault, the Hub or
	// GitHub, so an outage of those never prevents a start.
	rc, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{
		Opts: opts, Home: home, ID: id, Server: server, Config: flowCfg,
		Driver: supervisorHarness(flowCfg.Supervisor.Runtime, home, flowCfg.RepoRoot), Logf: logf, Stderr: stderr,
	})
	if err != nil {
		return fail(err)
	}
	if err := validateSupervisorStartup(rc, flowCfg, server.Enabled); err != nil {
		return fail(err)
	}
	store := rc.Store
	reconcileStartupAlertMCPServers(context.Background(), store, flowCfg.Supervisor, logf)
	feed := supervisorrun.NewFeed()
	host, _ := os.Hostname()
	pane := detectSupervisorPane("", os.Getenv)
	entry := supervisor.Entry{
		SupervisorID: id, Host: host, TerminalID: pane.terminalID,
		TerminalMachine: defaultSupervisorMachine, MuxBackend: string(pane.backend), Session: pane.session,
	}
	rc.LocalHeartbeat = supervisorrun.RegistryHeartbeat(home, entry)
	rc.OnEvent = feed.OnDriverEvent
	rc.OnWake = feed.OnWake

	// The bridge needs the runner's dispatcher and the runner needs the
	// bridge's heartbeat, so the heartbeat reaches the bridge through a
	// variable assigned once the runner exists.
	var bridge *supervisorrun.HubBridge
	if server.Enabled {
		rc.HubHeartbeat = func(ctx context.Context, now time.Time) error { return bridge.Heartbeat()(ctx, now) }
	}
	runner, err := supervisorrun.NewRunner(rc)
	if err != nil {
		return fail(err)
	}
	dispatcher := &supervisorrun.Dispatcher{Sink: runner, Store: store, Feed: feed}
	var follower *update.Follower
	if server.Enabled {
		tok, err := resolveSupervisorLazyHubToken(server, true /* inRuntime */, logf, stderr)
		if err != nil {
			return fail(err)
		}
		follower = supervisorFollower(home, up, logf)
		var onFleetTarget func(*hubpb.FleetTarget)
		if follower != nil {
			onFleetTarget = func(t *hubpb.FleetTarget) {
				if err := follower.Offer(hubclient.FleetTarget(t)); err != nil {
					logf("fleet target refused: %v", err)
				}
			}
		}
		bridge, err = supervisorrun.NewHubBridge(supervisorrun.HubBridgeConfig{
			Address:       server.Address,
			Token:         tok,
			SupervisorID:  id,
			Host:          host,
			Feed:          feed,
			Dispatcher:    dispatcher,
			Logf:          logf,
			OnFleetTarget: onFleetTarget,
		})
		if err != nil {
			return fail(err)
		}
	}
	attach, err := supervisorrun.NewAttachServer(supervisorrun.AttachConfig{
		Home: home, SupervisorID: id, Feed: feed, Dispatcher: dispatcher, Store: store, Logf: logf,
	})
	if err != nil {
		return fail(err)
	}

	// A live runner for this id owns the socket and the registry entry; a
	// second one must not start a harness or clobber that entry on exit.
	if c, err := net.DialTimeout("unix", config.SupervisorAttachSocketPath(home, id), time.Second); err == nil {
		_ = c.Close()
		return fail(fmt.Errorf("supervisor %q is already running", id))
	}

	ctx, stop := supervisorSignalContext()
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := supervisor.UpsertRegistry(home, entry, time.Now()); err != nil {
		logf("warning: local supervisor registry: %v", err)
	}
	// Deregister last, after the harness is stopped and the socket is gone.
	defer func() {
		if err := supervisor.RemoveRegistry(home, id, time.Now()); err != nil {
			logf("warning: local supervisor registry: %v", err)
		}
	}()

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		failure error
	)
	// Every component but the runner is auxiliary: a failure of the attach
	// socket ends the run, since an unattachable supervisor is misconfigured
	// (for instance another runner already owns the socket).
	spawn := func(name string, fatal bool, fn func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(ctx); err != nil && fatal {
				mu.Lock()
				if failure == nil {
					failure = fmt.Errorf("%s: %w", name, err)
				}
				mu.Unlock()
				cancel()
			}
		}()
	}
	spawn("attach socket", true, attach.Serve)
	spawn("state feed", false, func(c context.Context) error { feed.Watch(c, store, 0); return nil })
	if bridge != nil {
		spawn("hub bridge", false, bridge.Run)
	}
	var restart atomic.Bool
	if follower != nil {
		spawn("hub follow", false, func(c context.Context) error {
			followFleet(c, follower, func() { restart.Store(true); cancel() })
			return nil
		})
	}
	_, _ = fmt.Fprintf(stdout, "supervisor %s running; attach with: %s supervisor attach --id %s\n", id, config.Program, id)
	runErr := runner.Run(ctx)
	cancel()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	switch {
	case failure != nil:
		return fail(failure)
	case restart.Load():
		return exitOK, true
	case runErr != nil && !errors.Is(runErr, context.Canceled):
		return fail(runErr)
	}
	return exitOK, false
}
