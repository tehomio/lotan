// The token sources and the text scrubbing every error of the package passes
// through.

package hubforge

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/term"
)

// TokenSource yields the bearer token for one GitHub API call.
//
// Token is called once per request, so an implementation that caches must
// keep that cheap, and one that re-reads a file or the environment does so
// every time (that is how a rotated secret is picked up without a restart).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// invalidator is the optional TokenSource that can drop a token GitHub
// refused, so the next Token call mints a fresh one.
type invalidator interface {
	Invalidate(staleToken string)
}

const (
	// maxKeyFileBytes caps private_key_file: a 4096-bit RSA PEM is ~3.3 KiB,
	// so 64 KiB leaves room for comments without letting a wrong path read
	// an arbitrary large file into memory.
	maxKeyFileBytes = 64 << 10
	// maxTokenFileBytes caps token_file; a GitHub token is under 1 KiB.
	maxTokenFileBytes = 4 << 10
	// minRSABits is the smallest RSA key GitHub Apps are allowed to hold.
	minRSABits = 2048

	// jwtBackdate and jwtLifetime follow GitHub's App JWT rules: iat is set
	// 60s in the past against clock skew, and exp may be at most 10 minutes
	// out, so 9 minutes leaves a margin.
	jwtBackdate = 60 * time.Second
	jwtLifetime = 540 * time.Second
	// refreshBefore is how long before expires_at a cached installation
	// token stops being served.
	refreshBefore = 5 * time.Minute

	apiVersion = "2022-11-28"
	userAgent  = "lotan-server"

	// maxErrorBody bounds the response text an APIError keeps.
	maxErrorBody = 1 << 10
)

// ---- error scrubbing ----

var (
	// tokenPattern matches the token shapes GitHub issues.
	tokenPattern = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`)
	// jwtPattern matches a compact JWS (an App JWT).
	jwtPattern = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
	// authHeaderPattern matches an Authorization header line, and a bare
	// "Bearer x" / "Basic x" credential.
	authHeaderPattern = regexp.MustCompile(`(?i)authorization:[ \t]*\S+(?:[ \t]+\S+)?`)
	schemeCredPattern = regexp.MustCompile(`(?i)\b(?:bearer|basic)[ \t]+[A-Za-z0-9._~+/=-]{8,}`)
	// pemPattern matches a PEM block, or the rest of the text when the
	// block is cut off.
	pemPattern = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----[\s\S]*?(?:-----END [A-Z0-9 ]+-----|$)`)
)

// scrubText is s without terminal control sequences, the exact secrets named,
// and anything shaped like a credential, bounded in length.
func scrubText(s string, secrets ...string) string {
	s = term.ScrubTerminalText(s)
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
			s = strings.ReplaceAll(s, base64.StdEncoding.EncodeToString([]byte(secret)), "[redacted]")
		}
	}
	for _, re := range []*regexp.Regexp{pemPattern, authHeaderPattern, jwtPattern, tokenPattern, schemeCredPattern} {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	s = term.ScrubTerminalText(s)
	if r := []rune(s); len(r) > maxErrorBody {
		s = string(r[:maxErrorBody]) + "..."
	}
	return s
}

// scrubbedError is an error whose text has been cleaned. It does not unwrap
// the original (whose text is the unscrubbed one); it keeps only a context
// cancellation or deadline visible to errors.Is.
type scrubbedError struct {
	msg string
	is  error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.is }

// scrubErr is err rewritten as a scrubbedError prefixed with what failed.
// A nil err stays nil.
func scrubErr(prefix string, err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var sentinel error
	switch {
	case errors.Is(err, context.Canceled):
		sentinel = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		sentinel = context.DeadlineExceeded
	}
	return &scrubbedError{msg: "hubforge: " + prefix + ": " + scrubText(err.Error(), secrets...), is: sentinel}
}

// APIError is a non-success answer from the GitHub API. Message is scrubbed.
type APIError struct {
	// Status is the HTTP status code.
	Status int
	// Message is GitHub's "message" (or the response text), scrubbed.
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("hubforge: GitHub API answered %d", e.Status)
	}
	return fmt.Sprintf("hubforge: GitHub API answered %d: %s", e.Status, e.Message)
}

// newAPIError reads the failure out of a response body.
func newAPIError(status int, body []byte, secrets ...string) *APIError {
	var m struct {
		Message string `json:"message"`
	}
	text := ""
	if json.Unmarshal(body, &m) == nil && m.Message != "" {
		text = m.Message
	} else {
		text = strings.TrimSpace(string(body))
	}
	return &APIError{Status: status, Message: scrubText(text, secrets...)}
}

// hasUnsafeChars reports whether s holds a control character or whitespace.
func hasUnsafeChars(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0
}

// checkToken refuses a token that cannot be a header value.
func checkToken(tok, what string) error {
	if tok == "" {
		return fmt.Errorf("hubforge: %s is empty", what)
	}
	if hasUnsafeChars(tok) {
		return fmt.Errorf("hubforge: %s holds whitespace or control characters", what)
	}
	return nil
}

// ---- file and env sources ----

// FileTokenSource reads a bearer token from a file on every call. The file
// is opened through any symlink, so a Kubernetes Secret volume (whose files
// are links into an atomically swapped ..data directory) rotates live.
type FileTokenSource struct {
	// Path is the token file.
	Path string
}

var _ TokenSource = FileTokenSource{}

// Token reads, trims and returns the file's token. An unreadable, empty or
// oversized file is an error that never echoes its contents.
func (f FileTokenSource) Token(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	data, err := readCapped(f.Path, maxTokenFileBytes)
	if err != nil {
		return "", scrubErr("token_file", err)
	}
	tok := strings.TrimSpace(string(data))
	if err := checkToken(tok, "token_file content"); err != nil {
		return "", err
	}
	return tok, nil
}

// EnvTokenSource reads a bearer token from an environment variable on every
// call.
type EnvTokenSource struct {
	// Name is the variable.
	Name string
}

var _ TokenSource = EnvTokenSource{}

// Token returns the variable's trimmed value; unset or empty is an error.
func (e EnvTokenSource) Token(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	v, ok := os.LookupEnv(e.Name)
	if !ok {
		return "", fmt.Errorf("hubforge: token_env %s is not set", scrubText(e.Name))
	}
	tok := strings.TrimSpace(v)
	if err := checkToken(tok, "token_env "+scrubText(e.Name)+" value"); err != nil {
		return "", err
	}
	return tok, nil
}

// readCapped opens path (following symlinks) and reads at most limit bytes,
// failing when the file is longer.
func readCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return data, nil
}

// ---- GitHub App ----

// AppTokenSourceConfig is what NewAppTokenSource needs.
type AppTokenSourceConfig struct {
	AppID          int64
	InstallationID int64
	// PrivateKeyFile is the PEM key, opened on every mint.
	PrivateKeyFile string
	// Repositories scopes the installation token to these bare repository
	// names; empty means every repository of the installation.
	Repositories []string
	// APIURL is the REST base URL, without a trailing slash.
	APIURL string
	// HTTPClient makes the mint call; it must not follow redirects.
	HTTPClient *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// AppTokenSource is a GitHub App's installation token, minted on demand.
// It signs an RS256 App JWT with the PEM key and exchanges it for an
// installation token, which it caches until five minutes before it expires.
type AppTokenSource struct {
	appID, installationID int64
	keyFile               string
	repos                 []string
	apiURL                string
	hc                    *http.Client
	now                   func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

var (
	_ TokenSource = (*AppTokenSource)(nil)
	_ invalidator = (*AppTokenSource)(nil)
)

// NewAppTokenSource validates cfg and builds the source. It reads no file and
// makes no request.
func NewAppTokenSource(cfg AppTokenSourceConfig) (*AppTokenSource, error) {
	if cfg.AppID <= 0 || cfg.InstallationID <= 0 || cfg.PrivateKeyFile == "" {
		return nil, errors.New("hubforge: a GitHub App needs app_id, installation_id and private_key_file")
	}
	if cfg.APIURL == "" || cfg.HTTPClient == nil {
		return nil, errors.New("hubforge: a GitHub App token source needs an API URL and an HTTP client")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &AppTokenSource{
		appID: cfg.AppID, installationID: cfg.InstallationID, keyFile: cfg.PrivateKeyFile,
		repos: append([]string(nil), cfg.Repositories...), apiURL: strings.TrimRight(cfg.APIURL, "/"),
		hc: cfg.HTTPClient, now: now,
	}, nil
}

// Token returns the cached installation token while it has more than five
// minutes left, else mints a new one.
func (a *AppTokenSource) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && a.now().Add(refreshBefore).Before(a.expiresAt) {
		return a.token, nil
	}
	a.token, a.expiresAt = "", time.Time{}
	tok, exp, err := a.mint(ctx)
	if err != nil {
		return "", err
	}
	a.token, a.expiresAt = tok, exp
	return tok, nil
}

// Invalidate drops the cached token when it is still staleToken, so the next
// Token call mints a fresh one. A token already replaced by another caller is
// left alone, which keeps concurrent 401s from a retry storm.
func (a *AppTokenSource) Invalidate(staleToken string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && a.token == staleToken {
		a.token, a.expiresAt = "", time.Time{}
	}
}

// mint reads the key, signs a JWT and asks GitHub for an installation token.
func (a *AppTokenSource) mint(ctx context.Context) (token string, expires time.Time, err error) {
	key, err := loadPrivateKey(a.keyFile)
	if err != nil {
		return "", time.Time{}, err
	}
	jwt, err := signAppJWT(key, a.appID, a.now())
	if err != nil {
		return "", time.Time{}, scrubErr("signing the App JWT", err)
	}
	payload := []byte("{}")
	if len(a.repos) > 0 {
		payload, _ = json.Marshal(struct {
			Repositories []string `json:"repositories"`
		}{a.repos})
	}
	url := a.apiURL + "/app/installations/" + strconv.FormatInt(a.installationID, 10) + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return "", time.Time{}, scrubErr("building the installation token request", err, jwt)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return "", time.Time{}, scrubErr("minting an installation token", err, jwt)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, scrubErr("reading the installation token response", err, jwt)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", time.Time{}, newAPIError(resp.StatusCode, body, jwt)
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", time.Time{}, errors.New("hubforge: the installation token response is unreadable")
	}
	if err := checkToken(out.Token, "installation token"); err != nil {
		return "", time.Time{}, err
	}
	exp, err := time.Parse(time.RFC3339, out.ExpiresAt)
	if err != nil {
		return "", time.Time{}, errors.New("hubforge: the installation token response has no usable expires_at")
	}
	return out.Token, exp, nil
}

// loadPrivateKey reads private_key_file and parses an RSA key from it. It
// accepts PKCS#1 ("RSA PRIVATE KEY") and PKCS#8 ("PRIVATE KEY"), and refuses
// any other key type and any RSA key under 2048 bits. Errors never carry key
// material.
func loadPrivateKey(path string) (*rsa.PrivateKey, error) {
	data, err := readCapped(path, maxKeyFileBytes)
	if err != nil {
		return nil, scrubErr("private_key_file", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("hubforge: private_key_file holds no PEM block")
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("hubforge: private_key_file holds an unparseable PKCS#1 RSA key")
		}
	case "PRIVATE KEY":
		parsed, perr := x509.ParsePKCS8PrivateKey(block.Bytes)
		if perr != nil {
			return nil, errors.New("hubforge: private_key_file holds an unparseable PKCS#8 key")
		}
		rk, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("hubforge: private_key_file holds a non-RSA key; a GitHub App needs an RSA key")
		}
		key = rk
	default:
		return nil, fmt.Errorf("hubforge: private_key_file holds a %q PEM block; a GitHub App needs an RSA private key", scrubText(block.Type))
	}
	if key.N.BitLen() < minRSABits {
		return nil, fmt.Errorf("hubforge: private_key_file holds a %d-bit RSA key; the minimum is %d", key.N.BitLen(), minRSABits)
	}
	return key, nil
}

// signAppJWT is the RS256 JWT GitHub wants from an App: iss the App id, iat
// backdated 60s, exp 9 minutes after now.
func signAppJWT(key *rsa.PrivateKey, appID int64, now time.Time) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}{
		Iat: now.Add(-jwtBackdate).Unix(),
		Exp: now.Add(jwtLifetime).Unix(),
		Iss: strconv.FormatInt(appID, 10),
	})
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}
