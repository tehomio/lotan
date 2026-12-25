// Package hubvault is lotan-server's pure-Go HashiCorp Vault client. It keeps
// the server's own Vault token alive (lookup-self / renew-self) and brokers a
// short-lived, non-renewable, policy-scoped token per dispatched lease
// (MintLeaseToken), revoking it by accessor when the lease ends
// (RevokeAccessor, RevokeLease, SweepOrphanedAccessors).
//
// It talks to Vault's HTTP API directly over internal/netutil, so no vault
// binary is needed, the environment's proxy and private CAs apply, redirects
// are never followed (a token never reaches a redirect target) and TLS
// verification is never disabled. A minted raw token is returned once to the
// caller for delivery to the worker; this package never logs or persists it,
// and no error it returns carries token bytes or Vault response bodies. Only
// the accessor is stored (hubstore hub_vault_leases).
//
// The server's own token comes from Config.AuthMethod: "token" (default) uses
// a static token or token file; "kubernetes" and "approle" log in with the
// projected ServiceAccount JWT or the AppRole role_id/secret_id, re-read from
// their files on every login, and keep the resulting token only in memory,
// logging in again before it expires and once, transparently, when Vault
// refuses it (auth.go). JWTs, secret IDs and tokens are never logged,
// persisted or echoed in errors.
package hubvault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/netutil"
)

const (
	// DefaultTimeout bounds one Vault HTTP request.
	DefaultTimeout = 15 * time.Second
	// DefaultLeaseTokenTTL is the lifetime of a minted lease token when the
	// broker names none.
	DefaultLeaseTokenTTL = time.Hour
	maxTokenFileBytes    = 4 << 10
	maxBodyBytes         = 64 << 10
)

// ErrReauth means the server's own Vault token is missing, forbidden or not
// renewable (AuthMethodToken), or that login failed MaxReauthFailures times
// in a row (kubernetes, approle): only an operator can fix it.
var ErrReauth = errors.New("hubvault: vault token needs re-authentication")

// Config configures a Client.
type Config struct {
	// Address is the Vault base URL. It must be https, or http to a loopback
	// host, without user info. Required.
	Address string
	// AuthMethod is AuthMethodToken (the default when empty),
	// AuthMethodKubernetes or AuthMethodAppRole.
	AuthMethod string
	// Token is the server's Vault token (AuthMethodToken only). TokenFile,
	// when set, takes precedence and is re-read on every call so a rotated
	// token is picked up.
	Token     string
	TokenFile string
	// K8sMount is the kubernetes auth mount (default DefaultK8sMount),
	// K8sRole the login role (required for AuthMethodKubernetes) and
	// K8sJWTFile the projected ServiceAccount token (default
	// DefaultK8sJWTFile).
	K8sMount   string
	K8sRole    string
	K8sJWTFile string
	// AppRoleMount is the approle auth mount (default DefaultAppRoleMount);
	// RoleIDFile and SecretIDFile are required for AuthMethodAppRole.
	AppRoleMount string
	RoleIDFile   string
	SecretIDFile string
	// MaxReauthFailures is how many consecutive login failures turn into
	// ErrReauth (1..20; zero means DefaultMaxReauthFailures).
	MaxReauthFailures int
	// Namespace is sent as X-Vault-Namespace when set.
	Namespace string
	// CACert and CAPath add private authorities (a PEM file, a PEM directory).
	CACert string
	CAPath string
	// Timeout bounds each request; zero means DefaultTimeout.
	Timeout time.Duration
	// HTTP overrides the netutil client (tests only); it then owns CA, proxy
	// and redirect policy.
	HTTP *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Logger receives login diagnostics (never credentials); nil means
	// slog.Default().
	Logger *slog.Logger
}

// Client is a Vault token-API client. Its methods are safe for concurrent use.
type Client struct {
	base      string
	namespace string
	token     string
	tokenFile string
	client    *http.Client
	timeout   time.Duration // bounds one detached login RPC
	now       func() time.Time
	log       *slog.Logger
	auth      authSettings
	st        authState
}

// New validates cfg and returns a Client. It does no network I/O.
func New(cfg Config) (*Client, error) {
	addr := strings.TrimSpace(cfg.Address)
	if addr == "" {
		return nil, errors.New("hubvault: vault address is not set")
	}
	if !config.IsSafeEndpointURL(addr) {
		return nil, errors.New("hubvault: vault address must be https, or http to a loopback host, without user info")
	}
	auth, err := resolveAuth(cfg)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	client := cfg.HTTP
	if client == nil {
		var extra []string
		if cfg.CACert != "" {
			extra = append(extra, cfg.CACert)
		}
		if cfg.CAPath != "" {
			files, err := netutil.CAPathFiles(cfg.CAPath)
			if err != nil {
				return nil, fmt.Errorf("hubvault: vault CA path: %w", err)
			}
			extra = append(extra, files...)
		}
		if _, err := netutil.RootCAs(extra...); err != nil {
			return nil, fmt.Errorf("hubvault: vault CA: %w", err)
		}
		client = netutil.NewHTTPClient(timeout, true, extra...)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Client{
		base: strings.TrimRight(addr, "/"), namespace: strings.TrimSpace(cfg.Namespace),
		token: strings.TrimSpace(cfg.Token), tokenFile: cfg.TokenFile, client: client, timeout: timeout, now: now,
		log: defaultLogger(cfg.Logger), auth: auth,
	}, nil
}

// Address is the Vault base URL workers should use.
func (c *Client) Address() string { return c.base }

// Namespace is the Vault namespace, or "".
func (c *Client) Namespace() string { return c.namespace }

// Renew looks the server's own token up and, when Vault reports it
// renewable, renews it. For AuthMethodToken it returns ErrReauth when the
// token is missing, forbidden or not renewable. For the login methods a
// forbidden, non-renewable or max-TTL token is replaced by logging in again,
// and ErrReauth comes only once login has failed MaxReauthFailures times in a
// row. Any other failure is a transient error.
func (c *Client) Renew(ctx context.Context) error {
	status, body, token, err := c.doWithServerToken(ctx, http.MethodGet, "/v1/auth/token/lookup-self", nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
	case http.StatusForbidden:
		return c.forbidden("lookup-self")
	default:
		return statusError("lookup-self", status)
	}
	var lookup struct {
		Data *struct {
			Renewable bool `json:"renewable"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &lookup) != nil || lookup.Data == nil {
		return errors.New("hubvault: vault lookup-self: malformed response")
	}
	if !lookup.Data.Renewable {
		return c.reauth(ctx, token)
	}
	status, body, err = c.do(ctx, http.MethodPost, "/v1/auth/token/renew-self", []byte("{}"), token)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		var renewed struct {
			Auth *struct {
				LeaseDuration int64 `json:"lease_duration"`
			} `json:"auth"`
		}
		if json.Unmarshal(body, &renewed) == nil && renewed.Auth != nil {
			c.extend(token, time.Duration(renewed.Auth.LeaseDuration)*time.Second)
		}
		return nil
	case http.StatusForbidden:
		return c.reauth(ctx, token)
	case http.StatusBadRequest:
		if errorsMention(body, "not renewable", "max ttl") {
			return c.reauth(ctx, token)
		}
	}
	return statusError("renew-self", status)
}

// reauth handles a server token that can no longer be renewed: ErrReauth for
// a static token, one re-login for a login method.
func (c *Client) reauth(ctx context.Context, token string) error {
	if !c.loginAuth() {
		return ErrReauth
	}
	_, err := c.relogin(ctx, token)
	return err
}

// LeaseToken is a minted per-lease Vault token. Token is the raw secret: hand
// it to the worker and drop it; persist only Accessor.
type LeaseToken struct {
	Token     string
	Accessor  string
	Policy    string
	Address   string
	Namespace string
	MintedAt  time.Time
	ExpiresAt time.Time
}

// MintRequest asks for one lease token.
type MintRequest struct {
	// Policy is the single policy the token carries. Required.
	Policy string
	// TTL is the token lifetime; zero means DefaultLeaseTokenTTL. The token
	// is never renewable.
	TTL time.Duration
	// DisplayName labels the token in Vault's audit log (e.g. the lease id).
	DisplayName string
}

// MintLeaseToken creates a non-renewable child token of the server's token
// carrying only req.Policy and returns it with its accessor.
func (c *Client) MintLeaseToken(ctx context.Context, req MintRequest) (LeaseToken, error) {
	policy := strings.TrimSpace(req.Policy)
	if policy == "" {
		return LeaseToken{}, errors.New("hubvault: a lease token needs a policy")
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = DefaultLeaseTokenTTL
	}
	ttl = max(ttl, time.Second)
	payload, _ := json.Marshal(map[string]any{
		"policies":     []string{policy},
		"ttl":          fmt.Sprintf("%ds", int64(ttl/time.Second)),
		"renewable":    false,
		"display_name": req.DisplayName,
		"meta":         map[string]string{"source": "lotan-server"},
	})
	status, body, _, err := c.doWithServerToken(ctx, http.MethodPost, "/v1/auth/token/create", payload)
	if err != nil {
		return LeaseToken{}, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusForbidden:
		return LeaseToken{}, c.forbidden("create")
	default:
		return LeaseToken{}, statusError("create", status)
	}
	var resp struct {
		Auth *struct {
			ClientToken   string `json:"client_token"`
			Accessor      string `json:"accessor"`
			LeaseDuration int64  `json:"lease_duration"`
		} `json:"auth"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Auth == nil || resp.Auth.ClientToken == "" || resp.Auth.Accessor == "" {
		return LeaseToken{}, errors.New("hubvault: vault create: malformed response")
	}
	now := c.now()
	life := time.Duration(resp.Auth.LeaseDuration) * time.Second
	if life <= 0 {
		life = ttl
	}
	return LeaseToken{
		Token: resp.Auth.ClientToken, Accessor: resp.Auth.Accessor, Policy: policy,
		Address: c.base, Namespace: c.namespace, MintedAt: now, ExpiresAt: now.Add(life),
	}, nil
}

// RevokeAccessor revokes the token (and its children) behind accessor. An
// accessor Vault no longer knows counts as revoked, so revocation is
// idempotent.
func (c *Client) RevokeAccessor(ctx context.Context, accessor string) error {
	if strings.TrimSpace(accessor) == "" {
		return errors.New("hubvault: revoke needs an accessor")
	}
	payload, _ := json.Marshal(map[string]string{"accessor": accessor})
	status, body, _, err := c.doWithServerToken(ctx, http.MethodPost, "/v1/auth/token/revoke-accessor", payload)
	if err != nil {
		return err
	}
	switch {
	case status == http.StatusOK || status == http.StatusNoContent || status == http.StatusNotFound:
		return nil
	case status == http.StatusBadRequest && errorsMention(body, "invalid accessor"):
		return nil
	case status == http.StatusForbidden:
		return c.forbidden("revoke-accessor")
	}
	return statusError("revoke-accessor", status)
}

// Revoker revokes a Vault token by accessor.
type Revoker interface {
	RevokeAccessor(ctx context.Context, accessor string) error
}

// LeaseStore is the slice of hubstore.Store the revocation helpers use.
type LeaseStore interface {
	GetVaultLease(ctx context.Context, leaseID string) (hubstore.VaultLease, error)
	MarkVaultLeaseRevoked(ctx context.Context, leaseID string, now time.Time) error
	ListUnrevokedTerminalVaultLeases(ctx context.Context) ([]hubstore.VaultLease, error)
}

// RevokeLease revokes the accessor recorded for leaseID and stamps revoked_at.
// A lease with no recorded vault token, or one already revoked, is a no-op.
// On a Vault failure revoked_at stays unset so SweepOrphanedAccessors retries.
func RevokeLease(ctx context.Context, store LeaseStore, r Revoker, leaseID string, now time.Time) error {
	v, err := store.GetVaultLease(ctx, leaseID)
	if errors.Is(err, hubstore.ErrVaultLeaseNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return revoke(ctx, store, r, v, now)
}

func revoke(ctx context.Context, store LeaseStore, r Revoker, v hubstore.VaultLease, now time.Time) error {
	if v.RevokedAt != nil {
		return nil
	}
	if err := r.RevokeAccessor(ctx, v.TokenAccessor); err != nil {
		return fmt.Errorf("lease %s: %w", v.LeaseID, err)
	}
	if err := store.MarkVaultLeaseRevoked(ctx, v.LeaseID, now); err != nil {
		return fmt.Errorf("lease %s: marking revoked: %w", v.LeaseID, err)
	}
	return nil
}

// SweepOrphanedAccessors revokes every accessor whose lease is terminal but
// was never revoked (a crash or a Vault outage between lease end and
// revocation). It returns how many it revoked and the joined failures; one
// failure does not stop the rest.
func SweepOrphanedAccessors(ctx context.Context, store LeaseStore, r Revoker, now time.Time) (int, error) {
	orphans, err := store.ListUnrevokedTerminalVaultLeases(ctx)
	if err != nil {
		return 0, err
	}
	var (
		n    int
		errs []error
	)
	for _, v := range orphans {
		if err := revoke(ctx, store, r, v, now); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// PolicyFunc names the worker Vault policy for a lease, or "" when the
// repository and workflow get no Vault token.
type PolicyFunc func(hubRepoID, workflow string) string

// Broker adapts a Client to the dispatcher's per-lease token hook: it mints a
// token only when Policy names a policy for the lease.
type Broker struct {
	*Client
	// Policy resolves the worker policy; nil means no lease gets a token.
	Policy PolicyFunc
	// TTL is the minted token lifetime; zero means DefaultLeaseTokenTTL.
	TTL time.Duration
}

// MintForLease mints the lease's token, or returns (nil, nil) when no policy
// is configured for it.
func (b *Broker) MintForLease(ctx context.Context, leaseID, hubRepoID, workflow string) (*LeaseToken, error) {
	if b.Policy == nil {
		return nil, nil
	}
	policy := strings.TrimSpace(b.Policy(hubRepoID, workflow))
	if policy == "" {
		return nil, nil
	}
	t, err := b.MintLeaseToken(ctx, MintRequest{Policy: policy, TTL: b.TTL, DisplayName: "lotan-lease-" + leaseID})
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// do sends one Vault request and returns the status and a capped body. A
// transport failure is reduced to its cause without the request URL.
func (c *Client) do(ctx context.Context, method, path string, body []byte, token string) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return 0, nil, errors.New("hubvault: vault: building request failed")
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if c.namespace != "" {
		req.Header.Set("X-Vault-Namespace", c.namespace)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	op := opName(path)
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, transportError(op, err, token)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return 0, nil, transportError(op, err, token)
	}
	return resp.StatusCode, b, nil
}

// transportError keeps only the cause of a transport failure (dropping
// *url.Error's URL), and drops even that if it somehow mentions the token.
func transportError(op string, err error, token string) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	msg := err.Error()
	if token != "" && strings.Contains(msg, token) {
		msg = "transport error"
	}
	return fmt.Errorf("hubvault: vault %s: %s", op, msg)
}

// opName shortens a Vault API path for errors and logs.
func opName(path string) string {
	if op, ok := strings.CutPrefix(path, "/v1/auth/token/"); ok {
		return op
	}
	return strings.TrimPrefix(path, "/v1/")
}

func statusError(op string, status int) error {
	return fmt.Errorf("hubvault: vault %s: HTTP %d", op, status)
}

// errorsMention reports whether a Vault {"errors":[...]} body contains any
// of the (lower-case) fragments.
func errorsMention(body []byte, fragments ...string) bool {
	var resp struct {
		Errors []string `json:"errors"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return false
	}
	for _, e := range resp.Errors {
		e = strings.ToLower(e)
		for _, f := range fragments {
			if strings.Contains(e, f) {
				return true
			}
		}
	}
	return false
}
