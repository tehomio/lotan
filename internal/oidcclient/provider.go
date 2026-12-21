// Package oidcclient is a stdlib-only OAuth2 client-credentials (RFC 6749
// §4.4) token provider with OIDC/RFC 8414 discovery and a private 0600 atomic
// on-disk token cache. Secrets and tokens never appear in returned errors.
package oidcclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/netutil"
)

const (
	responseCap        = 64 << 10
	maxAccessToken     = 16 << 10
	maxSecretFileBytes = 4 << 10
	maxTTLSeconds      = 1 << 31
	defaultHTTPTimeout = 15 * time.Second
	authBasic          = config.OIDCAuthClientSecretBasic
	authPost           = config.OIDCAuthClientSecretPost
)

// TokenProvider supplies Bearer access tokens for one HTTP alert source.
type TokenProvider interface {
	// Token returns a valid access token, using the cache when fresh or minting
	// a new one under a single-flight mutex when absent or within refresh skew.
	Token(ctx context.Context) (string, error)
	// ForceRefresh mints a fresh token after an upstream HTTP 401. If
	// rejectedToken is non-empty and another goroutine already refreshed past
	// it, the newer token is returned without a redundant mint.
	ForceRefresh(ctx context.Context, rejectedToken string) (string, error)
}

// Config is the non-secret OIDC settings for one alert source. Exactly one of
// Issuer and TokenURL is set. Each client credential is named by exactly one
// of an environment variable (ClientIDEnv, ClientSecretEnv) or a file
// (ClientIDFile, ClientSecretFile); a file is re-read, through symlinks, on
// every token request so a rotated mount applies without a restart.
type Config struct {
	SourceName       string
	Issuer           string
	TokenURL         string
	ClientIDEnv      string
	ClientIDFile     string
	ClientSecretEnv  string
	ClientSecretFile string
	TokenAuthMethod  string // "client_secret_basic" (default) | "client_secret_post"
	Scopes           []string
	Audience         string
}

// Options are the injectable collaborators of a Provider.
type Options struct {
	// CachePath is the token cache file (callers pass
	// config.SupervisorOIDCTokensPath(home)); empty disables the disk cache.
	CachePath string
	// HTTPClient defaults to netutil.NewHTTPClient(15s, true). It must not follow redirects.
	HTTPClient *http.Client
	// Clock defaults to time.Now.
	Clock func() time.Time
	// LookupEnv defaults to os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// ReadFile reads a *_file credential in full (the 4 KiB cap is enforced on
	// its result); it defaults to os.ReadFile-like reading through symlinks,
	// bounded to the cap. It is a test seam.
	ReadFile func(string) ([]byte, error)
}

// Provider is the TokenProvider that mints tokens from an OIDC token endpoint.
type Provider struct {
	cfg    Config
	client *http.Client
	now    func() time.Time
	env    func(string) (string, bool)
	read   func(string) ([]byte, error)
	cache  tokenCache

	mu            sync.Mutex // single-flight: serializes all token work
	tokenEndpoint string     // discovered or configured, guarded by mu
	memKey        string
	mem           cacheEntry
}

var _ TokenProvider = (*Provider)(nil)

// NewProvider validates cfg and returns a Provider. Errors name config keys,
// never values.
func NewProvider(cfg Config, opts Options) (*Provider, error) {
	if (cfg.TokenURL == "") == (cfg.Issuer == "") {
		return nil, errors.New("oidc: exactly one of issuer and token_url is required")
	}
	if cfg.TokenURL != "" && !config.IsSafeEndpointURL(cfg.TokenURL) {
		return nil, errors.New("oidc: token_url is not a safe endpoint URL")
	}
	if cfg.Issuer != "" && !config.IsSafeEndpointURL(cfg.Issuer) {
		return nil, errors.New("oidc: issuer is not a safe endpoint URL")
	}
	if (cfg.ClientIDEnv == "") == (cfg.ClientIDFile == "") {
		return nil, errors.New("oidc: exactly one of client_id_env and client_id_file is required")
	}
	if (cfg.ClientSecretEnv == "") == (cfg.ClientSecretFile == "") {
		return nil, errors.New("oidc: exactly one of client_secret_env and client_secret_file is required")
	}
	switch cfg.TokenAuthMethod {
	case "":
		cfg.TokenAuthMethod = authBasic
	case authBasic, authPost:
	default:
		return nil, errors.New("oidc: unsupported token_auth_method")
	}
	cfg.Scopes = append([]string(nil), cfg.Scopes...)
	p := &Provider{cfg: cfg, client: opts.HTTPClient, now: opts.Clock, env: opts.LookupEnv, read: opts.ReadFile, cache: tokenCache{path: opts.CachePath}}
	if p.client == nil {
		p.client = netutil.NewHTTPClient(defaultHTTPTimeout, true)
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.env == nil {
		p.env = lookupOSEnv
	}
	if p.read == nil {
		p.read = readCappedFile
	}
	p.tokenEndpoint = cfg.TokenURL
	return p, nil
}

// Token implements TokenProvider.
func (p *Provider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	clientID, err := p.clientID()
	if err != nil {
		return "", err
	}
	key := p.key(clientID)
	now := p.now()
	if p.memKey == key && p.mem.fresh(now) {
		return p.mem.AccessToken, nil
	}
	if e, ok := p.cache.load(key); ok && e.fresh(now) {
		p.memKey, p.mem = key, e
		return e.AccessToken, nil
	}
	return p.mint(ctx, key, clientID)
}

// ForceRefresh implements TokenProvider.
func (p *Provider) ForceRefresh(ctx context.Context, rejectedToken string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	clientID, err := p.clientID()
	if err != nil {
		return "", err
	}
	key := p.key(clientID)
	if rejectedToken != "" && p.memKey == key && p.mem.AccessToken != "" &&
		p.mem.AccessToken != rejectedToken && p.mem.fresh(p.now()) {
		return p.mem.AccessToken, nil
	}
	p.memKey, p.mem = "", cacheEntry{}
	return p.mint(ctx, key, clientID)
}

func (p *Provider) key(clientID string) string {
	endpoint := p.cfg.TokenURL
	if endpoint == "" {
		endpoint = p.cfg.Issuer
	}
	return cacheKey(p.cfg.SourceName, endpoint, clientID, p.cfg.Scopes, p.cfg.Audience)
}

// clientID resolves the client ID from its environment variable or, on every
// call, from its file.
func (p *Provider) clientID() (string, error) {
	if p.cfg.ClientIDFile != "" {
		return p.secretFile("client_id_file", p.cfg.ClientIDFile)
	}
	return p.requireEnv(p.cfg.ClientIDEnv)
}

// clientSecret resolves the client secret like clientID.
func (p *Provider) clientSecret() (string, error) {
	if p.cfg.ClientSecretFile != "" {
		return p.secretFile("client_secret_file", p.cfg.ClientSecretFile)
	}
	return p.requireEnv(p.cfg.ClientSecretEnv)
}

func (p *Provider) secretFile(key, path string) (string, error) {
	v, err := readSecret(key, path, p.read)
	if err != nil {
		return "", fmt.Errorf("oidc: %w", err)
	}
	return v, nil
}

// ReadSecretFile reads the secret at path, which key names in errors (a config
// key such as "credential_file"). "~/" is expanded and symlinks are followed,
// so a Kubernetes Secret volume swapped through its ..data link rotates live;
// the read is capped at 4 KiB and the value trimmed of surrounding whitespace.
// An unreadable, oversized, empty or whitespace/control-laden file is an error
// that names only key, never the path or the contents.
func ReadSecretFile(key, path string) (string, error) {
	return readSecret(key, path, readCappedFile)
}

func readSecret(key, path string, read func(string) ([]byte, error)) (string, error) {
	expanded, ok := fspath.ExpandUser(path)
	if !ok {
		return "", fmt.Errorf("%s must not use ~user or needs a home directory", key)
	}
	data, err := read(expanded)
	if err != nil {
		return "", fmt.Errorf("%s could not be read", key)
	}
	if len(data) > maxSecretFileBytes {
		return "", fmt.Errorf("%s is larger than %d bytes", key, maxSecretFileBytes)
	}
	v := strings.TrimSpace(string(data))
	if v == "" {
		return "", fmt.Errorf("%s is empty", key)
	}
	if strings.ContainsFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", fmt.Errorf("%s holds whitespace or control characters", key)
	}
	return v, nil
}

// readCappedFile opens path through any symlink and reads at most one byte
// past the secret cap, so an oversized file is detected without being loaded.
func readCappedFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxSecretFileBytes+1))
}

func (p *Provider) requireEnv(name string) (string, error) {
	v, ok := p.env(name)
	if !ok || v == "" {
		return "", fmt.Errorf("oidc: environment variable %s is not set", name)
	}
	return v, nil
}

// mint requests a fresh token and records it in memory and on disk. The
// caller holds p.mu.
func (p *Provider) mint(ctx context.Context, key, clientID string) (string, error) {
	secret, err := p.clientSecret()
	if err != nil {
		return "", err
	}
	endpoint, err := p.resolveTokenEndpoint(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	if len(p.cfg.Scopes) > 0 {
		form.Set("scope", strings.Join(p.cfg.Scopes, " "))
	}
	if p.cfg.Audience != "" {
		form.Set("audience", p.cfg.Audience)
	}
	if p.cfg.TokenAuthMethod == authPost {
		form.Set("client_id", clientID)
		form.Set("client_secret", secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("oidc: build token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if p.cfg.TokenAuthMethod == authBasic {
		// RFC 6749 §2.3.1: form-urlencode id and secret before Basic encoding.
		cred := url.QueryEscape(clientID) + ":" + url.QueryEscape(secret)
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cred)))
	}
	body, status, err := p.do(req)
	if err != nil {
		return "", fmt.Errorf("oidc: token request: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("oidc: token endpoint returned HTTP %d%s", status, oauthErrorSuffix(body))
	}
	var resp struct {
		AccessToken string      `json:"access_token"`
		TokenType   string      `json:"token_type"`
		ExpiresIn   json.Number `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", errors.New("oidc: token response is not valid JSON")
	}
	if err := validAccessToken(resp.AccessToken); err != nil {
		return "", err
	}
	if resp.TokenType != "" && !strings.EqualFold(resp.TokenType, "Bearer") {
		return "", errors.New("oidc: token_type is not Bearer")
	}
	ttl, err := parseExpiresIn(resp.ExpiresIn)
	if err != nil {
		return "", err
	}
	if ttl == 0 {
		return resp.AccessToken, nil // single use: never cached
	}
	e := cacheEntry{AccessToken: resp.AccessToken, ExpiresAt: p.now().Add(time.Duration(ttl) * time.Second), TTLSeconds: ttl}
	p.memKey, p.mem = key, e
	// A disk failure (untrusted directory, lock trouble) leaves the token in
	// memory only; it never fails the mint.
	_ = p.cache.store(key, e, p.now())
	return e.AccessToken, nil
}

func (p *Provider) resolveTokenEndpoint(ctx context.Context) (string, error) {
	if p.tokenEndpoint != "" {
		return p.tokenEndpoint, nil
	}
	issuer := strings.TrimRight(p.cfg.Issuer, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", errors.New("oidc: build discovery request")
	}
	req.Header.Set("Accept", "application/json")
	body, status, err := p.do(req)
	if err != nil {
		return "", fmt.Errorf("oidc: discovery request: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("oidc: discovery returned HTTP %d", status)
	}
	var doc struct {
		Issuer        string `json:"issuer"`
		TokenEndpoint string `json:"token_endpoint"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", errors.New("oidc: discovery document is not valid JSON")
	}
	if doc.Issuer == "" || strings.TrimRight(doc.Issuer, "/") != issuer {
		return "", errors.New("oidc: discovery issuer does not match configured issuer")
	}
	if !config.IsSafeEndpointURL(doc.TokenEndpoint) {
		return "", errors.New("oidc: discovered token_endpoint is not a safe endpoint URL")
	}
	p.tokenEndpoint = doc.TokenEndpoint
	return p.tokenEndpoint, nil
}

// do sends req and returns the body (capped at 64 KiB) and status. Transport
// errors are unwrapped from *url.Error so the URL is not echoed.
func (p *Provider) do(req *http.Request) ([]byte, int, error) {
	resp, err := p.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, responseCap+1))
	if err != nil {
		return nil, 0, errors.New("read response body")
	}
	if len(body) > responseCap {
		return nil, 0, errors.New("response exceeds 64 KiB")
	}
	return body, resp.StatusCode, nil
}

// oauthErrorSuffix returns ": <error>" for a short, token-charset OAuth2
// "error" code in body, and "" otherwise; error_description is never echoed.
func oauthErrorSuffix(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || e.Error == "" || len(e.Error) > 64 {
		return ""
	}
	for _, c := range []byte(e.Error) {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
		if !ok {
			return ""
		}
	}
	return ": " + e.Error
}

func validAccessToken(tok string) error {
	if tok == "" {
		return errors.New("oidc: token response has no access_token")
	}
	if len(tok) > maxAccessToken {
		return errors.New("oidc: access_token is too long")
	}
	for i := range len(tok) {
		if tok[i] < 0x21 || tok[i] > 0x7e {
			return errors.New("oidc: access_token contains unsafe characters")
		}
	}
	return nil
}

// parseExpiresIn returns the lifetime in whole seconds; omitted is 0.
func parseExpiresIn(n json.Number) (int64, error) {
	if n == "" {
		return 0, nil
	}
	secs, err := n.Int64()
	if err != nil {
		f, ferr := n.Float64()
		if ferr != nil {
			return 0, errors.New("oidc: expires_in is not a number")
		}
		if f > maxTTLSeconds {
			f = maxTTLSeconds
		}
		secs = int64(f)
		if f < 0 {
			secs = -1
		}
	}
	if secs < 0 {
		return 0, errors.New("oidc: expires_in is negative")
	}
	return min(secs, maxTTLSeconds), nil
}

func lookupOSEnv(name string) (string, bool) { return os.LookupEnv(name) }
