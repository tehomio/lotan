package hubserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/hubstore"
)

// rawTokenBytes is the entropy of a minted bearer token (64 hex characters).
const rawTokenBytes = 32

// maxAuthConfigBytes bounds how much of an --auth-config file is read.
const maxAuthConfigBytes = 1 << 20

// ErrInvalidToken wraps a rejected token-mint request (bad name, role or
// repository scope).
var ErrInvalidToken = errors.New("invalid token request")

// NewRawToken returns a fresh bearer secret: 32 crypto/rand bytes as 64
// lowercase hex characters.
func NewRawToken() (string, error) {
	var b [rawTokenBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// NormalizeRepos validates a repository scope: ["*"] or a non-empty list of
// "owner/repo" names. Duplicates are dropped; the wildcard cannot be mixed
// with names.
func NormalizeRepos(repos []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	wildcard := false
	for _, r := range repos {
		r = strings.TrimSpace(r)
		switch {
		case r == "":
			continue
		case r == repoAny:
			wildcard = true
		case !validRepoName(r):
			return nil, fmt.Errorf("repository %q must be owner/repo or *", r)
		}
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	switch {
	case len(out) == 0:
		return nil, errors.New("at least one repository (owner/repo, or *) is required")
	case wildcard && len(out) > 1:
		return nil, errors.New(`"*" cannot be combined with other repositories`)
	}
	return out, nil
}

func validRepoName(s string) bool {
	owner, repo, ok := strings.Cut(s, "/")
	return ok && owner != "" && repo != "" && !strings.ContainsAny(s[len(owner)+1:], "/") &&
		!strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f || r == '*' })
}

// MintToken creates a source="db" token named name with the given role and
// repository scope. Only the SHA-256 of the returned raw secret is stored;
// the caller shows raw once and discards it. An empty role means worker; an
// admin token with no repos defaults to ["*"]. A supervisor token must name
// its repository scope explicitly (owner/repo list, or "*").
func MintToken(ctx context.Context, st hubstore.Store, name, role string, repos []string, now time.Time) (raw string, tok hubstore.Token, err error) {
	name = strings.TrimSpace(name)
	switch role {
	case "":
		role = hubstore.RoleWorker
	case hubstore.RoleWorker, hubstore.RoleAdmin, hubstore.RoleSupervisor:
	default:
		return "", hubstore.Token{}, fmt.Errorf("%w: role must be %q, %q or %q", ErrInvalidToken, hubstore.RoleWorker, hubstore.RoleSupervisor, hubstore.RoleAdmin)
	}
	if name == "" {
		return "", hubstore.Token{}, fmt.Errorf("%w: token name is required", ErrInvalidToken)
	}
	if hasInvisibleRunes(name) {
		return "", hubstore.Token{}, fmt.Errorf("%w: token name %q contains control or invisible characters", ErrInvalidToken, name)
	}
	if IsReservedActorName(name) {
		return "", hubstore.Token{}, fmt.Errorf("%w: token name %q is reserved", ErrInvalidToken, name)
	}
	if role == hubstore.RoleAdmin && len(repos) == 0 {
		repos = []string{repoAny}
	}
	if repos, err = NormalizeRepos(repos); err != nil {
		return "", hubstore.Token{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	if raw, err = NewRawToken(); err != nil {
		return "", hubstore.Token{}, err
	}
	tok, err = st.CreateToken(ctx, hubstore.NewToken{
		Name: name, TokenHash: hubstore.HashToken(raw), Role: role, Repos: repos, Now: now,
	})
	if err != nil {
		return "", hubstore.Token{}, err
	}
	return raw, tok, nil
}

// authConfigFile is the TOML --auth-config document.
type authConfigFile struct {
	Workers []authConfigWorker `toml:"workers"`
}

type authConfigWorker struct {
	Name      string   `toml:"name"`
	Repos     []string `toml:"repos"`
	TokenHash string   `toml:"token_hash"`
	TokenEnv  string   `toml:"token_env"`
	// Role is "worker" (the default) or "supervisor"; admin tokens are never
	// declared in the config.
	Role string `toml:"role"`
}

// LoadAuthConfig parses the --auth-config TOML file at path into declarative
// worker and supervisor tokens. getenv resolves token_env (nil means
// os.Getenv). Each [[workers]] entry needs a name, repos, an optional role
// ("worker", the default, or "supervisor") and exactly one of token_hash (a
// pre-hashed lowercase hex SHA-256) or token_env (the name of an environment
// variable holding the raw secret, hashed in memory).
//
// Unlike a token file, the config may be a symlink and need not be private:
// Kubernetes/k3s mount Secrets as read-only root-owned symlink trees
// (..data/).
func LoadAuthConfig(path string, getenv func(string) string) ([]hubstore.ConfigToken, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	f, err := os.Open(path) //nolint:gosec // operator-chosen --auth-config; symlinks are intended
	if err != nil {
		return nil, fmt.Errorf("auth config: %w", err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat() // follows the symlink
	if err != nil {
		return nil, fmt.Errorf("auth config %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("auth config %s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxAuthConfigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("auth config %s: %w", path, err)
	}
	if len(b) > maxAuthConfigBytes {
		return nil, fmt.Errorf("auth config %s: larger than %d bytes", path, maxAuthConfigBytes)
	}
	var doc authConfigFile
	md, err := toml.Decode(string(b), &doc)
	if err != nil {
		return nil, fmt.Errorf("auth config %s: %w", path, err)
	}
	if un := md.Undecoded(); len(un) > 0 {
		return nil, fmt.Errorf("auth config %s: unknown key %s", path, un[0])
	}
	out := make([]hubstore.ConfigToken, 0, len(doc.Workers))
	names := map[string]bool{}
	for i, w := range doc.Workers {
		label := fmt.Sprintf("auth config %s: workers[%d]", path, i)
		w.Name = strings.TrimSpace(w.Name)
		if w.Name == "" {
			return nil, fmt.Errorf("%s: name is required", label)
		}
		if hasInvisibleRunes(w.Name) {
			return nil, fmt.Errorf("%s: name %q contains control or invisible characters", label, w.Name)
		}
		if IsReservedActorName(w.Name) {
			return nil, fmt.Errorf("%s: name %q is reserved", label, w.Name)
		}
		label = fmt.Sprintf("auth config %s: worker %q", path, w.Name)
		if names[w.Name] {
			return nil, fmt.Errorf("%s: duplicate name", label)
		}
		names[w.Name] = true
		role := strings.TrimSpace(w.Role)
		switch role {
		case "":
			role = hubstore.RoleWorker
		case hubstore.RoleWorker, hubstore.RoleSupervisor:
		default:
			return nil, fmt.Errorf("%s: role must be %q or %q", label, hubstore.RoleWorker, hubstore.RoleSupervisor)
		}
		repos, err := NormalizeRepos(w.Repos)
		if err != nil {
			return nil, fmt.Errorf("%s: repos: %w", label, err)
		}
		var hash string
		switch {
		case (w.TokenHash == "") == (w.TokenEnv == ""):
			return nil, fmt.Errorf("%s: exactly one of token_hash or token_env is required", label)
		case w.TokenHash != "":
			hash = strings.ToLower(strings.TrimSpace(w.TokenHash))
			if len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
				return nil, fmt.Errorf("%s: token_hash must be a hex SHA-256 (64 characters)", label)
			}
		default:
			raw := strings.TrimSpace(getenv(w.TokenEnv))
			if len(raw) < MinTokenLength {
				return nil, fmt.Errorf("%s: environment variable %s must hold a secret of at least %d characters", label, w.TokenEnv, MinTokenLength)
			}
			hash = hubstore.HashToken(raw)
		}
		out = append(out, hubstore.ConfigToken{Name: w.Name, TokenHash: hash, Role: role, Repos: repos})
	}
	return out, nil
}

// SyncAuthConfig reconciles the hub store's source="config" tokens with the
// --auth-config file at path (see LoadAuthConfig): declared workers are
// upserted, config tokens no longer declared are revoked, and source="db"
// tokens are never touched. It is idempotent and returns the number of
// declared workers. An empty path is a no-op that declares nothing, so config
// tokens from an earlier run are revoked.
func SyncAuthConfig(ctx context.Context, st hubstore.Store, path string, getenv func(string) string, now time.Time) (int, error) {
	var declared []hubstore.ConfigToken
	if path != "" {
		var err error
		if declared, err = LoadAuthConfig(path, getenv); err != nil {
			return 0, err
		}
	}
	if err := st.SyncConfigTokens(ctx, declared, now); err != nil {
		return 0, fmt.Errorf("auth config: %w", err)
	}
	return len(declared), nil
}

// tokenView is the JSON shape of a token: never the secret or its hash.
type tokenView struct {
	TokenID    string     `json:"tokenId"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	Repos      []string   `json:"repos"`
	Source     string     `json:"source"`
	CreatedAt  time.Time  `json:"createdAt"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

func viewOf(t hubstore.Token) tokenView {
	repos := t.Repos
	if repos == nil {
		repos = []string{}
	}
	return tokenView{TokenID: t.TokenID, Name: t.Name, Role: t.Role, Repos: repos, Source: t.Source,
		CreatedAt: t.CreatedAt, RevokedAt: t.RevokedAt, LastUsedAt: t.LastUsedAt}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// tokenStore returns the store, or writes 503 when none is configured.
func (s *Server) tokenStore(w http.ResponseWriter) hubstore.Store {
	if s.opts.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no hub store is configured")
		return nil
	}
	return s.opts.Store
}

// requireTokenAdmin is requireHuman for token administration, which further
// needs an admin token that covers every repository: a repository-scoped
// admin could otherwise mint itself a wildcard token. It writes the 403
// (audited) and returns false when the request must not proceed.
func (s *Server) requireTokenAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !s.requireHuman(w, r) {
		return false
	}
	if p, _ := PrincipalFrom(r.Context()); !p.AllowsRepo("") {
		s.auditDenied(r, "", errScopedTokenAdmin)
		writeError(w, http.StatusForbidden, "forbidden", errScopedTokenAdmin)
		return false
	}
	return true
}

// handleTokenList serves GET /api/v1/tokens (revoked tokens included).
func (s *Server) handleTokenList(w http.ResponseWriter, r *http.Request) {
	if !s.requireTokenAdmin(w, r) {
		return
	}
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	toks, err := st.ListTokens(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	views := make([]tokenView, 0, len(toks))
	for _, t := range toks {
		views = append(views, viewOf(t))
	}
	writeJSON(w, http.StatusOK, struct {
		Tokens []tokenView `json:"tokens"`
	}{views})
}

// handleTokenMint serves POST /api/v1/tokens {"name","repos","role"?}. The
// response carries the raw secret exactly once. Every attempt is audited
// (token.mint), never with the secret.
func (s *Server) handleTokenMint(w http.ResponseWriter, r *http.Request) {
	if !s.requireTokenAdmin(w, r) {
		return
	}
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	var body struct {
		Name  string   `json:"name"`
		Repos []string `json:"repos"`
		Role  string   `json:"role"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", `body must be {"name":"...","repos":["owner/repo"],"role":"worker|supervisor|admin"}`)
		return
	}
	ev := AuditEvent{Action: actionTokenMint, Target: strings.TrimSpace(body.Name), Detail: map[string]any{"role": body.Role, "repos": body.Repos}}
	raw, tok, err := MintToken(r.Context(), st, body.Name, body.Role, body.Repos, s.auth.now())
	switch {
	case errors.Is(err, hubstore.ErrTokenExists):
		s.fail(w, r, ev, http.StatusConflict, "token-exists", err.Error())
		return
	case errors.Is(err, ErrInvalidToken):
		s.fail(w, r, ev, http.StatusBadRequest, "bad-request", err.Error())
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	ev.Outcome, ev.Detail = AuditOK, map[string]any{"tokenId": tok.TokenID, "role": tok.Role, "repos": tok.Repos}
	// The token exists and its secret is shown only now: a failed audit
	// write is logged, never turned into a lost secret.
	s.auditBestEffort(r, ev)
	writeJSON(w, http.StatusCreated, struct {
		tokenView
		Token string `json:"token"`
	}{viewOf(tok), raw})
}

// handleTokenRevoke serves DELETE /api/v1/tokens/{tokenId}, audited as
// token.revoke.
func (s *Server) handleTokenRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.requireTokenAdmin(w, r) {
		return
	}
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	ev := AuditEvent{Action: actionTokenRevoke, Target: r.PathValue("tokenId")}
	err := st.RevokeToken(r.Context(), r.PathValue("tokenId"), s.auth.now())
	switch {
	case errors.Is(err, hubstore.ErrTokenNotFound):
		s.fail(w, r, ev, http.StatusNotFound, "token-not-found", err.Error())
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
	default:
		ev.Outcome = AuditOK
		s.auditBestEffort(r, ev)
		w.WriteHeader(http.StatusNoContent)
	}
}
