package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/term"
)

// hubAdminTokenEnv names the file holding lotan-server's admin token, for
// `lotan drain` in a worker-mode repository (--hub-token-file wins).
const hubAdminTokenEnv = "LOTAN_HUB_ADMIN_TOKEN_FILE"

// hubDrainTimeout bounds one drain API call.
const hubDrainTimeout = 30 * time.Second

// defaultDoltPort is the port of a server-shape tracker that names none.
const defaultDoltPort = 3306

// registerHubTokenFile adds --hub-token-file to a drain verb's flags.
func registerHubTokenFile(fs *pflag.FlagSet, path *string) {
	fs.StringVar(path, "hub-token-file", "",
		"worker mode: file holding lotan-server's admin token (default $"+hubAdminTokenEnv+", else [server] token_file)")
}

// hubDrains is `lotan drain` in a hub-worker repository ([server] mode =
// "worker"): the drain list is lotan-server's, shared by every worker of the
// repository, and each verb is one call to its /api/v1/repos/{repoId}/drains
// API.
type hubDrains struct {
	base   string
	repoID string
	token  string
	client *http.Client
	asJSON bool
	stdout io.Writer
	stderr io.Writer
}

// hubDrainsFor is the hub drain proxy when cfg's repository runs in worker
// mode. handled is false for a standalone repository, whose drain list stays
// local; when handled and the proxy is nil, code is final.
func hubDrainsFor(cfg config.Config, opts options, tokenFlag string, stdout, stderr io.Writer) (h *hubDrains, code int, handled bool) {
	server := serverFor(cfg)
	if server.Mode != config.ServerModeWorker {
		return nil, exitOK, false
	}
	repoID, err := hubRepoIDFor(cfg)
	if err != nil {
		return nil, admissionError(stderr, err), true
	}
	tokenFile := tokenFlag
	if tokenFile == "" {
		tokenFile = os.Getenv(hubAdminTokenEnv)
	}
	if tokenFile == "" {
		tokenFile = server.TokenFile
	}
	token, err := readHubToken(tokenFile)
	if err != nil {
		return nil, admissionError(stderr, fmt.Errorf("hub token: %w", err)), true
	}
	return &hubDrains{
		base: "http://" + server.Address, repoID: repoID, token: token,
		client: &http.Client{Timeout: hubDrainTimeout}, asJSON: opts.json, stdout: stdout, stderr: stderr,
	}, exitOK, true
}

// hubRepoIDFor is the canonical hub_repo_id of cfg's repository: the one the
// hub last resolved for this loop, else the one it would compute — the
// lowercased owner/repo of the git remote, else the tracker's
// host:port/database.
func hubRepoIDFor(cfg config.Config) (string, error) {
	if id, err := hubclient.LoadHubRepoID(cfg.StateDir); err != nil {
		return "", err
	} else if id != "" {
		return id, nil
	}
	if name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hubclient.RepoName(context.Background(), cfg.RepoRoot))), ".git"); name != "" {
		return name, nil
	}
	identity, ok, err := config.ReadTrackerIdentity(cfg.RepoRoot)
	if err != nil {
		return "", err
	}
	if ok && identity.ServerHost != "" && identity.ServerDatabase != "" {
		port := identity.ServerPort
		if port == 0 {
			port = defaultDoltPort
		}
		return strings.ToLower(strings.TrimSpace(identity.ServerHost)) + ":" + strconv.Itoa(port) + "/" + strings.TrimSpace(identity.ServerDatabase), nil
	}
	return "", errors.New("cannot name this repository to lotan-server: it has no git remote and no server-shape tracker")
}

// drainsPath is the drains API path, with the escaped tail segments added.
func (h *hubDrains) drainsPath(tail ...string) string {
	p := "/api/v1/repos/" + url.PathEscape(h.repoID) + "/drains"
	for _, seg := range tail {
		p += "/" + url.PathEscape(seg)
	}
	return p
}

// call sends one request (body nil for none) and decodes a JSON response
// into out (nil to discard it). The error is already worded for an operator.
func (h *hubDrains) call(method, path string, body proto.Message, out proto.Message) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := protojson.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(context.Background(), hubDrainTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.base+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("lotan-server at %s is unreachable: %w", strings.TrimPrefix(h.base, "http://"), err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, hubDrainError(resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("lotan-server answered an unreadable drain document: %w", err)
		}
	}
	return data, nil
}

// hubDrainError words a refused drain API call. A 403 is the common
// misconfiguration — a per-worker token cannot manage drains — and says how
// to pass the admin token.
func hubDrainError(status int, body []byte) error {
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &e)
	detail := strings.TrimSpace(e.Message)
	if detail == "" {
		detail = strings.TrimSpace(e.Error)
	}
	if status == http.StatusForbidden {
		return fmt.Errorf("lotan-server refused this token (HTTP 403): managing the hub's drains needs its admin token, "+
			"not this worker's own; pass the admin token file with --hub-token-file PATH or $%s", hubAdminTokenEnv)
	}
	if status == http.StatusUnauthorized {
		return fmt.Errorf("lotan-server refused the credentials (HTTP 401); pass its admin token file with --hub-token-file PATH or $%s", hubAdminTokenEnv)
	}
	if detail == "" {
		detail = http.StatusText(status)
	}
	return fmt.Errorf("lotan-server refused the drain request (HTTP %d): %s", status, detail)
}

func (h *hubDrains) fail(err error) int {
	scrubbedPrintf(h.stderr, "%s: drain: %v\n", config.Program, err)
	return exitError
}

// emitJSON writes a proto message as the --json document.
func (h *hubDrains) emitJSON(m proto.Message) {
	data, err := (protojson.MarshalOptions{Multiline: true, EmitUnpopulated: true}).Marshal(m)
	if err != nil {
		_, _ = fmt.Fprintf(h.stderr, "could not render JSON output: %v\n", err)
		return
	}
	_, _ = fmt.Fprintf(h.stdout, "%s\n", data)
}

func (h *hubDrains) add(id, note string, maxPriority *int, ifAbsent bool) int {
	req := &hubpb.HubDrainAddRequest{BeadId: id, Note: note, IfAbsent: ifAbsent}
	if maxPriority != nil {
		p := int32(*maxPriority) //nolint:gosec // 0-4, validated by the flag
		req.MaxPriority = &p
	}
	var entry hubpb.HubDrainEntry
	if _, err := h.call(http.MethodPost, h.drainsPath(), req, &entry); err != nil {
		return h.fail(err)
	}
	if h.asJSON {
		h.emitJSON(&entry)
		return exitOK
	}
	scrubbedPrintf(h.stdout, "added hub drain %s on %s\n", firstNonEmpty(entry.GetBeadId(), id), h.repoID)
	return exitOK
}

func (h *hubDrains) remove(id string) int {
	if _, err := h.call(http.MethodDelete, h.drainsPath(id), nil, nil); err != nil {
		return h.fail(err)
	}
	if h.asJSON {
		emitTo(h.stdout, h.stderr, map[string]string{"removed": id, "hub_repo_id": h.repoID}, "", true)
		return exitOK
	}
	scrubbedPrintf(h.stdout, "removed hub drain %s on %s\n", id, h.repoID)
	return exitOK
}

func (h *hubDrains) allow(ids []string, note string) int {
	for _, id := range ids {
		if _, err := h.call(http.MethodPost, h.drainsPath(id, "allow"), &hubpb.HubDrainAllowRequest{Note: note}, nil); err != nil {
			return h.fail(fmt.Errorf("%s: %w", id, err))
		}
		if !h.asJSON {
			scrubbedPrintf(h.stdout, "allowed %s for unattended work on %s\n", id, h.repoID)
		}
	}
	if h.asJSON {
		emitTo(h.stdout, h.stderr, map[string]any{"allowed": ids, "hub_repo_id": h.repoID}, "", true)
	}
	return exitOK
}

// list is `drain list` (status false) or `drain status [ID]` (status true,
// with each drain's measured progress).
func (h *hubDrains) list(only string, status bool) int {
	var list hubpb.HubDrainList
	if _, err := h.call(http.MethodGet, h.drainsPath(), nil, &list); err != nil {
		return h.fail(err)
	}
	if only != "" {
		kept := list.GetDrains()[:0]
		for _, d := range list.GetDrains() {
			if d.GetBeadId() == only {
				kept = append(kept, d)
			}
		}
		if len(kept) == 0 {
			scrubbedPrintf(h.stderr, "%s is not a hub drain on %s\n", only, h.repoID)
			return exitError
		}
		list.Drains = kept
	}
	if h.asJSON {
		h.emitJSON(&list)
		return exitOK
	}
	if len(list.GetDrains()) == 0 {
		scrubbedPrintf(h.stdout, "no hub drain is active on %s\n", h.repoID)
		return exitOK
	}
	lines := make([]string, 0, len(list.GetDrains()))
	for _, d := range list.GetDrains() {
		ceiling := "none"
		if d.MaxPriority != nil {
			ceiling = fmt.Sprintf("P%d", d.GetMaxPriority())
		}
		line := fmt.Sprintf("%s [%s] ceiling %s %s", d.GetBeadId(), d.GetKind(), ceiling, d.GetNote())
		if p := d.GetProgress(); status && p != nil {
			line = fmt.Sprintf("%s [%s] %d/%d closed, %d workable, %d blocked, %d need a person",
				d.GetBeadId(), d.GetKind(), p.GetClosed(), p.GetTotal(), p.GetWorkable(), len(p.GetBlocked()), len(p.GetNeedsHuman()))
		}
		lines = append(lines, strings.TrimRight(line, " "))
	}
	_, _ = fmt.Fprintln(h.stdout, term.ScrubTerminalText(strings.Join(lines, "\n")))
	return exitOK
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
