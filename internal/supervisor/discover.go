package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/netutil"
)

// HubTimeout bounds the one Hub request discovery makes.
const HubTimeout = 3 * time.Second

// maxHubBody bounds how much of the Hub's reply is read.
const maxHubBody = 1 << 20

// refusedHubTokens remembers, per Hub URL and token (by SHA-256), a token
// the Hub refused the supervisor list (HTTP 403). The refusal is the Hub's
// policy for that token, so asking again with it cannot succeed: a
// long-running caller (the conductor's skill-update delivery retries every
// tick) asks once per process and token, reports the refusal as a warning
// every time, and asks again only with a different token.
var refusedHubTokens sync.Map

// errHubRefusedList is the warning of a Hub that refused this token the
// supervisor list.
var errHubRefusedList = errors.New("hub returned 403: this token may not list supervisors; not asking the hub again with it (use a supervisor or admin token)")

// DiscoverOptions configures DiscoverSameHost.
type DiscoverOptions struct {
	// Home is the user's home directory (the local registry's root).
	Home string
	// LocalHost is this machine's host name; "" asks os.Hostname.
	LocalHost string
	// Now is the clock for staleness; zero means time.Now.
	Now time.Time
	// Server is the resolved [server] table. The Hub is asked only when
	// Server.Enabled is true.
	Server config.Server
	// HubURL is the Hub's base URL (http(s)://host:port); "" means
	// "http://" + Server.Address.
	HubURL string
	// HubTokenFile holds the token sent to the Hub's supervisor list (an
	// admin token, or a supervisor token, which sees the supervisors its
	// repositories cover); "" means Server.TokenFile. Under strict worker
	// auth that file holds a worker token the Hub refuses, so callers pass
	// the admin or supervisor one.
	HubTokenFile string
	// BoundBackend is the caller's bound multiplexer backend. A Hub-only
	// entry that names no backend is taken to live in it, unless it is empty
	// or headless (a headless backend has no panes to type into).
	BoundBackend multiplexer.Backend
	// Client replaces the Hub HTTP client (tests); nil means
	// netutil.NewHTTPClient(HubTimeout, true), which never follows a redirect
	// so the bearer token cannot leave for another host.
	Client *http.Client
}

// Discovery is what DiscoverSameHost found. Warnings are non-fatal
// failures of one source (the other source's entries are still returned).
type Discovery struct {
	Entries  []Entry
	Warnings []error
}

// DiscoverSameHost merges the live supervisors on this host from the local
// registry and, when [server] is enabled, the Hub. A supervisor counts when
// its host is LocalHost, its terminal machine is "local" and it names a
// terminal. For a supervisor id both know, the local entry wins (its
// mux_backend and session are authoritative); a Hub-only entry with no
// backend falls back to BoundBackend. Entries are sorted by supervisor id.
func DiscoverSameHost(ctx context.Context, o DiscoverOptions) Discovery {
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	host := o.LocalHost
	if host == "" {
		host, _ = os.Hostname()
	}
	var d Discovery
	byID := map[string]Entry{}

	local, err := LoadLiveLocal(o.Home, now)
	if err != nil {
		d.Warnings = append(d.Warnings, fmt.Errorf("local supervisor registry: %w", err))
	}
	for _, e := range local {
		if sameHost(e, host) {
			byID[e.SupervisorID] = e
		}
	}

	if o.Server.Enabled {
		hub, err := hubSupervisors(ctx, o)
		if err != nil {
			d.Warnings = append(d.Warnings, fmt.Errorf("hub supervisors: %w", err))
		}
		fallback := ""
		if o.BoundBackend != "" && o.BoundBackend != multiplexer.BackendHeadless {
			fallback = string(o.BoundBackend)
		}
		for _, e := range hub {
			if !sameHost(e, host) {
				continue
			}
			if _, ok := byID[e.SupervisorID]; ok {
				continue
			}
			if e.MuxBackend == "" {
				e.MuxBackend = fallback
			}
			byID[e.SupervisorID] = e
		}
	}

	for _, e := range byID {
		d.Entries = append(d.Entries, e)
	}
	sort.Slice(d.Entries, func(i, j int) bool { return d.Entries[i].SupervisorID < d.Entries[j].SupervisorID })
	return d
}

func sameHost(e Entry, host string) bool {
	return e.SupervisorID != "" && host != "" && e.Host == host && e.TerminalMachine == LocalMachine && e.TerminalID != ""
}

// hubSupervisors lists the Hub's live supervisors. It never echoes the
// token or the Hub's reply body in an error.
func hubSupervisors(ctx context.Context, o DiscoverOptions) ([]Entry, error) {
	base := o.HubURL
	if base == "" {
		base = "http://" + o.Server.Address
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New("not an http(s)://host[:port] hub URL")
	}
	tokenFile := o.HubTokenFile
	if tokenFile == "" {
		tokenFile = o.Server.TokenFile
	}
	token, err := hubserver.ReadToken(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read token: %w", err)
	}
	sum := sha256.Sum256([]byte(token))
	refusedKey := strings.TrimRight(u.String(), "/") + "\x00" + hex.EncodeToString(sum[:])
	if _, refused := refusedHubTokens.Load(refusedKey); refused {
		return nil, errHubRefusedList
	}
	client := o.Client
	if client == nil {
		client = netutil.NewHTTPClient(HubTimeout, true)
	}
	ctx, cancel := context.WithTimeout(ctx, HubTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(u.String(), "/")+"/api/v1/supervisors", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("request failed: " + redact(err, token))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden {
		refusedHubTokens.Store(refusedKey, struct{}{})
		return nil, errHubRefusedList
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hub returned %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHubBody))
	if err != nil {
		return nil, fmt.Errorf("read reply: %w", err)
	}
	var list hubpb.SupervisorList
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, &list); err != nil {
		return nil, errors.New("reply is not a supervisor list")
	}
	var out []Entry
	for _, s := range list.GetSupervisors() {
		if s.GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE &&
			s.GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_DEGRADED {
			continue
		}
		seen, _ := time.Parse(time.RFC3339, s.GetLastSeen())
		out = append(out, Entry{
			SupervisorID:    s.GetSupervisorId(),
			Host:            s.GetHost(),
			TerminalID:      s.GetTerminalId(),
			TerminalMachine: s.GetTerminalMachine(),
			LastSeen:        seen,
		})
	}
	return out, nil
}

// redact is err's text with the token removed, should a transport echo it.
func redact(err error, token string) string {
	msg := err.Error()
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
	}
	return msg
}
