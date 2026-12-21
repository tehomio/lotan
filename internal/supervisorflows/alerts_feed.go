// Package supervisorflows holds the supervisor's deterministic flows: Go code
// that does the routine work of a supervisor tick without an LLM wake.
//
// The alert feed client for the generic lotan.supervisor.alerts.feed/v1
// contract lives in alerts_feed.go.
package supervisorflows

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
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/oidcclient"
)

// AlertsFeedSchema is the only feed schema version this client accepts.
const AlertsFeedSchema = "lotan.supervisor.alerts.feed/v1"

const (
	// alertsFeedTimeout bounds one HTTP poll and one command run.
	alertsFeedTimeout = 15 * time.Second
	// alertsFeedBodyCap bounds the response body and command stdout.
	alertsFeedBodyCap = 4 << 20
	// alertsFeedLimit is the message limit requested from an HTTP feed.
	alertsFeedLimit = 200
)

// AlertsFeed is one poll's normalized result.
type AlertsFeed struct {
	// Cursor is the opaque watermark to pass as since on the next poll.
	Cursor   string
	Channels []AlertsFeedChannel
	Messages []AlertsFeedMessage
}

// AlertsFeedChannel is one channel the feed names.
type AlertsFeedChannel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AlertsFeedMessage is one alert message. Fingerprint is the optional stable
// dedup key; Title, Body and URL are untrusted text.
type AlertsFeedMessage struct {
	ID          string `json:"id"`
	ChannelID   string `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Timestamp   string `json:"timestamp"`
	Fingerprint string `json:"fingerprint"`
	Severity    string `json:"severity"`
	State       string `json:"state"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	URL         string `json:"url"`
}

// alertsFeedWire is the JSON document both transports return.
type alertsFeedWire struct {
	Schema   string              `json:"schema"`
	Cursor   string              `json:"cursor"`
	Channels []AlertsFeedChannel `json:"channels"`
	Messages []AlertsFeedMessage `json:"messages"`
}

// PollAlertsFeed polls one [supervisor.alerts.sources.<name>] feed from since
// (empty on the first poll) over its configured transport, for sources that
// need no OIDC token provider. A source with an [..oidc] table needs an
// AlertsFeedClient, which reuses one token provider across polls; it is
// refused here. See AlertsFeedClient.Poll for the transport semantics.
func PollAlertsFeed(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error) {
	if src.OIDC != nil {
		return AlertsFeed{}, errors.New("alerts feed: an OIDC source needs an AlertsFeedClient")
	}
	return (&AlertsFeedClient{}).Poll(ctx, "", src, since)
}

// AlertsFeedClient polls alert feeds and owns the per-source OIDC token
// providers, so tokens and the on-disk cache are reused across polls. The
// zero value is usable for non-OIDC sources. It is safe for concurrent use.
type AlertsFeedClient struct {
	// Home is the home directory whose config.SupervisorOIDCTokensPath holds
	// the OIDC token cache; empty keeps tokens in memory only.
	Home string
	// NewProvider builds the token provider of an OIDC source; nil uses
	// oidcclient.NewProvider. It is the injection point for tests.
	NewProvider func(oidcclient.Config, oidcclient.Options) (oidcclient.TokenProvider, error)

	mu        sync.Mutex
	providers map[string]cachedProvider
}

// cachedProvider remembers the config a provider was built from so a changed
// source configuration gets a fresh provider.
type cachedProvider struct {
	cfg      oidcclient.Config
	provider oidcclient.TokenProvider
}

// Poll polls the source called name from since over its configured transport.
// The "http" transport sends a Bearer token: from an OIDC token provider when
// src.OIDC is set (a single forced refresh and retry on HTTP 401), otherwise
// from the CredentialFile (symlink-following, re-read and fail-closed on every
// poll) or the CredentialEnv variable read at poll time (no retry). A token is
// never logged, persisted or included in a returned error. The "command"
// transport runs Command argv directly, without a shell, with
// LOTAN_ALERTS_SINCE set. Any other transport is an error.
func (c *AlertsFeedClient) Poll(ctx context.Context, name string, src config.AlertSource, since string) (AlertsFeed, error) {
	switch src.Transport {
	case "http":
		return c.pollHTTPFeed(ctx, name, src, since)
	case "command":
		return pollCommandFeed(ctx, src, since)
	default:
		return AlertsFeed{}, fmt.Errorf("alerts feed: transport %q is not an HTTP or command feed", src.Transport)
	}
}

// oidcProvider returns the cached token provider of source name, building it
// on first use or when its configuration changed.
func (c *AlertsFeedClient) oidcProvider(name string, o *config.AlertSourceOIDC) (oidcclient.TokenProvider, error) {
	cfg := oidcclient.Config{
		SourceName:       name,
		Issuer:           o.Issuer,
		TokenURL:         o.TokenURL,
		ClientIDEnv:      o.ClientIDEnv,
		ClientIDFile:     o.ClientIDFile,
		ClientSecretEnv:  o.ClientSecretEnv,
		ClientSecretFile: o.ClientSecretFile,
		TokenAuthMethod:  o.TokenAuthMethod,
		Scopes:           slices.Clone(o.Scopes),
		Audience:         o.Audience,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cp, ok := c.providers[name]; ok && reflect.DeepEqual(cp.cfg, cfg) {
		return cp.provider, nil
	}
	var opts oidcclient.Options
	if c.Home != "" {
		opts.CachePath = config.SupervisorOIDCTokensPath(c.Home)
	}
	build := c.NewProvider
	if build == nil {
		build = func(cfg oidcclient.Config, opts oidcclient.Options) (oidcclient.TokenProvider, error) {
			return oidcclient.NewProvider(cfg, opts)
		}
	}
	p, err := build(cfg, opts)
	if err != nil {
		return nil, fmt.Errorf("alerts feed: source %q: %w", name, err)
	}
	if c.providers == nil {
		c.providers = map[string]cachedProvider{}
	}
	c.providers[name] = cachedProvider{cfg: cfg, provider: p}
	return p, nil
}

func (c *AlertsFeedClient) pollHTTPFeed(ctx context.Context, name string, src config.AlertSource, since string) (AlertsFeed, error) {
	u, err := url.Parse(src.Endpoint)
	if err != nil {
		return AlertsFeed{}, errors.New("alerts feed: endpoint is not a valid URL")
	}
	q := u.Query()
	q.Set("since", since)
	q.Set("limit", strconv.Itoa(alertsFeedLimit))
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(ctx, alertsFeedTimeout)
	defer cancel()

	var provider oidcclient.TokenProvider
	var token string
	if src.OIDC != nil {
		if provider, err = c.oidcProvider(name, src.OIDC); err != nil {
			return AlertsFeed{}, err
		}
		if token, err = provider.Token(ctx); err != nil {
			return AlertsFeed{}, fmt.Errorf("alerts feed: source %q: obtaining token failed: %w", name, err)
		}
	} else if src.CredentialFile != "" {
		// Read on every poll so a rotated mount applies live; an unreadable,
		// empty or oversized file fails closed, never polling unauthenticated.
		if token, err = oidcclient.ReadSecretFile("credential_file", src.CredentialFile); err != nil {
			return AlertsFeed{}, fmt.Errorf("alerts feed: source %q: %w", name, err)
		}
	} else if src.CredentialEnv != "" {
		token = os.Getenv(src.CredentialEnv)
	}
	resp, err := getFeed(ctx, u.String(), token)
	if err != nil {
		return AlertsFeed{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized && provider != nil {
		// The token was rejected: drain the response, mint a fresh one and
		// retry exactly once.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, alertsFeedBodyCap))
		_ = resp.Body.Close()
		fresh, err := provider.ForceRefresh(ctx, token)
		if err != nil {
			return AlertsFeed{}, fmt.Errorf("alerts feed: source %q: HTTP 401 and token refresh failed: %w", name, err)
		}
		if resp, err = getFeed(ctx, u.String(), fresh); err != nil {
			return AlertsFeed{}, err
		}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		if name != "" {
			return AlertsFeed{}, fmt.Errorf("alerts feed: source %q: HTTP %d", name, resp.StatusCode)
		}
		return AlertsFeed{}, fmt.Errorf("alerts feed: HTTP %d", resp.StatusCode)
	}
	body, err := readCapped(resp.Body)
	if err != nil {
		return AlertsFeed{}, err
	}
	return decodeAlertsFeed(body)
}

// getFeed issues one feed GET, with a Bearer header when token is non-empty.
func getFeed(ctx context.Context, rawURL, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errors.New("alerts feed: building request failed")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := netutil.NewHTTPClient(alertsFeedTimeout, true).Do(req)
	if err != nil {
		return nil, pollFailure(err)
	}
	return resp, nil
}

func pollCommandFeed(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error) {
	if len(src.Command) == 0 {
		return AlertsFeed{}, errors.New("alerts feed: command transport has no command")
	}
	ctx, cancel := context.WithTimeout(ctx, alertsFeedTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, src.Command[0], src.Command[1:]...)
	cmd.Env = append(os.Environ(), "LOTAN_ALERTS_SINCE="+since)
	// Bound how long Wait blocks on pipes held open by grandchildren.
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return AlertsFeed{}, errors.New("alerts feed: command stdout unavailable")
	}
	if err := cmd.Start(); err != nil {
		return AlertsFeed{}, errors.New("alerts feed: command failed to start")
	}
	body, readErr := readCapped(stdout)
	if readErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return AlertsFeed{}, readErr
	}
	if waitErr != nil {
		return AlertsFeed{}, errors.New("alerts feed: command exited with an error")
	}
	return decodeAlertsFeed(body)
}

// readCapped reads at most the body cap and fails, rather than truncating,
// when the source holds more.
func readCapped(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, alertsFeedBodyCap+1))
	if err != nil {
		return nil, errors.New("alerts feed: reading response failed")
	}
	if len(body) > alertsFeedBodyCap {
		return nil, fmt.Errorf("alerts feed: response exceeds %d bytes", alertsFeedBodyCap)
	}
	return body, nil
}

// decodeAlertsFeed parses one feed document and refuses any other schema.
func decodeAlertsFeed(body []byte) (AlertsFeed, error) {
	var wire alertsFeedWire
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&wire); err != nil {
		return AlertsFeed{}, errors.New("alerts feed: response is not valid feed JSON")
	}
	if wire.Schema != AlertsFeedSchema {
		return AlertsFeed{}, fmt.Errorf("alerts feed: schema %q, want %q", wire.Schema, AlertsFeedSchema)
	}
	return AlertsFeed{Cursor: wire.Cursor, Channels: wire.Channels, Messages: wire.Messages}, nil
}

// pollFailure reports a transport error without the URL, which carries the
// endpoint and the cursor, and never a header value.
func pollFailure(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("alerts feed: request failed: %w", ue.Err)
	}
	return fmt.Errorf("alerts feed: request failed: %w", err)
}
