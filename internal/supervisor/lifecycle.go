package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// The interactive supervisor lifecycle: Start launches the operator's
// [supervisor] command in a pane of an interactive multiplexer, Stop closes
// it, Status reports which supervisors are live and Attach focuses one. The
// registry (registry.json) and Hub are discovery only: a recorded pane counts
// as running only once the multiplexer confirms it, and a recorded pane that
// is gone is pruned, so a pane closed by hand never blocks a fresh Start.

// Names of the environment variables a managed supervisor pane is launched with.
const (
	// EnvSupervisorID carries the supervisor id into the pane, so its
	// heartbeats use the id the registry was seeded under.
	EnvSupervisorID = "LOTAN_SUPERVISOR_ID"
	// EnvSupervisorManaged marks a pane launched by `lotan supervisor start`.
	EnvSupervisorManaged = "LOTAN_SUPERVISOR_MANAGED"
)

// Actions a lifecycle result reports.
const (
	ActionStarted        = "started"
	ActionAlreadyRunning = "already_running"
	ActionStopped        = "stopped"
	ActionAlreadyStopped = "already_stopped"
)

// ErrNotRunning is Attach's error when no live supervisor pane exists.
var ErrNotRunning = errors.New("supervisor: no supervisor is running")

// idPattern is config's [supervisor] id rule.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9._:@-]{1,128}$`)

// herdrCoreTerminals is what herdr-core's client (*herdrcore.CLI) adds to
// multiplexer.Client for supervisor terminals, which its Snapshot and
// ClosePane deliberately never see.
type herdrCoreTerminals interface {
	LaunchSupervisor(supervisorID, name string, argv []string, cwd string) (string, error)
	SupervisorLive(paneID string) (bool, error)
	CloseSupervisor(paneID string) error
}

// Options is what every lifecycle call needs.
type Options struct {
	// Home is the user's home directory: the registry's root and the pane's
	// default working directory.
	Home string
	// LocalHost is this machine's host name; "" asks os.Hostname.
	LocalHost string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Supervisor is the resolved local-only [supervisor] table (the launch
	// keys; config.LoadSupervisor outside a repository).
	Supervisor config.Supervisor
	// Server is the resolved [server] table; discovery asks the Hub, and Stop
	// deregisters from it, only when it is enabled.
	Server config.Server
	// HubTokenFile holds the Hub admin token discovery sends; "" means
	// Server.TokenFile.
	HubTokenFile string
	// MuxFlag is an explicit multiplexer backend (a --multiplexer flag); it
	// beats [supervisor] multiplexer.
	MuxFlag string
	// MuxConfigured is [multiplexer] backend, the fallback after
	// [supervisor] multiplexer.
	MuxConfigured string
	// Session is the fallback multiplexer session when [supervisor] session
	// is empty.
	Session string
	// Env is the environment multiplexer.Detect reads; nil means the process
	// environment.
	Env map[string]string
	// Client builds the multiplexer client for a backend and session. It is
	// required. For herdr-core the client must also provide LaunchSupervisor,
	// SupervisorLive and CloseSupervisor (*herdrcore.CLI does).
	Client func(backend multiplexer.Backend, session string) (multiplexer.Client, error)
	// HubOffline deregisters a supervisor from the Hub (best effort: a failure
	// is a warning). nil skips it.
	HubOffline func(ctx context.Context, supervisorID string) error
	// CallerEnv is the caller's environment (os.Environ's form) whose
	// forwardable part is handed to the supervisor pane through a launch-env
	// file; nil means os.Environ.
	CallerEnv func() []string
	// Executable is the lotan binary the pane runs `_supervisor-exec` with;
	// nil means os.Executable.
	Executable func() (string, error)
}

// StartRequest is Start's input.
type StartRequest struct {
	// ID overrides [supervisor] id and the host-name default.
	ID string
	// New allows a second live supervisor. Without it a live one makes Start
	// a no-op.
	New bool
}

// StartResult is Start's outcome.
type StartResult struct {
	// Action is ActionStarted or ActionAlreadyRunning.
	Action       string   `json:"action"`
	SupervisorID string   `json:"supervisor_id"`
	MuxBackend   string   `json:"mux_backend"`
	TerminalID   string   `json:"terminal_id"`
	Session      string   `json:"session,omitempty"`
	Pruned       []string `json:"pruned,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

// StopRequest is Stop's input.
type StopRequest struct {
	// ID selects one supervisor; All selects every live one. With neither,
	// Stop needs exactly one supervisor to be running.
	ID  string
	All bool
}

// StopResult is Stop's outcome.
type StopResult struct {
	// Action is ActionStopped or ActionAlreadyStopped.
	Action   string        `json:"action"`
	Stopped  []StatusEntry `json:"stopped,omitempty"`
	Warnings []string      `json:"warnings,omitempty"`
}

// StatusEntry is one same-host supervisor and whether its pane is alive.
type StatusEntry struct {
	SupervisorID string    `json:"supervisor_id"`
	MuxBackend   string    `json:"mux_backend"`
	TerminalID   string    `json:"terminal_id"`
	Session      string    `json:"session,omitempty"`
	LastSeen     time.Time `json:"last_seen"`
	// PaneAlive is true only when the multiplexer confirmed the pane; an
	// unreachable multiplexer leaves it false with Error set.
	PaneAlive bool   `json:"pane_alive"`
	Error     string `json:"error,omitempty"`
}

// StatusResult is Status's outcome.
type StatusResult struct {
	Supervisors []StatusEntry `json:"supervisors"`
	Warnings    []string      `json:"warnings,omitempty"`
}

// AttachRequest is Attach's input.
type AttachRequest struct {
	// ID selects one supervisor; "" needs exactly one to be live.
	ID string
}

// AttachResult is Attach's outcome.
type AttachResult struct {
	SupervisorID string `json:"supervisor_id"`
	MuxBackend   string `json:"mux_backend"`
	TerminalID   string `json:"terminal_id"`
	Session      string `json:"session,omitempty"`
	// Focused is false on a backend with no focus verb (herdr-core): the
	// pane is live but the caller has to reach it another way.
	Focused bool `json:"focused"`
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o Options) host() string {
	if o.LocalHost != "" {
		return o.LocalHost
	}
	h, _ := os.Hostname()
	return h
}

func (o Options) callerEnv() []string {
	if o.CallerEnv != nil {
		return o.CallerEnv()
	}
	return os.Environ()
}

func (o Options) executable() (string, error) {
	if o.Executable != nil {
		return o.Executable()
	}
	return os.Executable()
}

func (o Options) env() map[string]string {
	if o.Env != nil {
		return o.Env
	}
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// backend resolves the launch backend: the flag, then [supervisor]
// multiplexer, then [multiplexer] backend, then detection. headless is
// refused: a supervisor is interactive.
func (o Options) backend() (multiplexer.Backend, error) {
	flag := o.MuxFlag
	if strings.TrimSpace(flag) == "" {
		flag = o.Supervisor.Multiplexer
	}
	b, err := multiplexer.Detect(flag, o.MuxConfigured, o.env())
	if err != nil {
		return "", err
	}
	if b == multiplexer.BackendHeadless {
		return "", errs.Configf(`the supervisor needs an interactive multiplexer pane; the backend resolved to "headless" (set [supervisor] multiplexer or pass --multiplexer)`)
	}
	return b, nil
}

func (o Options) session() string {
	if o.Supervisor.Session != "" {
		return o.Supervisor.Session
	}
	return o.Session
}

// discover lists the live same-host supervisors the registry and Hub name.
func (o Options) discover(ctx context.Context, bound multiplexer.Backend) Discovery {
	do := DiscoverOptions{
		Home: o.Home, LocalHost: o.host(), Now: o.now(), Server: o.Server, HubTokenFile: o.HubTokenFile,
		BoundBackend: bound,
	}
	return DiscoverSameHost(ctx, do)
}

// probed is a discovered entry with the multiplexer's verdict on its pane.
type probed struct {
	entry Entry
	alive bool
	err   error
}

// probe asks each entry's multiplexer whether its pane is alive. An entry
// that names no backend is taken to live in fallback.
func (o Options) probe(entries []Entry, fallback multiplexer.Backend) []probed {
	out := make([]probed, 0, len(entries))
	for _, e := range entries {
		backend := multiplexer.Backend(e.MuxBackend)
		if backend == "" {
			backend = fallback
		}
		alive, err := o.paneAlive(backend, e)
		out = append(out, probed{entry: e, alive: alive, err: err})
	}
	return out
}

func (o Options) paneAlive(backend multiplexer.Backend, e Entry) (bool, error) {
	if backend == "" || backend == multiplexer.BackendHeadless {
		return false, fmt.Errorf("supervisor %s names no interactive multiplexer backend", e.SupervisorID)
	}
	c, err := o.client(backend, e.Session)
	if err != nil {
		return false, err
	}
	if backend == multiplexer.BackendHerdrCore {
		hc, ok := c.(herdrCoreTerminals)
		if !ok {
			return false, errors.New("herdr-core client cannot probe supervisor terminals")
		}
		return hc.SupervisorLive(e.TerminalID)
	}
	snap, err := c.Snapshot()
	if err != nil {
		return false, err
	}
	if _, ok := snap.Pane(e.TerminalID); ok {
		return true, nil
	}
	if e.Session == "" && sessionScoped(backend) {
		// The client was bound to whatever session this process runs in, not
		// the one the pane was launched in: its miss proves nothing.
		return false, fmt.Errorf("supervisor %s: pane %s not found, but its session was not recorded so it cannot be told gone from living in another session", e.SupervisorID, e.TerminalID)
	}
	return false, nil
}

// sessionScoped is true for a backend whose client sees only one session's
// panes, so an entry must record the session its pane was launched in to be
// probed from elsewhere. (A tmux %N pane id is unique server-wide, but a client
// bound to another session still cannot list it; treating a miss as
// unverified rather than gone is the conservative choice.)
func sessionScoped(b multiplexer.Backend) bool {
	switch b {
	case multiplexer.BackendTmux, multiplexer.BackendZellij, multiplexer.BackendHerdr:
		return true
	}
	return false
}

// sessionReporter is a client that can name the session its panes launch in
// when it is not bound to one (*tmux.CLI).
type sessionReporter interface {
	CurrentSession() (string, error)
}

// launchSession is the session a pane launched through c lands in, recorded so
// later probes build their client for it: the configured session, else the one
// the backend places a pane in by default (zellij and herdr read it from the
// environment, tmux asks the client).
func (o Options) launchSession(c multiplexer.Client, backend multiplexer.Backend) (string, error) {
	if s := o.session(); s != "" {
		return s, nil
	}
	switch backend {
	case multiplexer.BackendZellij:
		return o.env()["ZELLIJ_SESSION_NAME"], nil
	case multiplexer.BackendHerdr:
		return o.env()["HERDR_SESSION"], nil
	case multiplexer.BackendTmux:
		if r, ok := c.(sessionReporter); ok {
			return r.CurrentSession()
		}
	}
	return "", nil
}

func (o Options) client(backend multiplexer.Backend, session string) (multiplexer.Client, error) {
	if o.Client == nil {
		return nil, errors.New("supervisor: no multiplexer client configured")
	}
	return o.Client(backend, session)
}

func backendOf(e Entry, fallback multiplexer.Backend) multiplexer.Backend {
	if e.MuxBackend != "" {
		return multiplexer.Backend(e.MuxBackend)
	}
	return fallback
}

func warnings(d Discovery) []string {
	var out []string
	for _, w := range d.Warnings {
		out = append(out, w.Error())
	}
	return out
}

// Start launches the supervisor pane, unless one is already live (and
// req.New is unset). Registry entries whose pane is gone are pruned first.
// It refuses the headless backend and an empty [supervisor] command before
// touching the multiplexer.
func Start(ctx context.Context, o Options, req StartRequest) (StartResult, error) {
	var res StartResult
	backend, err := o.backend()
	if err != nil {
		return res, err
	}
	if len(o.Supervisor.Command) == 0 {
		return res, errs.Configf("[supervisor] command is not set: add it to ~/.lotan/config.toml (for example command = [\"pi\", \"/skill:lotan-supervisor\"])")
	}

	d := o.discover(ctx, backend)
	res.Warnings = warnings(d)
	res.Warnings = append(res.Warnings, SweepStaleLaunchEnv(o.now())...)
	var live, held []Entry // held: live plus unverified, whose ids stay reserved
	for _, p := range o.probe(d.Entries, backend) {
		switch {
		case p.err != nil:
			held = append(held, p.entry)
			// Unprovable, not dead: leave it recorded and do not count it.
			res.Warnings = append(res.Warnings, fmt.Sprintf("supervisor %s: pane %s not verified: %v", p.entry.SupervisorID, p.entry.TerminalID, p.err))
		case p.alive:
			live = append(live, p.entry)
			held = append(held, p.entry)
		default:
			if err := o.prune(ctx, p.entry); err != nil {
				res.Warnings = append(res.Warnings, err.Error())
			}
			res.Pruned = append(res.Pruned, p.entry.SupervisorID)
		}
	}

	if len(live) > 0 && !req.New {
		e := live[0]
		res.Action, res.SupervisorID, res.MuxBackend, res.TerminalID, res.Session =
			ActionAlreadyRunning, e.SupervisorID, e.MuxBackend, e.TerminalID, e.Session
		return res, nil
	}

	id, err := o.supervisorID(req, held)
	if err != nil {
		return res, err
	}
	cwd, err := o.cwd()
	if err != nil {
		return res, err
	}
	c, err := o.client(backend, o.session())
	if err != nil {
		return res, err
	}
	session, err := o.launchSession(c, backend)
	if err != nil {
		return res, fmt.Errorf("supervisor: resolve the session the pane launches in: %w", err)
	}
	exe, err := o.executable()
	if err != nil {
		return res, fmt.Errorf("supervisor: resolve the lotan executable: %w", err)
	}
	// The caller's environment travels in a private file named on argv, never
	// on argv itself, where ps would show it.
	envFile, err := WriteLaunchEnv(id, ForwardableEnv(o.callerEnv()))
	if err != nil {
		return res, fmt.Errorf("supervisor: write the launch environment: %w", err)
	}
	argv := append([]string{
		"env", EnvSupervisorID + "=" + id, EnvSupervisorManaged + "=1", EnvSupervisorEnvFile + "=" + envFile,
		exe, LaunchExecSubcommand, "--",
	}, o.Supervisor.Command...)
	paneName := o.Supervisor.PaneName
	if paneName == "" {
		paneName = config.DefaultSupervisorPaneName
	}
	terminal, err := launch(c, backend, id, paneName, argv, cwd)
	if err != nil {
		if rerr := RemoveLaunchEnv(envFile); rerr != nil {
			return res, errors.Join(err, rerr)
		}
		return res, err
	}

	e := Entry{
		SupervisorID: id, Host: o.host(), TerminalID: terminal, TerminalMachine: LocalMachine,
		MuxBackend: string(backend), Session: session,
	}
	if err := UpsertRegistry(o.Home, e, o.now()); err != nil {
		return res, fmt.Errorf("supervisor %s launched in %s but the registry was not seeded: %w", id, terminal, err)
	}
	res.Action, res.SupervisorID, res.MuxBackend, res.TerminalID, res.Session =
		ActionStarted, id, e.MuxBackend, terminal, session
	return res, nil
}

// prune drops a dead supervisor from the registry and, best effort, the Hub.
func (o Options) prune(ctx context.Context, e Entry) error {
	if err := RemoveRegistry(o.Home, e.SupervisorID, o.now()); err != nil {
		return fmt.Errorf("supervisor %s: registry not pruned: %w", e.SupervisorID, err)
	}
	if err := o.hubOffline(ctx, e.SupervisorID); err != nil {
		return err
	}
	return nil
}

func (o Options) hubOffline(ctx context.Context, id string) error {
	if !o.Server.Enabled || o.HubOffline == nil {
		return nil
	}
	if err := o.HubOffline(ctx, id); err != nil {
		return fmt.Errorf("supervisor %s: hub offline not sent: %w", id, err)
	}
	return nil
}

// supervisorID is --id, then [supervisor] id, then the host name. When a
// supervisor is already live and req.New asks for another, the default gets
// the first free "-2", "-3", ... suffix; an explicit id that is live is
// refused. held is the live and the unverified entries: an unverified id is
// not overwritten.
func (o Options) supervisorID(req StartRequest, held []Entry) (string, error) {
	explicit := req.ID
	if explicit == "" {
		explicit = o.Supervisor.ID
	}
	taken := func(id string) bool {
		return slices.ContainsFunc(held, func(e Entry) bool { return e.SupervisorID == id })
	}
	id := explicit
	if id == "" {
		id = sanitizeHost(o.host())
	}
	if !idPattern.MatchString(id) {
		return "", errs.Configf("supervisor id %q is not 1-128 characters of A-Z a-z 0-9 . _ : @ -", id)
	}
	if !taken(id) {
		return id, nil
	}
	if explicit != "" {
		return "", errs.Configf("supervisor %q is already running; stop it or pick another --id", id)
	}
	for n := 2; ; n++ {
		if cand := id + "-" + strconv.Itoa(n); !taken(cand) && idPattern.MatchString(cand) {
			return cand, nil
		}
	}
}

// sanitizeHost makes a host name a valid supervisor id.
func sanitizeHost(host string) string {
	var b strings.Builder
	for _, r := range host {
		if r < 0x80 && (r == '.' || r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	if b.Len() > 120 {
		return b.String()[:120]
	}
	if b.Len() == 0 {
		return "supervisor"
	}
	return b.String()
}

func (o Options) cwd() (string, error) {
	if o.Supervisor.Cwd == "" {
		return o.Home, nil
	}
	cwd, ok := fspath.ExpandUser(o.Supervisor.Cwd)
	if !ok {
		return "", errs.Configf("[supervisor] cwd %q cannot be expanded", o.Supervisor.Cwd)
	}
	return cwd, nil
}

// launch starts argv in a new supervisor pane and returns its terminal id.
func launch(c multiplexer.Client, backend multiplexer.Backend, id, name string, argv []string, cwd string) (string, error) {
	if backend == multiplexer.BackendHerdrCore {
		hc, ok := c.(herdrCoreTerminals)
		if !ok {
			return "", errors.New("supervisor: herdr-core client cannot launch supervisor terminals")
		}
		return hc.LaunchSupervisor(id, name, argv, cwd)
	}
	var tab multiplexer.TabID
	if c.Layout().Grouped {
		g, err := c.NewGroup(name, cwd)
		if err != nil {
			return "", err
		}
		snap, err := c.Snapshot()
		if err != nil {
			return "", err
		}
		tabs := snap.TabsInGroup(g)
		if len(tabs) == 0 {
			return "", fmt.Errorf("supervisor: new group %s has no tab", g)
		}
		first := tabs[0]
		for _, t := range tabs[1:] {
			if t.Position < first.Position {
				first = t
			}
		}
		tab = first.TabID
	} else {
		t, err := c.NewTab("", name, cwd)
		if err != nil {
			return "", err
		}
		tab = t
	}
	return c.NewPane(tab, name, argv, cwd, true)
}

// Status lists the same-host supervisors with whether each pane is alive. It
// changes nothing: dead entries are reported, not pruned.
func Status(ctx context.Context, o Options) (StatusResult, error) {
	bound, _ := o.backend() // best effort: only a fallback for backend-less Hub entries
	d := o.discover(ctx, bound)
	res := StatusResult{Supervisors: []StatusEntry{}, Warnings: warnings(d)}
	for _, p := range o.probe(d.Entries, bound) {
		res.Supervisors = append(res.Supervisors, statusEntry(p, bound))
	}
	return res, nil
}

func statusEntry(p probed, fallback multiplexer.Backend) StatusEntry {
	s := StatusEntry{
		SupervisorID: p.entry.SupervisorID, MuxBackend: string(backendOf(p.entry, fallback)),
		TerminalID: p.entry.TerminalID, Session: p.entry.Session, LastSeen: p.entry.LastSeen, PaneAlive: p.alive,
	}
	if p.err != nil {
		s.Error = p.err.Error()
	}
	return s
}

// selectTargets picks the supervisors a Stop or Attach names from entries.
func selectTargets(entries []probed, id string, all bool, verb string) ([]probed, error) {
	if id != "" {
		for _, p := range entries {
			if p.entry.SupervisorID == id {
				return []probed{p}, nil
			}
		}
		return nil, nil
	}
	if all || len(entries) <= 1 {
		return entries, nil
	}
	// Only a pane that is alive or unverified can be the one the caller means;
	// the dead ones are cleared along with it.
	var names []string
	for _, p := range entries {
		if p.alive || p.err != nil {
			names = append(names, p.entry.SupervisorID)
		}
	}
	if len(names) <= 1 {
		return entries, nil
	}
	return nil, errs.Configf("several supervisors are live (%s); pass --id to %s one", strings.Join(names, ", "), verb)
}

// Stop closes the selected supervisor pane(s), removes them from the
// registry and, best effort, deregisters them from the Hub. A pane already
// gone still has its registry entry cleared; nothing running is success.
func Stop(ctx context.Context, o Options, req StopRequest) (StopResult, error) {
	res := StopResult{Action: ActionAlreadyStopped}
	bound, _ := o.backend()
	d := o.discover(ctx, bound)
	res.Warnings = warnings(d)
	targets, err := selectTargets(o.probe(d.Entries, bound), req.ID, req.All, "stop")
	if err != nil {
		return res, err
	}
	var failures []error
	for _, p := range targets {
		backend := backendOf(p.entry, bound)
		if gone := p.err == nil && !p.alive; !gone {
			if err := o.closePane(backend, p.entry); err != nil {
				failures = append(failures, fmt.Errorf("supervisor %s: close pane %s: %w", p.entry.SupervisorID, p.entry.TerminalID, err))
				continue
			}
		}
		if err := RemoveRegistry(o.Home, p.entry.SupervisorID, o.now()); err != nil {
			failures = append(failures, fmt.Errorf("supervisor %s: registry not cleaned: %w", p.entry.SupervisorID, err))
			continue
		}
		if err := o.hubOffline(ctx, p.entry.SupervisorID); err != nil {
			res.Warnings = append(res.Warnings, err.Error())
		}
		res.Action = ActionStopped
		res.Stopped = append(res.Stopped, statusEntry(p, bound))
	}
	return res, errors.Join(failures...)
}

func (o Options) closePane(backend multiplexer.Backend, e Entry) error {
	if backend == "" || backend == multiplexer.BackendHeadless {
		return fmt.Errorf("supervisor %s names no interactive multiplexer backend", e.SupervisorID)
	}
	c, err := o.client(backend, e.Session)
	if err != nil {
		return err
	}
	if backend == multiplexer.BackendHerdrCore {
		hc, ok := c.(herdrCoreTerminals)
		if !ok {
			return errors.New("herdr-core client cannot close supervisor terminals")
		}
		return hc.CloseSupervisor(e.TerminalID)
	}
	return c.ClosePane(e.TerminalID, "")
}

// Attach focuses the live supervisor pane. With no live supervisor it fails
// with ErrNotRunning.
func Attach(ctx context.Context, o Options, req AttachRequest) (AttachResult, error) {
	var res AttachResult
	bound, _ := o.backend()
	d := o.discover(ctx, bound)
	var live []probed
	for _, p := range o.probe(d.Entries, bound) {
		if p.alive {
			live = append(live, p)
		}
	}
	targets, err := selectTargets(live, req.ID, false, "attach")
	if err != nil {
		return res, err
	}
	if len(targets) == 0 {
		return res, ErrNotRunning
	}
	e := targets[0].entry
	backend := backendOf(e, bound)
	c, err := o.client(backend, e.Session)
	if err != nil {
		return res, err
	}
	if err := c.FocusPane(e.TerminalID); err != nil {
		return res, err
	}
	return AttachResult{
		SupervisorID: e.SupervisorID, MuxBackend: string(backend), TerminalID: e.TerminalID, Session: e.Session,
		Focused: backend != multiplexer.BackendHerdrCore,
	}, nil
}
