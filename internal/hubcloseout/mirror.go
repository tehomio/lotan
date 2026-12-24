package hubcloseout

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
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

// DefaultCloneTimeout bounds a mirror's first `git clone --bare`. It is far
// longer than process.DefaultTimeout, the bound of every other mirror git
// call (refresh, fetch, ls-remote): a full clone of a large repository on a
// CPU-limited pod spends minutes in index-pack, and an attempt cut short
// starts over from nothing.
const DefaultCloneTimeout = 30 * time.Minute

// cloneBackoffBase and cloneBackoffCap shape the per-mirror backoff after a
// failed first clone: base, doubled per consecutive failure, capped.
const (
	cloneBackoffBase = time.Minute
	cloneBackoffCap  = 30 * time.Minute
)

// cloneSuffix names the directory a first clone is written to before it is
// renamed into place, so a half-written mirror never sits at the mirror
// path. Maintain never evicts it as a mirror; it reclaims one only once it
// is stale and no clone of that mirror is in flight (a stopped server's).
const cloneSuffix = ".clone"

// ErrMirrorNotReady means a repository's mirror has no completed first clone
// yet: the clone is still running (and the session was told not to wait, see
// NoCloneWait), the attempt the session waited for failed, or the last
// attempt failed and the mirror is backing off.
// It is transient; the next tick may find the mirror ready.
var ErrMirrorNotReady = errors.New("hubcloseout: mirror is not ready")

type noCloneWaitKey struct{}

// NoCloneWait returns ctx marked so that a mirror session under it never
// waits for a first clone: the clone starts (or keeps running) in the
// background and the session fails at once with ErrMirrorNotReady. Periodic
// loops that walk every repository use it, so one slow clone never delays
// the repositories after it. Without the mark a session waits for the clone
// until ctx ends.
func NoCloneWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, noCloneWaitKey{}, true)
}

// WaitForClone returns ctx with any NoCloneWait mark lifted, so a session
// under it waits for a first clone again. An action that must not fail on a
// cloning mirror once it is committed to run (a deploy execution started
// from a periodic run) uses it.
func WaitForClone(ctx context.Context) context.Context {
	return context.WithValue(ctx, noCloneWaitKey{}, false)
}

func waitsForClone(ctx context.Context) bool {
	no, _ := ctx.Value(noCloneWaitKey{}).(bool)
	return !no
}

// OnlyMirrorNotReady reports whether err is non-nil and every error it joins
// is (or wraps) ErrMirrorNotReady, so a caller can quiet a tick that only
// skipped repositories whose mirror is still being cloned. The mirror logs
// the clone failure itself, once per failure episode.
func OnlyMirrorNotReady(err error) bool {
	if err == nil {
		return false
	}
	if err == ErrMirrorNotReady { //nolint:errorlint // the leaf itself
		return true
	}
	if _, ok := err.(*cloneFailedError); ok { //nolint:errorlint // the leaf itself
		return true
	}
	switch u := err.(type) { //nolint:errorlint // walks the tree by hand
	case interface{ Unwrap() []error }:
		errs := u.Unwrap()
		if len(errs) == 0 {
			return false
		}
		for _, e := range errs {
			if !OnlyMirrorNotReady(e) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return OnlyMirrorNotReady(u.Unwrap())
	}
	return false
}

// cloneFailedError is what a session that waited for a first clone gets
// when that clone failed: ErrMirrorNotReady (it is as transient as the
// backoff that follows) that still unwraps to the clone's own error.
type cloneFailedError struct {
	hubRepoID string
	err       error
}

func (e *cloneFailedError) Error() string {
	return fmt.Sprintf("%v: the first clone of %s failed: %v", ErrMirrorNotReady, e.hubRepoID, e.err)
}

func (e *cloneFailedError) Is(target error) bool { return target == ErrMirrorNotReady } //nolint:errorlint // the sentinel itself

func (e *cloneFailedError) Unwrap() error { return e.err }

// cloneAttempt is one background first clone of a mirror; err is set before
// done closes.
type cloneAttempt struct {
	done chan struct{}
	err  error
}

// cloneState is one mirror's first-clone bookkeeping: the attempt in flight
// (at most one: single-flight across every flow) and the failure episode's
// count, next allowed attempt and last error.
type cloneState struct {
	attempt *cloneAttempt
	fails   int
	retryAt time.Time
	lastErr error
}

// cloneBackoff is the wait after the fails-th consecutive failed clone.
func cloneBackoff(fails int) time.Duration {
	d := cloneBackoffBase
	for i := 1; i < fails && d < cloneBackoffCap; i++ {
		d *= 2
	}
	return min(d, cloneBackoffCap)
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
//
// A missing mirror's first clone runs in the background under
// DefaultCloneTimeout, at most one per mirror whichever flow asked, into a
// side directory renamed into place when complete; it holds no mirror mutex,
// so no other repository (and no maintenance pass) waits on it. A failed
// first clone backs off per mirror (exponentially, capped, reset by a
// success) and is logged once per failure episode, with one log when it
// recovers.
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
	// Log receives the first-clone episode logs; nil is slog.Default().
	Log *slog.Logger
	// OnReady, when set, is called with the hub_repo_id of every mirror whose
	// first clone completed, so a periodic pass that skipped it (NoCloneWait)
	// can run again at once.
	OnReady func(hubRepoID string)

	// now is the clock of the clone backoff; nil is time.Now.
	now func() time.Time

	mu              sync.Mutex
	locks           map[string]*sync.Mutex
	activeWorktrees map[string]struct{}
	clones          map[string]*cloneState
	// cloning counts the background first clones still running.
	cloning sync.WaitGroup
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
//
// A missing mirror is cloned first (see Mirrors): the session waits for the
// clone until ctx ends, or, under NoCloneWait, fails at once with
// ErrMirrorNotReady while the clone runs on. A clone the session waited for
// that fails, and a mirror backing off after a failed clone, also yield
// ErrMirrorNotReady (with the clone's error in the message).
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
	name := mirrorDirName(repo.HubRepoID)
	path = m.Path(repo.HubRepoID)
	attempt := m.inflightClone(name)
	if attempt == nil {
		unlock = m.lockMirror(name)
		ready, err := m.ready(gr, path)
		if err != nil {
			unlock()
			return "", nil, nil, err
		}
		if ready {
			if err := m.refresh(gr, repo, remote, path); err != nil {
				unlock()
				return "", nil, nil, err
			}
			return path, gr, unlock, nil
		}
		unlock()
		if attempt, err = m.beginClone(gr, repo, remote, path); err != nil {
			return "", nil, nil, err
		}
	}
	if !waitsForClone(ctx) {
		return "", nil, nil, fmt.Errorf("%w: the mirror of %s is still being cloned", ErrMirrorNotReady, repo.HubRepoID)
	}
	select {
	case <-attempt.done:
	case <-ctx.Done():
		return "", nil, nil, fmt.Errorf("waiting for the first clone of %s: %w", repo.HubRepoID, ctx.Err())
	}
	if attempt.err != nil {
		// Transient like the backoff that follows it: every caller sees a
		// failed first clone as a mirror that is not ready yet.
		return "", nil, nil, &cloneFailedError{hubRepoID: repo.HubRepoID, err: attempt.err}
	}
	unlock = m.lockMirror(name)
	if err := m.refresh(gr, repo, remote, path); err != nil {
		unlock()
		return "", nil, nil, err
	}
	return path, gr, unlock, nil
}

func (m *Mirrors) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *Mirrors) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// inflightClone is mirrorName's first clone in flight, or nil.
func (m *Mirrors) inflightClone(mirrorName string) *cloneAttempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st := m.clones[mirrorName]; st != nil {
		return st.attempt
	}
	return nil
}

// beginClone joins the first clone of repo's mirror in flight, or starts one
// in the background, unless the mirror is backing off after a failed one
// (ErrMirrorNotReady). A mirror completed meanwhile yields a finished
// attempt.
func (m *Mirrors) beginClone(runner process.Runner, repo hubstore.Repo, remote, path string) (*cloneAttempt, error) {
	name := filepath.Base(path)
	m.mu.Lock()
	if m.clones == nil {
		m.clones = map[string]*cloneState{}
	}
	st := m.clones[name]
	if st == nil {
		st = &cloneState{}
		m.clones[name] = st
	}
	if st.attempt != nil {
		defer m.mu.Unlock()
		return st.attempt, nil
	}
	if _, err := os.Stat(path); err == nil {
		m.mu.Unlock()
		done := make(chan struct{})
		close(done)
		return &cloneAttempt{done: done}, nil
	}
	if st.fails > 0 && m.clock().Before(st.retryAt) {
		defer m.mu.Unlock()
		return nil, fmt.Errorf("%w: the first clone of %s failed %d time(s); next attempt after %s: %v",
			ErrMirrorNotReady, repo.HubRepoID, st.fails, st.retryAt.UTC().Format(time.RFC3339), st.lastErr)
	}
	a := &cloneAttempt{done: make(chan struct{})}
	st.attempt = a
	first := st.fails == 0
	m.mu.Unlock()
	if first {
		m.log().Info("hub mirror: cloning", "repo", repo.HubRepoID, "timeout", DefaultCloneTimeout)
	}
	m.cloning.Go(func() { m.clone(a, runner, repo, remote, path) })
	return a, nil
}

// waitClones blocks until every background first clone has ended. A server
// shutting down does not wait for one; a test whose temp dir holds the
// mirrors does.
func (m *Mirrors) waitClones() { m.cloning.Wait() }

// clone runs one first-clone attempt and records its outcome: a failure
// extends the mirror's backoff (logged when it opens a failure episode), a
// success ends the episode (logged when there was one).
func (m *Mirrors) clone(a *cloneAttempt, runner process.Runner, repo hubstore.Repo, remote, path string) {
	err := m.cloneInto(runner, repo, remote, path)
	name := filepath.Base(path)
	m.mu.Lock()
	st := m.clones[name]
	st.attempt = nil
	fails := st.fails
	var wait time.Duration
	if err == nil {
		st.fails, st.retryAt, st.lastErr = 0, time.Time{}, nil
	} else {
		st.fails++
		wait = cloneBackoff(st.fails)
		st.retryAt, st.lastErr = m.clock().Add(wait), err
	}
	a.err = err
	m.mu.Unlock()
	defer func() {
		close(a.done)
		if err == nil && m.OnReady != nil {
			m.OnReady(repo.HubRepoID)
		}
	}()
	switch {
	case err == nil && fails > 0:
		m.log().Info("hub mirror: first clone recovered", "repo", repo.HubRepoID, "failed_attempts", fails)
	case err != nil && fails == 0:
		m.log().Warn("hub mirror: first clone failed; backing off", "repo", repo.HubRepoID, "retry_in", wait, "err", err)
	case err != nil:
		m.log().Debug("hub mirror: first clone failed again", "repo", repo.HubRepoID, "attempt", fails+1, "retry_in", wait, "err", err)
	}
}

// cloneInto clones remote into path's side directory under
// DefaultCloneTimeout and renames it into place under the mirror's mutex.
// A failed attempt leaves nothing behind: git cannot resume a clone.
func (m *Mirrors) cloneInto(runner process.Runner, repo hubstore.Repo, remote, path string) error {
	tmp := path + cloneSuffix
	if err := os.MkdirAll(m.Dir, 0o750); err != nil {
		return fmt.Errorf("cannot mirror %s: %w", repo.HubRepoID, err)
	}
	if err := os.RemoveAll(tmp); err != nil {
		return fmt.Errorf("cannot mirror %s: %w", repo.HubRepoID, err)
	}
	if _, err := runner.Run([]string{"git", "clone", "--bare", "--", remote, tmp}, process.Options{Timeout: DefaultCloneTimeout}); err != nil {
		_ = os.RemoveAll(tmp)
		return fmt.Errorf("cannot mirror %s: %w", repo.HubRepoID, err)
	}
	unlock := m.lockMirror(filepath.Base(path))
	defer unlock()
	if _, err := os.Stat(path); err == nil {
		_ = os.RemoveAll(tmp)
		return nil
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.RemoveAll(tmp)
		return fmt.Errorf("cannot mirror %s: %w", repo.HubRepoID, err)
	}
	return nil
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

// ready reports whether the mirror at path is a complete full clone. A
// partial (blobless) mirror left by an older version is removed and reported
// missing, so it is re-cloned in full: a blobless mirror makes git lazily
// fetch blobs from the promisor remote mid-merge, which fails without fresh
// forge auth. The caller holds the mirror's mutex.
func (m *Mirrors) ready(runner process.Runner, path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case m.isPartialClone(runner, path):
		if err := os.RemoveAll(path); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

// refresh points the cloned mirror at remote and fetches it, every git call
// under the ordinary process.DefaultTimeout. The caller holds the mirror's
// mutex.
func (m *Mirrors) refresh(runner process.Runner, repo hubstore.Repo, remote, path string) error {
	for _, args := range [][]string{
		{"-C", path, "remote", "set-url", mirrorRemote, remote},
		{"-C", path, "config", "remote." + mirrorRemote + ".fetch", mirrorFetchRefspec},
		{"-C", path, "fetch", "--prune", "--quiet", mirrorRemote},
	} {
		if _, err := runner.Run(append([]string{"git"}, args...), process.Options{}); err != nil {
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
