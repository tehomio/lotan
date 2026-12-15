package hubserver

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/net/websocket"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/fspath"
)

// SessionCookie is the browser session cookie POST /api/v1/auth/session sets.
const SessionCookie = "lotan_session"

// LegacySessionCookie is the session cookie a pre-rename shachar-server set.
// It is still accepted (under its own HMAC label) so a browser signed in
// before the upgrade stays signed in, and logout clears it too.
const LegacySessionCookie = "shachar_session"

// MinTokenLength is the shortest bearer token a token file may hold.
const MinTokenLength = 32

// maxTokenFileBytes bounds how much of a token file is read.
const maxTokenFileBytes = 4096

// sessionLabel is the HMAC message the cookie value is derived from, so the
// raw token never sits in a browser.
const sessionLabel = "lotan_session/v1"

// legacySessionLabel is the HMAC message of LegacySessionCookie.
const legacySessionLabel = "shachar_session/v1"

// ErrUnauthenticated is the 401 / codes.Unauthenticated reason.
var ErrUnauthenticated = errors.New("missing or invalid hub credentials")

// errTokenShort reports a token file whose content is too short; it never
// names the content.
var errTokenShort = fmt.Errorf("token is shorter than %d characters", MinTokenLength)

// LoadOrCreateToken returns the hub's bearer token from path (a leading "~"
// is expanded). A missing file is created atomically as 64 lowercase hex
// characters from crypto/rand, mode 0600, creating ~/.shachar 0700 as
// needed. An existing file must be a regular, single-link, owner-owned file
// without group or other permission bits, reached without a symlink, holding
// at least MinTokenLength characters. Errors never echo the token.
func LoadOrCreateToken(path string) (string, error) {
	full, err := tokenPath(path)
	if err != nil {
		return "", err
	}
	tok, err := readTokenFile(full)
	if !errors.Is(err, fs.ErrNotExist) {
		return tok, err
	}
	if err := createTokenFile(full); err != nil {
		return "", err
	}
	return readTokenFile(full)
}

// ReadToken reads the bearer token at path (a leading "~" is expanded)
// under the same safety rules as LoadOrCreateToken, but never creates it: a
// missing file is an error wrapping fs.ErrNotExist.
func ReadToken(path string) (string, error) {
	full, err := tokenPath(path)
	if err != nil {
		return "", err
	}
	return readTokenFile(full)
}

// tokenPath expands "~" and resolves symlinks in the directory part only,
// so a symlink at the token name itself is still refused.
func tokenPath(path string) (string, error) {
	expanded, ok := fspath.ExpandUser(strings.TrimSpace(path))
	if !ok || expanded == "" {
		return "", fmt.Errorf("token file %q: cannot expand the home directory", path)
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("token file %s: %w", expanded, err)
	}
	dir, err := fspath.ResolvePrefix(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("token file %s: %w", abs, err)
	}
	return filepath.Join(dir, filepath.Base(abs)), nil
}

// openToken opens path read-only through fspath's private-file rule inside
// ~/.shachar, or an equivalent local check outside it.
func openToken(path string) (*os.File, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if !errors.Is(err, fspath.ErrOutsidePrivateRoot) {
		return f, err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		switch {
		case errors.Is(err, unix.ENOENT):
			return nil, fmt.Errorf("token file %s: %w", path, fs.ErrNotExist)
		case errors.Is(err, unix.ELOOP):
			return nil, fmt.Errorf("token file %s: refusing a symbolic link", path)
		}
		return nil, fmt.Errorf("token file %s: %w", path, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("token file %s: %w", path, err)
	}
	var reason string
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		reason = "not a regular file"
	case st.Nlink != 1:
		reason = fmt.Sprintf("has %d hard links", st.Nlink)
	case int(st.Uid) != os.Geteuid():
		reason = "owned by another user"
	case st.Mode&0o077 != 0:
		reason = fmt.Sprintf("mode %04o is readable or writable by group or others; run `chmod 600 %s`", st.Mode&0o777, path)
	}
	if reason == "" {
		if err := unix.SetNonblock(fd, false); err != nil {
			reason = err.Error()
		}
	}
	if reason != "" {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("token file %s: %s", path, reason)
	}
	return os.NewFile(uintptr(fd), path), nil
}

func readTokenFile(path string) (string, error) {
	f, err := openToken(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxTokenFileBytes))
	if err != nil {
		return "", fmt.Errorf("token file %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(b))
	if len(tok) < MinTokenLength || strings.ContainsFunc(tok, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", fmt.Errorf("token file %s: %w", path, errTokenShort)
	}
	return tok, nil
}

// createTokenFile writes a fresh token to a private temp file beside path
// and hard-links it into place, so a concurrent reader never sees a partial
// file and a concurrent creator's token is never overwritten (the loser's
// link fails with EEXIST and both read the winner's token).
func createTokenFile(path string) error {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Errorf("token file %s: %w", path, err)
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("token file %s: %w", path, err)
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp-"+hex.EncodeToString(suffix[:]))
	f, err := fspath.CreatePrivateRegular(tmp)
	if errors.Is(err, fspath.ErrOutsidePrivateRoot) {
		f, err = os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600) //nolint:gosec // operator-chosen --token-file
	}
	if err != nil {
		return fmt.Errorf("token file %s: create: %w", path, err)
	}
	defer func() { _ = os.Remove(tmp) }()
	_, werr := f.WriteString(hex.EncodeToString(raw[:]) + "\n")
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("token file %s: write: %w", path, werr)
	}
	if err := os.Link(tmp, path); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("token file %s: %w", path, err)
	}
	return nil
}

// authenticator checks bearer and cookie credentials in constant time.
type authenticator struct {
	disabled bool   // AllowUnauthenticated
	token    []byte // empty: everything is refused (fail closed)
	session  []byte // hex HMAC-SHA256(token, sessionLabel)
	legacy   []byte // hex HMAC-SHA256(token, legacySessionLabel)
}

func newAuthenticator(opts Options) *authenticator {
	a := &authenticator{disabled: opts.AllowUnauthenticated}
	if opts.AuthToken != "" {
		a.token = []byte(opts.AuthToken)
		a.session = []byte(sessionValue(opts.AuthToken, sessionLabel))
		a.legacy = []byte(sessionValue(opts.AuthToken, legacySessionLabel))
	}
	return a
}

func sessionValue(token, label string) string {
	m := hmac.New(sha256.New, []byte(token))
	_, _ = m.Write([]byte(label))
	return hex.EncodeToString(m.Sum(nil))
}

// tokenOK reports whether candidate is the configured token.
func (a *authenticator) tokenOK(candidate string) bool {
	return len(a.token) > 0 && subtle.ConstantTimeCompare([]byte(candidate), a.token) == 1
}

// bearer extracts the token from an "Authorization: Bearer <token>" value.
func bearer(v string) (string, bool) {
	const prefix = "bearer "
	if len(v) < len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(v[len(prefix):]), true
}

// httpOK reports whether r carries a valid bearer header or session cookie
// (the current lotan_session or the legacy shachar_session).
func (a *authenticator) httpOK(r *http.Request) bool {
	if a.disabled {
		return true
	}
	if len(a.token) == 0 {
		return false
	}
	if tok, ok := bearer(r.Header.Get("Authorization")); ok && a.tokenOK(tok) {
		return true
	}
	ok := false
	for _, c := range r.Cookies() {
		switch c.Name {
		case SessionCookie:
			ok = subtle.ConstantTimeCompare([]byte(c.Value), a.session) == 1 || ok
		case LegacySessionCookie:
			ok = subtle.ConstantTimeCompare([]byte(c.Value), a.legacy) == 1 || ok
		}
	}
	return ok
}

// grpcOK checks the authorization metadata of an incoming gRPC call.
func (a *authenticator) grpcOK(ctx context.Context) error {
	if a.disabled {
		return nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	for _, v := range md.Get("authorization") {
		if tok, ok := bearer(v); ok && a.tokenOK(tok) {
			return nil
		}
	}
	return status.Error(codes.Unauthenticated, ErrUnauthenticated.Error())
}

func (a *authenticator) unary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	if err := a.grpcOK(ctx); err != nil {
		return nil, err
	}
	return h(ctx, req)
}

func (a *authenticator) stream(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	if err := a.grpcOK(ss.Context()); err != nil {
		return err
	}
	return h(srv, ss)
}

// requireAuth guards /api/ except the session endpoint; /healthz and the
// dashboard stay public so the browser can load the sign-in screen.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/v1/auth/session" && !s.auth.httpOK(r) {
			writeError(w, http.StatusUnauthorized, "unauthenticated", ErrUnauthenticated.Error())
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleSessionCreate exchanges {"token":"..."} for the session cookie.
func (s *Server) handleSessionCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", "body must be {\"token\":\"...\"}")
		return
	}
	if s.auth.disabled {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !s.auth.tokenOK(strings.TrimSpace(body.Token)) {
		writeError(w, http.StatusUnauthorized, "unauthenticated", ErrUnauthenticated.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: string(s.auth.session), Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleSessionDelete clears the session cookie and the legacy one.
func (s *Server) handleSessionDelete(w http.ResponseWriter, r *http.Request) {
	for _, name := range []string{SessionCookie, LegacySessionCookie} {
		http.SetCookie(w, &http.Cookie{
			Name: name, Value: "", Path: "/", MaxAge: -1,
			HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

// originAllowed reports whether r's Origin is an http(s) origin whose host is
// r.Host or one of AllowedOrigins. A missing Origin is refused, with or
// without authentication.
func (s *Server) originAllowed(r *http.Request) bool {
	raw := r.Header.Get("Origin")
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Host)
	if host == strings.ToLower(r.Host) {
		return true
	}
	for _, allowed := range s.origins {
		if host == allowed {
			return true
		}
	}
	return false
}

// checkWSOrigin is the WebSocket handshake check (the same rule again, in
// case the handler is ever reached another way).
func (s *Server) checkWSOrigin(_ *websocket.Config, r *http.Request) error {
	if !s.originAllowed(r) {
		return errors.New("websocket origin not allowed")
	}
	return nil
}

// normalizeOrigins lowercases host[:port] and scheme://host[:port] entries
// to host[:port]; empty entries are dropped.
func normalizeOrigins(in []string) []string {
	var out []string
	for _, o := range in {
		o = strings.ToLower(strings.TrimSpace(o))
		if i := strings.Index(o, "://"); i >= 0 {
			o = o[i+3:]
		}
		o = strings.TrimSuffix(o, "/")
		if o != "" {
			out = append(out, o)
		}
	}
	return out
}
