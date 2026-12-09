package main

import (
	"context"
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
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/store"
)

// hubStopWait bounds how long stopping the hub client waits for it.
const hubStopWait = 2 * time.Second

// hubClientFor starts the conductor's hub client and returns its stop. A
// package var so tests can disable it (TestMain) or observe it.
var hubClientFor = startHubClient

// startHubClient connects this conductor to the shachar-server hub named by
// the user-wide [server] address, in the background. Every failure is a
// warning: the hub never changes what the loop does.
func startHubClient(cfg config.Config, warn func(string)) (stop func()) {
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		warn(config.Program + ": hub: not connecting: " + err.Error())
		return func() {}
	}
	server, err := config.LoadServer(layout.HomeDir)
	if err != nil {
		warn(config.Program + ": hub: " + err.Error() + "; using " + config.DefaultServerAddress)
	}
	host, _ := os.Hostname()
	st := store.New(cfg, nil)
	bd := beads.NewCLI(nil, cfg.RepoRoot)
	hc := hcrpc.New(hcrpc.SocketPath(nil))
	hubWarn := func(msg string) { warn(config.Program + ": hub: " + msg) }
	starter := &hubclient.Starter{Address: server.Address, Home: layout.HomeDir, Warn: hubWarn}
	src := &hubclient.StateSource{Store: st, Beads: bd, Config: cfg, HC: hc, Clock: events.Utcnow}
	o := hubclient.Options{
		Address: server.Address,
		Identity: &hubpb.RegisterRequest{
			MachineId: hubclient.MachineID(), RepoKey: layout.RepoKey, RepoRoot: cfg.RepoRoot,
			StateDir: cfg.StateDir, Host: host, ClientVersion: version,
			RepoName: hubclient.RepoName(context.Background(), cfg.RepoRoot),
		},
		State:         src.Compose,
		Actions:       &hubclient.Actions{Store: st, Beads: bd, Config: cfg, Clock: events.Utcnow},
		HC:            hc,
		Warn:          hubWarn,
		OnUnreachable: starter.AutoStart,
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

// hubRole runs the hub client while this process conducts.
type hubRole struct {
	cfg  config.Config
	warn func(string)

	mu   sync.Mutex
	stop func()
}

func (h *hubRole) start() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stop == nil {
		h.stop = hubClientFor(h.cfg, h.warn)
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
// exec fails), and the returned stop ends it when the conductor returns.
func applyHubRole(seams *conductor.Seams, cfg config.Config, warn func(string)) (stop func()) {
	h := &hubRole{cfg: cfg, warn: warn}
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
