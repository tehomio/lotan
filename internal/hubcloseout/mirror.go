package hubcloseout

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/term"
)

// mirrorRemote is the remote every mirror names its upstream.
const mirrorRemote = "origin"

// mirrorFetchRefspec lands the upstream's branches under origin/*, so the
// bare mirror answers the same `origin/<branch>` refs the closeout gate asks
// of a standalone checkout.
const mirrorFetchRefspec = "+refs/heads/*:refs/remotes/origin/*"

// credentialEnv is the ambient credential variables a mirror's git (and the
// GitHub credential helper behind it) may read, besides config.GitEnv's
// scrubbed baseline. Nothing else of the server's environment reaches git.
var credentialEnv = []string{"GH_TOKEN", "GITHUB_TOKEN", "SSH_AUTH_SOCK", "GIT_SSH_COMMAND"}

// tokenEnv is the ambient variables that are dropped, not forwarded, when the
// mirror authenticates with its own TokenFunc.
var tokenEnv = map[string]bool{"GH_TOKEN": true, "GITHUB_TOKEN": true}

// proxyEnv is the proxy variables (either case) a mirror's git forwards, so
// a server behind an egress proxy still reaches its forge.
var proxyEnv = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "no_proxy",
}

// defaultForgeHost is the host a repo with no git_remote_url is mirrored from.
const defaultForgeHost = "github.com"

var (
	// hostPattern is a DNS name, IPv4 address or bracket-free host with an
	// optional port: what a mirror will put in an https URL.
	hostPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?(?::[0-9]{1,5})?$`)
	// ownerRepoPattern is one owner/repo pair, as GitHub names it.
	ownerRepoPattern = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)/([A-Za-z0-9._][A-Za-z0-9._-]*?)(?:\.git)?$`)
	// scpPattern is SCP-style SSH: [user@]host:owner/repo[.git].
	scpPattern = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+@)?([A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?):([A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9._][A-Za-z0-9._-]*?)(?:\.git)?/?$`)
	// authHeaderPattern is an Authorization header's value, however it was
	// quoted into a message.
	authHeaderPattern = regexp.MustCompile(`(?i)(authorization:\s*)(?:(?:basic|bearer|token)\s+)?[^\s"']+`)
	// basicValuePattern is a Basic credential git echoes in a trace.
	basicValuePattern = regexp.MustCompile(`(?i)(basic\s+)[A-Za-z0-9+/=_-]{8,}`)
)

// splitOwnerRepo reports whether s is exactly owner/repo (an optional .git
// suffix dropped) and neither half is a dot-only name.
func splitOwnerRepo(s string) (owner, repo string, ok bool) {
	m := ownerRepoPattern.FindStringSubmatch(s)
	if m == nil {
		return "", "", false
	}
	for _, part := range m[1:] {
		if strings.Trim(part, ".") == "" {
			return "", "", false
		}
	}
	return m[1], m[2], true
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// NormalizeMirrorRemoteURL is the remote URL repo's mirror is cloned from.
// Local paths and file:// URLs pass through (hermetic upstreams), as do clean
// https:// URLs and loopback http:// ones. SCP-style and ssh:// remotes are
// rewritten to https://<host>/<owner>/<repo>.git, because the hub reaches
// its forge over HTTPS with a token, never over SSH. An empty git_remote_url
// is synthesized from repo.RepoName (else HubRepoID) as owner/repo on
// defaultHost (github.com when empty). A URL with a control character,
// whitespace, a leading '-' (option injection) or embedded credentials is
// refused, as is any scheme that is not one of the above.
func NormalizeMirrorRemoteURL(repo hubstore.Repo, defaultHost string) (string, error) {
	raw := repo.GitRemoteURL
	if strings.TrimSpace(raw) == "" {
		return synthesizeMirrorURL(repo, defaultHost)
	}
	if strings.HasPrefix(raw, "-") {
		return "", fmt.Errorf("repo %s: git_remote_url must not start with '-'", repo.HubRepoID)
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", fmt.Errorf("repo %s: git_remote_url has a control or whitespace character", repo.HubRepoID)
		}
	}
	refuse := func(why string) (string, error) {
		return "", fmt.Errorf("repo %s: git_remote_url is not usable: %s", repo.HubRepoID, why)
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
		return raw, nil
	}
	if !strings.Contains(raw, "://") {
		m := scpPattern.FindStringSubmatch(raw)
		if m == nil {
			return refuse("expected a path, an https:// URL or host:owner/repo")
		}
		return httpsURL(m[1], m[2])
	}
	u, err := url.Parse(raw)
	if err != nil {
		return refuse("it does not parse")
	}
	switch strings.ToLower(u.Scheme) {
	case "file":
		return raw, nil
	case "https", "http":
		if u.User != nil || strings.Contains(u.Host, "@") {
			return refuse("embedded credentials")
		}
		if u.Hostname() == "" || (!hostPattern.MatchString(u.Host) && !isLoopbackHost(u.Hostname())) {
			return refuse("bad host")
		}
		if strings.EqualFold(u.Scheme, "http") && !isLoopbackHost(u.Hostname()) {
			return refuse("plain http is only allowed for loopback")
		}
		return raw, nil
	case "ssh":
		if _, hasPassword := u.User.Password(); hasPassword {
			return refuse("embedded credentials")
		}
		host := u.Hostname()
		if host == "" || !hostPattern.MatchString(host) {
			return refuse("bad host")
		}
		return httpsURL(host, strings.Trim(u.Path, "/"))
	default:
		return refuse("unsupported scheme " + u.Scheme)
	}
}

// httpsURL is https://host/owner/repo.git for an owner/repo path.
func httpsURL(host, path string) (string, error) {
	owner, name, ok := splitOwnerRepo(path)
	if !ok {
		return "", fmt.Errorf("git_remote_url path %q is not owner/repo", path)
	}
	return "https://" + host + "/" + owner + "/" + name + ".git", nil
}

func synthesizeMirrorURL(repo hubstore.Repo, defaultHost string) (string, error) {
	host := strings.TrimSpace(defaultHost)
	if host == "" {
		host = defaultForgeHost
	}
	if !hostPattern.MatchString(host) {
		return "", fmt.Errorf("repo %s: forge host %q is not usable", repo.HubRepoID, host)
	}
	for _, name := range []string{repo.RepoName, repo.HubRepoID} {
		if _, _, ok := splitOwnerRepo(name); ok {
			return httpsURL(host, name)
		}
	}
	return "", fmt.Errorf("repo %s has no git_remote_url and no owner/repo name to mirror from", repo.HubRepoID)
}

// authOrigin is the <scheme>://<host>[:port] an access token may be sent to:
// an https origin or a loopback http one. Anything else (a local path, file://)
// has none.
func authOrigin(remote string) string {
	u, err := url.Parse(remote)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return ""
		}
	default:
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

// Mirrors manages one bare, full git mirror per hub_repo_id under Dir:
// <Dir>/<sha256(hub_repo_id)[:16]>.git. Mirrors are full clones, never
// partial: a merge in a worktree of a blobless mirror lazily fetches blobs
// from the promisor remote and fails without fresh forge auth. A partial
// mirror left by an older version is replaced on its next sync. Every use of one repo's mirror is
// serialised by a per-repo mutex (With), so a refresh never races a gate's
// own fetch.
type Mirrors struct {
	// Dir is the workspace directory (--workspace-dir).
	Dir string
	// Runner runs git; nil is process.Default.
	Runner process.Runner
	// CredentialHelper, when set, is passed to git as -c credential.helper=...
	// (--git-credentials-helper). GH_TOKEN/GITHUB_TOKEN reach git through the
	// environment.
	CredentialHelper string
	// ForgeHost is the host an empty git_remote_url is synthesized on
	// (github.com when empty).
	ForgeHost string
	// TokenFunc, when set, yields the access token every git command of one
	// WithContext session authenticates with, as an origin-scoped
	// http.<origin>.extraHeader passed through the environment only. Ambient
	// GH_TOKEN/GITHUB_TOKEN are then not forwarded to git.
	TokenFunc func(ctx context.Context) (string, error)
	// CACert (GIT_SSL_CAINFO) and CAPath (GIT_SSL_CAPATH) name the CA bundle
	// git trusts; either replaces the ambient SSL_CERT_FILE / SSL_CERT_DIR.
	CACert string
	CAPath string

	mu              sync.Mutex
	locks           map[string]*sync.Mutex
	activeWorktrees map[string]struct{}
}

// mirrorDirName is the bare mirror directory basename for hubRepoID.
func mirrorDirName(hubRepoID string) string {
	sum := sha256.Sum256([]byte(hubRepoID))
	return hex.EncodeToString(sum[:])[:16] + ".git"
}

// Path is repo's mirror directory.
func (m *Mirrors) Path(hubRepoID string) string {
	return filepath.Join(m.Dir, mirrorDirName(hubRepoID))
}

// ErrCommitNotOnDefaultBranch means a commit SHA is invalid, unreachable on
// the remote, or not an ancestor of origin/<default_branch>.
var ErrCommitNotOnDefaultBranch = errors.New("hubcloseout: commit is not on the default branch")

// IsValidCommitSHA reports whether s is a 7-40 character ASCII hex commit SHA.
func IsValidCommitSHA(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// VerifyCommitOnDefaultBranch refreshes repo's bare mirror and verifies that
// commit is a valid SHA reachable on origin and an ancestor of
// origin/<default_branch>. Non-ancestry or invalid/unreachable commits return
// an error wrapping ErrCommitNotOnDefaultBranch; git or mirror I/O failures
// return a plain operational error.
func (m *Mirrors) VerifyCommitOnDefaultBranch(ctx context.Context, repo hubstore.Repo, commit string) error {
	commit = strings.TrimSpace(commit)
	if !IsValidCommitSHA(commit) {
		return fmt.Errorf("%w: invalid commit SHA %q", ErrCommitNotOnDefaultBranch, commit)
	}
	branch := cmp.Or(strings.TrimSpace(repo.DefaultBranch), "main")
	ref := mirrorRemote + "/" + branch + "^{commit}"
	return m.WithContext(ctx, repo, func(path string, runner process.Runner) error {
		res, err := runner.Run([]string{"git", "-C", path, "rev-parse", "--verify", "--quiet", commit + "^{commit}"}, process.Options{NoCheck: true})
		if err != nil {
			return err
		}
		if res.ReturnCode != 0 {
			return fmt.Errorf("%w: commit %s is not reachable on %s/%s", ErrCommitNotOnDefaultBranch, commit, mirrorRemote, branch)
		}
		res, err = runner.Run([]string{"git", "-C", path, "merge-base", "--is-ancestor", commit, ref}, process.Options{NoCheck: true})
		if err != nil {
			return err
		}
		switch res.ReturnCode {
		case 0:
			return nil
		case 1:
			return fmt.Errorf("%w: commit %s is not an ancestor of %s/%s", ErrCommitNotOnDefaultBranch, commit, mirrorRemote, branch)
		default:
			return fmt.Errorf("git merge-base --is-ancestor failed (exit %d): %s", res.ReturnCode, strings.TrimSpace(res.Stderr))
		}
	})
}

// With is WithContext under context.Background().
func (m *Mirrors) With(repo hubstore.Repo, fn func(path string, runner process.Runner) error) error {
	return m.WithContext(context.Background(), repo, fn)
}

// WithContext creates or refreshes repo's mirror (git fetch --prune origin)
// from its normalized remote URL and runs fn with its path and a Runner that
// runs git non-interactively, all under the repo's mutex. When TokenFunc is
// set it is called once for the session; the token reaches git only through
// the environment and never appears in an error the Runner returns.
func (m *Mirrors) WithContext(ctx context.Context, repo hubstore.Repo, fn func(path string, runner process.Runner) error) error {
	path, runner, unlock, err := m.session(ctx, repo)
	if err != nil {
		return err
	}
	defer unlock()
	return fn(path, runner)
}

// session is WithContext's setup without the callback: it returns with
// repo's mutex held and the mirror synced, and the caller must call unlock
// exactly once. On error the mutex is already released.
func (m *Mirrors) session(ctx context.Context, repo hubstore.Repo) (path string, runner process.Runner, unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return "", nil, nil, err
	}
	remote, err := NormalizeMirrorRemoteURL(repo, m.ForgeHost)
	if err != nil {
		return "", nil, nil, err
	}
	gr := &gitRunner{
		inner: m.Runner, helper: m.CredentialHelper, dir: m.Dir,
		caCert: m.CACert, caPath: m.CAPath, forgeToken: m.TokenFunc != nil,
	}
	if m.TokenFunc != nil {
		if origin := authOrigin(remote); origin != "" {
			tok, err := m.TokenFunc(ctx)
			if err != nil {
				return "", nil, nil, fmt.Errorf("cannot obtain a forge token for %s: %w", repo.HubRepoID, gr.scrubError(err))
			}
			gr.setToken(origin, strings.TrimSpace(tok))
		}
	}
	unlock = m.lock(repo.HubRepoID)
	path = m.Path(repo.HubRepoID)
	if err := m.sync(gr, repo, remote, path); err != nil {
		unlock()
		return "", nil, nil, err
	}
	return path, gr, unlock, nil
}

func (m *Mirrors) lock(id string) func() {
	return m.lockMirror(mirrorDirName(id))
}

func (m *Mirrors) lockMirror(mirrorName string) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*sync.Mutex{}
	}
	l, ok := m.locks[mirrorName]
	if !ok {
		l = &sync.Mutex{}
		m.locks[mirrorName] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (m *Mirrors) registerWorktree(path string) {
	clean := filepath.Clean(path)
	m.mu.Lock()
	if m.activeWorktrees == nil {
		m.activeWorktrees = map[string]struct{}{}
	}
	m.activeWorktrees[clean] = struct{}{}
	m.mu.Unlock()
}

func (m *Mirrors) unregisterWorktree(path string) {
	clean := filepath.Clean(path)
	m.mu.Lock()
	delete(m.activeWorktrees, clean)
	m.mu.Unlock()
}

func (m *Mirrors) isActiveWorktree(path string) bool {
	clean := filepath.Clean(path)
	m.mu.Lock()
	_, ok := m.activeWorktrees[clean]
	m.mu.Unlock()
	return ok
}

func (m *Mirrors) sync(runner process.Runner, repo hubstore.Repo, remote, path string) error {
	git := func(args ...string) error {
		_, err := runner.Run(append([]string{"git"}, args...), process.Options{})
		return err
	}
	_, statErr := os.Stat(path)
	if statErr == nil && m.isPartialClone(runner, path) {
		// A blobless mirror (cloned before closeout mirrors were full) makes
		// git lazily fetch blobs from the promisor remote mid-merge, which
		// fails without fresh forge auth. Replace it with a full clone.
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		statErr = os.ErrNotExist
	}
	if errors.Is(statErr, os.ErrNotExist) {
		if err := os.MkdirAll(m.Dir, 0o750); err != nil {
			return err
		}
		if err := git("clone", "--bare", "--", remote, path); err != nil {
			_ = os.RemoveAll(path)
			return fmt.Errorf("cannot mirror %s: %w", repo.HubRepoID, err)
		}
	} else if statErr != nil {
		return statErr
	}
	for _, args := range [][]string{
		{"-C", path, "remote", "set-url", mirrorRemote, remote},
		{"-C", path, "config", "remote." + mirrorRemote + ".fetch", mirrorFetchRefspec},
		{"-C", path, "fetch", "--prune", "--quiet", mirrorRemote},
	} {
		if err := git(args...); err != nil {
			return fmt.Errorf("cannot refresh the mirror of %s: %w", repo.HubRepoID, err)
		}
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return nil
}

// isPartialClone reports whether the mirror at path is a promisor (partial)
// clone of its origin.
func (m *Mirrors) isPartialClone(runner process.Runner, path string) bool {
	res, err := runner.Run(
		[]string{"git", "-C", path, "config", "--get", "remote." + mirrorRemote + ".promisor"},
		process.Options{NoCheck: true},
	)
	return err == nil && strings.TrimSpace(res.Stdout) == "true"
}

// gitRunner runs commands that carry no explicit environment under
// config.GitEnv's scrubbed baseline (GIT_TERMINAL_PROMPT=0, so a missing
// credential fails instead of prompting) plus the credential variables, no
// system or global git config, a usable HOME, proxy and CA settings, and,
// when the mirror has a token, an origin-scoped Authorization header carried
// by GIT_CONFIG_COUNT/KEY_0/VALUE_0 (no shell, argv or .git/config). A command
// with its own Env (the release probe) is passed through untouched. Every git
// command gets -c credential.helper=<helper> (when set), so the closeout
// gate's own fetch/ls-remote against origin authenticate like the mirror's
// clone and refresh. Every error is scrubbed of credentials.
type gitRunner struct {
	inner  process.Runner
	helper string
	dir    string

	caCert, caPath string
	// forgeToken is whether the mirror owns authentication (TokenFunc set), so
	// ambient GH_TOKEN/GITHUB_TOKEN are not forwarded.
	forgeToken bool

	origin, token, b64 string
}

func (g *gitRunner) setToken(origin, tok string) {
	if tok == "" {
		return
	}
	g.origin, g.token = origin, tok
	g.b64 = base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
}

func (g *gitRunner) env() map[string]string {
	env := config.GitEnv()
	for _, name := range credentialEnv {
		if g.forgeToken && tokenEnv[name] {
			continue
		}
		if v, ok := os.LookupEnv(name); ok {
			env[name] = v
		}
	}
	env["GIT_CONFIG_NOSYSTEM"] = "1"
	env["GIT_CONFIG_GLOBAL"] = os.DevNull
	if home := env["HOME"]; home == "" || home == "/" {
		env["HOME"] = g.dir
	}
	for _, name := range proxyEnv {
		if v, ok := os.LookupEnv(name); ok {
			env[name] = v
		}
	}
	if g.caCert != "" {
		env["GIT_SSL_CAINFO"] = g.caCert
	} else if v, ok := os.LookupEnv("SSL_CERT_FILE"); ok {
		env["SSL_CERT_FILE"] = v
	}
	if g.caPath != "" {
		env["GIT_SSL_CAPATH"] = g.caPath
	} else if v, ok := os.LookupEnv("SSL_CERT_DIR"); ok {
		env["SSL_CERT_DIR"] = v
	}
	if g.token != "" && g.origin != "" {
		env["GIT_CONFIG_COUNT"] = "1"
		env["GIT_CONFIG_KEY_0"] = "http." + g.origin + ".extraHeader"
		env["GIT_CONFIG_VALUE_0"] = "Authorization: Basic " + g.b64
	}
	return env
}

func (g *gitRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if g.helper != "" && len(argv) > 0 && argv[0] == "git" {
		argv = append([]string{"git", "-c", "credential.helper=" + g.helper}, argv[1:]...)
	}
	if opts.Env == nil {
		opts.Env = g.env()
	}
	inner := g.inner
	if inner == nil {
		inner = process.Default
	}
	res, err := inner.Run(argv, opts)
	if err != nil {
		res = g.scrubResult(res)
		err = g.scrubError(err)
	}
	return res, err
}

// scrubText removes the token, its Basic credential, Authorization headers,
// well-known token shapes and terminal escapes from s. Terminal controls go
// first so an escape spliced into a token cannot hide it.
func (g *gitRunner) scrubText(s string) string {
	s = term.ScrubTerminalText(s)
	for _, secret := range []string{g.b64, g.token} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, redact.Placeholder)
		}
	}
	s = authHeaderPattern.ReplaceAllString(s, "${1}"+redact.Placeholder)
	s = basicValuePattern.ReplaceAllString(s, "${1}"+redact.Placeholder)
	return redact.Secrets(s)
}

func (g *gitRunner) scrubResult(r process.CommandResult) process.CommandResult {
	argv := make([]string, len(r.Argv))
	for i, a := range r.Argv {
		argv[i] = g.scrubText(a)
	}
	r.Argv = argv
	r.Stdout = g.scrubText(r.Stdout)
	r.Stderr = g.scrubText(r.Stderr)
	return r
}

// scrubbedError carries a scrubbed message and still answers errors.Is for
// the error it replaced (a context deadline stays a deadline).
type scrubbedError struct {
	msg   string
	cause error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.cause }

// scrubError returns err with every credential removed. A *process.CommandFailed
// stays one (errors.As still finds it, as Worktree.Merge's conflict detection
// needs), rebuilt around a scrubbed result.
func (g *gitRunner) scrubError(err error) error {
	var failed *process.CommandFailed
	if errors.As(err, &failed) {
		return &process.CommandFailed{Result: g.scrubResult(failed.Result)}
	}
	return &scrubbedError{msg: g.scrubText(err.Error()), cause: err}
}
