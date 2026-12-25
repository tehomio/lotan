package oidcrp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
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
	// ErrUnavailable means the provider could not be discovered (discovery
	// is retried once a few seconds have passed) or too many sign-ins are
	// being finished at once.
	ErrUnavailable = errors.New("oidc: provider unavailable")
	// ErrUnknownPublicURL means a callback is not on a configured public URL.
	ErrUnknownPublicURL = errors.New("oidc: callback is not on a configured public URL")
	// ErrReturnTooLong means a sign-in's return address is longer than
	// MaxReturnLen.
	ErrReturnTooLong = errors.New("oidc: return address too long")
	// ErrInvalidState means the callback's state is not this hub's, used,
	// expired or bound to another browser.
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

// MaxReturnLen is the longest return address, in bytes, a sign-in carries.
// A pending sign-in travels in a cookie (Start.Binding), and a browser drops
// a cookie larger than 4096 bytes.
const MaxReturnLen = 2048

// Bounds of a sign-in.
const (
	pendingTTL       = 10 * time.Minute
	discoveryTimeout = 10 * time.Second
	exchangeTimeout  = 15 * time.Second
	// maxExchanges bounds the code exchanges (and ID token checks) running
	// at once, so unauthenticated callbacks cannot load the provider
	// through the hub.
	maxExchanges = 8
	// discoveryRetryAfter is how long a failed discovery is remembered:
	// sign-ins in that time fail at once instead of each waiting on the
	// provider.
	discoveryRetryAfter = 5 * time.Second
	randomValueLength   = 32
	// maxBindingLen bounds a presented binding before it is decoded: no
	// browser returns a larger cookie.
	maxBindingLen = 4096
	// sealLabel separates the keys sign-ins are sealed under from any other
	// use of the process key.
	sealLabel = "lotan-oidc-signin-v1\x00"
)

// Client is an OIDC relying party: it starts sign-ins (authorization code
// flow with PKCE, single-use state and nonce bound to the browser) and
// finishes them by exchanging the code and verifying the ID token, at most
// maxExchanges at once. A pending
// sign-in is not held here: it travels sealed in Start.Binding, so starting
// sign-ins costs the Client no memory. Only the states of finished sign-ins
// are remembered, until they expire. It is safe for concurrent use.
type Client struct {
	cfg  *Config
	http *http.Client
	now  func() time.Time
	// epoch is when the Client started. Sign-in times are measured from it
	// on the monotonic clock, so a wall-clock step neither expires a pending
	// sign-in nor revives a finished one.
	epoch time.Time
	// sealKey is the per-process key pending sign-ins are sealed under. It
	// exists only in memory: a restart fails the sign-ins in flight.
	sealKey *[32]byte

	discoverMu sync.Mutex
	provider   *oidc.Provider
	verifier   *oidc.IDTokenVerifier
	// discoverErr is the last failed discovery, at discoverFailed; it is
	// answered without asking the provider for discoveryRetryAfter.
	discoverErr    error
	discoverFailed time.Time

	// exchanges holds a slot for each code exchange in flight.
	exchanges chan struct{}

	usedMu sync.Mutex
	// used holds the state of every finished sign-in, with the time it
	// started, until it expires. Only a sign-in the provider verified is
	// added, so unauthenticated requests cannot grow it.
	used map[string]time.Duration
}

// pendingSignIn is what a sign-in needs at its callback. It travels sealed
// in Start.Binding.
type pendingSignIn struct {
	// created is when the sign-in started, since Client.epoch.
	created     time.Duration
	nonce       string
	verifier    string
	redirectURL string
	returnTo    string
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient makes the Client reach the provider through hc.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.http = hc }
}

// New returns a Client for cfg. It does not contact the provider: discovery
// happens on first use and is retried until it succeeds, so the hub starts
// while the provider is unreachable. A failed discovery is retried no sooner
// than discoveryRetryAfter later; calls in between fail at once.
func New(cfg *Config, opts ...Option) *Client {
	c := &Client{
		cfg: cfg, http: http.DefaultClient, now: time.Now, sealKey: new([32]byte), used: map[string]time.Duration{},
		exchanges: make(chan struct{}, maxExchanges),
	}
	_, _ = rand.Read(c.sealKey[:])
	for _, o := range opts {
		o(c)
	}
	c.epoch = c.now()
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
	if c.discoverErr != nil {
		if since := c.now().Sub(c.discoverFailed); since >= 0 && since < discoveryRetryAfter {
			return nil, nil, c.discoverErr
		}
	}
	// Discovery is shared by every sign-in and a failure is remembered, so it
	// does not run on the caller's cancellation: a closed tab must neither
	// fail it nor leave "context canceled" cached for everyone.
	dctx, cancel := context.WithTimeout(oidc.ClientContext(context.WithoutCancel(ctx), c.http), discoveryTimeout)
	defer cancel()
	p, err := oidc.NewProvider(dctx, c.cfg.Issuer)
	if err != nil {
		c.discoverErr, c.discoverFailed = fmt.Errorf("%w: %v", ErrUnavailable, err), c.now()
		return nil, nil, c.discoverErr
	}
	c.discoverErr = nil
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
	// (prompt=login and max_age=0, which also obliges the provider to
	// send auth_time), for re-authentication.
	ForceLogin bool
}

// Start is a begun sign-in. The browser is sent to AuthURL; Binding, the
// sealed pending sign-in, is kept in the browser (a cookie) and presented
// again at the callback. It is opaque and cookie-safe.
type Start struct {
	AuthURL string
	State   string
	Binding string
}

// Begin starts a sign-in and returns the provider authorization URL. State,
// nonce and PKCE verifier are fresh random values. Nothing is kept for the
// sign-in: what its callback needs is sealed into Start.Binding, which only
// this Client can open, only together with the sign-in's state, and only for
// ten minutes. A return address longer than MaxReturnLen is refused
// (ErrReturnTooLong); the caller validates the address's content.
func (c *Client) Begin(ctx context.Context, req BeginRequest) (Start, error) {
	if len(req.ReturnTo) > MaxReturnLen {
		return Start{}, ErrReturnTooLong
	}
	if _, ok := c.publicURLOf(req.RedirectURL); !ok {
		return Start{}, ErrUnknownPublicURL
	}
	p, _, err := c.discover(ctx)
	if err != nil {
		return Start{}, err
	}
	state, nonce := randomValue(), randomValue()
	verifier := oauth2.GenerateVerifier()
	binding, err := c.seal(state, pendingSignIn{
		created: c.elapsed(), nonce: nonce, verifier: verifier, redirectURL: req.RedirectURL, returnTo: req.ReturnTo,
	})
	if err != nil {
		return Start{}, err
	}
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)}
	if req.ForceLogin {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	}
	authURL := c.oauth2Config(p, req.RedirectURL, "").AuthCodeURL(state, opts...)
	return Start{AuthURL: authURL, State: state, Binding: binding}, nil
}

// publicURLOf returns the configured public URL a callback URL is on.
func (c *Client) publicURLOf(redirectURL string) (*url.URL, bool) {
	ru, err := url.Parse(redirectURL)
	if err != nil || ru.Scheme == "" || ru.Host == "" {
		return nil, false
	}
	pub, ok := c.cfg.PublicURLForHost(ru.Host)
	if !ok || pub.Scheme != ru.Scheme {
		return nil, false
	}
	return pub, true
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
	// AuthTime is when the user authenticated at the provider (the
	// "auth_time" claim); zero when the token does not carry one. The
	// token's issue time is no substitute: a silent single sign-on issues a
	// fresh token without authenticating anyone.
	AuthTime time.Time
	// PublicURL is the configured public URL the sign-in began on; the
	// session belongs to that host.
	PublicURL string
	// ReturnTo is BeginRequest.ReturnTo, unvalidated.
	ReturnTo string
}

// Finish completes a sign-in: it opens the binding with the callback's state
// (which fails for another browser's, another hub process's, an altered or
// an expired one), refuses a state that already signed someone in, exchanges
// the code with the PKCE verifier, verifies the ID token (signature, issuer,
// audience, authorized party, expiry, nonce), spends the state (single use)
// and maps the identity to a role. On ErrNoAccess and
// ErrSecondFactorRequired the verified identity is returned too, so the
// refusal can be audited.
func (c *Client) Finish(ctx context.Context, req FinishRequest) (*Identity, error) {
	ps, err := c.open(req.State, req.Binding)
	if err != nil {
		return nil, err
	}
	pub, ok := c.publicURLOf(ps.redirectURL)
	if !ok {
		return nil, ErrInvalidState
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
	// Only the exchange is bounded, not started sign-ins: a sign-in that
	// never comes back holds no slot. A callback over the bound fails at
	// once without spending its state, so the browser can retry it.
	select {
	case c.exchanges <- struct{}{}:
		defer func() { <-c.exchanges }()
	default:
		return nil, fmt.Errorf("%w: too many sign-ins are being finished; try again", ErrUnavailable)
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
	// The provider vouched for this sign-in, so its state is spent whatever
	// role the identity maps to. Of several callbacks racing for one state
	// only the first gets past here.
	if !c.spend(req.State, ps.created) {
		return nil, ErrInvalidState
	}
	id.PublicURL, id.ReturnTo = pub.String(), ps.returnTo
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
	id := &Identity{Subject: idt.Subject}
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

// elapsed is the time since the Client started.
func (c *Client) elapsed() time.Duration { return c.now().Sub(c.epoch) }

// sealer returns the cipher of the sign-in with this state: AES-256-GCM
// under a key derived from the process key and the state. Every sign-in has
// its own key, so no key seals more than one message however many sign-ins
// are started, and a binding opens only together with its own state.
func (c *Client) sealer(state string) (cipher.AEAD, error) {
	key, err := hkdf.Expand(sha256.New, c.sealKey[:], sealLabel+state, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// seal returns the binding of a pending sign-in: ps, encrypted and
// authenticated for state.
func (c *Client) seal(state string, ps pendingSignIn) (string, error) {
	aead, err := c.sealer(state)
	if err != nil {
		return "", fmt.Errorf("oidc: sealing the sign-in: %w", err)
	}
	b := binary.BigEndian.AppendUint64(nil, uint64(ps.created)) //nolint:gosec // time since the epoch, never negative
	for _, f := range []string{ps.nonce, ps.verifier, ps.redirectURL} {
		b = binary.AppendUvarint(b, uint64(len(f)))
		b = append(b, f...)
	}
	b = append(b, ps.returnTo...)
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, b, nil)), nil
}

// open returns the pending sign-in sealed in binding when binding is this
// Client's, was sealed for state, has not expired and state has not signed
// anyone in. Every failure is ErrInvalidState.
func (c *Client) open(state, binding string) (pendingSignIn, error) {
	if len(state) != base64.RawURLEncoding.EncodedLen(randomValueLength) || binding == "" || len(binding) > maxBindingLen {
		return pendingSignIn{}, ErrInvalidState
	}
	sealed, err := base64.RawURLEncoding.DecodeString(binding)
	if err != nil {
		return pendingSignIn{}, ErrInvalidState
	}
	aead, err := c.sealer(state)
	if err != nil {
		return pendingSignIn{}, ErrInvalidState
	}
	b, err := aead.Open(nil, nil, sealed, nil)
	if err != nil || len(b) < 8 {
		return pendingSignIn{}, ErrInvalidState
	}
	ps := pendingSignIn{created: time.Duration(binary.BigEndian.Uint64(b))} //nolint:gosec // range-checked below
	b = b[8:]
	for _, f := range []*string{&ps.nonce, &ps.verifier, &ps.redirectURL} {
		n, w := binary.Uvarint(b)
		if w <= 0 || n > uint64(len(b)-w) {
			return pendingSignIn{}, ErrInvalidState
		}
		*f, b = string(b[w:w+int(n)]), b[w+int(n):] //nolint:gosec // n is at most len(b)
	}
	ps.returnTo = string(b)
	now := c.elapsed()
	if ps.created < 0 || ps.created > now || now-ps.created > pendingTTL {
		return pendingSignIn{}, ErrInvalidState
	}
	c.usedMu.Lock()
	_, used := c.used[state]
	c.usedMu.Unlock()
	if used {
		return pendingSignIn{}, ErrInvalidState
	}
	return ps, nil
}

// spend records that the sign-in with state, started at created, signed
// someone in. It returns false when the state was spent before, or when the
// sign-in has expired since open checked it: a callback slow at the provider
// must not spend a state whose used entry was already swept. Expired states
// are dropped: their bindings no longer open. The clock is read under the
// lock, so the expiry check and the sweep are ordered by lock acquisition: a
// state is never accepted once its used entry could have been swept.
func (c *Client) spend(state string, created time.Duration) bool {
	c.usedMu.Lock()
	defer c.usedMu.Unlock()
	now := c.elapsed()
	if now-created > pendingTTL {
		return false
	}
	if _, used := c.used[state]; used {
		return false
	}
	for k, started := range c.used {
		if now-started > pendingTTL {
			delete(c.used, k)
		}
	}
	c.used[state] = created
	return true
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
