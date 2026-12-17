package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

const supervisorRunVerb = "run"

// supervisorHarness builds the harness driver for [supervisor.runtime]. A
// package var so tests can substitute a scripted driver for `pi --mode rpc`.
var supervisorHarness = func(rt config.SupervisorRuntime, home string) supervisorrun.HarnessDriver {
	return supervisorrun.NewPiRPCDriver(supervisorrun.PiRPCConfigFromRuntime(rt, home))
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

// runSupervisorRun implements `supervisor run [--id ID]`: the managed
// supervisor runtime. It runs the harness and the deterministic loops, serves
// the local attach socket, connects outbound to the hub when [server] is
// enabled, and on SIGINT/SIGTERM stops the harness, closes the socket and
// deregisters from the local supervisor registry.
func runSupervisorRun(argv []string, opts options, stdout, stderr io.Writer) int {
	var id string
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorRunVerb)
	fs.StringVar(&id, "id", "", "stable supervisor id (default: the host name)")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor run: %v\n", config.Program, err)
		return exitError
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fail(err)
	}
	runtimeCfg, err := config.LoadSupervisorRuntime(home)
	if err != nil {
		return fail(err)
	}
	server, err := config.LoadServer(home)
	if err != nil {
		return fail(err)
	}
	if id == "" {
		id = defaultSupervisorID()
	}
	var plugins supervisorrun.PluginRegistry
	if supervisorInRepoScope(opts) {
		// Fail fast on a config that does not load; the registry then
		// reloads it on every poll so plugin changes recycle the session.
		if _, err := resolveConfig(opts); err != nil {
			return fail(err)
		}
		plugins = supervisorrun.NewLivePluginRegistry(func(context.Context) (config.Config, error) { return resolveConfig(opts) })
	}

	logf := func(format string, args ...any) {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor run: %s\n", config.Program, fmt.Sprintf(format, args...))
	}
	// The six deterministic flows run in Go on their cadence; only their
	// exceptions wake the LLM. The flow settings are read once at start: a
	// change to a flow's table takes effect on the next `supervisor run`.
	flowCfg, err := supervisorFlowConfig(opts, home)
	if err != nil {
		return fail(err)
	}
	flows, err := newSupervisorFlowKit(flowCfg, home, server, logf)
	if err != nil {
		return fail(err)
	}
	store := supervisorrun.NewStore(home)
	feed := supervisorrun.NewFeed()
	host, _ := os.Hostname()
	pane := detectSupervisorPane("", os.Getenv)
	entry := supervisor.Entry{
		SupervisorID: id, Host: host, TerminalID: pane.terminalID,
		TerminalMachine: defaultSupervisorMachine, MuxBackend: string(pane.backend), Session: pane.session,
	}

	rc := supervisorrun.RunnerConfig{
		SupervisorID:   id,
		Runtime:        runtimeCfg,
		Driver:         supervisorHarness(runtimeCfg, home),
		Store:          store,
		Plugins:        plugins,
		Flows:          flows.Registry,
		FlowEnv:        flows.Env,
		LocalHeartbeat: supervisorrun.RegistryHeartbeat(home, entry),
		OnEvent:        feed.OnDriverEvent,
		OnWake:         feed.OnWake,
		Logf:           logf,
	}
	if runtimeCfg.VaultRenewEnabled {
		logf("vault_renew_enabled is set but no Vault renewer is wired; token renewal is skipped")
	}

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
	if server.Enabled {
		bridge, err = supervisorrun.NewHubBridge(supervisorrun.HubBridgeConfig{
			Address:      server.Address,
			Token:        lazyHubToken(server.TokenFile, func(msg string) { logf("%s", msg) }),
			SupervisorID: id,
			Host:         host,
			Feed:         feed,
			Dispatcher:   dispatcher,
			Logf:         logf,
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
	_, _ = fmt.Fprintf(stdout, "supervisor %s running; attach with: %s supervisor attach --id %s\n", id, config.Program, id)
	runErr := runner.Run(ctx)
	cancel()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	switch {
	case failure != nil:
		return fail(failure)
	case runErr != nil && !errors.Is(runErr, context.Canceled):
		return fail(runErr)
	}
	return exitOK
}
