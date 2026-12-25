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
	"os"
	"strings"
	"sync"
	"time"
)

// Vault authentication methods for the server's own token.
const (
	// AuthMethodToken uses Config.Token or Config.TokenFile as is (default).
	AuthMethodToken = "token"
	// AuthMethodKubernetes logs in at /v1/auth/<K8sMount>/login with the
	// projected ServiceAccount JWT, re-read on every login.
	AuthMethodKubernetes = "kubernetes"
	// AuthMethodAppRole logs in at /v1/auth/<AppRoleMount>/login with the
	// role_id and secret_id files, re-read on every login.
	AuthMethodAppRole = "approle"
)

// Defaults for the login auth methods.
const (
	DefaultK8sMount          = "kubernetes"
	DefaultK8sJWTFile        = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultAppRoleMount      = "approle"
	DefaultMaxReauthFailures = 3
	maxReauthFailuresLimit   = 20
	maxJWTBytes              = 64 << 10
	maxRenewMargin           = 5 * time.Minute
)

// authSettings is the validated authentication part of a Config.
type authSettings struct {
	method       string
	loginPath    string
	k8sRole      string
	jwtFile      string
	roleIDFile   string
	secretIDFile string
	maxFails     int
}

// authState is the in-memory login token cache. Nothing in it is ever
// persisted or logged.
type authState struct {
	mu        sync.Mutex
	token     string
	refreshAt time.Time // zero: the token has no known expiry
	fails     int       // consecutive login failures
	flight    *loginFlight
}

// loginFlight is one login RPC shared by every concurrent caller.
type loginFlight struct {
	done  chan struct{}
	token string
	err   error
}

type configField struct {
	key string
	set bool
}

// resolveAuth validates the authentication fields of cfg. Errors name the
// [vault] configuration key and never carry a credential.
func resolveAuth(cfg Config) (authSettings, error) {
	method := strings.TrimSpace(cfg.AuthMethod)
	if method == "" {
		method = AuthMethodToken
	}
	maxFails := cfg.MaxReauthFailures
	if maxFails == 0 {
		maxFails = DefaultMaxReauthFailures
	}
	if maxFails < 1 || maxFails > maxReauthFailuresLimit {
		return authSettings{}, fmt.Errorf("hubvault: vault.max_reauth_failures must be between 1 and %d", maxReauthFailuresLimit)
	}
	tokenFields := []configField{{"vault.token", strings.TrimSpace(cfg.Token) != ""}, {"vault.token_file", cfg.TokenFile != ""}}
	k8sFields := []configField{{"vault.k8s_mount", cfg.K8sMount != ""}, {"vault.k8s_role", cfg.K8sRole != ""}, {"vault.k8s_jwt_file", cfg.K8sJWTFile != ""}}
	approleFields := []configField{{"vault.approle_mount", cfg.AppRoleMount != ""}, {"vault.role_id_file", cfg.RoleIDFile != ""}, {"vault.secret_id_file", cfg.SecretIDFile != ""}}

	a := authSettings{method: method, maxFails: maxFails}
	var err error
	switch method {
	case AuthMethodToken:
		if err := refuseMixed(method, k8sFields, approleFields); err != nil {
			return authSettings{}, err
		}
		if !tokenFields[0].set && !tokenFields[1].set {
			return authSettings{}, errors.New("hubvault: a vault token or token file is required")
		}
	case AuthMethodKubernetes:
		if err := refuseMixed(method, tokenFields, approleFields); err != nil {
			return authSettings{}, err
		}
		if a.k8sRole = strings.TrimSpace(cfg.K8sRole); a.k8sRole == "" {
			return authSettings{}, requiredFor("vault.k8s_role", method)
		}
		a.jwtFile = orDefault(cfg.K8sJWTFile, DefaultK8sJWTFile)
		if a.loginPath, err = loginPath("vault.k8s_mount", orDefault(cfg.K8sMount, DefaultK8sMount)); err != nil {
			return authSettings{}, err
		}
	case AuthMethodAppRole:
		if err := refuseMixed(method, tokenFields, k8sFields); err != nil {
			return authSettings{}, err
		}
		if a.roleIDFile = strings.TrimSpace(cfg.RoleIDFile); a.roleIDFile == "" {
			return authSettings{}, requiredFor("vault.role_id_file", method)
		}
		if a.secretIDFile = strings.TrimSpace(cfg.SecretIDFile); a.secretIDFile == "" {
			return authSettings{}, requiredFor("vault.secret_id_file", method)
		}
		if a.loginPath, err = loginPath("vault.approle_mount", orDefault(cfg.AppRoleMount, DefaultAppRoleMount)); err != nil {
			return authSettings{}, err
		}
	default:
		return authSettings{}, fmt.Errorf("hubvault: vault.auth_method must be %q, %q or %q", AuthMethodToken, AuthMethodKubernetes, AuthMethodAppRole)
	}
	return a, nil
}

// refuseMixed rejects credential settings that belong to another method.
func refuseMixed(method string, groups ...[]configField) error {
	for _, g := range groups {
		for _, f := range g {
			if f.set {
				return fmt.Errorf("hubvault: %s conflicts with vault.auth_method = %q", f.key, method)
			}
		}
	}
	return nil
}

func requiredFor(key, method string) error {
	return fmt.Errorf("hubvault: %s is required when vault.auth_method = %q", key, method)
}

func orDefault(v, def string) string {
	if v = strings.TrimSpace(v); v != "" {
		return v
	}
	return def
}

// loginPath builds /v1/auth/<mount>/login from a mount path of plain
// segments ([A-Za-z0-9._-], no "." or "..").
func loginPath(key, mount string) (string, error) {
	m := strings.Trim(mount, "/")
	bad := fmt.Errorf("hubvault: %s must be a Vault auth mount path", key)
	if m == "" {
		return "", bad
	}
	for _, seg := range strings.Split(m, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", bad
		}
		if strings.IndexFunc(seg, notMountRune) >= 0 {
			return "", bad
		}
	}
	return "/v1/auth/" + m + "/login", nil
}

func notMountRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		return false
	}
	return true
}

// loginAuth reports whether the server's token comes from a login method.
func (c *Client) loginAuth() bool { return c.auth.method != AuthMethodToken }

// serverToken returns the server's Vault token. For AuthMethodToken it is
// TokenFile (re-read every call) or Token. For the login methods it is the
// cached login token, logging in first when there is none or it is within
// its renewal margin; concurrent callers share one login RPC.
//
// The shared login runs detached from every caller's context (bounded by
// the client timeout), so one caller's cancellation neither aborts it for
// the others nor counts as a login failure. A cancelled caller gets its own
// context error, never ErrReauth.
func (c *Client) serverToken(ctx context.Context) (string, error) {
	if !c.loginAuth() {
		return c.staticToken()
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("hubvault: vault login: %w", err)
	}
	c.st.mu.Lock()
	if c.st.token != "" && (c.st.refreshAt.IsZero() || c.now().Before(c.st.refreshAt)) {
		t := c.st.token
		c.st.mu.Unlock()
		return t, nil
	}
	f := c.st.flight
	if f == nil {
		f = &loginFlight{done: make(chan struct{})}
		c.st.flight = f
		go c.runFlight(context.WithoutCancel(ctx), f)
	}
	c.st.mu.Unlock()
	select {
	case <-f.done:
		if f.err != nil && ctx.Err() != nil {
			return "", fmt.Errorf("hubvault: vault login: %w", ctx.Err())
		}
		return f.token, f.err
	case <-ctx.Done():
		return "", fmt.Errorf("hubvault: vault login: %w", ctx.Err())
	}
}

// runFlight performs the shared login f under its own timeout. The flight is
// always cleared and released, even if the login panics.
func (c *Client) runFlight(parent context.Context, f *loginFlight) {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer func() {
		cancel()
		c.st.mu.Lock()
		if c.st.flight == f {
			c.st.flight = nil
		}
		c.st.mu.Unlock()
		close(f.done)
	}()
	f.err = errors.New("hubvault: vault login aborted")
	f.token, f.err = c.runLogin(ctx)
}

// runLogin performs one login and records its outcome: a success caches the
// token and resets the failure count; a failure counts toward
// max_reauth_failures and becomes ErrReauth once the count reaches it.
func (c *Client) runLogin(ctx context.Context) (string, error) {
	token, ttl, err := c.login(ctx)
	c.st.mu.Lock()
	if err == nil {
		c.st.token, c.st.fails = token, 0
		c.st.refreshAt = c.refreshTime(ttl)
		c.st.mu.Unlock()
		c.log.Debug("hubvault: vault login succeeded", "auth_method", c.auth.method)
		return token, nil
	}
	c.st.fails++
	fails := c.st.fails
	c.st.mu.Unlock()
	if fails >= c.auth.maxFails {
		c.log.Error("hubvault: vault login keeps failing; a person must fix the server's Vault credentials",
			"auth_method", c.auth.method, "consecutive_failures", fails, "max_reauth_failures", c.auth.maxFails, "error", err)
		return "", fmt.Errorf("%w: %d consecutive login failures: %v", ErrReauth, fails, err)
	}
	c.log.Warn("hubvault: vault login failed", "auth_method", c.auth.method,
		"consecutive_failures", fails, "max_reauth_failures", c.auth.maxFails, "error", err)
	return "", err
}

// refreshTime is when a token with lifetime ttl should be replaced: its
// expiry less min(ttl/4, 5m). Zero means it never needs replacing.
func (c *Client) refreshTime(ttl time.Duration) time.Time {
	if ttl <= 0 {
		return time.Time{}
	}
	return c.now().Add(ttl - min(ttl/4, maxRenewMargin))
}

// extend records a renewed lifetime for token if it is still the cached one.
func (c *Client) extend(token string, ttl time.Duration) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	if c.st.token == token && ttl > 0 {
		c.st.refreshAt = c.refreshTime(ttl)
	}
}

// relogin drops failed from the cache (only if it is still the cached token,
// so a token another caller already replaced is kept) and logs in.
func (c *Client) relogin(ctx context.Context, failed string) (string, error) {
	c.st.mu.Lock()
	if c.st.token == failed {
		c.st.token, c.st.refreshAt = "", time.Time{}
	}
	c.st.mu.Unlock()
	return c.serverToken(ctx)
}

// doWithServerToken sends one request with the server token. For a login
// method a 403 (a revoked, expired or max-TTL token) triggers one re-login
// and one replay. It returns the token the final attempt used.
func (c *Client) doWithServerToken(ctx context.Context, method, path string, body []byte) (int, []byte, string, error) {
	token, err := c.serverToken(ctx)
	if err != nil {
		return 0, nil, "", err
	}
	status, resp, err := c.do(ctx, method, path, body, token)
	if err != nil || status != http.StatusForbidden || !c.loginAuth() {
		return status, resp, token, err
	}
	c.log.Warn("hubvault: vault refused the server token; logging in again", "auth_method", c.auth.method, "op", opName(path))
	if token, err = c.relogin(ctx, token); err != nil {
		return 0, nil, "", err
	}
	status, resp, err = c.do(ctx, method, path, body, token)
	return status, resp, token, err
}

// forbidden maps a final HTTP 403 for op: ErrReauth for a static token (only
// a person can replace it), an ordinary error after a fresh login (the
// login role lacks the permission).
func (c *Client) forbidden(op string) error {
	if !c.loginAuth() {
		return ErrReauth
	}
	return fmt.Errorf("hubvault: vault %s: HTTP 403 after re-login", op)
}

// staticToken resolves AuthMethodToken: TokenFile (re-read), else Token.
func (c *Client) staticToken() (string, error) {
	if c.tokenFile == "" {
		return c.token, nil
	}
	b, err := readSecretFile(c.tokenFile, maxTokenFileBytes)
	if err != nil {
		return "", ErrReauth
	}
	return string(b), nil
}

// login exchanges the method's credentials, read afresh from their files,
// for a client token. The credential bytes are zeroed once sent and never
// appear in an error.
func (c *Client) login(ctx context.Context) (string, time.Duration, error) {
	// Each body is sized exactly up front, so the deferred clear zeros the
	// only backing array that ever held a credential.
	var body []byte
	switch c.auth.method {
	case AuthMethodKubernetes:
		jwt, err := readSecretFile(c.auth.jwtFile, maxJWTBytes)
		if err != nil {
			return "", 0, fmt.Errorf("hubvault: vault kubernetes login: vault.k8s_jwt_file %w", err)
		}
		role := []byte(c.auth.k8sRole)
		body = make([]byte, 0, len(`{"role":,"jwt":}`)+jsonStringLen(role)+jsonStringLen(jwt))
		body = append(body, `{"role":`...)
		body = appendJSONString(body, role)
		body = append(body, `,"jwt":`...)
		body = appendJSONString(body, jwt)
		body = append(body, '}')
		clear(jwt)
	case AuthMethodAppRole:
		roleID, err := readSecretFile(c.auth.roleIDFile, maxTokenFileBytes)
		if err != nil {
			return "", 0, fmt.Errorf("hubvault: vault approle login: vault.role_id_file %w", err)
		}
		secretID, err := readSecretFile(c.auth.secretIDFile, maxTokenFileBytes)
		if err != nil {
			clear(roleID)
			return "", 0, fmt.Errorf("hubvault: vault approle login: vault.secret_id_file %w", err)
		}
		body = make([]byte, 0, len(`{"role_id":,"secret_id":}`)+jsonStringLen(roleID)+jsonStringLen(secretID))
		body = append(body, `{"role_id":`...)
		body = appendJSONString(body, roleID)
		body = append(body, `,"secret_id":`...)
		body = appendJSONString(body, secretID)
		body = append(body, '}')
		clear(roleID)
		clear(secretID)
	}
	defer clear(body)
	op := c.auth.method + " login"
	status, resp, err := c.do(ctx, http.MethodPost, c.auth.loginPath, body, "")
	if err != nil {
		return "", 0, err
	}
	defer clear(resp)
	if status != http.StatusOK {
		return "", 0, statusError(op, status)
	}
	var out struct {
		Auth *struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int64  `json:"lease_duration"`
		} `json:"auth"`
	}
	if json.Unmarshal(resp, &out) != nil || out.Auth == nil || out.Auth.ClientToken == "" {
		return "", 0, fmt.Errorf("hubvault: vault %s: malformed response", op)
	}
	return out.Auth.ClientToken, time.Duration(out.Auth.LeaseDuration) * time.Second, nil
}

// readSecretFile reads a credential file of at most limit bytes, trimmed. Its
// errors describe the failure, never the content.
func readSecretFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot be opened")
	}
	defer func() { _ = f.Close() }()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("is not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		clear(b)
		return nil, errors.New("cannot be read")
	}
	if int64(len(b)) > limit {
		clear(b)
		return nil, errors.New("is too large")
	}
	t := bytes.TrimSpace(b)
	if len(t) == 0 {
		return nil, errors.New("is empty")
	}
	return t, nil
}

// jsonStringLen is the length of s as appendJSONString encodes it.
func jsonStringLen(s []byte) int {
	n := 2
	for _, b := range s {
		switch {
		case b == '"' || b == '\\':
			n += 2
		case b < 0x20:
			n += 6
		default:
			n++
		}
	}
	return n
}

// appendJSONString appends s as a JSON string literal without converting it
// to a Go string, so the caller can zero every copy of a credential.
func appendJSONString(dst, s []byte) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	for _, b := range s {
		switch {
		case b == '"' || b == '\\':
			dst = append(dst, '\\', b)
		case b < 0x20:
			dst = append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xf])
		default:
			dst = append(dst, b)
		}
	}
	return append(dst, '"')
}

// defaultLogger resolves a nil Config.Logger.
func defaultLogger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l
}
