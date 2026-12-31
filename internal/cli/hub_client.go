package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
)

// hubStopWait bounds how long stopping the hub client waits for it.
const hubStopWait = 2 * time.Second

// hubClientFor starts the conductor's hub client and returns its stop. A
// package var so tests can disable it (TestMain) or observe it.
var hubClientFor = startHubClient

// startHubClient connects this conductor to the lotan-server hub named by
// the user-wide [server] address, in the background, sending the bearer
// token from [server] token_file. With [server] enabled = false (the
// default) it dials and spawns nothing; a missing hub is auto-started only
// with auto_start = true. Every failure is a warning: the hub never changes
// what the loop does — except for a hub worker (hw non-nil), which
// registers in worker mode, advertises its capabilities, tracker and free
// slots, and executes only the leases the hub dispatches through hw. With a
// hub follow (fleet non-nil) it offers the hub's fleet version targets to the
// follower and advertises a draining worker as full.
func startHubClient(cfg config.Config, hw *scheduler.HubWorker, fleet *fleetFollow, warn func(string)) (stop func()) {
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		warn(config.Program + ": hub: not connecting: " + err.Error())
		return func() {}
	}
	server, err := config.LoadServer(layout.HomeDir)
	if err != nil {
		warn(config.Program + ": hub: not connecting: " + err.Error())
		return func() {}
	}
	if hw != nil {
		// A worker's mode was resolved from the repository's layered
		// [server] table; its connection follows the same table.
		server = serverFor(cfg)
	}
	if !server.Enabled {
		return func() {} // [server] enabled = false: dial and spawn nothing
	}
	host, _ := os.Hostname()
	st := store.New(cfg, nil)
	bd := beads.NewCLIWithDir(nil, trackerDirFor(cfg))
	hc := hcrpc.New(hcrpc.SocketPath(nil))
	hubWarn := func(msg string) { warn(config.Program + ": hub: " + msg) }
	starter := &hubclient.Starter{Address: server.Address, Home: layout.HomeDir, TokenFile: server.TokenFile, Warn: hubWarn}
	src := &hubclient.StateSource{Store: st, Beads: bd, Config: cfg, HC: hc, Clock: events.Utcnow}
	o := hubclient.Options{
		Address: server.Address,
		Identity: &hubpb.RegisterRequest{
			MachineId: hubclient.MachineID(), RepoKey: layout.RepoKey, RepoRoot: cfg.RepoRoot,
			StateDir: cfg.StateDir, Host: host, ClientVersion: version,
			RepoName: hubclient.RepoName(context.Background(), cfg.RepoRoot),
		},
		State:      src.Compose,
		Actions:    &hubclient.Actions{Store: st, Beads: bd, Config: cfg, Clock: events.Utcnow, ScreenReader: hubScreenReader(cfg)},
		HC:         hc,
		Warn:       hubWarn,
		Token:      lazyHubToken(server.TokenFile, hubWarn),
		BackoffMin: hubBackoffMin,
		BackoffMax: hubBackoffMax,
	}
	if server.AutoStart {
		o.OnUnreachable = starter.AutoStart
	}
	if fleet != nil {
		o.OnFleetTarget = fleet.offer(hubWarn)
		o.Drain = fleet.drain
	}
	if hw != nil {
		workerIdentity(o.Identity, cfg, server)
		o.Worker = hw
		if d, err := time.ParseDuration(server.LeaseRenewInterval); err == nil && d > 0 {
			o.LeaseRenewInterval = d
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		hubclient.Run(ctx, o)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(hubStopWait):
		}
	}
}

// hubScreenReader returns the hub client's ScreenReader: it reads a pane's
// screen through the configured multiplexer (herdr-core `hc read`, tmux
// capture-pane, zellij dump-screen) bound to the [zellij] session, so a
// detached conductor reads its configured session. The headless backend has
// no screen and reads as empty. A read that outlives ctx is abandoned and reads as ctx's
// error.
func hubScreenReader(cfg config.Config) func(ctx context.Context, paneID string) (string, error) {
	return func(ctx context.Context, paneID string) (string, error) {
		env := processEnvIfNil(nil)
		backend, err := multiplexer.Detect("", cfg.Multiplexer.Backend, env)
		if err != nil {
			return "", err
		}
		if backend == multiplexer.BackendHeadless {
			return "", nil
		}
		session, err := sessionName("", cfg)
		if err != nil {
			return "", err
		}
		mux, err := newMultiplexer(cfg, backend, session, env)
		if err != nil {
			return "", err
		}
		type read struct {
			screen string
			err    error
		}
		done := make(chan read, 1)
		go func() {
			screen, err := mux.DumpScreen(paneID)
			done <- read{screen, err}
		}()
		select {
		case r := <-done:
			return r.screen, r.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// readHubToken reads the hub's bearer token from tokenFile without creating
// it. A missing file is no token (a hub serving --insecure-no-auth needs
// none); an unsafe or unreadable one is an error that never echoes the
// token.
func readHubToken(tokenFile string) (string, error) {
	tok, err := hubserver.ReadToken(tokenFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return tok, err
}

// lazyHubToken returns a hubclient Options.Token that reads tokenFile on
// every call until it yields a token, then keeps it, so a token an
// auto-started hub writes after the loop started is picked up. An unsafe file
// is warned about once and sends no credentials.
func lazyHubToken(tokenFile string, warn func(string)) func() string {
	var (
		mu     sync.Mutex
		cached string
		warned bool
	)
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		if cached != "" {
			return cached
		}
		tok, err := readHubToken(tokenFile)
		if err != nil {
			if !warned {
				warn("not sending credentials: " + err.Error())
				warned = true
			}
			return ""
		}
		cached = tok
		return tok
	}
}

// hubRole runs the hub client while this process conducts.
type hubRole struct {
	cfg   config.Config
	hw    *scheduler.HubWorker
	fleet *fleetFollow
	warn  func(string)

	mu   sync.Mutex
	stop func()
}

func (h *hubRole) start() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stop == nil {
		h.stop = hubClientFor(h.cfg, h.hw, h.fleet, h.warn)
	}
}

// end stops the client and reports whether it was running.
func (h *hubRole) end() bool {
	h.mu.Lock()
	stop := h.stop
	h.stop = nil
	h.mu.Unlock()
	if stop != nil {
		stop()
	}
	return stop != nil
}

// hubRoleFor is applyHubRole; a package var so the usage-seam tests can
// leave the conductor's seams exactly as the usage wiring set them.
var hubRoleFor = applyHubRole

// applyHubRole composes the hub client into the conductor's seams, after
// (never replacing) the usage and Antigravity wiring: it starts when this
// process becomes the conductor, stops across a reload exec (resuming if the
// exec fails), and the returned stop ends it when the conductor returns. hw
// is the lease seam of a hub worker; nil for a standalone loop. fleet is the
// loop's hub follow; nil when it does not follow the hub.
func applyHubRole(seams *conductor.Seams, cfg config.Config, hw *scheduler.HubWorker, fleet *fleetFollow, warn func(string)) (stop func()) {
	h := &hubRole{cfg: cfg, hw: hw, fleet: fleet, warn: warn}
	onConduct, restart := seams.OnConduct, seams.Restart
	if restart == nil {
		restart = reload.Restart
	}
	seams.OnConduct = func() {
		if onConduct != nil {
			onConduct()
		}
		h.start()
	}
	seams.Restart = func(argv []string) error {
		wasRunning := h.end()
		err := restart(argv)
		if wasRunning {
			h.start() // exec returned: keep reporting from the surviving conductor
		}
		return err
	}
	return func() { h.end() }
}
