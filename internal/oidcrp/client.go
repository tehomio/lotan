package oidcrp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Errors returned by Client. Callers match them with errors.Is; none of
// their messages carries a secret, a code or a token.
var (
	// ErrUnavailable means the provider could not be discovered; discovery
	// is retried on the next call.
	ErrUnavailable = errors.New("oidc: provider unavailable")
	// ErrUnknownPublicURL means a callback is not on a configured public URL.
	ErrUnknownPublicURL = errors.New("oidc: callback is not on a configured public URL")
	// ErrTooManyPending means too many sign-ins are in flight.
	ErrTooManyPending = errors.New("oidc: too many pending sign-ins")
	// ErrReturnTooLong means a sign-in's return address is longer than
	// MaxReturnLen.
	ErrReturnTooLong = errors.New("oidc: return address too long")
	// ErrInvalidState means the callback's state is unknown, used, expired
	// or bound to another browser.
	ErrInvalidState = errors.New("oidc: invalid or expired sign-in state")
	// ErrProvider means the provider refused the sign-in or the code
	// exchange failed.
	ErrProvider = errors.New("oidc: provider refused the sign-in")
	// ErrInvalidToken means the ID token failed verification: issuer,
	// audience, authorized party, signature, nonce or expiry.
	ErrInvalidToken = errors.New("oidc: invalid ID token")
	// ErrNoAccess means the verified identity maps to no role.
	ErrNoAccess = errors.New("oidc: account has no access")
	// ErrSecondFactorRequired means the identity's role needs a second factor
	// the sign-in did not carry.
	ErrSecondFactorRequired = errors.New("oidc: second factor required")
)

// MaxReturnLen is the longest return address, in bytes, a pending sign-in
// holds; the pending sign-ins live in memory, so each is bounded.
const MaxReturnLen = 2048

// Bounds of the in-memory pending sign-ins.
const (
	pendingTTL        = 10 * time.Minute
	maxPending        = 4096
	discoveryTimeout  = 10 * time.Second
	exchangeTimeout   = 15 * time.Second
	randomValueLength = 32
)

// Client is an OIDC relying party: it starts sign-ins (authorization code
// flow with PKCE, single-use state and nonce bound to the browser) and
// finishes them by exchanging the code and verifying the ID token. Pending
// sign-ins are held in memory. It is safe for concurrent use.
type Client struct {
	cfg  *Config
	http *http.Client
	now  func() time.Time

	discoverMu sync.Mutex
	provider   *oidc.Provider
	verifier   *oidc.IDTokenVerifier

	pendingMu sync.Mutex
	pending   map[string]pendingSignIn
}

type pendingSignIn struct {
	bindingHash [sha256.Size]byte
	nonce       string
	verifier    string
	redirectURL string
	publicURL   string
	returnTo    string
	created     time.Time
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient makes the Client reach the provider through hc.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.http = hc }
}

// New returns a Client for cfg. It does not contact the provider: discovery
// happens on first use and is retried until it succeeds, so the hub starts
// while the provider is unreachable.
func New(cfg *Config, opts ...Option) *Client {
	c := &Client{cfg: cfg, http: http.DefaultClient, now: time.Now, pending: map[string]pendingSignIn{}}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Config returns the client's configuration.
func (c *Client) Config() *Config { return c.cfg }

// Available discovers the provider when it has not been discovered yet and
// returns an ErrUnavailable error when that fails.
func (c *Client) Available(ctx context.Context) error {
	_, _, err := c.discover(ctx)
	return err
}

func (c *Client) discover(ctx context.Context) (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	c.discoverMu.Lock()
	defer c.discoverMu.Unlock()
	if c.provider != nil {
		return c.provider, c.verifier, nil
	}
	dctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, c.http), discoveryTimeout)
	defer cancel()
	p, err := oidc.NewProvider(dctx, c.cfg.Issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	// The key set outlives this request; its context only carries the client.
	c.verifier = p.VerifierContext(oidc.ClientContext(context.WithoutCancel(ctx), c.http), &oidc.Config{ClientID: c.cfg.ClientID})
	c.provider = p
	return c.provider, c.verifier, nil
}

// BeginRequest starts a sign-in.
type BeginRequest struct {
	// RedirectURL is the hub's absolute callback URL; its origin must be one
	// of the configured public URLs.
	RedirectURL string
	// ReturnTo is handed back unchanged by Finish; the caller validates it.
	ReturnTo string
	// ForceLogin asks the provider to authenticate the user again
	// (prompt=login), for re-authentication.
	ForceLogin bool
}

// Start is a begun sign-in. The browser is sent to AuthURL; Binding is kept
// in the browser (a cookie) and presented again at the callback.
type Start struct {
	AuthURL string
	State   string
	Binding string
}

// Begin records a pending sign-in and returns the provider authorization
// URL. State, nonce, PKCE verifier and browser binding are fresh random
// values; the pending sign-in expires after ten minutes. A return address
// longer than MaxReturnLen is refused (ErrReturnTooLong) and nothing is
// retained for it; the caller validates the address's content.
func (c *Client) Begin(ctx context.Context, req BeginRequest) (Start, error) {
	if len(req.ReturnTo) > MaxReturnLen {
		return Start{}, ErrReturnTooLong
	}
	ru, err := url.Parse(req.RedirectURL)
	if err != nil || ru.Scheme == "" || ru.Host == "" {
		return Start{}, ErrUnknownPublicURL
	}
	pub, ok := c.cfg.PublicURLForHost(ru.Host)
	if !ok || pub.Scheme != ru.Scheme {
		return Start{}, ErrUnknownPublicURL
	}
	p, _, err := c.discover(ctx)
	if err != nil {
		return Start{}, err
	}
	state, nonce, binding := randomValue(), randomValue(), randomValue()
	verifier := oauth2.GenerateVerifier()
	now := c.now()
	c.pendingMu.Lock()
	c.sweepLocked(now)
	if len(c.pending) >= maxPending {
		c.pendingMu.Unlock()
		return Start{}, ErrTooManyPending
	}
	c.pending[state] = pendingSignIn{
		bindingHash: sha256.Sum256([]byte(binding)), nonce: nonce, verifier: verifier,
		redirectURL: req.RedirectURL, publicURL: pub.String(), returnTo: req.ReturnTo, created: now,
	}
	c.pendingMu.Unlock()
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)}
	if req.ForceLogin {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"))
	}
	authURL := c.oauth2Config(p, req.RedirectURL, "").AuthCodeURL(state, opts...)
	return Start{AuthURL: authURL, State: state, Binding: binding}, nil
}

// FinishRequest carries the callback's parameters.
type FinishRequest struct {
	// State and Code are the callback's query parameters.
	State string
	Code  string
	// Error is the callback's "error" parameter, set when the provider
	// refused the sign-in.
	Error string
	// Binding is the value Begin returned, read back from the browser.
	Binding string
}

// Identity is a verified sign-in.
type Identity struct {
	// Subject is the provider's stable subject identifier.
	Subject string
	// Username is the UsernameClaim value, or Subject when it is absent.
	Username string
	// Email is the "email" claim, when present.
	Email string
	// Groups are the GroupsClaim values.
	Groups []string
	// Role is the mapped role; empty when Finish returned ErrNoAccess or
	// ErrSecondFactorRequired.
	Role Role
	// SecondFactor reports whether the sign-in carried a configured second
	// factor.
	SecondFactor bool
	// AuthTime is when the user authenticated at the provider ("auth_time",
	// else the token's issue time).
	AuthTime time.Time
	// PublicURL is the configured public URL the sign-in began on; the
	// session belongs to that host.
	PublicURL string
	// ReturnTo is BeginRequest.ReturnTo, unvalidated.
	ReturnTo string
}

// Finish completes a sign-in: it consumes the pending state (single use),
// checks the browser binding, exchanges the code with the PKCE verifier,
// verifies the ID token (signature, issuer, audience, authorized party,
// expiry, nonce) and maps the identity to a role. On ErrNoAccess and
// ErrSecondFactorRequired the verified identity is returned too, so the
// refusal can be audited.
func (c *Client) Finish(ctx context.Context, req FinishRequest) (*Identity, error) {
	ps, err := c.takePending(req.State, req.Binding)
	if err != nil {
		return nil, err
	}
	if req.Error != "" {
		return nil, fmt.Errorf("%w: %s", ErrProvider, sanitizeCode(req.Error))
	}
	if req.Code == "" {
		return nil, fmt.Errorf("%w: no code", ErrProvider)
	}
	p, verifier, err := c.discover(ctx)
	if err != nil {
		return nil, err
	}
	secret := ""
	if c.cfg.ClientSecretFile != "" {
		if secret, err = readSecret(c.cfg.ClientSecretFile); err != nil {
			return nil, fmt.Errorf("%w: client secret: %v", ErrProvider, err)
		}
	}
	xctx, cancel := context.WithTimeout(context.WithValue(ctx, oauth2.HTTPClient, c.http), exchangeTimeout)
	defer cancel()
	tok, err := c.oauth2Config(p, ps.redirectURL, secret).Exchange(xctx, req.Code, oauth2.VerifierOption(ps.verifier))
	if err != nil {
		return nil, fmt.Errorf("%w: code exchange: %s", ErrProvider, describeExchangeError(err))
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return nil, fmt.Errorf("%w: no id_token in the token response", ErrInvalidToken)
	}
	idt, err := verifier.Verify(xctx, raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(ps.nonce)) != 1 {
		return nil, fmt.Errorf("%w: nonce mismatch", ErrInvalidToken)
	}
	id, err := c.identity(idt)
	if err != nil {
		return nil, err
	}
	id.PublicURL, id.ReturnTo = ps.publicURL, ps.returnTo
	role, ok := c.cfg.RoleFor(id.Subject, id.Groups)
	if !ok {
		return id, ErrNoAccess
	}
	if c.cfg.RequiresSecondFactor(role) && !id.SecondFactor {
		return id, ErrSecondFactorRequired
	}
	id.Role = role
	return id, nil
}

// identity reads the claims of a verified ID token.
func (c *Client) identity(idt *oidc.IDToken) (*Identity, error) {
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		return nil, fmt.Errorf("%w: claims: %v", ErrInvalidToken, err)
	}
	if idt.Subject == "" {
		return nil, fmt.Errorf("%w: no subject", ErrInvalidToken)
	}
	azp, _ := claims["azp"].(string)
	if (len(idt.Audience) > 1 || azp != "") && azp != c.cfg.ClientID {
		return nil, fmt.Errorf("%w: authorized party is not this client", ErrInvalidToken)
	}
	id := &Identity{Subject: idt.Subject, AuthTime: idt.IssuedAt}
	id.Username, _ = claims[c.cfg.UsernameClaim].(string)
	if id.Username == "" {
		id.Username = idt.Subject
	}
	id.Email, _ = claims["email"].(string)
	id.Groups = stringList(claims[c.cfg.GroupsClaim])
	if at, ok := claims["auth_time"].(float64); ok && at > 0 {
		id.AuthTime = time.Unix(int64(at), 0)
	}
	acr, _ := claims["acr"].(string)
	id.SecondFactor = (acr != "" && slices.Contains(c.cfg.SecondFactor.ACR, acr)) ||
		slices.ContainsFunc(stringList(claims["amr"]), func(m string) bool { return slices.Contains(c.cfg.SecondFactor.AMR, m) })
	return id, nil
}

func (c *Client) oauth2Config(p *oidc.Provider, redirectURL, secret string) *oauth2.Config {
	return &oauth2.Config{
		ClientID: c.cfg.ClientID, ClientSecret: secret, Endpoint: p.Endpoint(),
		RedirectURL: redirectURL, Scopes: c.cfg.Scopes,
	}
}

// takePending removes and returns the pending sign-in for state when it is
// live and bound to binding. A state is consumed even when the binding does
// not match, so it can never be tried twice.
func (c *Client) takePending(state, binding string) (pendingSignIn, error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	ps, ok := c.pending[state]
	if !ok || state == "" {
		return pendingSignIn{}, ErrInvalidState
	}
	delete(c.pending, state)
	h := sha256.Sum256([]byte(binding))
	if subtle.ConstantTimeCompare(h[:], ps.bindingHash[:]) != 1 || c.now().Sub(ps.created) > pendingTTL {
		return pendingSignIn{}, ErrInvalidState
	}
	return ps, nil
}

func (c *Client) sweepLocked(now time.Time) {
	for k, ps := range c.pending {
		if now.Sub(ps.created) > pendingTTL {
			delete(c.pending, k)
		}
	}
}

// describeExchangeError reduces a code-exchange failure to the provider's
// error code or HTTP status, dropping the response body.
func describeExchangeError(err error) string {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		if re.ErrorCode != "" {
			return sanitizeCode(re.ErrorCode)
		}
		if re.Response != nil {
			return re.Response.Status
		}
		return "token endpoint error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	return "token endpoint unreachable"
}

// sanitizeCode keeps an OAuth error code printable and short.
func sanitizeCode(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if len(out) == 64 {
			break
		}
		if r >= 0x20 && r < 0x7f {
			out = append(out, r)
		}
	}
	return fmt.Sprintf("%q", string(out))
}

func stringList(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func randomValue() string {
	b := make([]byte, randomValueLength)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
