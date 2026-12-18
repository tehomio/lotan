package supervisorrun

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
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/netutil"
)

// The pure-Go Vault renewer (design supervisor-complete-backings §3). It talks
// to Vault's token API directly over internal/netutil, so no vault binary is
// needed, the environment's proxy and private CAs apply, redirects are never
// followed (the token never reaches a redirect target) and TLS verification is
// never disabled (VAULT_SKIP_VERIFY is deliberately ignored).

const (
	// DefaultVaultTimeout bounds one Vault HTTP request.
	DefaultVaultTimeout = 15 * time.Second
	// maxVaultTokenBytes caps a token file; a larger file is not a token.
	maxVaultTokenBytes = 4 << 10
	// maxVaultBodyBytes caps how much of a Vault response is read.
	maxVaultBodyBytes = 64 << 10
)

// HTTPVaultConfig configures an HTTPVaultRenewer. Empty fields fall back to
// the standard Vault environment variables read through Env.
type HTTPVaultConfig struct {
	// Address is the Vault base URL ([supervisor.vault] address); empty falls
	// back to VAULT_ADDR.
	Address string
	// TokenFile is an explicit, already ~-expanded token file. When set it is
	// the only token source: a missing or unusable file means re-auth.
	TokenFile string
	// Home holds the fallback .vault-token; empty means the user's home.
	Home string
	// Namespace, CACert and CAPath default to VAULT_NAMESPACE, VAULT_CACERT
	// and VAULT_CAPATH.
	Namespace string
	CACert    string
	CAPath    string
	// Timeout bounds each request; zero means DefaultVaultTimeout.
	Timeout time.Duration
	// Env reads the environment; nil means os.Getenv.
	Env func(string) string
	// HTTP overrides the netutil client (tests only); it then owns CA, proxy
	// and redirect policy.
	HTTP *http.Client
}

// HTTPVaultRenewer renews the current Vault token via lookup-self and
// renew-self. It reads the token afresh on every Renew so a `vault login`
// takes effect on the next pass, and its errors never carry token bytes or
// Vault response bodies.
type HTTPVaultRenewer struct {
	base      string
	tokenFile string
	home      string
	namespace string
	env       func(string) string
	client    *http.Client
}

var _ VaultRenewer = (*HTTPVaultRenewer)(nil)

// NewHTTPVaultRenewer resolves the address (cfg.Address, then VAULT_ADDR),
// refuses an empty or unsafe one (config.IsSafeEndpointURL: https, or http to
// loopback; never echoed), and builds the proxy-aware, non-redirecting client
// trusting VAULT_CACERT and the certificates in VAULT_CAPATH.
func NewHTTPVaultRenewer(cfg HTTPVaultConfig) (*HTTPVaultRenewer, error) {
	env := cfg.Env
	if env == nil {
		env = os.Getenv
	}
	pick := func(v, key string) string {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
		return strings.TrimSpace(env(key))
	}
	addr := pick(cfg.Address, "VAULT_ADDR")
	if addr == "" {
		return nil, errors.New("supervisorrun: vault address is not set ([supervisor.vault] address or VAULT_ADDR)")
	}
	if !config.IsSafeEndpointURL(addr) {
		return nil, errors.New("supervisorrun: vault address must be https, or http to a loopback host, without user info")
	}
	home := cfg.Home
	if home == "" && cfg.TokenFile == "" {
		// Only needed for the ~/.vault-token fallback; a missing home then
		// surfaces as re-auth when that fallback is reached.
		home, _ = os.UserHomeDir()
	}
	client := cfg.HTTP
	if client == nil {
		var extra []string
		if ca := pick(cfg.CACert, "VAULT_CACERT"); ca != "" {
			extra = append(extra, ca)
		}
		if dir := pick(cfg.CAPath, "VAULT_CAPATH"); dir != "" {
			files, err := netutil.CAPathFiles(dir)
			if err != nil {
				return nil, fmt.Errorf("supervisorrun: vault CA path: %w", err)
			}
			extra = append(extra, files...)
		}
		if _, err := netutil.RootCAs(extra...); err != nil {
			return nil, fmt.Errorf("supervisorrun: vault CA: %w", err)
		}
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = DefaultVaultTimeout
		}
		client = netutil.NewHTTPClient(timeout, true, extra...)
	}
	return &HTTPVaultRenewer{
		base:      strings.TrimRight(addr, "/"),
		tokenFile: cfg.TokenFile,
		home:      home,
		namespace: pick(cfg.Namespace, "VAULT_NAMESPACE"),
		env:       env,
		client:    client,
	}, nil
}

// Renew looks the token up and, when Vault reports it renewable, renews it.
// It returns nil on success, ErrVaultReauth when the token is missing,
// unusable, forbidden or not renewable, and otherwise a transient error.
func (r *HTTPVaultRenewer) Renew(ctx context.Context) error {
	token, err := r.token()
	if err != nil {
		return err
	}
	status, body, err := r.do(ctx, http.MethodGet, "/v1/auth/token/lookup-self", nil, token)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
	case http.StatusForbidden:
		return ErrVaultReauth
	default:
		return vaultStatusError("lookup-self", status)
	}
	var lookup struct {
		Data *struct {
			Renewable bool `json:"renewable"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &lookup) != nil || lookup.Data == nil {
		return errors.New("supervisorrun: vault lookup-self: malformed response")
	}
	if !lookup.Data.Renewable {
		return ErrVaultReauth
	}

	status, body, err = r.do(ctx, http.MethodPost, "/v1/auth/token/renew-self", []byte("{}"), token)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusForbidden:
		return ErrVaultReauth
	case http.StatusBadRequest:
		if notRenewable(body) {
			return ErrVaultReauth
		}
	}
	return vaultStatusError("renew-self", status)
}

// token resolves the token: the explicit TokenFile alone when set, else
// VAULT_TOKEN, else ~/.vault-token.
func (r *HTTPVaultRenewer) token() (string, error) {
	if r.tokenFile != "" {
		return readVaultTokenFile(r.tokenFile)
	}
	if t := strings.TrimSpace(r.env("VAULT_TOKEN")); t != "" {
		return t, nil
	}
	if r.home == "" {
		return "", ErrVaultReauth
	}
	return readVaultTokenFile(filepath.Join(r.home, ".vault-token"))
}

// readVaultTokenFile reads a token file without following a final symlink,
// refusing anything but a regular file of at most maxVaultTokenBytes. Every
// failure is ErrVaultReauth: only the operator can fix the token source. The
// home directory need not be private (the vault CLI writes ~/.vault-token
// under a possibly 0755 $HOME).
func readVaultTokenFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", ErrVaultReauth
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxVaultTokenBytes {
		return "", ErrVaultReauth
	}
	b, err := io.ReadAll(io.LimitReader(f, maxVaultTokenBytes+1))
	if err != nil || len(b) > maxVaultTokenBytes {
		return "", ErrVaultReauth
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", ErrVaultReauth
	}
	return t, nil
}

// do sends one Vault request and returns the status and a capped body. A
// transport failure is reduced to its cause without the request URL.
func (r *HTTPVaultRenewer) do(ctx context.Context, method, path string, body []byte, token string) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, rd)
	if err != nil {
		return 0, nil, errors.New("supervisorrun: vault: building request failed")
	}
	req.Header.Set("X-Vault-Token", token)
	if r.namespace != "" {
		req.Header.Set("X-Vault-Namespace", r.namespace)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	op := strings.TrimPrefix(path, "/v1/auth/token/")
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, nil, vaultTransportError(op, err, token)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxVaultBodyBytes))
	if err != nil {
		return 0, nil, vaultTransportError(op, err, token)
	}
	return resp.StatusCode, b, nil
}

// vaultTransportError keeps only the cause of a transport failure (dropping
// *url.Error's URL), and drops even that if it somehow mentions the token.
func vaultTransportError(op string, err error, token string) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	msg := err.Error()
	if token != "" && strings.Contains(msg, token) {
		msg = "transport error"
	}
	return fmt.Errorf("supervisorrun: vault %s: %s", op, msg)
}

func vaultStatusError(op string, status int) error {
	return fmt.Errorf("supervisorrun: vault %s: HTTP %d", op, status)
}

// notRenewable reports a renew-self 400 whose errors say the token cannot be
// renewed any further (not renewable, or its max TTL is exhausted).
func notRenewable(body []byte) bool {
	var resp struct {
		Errors []string `json:"errors"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return false
	}
	for _, e := range resp.Errors {
		e = strings.ToLower(e)
		if strings.Contains(e, "not renewable") || strings.Contains(e, "max ttl") {
			return true
		}
	}
	return false
}
