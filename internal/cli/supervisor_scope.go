package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	// supervisorHubQueryTimeout bounds one best-effort Hub read made while
	// resolving targets or collecting status; a slow Hub degrades the scope
	// to its local repositories rather than stalling the pass.
	supervisorHubQueryTimeout = 5 * time.Second
	// supervisorHubReadCap caps one Hub JSON document read.
	supervisorHubReadCap = 8 << 20
)

// supervisorTarget is one repository the managed supervisor's flows and
// status pass act on: a local checkout with its own layered config, a Hub
// client for it, or both.
type supervisorTarget struct {
	// RepoRoot is the checkout path; for a remote-only client it is the path
	// on the remote host.
	RepoRoot string
	// RepoKey is the layout repository key; "" when unknown.
	RepoKey string
	// ClientID is the Hub client id; "" when the repository has no live Hub
	// client, so actions on it go through the local loop.
	ClientID string
	// Host is the machine name the repository lives on.
	Host string
	// Local reports that RepoRoot is a checkout on this host.
	Local bool
	// Config is the repository's layered config for a local target; a remote
	// one carries only the user-global [supervisor] table.
	Config config.Config
}

// targetResolver names the repositories a supervisor acts on right now.
type targetResolver interface {
	Resolve(ctx context.Context) ([]supervisorTarget, error)
}

// hubAPIClient is the Hub's HTTP JSON API as the supervisor reads it.
type hubAPIClient struct {
	base  string
	token func() string
	http  *http.Client
}

// newHubAPIClient returns the client for server, or nil when [server] is not
// enabled. The bearer token is read lazily and never logged.
func newHubAPIClient(server config.Server, logf func(string, ...any)) (*hubAPIClient, error) {
	if !server.Enabled {
		return nil, nil
	}
	base, err := supervisorHubURL(server.Address)
	if err != nil {
		return nil, err
	}
	return &hubAPIClient{
		base:  base,
		token: lazyHubToken(server.TokenFile, func(msg string) { logf("%s", msg) }),
		http:  netutil.NewHTTPClient(supervisorHubQueryTimeout, true),
	}, nil
}

// getProto GETs path and decodes the protojson reply into msg.
func (h *hubAPIClient) getProto(ctx context.Context, path string, msg proto.Message) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+path, nil)
	if err != nil {
		return errors.New("building hub request failed")
	}
	req.Header.Set("Accept", "application/json")
	if h.token != nil {
		if t := h.token(); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}
	resp, err := h.http.Do(req)
	if err != nil {
		return fmt.Errorf("hub GET %s: %w", path, err) // *url.Error carries the URL, never the token
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, supervisorHubReadCap))
	if err != nil {
		return fmt.Errorf("hub GET %s: %w", path, err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("hub GET %s: HTTP %d", path, resp.StatusCode)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, msg); err != nil {
		return fmt.Errorf("hub GET %s: unreadable document", path)
	}
	return nil
}

// Clients is GET /api/v1/clients.
func (h *hubAPIClient) Clients(ctx context.Context) (*hubpb.ClientList, error) {
	out := &hubpb.ClientList{}
	if err := h.getProto(ctx, "/api/v1/clients", out); err != nil {
		return nil, err
	}
	return out, nil
}

// State is GET /api/v1/clients/{clientId}/state.
func (h *hubAPIClient) State(ctx context.Context, clientID string) (*hubpb.RepoState, error) {
	out := &hubpb.RepoState{}
	if err := h.getProto(ctx, "/api/v1/clients/"+url.PathEscape(clientID)+"/state", out); err != nil {
		return nil, err
	}
	return out, nil
}

// supervisorTargetResolver resolves the targets for one supervisor process:
// inside a repository only that repository, else every registered local
// repository joined with the Hub's clients.
type supervisorTargetResolver struct {
	opts options
	home string
	// hub is nil when [server] is not enabled.
	hub  *hubAPIClient
	logf func(string, ...any)

	mu     sync.Mutex
	warned map[string]bool

	// Seams for tests; the zero value uses the production implementations.
	inRepo      func(options) bool
	resolveRepo func(options) (config.Config, error)
	host        func() string
	machineID   func() string
}

// Resolve implements targetResolver. A broken repository config is skipped
// with a warning and an unreachable Hub leaves the local targets alone; only
// the user-global config failing to load is an error.
func (r *supervisorTargetResolver) Resolve(ctx context.Context) ([]supervisorTarget, error) {
	host := r.hostName()
	var clients []*hubpb.ClientInfo
	if r.hub != nil {
		cctx, cancel := context.WithTimeout(ctx, supervisorHubQueryTimeout)
		list, err := r.hub.Clients(cctx)
		cancel()
		if err != nil {
			r.warn("hub clients unavailable, using local repositories only: %v", err)
		} else {
			clients = list.GetClients()
		}
	}
	inRepo := r.inRepo
	if inRepo == nil {
		inRepo = supervisorInRepoScope
	}
	if inRepo(r.opts) {
		resolve := r.resolveRepo
		if resolve == nil {
			resolve = resolveConfig
		}
		cfg, err := resolve(r.opts)
		if err != nil {
			return nil, err
		}
		t := r.localTarget(cfg, host)
		r.join(&t, clients)
		return []supervisorTarget{t}, nil
	}
	global, err := config.LoadSupervisor(r.home)
	if err != nil {
		return nil, err
	}
	var targets []supervisorTarget
	entries, err := repos.List(r.home)
	if err != nil {
		r.warn("repository registry unreadable, using hub clients only: %v", err)
	}
	for _, e := range entries {
		if info, statErr := os.Stat(e.Root); statErr != nil || !info.IsDir() {
			continue
		}
		cfg, loadErr := config.Load(e.Root, "")
		if loadErr != nil {
			r.warn("skipping %s: config: %v", e.Root, loadErr)
			continue
		}
		t := r.localTarget(cfg, host)
		if t.RepoKey == "" {
			t.RepoKey = e.Key
		}
		r.join(&t, clients)
		targets = append(targets, t)
	}
	for _, c := range clients {
		if c.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE || slices.ContainsFunc(targets, func(t supervisorTarget) bool { return t.ClientID == c.GetClientId() }) {
			continue
		}
		targets = append(targets, supervisorTarget{
			RepoRoot: c.GetRepoRoot(), RepoKey: c.GetRepoKey(), ClientID: c.GetClientId(), Host: c.GetHost(),
			Config: config.Config{Supervisor: global},
		})
	}
	return targets, nil
}

// warn logs each distinct warning once, so a Hub that stays down or a repo
// whose config stays broken is reported on the first pass, not every pass.
func (r *supervisorTargetResolver) warn(format string, args ...any) {
	if r.logf == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warned[msg] {
		return
	}
	if r.warned == nil {
		r.warned = map[string]bool{}
	}
	r.warned[msg] = true
	r.logf("%s", msg)
}

func (r *supervisorTargetResolver) hostName() string {
	if r.host != nil {
		return r.host()
	}
	h, _ := os.Hostname()
	return h
}

func (r *supervisorTargetResolver) machine() string {
	if r.machineID != nil {
		return r.machineID()
	}
	return hubclient.MachineID()
}

func (r *supervisorTargetResolver) localTarget(cfg config.Config, host string) supervisorTarget {
	t := supervisorTarget{RepoRoot: cfg.RepoRoot, Host: host, Local: true, Config: cfg}
	if layout, err := config.ResolveLayout(cfg.RepoRoot); err == nil {
		t.RepoKey = layout.RepoKey
	}
	return t
}

// join sets t.ClientID from the live Hub client for this repository on this
// host: the client id the loop derives from its own identity when listed, else
// the first live client with the same host and repository key.
func (r *supervisorTargetResolver) join(t *supervisorTarget, clients []*hubpb.ClientInfo) {
	if t.RepoKey == "" || len(clients) == 0 {
		return
	}
	own := hubserver.ClientID(r.machine(), t.Host, t.RepoKey, t.Config.StateDir)
	var fallback string
	for _, c := range clients {
		if c.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE {
			continue
		}
		if c.GetClientId() == own {
			t.ClientID = own
			return
		}
		if fallback == "" && c.GetHost() == t.Host && c.GetRepoKey() == t.RepoKey {
			fallback = c.GetClientId()
		}
	}
	t.ClientID = fallback
}

// localActionsFor is what compositeRelay runs for a repository without a Hub
// client: the hub client's own action handlers on that repository's board,
// with the local herdr-core for pane kills.
type localActionsFor func(cfg config.Config) supervisorflows.LocalActions

// hubLocalActions is a hubclient.Actions bound to the local herdr-core.
type hubLocalActions struct {
	actions *hubclient.Actions
	hc      *hcrpc.Client
}

func (l hubLocalActions) ClearExhausted(run, reason string) error {
	return l.actions.ClearExhausted(run, reason)
}

func (l hubLocalActions) DrainAdd(bead, reason string) error {
	return l.actions.DrainAdd(bead, reason)
}

func (l hubLocalActions) KillPane(ctx context.Context, run, paneID, reason string) error {
	return l.actions.KillPane(ctx, l.hc, run, paneID, reason)
}

func productionLocalActions(cfg config.Config) supervisorflows.LocalActions {
	return hubLocalActions{
		actions: &hubclient.Actions{
			Store: store.New(cfg, nil), Beads: beads.NewCLIWithDir(nil, trackerDirFor(cfg)), Config: cfg,
			Clock: events.Utcnow, ScreenReader: hubScreenReader(cfg),
		},
		hc: hcrpc.New(hcrpc.SocketPath(nil)),
	}
}

// compositeRelay is the supervisorflows.ActionRelay of a supervisor that
// spans repositories: an action on a repository with a Hub client goes through
// the Hub; every other one runs on the local loop's board and herdr-core.
type compositeRelay struct {
	// Hub is nil when [server] is not enabled.
	Hub     supervisorflows.ActionRelay
	Targets targetResolver
	// Local defaults to productionLocalActions.
	Local localActionsFor
}

var _ supervisorflows.ActionRelay = (*compositeRelay)(nil)

// ClearExhausted implements supervisorflows.ActionRelay.
func (c *compositeRelay) ClearExhausted(ctx context.Context, clientID, runID, reason string) error {
	if c.viaHub(clientID) {
		return c.Hub.ClearExhausted(ctx, clientID, runID, reason)
	}
	l, err := c.local(ctx, clientID)
	if err != nil {
		return err
	}
	return supervisorflows.LocalRelay{Actions: l}.ClearExhausted(ctx, clientID, runID, reason)
}

// DrainAdd implements supervisorflows.ActionRelay.
func (c *compositeRelay) DrainAdd(ctx context.Context, clientID, beadID, reason string) error {
	if c.viaHub(clientID) {
		return c.Hub.DrainAdd(ctx, clientID, beadID, reason)
	}
	l, err := c.local(ctx, clientID)
	if err != nil {
		return err
	}
	return supervisorflows.LocalRelay{Actions: l}.DrainAdd(ctx, clientID, beadID, reason)
}

// KillPane implements supervisorflows.ActionRelay.
func (c *compositeRelay) KillPane(ctx context.Context, clientID, runID, paneID, reason string) error {
	if c.viaHub(clientID) {
		return c.Hub.KillPane(ctx, clientID, runID, paneID, reason)
	}
	l, err := c.local(ctx, clientID)
	if err != nil {
		return err
	}
	return supervisorflows.LocalRelay{Actions: l}.KillPane(ctx, clientID, runID, paneID, reason)
}

func (c *compositeRelay) viaHub(clientID string) bool { return c.Hub != nil && clientID != "" }

// local picks the local repository an action is for: the target whose Hub
// client id is clientID, else the only local target. It never guesses among
// several.
func (c *compositeRelay) local(ctx context.Context, clientID string) (supervisorflows.LocalActions, error) {
	if c.Targets == nil {
		return nil, fmt.Errorf("%w: no repository to act on", supervisorflows.ErrRelayUnsupported)
	}
	targets, err := c.Targets.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	var locals []supervisorTarget
	for _, t := range targets {
		if t.Local {
			locals = append(locals, t)
		}
	}
	var pick *supervisorTarget
	switch {
	case clientID != "":
		for i := range locals {
			if locals[i].ClientID == clientID {
				pick = &locals[i]
			}
		}
	case len(locals) == 1:
		pick = &locals[0]
	}
	if pick == nil {
		return nil, fmt.Errorf("%w: no local repository matches this action (client %q, %d local repositories)",
			supervisorflows.ErrRelayUnsupported, clientID, len(locals))
	}
	mk := c.Local
	if mk == nil {
		mk = productionLocalActions
	}
	return mk(pick.Config), nil
}

// newCompositeRelay is the relay for a supervisor reading server and targets:
// the Hub relay is used only when [server] is enabled.
func newCompositeRelay(server config.Server, targets targetResolver, logf func(string, ...any)) (*compositeRelay, error) {
	c := &compositeRelay{Targets: targets}
	if !server.Enabled {
		return c, nil
	}
	base, err := supervisorHubURL(server.Address)
	if err != nil {
		return nil, err
	}
	c.Hub = supervisorflows.HubRelay{
		BaseURL: base,
		Token:   lazyHubToken(server.TokenFile, func(msg string) { logf("%s", msg) }),
		HTTP:    netutil.NewHTTPClient(30*time.Second, true),
	}
	return c, nil
}
