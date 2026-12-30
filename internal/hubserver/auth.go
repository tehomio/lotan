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
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/oidcrp"
	"github.com/tehomio/lotan/internal/security"
)

// SessionCookie is the browser session cookie: the admin-token cookie POST
// /api/v1/auth/session sets, and an OIDC session's cookie on a plain-HTTP
// public URL.
const SessionCookie = "lotan_session"

// SecureSessionCookie is an OIDC session's cookie on an HTTPS public URL: the
// __Host- prefix makes the browser keep it Secure, host-only and on path /.
const SecureSessionCookie = "__Host-" + SessionCookie

// MinTokenLength is the shortest bearer token a token file may hold.
const MinTokenLength = 32

// maxTokenFileBytes bounds how much of a token file is read.
const maxTokenFileBytes = 4096

// sessionLabel is the HMAC message the cookie value is derived from, so the
// raw token never sits in a browser.
const sessionLabel = "lotan_session/v1"

// ErrUnauthenticated is the 401 / codes.Unauthenticated reason.
var ErrUnauthenticated = errors.New("missing or invalid hub credentials")

// errTokenShort reports a token file whose content is too short; it never
// names the content.
var errTokenShort = fmt.Errorf("token is shorter than %d characters", MinTokenLength)

// LoadOrCreateToken returns the hub's bearer token from path (a leading "~"
// is expanded). A missing file is created atomically as 64 lowercase hex
// characters from crypto/rand, mode 0600, creating ~/.lotan 0700 as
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
// ~/.lotan, or an equivalent local check outside it.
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

// Principal roles. A Principal is who a credential authenticates as.
const (
	// RoleAdmin is the operator: HTTP /api/*, SupervisorConnect, token admin.
	RoleAdmin = "admin"
	// RoleWorker is a per-worker token: gRPC Register/Connect for its Repos only.
	RoleWorker = "worker"
	// RoleSupervisor is a per-supervisor token: gRPC SupervisorConnect plus the
	// repo-scoped supervisor HTTP routes, limited to its Repos. It can never
	// administer tokens or take a human-only decision.
	RoleSupervisor = hubstore.RoleSupervisor
	// RoleLegacy is the admin --token-file presented on Register/Connect while
	// --strict-worker-auth is off: a wildcard worker, for compatibility.
	RoleLegacy = "legacy"
	// RoleWebhook is a per-source push alert webhook credential, valid only on
	// POST /api/v1/alerts/webhook/{source} for its own source.
	RoleWebhook = "webhook"
	// RoleViewer is a person signed in through OIDC who may read hub state and
	// streams (tiers.go).
	RoleViewer = hubstore.RoleViewer
	// RoleOperator is a person signed in through OIDC who may, besides
	// reading, take the routine actions: answer, drain, unblock, abort and
	// clear (tiers.go). An OIDC admin uses RoleAdmin.
	RoleOperator = hubstore.RoleOperator
)

// ActorOIDCPrefix starts the actor name of a person signed in through OIDC
// ("oidc:<username>"). Token names starting with it are refused, so no token
// can hold a person's name.
const ActorOIDCPrefix = "oidc:"

// Reserved actor names for built-in credentials, hub-initiated work, and
// unauthenticated calls; token creation refuses them.
const (
	ActorAdminTokenFile     = "admin-token-file"
	ActorDashboard          = "dashboard"
	ActorInsecureNoAuth     = "insecure-no-auth"
	ActorUnauthenticated    = "unauthenticated"
	ActorHubServer          = hubstore.DefaultHubActor
	ActorHubSupervisor      = "hubsupervisor"
	ActorHubCloseout        = "hubcloseout"
	ActorHubServerReconcile = "lotan-server:reconcile"
)

// HeaderLotanActor is the optional hint header sent by the supervisor runtime
// (e.g. "supervisor/<id>"). Valid values are recorded in audit detail as
// declaredActor and never affect authorization.
const HeaderLotanActor = "X-Lotan-Actor"

var declaredActorPattern = regexp.MustCompile(`^[a-z]+/[A-Za-z0-9._-]{1,64}$`)

// isInvisibleOrControlRune reports whether r is a control character, a Unicode
// Default_Ignorable_Code_Point (covering Cf, Other_Default_Ignorable_Code_Point,
// and Variation_Selector), or U+2800 (Braille Pattern Blank).
func isInvisibleOrControlRune(r rune) bool {
	return unicode.IsControl(r) ||
		unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) ||
		r == '\u2800'
}

// hasInvisibleRunes reports whether name contains a control, format, or other
// invisible rune (zero-width, bidi override, variation selector, etc.), which
// can make an actor name visually impersonate another.
func hasInvisibleRunes(name string) bool {
	return strings.ContainsFunc(name, isInvisibleOrControlRune)
}

// canonicalActorName returns the form of name used for reserved-name matching:
// NFKC-normalised, with invisible, control, and whitespace runes removed.
func canonicalActorName(name string) string {
	return strings.Map(func(r rune) rune {
		if isInvisibleOrControlRune(r) || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, norm.NFKC.String(name))
}

var reservedActorNames = []string{
	ActorAdminTokenFile, ActorDashboard, ActorInsecureNoAuth, ActorUnauthenticated,
	ActorHubServer, ActorHubSupervisor, ActorHubCloseout, ActorHubServerReconcile,
}

// IsReservedActorName reports whether name is reserved for a built-in hub
// credential, hub-initiated actor, unauthenticated call or a person signed in
// through OIDC (any name starting with ActorOIDCPrefix) and therefore refused
// for minted or configured tokens. Matching is on the NFKC-normalised name
// with invisible (format, control, default-ignorable, variation-selector,
// U+2800) and whitespace runes removed, case-folded, so look-alikes such as
// "dashboard"+U+200B, "lotan-server"+U+FE0F, full-width letters or a
// full-width "ｏｉｄｃ：" prefix are reserved too.
func IsReservedActorName(name string) bool {
	n := canonicalActorName(name)
	if len(n) >= len(ActorOIDCPrefix) && strings.EqualFold(n[:len(ActorOIDCPrefix)], ActorOIDCPrefix) {
		return true
	}
	for _, reserved := range reservedActorNames {
		if strings.EqualFold(n, reserved) {
			return true
		}
	}
	return false
}

// ValidDeclaredActor reports whether v matches the X-Lotan-Actor hint format
// ("<kind>/<id>", id of 1-64 characters from [A-Za-z0-9._-]).
func ValidDeclaredActor(v string) bool {
	return declaredActorPattern.MatchString(v)
}

// parseDeclaredActor returns v when it matches the X-Lotan-Actor format, or ""
// otherwise.
func parseDeclaredActor(v string) string {
	if ValidDeclaredActor(v) {
		return v
	}
	return ""
}

// repoAny is the wildcard repository scope.
const repoAny = "*"

// Principal is the authenticated caller of a request.
type Principal struct {
	Role string
	// Repos are the "owner/repo" names the principal may register for, or
	// ["*"].
	Repos []string
	// TokenID identifies a hub_tokens credential; empty for the --token-file,
	// its session cookie and --insecure-no-auth.
	TokenID string
	// Name is the actor's non-empty name: a hub_tokens name, one of the
	// reserved built-in names (admin-token-file, dashboard, insecure-no-auth),
	// or "oidc:<username>" for a person signed in through OIDC.
	Name string
	// Subject is the identity provider's subject of a person signed in
	// through OIDC; empty for every other credential.
	Subject string

	// viaFile marks the admin --token-file (or its session cookie).
	viaFile bool
	// viaCookie marks a browser session cookie: the credential a page on
	// another origin can make the browser attach, so requireAuth ties a
	// state-changing request to an allowed Origin (checkCookieOrigin).
	viaCookie bool
	// viaOIDC marks an OIDC session (oidc.go): it is held to the role route
	// table (tiers.go) and, for dangerous actions, to a recent sign-in.
	viaOIDC bool
	// authTime is when the OIDC session's person last authenticated at the
	// provider.
	authTime time.Time
	// sessionID and sessionEnd are the OIDC session's id and absolute
	// deadline, which a long-lived stream watches (session_watch.go).
	sessionID  string
	sessionEnd time.Time
}

// human reports whether p is a person: an admin credential or a viewer or
// operator signed in through OIDC.
func (p Principal) human() bool {
	switch p.Role {
	case RoleAdmin, RoleOperator, RoleViewer:
		return true
	}
	return false
}

// AllowsRepo reports whether p may act for the repository name ("owner/repo").
// An empty name is allowed only by the wildcard scope.
func (p Principal) AllowsRepo(name string) bool {
	for _, r := range p.Repos {
		if r == repoAny {
			return true
		}
		if name != "" && strings.EqualFold(r, name) {
			return true
		}
	}
	return false
}

type principalKey struct{}

type declaredActorKey struct{}

// PrincipalFrom returns the Principal the gRPC interceptors or HTTP auth
// middleware attached to ctx.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// DeclaredActorFrom returns the validated X-Lotan-Actor hint attached to ctx,
// or "" when absent or invalid.
func DeclaredActorFrom(ctx context.Context) string {
	v, _ := ctx.Value(declaredActorKey{}).(string)
	return v
}

func withRequestActor(r *http.Request, p Principal) *http.Request {
	ctx := context.WithValue(r.Context(), principalKey{}, p)
	if declared := parseDeclaredActor(r.Header.Get(HeaderLotanActor)); declared != "" {
		ctx = context.WithValue(ctx, declaredActorKey{}, declared)
	}
	return r.WithContext(ctx)
}

// tokenTouchEvery bounds how often a credential's last_used_at is rewritten.
const tokenTouchEvery = time.Minute

// errForbiddenWorker is the 403 / PermissionDenied reason for a worker token
// presented to an admin-only surface.
var errForbiddenWorker = errors.New("worker tokens cannot access admin APIs; use the admin token")

// errForbiddenSupervisor is the 403 / PermissionDenied reason for a supervisor
// token presented to a surface it may not use.
var errForbiddenSupervisor = errors.New("supervisor tokens cannot access this API; use the admin token")

// errStrictWorkerAuth refuses the admin token file as a worker credential.
var errStrictWorkerAuth = errors.New("strict worker auth enabled: use a per-worker token")

// authenticator checks bearer and cookie credentials in constant time and
// resolves them to a Principal.
type authenticator struct {
	disabled bool   // AllowUnauthenticated
	strict   bool   // StrictWorkerAuth
	token    []byte // empty: the admin token file is unset
	session  []byte // hex HMAC-SHA256(token, sessionLabel)
	store    hubstore.Store
	now      func() time.Time
	// oidc, when set, admits OIDC session cookies (oidc.go).
	oidc *oidcrp.Client
}

func newAuthenticator(opts Options) *authenticator {
	a := &authenticator{disabled: opts.AllowUnauthenticated, strict: opts.StrictWorkerAuth, store: opts.Store, now: opts.Now}
	if !opts.AllowUnauthenticated {
		a.oidc = opts.OIDC
	}
	if a.now == nil {
		a.now = time.Now
	}
	if opts.AuthToken != "" {
		a.token = []byte(opts.AuthToken)
		a.session = []byte(sessionValue(opts.AuthToken, sessionLabel))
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

// errStore reports that the credential store could not be consulted; it is a
// 503 / Unavailable, never a credential verdict.
var errStore = errors.New("credential store unavailable")

// byBearer resolves a bearer secret: the admin token file first (constant
// time), then a live per-worker or admin token looked up by SHA-256 hash.
// It returns ErrUnauthenticated for an unknown, revoked or empty secret.
func (a *authenticator) byBearer(ctx context.Context, tok string) (Principal, error) {
	if tok == "" {
		return Principal{}, ErrUnauthenticated
	}
	if a.tokenOK(tok) {
		return Principal{Role: RoleAdmin, Repos: []string{repoAny}, Name: ActorAdminTokenFile, viaFile: true}, nil
	}
	if a.store == nil {
		return Principal{}, ErrUnauthenticated
	}
	hash := hubstore.HashToken(tok)
	row, err := a.store.LookupTokenByHash(ctx, hash)
	switch {
	case errors.Is(err, hubstore.ErrTokenNotFound):
		return Principal{}, ErrUnauthenticated
	case err != nil:
		return Principal{}, fmt.Errorf("%w: %w", errStore, err)
	case subtle.ConstantTimeCompare([]byte(row.TokenHash), []byte(hash)) != 1 || row.RevokedAt != nil:
		return Principal{}, ErrUnauthenticated
	}
	now := a.now()
	if row.LastUsedAt == nil || now.Sub(*row.LastUsedAt) >= tokenTouchEvery {
		_ = a.store.TouchTokenUsed(ctx, row.TokenID, now) // best effort
	}
	role := RoleWorker
	switch row.Role {
	case hubstore.RoleAdmin:
		role = RoleAdmin
	case hubstore.RoleSupervisor:
		role = RoleSupervisor
	}
	return Principal{Role: role, Repos: row.Repos, TokenID: row.TokenID, Name: row.Name}, nil
}

// httpPrincipal authenticates an /api/ request by bearer header, the
// admin-token session cookie or an OIDC session cookie (oidcPrincipal). A
// worker token is returned as such; requireAuth refuses it.
func (a *authenticator) httpPrincipal(r *http.Request) (Principal, error) {
	if a.disabled {
		return Principal{Role: RoleAdmin, Repos: []string{repoAny}, Name: ActorInsecureNoAuth}, nil
	}
	firstErr := ErrUnauthenticated
	if tok, ok := bearer(r.Header.Get("Authorization")); ok {
		p, err := a.byBearer(r.Context(), tok)
		if err == nil {
			return p, nil
		}
		if errors.Is(err, errStore) {
			firstErr = err
		}
	}
	if len(a.token) > 0 {
		ok := false
		for _, c := range r.Cookies() {
			if c.Name == SessionCookie {
				ok = subtle.ConstantTimeCompare([]byte(c.Value), a.session) == 1 || ok
			}
		}
		if ok {
			return Principal{Role: RoleAdmin, Repos: []string{repoAny}, Name: ActorDashboard, viaFile: true, viaCookie: true}, nil
		}
	}
	p, err := a.oidcPrincipal(r)
	switch {
	case err == nil:
		return p, nil
	case errors.Is(err, errStore):
		return Principal{}, err
	}
	return Principal{}, firstErr
}

// workerAccess narrows an authenticated principal to the one Register and
// Connect act as: a worker keeps its scope; the admin token file becomes the
// wildcard legacy worker, or is refused under --strict-worker-auth.
func (a *authenticator) workerAccess(p Principal) (Principal, error) {
	switch {
	case p.Role == RoleAdmin && p.viaFile && a.strict:
		return Principal{}, errStrictWorkerAuth
	case p.Role == RoleAdmin && p.viaFile:
		return Principal{Role: RoleLegacy, Repos: []string{repoAny}, Name: p.Name, viaFile: true}, nil
	}
	return p, nil
}

// grpcPrincipal authenticates the incoming call and applies the per-method
// policy: Register and Connect admit workers (and legacy/admin per
// workerAccess) but never supervisors; SupervisorConnect admits admins and
// supervisors; every other method is admin-only.
func (a *authenticator) grpcPrincipal(ctx context.Context, fullMethod string) (Principal, error) {
	var p Principal
	if a.disabled {
		p = Principal{Role: RoleAdmin, Repos: []string{repoAny}, Name: ActorInsecureNoAuth}
	} else {
		md, _ := metadata.FromIncomingContext(ctx)
		err := ErrUnauthenticated
		for _, v := range md.Get("authorization") {
			tok, ok := bearer(v)
			if !ok {
				continue
			}
			got, gerr := a.byBearer(ctx, tok)
			if gerr == nil {
				p, err = got, nil
				break
			}
			if errors.Is(gerr, errStore) {
				err = gerr
			}
		}
		if err != nil {
			if errors.Is(err, errStore) {
				return Principal{}, status.Error(codes.Unavailable, err.Error())
			}
			return Principal{}, status.Error(codes.Unauthenticated, err.Error())
		}
	}
	switch fullMethod {
	case hubpb.HubService_Register_FullMethodName, hubpb.HubService_Connect_FullMethodName:
		if p.Role == RoleSupervisor {
			return Principal{}, status.Error(codes.PermissionDenied, errForbiddenSupervisor.Error())
		}
		w, err := a.workerAccess(p)
		if err != nil {
			return Principal{}, status.Error(codes.PermissionDenied, err.Error())
		}
		return w, nil
	}
	switch {
	case p.Role == RoleWorker:
		return Principal{}, status.Error(codes.PermissionDenied, errForbiddenWorker.Error())
	case p.Role == RoleSupervisor && fullMethod != hubpb.HubService_SupervisorConnect_FullMethodName:
		return Principal{}, status.Error(codes.PermissionDenied, errForbiddenSupervisor.Error())
	}
	return p, nil
}

func (a *authenticator) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	p, err := a.grpcPrincipal(ctx, info.FullMethod)
	if err != nil {
		return nil, err
	}
	return h(context.WithValue(ctx, principalKey{}, p), req)
}

// principalStream carries the authenticated Principal in its context.
type principalStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s principalStream) Context() context.Context { return s.ctx }

func (a *authenticator) stream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	p, err := a.grpcPrincipal(ss.Context(), info.FullMethod)
	if err != nil {
		return err
	}
	return h(srv, principalStream{ServerStream: ss, ctx: context.WithValue(ss.Context(), principalKey{}, p)})
}

// authorizeRepo is the repository-level RBAC check Register and Connect
// make: the principal on ctx must allow repoName ("owner/repo"). A missing
// principal fails closed.
func authorizeRepo(ctx context.Context, repoName string) error {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return status.Error(codes.PermissionDenied, "no authenticated principal")
	}
	if p.AllowsRepo(repoName) {
		return nil
	}
	if repoName == "" {
		return status.Error(codes.PermissionDenied, "repo_name is required for a repository-scoped token")
	}
	return status.Errorf(codes.PermissionDenied, "token is not authorized for repository %q", repoName)
}

// scopeCovered reports whether p covers a supervisor's credential scope: an
// all-repo principal covers every scope; otherwise the scope must be
// non-empty, hold no wildcard, and name only repositories p allows. It is
// pure (no locks, no I/O), so registry admit closures may call it under the
// registry lock.
func scopeCovered(p Principal, scope []string) bool {
	if p.AllowsRepo("") {
		return true
	}
	if len(scope) == 0 {
		return false
	}
	for _, r := range scope {
		if r == repoAny || !p.AllowsRepo(r) {
			return false
		}
	}
	return true
}

// scopeAdmit is the registry admit closure for p: nil (admit everything) for
// an all-repo principal, otherwise scopeCovered over p.
func scopeAdmit(p Principal) func(scope []string) bool {
	if p.AllowsRepo("") {
		return nil
	}
	return func(scope []string) bool { return scopeCovered(p, scope) }
}

// errSupervisorNotCovered refuses a repository-scoped caller a supervisor
// whose credential scope it does not cover. Handlers map it to 403; it never
// reaches errorFor.
var errSupervisorNotCovered = errors.New("token is not authorized for this supervisor")

// supervisorRefusal is the message of a refused supervisor call. It names the
// recovery for a supervisor locked out of its own record: an all-repository
// admin forgets the record, or the hub restarts.
func supervisorRefusal(id string) string {
	return fmt.Sprintf("token is not authorized for supervisor %q; if it is yours, forget it with `lotan supervisor heartbeat --id %s --offline` under an all-repository admin token, or restart the hub", id, id)
}

// supervisorCovered reports whether p covers supervisor id's credential
// scope; an unknown supervisor is not covered for a scoped principal.
func (s *Server) supervisorCovered(p Principal, id string) bool {
	if p.AllowsRepo("") {
		return true
	}
	scope, err := s.reg.SupervisorScope(id)
	if err != nil {
		return false
	}
	return scopeCovered(p, scope)
}

// authorizeClient is the gRPC check that the principal on ctx may reach
// clientID's repository. An unknown client and an unauthorized one get the
// same PermissionDenied, so a scoped caller learns nothing about client ids
// outside its scope. All-repo principals pass unchecked.
func authorizeClient(ctx context.Context, reg *Registry, clientID string) error {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return status.Error(codes.PermissionDenied, "no authenticated principal")
	}
	if p.AllowsRepo("") {
		return nil
	}
	name, err := reg.RepoName(clientID)
	if err != nil || !p.AllowsRepo(name) {
		return status.Errorf(codes.PermissionDenied, "token is not authorized for the repository of client %q", clientID)
	}
	return nil
}

// requireAuth guards /api/ except the sign-in routes (publicAPIRoute);
// /healthz and the dashboard stay public so the browser can load the sign-in
// screen. A person signed in through OIDC is held to the role route table and
// needs a recent sign-in for the dangerous routes (humanRouteAdmitted, default
// deny, tiers.go), and each change they make is audited (auditHumanChange).
// A worker token authenticates but is refused 403: workers never use the HTTP API,
// except the read-only GET /api/v1/repos/{repoId}/deploy-auth of a repository
// in the worker's scope (workerReadRoute, workerRepoAllowed). A
// supervisor token is limited to supervisorRoute's allowlist and, on
// repo-scoped routes, to its Repos (see supervisorAdmitted). The principal is
// attached to the request context for handlers (PrincipalFrom, requireHuman).
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && !s.publicAPIRoute(r) {
			// The oidc tier: the release step routes accept only a GitHub
			// Actions OIDC token, never a hub credential.
			if action, ok := releaseStepRoute(r); ok {
				var admitted bool
				r, admitted = s.authenticateOIDC(w, r, action)
				if !admitted {
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			if s.opts.AlertWebhooks != nil {
				if source, ok := alertWebhookSource(r); ok {
					var admitted bool
					r, admitted = s.authenticateAlertWebhook(w, r, source)
					if !admitted {
						return
					}
					next.ServeHTTP(w, r)
					return
				}
			}
			if s.opts.DefectWebhooks != nil {
				if source, ok := defectWebhookSource(r); ok {
					var admitted bool
					r, admitted = s.authenticateDefectWebhook(w, r, source)
					if !admitted {
						return
					}
					next.ServeHTTP(w, r)
					return
				}
			}
			if source, ok := securityIngestSource(r); ok {
				var admitted bool
				r, admitted = s.authenticateSecurityIngest(w, r, source)
				if !admitted {
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			p, err := s.auth.httpPrincipal(r)
			switch {
			case errors.Is(err, errStore):
				writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
				return
			case err != nil:
				// No hub credential matched: only the DevOps ingest route
				// accepts anything else (its own repo's ingest secret).
				if id, ok := devOpsIngestRepo(r); ok {
					var admitted bool
					r, admitted = s.authenticateDevOpsIngest(w, r, id)
					if admitted {
						next.ServeHTTP(w, r)
					}
					return
				}
				writeError(w, http.StatusUnauthorized, "unauthenticated", ErrUnauthenticated.Error())
				return
			case p.Role == RoleWorker && workerReadRoute(r):
				// The one HTTP read a worker may make: its own repository's
				// deploy authorization (repo scope checked here, fail closed).
				r = r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
				if !s.workerRepoAllowed(w, r, p) {
					return
				}
				next.ServeHTTP(w, r)
				return
			case p.Role == RoleWorker:
				if seg, ok := apiSegments(r); ok && (humanOnlyRoute(r.Method, seg) || releaseSteeringRoute(seg)) {
					// A worker reaching for a human-only or release-steering
					// action is audited like a supervisor's attempt.
					hubRepoID := ""
					if len(seg) >= 4 && seg[2] == "repos" {
						hubRepoID = seg[3]
					}
					s.auditDenied(withRequestActor(r, p), hubRepoID, errForbiddenWorker.Error())
				}
				writeError(w, http.StatusForbidden, "forbidden", errForbiddenWorker.Error())
				return
			}
			if !s.checkCookieOrigin(w, r, p) {
				return
			}
			// Attach the principal first so a supervisor denial is audited
			// against it.
			r = withRequestActor(r, p)
			if p.Role == RoleSupervisor && !s.supervisorAdmitted(w, r, p) {
				return
			}
			if p.Role == RoleAdmin && !p.AllowsRepo("") && !s.scopedAdminAdmitted(w, r, p) {
				return
			}
			if p.viaOIDC {
				if !s.humanRouteAdmitted(w, r, p) {
					return
				}
				s.auditHumanChange(next, w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// workerReadRoute reports whether r is the canonical
// GET /api/v1/repos/{repoId}/deploy-auth, the only HTTP route a worker token
// may use.
func workerReadRoute(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	seg, ok := apiSegments(r)
	return ok && len(seg) == 5 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "repos" && seg[4] == "deploy-auth"
}

// workerRepoAllowed checks the {repoId} of a workerReadRoute against the
// worker's repository scope; an unknown repository is refused like an
// unauthorized one (no existence oracle). It writes the refusal and returns
// false when the request must not proceed.
func (s *Server) workerRepoAllowed(w http.ResponseWriter, r *http.Request, p Principal) bool {
	if s.opts.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no hub store is configured")
		return false
	}
	seg, _ := apiSegments(r)
	repo, err := s.opts.Store.GetRepo(r.Context(), seg[3])
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "unavailable", errStore.Error())
		return false
	case p.AllowsRepo(repo.RepoName):
		return true
	}
	writeError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("token is not authorized for repository %q", seg[3]))
	return false
}

// alertWebhookSource reports whether r targets POST /api/v1/alerts/webhook/{source}
// with a canonical path and returns the unescaped {source} segment.
func alertWebhookSource(r *http.Request) (string, bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	seg, ok := apiSegments(r)
	if !ok || len(seg) != 5 || seg[0] != "api" || seg[1] != "v1" || seg[2] != "alerts" || seg[3] != "webhook" {
		return "", false
	}
	return seg[4], true
}

// defectWebhookSource reports whether r targets POST /api/v1/defects/ingest/{source}
// with a canonical path and returns the unescaped {source} segment.
func defectWebhookSource(r *http.Request) (string, bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	seg, ok := apiSegments(r)
	if !ok || len(seg) != 5 || seg[0] != "api" || seg[1] != "v1" || seg[2] != "defects" || seg[3] != "ingest" {
		return "", false
	}
	return seg[4], true
}

// authenticateAlertWebhook applies scoped authentication for
// POST /api/v1/alerts/webhook/{source}; see authenticateWebhookRoute.
func (s *Server) authenticateAlertWebhook(w http.ResponseWriter, r *http.Request, source string) (*http.Request, bool) {
	return s.authenticateWebhookRoute(w, r, source, webhookRoute{
		label: "alert webhook", handler: s.opts.AlertWebhooks, audit: s.auditAlertWebhook,
	})
}

// authenticateDefectWebhook applies scoped authentication for
// POST /api/v1/defects/ingest/{source}; see authenticateWebhookRoute.
func (s *Server) authenticateDefectWebhook(w http.ResponseWriter, r *http.Request, source string) (*http.Request, bool) {
	return s.authenticateWebhookRoute(w, r, source, webhookRoute{
		label: "defect webhook", handler: s.opts.DefectWebhooks, audit: s.auditDefectIngest,
	})
}

// webhookAuthenticator is what a push-webhook route checks credentials with.
type webhookAuthenticator interface {
	// Authenticate reports whether token is source's webhook secret.
	Authenticate(ctx context.Context, source, token string) (bool, error)
	// AllowsSupervisor reports whether a supervisor scoped by allowsRepo may
	// post to source.
	AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error)
}

// webhookRoute is one push-webhook route's authentication wiring.
type webhookRoute struct {
	// label names the route in messages ("alert webhook").
	label   string
	handler webhookAuthenticator
	audit   func(r *http.Request, source, outcome, reason string, detail any)
}

// authenticateWebhookRoute applies scoped authentication for one push
// webhook route. Regular hub credentials are resolved first: an
// all-repository admin token is allowed, a repository-scoped admin or
// supervisor token is allowed when its scope AllowsSupervisor accepts the
// source, and RoleWorker is refused 403. If no regular principal matched and a Bearer token is
// present, the route's handler Authenticate is checked strictly for this
// route and source. Webhook secrets are never consulted by httpPrincipal or
// grpcPrincipal.
func (s *Server) authenticateWebhookRoute(w http.ResponseWriter, r *http.Request, source string, wr webhookRoute) (*http.Request, bool) {
	p, err := s.auth.httpPrincipal(r)
	switch {
	case errors.Is(err, errStore):
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return r, false
	case err == nil:
		// A browser attaches the session cookie to a cross-site POST on its
		// own, so a cookie principal here needs the same Origin as any other
		// cookie-authenticated change, before the handler or an audit row.
		if !s.checkCookieOrigin(w, r, p) {
			return r, false
		}
		r = withRequestActor(r, p)
		switch p.Role {
		case RoleAdmin, RoleSupervisor:
			if p.AllowsRepo("") && p.Role == RoleAdmin {
				// An all-repo admin passes before the source lookup, so an
				// unknown source still reaches the handler as before.
				return r, true
			}
			allowed, aerr := wr.handler.AllowsSupervisor(r.Context(), source, p.AllowsRepo)
			if aerr != nil {
				s.log.Warn(wr.label+" authorization failed", "source", source, "role", p.Role, "err", aerr)
				wr.audit(r, source, AuditFailed, p.Role+" authorization error", nil)
				writeError(w, http.StatusServiceUnavailable, "unavailable", wr.label+" authorization unavailable")
				return r, false
			}
			if !allowed {
				msg := fmt.Sprintf("%s token is not authorized for %s %q", p.Role, wr.label, security.SafeIdentifier(source, 128))
				wr.audit(r, source, AuditDenied, msg, nil)
				writeError(w, http.StatusForbidden, "forbidden", msg)
				return r, false
			}
			return r, true
		case RoleWorker:
			wr.audit(r, source, AuditDenied, errForbiddenWorker.Error(), nil)
			writeError(w, http.StatusForbidden, "forbidden", errForbiddenWorker.Error())
			return r, false
		default:
			msg := forbiddenRoleMessage(p.Role)
			wr.audit(r, source, AuditDenied, msg, nil)
			writeError(w, http.StatusForbidden, codeForbiddenRole, msg)
			return r, false
		}
	}

	if tok, ok := bearer(r.Header.Get("Authorization")); ok && tok != "" {
		matched, aerr := wr.handler.Authenticate(r.Context(), source, tok)
		if aerr != nil {
			s.log.Warn(wr.label+" authentication failed", "source", source, "err", aerr)
			wr.audit(r, source, AuditFailed, "webhook authentication error", nil)
			writeError(w, http.StatusServiceUnavailable, "unavailable", wr.label+" authentication unavailable")
			return r, false
		}
		if matched {
			wp := Principal{Role: RoleWebhook, Name: "webhook:" + source}
			return r.WithContext(context.WithValue(r.Context(), principalKey{}, wp)), true
		}
	}

	wr.audit(r, source, AuditDenied, ErrUnauthenticated.Error(), nil)
	writeError(w, http.StatusUnauthorized, "unauthenticated", ErrUnauthenticated.Error())
	return r, false
}

// securityIngestSource reports whether r targets POST /api/v1/security/ingest/{source}
// with a canonical path and returns the unescaped {source} segment.
func securityIngestSource(r *http.Request) (string, bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	seg, ok := apiSegments(r)
	if !ok || len(seg) != 5 || seg[0] != "api" || seg[1] != "v1" || seg[2] != "security" || seg[3] != "ingest" {
		return "", false
	}
	return seg[4], true
}

// authenticateSecurityIngest applies scoped authentication for
// POST /api/v1/security/ingest/{source}. With configured security webhooks it
// is authenticateWebhookRoute: an all-repository admin passes, a
// repository-scoped admin or supervisor passes when its scope AllowsSupervisor
// accepts the source, a worker gets 403, and only then is a Bearer token
// checked as the source's webhook secret. Without them the route admits hub
// credentials only (no webhook secret exists): an all-repository admin, and a
// repository-scoped admin or supervisor whose scope handleSecurityIngest then
// checks against the target repository. Webhook secrets are never consulted
// by httpPrincipal or grpcPrincipal.
func (s *Server) authenticateSecurityIngest(w http.ResponseWriter, r *http.Request, source string) (*http.Request, bool) {
	audit := func(r *http.Request, source, outcome, reason string, detail any) {
		// source is the caller's path text until a configured webhook
		// matches it, so the row carries it through SafeIdentifier.
		s.auditSecurityIngest(r, "", security.SafeIdentifier(source, 128), outcome, reason, detail)
	}
	if s.opts.SecurityWebhooks != nil {
		return s.authenticateWebhookRoute(w, r, source, webhookRoute{
			label: "security ingest webhook", handler: s.opts.SecurityWebhooks, audit: audit,
		})
	}
	p, err := s.auth.httpPrincipal(r)
	switch {
	case errors.Is(err, errStore):
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return r, false
	case err != nil:
		audit(r, source, AuditDenied, ErrUnauthenticated.Error(), nil)
		writeError(w, http.StatusUnauthorized, "unauthenticated", ErrUnauthenticated.Error())
		return r, false
	}
	// A browser attaches the session cookie to a cross-site POST on its own,
	// so a cookie principal needs an allowed Origin here too, as on the
	// configured-webhook branch, before the handler or an audit row.
	if !s.checkCookieOrigin(w, r, p) {
		return r, false
	}
	r = withRequestActor(r, p)
	switch p.Role {
	case RoleAdmin, RoleSupervisor:
		return r, true
	case RoleWorker:
		audit(r, source, AuditDenied, errForbiddenWorker.Error(), nil)
		writeError(w, http.StatusForbidden, "forbidden", errForbiddenWorker.Error())
		return r, false
	default:
		msg := forbiddenRoleMessage(p.Role)
		audit(r, source, AuditDenied, msg, nil)
		writeError(w, http.StatusForbidden, codeForbiddenRole, msg)
		return r, false
	}
}

// requireHuman is the reusable guard for human-only endpoints (token admin,
// client forget, approval decisions, release-train open and holds, deploy-auth
// grant and revoke). It
// reports whether the request may proceed; otherwise it has written a 403
// (and audited the denial when the caller is a supervisor). A RoleAdmin
// principal, or a viewer or operator signed in through OIDC, is human; which
// routes a viewer or operator reaches is decided before any handler
// (humanRouteAdmitted). A request with no principal fails closed. Handlers of
// human-only routes call it first.
func (s *Server) requireHuman(w http.ResponseWriter, r *http.Request) bool {
	p, ok := PrincipalFrom(r.Context())
	if ok && p.human() {
		return true
	}
	if ok && p.Role == RoleSupervisor {
		s.auditDenied(r, "", errForbiddenSupervisor.Error())
	}
	writeError(w, http.StatusForbidden, "forbidden", errForbiddenSupervisor.Error())
	return false
}

// auditDenied records a refused supervisor request (or a worker's on a
// human-only route) in hub_action_audit. The request is already refused, so
// the write is best effort: a failure is logged, never turned into a
// different response.
func (s *Server) auditDenied(r *http.Request, hubRepoID, reason string) {
	if s.opts.Store == nil {
		return
	}
	err := s.audit(r.Context(), AuditEvent{
		Repo: s.auditRequestRepo(r, hubRepoID), Action: "api.request", Target: s.auditRequestTarget(r),
		Outcome: AuditDenied, Reason: reason,
	})
	if err != nil {
		s.log.Warn("audit of a denied supervisor request failed", "err", err)
	}
}

// apiSegments splits r's escaped path into the segments http.ServeMux
// matches on, then unescapes each one individually, so an encoded slash
// inside a repo id (org%2Frepo) stays inside its segment and can never shift
// the positions this policy reads. It reports false (fail closed) for a path
// that is not canonical (empty, dot, trailing or double slashes) or whose
// segment does not unescape.
func apiSegments(r *http.Request) ([]string, bool) {
	esc := r.URL.EscapedPath()
	if !strings.HasPrefix(esc, "/") || path.Clean(esc) != esc {
		return nil, false
	}
	seg := strings.Split(esc[1:], "/")
	for i, raw := range seg {
		un, err := url.PathUnescape(raw)
		if err != nil || un == "" || un == "." || un == ".." {
			return nil, false
		}
		seg[i] = un
	}
	return seg, true
}

// humanOnlyRoute reports whether the method and path segments (api v1 <area>
// ...) are reserved for a human admin: token admin, client forget, approval
// decisions, release-train open/holds, release-owner take/return,
// release run cancel/confirm, defects/resume, epic acceptance waivers
// and deploy-auth grants and revocations.
func humanOnlyRoute(method string, seg []string) bool {
	if len(seg) < 3 || seg[0] != "api" || seg[1] != "v1" {
		return false
	}
	switch seg[2] {
	case "tokens", "sessions":
		return true
	case "clients":
		return method == http.MethodDelete
	case "approvals":
		return len(seg) >= 5 && seg[4] == "decide"
	case "repos":
		if len(seg) >= 6 && seg[4] == "release-train" && (seg[5] == "open" || seg[5] == "holds") {
			return true
		}
		if len(seg) >= 7 && seg[4] == "release-plans" && seg[6] == "promote" {
			return true
		}
		if len(seg) >= 7 && seg[4] == "release-qualifications" && seg[6] == "waive" {
			return true
		}
		if len(seg) >= 7 && seg[4] == "epics" && seg[6] == "acceptance" {
			return true
		}
		if len(seg) == 5 && seg[4] == "release-owner" && method != http.MethodGet {
			return true
		}
		if len(seg) >= 6 && seg[4] == "security" && seg[5] == "rotate" {
			return true
		}
		// A manual Tier 1 incident remediation runs a playbook on a runner.
		if len(seg) == 7 && seg[4] == "incidents" && seg[6] == "remediate" {
			return true
		}
		// Cancel and step confirmation of a release run (resume is scoped for
		// supervisors in handleReleaseRunResume).
		if len(seg) == 7 && seg[4] == "release-runs" && seg[6] == "cancel" {
			return true
		}
		if len(seg) >= 9 && seg[4] == "release-runs" && seg[6] == "steps" && seg[8] == "confirm" {
			return true
		}
		// Blanket deploy authorization is granted and revoked only by a
		// person; reading it is not human-only.
		if len(seg) >= 5 && seg[4] == "deploy-auth" && method != http.MethodGet && method != http.MethodHead {
			return true
		}
		// A storm pause or failed-rollback halt is lifted only by a person.
		return method == http.MethodPost && len(seg) == 6 && seg[4] == "defects" && seg[5] == "resume"
	}
	return false
}

// releaseSteeringRoute reports whether path segments match a supervisor-scoped
// release-run steering route (/resume or /rerun-failed-jobs). Worker attempts
// on these routes are audited as denied api.request rows like human-only routes.
func releaseSteeringRoute(seg []string) bool {
	return len(seg) == 7 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "repos" &&
		seg[4] == "release-runs" && (seg[6] == "resume" || seg[6] == "rerun-failed-jobs")
}

// supervisorRoute reports whether the path segments are on the supervisor
// allowlist, and returns the path's repo scope: the hub repo id from
// /repos/{repoId}/..., the client id from /clients/{clientId}/..., the lease
// id from /leases/{leaseId}/..., or none of them for a collection.
func supervisorRoute(seg []string) (ok bool, hubRepoID, clientID, leaseID string) {
	if len(seg) < 3 || seg[0] != "api" || seg[1] != "v1" {
		return false, "", "", ""
	}
	switch seg[2] {
	case "repos":
		if len(seg) == 3 {
			return true, "", "", ""
		}
		if len(seg) >= 5 {
			switch seg[4] {
			case "drains", "beads", "prs", "release-train", "release-plans", "release-qualifications", "release-promotions", "release-owner", "release-runs", "deploy", "deploy-auth", "defects", "soaks", "rollback", "devops", "security", "vault", "incidents", "watcher":
				return true, seg[3], "", ""
			}
		}
		return false, "", "", ""
	case "clients":
		if len(seg) >= 4 {
			return true, "", seg[3], ""
		}
		return true, "", "", ""
	case "supervisors":
		// The heartbeat, and the list (GET; handleSupervisors filters it to
		// the supervisors the token's scope covers).
		return len(seg) == 3 || (len(seg) == 4 && seg[3] == "heartbeat"), "", "", ""
	case "leases":
		if len(seg) >= 4 {
			return true, "", "", seg[3]
		}
		return true, "", "", ""
	case "approvals", "audit":
		return true, "", "", ""
	case "watcher":
		// The connected runners list (GET; handleWatcherRunners filters it
		// to the repositories the token's scope covers).
		return len(seg) == 4 && seg[3] == "runners", "", "", ""
	case "release-prs":
		return len(seg) == 3, "", "", ""
	}
	return false, "", "", ""
}

// supervisorAdmitted applies the supervisor-token policy to an HTTP request:
// human-only routes and anything off the allowlist are 403, and a token with
// a named repo scope is held to it (fail closed: an unknown repo or client
// is refused). A collection read that names no repository (the leases,
// approvals, audit and supervisors lists) passes to its handler, which
// filters the rows to the token's repositories, so the supervisor's own token
// sees every repository it covers and nothing else. It writes the response
// and returns false when the request must not proceed.
func (s *Server) supervisorAdmitted(w http.ResponseWriter, r *http.Request, p Principal) bool {
	var auditRepo string // the repo the path names, when it names one
	deny := func(msg string) bool {
		s.auditDenied(r, auditRepo, msg)
		writeError(w, http.StatusForbidden, "forbidden", msg)
		return false
	}
	seg, canonical := apiSegments(r)
	if canonical && len(seg) >= 4 && seg[2] == "repos" {
		auditRepo = seg[3]
	}
	if !canonical || humanOnlyRoute(r.Method, seg) {
		return deny(errForbiddenSupervisor.Error())
	}
	ok, hubRepoID, clientID, leaseID := supervisorRoute(seg)
	if !ok {
		return deny(errForbiddenSupervisor.Error())
	}
	if p.AllowsRepo("") { // wildcard scope: nothing to narrow
		return true
	}
	switch {
	case hubRepoID != "":
		return s.supervisorRepoAllowed(w, r, p, hubRepoID)
	case leaseID != "":
		// An item route is scoped by the lease's own repo, never by the
		// caller-supplied ?hub_repo_id=. A foreign lease answers exactly
		// like an unknown one: the refusal names the lease id only.
		if s.opts.Store == nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "no hub store is configured")
			return false
		}
		l, err := s.opts.Store.GetLease(r.Context(), leaseID)
		if err != nil && !errors.Is(err, hubstore.ErrLeaseNotFound) {
			writeError(w, http.StatusServiceUnavailable, "unavailable", errStore.Error())
			return false
		}
		if err == nil {
			auditRepo = l.HubRepoID
			repo, err := s.opts.Store.GetRepo(r.Context(), l.HubRepoID)
			switch {
			case err != nil && !errors.Is(err, hubstore.ErrNotFound):
				writeError(w, http.StatusServiceUnavailable, "unavailable", errStore.Error())
				return false
			case err == nil && p.AllowsRepo(repo.RepoName):
				return true
			}
		}
		return deny(fmt.Sprintf("token is not authorized for lease %q", leaseID))
	case seg[2] == "release-prs":
		// Named by ?repo=: an unauthorized repo is refused here; omitted, the
		// handler narrows the rows to the token's repositories.
		if id := r.URL.Query().Get("repo"); id != "" {
			return s.supervisorRepoAllowed(w, r, p, id)
		}
		return true
	case seg[2] == "approvals" && len(seg) > 3:
		// No repo to resolve for an approval item: fail closed.
		return deny("a repository-scoped token cannot address an individual approval")
	case clientID != "":
		name, err := s.reg.RepoName(clientID)
		if err != nil || !p.AllowsRepo(name) {
			return deny(fmt.Sprintf("token is not authorized for the repository of client %q", clientID))
		}
		return true
	case seg[2] == "watcher":
		// GET /watcher/runners: a collection whose handler answers only the
		// runners of the token's repositories.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return deny(errForbiddenSupervisor.Error())
		}
		return true
	case seg[2] == "supervisors":
		// The heartbeat (scoped by credential in its handler) or the list,
		// which handleSupervisors filters to the supervisors p covers;
		// supervisorRoute admits no other path.
		if len(seg) == 3 && r.Method != http.MethodGet && r.Method != http.MethodHead {
			return deny(errForbiddenSupervisor.Error())
		}
		return true
	case len(seg) == 3 && r.Method == http.MethodGet && (seg[2] == "repos" || seg[2] == "clients"):
		// Discovery: the handler filters the list to p's repositories
		// (handleHubRepoList, handleClients).
		return true
	}
	// The leases, approvals and audit collections: a named ?hub_repo_id=
	// outside p's scope is refused; without one, the handler answers for
	// every repository p covers (handleLeaseList, handleApprovalList and
	// scopedAudit filter the rows).
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if len(seg) != 3 || !read || (seg[2] != "leases" && seg[2] != "approvals" && seg[2] != "audit") {
		return deny(errForbiddenSupervisor.Error())
	}
	if id := r.URL.Query().Get("hub_repo_id"); id != "" {
		return s.supervisorRepoAllowed(w, r, p, id)
	}
	return true
}

// errScopedTokenAdmin refuses token administration to an admin token that
// does not cover every repository.
const errScopedTokenAdmin = "token administration needs a token for all repositories"

// scopedAdminAdmitted applies the repository scope of an admin token that
// does not cover every repository (all-repo admins never reach it). Routes
// under a target repository, client, lease or supervisor are classified
// by a path prefix of at least the target's segment count, so
// sub-routes inherit the target's scope check; every other route is matched
// by exact method and segment count. A route with no rule here is refused
// 403 (default deny), so a route added later fails closed
// instead of leaking. Collection reads pass to handlers that filter by the
// token's scope. It writes the response and returns false when the request
// must not proceed.
func (s *Server) scopedAdminAdmitted(w http.ResponseWriter, r *http.Request, p Principal) bool {
	var auditRepo string
	deny := func(msg string) bool {
		s.auditDenied(r, auditRepo, msg)
		writeError(w, http.StatusForbidden, "forbidden", msg)
		return false
	}
	const notAuthorized = "admin token is not authorized for this route"
	seg, ok := apiSegments(r)
	if !ok || len(seg) < 3 || seg[0] != "api" || seg[1] != "v1" {
		return deny(notAuthorized)
	}
	n, get, post := len(seg), r.Method == http.MethodGet, r.Method == http.MethodPost
	switch seg[2] {
	case "hub":
		if get && n == 3 {
			return true
		}
	case "repos":
		switch {
		case get && n == 3:
			return true // handleHubRepoList filters
		case n >= 5:
			auditRepo = seg[3]
			return s.supervisorRepoAllowed(w, r, p, seg[3])
		}
	case "clients":
		switch {
		case get && n == 3:
			return true // handleClients filters
		case n >= 4:
			name, err := s.reg.RepoName(seg[3])
			if err != nil || !p.AllowsRepo(name) {
				return deny(fmt.Sprintf("token is not authorized for the repository of client %q", seg[3]))
			}
			return true
		}
	case "leases":
		switch {
		case get && n == 3:
			return true // handleLeaseList filters
		case n >= 4:
			if s.opts.Store == nil {
				writeError(w, http.StatusServiceUnavailable, "unavailable", "no hub store is configured")
				return false
			}
			// A foreign lease answers exactly like an unknown one: the
			// refusal names the lease id, never its repository.
			l, err := s.opts.Store.GetLease(r.Context(), seg[3])
			switch {
			case errors.Is(err, hubstore.ErrLeaseNotFound):
				return deny(fmt.Sprintf("token is not authorized for lease %q", seg[3]))
			case err != nil:
				writeError(w, http.StatusServiceUnavailable, "unavailable", errStore.Error())
				return false
			}
			auditRepo = l.HubRepoID
			repo, err := s.opts.Store.GetRepo(r.Context(), l.HubRepoID)
			switch {
			case err != nil && !errors.Is(err, hubstore.ErrNotFound):
				writeError(w, http.StatusServiceUnavailable, "unavailable", errStore.Error())
				return false
			case err == nil && p.AllowsRepo(repo.RepoName):
				return true
			}
			return deny(fmt.Sprintf("token is not authorized for lease %q", seg[3]))
		}
	case "supervisors":
		switch {
		case post && n == 4 && seg[3] == "heartbeat":
			return true // handleSupervisorHeartbeat admits by credential scope
		case get && n == 3:
			return true // handleSupervisors filters
		case n >= 4:
			if s.supervisorCovered(p, seg[3]) {
				return true
			}
			return deny(supervisorRefusal(seg[3]))
		}
	case "watcher":
		if get && n == 4 && seg[3] == "runners" {
			return true // handleWatcherRunners filters
		}
	case "approvals":
		switch {
		case get && n == 3:
			return true // handleApprovalList filters
		case post && n == 5 && seg[4] == "decide":
			return true // handleApprovalDecide checks the card's repository
		}
	case "release-prs", "audit", "events":
		if get && n == 3 {
			return true // the handler filters by the token's repositories
		}
	case "tokens":
		return deny(errScopedTokenAdmin)
	}
	return deny(notAuthorized)
}

// supervisorRepoAllowed checks hubRepoID's owner/repo name against p's scope.
func (s *Server) supervisorRepoAllowed(w http.ResponseWriter, r *http.Request, p Principal, hubRepoID string) bool {
	if s.opts.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no hub store is configured")
		return false
	}
	repo, err := s.opts.Store.GetRepo(r.Context(), hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		// Indistinguishable from an unauthorized repo: no existence oracle.
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "unavailable", errStore.Error())
		return false
	case p.AllowsRepo(repo.RepoName):
		return true
	}
	msg := fmt.Sprintf("token is not authorized for repository %q", security.SafeIdentifier(hubRepoID, 128))
	s.auditDenied(r, hubRepoID, msg)
	writeError(w, http.StatusForbidden, "forbidden", msg)
	return false
}

// signInAuditTimeout bounds the audit write of a browser sign-in (admin
// token or OIDC), fallback audit writes, and the revocation of an OIDC
// session whose audit write failed. signInStoreTimeout bounds OIDC session
// store reads, writes and revocations so a store that drops packets cannot
// hang OIDC sign-in or session checks. Variables so tests can shorten them.
var (
	signInAuditTimeout = 3 * time.Second
	signInStoreTimeout = 3 * time.Second
)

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
	// Every browser sign-in with the admin token is audited; without a store
	// there is no audit trail to write to. The admin token is the fallback
	// when everything else is down, so a failed audit write (a database
	// outage) is logged and the sign-in proceeds.
	if s.opts.Store != nil {
		dash := Principal{Role: RoleAdmin, Repos: []string{repoAny}, Name: ActorDashboard, viaFile: true, viaCookie: true}
		// A store that drops packets would otherwise hang the fallback.
		actx, cancel := context.WithTimeout(context.WithoutCancel(withRequestActor(r, dash).Context()), signInAuditTimeout)
		err := s.audit(actx, AuditEvent{
			Action: actionSignIn, Target: ActorDashboard, Outcome: AuditOK, Detail: map[string]any{"method": "token"},
		})
		cancel()
		if err != nil {
			s.log.Error("admin-token sign-in allowed but its audit row was not written",
				"actor", ActorDashboard, "action", actionSignIn, "remote", r.RemoteAddr, "err", err)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: string(s.auth.session), Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: s.secureCookies(r),
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleSessionDelete signs the browser out: it revokes the OIDC session its
// cookie names, if any, and clears both session cookies. Like any other
// change made with a session cookie, it needs an allowed Origin.
func (s *Server) handleSessionDelete(w http.ResponseWriter, r *http.Request) {
	if !s.auth.disabled && hasSessionCookie(r) &&
		!s.checkCookieOrigin(w, r, Principal{viaCookie: true}) {
		return
	}
	s.revokeCookieSessions(r)
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: s.secureCookies(r),
	})
	if _, err := r.Cookie(SecureSessionCookie); err == nil {
		http.SetCookie(w, &http.Cookie{
			Name: SecureSessionCookie, Value: "", Path: "/", MaxAge: -1,
			HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: true,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

// hasSessionCookie reports whether r carries a browser session cookie.
func hasSessionCookie(r *http.Request) bool {
	for _, name := range []string{SessionCookie, SecureSessionCookie} {
		if _, err := r.Cookie(name); err == nil {
			return true
		}
	}
	return false
}
