package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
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
	// RepoName is the human-readable repository name (e.g. "owner/repo"); "" when unknown.
	RepoName string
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
	actor string
	http  *http.Client
	// deniedRead, when set, is told about every read (GET) the hub refuses
	// with 403 in call or getProto; the supervisor runtime records it as an escalation
	// (recordDeniedHubRead) so a read its token cannot make is a finding,
	// not a silent retry.
	deniedRead func(method, path string, refused *hubActionError)
}

// newHubAPIClient returns the client for server, or nil when [server] is not
// enabled. The bearer token is read lazily and never logged.
func newHubAPIClient(server config.Server, logf func(string, ...any), stderr io.Writer) (*hubAPIClient, error) {
	return newHubAPIClientFor(server, isSupervisorRuntime(), "", logf, stderr)
}

// newHubAPIClientFor is newHubAPIClient with an explicit runtime flag,
// supervisor id (for X-Lotan-Actor) and stderr writer (for the admin-fallback
// warning).
func newHubAPIClientFor(server config.Server, inRuntime bool, supervisorID string, logf func(string, ...any), stderr io.Writer) (*hubAPIClient, error) {
	if !server.Enabled {
		return nil, nil
	}
	base, err := supervisorHubURL(server.Address)
	if err != nil {
		return nil, err
	}
	tok, err := resolveSupervisorLazyHubToken(server, inRuntime, logf, stderr)
	if err != nil {
		return nil, err
	}
	return &hubAPIClient{
		base:       base,
		token:      tok,
		actor:      supervisorDeclaredActor(stderr, inRuntime, supervisorID),
		http:       netutil.NewHTTPClient(supervisorHubQueryTimeout, true),
		deniedRead: deniedReadRecorder(inRuntime, stderr),
	}, nil
}

// warnWith adapts a printf-style logger to lazyHubToken's warn callback; a nil
// logger drops the warning.
func warnWith(logf func(string, ...any)) func(string) {
	return func(msg string) {
		if logf != nil {
			logf("%s", msg)
		}
	}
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
	if h.actor != "" {
		req.Header.Set(hubserver.HeaderLotanActor, h.actor)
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
		if resp.StatusCode == http.StatusForbidden && h.deniedRead != nil {
			h.deniedRead(http.MethodGet, path, newHubActionError(resp.StatusCode, data))
		}
		return fmt.Errorf("hub GET %s: HTTP %d", path, resp.StatusCode)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, msg); err != nil {
		return fmt.Errorf("hub GET %s: unreadable document", path)
	}
	return nil
}

// hubHTTPStatusError is a non-2xx HTTP reply from hubAPIClient, carrying any
// bounded JSON error code and message returned by the Hub.
type hubHTTPStatusError struct {
	Path    string
	Status  int
	Code    string
	Message string
}

func (e *hubHTTPStatusError) Error() string {
	base := fmt.Sprintf("hub POST %s: HTTP %d", e.Path, e.Status)
	if e.Message != "" {
		return base + ": " + e.Message
	}
	return base
}

// postProto POSTs msg as protojson to path and requires a 2xx reply. On a
// non-2xx reply it reads any bounded JSON error code and message into a
// *hubHTTPStatusError.
func (h *hubAPIClient) postProto(ctx context.Context, path string, msg proto.Message) error {
	body, err := protojson.Marshal(msg)
	if err != nil {
		return errors.New("encoding hub request failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.base+path, bytes.NewReader(body))
	if err != nil {
		return errors.New("building hub request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if h.token != nil {
		if t := h.token(); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}
	if h.actor != "" {
		req.Header.Set(hubserver.HeaderLotanActor, h.actor)
	}
	resp, err := h.http.Do(req)
	if err != nil {
		return fmt.Errorf("hub POST %s: %w", path, err) // *url.Error carries the URL, never the token
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, supervisorHubReadCap))
	if resp.StatusCode/100 != 2 {
		he := &hubHTTPStatusError{Path: path, Status: resp.StatusCode}
		var doc struct {
			Error   string `json:"error"`
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &doc) == nil {
			he.Code = cmp.Or(strings.TrimSpace(doc.Error), strings.TrimSpace(doc.Code))
			he.Message = strings.TrimSpace(doc.Message)
		}
		return he
	}
	return nil
}

// AnswerQuestion is POST /api/v1/clients/{clientId}/answers.
func (h *hubAPIClient) AnswerQuestion(ctx context.Context, clientID, run, questionID, text string) error {
	return h.postProto(ctx, "/api/v1/clients/"+url.PathEscape(clientID)+"/answers",
		&hubpb.AnswerQuestion{Run: run, QuestionId: questionID, Text: text})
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

	// scopeMu serialises the repository-scope lookup, which shells out
	// through runGit and so touches package state that is not safe to share
	// between concurrent Resolve calls. The lookup is answered once: the
	// invocation's cwd and options do not change while the supervisor runs.
	scopeMu     sync.Mutex
	scopeKnown  bool
	scopeInRepo bool
	scopeCfg    *config.Config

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
	inRepo, cfg, err := r.repoScope()
	if err != nil {
		return nil, err
	}
	if inRepo {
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
			RepoRoot: c.GetRepoRoot(), RepoKey: c.GetRepoKey(), RepoName: clientRepoName(c), ClientID: c.GetClientId(), Host: c.GetHost(),
			Config: config.Config{Supervisor: global},
		})
	}
	return targets, nil
}

// repoScope reports whether the supervisor is scoped to one repository and,
// if so, that repository's config. Both are resolved once (a config error is
// not cached, so a repaired config is picked up on a later pass) and under
// scopeMu, because the lookup runs git through a shared helper.
func (r *supervisorTargetResolver) repoScope() (bool, config.Config, error) {
	r.scopeMu.Lock()
	defer r.scopeMu.Unlock()
	if !r.scopeKnown {
		inRepo := r.inRepo
		if inRepo == nil {
			inRepo = supervisorInRepoScope
		}
		r.scopeInRepo = inRepo(r.opts)
		r.scopeKnown = true
	}
	if !r.scopeInRepo {
		return false, config.Config{}, nil
	}
	if r.scopeCfg == nil {
		resolve := r.resolveRepo
		if resolve == nil {
			resolve = resolveConfig
		}
		cfg, err := resolve(r.opts)
		if err != nil {
			return true, config.Config{}, err
		}
		r.scopeCfg = &cfg
	}
	return true, *r.scopeCfg, nil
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
	var fallback, fallbackRepoName string
	for _, c := range clients {
		if c.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE {
			continue
		}
		if c.GetClientId() == own {
			t.ClientID = own
			t.RepoName = clientRepoName(c)
			return
		}
		if fallback == "" && c.GetHost() == t.Host && c.GetRepoKey() == t.RepoKey {
			fallback = c.GetClientId()
			fallbackRepoName = clientRepoName(c)
		}
	}
	t.ClientID = fallback
	t.RepoName = fallbackRepoName
}

func clientRepoName(c *hubpb.ClientInfo) string {
	return cmp.Or(strings.TrimSpace(c.GetRepoName()), strings.TrimSpace(c.GetHubRepoId()))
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
	return relayError(l.actions.ClearExhausted(run, reason))
}

func (l hubLocalActions) DrainAdd(bead, reason string) error {
	return relayError(l.actions.DrainAdd(bead, reason))
}

func (l hubLocalActions) KillPane(ctx context.Context, run, paneID, reason string) error {
	return relayError(l.actions.KillPane(ctx, l.hc, run, paneID, reason))
}

// relayError maps a hub-coded refusal from the local actions onto the
// supervisorflows relay sentinels, exactly as HubRelay maps the same codes
// from an HTTP reply, so a flow tells "refused" from a transport failure
// whichever path ran. Other errors pass through unchanged.
func relayError(err error) error {
	if err == nil {
		return nil
	}
	code, ok := hubclient.ErrorCodeOf(err)
	if !ok {
		return err
	}
	var base error
	switch code {
	case hubpb.ErrorCode_ERROR_CODE_NOT_FOUND:
		base = supervisorflows.ErrRelayNotFound
	case hubpb.ErrorCode_ERROR_CODE_REFUSED:
		base = supervisorflows.ErrRelayRefused
	case hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED:
		base = supervisorflows.ErrRelayUnsupported
	default:
		return err
	}
	return fmt.Errorf("%w: %s", base, supervisorflows.Scrub(err.Error(), 256))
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
	hubID, l, err := c.route(ctx, clientID)
	if err != nil {
		return err
	}
	if l == nil {
		return c.Hub.ClearExhausted(ctx, hubID, runID, reason)
	}
	return supervisorflows.LocalRelay{Actions: l}.ClearExhausted(ctx, clientID, runID, reason)
}

// DrainAdd implements supervisorflows.ActionRelay.
func (c *compositeRelay) DrainAdd(ctx context.Context, clientID, beadID, reason string) error {
	hubID, l, err := c.route(ctx, clientID)
	if err != nil {
		return err
	}
	if l == nil {
		return c.Hub.DrainAdd(ctx, hubID, beadID, reason)
	}
	return supervisorflows.LocalRelay{Actions: l}.DrainAdd(ctx, clientID, beadID, reason)
}

// KillPane implements supervisorflows.ActionRelay.
func (c *compositeRelay) KillPane(ctx context.Context, clientID, runID, paneID, reason string) error {
	hubID, l, err := c.route(ctx, clientID)
	if err != nil {
		return err
	}
	if l == nil {
		return c.Hub.KillPane(ctx, hubID, runID, paneID, reason)
	}
	return supervisorflows.LocalRelay{Actions: l}.KillPane(ctx, clientID, runID, paneID, reason)
}

// route decides where an action named by id goes: through the Hub (hubID is
// the client id to send, local is nil) or onto a local repository's loop
// (local is set). id is a Hub client id, a repository key or a repository
// root. A local target matching id wins: with a Hub client and the Hub
// enabled it goes through the Hub under that client's id, otherwise it runs
// locally. An id matching no local target is a remote client and goes to the
// Hub when it is enabled; an empty id is unambiguous only when exactly one
// hub-less local repository exists. Anything else is ErrRelayUnsupported, so
// a flow degrades rather than acting on a guess.
func (c *compositeRelay) route(ctx context.Context, id string) (hubID string, local supervisorflows.LocalActions, err error) {
	var locals []supervisorTarget
	if c.Targets != nil {
		targets, rerr := c.Targets.Resolve(ctx)
		if rerr != nil {
			if c.Hub != nil && id != "" {
				return id, nil, nil // remote routing needs no local view
			}
			return "", nil, rerr
		}
		for _, t := range targets {
			if t.Local {
				locals = append(locals, t)
			}
		}
	}
	pick := matchLocal(locals, id)
	if pick == nil && id == "" {
		var hubless []*supervisorTarget
		for i := range locals {
			if locals[i].ClientID == "" {
				hubless = append(hubless, &locals[i])
			}
		}
		if len(hubless) == 1 {
			pick = hubless[0]
		}
	}
	switch {
	case pick != nil && pick.ClientID != "" && c.Hub != nil:
		return pick.ClientID, nil, nil
	case pick != nil:
		mk := c.Local
		if mk == nil {
			mk = productionLocalActions
		}
		return "", mk(pick.Config), nil
	case id != "" && c.Hub != nil:
		return id, nil, nil
	}
	return "", nil, fmt.Errorf("%w: no repository matches this action (id %q, %d local repositories)",
		supervisorflows.ErrRelayUnsupported, id, len(locals))
}

// matchLocal finds the local target named by id, preferring a Hub client id
// over a repository key over a root.
func matchLocal(locals []supervisorTarget, id string) *supervisorTarget {
	if id == "" {
		return nil
	}
	for _, field := range []func(supervisorTarget) string{
		func(t supervisorTarget) string { return t.ClientID },
		func(t supervisorTarget) string { return t.RepoKey },
		func(t supervisorTarget) string { return t.RepoRoot },
	} {
		for i := range locals {
			if field(locals[i]) == id {
				return &locals[i]
			}
		}
	}
	return nil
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
	inRuntime := isSupervisorRuntime()
	tok, err := resolveSupervisorLazyHubToken(server, inRuntime, logf, nil)
	if err != nil {
		return nil, err
	}
	c.Hub = supervisorflows.HubRelay{
		BaseURL: base,
		Token:   tok,
		Actor:   supervisorDeclaredActor(os.Stderr, inRuntime, ""),
		HTTP:    netutil.NewHTTPClient(30*time.Second, true),
	}
	return c, nil
}
