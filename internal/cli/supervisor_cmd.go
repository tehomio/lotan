package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/zellij"
)

const (
	supervisorSubcommand     = "supervisor"
	supervisorHeartbeatVerb  = "heartbeat"
	supervisorAlertsVerb     = "alerts"
	supervisorRenovateVerb   = "renovate"
	supervisorHTTPTimeout    = 3 * time.Second
	defaultSupervisorMachine = "local"
)

// runSupervisorSubcommand dispatches `lotan supervisor <verb>`.
func runSupervisorSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		switch argv[0] {
		case supervisorHeartbeatVerb:
			return runSupervisorHeartbeat(argv[1:], opts, stdout, stderr)
		case supervisorAlertsVerb:
			return runSupervisorAlerts(argv[1:], opts, stdout, stderr)
		case supervisorRenovateVerb:
			return runSupervisorRenovate(argv[1:], opts, stdout, stderr)
		case supervisorStartVerb:
			return runSupervisorStart(argv[1:], opts, stdout, stderr)
		case supervisorStopVerb:
			return runSupervisorStop(argv[1:], opts, stdout, stderr)
		case supervisorStatusVerb:
			return runSupervisorStatus(argv[1:], opts, stdout, stderr)
		case supervisorAttachVerb:
			return runSupervisorAttach(argv[1:], opts, stdout, stderr)
		case "-h", "--help":
			supervisorUsage(stdout)
			return exitOK
		}
	}
	if len(argv) == 0 {
		if _, err := fmt.Fprintf(stderr, "%s: supervisor needs a verb (start, stop, status, attach, heartbeat, alerts, renovate)\n", config.Program); err != nil {
			return exitUsage
		}
	} else {
		if _, err := fmt.Fprintf(stderr, "%s: unknown supervisor verb %q (want start, stop, status, attach, heartbeat, alerts or renovate)\n", config.Program, argv[0]); err != nil {
			return exitUsage
		}
	}
	supervisorUsage(stderr)
	return exitUsage
}

// supervisorRenovateSchema names the `supervisor renovate --json` document.
const supervisorRenovateSchema = "lotan.supervisor.renovate/v1"

// supervisorRenovateDocument is the `supervisor renovate --json` payload; field
// order is key order. active is what the supervisor gates the Renovate skill on.
type supervisorRenovateDocument struct {
	Schema              string   `json:"schema"`
	Scope               string   `json:"scope"`
	RepoRoot            string   `json:"repo_root"`
	Enabled             bool     `json:"enabled"`
	Active              bool     `json:"active"`
	StateFile           string   `json:"state_file"`
	PollIntervalMinutes int      `json:"poll_interval_minutes"`
	AutoMergeMajors     bool     `json:"auto_merge_majors"`
	MergeMethod         string   `json:"merge_method"`
	MaxFixAttempts      int      `json:"max_fix_attempts"`
	Authors             []string `json:"authors"`
	Labels              []string `json:"labels"`
}

// runSupervisorRenovate implements `supervisor renovate [--json]`: the effective
// [supervisor.renovate] settings for a repository (layered) or, outside any
// repository, the user-global ones. It is strictly read-only.
func runSupervisorRenovate(argv []string, opts options, stdout, stderr io.Writer) int {
	var asJSON bool
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorRenovateVerb)
	fs.BoolVar(&asJSON, "json", false, "machine-readable output")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}

	home, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor renovate: %v\n", config.Program, err)
		return exitError
	}
	doc := supervisorRenovateDocument{Schema: supervisorRenovateSchema, StateFile: config.SupervisorRenovateStatePath(home)}
	var settings config.SupervisorRenovate
	if supervisorInRepoScope(opts) {
		// resolveConfig, not buildConfig: inspection creates nothing.
		cfg, err := resolveConfig(opts)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: supervisor renovate: %v\n", config.Program, err)
			return exitError
		}
		doc.Scope, doc.RepoRoot, settings = "repo", cfg.RepoRoot, cfg.Supervisor.Renovate
	} else {
		settings, err = config.LoadSupervisorRenovate(home)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: supervisor renovate: %v\n", config.Program, err)
			return exitError
		}
		doc.Scope = "user"
	}
	doc.Enabled = settings.Enabled
	doc.Active = settings.Enabled && len(settings.Authors) > 0
	doc.PollIntervalMinutes = settings.PollIntervalMinutes
	doc.AutoMergeMajors = settings.AutoMergeMajors
	doc.MergeMethod = settings.MergeMethod
	doc.MaxFixAttempts = settings.MaxFixAttempts
	doc.Authors = nonNilStrings(settings.Authors)
	doc.Labels = nonNilStrings(settings.Labels)

	emitTo(stdout, stderr, doc, renderSupervisorRenovate(doc), opts.json || asJSON)
	return exitOK
}

// renderSupervisorRenovate is the compact text form of the document.
func renderSupervisorRenovate(d supervisorRenovateDocument) string {
	head := "renovate: disabled"
	if d.Active {
		head = fmt.Sprintf("renovate: enabled (poll %dm, merge %s, auto_merge_majors=%t, max_fix_attempts=%d, authors=%s)",
			d.PollIntervalMinutes, d.MergeMethod, d.AutoMergeMajors, d.MaxFixAttempts, strings.Join(d.Authors, ","))
	}
	return head + "\nstate: " + d.StateFile
}

func runSupervisorHeartbeat(argv []string, opts options, stdout, stderr io.Writer) int {
	var id, statusText, machine, terminalID, clientID string
	var offline bool
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorHeartbeatVerb)
	fs.StringVar(&id, "id", "", "stable supervisor id (default: $LOTAN_SUPERVISOR_ID, else <host> or <host>:<terminal>)")
	fs.StringVar(&statusText, "status", "", "short status summary (at most 256 bytes)")
	fs.StringVar(&machine, "machine", defaultSupervisorMachine, "terminal machine name")
	fs.StringVar(&terminalID, "terminal", "", "terminal id (default: $HC_TERMINAL_ID, $HERDR_PANE_ID, $ZELLIJ_PANE_ID or $TMUX_PANE)")
	fs.StringVar(&clientID, "client-id", "", "hub client id hosting the terminal (default: local repo client)")
	fs.BoolVar(&offline, "offline", false, "deregister this supervisor from the hub and the local registry")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}

	home, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	server, err := config.LoadServer(home)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	pane := detectSupervisorPane(terminalID, os.Getenv)
	terminalID = pane.terminalID
	if id == "" {
		// A pane `supervisor start` launched carries the id its registry entry
		// was seeded under, so its heartbeats refresh that entry.
		switch env := os.Getenv(supervisor.EnvSupervisorID); {
		case env != "":
			id = env
		case terminalID != "":
			id = host + ":" + terminalID
		default:
			id = host
		}
	}
	if machine == "" {
		machine = defaultSupervisorMachine
	}
	// The same-host registry is kept whether or not a hub is configured, so a
	// hub-less host's live supervisor is still discoverable for direct briefs.
	syncSupervisorRegistry(home, supervisor.Entry{
		SupervisorID:    id,
		Host:            host,
		TerminalID:      terminalID,
		TerminalMachine: machine,
		MuxBackend:      string(pane.backend),
		Session:         pane.session,
	}, offline, stderr)
	if !server.Enabled {
		return exitOK // [server] enabled = false: there is no hub to report to
	}
	token, err := readHubToken(server.TokenFile)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	if !offline && clientID == "" && terminalID != "" {
		clientID = resolveLocalHubClientID(opts, host)
	}

	baseURL, err := supervisorHubURL(server.Address)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	hub := hubHTTP{
		// Proxy- and corporate-CA-aware; redirects are never followed so the
		// bearer token cannot travel to another host.
		client:  netutil.NewHTTPClient(supervisorHTTPTimeout, true),
		baseURL: baseURL,
		token:   token,
	}
	if offline {
		return sendSupervisorOffline(hub, id, stderr)
	}
	hb := &hubpb.SupervisorHeartbeat{
		SupervisorId:     id,
		Host:             host,
		StatusText:       statusText,
		TerminalClientId: clientID,
		TerminalMachine:  machine,
		TerminalId:       terminalID,
	}
	return sendSupervisorHeartbeat(hub, hb, opts.json, stdout, stderr)
}

// supervisorPane is the terminal a supervisor heartbeat reports from.
type supervisorPane struct {
	terminalID string
	backend    multiplexer.Backend // "" when the terminal's multiplexer is unknown
	session    string
}

// detectSupervisorPane resolves the supervisor's terminal and multiplexer
// from the flag value, else the first marker the environment carries:
// $HC_TERMINAL_ID (herdr-core), $HERDR_PANE_ID (herdr), $ZELLIJ_PANE_ID with
// $ZELLIJ_SESSION_NAME (zellij) or $TMUX_PANE (tmux). A flag terminal that is
// not the ambient pane has no known multiplexer.
func detectSupervisorPane(flag string, getenv func(string) string) supervisorPane {
	zellijPane := getenv("ZELLIJ_PANE_ID")
	if zellijPane != "" && !strings.HasPrefix(zellijPane, zellij.TerminalPanePrefix) {
		zellijPane = zellij.TerminalPanePrefix + zellijPane
	}
	candidates := []supervisorPane{
		{terminalID: getenv(herdrcore.EnvTerminalID), backend: multiplexer.BackendHerdrCore},
		{terminalID: getenv("HERDR_PANE_ID"), backend: multiplexer.BackendHerdr},
		{terminalID: zellijPane, backend: multiplexer.BackendZellij, session: getenv("ZELLIJ_SESSION_NAME")},
		{terminalID: getenv("TMUX_PANE"), backend: multiplexer.BackendTmux},
	}
	for _, c := range candidates {
		if c.terminalID == "" {
			continue
		}
		if flag == "" || flag == c.terminalID {
			return c
		}
	}
	return supervisorPane{terminalID: flag}
}

// syncSupervisorRegistry records e in (or, offline, removes it from) the local
// same-host registry and, on herdr-core, stamps (or clears) the pane's
// lotan.supervisor label that opts it in to direct briefs. Both are best
// effort: a failure is a stderr warning and never fails the heartbeat.
func syncSupervisorRegistry(home string, e supervisor.Entry, offline bool, stderr io.Writer) {
	now := time.Now()
	var err error
	if offline {
		err = supervisor.RemoveRegistry(home, e.SupervisorID, now)
	} else {
		err = supervisor.UpsertRegistry(home, e, now)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: warning: local supervisor registry: %v\n", config.Program, err)
	}
	if e.MuxBackend != string(multiplexer.BackendHerdrCore) || e.TerminalID == "" {
		return
	}
	label := e.SupervisorID
	if offline {
		label = ""
	}
	hc := herdrcore.NewCLI(herdrCoreRunner, zellij.EnvironMap(), 0, nil)
	if err := hc.SetSupervisorLabel(e.TerminalID, label); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: warning: herdr-core supervisor label: %v\n", config.Program, err)
	}
}

// supervisorAlertsSchema versions the `supervisor alerts --json` document.
const supervisorAlertsSchema = "lotan.supervisor.alerts/v1"

// supervisorAlertsDocument is the `supervisor alerts --json` document; field
// order is key order. Slices and maps are never nil.
type supervisorAlertsDocument struct {
	Schema              string                          `json:"schema"`
	Scope               string                          `json:"scope"`
	RepoRoot            string                          `json:"repo_root"`
	Enabled             bool                            `json:"enabled"`
	Active              bool                            `json:"active"`
	StateFile           string                          `json:"state_file"`
	PollIntervalSeconds int                             `json:"poll_interval_seconds"`
	LookbackHours       int                             `json:"lookback_hours"`
	DrainMode           string                          `json:"drain_mode"`
	MaxDrainPriority    *int                            `json:"max_drain_priority"`
	Sources             []supervisorAlertSourceDocument `json:"sources"`
}

// supervisorAlertSourceDocument is one source with its effective values:
// target_repo, drain_mode, max_drain_priority and channel_repos are resolved.
type supervisorAlertSourceDocument struct {
	Name             string            `json:"name"`
	Enabled          bool              `json:"enabled"`
	Provider         string            `json:"provider"`
	Transport        string            `json:"transport"`
	Server           string            `json:"server"`
	Command          []string          `json:"command"`
	Endpoint         string            `json:"endpoint"`
	CredentialEnv    string            `json:"credential_env"`
	ChannelPatterns  []string          `json:"channel_patterns"`
	ExcludeChannels  []string          `json:"exclude_channels"`
	TargetRepo       string            `json:"target_repo"`
	ChannelRepos     map[string]string `json:"channel_repos"`
	DrainMode        string            `json:"drain_mode"`
	MaxDrainPriority *int              `json:"max_drain_priority"`
	ParentEpic       string            `json:"parent_epic"`
}

func runSupervisorAlerts(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorAlertsVerb)
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	doc, err := newSupervisorAlertsDocument(opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor alerts: %v\n", config.Program, err)
		return exitError
	}
	var out []byte
	if asJSON {
		encoded, err := encodeJSONDocument(doc)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: supervisor alerts: %v\n", config.Program, err)
			return exitError
		}
		out = append(encoded, '\n')
	} else {
		out = []byte(term.ScrubTerminalText(doc.text()))
	}
	if _, err := stdout.Write(out); err != nil {
		return exitUsage
	}
	return exitOK
}

// supervisorInRepoScope reports whether the invocation names or sits in
// a repository: an explicit repo or config (flag or environment), or a git
// work tree (through the runGit seam). An ambiguous git failure also selects
// the repo scope, so the layered load reports it rather than the user scope
// hiding it.
func supervisorInRepoScope(opts options) bool {
	if opts.repo != "" || opts.config != "" || os.Getenv(repoEnv) != "" || os.Getenv(config.ConfigPathEnv) != "" {
		return true
	}
	lastGitFailure = nil
	if out, ok := runGit("rev-parse", "--show-toplevel"); ok {
		return strings.TrimSpace(out) != ""
	}
	return lastGitFailure != nil
}

func newSupervisorAlertsDocument(opts options) (supervisorAlertsDocument, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return supervisorAlertsDocument{}, err
	}
	var alerts config.SupervisorAlerts
	scope, repoRoot := "user", ""
	if supervisorInRepoScope(opts) {
		cfg, err := resolveConfig(opts)
		if err != nil {
			return supervisorAlertsDocument{}, err
		}
		alerts, scope, repoRoot = cfg.Supervisor.Alerts, "repo", cfg.RepoRoot
	} else if alerts, err = config.LoadSupervisorAlerts(home); err != nil {
		return supervisorAlertsDocument{}, err
	}
	doc := supervisorAlertsDocument{
		Schema:              supervisorAlertsSchema,
		Scope:               scope,
		RepoRoot:            repoRoot,
		Enabled:             alerts.Enabled,
		StateFile:           config.SupervisorAlertsStatePath(home),
		PollIntervalSeconds: alerts.PollIntervalSeconds,
		LookbackHours:       alerts.LookbackHours,
		DrainMode:           alerts.DrainMode,
		MaxDrainPriority:    alerts.MaxDrainPriority,
		Sources:             []supervisorAlertSourceDocument{},
	}
	names := make([]string, 0, len(alerts.Sources))
	for name := range alerts.Sources {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		src, err := effectiveAlertSource(name, alerts, repoRoot)
		if err != nil {
			return supervisorAlertsDocument{}, err
		}
		doc.Active = doc.Active || (alerts.Enabled && src.Enabled)
		doc.Sources = append(doc.Sources, src)
	}
	return doc, nil
}

// effectiveAlertSource resolves one source against the top-level policy and
// the repository: an empty target_repo inherits repoRoot, an empty drain_mode
// or nil max_drain_priority inherits the top level, and every path is
// expanded.
func effectiveAlertSource(name string, alerts config.SupervisorAlerts, repoRoot string) (supervisorAlertSourceDocument, error) {
	src := alerts.Sources[name]
	target := repoRoot
	if src.TargetRepo != "" {
		expanded, err := expandAlertPath(name, "target_repo", src.TargetRepo)
		if err != nil {
			return supervisorAlertSourceDocument{}, err
		}
		target = expanded
	}
	channelRepos := make(map[string]string, len(src.ChannelRepos))
	for glob, repo := range src.ChannelRepos {
		expanded, err := expandAlertPath(name, "channel_repos", repo)
		if err != nil {
			return supervisorAlertSourceDocument{}, err
		}
		channelRepos[glob] = expanded
	}
	drainMode := alerts.DrainMode
	if src.DrainMode != "" {
		drainMode = src.DrainMode
	}
	maxPriority := alerts.MaxDrainPriority
	if src.MaxDrainPriority != nil {
		maxPriority = src.MaxDrainPriority
	}
	return supervisorAlertSourceDocument{
		Name:             name,
		Enabled:          src.Enabled,
		Provider:         src.Provider,
		Transport:        src.Transport,
		Server:           src.Server,
		Command:          nonNilStrings(src.Command),
		Endpoint:         src.Endpoint,
		CredentialEnv:    src.CredentialEnv,
		ChannelPatterns:  nonNilStrings(src.ChannelPatterns),
		ExcludeChannels:  nonNilStrings(src.ExcludeChannels),
		TargetRepo:       target,
		ChannelRepos:     channelRepos,
		DrainMode:        drainMode,
		MaxDrainPriority: maxPriority,
		ParentEpic:       src.ParentEpic,
	}, nil
}

func expandAlertPath(source, key, value string) (string, error) {
	expanded, ok := fspath.ExpandUser(value)
	if !ok {
		return "", fmt.Errorf("supervisor.alerts.sources.%s.%s: cannot expand the home directory", source, key)
	}
	return expanded, nil
}

// text renders the document compactly for a human.
func (d supervisorAlertsDocument) text() string {
	var b strings.Builder
	active := 0
	for _, s := range d.Sources {
		if s.Enabled {
			active++
		}
	}
	switch {
	case !d.Enabled:
		b.WriteString("alerts: disabled\n")
	case !d.Active:
		b.WriteString("alerts: enabled (no active sources)\n")
	default:
		fmt.Fprintf(&b, "alerts: enabled (%d active source(s), poll %ds, lookback %dh, drain %s)\n",
			active, d.PollIntervalSeconds, d.LookbackHours, d.DrainMode)
		for _, s := range d.Sources {
			state := "disabled"
			if s.Enabled {
				state = "enabled"
			}
			fmt.Fprintf(&b, "- %s [%s/%s]: %s target=%s patterns=%s\n",
				s.Name, s.Provider, s.Transport, state, s.TargetRepo, strings.Join(s.ChannelPatterns, ","))
		}
	}
	fmt.Fprintf(&b, "state: %s\n", d.StateFile)
	return b.String()
}

// Hub URL override for the supervisor.
const hubURLEnv = "LOTAN_HUB"

// supervisorHubURL is the hub base URL the supervisor reports to: LOTAN_HUB, an http(s) URL such as http://host:7420, when set;
// otherwise http://<[server] address>.
func supervisorHubURL(address string) (string, error) {
	raw := os.Getenv(hubURLEnv)
	if raw == "" {
		return "http://" + address, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s=%q is not an http(s)://host[:port] hub URL", hubURLEnv, raw)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// hubHTTP is the hub's JSON API as the supervisor command calls it.
type hubHTTP struct {
	client  *http.Client
	baseURL string
	token   string
}

// do sends req with the bearer token, when there is one.
func (h hubHTTP) do(req *http.Request) (*http.Response, error) {
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	return h.client.Do(req)
}

func resolveLocalHubClientID(opts options, host string) string {
	cfg, err := buildConfig(opts)
	if err != nil {
		return ""
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		return ""
	}
	return hubserver.ClientID(hubclient.MachineID(), host, layout.RepoKey, cfg.StateDir)
}

func sendSupervisorOffline(hub hubHTTP, id string, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), supervisorHTTPTimeout)
	defer cancel()
	if err := hubSupervisorOffline(ctx, hub, id); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	return exitOK
}

// hubSupervisorOffline deregisters id from the hub; an id the hub does not
// know is already offline.
func hubSupervisorOffline(ctx context.Context, hub hubHTTP, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, hub.baseURL+"/api/v1/supervisors/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	resp, err := hub.do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("hub returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

func sendSupervisorHeartbeat(hub hubHTTP, hb *hubpb.SupervisorHeartbeat, asJSON bool, stdout, stderr io.Writer) int {
	payload, err := protojson.Marshal(hb)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hub.baseURL+"/api/v1/supervisors/heartbeat", bytes.NewReader(payload))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hub.do(req)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: hub returned %d: %s\n", config.Program, resp.StatusCode, strings.TrimSpace(string(body)))
		return exitError
	}
	if asJSON {
		if _, err := fmt.Fprintf(stdout, "%s\n", bytes.TrimSpace(body)); err != nil {
			return exitUsage
		}
	}
	return exitOK
}

func supervisorUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s supervisor start [--id ID] [--new] [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor stop [--id ID | --all] [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor status [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor attach [--id ID]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor heartbeat [--id ID] [--status TEXT] [--machine MACHINE] [--terminal ID] [--client-id ID] [--offline]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor alerts [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor renovate [--json]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "start     launches the local-only [supervisor] command in an interactive multiplexer pane; one per host unless --new."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "stop      closes the supervisor pane(s) and clears them from the registry."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "status    lists this host's supervisors and whether each pane is alive."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "attach    focuses the live supervisor pane."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "heartbeat publishes a supervisor liveness heartbeat to the lotan-server hub and the local same-host registry, or deregisters with --offline."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "alerts    prints the effective local-only [supervisor.alerts] configuration (repo scope inside a repository, user scope outside)."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "renovate  prints the effective local-only [supervisor.renovate] configuration (repo scope inside a repository, user scope outside)."); err != nil {
		return
	}
}

// The interactive supervisor lifecycle verbs (internal/supervisor's Start,
// Stop, Status and Attach).
const (
	supervisorStartVerb  = "start"
	supervisorStopVerb   = "stop"
	supervisorStatusVerb = "status"
	supervisorAttachVerb = "attach"

	// supervisorControlSchema versions the `supervisor start|stop --json` documents.
	supervisorControlSchema = "lotan.supervisor.control/v1"
	// supervisorStatusSchema versions the `supervisor status --json` document.
	supervisorStatusSchema = "lotan.supervisor.status/v1"
)

// supervisorStartDocument is `supervisor start --json`.
type supervisorStartDocument struct {
	Schema string `json:"schema"`
	Verb   string `json:"verb"`
	supervisor.StartResult
}

// supervisorStopDocument is `supervisor stop --json`; stopped is [] when
// nothing ran.
type supervisorStopDocument struct {
	Schema   string                   `json:"schema"`
	Verb     string                   `json:"verb"`
	Action   string                   `json:"action"`
	Stopped  []supervisor.StatusEntry `json:"stopped"`
	Warnings []string                 `json:"warnings"`
}

// supervisorStatusDocument is `supervisor status --json`.
type supervisorStatusDocument struct {
	Schema      string                   `json:"schema"`
	Supervisors []supervisor.StatusEntry `json:"supervisors"`
	Warnings    []string                 `json:"warnings"`
}

// supervisorLifecycleOptions resolves what the lifecycle needs: the
// [supervisor] launch keys and [multiplexer] backend from the layered config
// inside a repository (user-global outside one), the user-global [server],
// the global --multiplexer and --session, and the real multiplexer clients.
func supervisorLifecycleOptions(opts options) (supervisor.Options, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return supervisor.Options{}, err
	}
	cfg := config.Config{Multiplexer: config.DefaultMultiplexer()}
	if supervisorInRepoScope(opts) {
		// resolveConfig: starting a pane creates nothing in the repository.
		if cfg, err = resolveConfig(opts); err != nil {
			return supervisor.Options{}, err
		}
	} else if cfg.Supervisor, err = config.LoadSupervisor(home); err != nil {
		return supervisor.Options{}, err
	}
	server, err := config.LoadServer(home)
	if err != nil {
		return supervisor.Options{}, err
	}
	return supervisor.Options{
		Home:          home,
		Supervisor:    cfg.Supervisor,
		Server:        server,
		MuxFlag:       opts.multiplexer,
		MuxConfigured: cfg.Multiplexer.Backend,
		Session:       opts.session,
		Client: func(backend multiplexer.Backend, session string) (multiplexer.Client, error) {
			return newMultiplexer(cfg, backend, session, nil)
		},
		HubOffline: func(ctx context.Context, id string) error {
			token, err := readHubToken(server.TokenFile)
			if err != nil {
				return err
			}
			baseURL, err := supervisorHubURL(server.Address)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, supervisorHTTPTimeout)
			defer cancel()
			hub := hubHTTP{client: netutil.NewHTTPClient(supervisorHTTPTimeout, true), baseURL: baseURL, token: token}
			return hubSupervisorOffline(ctx, hub, id)
		},
	}, nil
}

// supervisorFailure reports a lifecycle error, exit 2.
func supervisorFailure(stderr io.Writer, verb string, err error) int {
	scrubbedPrintf(stderr, "%s: supervisor %s: %v\n", config.Program, verb, err)
	return exitError
}

func runSupervisorStart(argv []string, opts options, stdout, stderr io.Writer) int {
	var req supervisor.StartRequest
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorStartVerb)
	fs.StringVar(&req.ID, "id", "", "supervisor id (default: [supervisor] id, else the host name)")
	fs.BoolVar(&req.New, "new", false, "start another supervisor even when one is live")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return supervisorFailure(stderr, supervisorStartVerb, err)
	}
	res, err := supervisor.Start(context.Background(), o, req)
	if err != nil {
		return supervisorFailure(stderr, supervisorStartVerb, err)
	}
	doc := supervisorStartDocument{Schema: supervisorControlSchema, Verb: supervisorStartVerb, StartResult: res}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(supervisorStartText(res)), asJSON)
	return exitOK
}

func supervisorStartText(res supervisor.StartResult) string {
	var b strings.Builder
	for _, w := range res.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	for _, id := range res.Pruned {
		fmt.Fprintf(&b, "pruned dead supervisor %s\n", id)
	}
	fmt.Fprintf(&b, "supervisor %s: %s (%s %s)", res.SupervisorID, strings.ReplaceAll(res.Action, "_", " "), res.MuxBackend, res.TerminalID)
	return b.String()
}

func runSupervisorStop(argv []string, opts options, stdout, stderr io.Writer) int {
	var req supervisor.StopRequest
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorStopVerb)
	fs.StringVar(&req.ID, "id", "", "the supervisor to stop")
	fs.BoolVar(&req.All, "all", false, "stop every supervisor on this host")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	if req.ID != "" && req.All {
		return refuseUsage(stderr, "supervisor stop takes --id or --all, not both", supervisorUsage)
	}
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return supervisorFailure(stderr, supervisorStopVerb, err)
	}
	res, err := supervisor.Stop(context.Background(), o, req)
	doc := newSupervisorStopDocument(res)
	if err != nil {
		if len(res.Stopped) > 0 {
			emitTo(stdout, stderr, doc, term.ScrubTerminalText(supervisorStopText(res)), asJSON)
		}
		return supervisorFailure(stderr, supervisorStopVerb, err)
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(supervisorStopText(res)), asJSON)
	return exitOK
}

func newSupervisorStopDocument(res supervisor.StopResult) supervisorStopDocument {
	stopped := res.Stopped
	if stopped == nil {
		stopped = []supervisor.StatusEntry{}
	}
	return supervisorStopDocument{
		Schema: supervisorControlSchema, Verb: supervisorStopVerb, Action: res.Action,
		Stopped: stopped, Warnings: nonNilStrings(res.Warnings),
	}
}

func supervisorStopText(res supervisor.StopResult) string {
	var b strings.Builder
	for _, w := range res.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	if len(res.Stopped) == 0 {
		b.WriteString("supervisor: already stopped")
	}
	for _, s := range res.Stopped {
		fmt.Fprintf(&b, "supervisor %s: stopped (%s %s)\n", s.SupervisorID, s.MuxBackend, s.TerminalID)
	}
	return b.String()
}

func runSupervisorStatus(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorStatusVerb)
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return supervisorFailure(stderr, supervisorStatusVerb, err)
	}
	res, err := supervisor.Status(context.Background(), o)
	if err != nil {
		return supervisorFailure(stderr, supervisorStatusVerb, err)
	}
	doc := supervisorStatusDocument{Schema: supervisorStatusSchema, Supervisors: res.Supervisors, Warnings: nonNilStrings(res.Warnings)}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(supervisorStatusText(doc)), asJSON)
	return exitOK
}

func supervisorStatusText(doc supervisorStatusDocument) string {
	var b strings.Builder
	for _, w := range doc.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	if len(doc.Supervisors) == 0 {
		b.WriteString("no supervisor is running on this host")
	}
	for _, s := range doc.Supervisors {
		state := "pane alive"
		switch {
		case s.Error != "":
			state = "pane unverified: " + s.Error
		case !s.PaneAlive:
			state = "pane gone"
		}
		fmt.Fprintf(&b, "%s  %s %s  %s\n", s.SupervisorID, s.MuxBackend, s.TerminalID, state)
	}
	return b.String()
}

func runSupervisorAttach(argv []string, opts options, stdout, stderr io.Writer) int {
	var req supervisor.AttachRequest
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorAttachVerb)
	fs.StringVar(&req.ID, "id", "", "the supervisor to focus")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return supervisorFailure(stderr, supervisorAttachVerb, err)
	}
	res, err := supervisor.Attach(context.Background(), o, req)
	if err != nil {
		return supervisorFailure(stderr, supervisorAttachVerb, err)
	}
	if res.Focused {
		scrubbedPrintf(stdout, "focused supervisor %s (%s %s)\n", res.SupervisorID, res.MuxBackend, res.TerminalID)
	} else {
		scrubbedPrintf(stdout, "supervisor %s is live in %s terminal %s; %s has no focus verb, open it from the multiplexer\n",
			res.SupervisorID, res.MuxBackend, res.TerminalID, res.MuxBackend)
	}
	return exitOK
}
