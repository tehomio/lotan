package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/netutil"
)

const (
	supervisorSubcommand     = "supervisor"
	supervisorHeartbeatVerb  = "heartbeat"
	supervisorRenovateVerb   = "renovate"
	supervisorHTTPTimeout    = 3 * time.Second
	defaultSupervisorMachine = "local"
)

// runSupervisorSubcommand dispatches `shachar supervisor <verb>`.
func runSupervisorSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		switch argv[0] {
		case supervisorHeartbeatVerb:
			return runSupervisorHeartbeat(argv[1:], opts, stdout, stderr)
		case supervisorRenovateVerb:
			return runSupervisorRenovate(argv[1:], opts, stdout, stderr)
		case "-h", "--help":
			supervisorUsage(stdout)
			return exitOK
		}
	}
	if len(argv) == 0 {
		if _, err := fmt.Fprintf(stderr, "%s: supervisor needs a verb (heartbeat|renovate)\n", config.Program); err != nil {
			return exitUsage
		}
	} else {
		if _, err := fmt.Fprintf(stderr, "%s: unknown supervisor verb %q (want heartbeat|renovate)\n", config.Program, argv[0]); err != nil {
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
	if renovateRepoScoped(opts) {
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

// renovateRepoScoped reports whether `supervisor renovate` resolves the layered
// repository config: a repo or config was named, or the working directory is in
// a git checkout. An ambiguous git failure also counts, so the refusal surfaces
// from config resolution instead of silently reporting user scope.
func renovateRepoScoped(opts options) bool {
	if opts.repo != "" || opts.config != "" || os.Getenv(repoEnv) != "" || os.Getenv(config.ConfigPathEnv) != "" {
		return true
	}
	lastGitFailure = nil
	if out, ok := runGit("rev-parse", "--show-toplevel"); ok && strings.TrimSpace(out) != "" {
		return true
	}
	return lastGitFailure != nil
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
	fs.StringVar(&id, "id", "", "stable supervisor id (default: <host> or <host>:<terminal>)")
	fs.StringVar(&statusText, "status", "", "short status summary (at most 256 bytes)")
	fs.StringVar(&machine, "machine", defaultSupervisorMachine, "terminal machine name")
	fs.StringVar(&terminalID, "terminal", "", "terminal id (default: $HC_TERMINAL_ID)")
	fs.StringVar(&clientID, "client-id", "", "hub client id hosting the terminal (default: local repo client)")
	fs.BoolVar(&offline, "offline", false, "deregister this supervisor from the hub")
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
	if !server.Enabled {
		return exitOK // [server] enabled = false: there is no hub to report to
	}
	token, err := readHubToken(server.TokenFile)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	if terminalID == "" {
		terminalID = os.Getenv("HC_TERMINAL_ID")
	}
	if id == "" {
		if terminalID != "" {
			id = host + ":" + terminalID
		} else {
			id = host
		}
	}
	if machine == "" {
		machine = defaultSupervisorMachine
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
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, hub.baseURL+"/api/v1/supervisors/"+url.PathEscape(id), nil)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	resp, err := hub.do(req)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return exitOK
	}
	_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: hub returned %d: %s\n", config.Program, resp.StatusCode, strings.TrimSpace(string(body)))
	return exitError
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
	if _, err := fmt.Fprintf(w, "usage: %s supervisor heartbeat [--id ID] [--status TEXT] [--machine MACHINE] [--terminal ID] [--client-id ID] [--offline]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor renovate [--json]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "heartbeat: publish a supervisor liveness heartbeat to the shachar-server hub, or deregister with --offline."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "renovate:  print the effective [supervisor.renovate] settings (read-only; repo-scoped inside a checkout, user-global outside)."); err != nil {
		return
	}
}
