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
	supervisorHTTPTimeout    = 3 * time.Second
	defaultSupervisorMachine = "local"
)

// runSupervisorSubcommand dispatches `shachar supervisor <verb>`.
func runSupervisorSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 || argv[0] != supervisorHeartbeatVerb {
		if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
			supervisorUsage(stdout)
			return exitOK
		}
		if len(argv) == 0 {
			if _, err := fmt.Fprintf(stderr, "%s: supervisor needs a verb (heartbeat)\n", config.Program); err != nil {
				return exitUsage
			}
		} else {
			if _, err := fmt.Fprintf(stderr, "%s: unknown supervisor verb %q (want heartbeat)\n", config.Program, argv[0]); err != nil {
				return exitUsage
			}
		}
		supervisorUsage(stderr)
		return exitUsage
	}
	return runSupervisorHeartbeat(argv[1:], opts, stdout, stderr)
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

// Hub URL override for the supervisor: LOTAN_HUB wins over the legacy
// SHACHAR_HUB during Expand (config.LookupEnv).
const (
	hubURLEnv       = "LOTAN_HUB"
	legacyHubURLEnv = "SHACHAR_HUB"
)

// supervisorHubURL is the hub base URL the supervisor reports to: LOTAN_HUB
// (else SHACHAR_HUB), an http(s) URL such as http://host:7420, when set;
// otherwise http://<[server] address>.
func supervisorHubURL(address string) (string, error) {
	raw, name := config.LookupEnv(hubURLEnv, legacyHubURLEnv)
	if raw == "" {
		return "http://" + address, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s=%q is not an http(s)://host[:port] hub URL", name, raw)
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
	if _, err := fmt.Fprintf(w, "usage: %s supervisor heartbeat [--id ID] [--status TEXT] [--machine MACHINE] [--terminal ID] [--client-id ID] [--offline]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Publish a supervisor liveness heartbeat to the shachar-server hub, or deregister with --offline."); err != nil {
		return
	}
}
