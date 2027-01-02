// The REST client, its configuration and the endpoints behind it.

package hubforge

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const (
	// DefaultHost is the forge host when none is configured.
	DefaultHost = "github.com"
	// DefaultTimeout bounds one API call when none is configured.
	DefaultTimeout = 30 * time.Second

	defaultGitHubAPI = "https://api.github.com"

	// perPage is the largest page GitHub serves.
	perPage = 100
	// listPages is how many pages ListOpenPRs reads: 200 pull requests.
	listPages = 2
	// OpenPRListCap is the most open pull requests ListOpenPRSummaries
	// reads; a list this long may be truncated.
	OpenPRListCap = listPages * perPage
	// maxPRHydrateConcurrency bounds the parallel per-PR detail and CI lookups
	// performed by ListOpenPRs.
	maxPRHydrateConcurrency = 10
	// maxJSONBytes bounds one decoded API response.
	maxJSONBytes = 16 << 20
	// maxAssetBytes bounds one downloaded release asset.
	maxAssetBytes = 2 << 30
	// maxArtifactZipBytes bounds one downloaded workflow artifact zip (4 MiB).
	maxArtifactZipBytes = 4 << 20
	// maxArtifactEntryBytes bounds one extracted workflow artifact entry (2 MiB).
	maxArtifactEntryBytes = 2 << 20
	// artifactListPages bounds how many pages of workflow artifacts are read.
	artifactListPages = 4
	// downloadTimeoutFactor scales the API timeout for asset downloads.
	downloadTimeoutFactor = 10
	// maxRedirects bounds an asset download's redirect chain.
	maxRedirects = 5
)

// ErrRepoNotAllowed means a repository is outside the configured
// repositories allowlist; no request was made for it.
var ErrRepoNotAllowed = errors.New("hubforge: repository is outside the configured forge repositories allowlist")

var (
	slugSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	envName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	hostName    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
)

// Config is the [forge] settings New validates. Exactly one credential mode
// is set: the GitHub App fields (AppID, InstallationID, PrivateKeyFile and an
// optional Repositories allowlist), TokenFile, or TokenEnv. A leading "~" in a
// path is the caller's to expand; New opens nothing.
type Config struct {
	AppID          int64
	InstallationID int64
	PrivateKeyFile string
	// Repositories is an allowlist of "repo" or "owner/repo" entries. For an
	// App it also scopes the installation token.
	Repositories []string

	TokenFile string
	TokenEnv  string

	// Host is the GitHub or GitHub Enterprise Server host; default github.com.
	Host string
	// APIURL is the REST base URL; default https://api.github.com, or
	// https://<host>/api/v3 for another host.
	APIURL string
	// CACert and CAPath are extra PEM trust roots (a file, a directory).
	CACert string
	CAPath string
	// Timeout bounds one API call; zero means DefaultTimeout.
	Timeout time.Duration
}

// repoRef is one repository's owner and name.
type repoRef struct{ owner, name string }

func (r repoRef) String() string { return r.owner + "/" + r.name }

// allowEntry is one allowlist entry; owner is empty for a bare name. Both are
// lower-cased.
type allowEntry struct{ owner, name string }

// Client is the pure-Go GitHub REST client. It is safe for concurrent use.
type Client struct {
	host    string
	apiURL  string
	src     TokenSource
	hc      *http.Client
	dl      *http.Client
	allowed []allowEntry
	now     func() time.Time // nil means time.Now; overridable in tests

	cache *etagCache
	// actionsGuard closes Actions polling while the quota is below
	// forge.ActionsRateLimitFloor (actions.go).
	actionsGuard forge.RateGuard

	rlMu             sync.Mutex
	rateLimitedUntil time.Time
	rateLimitCause   error
}

// New validates cfg and builds the Client. It makes no network request and
// opens no key or token file (those are read on every mint or call), so a
// bad credential surfaces at first use.
func New(cfg Config) (*Client, error) {
	v, err := validate(cfg)
	if err != nil {
		return nil, err
	}
	hc := netutil.NewHTTPClient(v.timeout, true, v.caFiles...)
	dl := netutil.NewHTTPClient(v.timeout*downloadTimeoutFactor, false, v.caFiles...)
	dl.CheckRedirect = stripAuthOnForeignRedirect

	var src TokenSource
	switch {
	case v.app:
		app, err := NewAppTokenSource(AppTokenSourceConfig{
			AppID: cfg.AppID, InstallationID: cfg.InstallationID, PrivateKeyFile: cfg.PrivateKeyFile,
			Repositories: v.mintRepos, APIURL: v.apiURL, HTTPClient: hc,
		})
		if err != nil {
			return nil, err
		}
		src = app
	case cfg.TokenFile != "":
		src = FileTokenSource{Path: cfg.TokenFile}
	default:
		src = EnvTokenSource{Name: cfg.TokenEnv}
	}
	return &Client{
		host: v.host, apiURL: v.apiURL, src: src, hc: hc, dl: dl, allowed: v.allowed,
		cache: newETagCache(maxETagCacheEntries),
	}, nil
}

type validated struct {
	app       bool
	host      string
	apiURL    string
	timeout   time.Duration
	caFiles   []string
	allowed   []allowEntry
	mintRepos []string
}

func validate(cfg Config) (validated, error) {
	var v validated
	appSet := cfg.AppID != 0 || cfg.InstallationID != 0 || cfg.PrivateKeyFile != "" || len(cfg.Repositories) > 0
	switch {
	case appSet && (cfg.TokenFile != "" || cfg.TokenEnv != ""):
		return v, errors.New("hubforge: GitHub App settings are mutually exclusive with token_file and token_env")
	case cfg.TokenFile != "" && cfg.TokenEnv != "":
		return v, errors.New("hubforge: token_file and token_env are mutually exclusive")
	case !appSet && cfg.TokenFile == "" && cfg.TokenEnv == "":
		return v, errors.New("hubforge: no credential mode is configured; set the GitHub App fields, token_file or token_env")
	}
	v.app = appSet
	if appSet {
		if cfg.AppID <= 0 || cfg.InstallationID <= 0 || cfg.PrivateKeyFile == "" {
			return v, errors.New("hubforge: a GitHub App needs app_id > 0, installation_id > 0 and a private_key_file")
		}
		if err := checkPath("private_key_file", cfg.PrivateKeyFile); err != nil {
			return v, err
		}
		allowed, mint, err := normalizeRepositories(cfg.Repositories)
		if err != nil {
			return v, err
		}
		v.allowed, v.mintRepos = allowed, mint
	}
	if cfg.TokenFile != "" {
		if err := checkPath("token_file", cfg.TokenFile); err != nil {
			return v, err
		}
	}
	if cfg.TokenEnv != "" && !envName.MatchString(cfg.TokenEnv) {
		return v, errors.New("hubforge: token_env is not a valid environment variable name")
	}

	v.host = cfg.Host
	if v.host == "" {
		v.host = DefaultHost
	}
	if !hostName.MatchString(v.host) {
		return v, errors.New("hubforge: host must be a bare hostname without a scheme, path, user info or whitespace")
	}
	v.apiURL = cfg.APIURL
	if v.apiURL == "" {
		if strings.EqualFold(v.host, DefaultHost) {
			v.apiURL = defaultGitHubAPI
		} else {
			v.apiURL = "https://" + v.host + "/api/v3"
		}
	} else if !config.IsSafeEndpointURL(v.apiURL) {
		return v, errors.New("hubforge: api_url must be an https URL (or loopback http) without user info")
	}
	if u, err := url.Parse(v.apiURL); err != nil || u.RawQuery != "" || u.Fragment != "" {
		return v, errors.New("hubforge: api_url must not carry a query or fragment")
	}
	v.apiURL = strings.TrimRight(v.apiURL, "/")

	switch {
	case cfg.Timeout < 0:
		return v, errors.New("hubforge: timeout must be positive")
	case cfg.Timeout == 0:
		v.timeout = DefaultTimeout
	default:
		v.timeout = cfg.Timeout
	}

	if cfg.CACert != "" {
		if err := checkPath("ca_cert", cfg.CACert); err != nil {
			return v, err
		}
		v.caFiles = append(v.caFiles, cfg.CACert)
	}
	if cfg.CAPath != "" {
		if err := checkPath("ca_path", cfg.CAPath); err != nil {
			return v, err
		}
		files, err := netutil.CAPathFiles(cfg.CAPath)
		if err != nil {
			return v, scrubErr("ca_path", err)
		}
		v.caFiles = append(v.caFiles, files...)
	}
	if len(v.caFiles) > 0 {
		if _, err := netutil.RootCAs(v.caFiles...); err != nil {
			return v, scrubErr("CA bundle", err)
		}
	}
	return v, nil
}

// checkPath refuses an empty path or one with control characters.
func checkPath(what, p string) error {
	if p == "" {
		return fmt.Errorf("hubforge: %s is empty", what)
	}
	if strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return fmt.Errorf("hubforge: %s holds control characters", what)
	}
	return nil
}

// validSegment is one owner or repository name.
func validSegment(s string) bool {
	return slugSegment.MatchString(s) && s != "." && s != ".." && !strings.HasPrefix(s, "-")
}

// normalizeRepositories parses allowlist entries ("repo" or "owner/repo")
// into allowEntries and the deduplicated bare names the token mint sends.
func normalizeRepositories(entries []string) (allowed []allowEntry, mint []string, err error) {
	seenAllow := map[allowEntry]bool{}
	seenMint := map[string]bool{}
	for _, raw := range entries {
		parts := strings.Split(raw, "/")
		if raw == "" || len(parts) > 2 || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return nil, nil, errors.New("hubforge: a repositories entry must be \"repo\" or \"owner/repo\" without whitespace")
		}
		for _, p := range parts {
			if !validSegment(p) {
				return nil, nil, errors.New("hubforge: a repositories entry has an invalid owner or repository name")
			}
		}
		e := allowEntry{name: strings.ToLower(parts[len(parts)-1])}
		if len(parts) == 2 {
			e.owner = strings.ToLower(parts[0])
		}
		if !seenAllow[e] {
			seenAllow[e] = true
			allowed = append(allowed, e)
		}
		if !seenMint[e.name] {
			seenMint[e.name] = true
			mint = append(mint, parts[len(parts)-1])
		}
	}
	return allowed, mint, nil
}

// Token is the current bearer token, for git-over-HTTPS auth
// (hubcloseout.Mirrors.TokenFunc).
func (c *Client) Token(ctx context.Context) (string, error) { return c.src.Token(ctx) }

// Host is the forge host (github.com unless configured).
func (c *Client) Host() string { return c.host }

// ---- repository resolution ----

// ResolveOwnerRepo is repo's GitHub owner and name: repo.RepoName when it is
// "owner/repo", else the owner/repo of repo.GitRemoteURL (https, ssh:// or
// scp-style), else repo.HubRepoID when it is "owner/repo". Both segments are
// validated, so neither can inject into an API path. When an allowlist is
// configured, a repository outside it is ErrRepoNotAllowed.
func (c *Client) ResolveOwnerRepo(repo hubstore.Repo) (owner, name string, err error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return "", "", err
	}
	return ref.owner, ref.name, nil
}

func (c *Client) resolve(repo hubstore.Repo) (repoRef, error) {
	ref, err := parseOwnerRepo(repo)
	if err != nil {
		return repoRef{}, err
	}
	if err := c.checkAllowed(ref); err != nil {
		return repoRef{}, err
	}
	return ref, nil
}

func (c *Client) checkAllowed(ref repoRef) error {
	if len(c.allowed) == 0 {
		return nil
	}
	owner, name := strings.ToLower(ref.owner), strings.ToLower(ref.name)
	for _, e := range c.allowed {
		if e.name == name && (e.owner == "" || e.owner == owner) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrRepoNotAllowed, ref)
}

func parseOwnerRepo(repo hubstore.Repo) (repoRef, error) {
	candidates := []string{repo.RepoName, slugFromRemote(repo.GitRemoteURL), repo.HubRepoID}
	for _, cand := range candidates {
		parts := strings.Split(strings.TrimSuffix(cand, ".git"), "/")
		if len(parts) != 2 {
			continue
		}
		if !validSegment(parts[0]) || !validSegment(parts[1]) {
			return repoRef{}, errors.New("hubforge: the repository's owner/repo name is not a valid GitHub slug")
		}
		return repoRef{owner: parts[0], name: parts[1]}, nil
	}
	return repoRef{}, errors.New("hubforge: the repository has no owner/repo name (repo_name, git_remote_url or hub_repo_id)")
}

// slugFromRemote is the "owner/repo" path of an https, ssh:// or scp-style
// remote URL, or "" when raw has none.
func slugFromRemote(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		return strings.Trim(u.Path, "/")
	}
	// scp-style [user@]host:owner/repo
	if i := strings.Index(raw, ":"); i > 0 && !strings.Contains(raw[:i], "/") {
		return strings.Trim(raw[i+1:], "/")
	}
	return ""
}

// ---- transport ----

type apiResult struct {
	status int
	header http.Header
	body   []byte
	// token is the credential the call was made with, kept so a 200-OK body
	// that echoes it can be scrubbed by the caller.
	token string
	// notModified is set when the answer is a cached body served for a 304.
	notModified bool
}

// endpoint is apiURL + p (already path-escaped) + the query.
func (c *Client) endpoint(p string, q url.Values) string {
	u := c.apiURL + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// send makes one API call to full (a URL under apiURL), retrying once with a
// fresh token when GitHub answers 401 and the source can invalidate. Any
// non-2xx answer is an *APIError.
func (c *Client) send(ctx context.Context, method, full string, payload any) (*apiResult, error) {
	res, tok, err := c.sendRaw(ctx, method, full, payload)
	if err != nil {
		return nil, err
	}
	if res.status < 200 || res.status > 299 {
		return nil, newAPIError(res.status, res.body, tok)
	}
	return res, nil
}

func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// rateLimitWait is the remaining installation-wide rate-limit backoff, or 0
// when requests may proceed.
func (c *Client) rateLimitWait() time.Duration {
	now := c.clock()
	c.rlMu.Lock()
	until := c.rateLimitedUntil
	c.rlMu.Unlock()
	if !now.Before(until) {
		return 0
	}
	return until.Sub(now)
}

func (c *Client) checkRateLimit() error {
	now := c.clock()
	c.rlMu.Lock()
	until := c.rateLimitedUntil
	cause := c.rateLimitCause
	c.rlMu.Unlock()
	if !now.Before(until) {
		return nil
	}
	return &supervisorforge.RateLimitError{
		RetryAfter: until.Sub(now),
		Err:        cause,
	}
}

func (c *Client) noteRateLimit(until time.Time, cause error) {
	c.rlMu.Lock()
	defer c.rlMu.Unlock()
	if until.After(c.rateLimitedUntil) {
		c.rateLimitedUntil = until
		c.rateLimitCause = cause
	}
}

func isRateLimitStatus(status int, header http.Header, apiErr *APIError) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	if status != http.StatusForbidden {
		return false
	}
	if strings.TrimSpace(header.Get("X-RateLimit-Remaining")) == "0" {
		return true
	}
	if strings.TrimSpace(header.Get("Retry-After")) != "" {
		return true
	}
	return apiErr != nil && strings.Contains(strings.ToLower(apiErr.Message), "rate limit")
}

func (c *Client) observeRateLimitHeaders(header http.Header, now time.Time) {
	rawRem := strings.TrimSpace(header.Get("X-RateLimit-Remaining"))
	if rawRem == "" {
		return
	}
	rem, err := strconv.Atoi(rawRem)
	if err != nil || rem < 0 || rem > lowRateLimitRemaining {
		return
	}
	if rem > 0 && strings.TrimSpace(header.Get("X-RateLimit-Reset")) == "" {
		return
	}
	wait := retryAfter(header, now)
	c.noteRateLimit(now.Add(wait), fmt.Errorf("hubforge: GitHub API rate limit nearly exhausted (%d remaining)", rem))
}

// sendRaw is send without the status check: it returns the answer whatever
// its status, plus the token used, for callers that read the failure's
// headers or status. Rate-limit responses (429, or 403 with rate-limit
// headers/message) record an installation-wide backoff and return a
// *supervisorforge.RateLimitError; while that backoff is active, further calls
// short-circuit without hitting GitHub. GET requests use ETag/If-None-Match
// conditional caching so 304 Not Modified serves the cached body.
func (c *Client) sendRaw(ctx context.Context, method, full string, payload any) (*apiResult, string, error) {
	if err := c.checkRateLimit(); err != nil {
		return nil, "", err
	}
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			return nil, "", scrubErr("encoding the request", err)
		}
	}
	var cached etagEntry
	var hasCached bool
	if method == http.MethodGet && c.cache != nil {
		cached, hasCached = c.cache.get(full)
	}
	tok, err := c.src.Token(ctx)
	if err != nil {
		return nil, "", err
	}
	for attempt := 0; ; attempt++ {
		res, err := c.once(ctx, method, full, body, tok, cached.etag)
		if err != nil {
			return nil, "", err
		}
		if res.status == http.StatusUnauthorized && attempt == 0 {
			if inv, ok := c.src.(invalidator); ok {
				inv.Invalidate(tok)
				if tok, err = c.src.Token(ctx); err != nil {
					return nil, "", err
				}
				continue
			}
		}
		now := c.clock()
		if res.status == http.StatusTooManyRequests || res.status == http.StatusForbidden {
			apiErr := newAPIError(res.status, res.body, tok)
			if isRateLimitStatus(res.status, res.header, apiErr) {
				wait := retryAfter(res.header, now)
				c.noteRateLimit(now.Add(wait), apiErr)
				return nil, "", &supervisorforge.RateLimitError{RetryAfter: wait, Err: apiErr}
			}
		}
		c.observeRateLimitHeaders(res.header, now)
		if method == http.MethodGet && c.cache != nil {
			switch res.status {
			case http.StatusNotModified:
				if hasCached {
					hdr := res.header.Clone()
					if len(hdr.Values("Link")) == 0 && len(cached.link) > 0 {
						hdr["Link"] = slices.Clone(cached.link)
					}
					return &apiResult{status: http.StatusOK, header: hdr, body: cached.body, token: tok, notModified: true}, tok, nil
				}
			case http.StatusOK:
				if etag := strings.TrimSpace(res.header.Get("ETag")); etag != "" {
					c.cache.put(full, etag, res.body, res.header.Values("Link"))
				} else if hasCached {
					c.cache.delete(full)
				}
			}
		}
		return res, tok, nil
	}
}

func (c *Client) once(ctx context.Context, method, full string, body []byte, tok, ifNoneMatch string) (*apiResult, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, full, rd)
	if err != nil {
		return nil, scrubErr("building a request", err, tok)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", userAgent)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, scrubErr(method+" request failed", err, tok)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes+1))
	if err != nil {
		return nil, scrubErr("reading a response", err, tok)
	}
	if len(data) > maxJSONBytes {
		return nil, errors.New("hubforge: a GitHub API response is too large")
	}
	return &apiResult{status: resp.StatusCode, header: resp.Header, body: data, token: tok}, nil
}

// do calls one endpoint and decodes a JSON answer into out (nil: ignore it).
func (c *Client) do(ctx context.Context, method, p string, q url.Values, payload, out any) error {
	res, err := c.send(ctx, method, c.endpoint(p, q), payload)
	if err != nil {
		return err
	}
	return decode(res.body, out)
}

func decode(body []byte, out any) error {
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return errors.New("hubforge: a GitHub API response is unreadable")
	}
	return nil
}

// pages GETs start and each following Link rel="next" page, up to maxPages,
// handing every page body to each. A next link that leaves the API origin is
// an error: the token is never sent anywhere else.
func (c *Client) pages(ctx context.Context, start string, maxPages int, each func(body []byte) error) error {
	next := start
	for i := 0; i < maxPages && next != ""; i++ {
		res, err := c.send(ctx, http.MethodGet, next, nil)
		if err != nil {
			return err
		}
		if err := each(res.body); err != nil {
			if errors.Is(err, errStopPaging) {
				return nil
			}
			return err
		}
		if next, err = c.nextLink(res.header); err != nil {
			return err
		}
	}
	return nil
}

// errStopPaging, returned by a pages callback, ends the walk without error.
var errStopPaging = errors.New("stop paging")

var linkNext = regexp.MustCompile(`<([^>]*)>\s*;[^,]*\brel="?next"?`)

func (c *Client) nextLink(h http.Header) (string, error) {
	m := linkNext.FindStringSubmatch(strings.Join(h.Values("Link"), ", "))
	if m == nil {
		return "", nil
	}
	next, err := url.Parse(m[1])
	base, berr := url.Parse(c.apiURL)
	if err != nil || berr != nil || next.Scheme != base.Scheme || next.Host != base.Host {
		return "", errors.New("hubforge: a pagination link leaves the GitHub API host")
	}
	return next.String(), nil
}

func listInto[T any](c *Client, ctx context.Context, start string, maxPages int) ([]T, error) {
	var all []T
	err := c.pages(ctx, start, maxPages, func(body []byte) error {
		var page []T
		if err := decode(body, &page); err != nil {
			return err
		}
		all = append(all, page...)
		return nil
	})
	return all, err
}

func (c *Client) repoPath(ref repoRef, rest string) string {
	return "/repos/" + ref.owner + "/" + ref.name + rest
}

func checkNumber(n int) error {
	if n <= 0 {
		return fmt.Errorf("hubforge: pull request number %d is not positive", n)
	}
	return nil
}

// isHexSHA reports whether s is a 7..64 character hex object id.
func isHexSHA(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}

// ---- pull requests ----

type userWire struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type prWire struct {
	Number         int       `json:"number"`
	Title          string    `json:"title"`
	Body           string    `json:"body"`
	State          string    `json:"state"`
	Draft          bool      `json:"draft"`
	HTMLURL        string    `json:"html_url"`
	NodeID         string    `json:"node_id"`
	CreatedAt      string    `json:"created_at"`
	MergedAt       *string   `json:"merged_at"`
	MergeCommit    string    `json:"merge_commit_sha"`
	Mergeable      *bool     `json:"mergeable"`
	MergeableState string    `json:"mergeable_state"`
	Commits        int       `json:"commits"`
	User           *userWire `json:"user"`
	Labels         []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Head struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

func (w prWire) labelNames() []string {
	names := []string{}
	for _, l := range w.Labels {
		names = append(names, l.Name)
	}
	return names
}

func (w prWire) merged() bool { return w.MergedAt != nil && *w.MergedAt != "" }

func (w prWire) prState() model.PrState {
	switch {
	case w.merged():
		return model.PrMerged
	case strings.EqualFold(w.State, "closed"):
		return model.PrClosed
	default:
		return model.PrOpen
	}
}

// loginKey folds a login so "renovate[bot]", "app/renovate" and "Renovate"
// name one account.
func loginKey(login string) string {
	login = strings.ToLower(strings.TrimSpace(login))
	return strings.TrimSuffix(strings.TrimPrefix(login, "app/"), "[bot]")
}

func matchesAuthor(author string, authors []string) bool {
	if len(authors) == 0 {
		return true
	}
	for _, a := range authors {
		if loginKey(a) == loginKey(author) {
			return true
		}
	}
	return false
}

func matchesLabel(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	for _, w := range want {
		for _, h := range have {
			if strings.EqualFold(w, h) {
				return true
			}
		}
	}
	return false
}

// ListOpenPRs lists repo's open pull requests (up to 200), keeping those by
// any of authors (when non-empty) that carry any of labels (when non-empty).
// Each kept pull request is read in detail for its mergeability, and its
// ChecksState is folded from the head's Actions runs and combined commit
// status. A read failure is returned, never folded to "" (which a caller
// would read as green).
func (c *Client) ListOpenPRs(ctx context.Context, repo hubstore.Repo, authors, labels []string) ([]supervisorforge.PRSummary, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	return c.listOpenPRs(ctx, ref, authors, labels)
}

func (c *Client) listOpenPRs(ctx context.Context, ref repoRef, authors, labels []string) ([]supervisorforge.PRSummary, error) {
	prs, err := c.listOpenPRSummaries(ctx, ref, authors, labels)
	if err != nil {
		return nil, err
	}
	if len(prs) == 0 {
		return prs, nil
	}
	if err := c.hydratePRs(ctx, ref, prs); err != nil {
		return nil, err
	}
	return prs, nil
}

type prHydrateResult struct {
	detail   prWire
	runs     []runWire
	combined statusWire
}

// hydratePRs populates detail (BaseSHA, Mergeable, MergeStateStatus) and
// ChecksState on every entry in prs using a bounded worker pool so repos with
// many open PRs stay well within request timeouts. Any read failure cancels
// remaining lookups and is returned.
func (c *Client) hydratePRs(ctx context.Context, ref repoRef, prs []supervisorforge.PRSummary) error {
	return c.hydratePRsWithDetail(ctx, ref, prs, nil)
}

// hydratePRsWithDetail is hydratePRs that skips the /pulls/{number} read for
// every entry whose already-read detail is in known (indexed like prs).
func (c *Client) hydratePRsWithDetail(ctx context.Context, ref repoRef, prs []supervisorforge.PRSummary, known []*prWire) error {
	results := make([]prHydrateResult, len(prs))
	tasks := make([]func(context.Context) error, 0, len(prs)*3)
	for i := range prs {
		idx := i
		pr := prs[i]
		if idx < len(known) && known[idx] != nil {
			results[idx].detail = *known[idx]
		} else {
			tasks = append(tasks, func(ctx context.Context) error {
				return c.do(ctx, http.MethodGet, c.repoPath(ref, "/pulls/"+strconv.Itoa(pr.Number)), nil, nil, &results[idx].detail)
			})
		}
		if isHexSHA(pr.HeadSHA) {
			tasks = append(tasks,
				func(ctx context.Context) error {
					runs, err := c.runsForSHA(ctx, ref, pr.HeadSHA, 1)
					if err != nil {
						return err
					}
					results[idx].runs = runs
					return nil
				},
				func(ctx context.Context) error {
					combined, err := c.combinedStatus(ctx, ref, pr.HeadSHA)
					if err != nil {
						return err
					}
					results[idx].combined = combined
					return nil
				},
			)
		}
	}

	hctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan func(context.Context) error, len(tasks))
	for _, fn := range tasks {
		jobs <- fn
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	for range min(len(tasks), maxPRHydrateConcurrency) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for fn := range jobs {
				if hctx.Err() != nil {
					return
				}
				if err := fn(hctx); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	for i := range prs {
		pr := &prs[i]
		res := &results[i]
		if res.detail.Base.SHA != "" {
			pr.BaseSHA = res.detail.Base.SHA
		}
		pr.Mergeable = mergeableOf(res.detail.Mergeable)
		pr.MergeStateStatus = strings.ToUpper(res.detail.MergeableState)
		if !isHexSHA(pr.HeadSHA) {
			pr.ChecksState = "PENDING"
			continue
		}
		pr.ChecksState, pr.ChecksHeld = foldRunsAndStatus(res.runs, res.combined)
	}
	return nil
}

// HydratePRs reads detail (BaseSHA, Mergeable, MergeStateStatus) and folds
// ChecksState for only the given pull requests, so a caller holding
// ListOpenPRSummaries results can hydrate just the ones it selected. The
// returned slice is a copy; prs is not modified. A read failure is returned.
func (c *Client) HydratePRs(ctx context.Context, repo hubstore.Repo, prs []supervisorforge.PRSummary) ([]supervisorforge.PRSummary, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	for _, pr := range prs {
		if err := checkNumber(pr.Number); err != nil {
			return nil, err
		}
	}
	out := append([]supervisorforge.PRSummary(nil), prs...)
	if len(out) == 0 {
		return out, nil
	}
	if err := c.hydratePRs(ctx, ref, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetPR reads pull request number from GET /pulls/{number}. It returns the
// summary, the merge commit SHA (only when merged), and whether the pull
// request was merged. An open pull request is hydrated with Mergeable,
// MergeStateStatus and ChecksState; a closed or merged one is not, since its
// checks no longer gate anything.
func (c *Client) GetPR(ctx context.Context, repo hubstore.Repo, number int) (supervisorforge.PRSummary, string, bool, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return supervisorforge.PRSummary{}, "", false, err
	}
	if err := checkNumber(number); err != nil {
		return supervisorforge.PRSummary{}, "", false, err
	}
	var w prWire
	if err := c.do(ctx, http.MethodGet, c.repoPath(ref, "/pulls/"+strconv.Itoa(number)), nil, nil, &w); err != nil {
		return supervisorforge.PRSummary{}, "", false, err
	}
	pr := supervisorforge.PRSummary{
		Number: w.Number, HeadRef: w.Head.Ref, BaseRef: w.Base.Ref, HeadSHA: w.Head.SHA, BaseSHA: w.Base.SHA,
		Title: w.Title, Body: w.Body, Labels: w.labelNames(), Draft: w.Draft, URL: w.HTMLURL,
	}
	if w.Head.Repo != nil {
		pr.HeadRepo = strings.TrimSpace(w.Head.Repo.FullName)
	}
	if w.Base.Repo != nil {
		pr.BaseRepo = strings.TrimSpace(w.Base.Repo.FullName)
	}
	if w.User != nil {
		pr.Author = w.User.Login
	}
	merged := w.merged()
	mergeCommit := ""
	if merged {
		mergeCommit = w.MergeCommit
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(*w.MergedAt)); err == nil {
			pr.MergedAt = t.UTC()
		}
	}
	if w.prState() == model.PrOpen {
		prs := []supervisorforge.PRSummary{pr}
		if err := c.hydratePRsWithDetail(ctx, ref, prs, []*prWire{&w}); err != nil {
			return supervisorforge.PRSummary{}, "", false, err
		}
		pr = prs[0]
	}
	return pr, mergeCommit, merged, nil
}

// ListOpenPRSummaries is ListOpenPRs without the per-pull-request detail and
// check reads: it reads only the /pulls?state=open list pages, so Mergeable,
// MergeStateStatus and ChecksState are left empty. For callers that classify
// by Title and Labels alone.
func (c *Client) ListOpenPRSummaries(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	return c.listOpenPRSummaries(ctx, ref, nil, nil)
}

// listOpenPRSummaries reads the open /pulls list pages (up to 200 pull
// requests) and keeps the pull requests matching authors and labels.
func (c *Client) listOpenPRSummaries(ctx context.Context, ref repoRef, authors, labels []string) ([]supervisorforge.PRSummary, error) {
	q := url.Values{"state": {"open"}, "per_page": {strconv.Itoa(perPage)}}
	list, err := listInto[prWire](c, ctx, c.endpoint(c.repoPath(ref, "/pulls"), q), listPages)
	if err != nil {
		return nil, err
	}
	prs := []supervisorforge.PRSummary{}
	for _, w := range list {
		pr := supervisorforge.PRSummary{
			Number: w.Number, HeadRef: w.Head.Ref, BaseRef: w.Base.Ref, HeadSHA: w.Head.SHA, BaseSHA: w.Base.SHA,
			Title: w.Title, Body: w.Body, Labels: w.labelNames(), Draft: w.Draft, URL: w.HTMLURL,
		}
		if w.Head.Repo != nil {
			pr.HeadRepo = strings.TrimSpace(w.Head.Repo.FullName)
		}
		if w.Base.Repo != nil {
			pr.BaseRepo = strings.TrimSpace(w.Base.Repo.FullName)
		}
		if w.User != nil {
			pr.Author = w.User.Login
		}
		if !matchesAuthor(pr.Author, authors) || !matchesLabel(pr.Labels, labels) {
			continue
		}
		prs = append(prs, pr)
	}
	return prs, nil
}

func mergeableOf(m *bool) string {
	switch {
	case m == nil:
		return "UNKNOWN"
	case *m:
		return "MERGEABLE"
	default:
		return "CONFLICTING"
	}
}

// ---- CI ----

type runWire struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	WorkflowID int64  `json:"workflow_id"`
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	RunAttempt int    `json:"run_attempt"`
	HTMLURL    string `json:"html_url"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// runsForSHA reads the Actions runs whose head commit is exactly sha, up to
// pages pages of 100.
func (c *Client) runsForSHA(ctx context.Context, ref repoRef, sha string, pages int) ([]runWire, error) {
	q := url.Values{"head_sha": {sha}, "per_page": {strconv.Itoa(perPage)}}
	var runs []runWire
	err := c.pages(ctx, c.endpoint(c.repoPath(ref, "/actions/runs"), q), pages, func(body []byte) error {
		var page struct {
			Runs []runWire `json:"workflow_runs"`
		}
		if err := decode(body, &page); err != nil {
			return err
		}
		for _, r := range page.Runs {
			if strings.EqualFold(r.HeadSHA, sha) {
				runs = append(runs, r)
			}
		}
		return nil
	})
	return runs, err
}

// runsForBranch reads up to limit Actions runs whose head branch is exactly
// branch, newest first, bounded by workflowRunPages pages.
func (c *Client) runsForBranch(ctx context.Context, ref repoRef, branch string, limit int) ([]runWire, error) {
	pages := min(max((limit+perPage-1)/perPage, 1), workflowRunPages)
	q := url.Values{"branch": {branch}, "per_page": {strconv.Itoa(min(limit, perPage))}}
	var runs []runWire
	err := c.pages(ctx, c.endpoint(c.repoPath(ref, "/actions/runs"), q), pages, func(body []byte) error {
		var page struct {
			Runs []runWire `json:"workflow_runs"`
		}
		if err := decode(body, &page); err != nil {
			return err
		}
		for _, r := range page.Runs {
			if r.HeadBranch != branch {
				continue
			}
			if len(runs) >= limit {
				return errStopPaging
			}
			runs = append(runs, r)
		}
		if len(runs) >= limit {
			return errStopPaging
		}
		return nil
	})
	return runs, err
}

// workflowRunPages is how many pages of runs WorkflowRunsForSHA reads (400).
const workflowRunPages = 4

// WorkflowRunsForSHA is every workflow run whose head commit is exactly sha.
// A malformed SHA or a failed read is an error, never an empty success.
func (c *Client) WorkflowRunsForSHA(ctx context.Context, repo hubstore.Repo, sha string) ([]github.WorkflowRun, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	if !isHexSHA(sha) {
		return nil, errors.New("hubforge: workflow runs refused: head SHA is not a commit id")
	}
	runs, err := c.runsForSHA(ctx, ref, sha, workflowRunPages)
	if err != nil {
		return nil, err
	}
	return toWorkflowRuns(runs), nil
}

func toWorkflowRuns(runs []runWire) []github.WorkflowRun {
	out := make([]github.WorkflowRun, 0, len(runs))
	for _, r := range runs {
		created, _ := time.Parse(time.RFC3339, r.CreatedAt)
		updated, _ := time.Parse(time.RFC3339, r.UpdatedAt)
		out = append(out, github.WorkflowRun{
			DatabaseID: r.ID, WorkflowName: r.Name, HeadSHA: r.HeadSHA, HeadBranch: r.HeadBranch, Event: r.Event,
			Status: r.Status, Conclusion: r.Conclusion, RunAttempt: r.RunAttempt, URL: r.HTMLURL, CreatedAt: created, UpdatedAt: updated,
		})
	}
	return out
}

// newestPerWorkflow keeps the highest-id run of each workflow; a run with no
// workflow id is kept as is.
func newestPerWorkflow(runs []runWire) []runWire {
	newest := map[int64]runWire{}
	var out []runWire
	for _, r := range runs {
		if r.WorkflowID == 0 {
			out = append(out, r)
			continue
		}
		if prev, ok := newest[r.WorkflowID]; !ok || r.ID > prev.ID {
			newest[r.WorkflowID] = r
		}
	}
	for _, r := range newest {
		out = append(out, r)
	}
	return out
}

type statusWire struct {
	State    string `json:"state"`
	Statuses []struct {
		Context string `json:"context"`
		State   string `json:"state"`
	} `json:"statuses"`
}

func (c *Client) combinedStatus(ctx context.Context, ref repoRef, sha string) (statusWire, error) {
	var s statusWire
	err := c.do(ctx, http.MethodGet, c.repoPath(ref, "/commits/"+sha+"/status"), nil, nil, &s)
	return s, err
}

// foldRunsAndStatus folds the newest run of each workflow and the combined
// commit status into one verdict. held is set when the verdict is "FAILURE"
// only because the forge holds workflow runs for approval (action_required, no
// job ran), so nothing has actually failed.
func foldRunsAndStatus(runs []runWire, combined statusWire) (verdict string, held bool) {
	var states []string
	heldRuns := 0
	for _, r := range newestPerWorkflow(runs) {
		st := runState(r.Status, r.Conclusion)
		states = append(states, st)
		if st == "FAILURE" && strings.EqualFold(r.Conclusion, "action_required") {
			heldRuns++
		}
	}
	if len(combined.Statuses) > 0 {
		states = append(states, statusVerdict(combined.State))
	}
	failed := 0
	for _, s := range states {
		if s == "FAILURE" {
			failed++
		}
	}
	return foldChecks(states), heldRuns > 0 && heldRuns == failed
}

// checkVerdict is the folded verdict of every check on sha (see
// foldRunsAndStatus) and whether it is held for approval.
func (c *Client) checkVerdict(ctx context.Context, ref repoRef, sha string) (string, bool, error) {
	runs, err := c.runsForSHA(ctx, ref, sha, 1)
	if err != nil {
		return "", false, err
	}
	combined, err := c.combinedStatus(ctx, ref, sha)
	if err != nil {
		return "", false, err
	}
	verdict, held := foldRunsAndStatus(runs, combined)
	return verdict, held, nil
}

// runState maps one Actions run: failed, timed-out, unstartable or
// approval-blocked is FAILURE; successful, skipped or neutral is SUCCESS;
// anything unfinished, cancelled or unknown is PENDING (never red, never
// green).
func runState(status, conclusion string) string {
	if !strings.EqualFold(status, "completed") {
		return "PENDING"
	}
	switch strings.ToLower(conclusion) {
	case "failure", "timed_out", "startup_failure", "action_required", "error":
		return "FAILURE"
	case "success", "skipped", "neutral":
		return "SUCCESS"
	default:
		return "PENDING"
	}
}

func statusVerdict(state string) string {
	switch strings.ToLower(state) {
	case "success":
		return "SUCCESS"
	case "failure", "error":
		return "FAILURE"
	default:
		return "PENDING"
	}
}

// foldChecks folds verdicts pessimistically: FAILURE over PENDING over
// SUCCESS, and "" when nothing reports.
func foldChecks(states []string) string {
	verdict := ""
	for _, s := range states {
		switch {
		case s == "FAILURE":
			return "FAILURE"
		case s == "PENDING":
			verdict = "PENDING"
		case verdict == "":
			verdict = s
		}
	}
	return verdict
}

func ciOf(verdict string) model.CiState {
	switch verdict {
	case "SUCCESS":
		return model.CiSuccess
	case "FAILURE":
		return model.CiFailure
	case "PENDING":
		return model.CiPending
	default:
		return model.CiUnknown
	}
}

// ---- merge and edits ----

// MergePR merges one pull request. The release-train gate (CheckMerge) runs
// first, before any request, and refuses with hubcloseout.ErrMergeBlocked.
// The request must carry a positive number, a 7..64 hex head SHA (GitHub
// merges only while the head still is that commit) and a merge method
// (squash by default); the head branch is never deleted.
func (c *Client) MergePR(ctx context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error {
	if err := hubcloseout.CheckMerge(req); err != nil {
		return err
	}
	method := req.Method
	if method == "" {
		method = supervisorforge.MergeSquash
	}
	if err := validateMerge(req.Number, req.HeadSHA, method); err != nil {
		return err
	}
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.mergePR(ctx, ref, req.Number, req.HeadSHA, method)
}

func validateMerge(number int, sha string, method supervisorforge.MergeMethod) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	if sha == "" {
		return errors.New("hubforge: merge refused: head SHA is empty")
	}
	if !isHexSHA(sha) {
		return errors.New("hubforge: merge refused: head SHA is not a commit id")
	}
	switch method {
	case supervisorforge.MergeSquash, supervisorforge.MergeMerge, supervisorforge.MergeRebase:
		return nil
	}
	return fmt.Errorf("hubforge: merge method %q is not squash, merge or rebase", scrubText(string(method)))
}

func (c *Client) mergePR(ctx context.Context, ref repoRef, number int, sha string, method supervisorforge.MergeMethod) error {
	if err := validateMerge(number, sha, method); err != nil {
		return err
	}
	body := map[string]string{"sha": sha, "merge_method": string(method)}
	var out struct {
		Merged  bool   `json:"merged"`
		Message string `json:"message"`
	}
	if err := c.do(ctx, http.MethodPut, c.repoPath(ref, "/pulls/"+strconv.Itoa(number)+"/merge"), nil, body, &out); err != nil {
		return err
	}
	if !out.Merged {
		return fmt.Errorf("hubforge: GitHub did not merge pull request %d: %s", number, scrubText(out.Message))
	}
	return nil
}

// ---- branch sync ----

const (
	// minRetryAfter and maxRetryAfter bound the back-off a rate-limit answer
	// asks for.
	minRetryAfter = 5 * time.Second
	maxRetryAfter = 15 * time.Minute
	// lowRateLimitRemaining is the X-RateLimit-Remaining ceiling at or below
	// which the client proactively pauses until X-RateLimit-Reset so a reserve
	// remains instead of hammering 403s.
	lowRateLimitRemaining = 50
)

// checkBranch refuses a branch name that is empty, could read as an option,
// or carries control characters or an unsafe path segment.
func checkBranch(branch string) error {
	if branch == "" {
		return errors.New("hubforge: branch name is empty")
	}
	if strings.HasPrefix(branch, "-") {
		return errors.New("hubforge: branch name starts with '-'")
	}
	if strings.IndexFunc(branch, unicode.IsControl) >= 0 {
		return errors.New("hubforge: branch name has control characters")
	}
	for _, seg := range strings.Split(branch, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("hubforge: branch name has an empty or relative path segment")
		}
	}
	return nil
}

// escapeBranch path-escapes each segment of branch, keeping its slashes.
func escapeBranch(branch string) string {
	segs := strings.Split(branch, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// BranchHeadSHA is the commit id branch points at in repo.
func (c *Client) BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error) {
	if err := checkBranch(branch); err != nil {
		return "", err
	}
	ref, err := c.resolve(repo)
	if err != nil {
		return "", err
	}
	var out struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := c.do(ctx, http.MethodGet, c.repoPath(ref, "/git/ref/heads/"+escapeBranch(branch)), nil, nil, &out); err != nil {
		return "", err
	}
	if !isHexSHA(out.Object.SHA) {
		return "", errors.New("hubforge: GitHub returned a branch head that is not a commit id")
	}
	return out.Object.SHA, nil
}

// UpdateBranch merges the base branch into pull request number's head branch
// (a merge commit, never a rebase), only while the head still is
// expectedHeadSHA. A 422 about the expected head is
// supervisorforge.ErrUpdateBranchHeadMismatch, any other 422 is
// supervisorforge.ErrUpdateBranchConflict (wrapping the *APIError), and a
// rate-limit answer is a *supervisorforge.RateLimitError.
func (c *Client) UpdateBranch(ctx context.Context, repo hubstore.Repo, number int, expectedHeadSHA string) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	if !isHexSHA(expectedHeadSHA) {
		return errors.New("hubforge: update-branch refused: expected head SHA is not a commit id")
	}
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	full := c.endpoint(c.repoPath(ref, "/pulls/"+strconv.Itoa(number)+"/update-branch"), nil)
	res, tok, err := c.sendRaw(ctx, http.MethodPut, full, map[string]string{"expected_head_sha": expectedHeadSHA})
	if err != nil {
		return err
	}
	if res.status >= 200 && res.status <= 299 {
		return nil
	}
	apiErr := newAPIError(res.status, res.body, tok)
	if res.status == http.StatusUnprocessableEntity {
		msg := strings.ToLower(apiErr.Message)
		if strings.Contains(msg, "expected head sha") || strings.Contains(msg, "expected_head_sha") {
			return fmt.Errorf("%w: %w", supervisorforge.ErrUpdateBranchHeadMismatch, apiErr)
		}
		return fmt.Errorf("%w: %w", supervisorforge.ErrUpdateBranchConflict, apiErr)
	}
	return apiErr
}

// retryAfter is the wait a rate-limit answer asks for, from Retry-After
// (seconds or an HTTP date) or else X-RateLimit-Reset (epoch seconds),
// clamped to [minRetryAfter, maxRetryAfter].
func retryAfter(h http.Header, now time.Time) time.Duration {
	wait := minRetryAfter
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
			wait = time.Duration(min(secs, int64(maxRetryAfter/time.Second))) * time.Second
		} else if t, err := http.ParseTime(v); err == nil {
			wait = t.Sub(now)
		}
	} else if v := strings.TrimSpace(h.Get("X-RateLimit-Reset")); v != "" {
		if epoch, err := strconv.ParseInt(v, 10, 64); err == nil {
			wait = time.Unix(epoch, 0).Sub(now)
		}
	}
	return min(max(wait, minRetryAfter), maxRetryAfter)
}

// PRFiles is the repo-relative paths pull request number changes.
func (c *Client) PRFiles(ctx context.Context, repo hubstore.Repo, number int) ([]string, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	return c.prFiles(ctx, ref, number)
}

// maxFilePages is GitHub's own ceiling on a pull request's file list (3000).
const maxFilePages = 30

func (c *Client) prFiles(ctx context.Context, ref repoRef, number int) ([]string, error) {
	if err := checkNumber(number); err != nil {
		return nil, err
	}
	q := url.Values{"per_page": {strconv.Itoa(perPage)}}
	files, err := listInto[struct {
		Filename         string `json:"filename"`
		PreviousFilename string `json:"previous_filename"`
	}](c, ctx, c.endpoint(c.repoPath(ref, "/pulls/"+strconv.Itoa(number)+"/files"), q), maxFilePages)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.Filename)
		if f.PreviousFilename != "" && f.PreviousFilename != f.Filename {
			out = append(out, f.PreviousFilename)
		}
	}
	return out, nil
}

// EditPRTitle replaces a pull request's title.
func (c *Client) EditPRTitle(ctx context.Context, repo hubstore.Repo, number int, title string) error {
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.editPRTitle(ctx, ref, number, title)
}

func (c *Client) editPRTitle(ctx context.Context, ref repoRef, number int, title string) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	if strings.TrimSpace(title) == "" {
		return errors.New("hubforge: pull request title is empty")
	}
	return c.patchPR(ctx, ref, number, map[string]string{"title": title})
}

// EditPRBody replaces a pull request's body.
func (c *Client) EditPRBody(ctx context.Context, repo hubstore.Repo, number int, body string) error {
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.editPRBody(ctx, ref, number, body)
}

func (c *Client) editPRBody(ctx context.Context, ref repoRef, number int, body string) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	return c.patchPR(ctx, ref, number, map[string]string{"body": body})
}

func (c *Client) patchPR(ctx context.Context, ref repoRef, number int, fields map[string]string) error {
	return c.do(ctx, http.MethodPatch, c.repoPath(ref, "/pulls/"+strconv.Itoa(number)), nil, fields, nil)
}

// ClosePR closes a pull request, commenting first when comment is non-empty.
func (c *Client) ClosePR(ctx context.Context, repo hubstore.Repo, number int, comment string) error {
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.closePR(ctx, ref, number, comment)
}

func (c *Client) closePR(ctx context.Context, ref repoRef, number int, comment string) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	if comment != "" {
		p := c.repoPath(ref, "/issues/"+strconv.Itoa(number)+"/comments")
		if err := c.do(ctx, http.MethodPost, p, nil, map[string]string{"body": comment}, nil); err != nil {
			return err
		}
	}
	return c.patchPR(ctx, ref, number, map[string]string{"state": "closed"})
}

// ReopenPR reopens a closed pull request.
func (c *Client) ReopenPR(ctx context.Context, repo hubstore.Repo, number int) error {
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.reopenPR(ctx, ref, number)
}

func (c *Client) reopenPR(ctx context.Context, ref repoRef, number int) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	return c.patchPR(ctx, ref, number, map[string]string{"state": "open"})
}

// ---- closeout writes and reads ----

// CIState is the pessimistic CI verdict on exactly headSHA: the newest Actions
// run of each workflow and the combined commit status. model.CiUnknown means no
// check has reported, or every failing run is only held for approval
// (action_required, usual on a bot's Release Please PR: no job ran, so nothing
// failed and a nudge is what starts CI, as ReleasePRManager treats it); a malformed SHA or a failed read is an error (never a
// guessed verdict).
func (c *Client) CIState(ctx context.Context, repo hubstore.Repo, headSHA string) (model.CiState, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return model.CiUnknown, err
	}
	return c.ciState(ctx, ref, headSHA)
}

func (c *Client) ciState(ctx context.Context, ref repoRef, headSHA string) (model.CiState, error) {
	if !isHexSHA(headSHA) {
		return model.CiUnknown, errors.New("hubforge: CI state refused: head SHA is not a commit id")
	}
	verdict, held, err := c.checkVerdict(ctx, ref, headSHA)
	if err != nil {
		return model.CiUnknown, err
	}
	if held {
		return model.CiUnknown, nil
	}
	return ciOf(verdict), nil
}

// MarkReady takes draft pull request number out of draft (GraphQL
// markPullRequestReadyForReview); a pull request already ready is a no-op.
func (c *Client) MarkReady(ctx context.Context, repo hubstore.Repo, number int) error {
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.markReady(ctx, ref, int64(number), "")
}

// MarkPRReady takes draft pull request number out of draft (GraphQL
// markPullRequestReadyForReview) only while its head still matches
// expectedHeadSHA. The head check runs before the already-ready no-op, so a
// moved head always returns supervisorforge.ErrMarkReadyHeadMismatch without
// invoking GraphQL. Note that GitHub's markPullRequestReadyForReview mutation
// accepts only pullRequestId, leaving a narrow TOCTOU window between the REST
// head check and the mutation.
func (c *Client) MarkPRReady(ctx context.Context, repo hubstore.Repo, number int, expectedHeadSHA string) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	if !isHexSHA(expectedHeadSHA) {
		return errors.New("hubforge: mark-ready refused: expected head SHA is not a commit id")
	}
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.markReady(ctx, ref, int64(number), expectedHeadSHA)
}

func (c *Client) markReady(ctx context.Context, ref repoRef, number int64, expectedHeadSHA string) error {
	if number <= 0 {
		return fmt.Errorf("hubforge: pull request number %d is not positive", number)
	}
	var w prWire
	if err := c.do(ctx, http.MethodGet, c.repoPath(ref, "/pulls/"+strconv.FormatInt(number, 10)), nil, nil, &w); err != nil {
		return err
	}
	if expectedHeadSHA != "" && !strings.EqualFold(w.Head.SHA, expectedHeadSHA) {
		return fmt.Errorf("%w: head is %q, expected %q", supervisorforge.ErrMarkReadyHeadMismatch, w.Head.SHA, expectedHeadSHA)
	}
	if !w.Draft {
		return nil
	}
	if w.NodeID == "" {
		return errors.New("hubforge: the pull request has no node id")
	}
	req := map[string]any{
		"query":     "mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }",
		"variables": map[string]string{"id": w.NodeID},
	}
	res, err := c.send(ctx, http.MethodPost, c.graphQLURL(), req)
	if err != nil {
		return err
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := decode(res.body, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("hubforge: marking the pull request ready failed: %s", scrubText(out.Errors[0].Message, res.token))
	}
	return nil
}

// graphQLURL is the GraphQL endpoint of the configured host: api.github.com's
// /graphql, or <host>/api/graphql for GHES (whose API root ends in /api/v3).
func (c *Client) graphQLURL() string {
	gql := strings.TrimSuffix(c.apiURL, "/api/v3")
	if gql != c.apiURL {
		return gql + "/api/graphql"
	}
	return gql + "/graphql"
}

// CreatedPR is a pull request CreatePR opened: its number and web URL.
type CreatedPR struct {
	Number int
	URL    string
}

// CreatePR opens a pull request from head into base (POST /pulls), as a draft
// when draft is set. Title, head and base must be non-empty; the body may be
// empty. A malformed answer from GitHub is an error, never a zero number.
func (c *Client) CreatePR(ctx context.Context, repo hubstore.Repo, head, base, title, body string, draft bool) (*CreatedPR, error) {
	for what, v := range map[string]string{"head": head, "base": base, "title": title} {
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("hubforge: pull request %s is empty", what)
		}
	}
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	req := map[string]any{"title": title, "head": head, "base": base, "body": body, "draft": draft}
	var out struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := c.do(ctx, http.MethodPost, c.repoPath(ref, "/pulls"), nil, req, &out); err != nil {
		return nil, err
	}
	if out.Number <= 0 {
		return nil, errors.New("hubforge: GitHub did not return the opened pull request's number")
	}
	return &CreatedPR{Number: out.Number, URL: out.HTMLURL}, nil
}

// ---- workflow dispatch and rerun ----

// workflowIDPattern is a workflow's file name (build.yml) or numeric id, the
// two forms the dispatch and runs endpoints accept; neither can inject into
// an API path.
var workflowIDPattern = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+\.ya?ml|[0-9]+)$`)

func checkWorkflow(workflow string) error {
	if !workflowIDPattern.MatchString(workflow) || strings.HasPrefix(workflow, ".") {
		return fmt.Errorf("hubforge: %q is not a workflow file name or id", workflow)
	}
	return nil
}

// DispatchWorkflow starts workflow (a file name such as infra_deploy_safe.yml,
// or its numeric id) on ref (a branch or tag) with the given string inputs
// (POST /actions/workflows/{workflow}/dispatches). GitHub answers 204 with no
// run id, so the caller finds the run it started with ListWorkflowFileRuns. The
// call is never repeated by the client: a dispatch is not idempotent.
func (c *Client) DispatchWorkflow(ctx context.Context, repo hubstore.Repo, workflow, ref string, inputs map[string]string) error {
	if err := checkWorkflow(workflow); err != nil {
		return err
	}
	if err := checkBranch(ref); err != nil {
		return err
	}
	rr, err := c.resolve(repo)
	if err != nil {
		return err
	}
	req := map[string]any{"ref": ref}
	if len(inputs) > 0 {
		req["inputs"] = inputs
	}
	p := c.repoPath(rr, "/actions/workflows/"+workflow+"/dispatches")
	return c.do(ctx, http.MethodPost, p, nil, req, nil)
}

// WorkflowRunQuery narrows ListWorkflowFileRuns. Zero fields match everything.
type WorkflowRunQuery struct {
	// Event is the triggering event, e.g. "workflow_dispatch".
	Event string
	// Branch is the run's head branch.
	Branch string
	// HeadSHA is the run's head commit SHA.
	HeadSHA string
	// Since keeps runs created at or after it.
	Since time.Time
}

// workflowListPages is how many pages of 100 ListWorkflowFileRuns reads.
const workflowListPages = 2

// ListWorkflowFileRuns is the runs of workflow (a file name or numeric id),
// newest first, up to 200, narrowed by q. It is how a dispatch whose call
// returned no run id is looked up. A failed read is an error, never an empty
// success.
func (c *Client) ListWorkflowFileRuns(ctx context.Context, repo hubstore.Repo, workflow string, q WorkflowRunQuery) ([]github.WorkflowRun, error) {
	if err := checkWorkflow(workflow); err != nil {
		return nil, err
	}
	if q.Branch != "" {
		if err := checkBranch(q.Branch); err != nil {
			return nil, err
		}
	}
	rr, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	vals := url.Values{"per_page": {strconv.Itoa(perPage)}}
	if q.Event != "" {
		vals.Set("event", q.Event)
	}
	if q.Branch != "" {
		vals.Set("branch", q.Branch)
	}
	if q.HeadSHA != "" {
		vals.Set("head_sha", q.HeadSHA)
	}
	if !q.Since.IsZero() {
		vals.Set("created", ">="+q.Since.UTC().Format(time.RFC3339))
	}
	var runs []runWire
	start := c.endpoint(c.repoPath(rr, "/actions/workflows/"+workflow+"/runs"), vals)
	err = c.pages(ctx, start, workflowListPages, func(body []byte) error {
		var page struct {
			Runs []runWire `json:"workflow_runs"`
		}
		if err := decode(body, &page); err != nil {
			return err
		}
		runs = append(runs, page.Runs...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return toWorkflowRuns(runs), nil
}

// RerunFailedJobs reruns the failed jobs of workflow run runID, and the jobs
// that depend on them (POST /actions/runs/{id}/rerun-failed-jobs). A run that
// is still in progress is refused by GitHub (an *APIError).
func (c *Client) RerunFailedJobs(ctx context.Context, repo hubstore.Repo, runID int64) error {
	return c.rerun(ctx, repo, runID, "/rerun-failed-jobs")
}

// RerunWorkflowRun reruns every job of workflow run runID (POST
// /actions/runs/{id}/rerun), for a run that has no failed job to rerun, such
// as one that ended with no jobs.
func (c *Client) RerunWorkflowRun(ctx context.Context, repo hubstore.Repo, runID int64) error {
	return c.rerun(ctx, repo, runID, "/rerun")
}

func (c *Client) rerun(ctx context.Context, repo hubstore.Repo, runID int64, suffix string) error {
	if runID <= 0 {
		return fmt.Errorf("hubforge: workflow run id %d is not positive", runID)
	}
	rr, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, c.repoPath(rr, "/actions/runs/"+strconv.FormatInt(runID, 10)+suffix), nil, nil, nil)
}

// ---- branch commits ----

// ErrCommitConflict means CommitFile's target moved: the file's blob is no
// longer the one the caller read, or the branch head moved under the write.
// Nothing was committed; read the file again and decide.
var ErrCommitConflict = errors.New("hubforge: the file changed since it was read")

// RepoFile is one file as GetFile read it.
type RepoFile struct {
	Path string
	// Content is the decoded file.
	Content []byte
	// BlobSHA is the file's blob id, which CommitFile needs to replace it.
	BlobSHA string
}

// checkRepoPath refuses a repo-relative file path that is empty, absolute,
// relative-escaping or carries control characters.
func checkRepoPath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("hubforge: file path %q is not a repo-relative file", p)
	}
	if strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return errors.New("hubforge: file path has control characters")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("hubforge: file path has an empty or relative segment")
		}
	}
	return nil
}

// GetFile reads the file at p on ref (a branch, tag or commit) from the
// contents API. A directory, a symlink or a file too large for the API
// (over 1 MB) is an error.
func (c *Client) GetFile(ctx context.Context, repo hubstore.Repo, ref, p string) (*RepoFile, error) {
	if err := checkRepoPath(p); err != nil {
		return nil, err
	}
	if err := checkBranch(ref); err != nil {
		return nil, err
	}
	rr, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	var out struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		SHA      string `json:"sha"`
	}
	q := url.Values{"ref": {ref}}
	if err := c.do(ctx, http.MethodGet, c.repoPath(rr, "/contents/"+escapeBranch(p)), q, nil, &out); err != nil {
		return nil, err
	}
	if out.Type != "file" || out.Encoding != "base64" || !isHexSHA(out.SHA) {
		return nil, fmt.Errorf("hubforge: %s is not a readable file on %s", p, ref)
	}
	data, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(out.Content))
	if err != nil {
		return nil, errors.New("hubforge: a GitHub file body is unreadable")
	}
	return &RepoFile{Path: p, Content: data, BlobSHA: out.SHA}, nil
}

// ReadRepoFile reads the file at path on ref (a branch, tag or commit) from
// repo. A 404 Not Found is returned as (nil, false, nil); any other error
// (including a non-file entry or server error) is returned as (nil, false, err).
func (c *Client) ReadRepoFile(ctx context.Context, repo hubstore.Repo, ref, path string) (data []byte, found bool, err error) {
	f, err := c.GetFile(ctx, repo, ref, path)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return nil, false, nil
		}
		return nil, false, err
	}
	return f.Content, true, nil
}

// CreateEmptyCommit creates an empty commit on branch whose sole parent is
// expectedHeadSHA (reusing its tree) and fast-forwards refs/heads/<branch>
// with force: false. Author and committer are omitted so GitHub App commits
// are web-flow signed. A 422 Unprocessable Entity on ref update is wrapped
// with ErrCommitConflict.
func (c *Client) CreateEmptyCommit(ctx context.Context, repo hubstore.Repo, branch, expectedHeadSHA, message string) (string, error) {
	if err := checkBranch(branch); err != nil {
		return "", err
	}
	if !isHexSHA(expectedHeadSHA) {
		return "", errors.New("hubforge: empty commit refused: expected head SHA is not a commit id")
	}
	if strings.TrimSpace(message) == "" {
		return "", errors.New("hubforge: commit message is empty")
	}
	rr, err := c.resolve(repo)
	if err != nil {
		return "", err
	}
	var parent struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := c.do(ctx, http.MethodGet, c.repoPath(rr, "/git/commits/"+expectedHeadSHA), nil, nil, &parent); err != nil {
		return "", err
	}
	if !isHexSHA(parent.Tree.SHA) {
		return "", errors.New("hubforge: GitHub returned a commit without a valid tree id")
	}
	createReq := struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}{
		Message: message,
		Tree:    parent.Tree.SHA,
		Parents: []string{expectedHeadSHA},
	}
	var created struct {
		SHA string `json:"sha"`
	}
	if err := c.do(ctx, http.MethodPost, c.repoPath(rr, "/git/commits"), nil, createReq, &created); err != nil {
		return "", err
	}
	if !isHexSHA(created.SHA) {
		return "", errors.New("hubforge: GitHub returned a created commit that is not a commit id")
	}
	patchReq := struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}{
		SHA:   created.SHA,
		Force: false,
	}
	full := c.endpoint(c.repoPath(rr, "/git/refs/heads/"+escapeBranch(branch)), nil)
	res, tok, err := c.sendRaw(ctx, http.MethodPatch, full, patchReq)
	if err != nil {
		return "", err
	}
	if res.status < 200 || res.status > 299 {
		apiErr := newAPIError(res.status, res.body, tok)
		if res.status == http.StatusUnprocessableEntity {
			return "", fmt.Errorf("%w: %w", ErrCommitConflict, apiErr)
		}
		return "", apiErr
	}
	return created.SHA, nil
}

// CommitFile commits content as the whole of file p on branch with message
// (PUT /contents/{path}) and returns the new commit's id. blobSHA is the blob
// of the version being replaced (RepoFile.BlobSHA), so a file that changed
// since it was read is ErrCommitConflict and nothing is written; an empty
// blobSHA creates a new file. The branch must exist; the commit is made by
// the forge credential and never forced.
func (c *Client) CommitFile(ctx context.Context, repo hubstore.Repo, branch, p, message string, content []byte, blobSHA string) (string, error) {
	if err := checkBranch(branch); err != nil {
		return "", err
	}
	if err := checkRepoPath(p); err != nil {
		return "", err
	}
	if strings.TrimSpace(message) == "" {
		return "", errors.New("hubforge: commit message is empty")
	}
	if blobSHA != "" && !isHexSHA(blobSHA) {
		return "", errors.New("hubforge: commit refused: blob SHA is not an object id")
	}
	rr, err := c.resolve(repo)
	if err != nil {
		return "", err
	}
	req := map[string]string{
		"message": message, "branch": branch,
		"content": base64.StdEncoding.EncodeToString(content),
	}
	if blobSHA != "" {
		req["sha"] = blobSHA
	}
	full := c.endpoint(c.repoPath(rr, "/contents/"+escapeBranch(p)), nil)
	res, tok, err := c.sendRaw(ctx, http.MethodPut, full, req)
	if err != nil {
		return "", err
	}
	if res.status < 200 || res.status > 299 {
		apiErr := newAPIError(res.status, res.body, tok)
		if res.status == http.StatusConflict {
			return "", fmt.Errorf("%w: %w", ErrCommitConflict, apiErr)
		}
		return "", apiErr
	}
	var out struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := decode(res.body, &out); err != nil {
		return "", err
	}
	if !isHexSHA(out.Commit.SHA) {
		return "", errors.New("hubforge: GitHub returned a commit that is not a commit id")
	}
	return out.Commit.SHA, nil
}

// ---- revert pull request ----

// ErrRevertConflict means the commit does not revert cleanly on its base
// branch; no branch was pushed and no pull request opened. The wrapped
// message names the conflicting files.
var ErrRevertConflict = errors.New("hubforge: the revert conflicts")

// CommitReverter reverts one commit onto a new branch of the forge repository;
// *hubcloseout.Mirrors is the production one.
type CommitReverter interface {
	RevertCommit(ctx context.Context, repo hubstore.Repo, req hubcloseout.RevertRequest) (hubcloseout.RevertResult, error)
}

// RevertPRRequest is one revert pull request to open.
type RevertPRRequest struct {
	// Commit is the commit to revert: the merge (or squash) commit on Base.
	Commit string
	// Base is the branch the commit is on and the pull request targets.
	Base string
	// Branch is the branch the revert is pushed to and the pull request is
	// opened from. Its name is the idempotency key: see OpenRevertPR.
	Branch string
	Title  string
	Body   string
}

// OpenRevertPR opens one pull request that reverts req.Commit, so everything
// the commit changed goes back together. It first looks for an open pull
// request from req.Branch and returns that one unchanged, so a caller that
// restarted after opening it adopts it instead of opening a second. Otherwise
// it has rev push the revert to req.Branch (reusing a branch an earlier try
// already pushed) and opens the pull request. A revert that conflicts is
// ErrRevertConflict, with nothing pushed or opened.
func (c *Client) OpenRevertPR(ctx context.Context, repo hubstore.Repo, rev CommitReverter, req RevertPRRequest) (*CreatedPR, error) {
	if rev == nil {
		return nil, errors.New("hubforge: revert pull request needs a reverter")
	}
	if err := checkBranch(req.Branch); err != nil {
		return nil, err
	}
	if err := checkBranch(req.Base); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Title) == "" {
		return nil, errors.New("hubforge: pull request title is empty")
	}
	rr, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	var open []prWire
	q := url.Values{"state": {"open"}, "head": {rr.owner + ":" + req.Branch}, "per_page": {"2"}}
	if err := c.do(ctx, http.MethodGet, c.repoPath(rr, "/pulls"), q, nil, &open); err != nil {
		return nil, err
	}
	for _, w := range open {
		if w.Number > 0 && w.Head.Ref == req.Branch {
			return &CreatedPR{Number: w.Number, URL: w.HTMLURL}, nil
		}
	}
	res, err := rev.RevertCommit(ctx, repo, hubcloseout.RevertRequest{Commit: req.Commit, Base: req.Base, Branch: req.Branch})
	if err != nil {
		return nil, err
	}
	if res.Conflict {
		return nil, fmt.Errorf("%w: %s", ErrRevertConflict, strings.Join(res.Files, ", "))
	}
	return c.CreatePR(ctx, repo, req.Branch, req.Base, req.Title, req.Body, false)
}

// ---- releases ----

type releaseWire struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		URL    string `json:"browser_download_url"`
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	} `json:"assets"`
}

func checkTag(tag string) error {
	if tag == "" || strings.HasPrefix(tag, "-") || strings.IndexFunc(tag, unicode.IsControl) >= 0 {
		return errors.New("hubforge: release tag is not usable")
	}
	return nil
}

// ViewRelease reads the release tagged tag.
func (c *Client) ViewRelease(ctx context.Context, repo hubstore.Repo, tag string) (*supervisorforge.ReleaseView, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	return c.viewRelease(ctx, ref, tag)
}

func (c *Client) readRelease(ctx context.Context, ref repoRef, tag string) (releaseWire, error) {
	var rel releaseWire
	if err := checkTag(tag); err != nil {
		return rel, err
	}
	err := c.do(ctx, http.MethodGet, c.repoPath(ref, "/releases/tags/"+url.PathEscape(tag)), nil, nil, &rel)
	return rel, err
}

func (c *Client) viewRelease(ctx context.Context, ref repoRef, tag string) (*supervisorforge.ReleaseView, error) {
	rel, err := c.readRelease(ctx, ref, tag)
	if err != nil {
		return nil, err
	}
	view := &supervisorforge.ReleaseView{
		TagName: rel.TagName, Draft: rel.Draft, Prerelease: rel.Prerelease, Assets: []supervisorforge.ReleaseAsset{},
	}
	for _, a := range rel.Assets {
		view.Assets = append(view.Assets, supervisorforge.ReleaseAsset{Name: a.Name, URL: a.URL, Digest: a.Digest})
	}
	return view, nil
}

// DownloadReleaseAsset downloads the assets of release tag whose names match
// the glob pattern into destDir, never overwriting a file. The asset is
// fetched from the API (Accept: application/octet-stream), which redirects to
// signed object storage; the redirect target never sees the Authorization
// header.
func (c *Client) DownloadReleaseAsset(ctx context.Context, repo hubstore.Repo, tag, pattern, destDir string) error {
	ref, err := c.resolve(repo)
	if err != nil {
		return err
	}
	return c.downloadReleaseAsset(ctx, ref, tag, pattern, destDir)
}

func (c *Client) downloadReleaseAsset(ctx context.Context, ref repoRef, tag, pattern, destDir string) error {
	if pattern == "" || destDir == "" {
		return errors.New("hubforge: release download needs a pattern and a destination directory")
	}
	if _, err := path.Match(pattern, ""); err != nil {
		return errors.New("hubforge: release download pattern is malformed")
	}
	if info, err := os.Stat(destDir); err != nil || !info.IsDir() {
		return errors.New("hubforge: release download destination is not a directory")
	}
	rel, err := c.readRelease(ctx, ref, tag)
	if err != nil {
		return err
	}
	matched := 0
	for _, a := range rel.Assets {
		if ok, _ := path.Match(pattern, a.Name); !ok {
			continue
		}
		matched++
		if !safeBasename(a.Name) {
			return fmt.Errorf("hubforge: release asset name %q is not a safe file name", scrubText(a.Name))
		}
		if a.ID <= 0 {
			return errors.New("hubforge: release asset has no id")
		}
		if err := c.downloadAsset(ctx, ref, a.ID, filepath.Join(destDir, a.Name)); err != nil {
			return err
		}
	}
	if matched == 0 {
		return fmt.Errorf("hubforge: no asset of release %q matches %q", scrubText(tag), scrubText(pattern))
	}
	return nil
}

// safeBasename reports whether name is a plain file name: no separators, no
// traversal, no control characters, not option-shaped.
func safeBasename(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "-") &&
		!strings.ContainsAny(name, `/\`) && strings.IndexFunc(name, unicode.IsControl) < 0 &&
		filepath.Base(name) == name
}

func (c *Client) downloadAsset(ctx context.Context, ref repoRef, id int64, dest string) error {
	if err := c.checkRateLimit(); err != nil {
		return err
	}
	tok, err := c.src.Token(ctx)
	if err != nil {
		return err
	}
	full := c.endpoint(c.repoPath(ref, "/releases/assets/"+strconv.FormatInt(id, 10)), nil)
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
		if err != nil {
			return scrubErr("building the asset request", err, tok)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("X-GitHub-Api-Version", apiVersion)
		req.Header.Set("User-Agent", userAgent)
		if resp, err = c.dl.Do(req); err != nil {
			return scrubErr("downloading a release asset", err, tok)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			if inv, ok := c.src.(invalidator); ok {
				_ = resp.Body.Close()
				inv.Invalidate(tok)
				if tok, err = c.src.Token(ctx); err != nil {
					return err
				}
				continue
			}
		}
		break
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		apiErr := newAPIError(resp.StatusCode, body, tok)
		if isRateLimitStatus(resp.StatusCode, resp.Header, apiErr) {
			now := c.clock()
			wait := retryAfter(resp.Header, now)
			c.noteRateLimit(now.Add(wait), apiErr)
			return &supervisorforge.RateLimitError{RetryAfter: wait, Err: apiErr}
		}
		return apiErr
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return scrubErr("creating the asset file", err)
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxAssetBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxAssetBytes {
		err = errors.New("the asset is too large")
	}
	if err != nil {
		_ = os.Remove(dest)
		return scrubErr("writing the asset file", err, tok)
	}
	return nil
}

// ErrArtifactNotFound means no non-expired workflow artifact with the requested
// name (or no matching entry inside its zip archive) was found.
var ErrArtifactNotFound = errors.New("hubforge: workflow artifact not found")

// ReadWorkflowArtifactFile downloads the newest non-expired Actions artifact
// named artifactName from workflow run runID and extracts entryName from its
// zip archive. Zip downloads are bounded to 4 MiB, extracted entries to 2 MiB,
// redirects to foreign hosts strip Authorization, and zip-slip or symlink
// entries are rejected.
func (c *Client) ReadWorkflowArtifactFile(ctx context.Context, repo hubstore.Repo, runID int64, artifactName, entryName string) ([]byte, error) {
	if runID <= 0 {
		return nil, errors.New("hubforge: workflow run id must be positive")
	}
	if strings.TrimSpace(artifactName) == "" {
		return nil, errors.New("hubforge: workflow artifact name is empty")
	}
	if err := checkRepoPath(entryName); err != nil {
		return nil, err
	}
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	type artifactWire struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		Expired   bool   `json:"expired"`
		CreatedAt string `json:"created_at"`
	}
	q := url.Values{"per_page": {strconv.Itoa(perPage)}}
	var chosen *artifactWire
	var chosenAt time.Time
	err = c.pages(ctx, c.endpoint(c.repoPath(ref, "/actions/runs/"+strconv.FormatInt(runID, 10)+"/artifacts"), q), artifactListPages, func(body []byte) error {
		var page struct {
			Artifacts []artifactWire `json:"artifacts"`
		}
		if err := decode(body, &page); err != nil {
			return err
		}
		for i := range page.Artifacts {
			a := page.Artifacts[i]
			if a.Expired || a.Name != artifactName || a.ID <= 0 {
				continue
			}
			t, _ := time.Parse(time.RFC3339, a.CreatedAt)
			if chosen == nil || t.After(chosenAt) || (t.Equal(chosenAt) && a.ID > chosen.ID) {
				cp := a
				chosen = &cp
				chosenAt = t
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if chosen == nil {
		return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, artifactName)
	}
	zipBytes, err := c.downloadWorkflowArtifactZip(ctx, ref, chosen.ID)
	if err != nil {
		return nil, err
	}
	return extractArtifactZipEntry(zipBytes, artifactName, entryName)
}

func (c *Client) downloadWorkflowArtifactZip(ctx context.Context, ref repoRef, artifactID int64) ([]byte, error) {
	if err := c.checkRateLimit(); err != nil {
		return nil, err
	}
	tok, err := c.src.Token(ctx)
	if err != nil {
		return nil, err
	}
	full := c.endpoint(c.repoPath(ref, "/actions/artifacts/"+strconv.FormatInt(artifactID, 10)+"/zip"), nil)
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
		if err != nil {
			return nil, scrubErr("building the artifact request", err, tok)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", apiVersion)
		req.Header.Set("User-Agent", userAgent)
		if resp, err = c.dl.Do(req); err != nil {
			return nil, scrubErr("downloading a workflow artifact", err, tok)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			if inv, ok := c.src.(invalidator); ok {
				_ = resp.Body.Close()
				inv.Invalidate(tok)
				if tok, err = c.src.Token(ctx); err != nil {
					return nil, err
				}
				continue
			}
		}
		break
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		apiErr := newAPIError(resp.StatusCode, body, tok)
		if isRateLimitStatus(resp.StatusCode, resp.Header, apiErr) {
			now := c.clock()
			wait := retryAfter(resp.Header, now)
			c.noteRateLimit(now.Add(wait), apiErr)
			return nil, &supervisorforge.RateLimitError{RetryAfter: wait, Err: apiErr}
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			return nil, fmt.Errorf("%w: %w", ErrArtifactNotFound, apiErr)
		}
		return nil, apiErr
	}
	zipBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxArtifactZipBytes+1))
	if err != nil {
		return nil, scrubErr("reading a workflow artifact", err, tok)
	}
	if len(zipBytes) > maxArtifactZipBytes {
		return nil, errors.New("hubforge: workflow artifact zip exceeds maximum size")
	}
	return zipBytes, nil
}

func extractArtifactZipEntry(zipBytes []byte, artifactName, entryName string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return nil, fmt.Errorf("hubforge: invalid workflow artifact zip: %w", err)
	}
	var target *zip.File
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("hubforge: workflow artifact zip contains symlink %q", f.Name)
		}
		if err := checkArtifactZipEntryPath(f.Name); err != nil {
			return nil, err
		}
		cleanName := strings.TrimPrefix(f.Name, "./")
		if cleanName == entryName {
			if f.FileInfo().IsDir() {
				return nil, fmt.Errorf("hubforge: workflow artifact entry %q is a directory", entryName)
			}
			target = f
		}
	}
	if target == nil {
		return nil, fmt.Errorf("%w: entry %s in %s", ErrArtifactNotFound, entryName, artifactName)
	}
	if target.UncompressedSize64 > maxArtifactEntryBytes {
		return nil, errors.New("hubforge: workflow artifact entry exceeds maximum size")
	}
	rc, err := target.Open()
	if err != nil {
		return nil, fmt.Errorf("hubforge: opening workflow artifact entry %q: %w", entryName, err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, maxArtifactEntryBytes+1))
	if err != nil {
		return nil, fmt.Errorf("hubforge: reading workflow artifact entry %q: %w", entryName, err)
	}
	if len(data) > maxArtifactEntryBytes {
		return nil, errors.New("hubforge: workflow artifact entry exceeds maximum size")
	}
	return data, nil
}

func checkArtifactZipEntryPath(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return fmt.Errorf("hubforge: unsafe workflow artifact zip entry %q", name)
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("hubforge: unsafe workflow artifact zip entry %q", name)
	}
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/")
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return fmt.Errorf("hubforge: unsafe workflow artifact zip entry %q", name)
		}
	}
	return nil
}

// stripAuthOnForeignRedirect drops Authorization from a redirected request
// once any hop has left the original host or scheme, and stays dropped for the
// rest of the chain.
func stripAuthOnForeignRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errors.New("hubforge: too many redirects")
	}
	origin := via[0].URL
	foreign := req.URL.Scheme != origin.Scheme || req.URL.Host != origin.Host
	for _, v := range via {
		if v.URL.Scheme != origin.Scheme || v.URL.Host != origin.Host {
			foreign = true
		}
	}
	if foreign {
		req.Header.Del("Authorization")
	}
	return nil
}

// ---- adapters ----

// PullRequestsAdapter is the Client as hubserver.PullRequests: it lists open
// pull requests and merges one after the release-train gate. It satisfies
// that interface structurally, without importing hubserver.
type PullRequestsAdapter struct{ c *Client }

// PullRequests is the hubserver.PullRequests view of c.
func (c *Client) PullRequests() *PullRequestsAdapter { return &PullRequestsAdapter{c: c} }

// ListOpenPRs lists repo's open pull requests, unfiltered.
func (a *PullRequestsAdapter) ListOpenPRs(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	return a.c.ListOpenPRs(ctx, repo, nil, nil)
}

// ListOpenPRSummaries lists repo's open pull requests from the /pulls list
// alone (no per-PR detail or check reads), unfiltered.
func (a *PullRequestsAdapter) ListOpenPRSummaries(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	return a.c.ListOpenPRSummaries(ctx, repo)
}

// MergePR applies hubcloseout.CheckMerge before any HTTP, then merges.
func (a *PullRequestsAdapter) MergePR(ctx context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error {
	return a.c.MergePR(ctx, repo, req)
}

// BranchHeadSHA is the commit id branch points at in repo.
func (a *PullRequestsAdapter) BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error) {
	return a.c.BranchHeadSHA(ctx, repo, branch)
}

// UpdateBranch merges the base branch into pull request number's branch while
// its head still is expectedHeadSHA.
func (a *PullRequestsAdapter) UpdateBranch(ctx context.Context, repo hubstore.Repo, number int, expectedHeadSHA string) error {
	return a.c.UpdateBranch(ctx, repo, number, expectedHeadSHA)
}

// MarkPRReady marks pull request number ready for review while its head still
// matches expectedHeadSHA.
func (a *PullRequestsAdapter) MarkPRReady(ctx context.Context, repo hubstore.Repo, number int, expectedHeadSHA string) error {
	return a.c.MarkPRReady(ctx, repo, number, expectedHeadSHA)
}

// GetPR reads one pull request, hydrated when open; see Client.GetPR.
func (a *PullRequestsAdapter) GetPR(ctx context.Context, repo hubstore.Repo, number int) (supervisorforge.PRSummary, string, bool, error) {
	return a.c.GetPR(ctx, repo, number)
}

// HydratePRs hydrates only the given pull requests; see Client.HydratePRs.
func (a *PullRequestsAdapter) HydratePRs(ctx context.Context, repo hubstore.Repo, prs []supervisorforge.PRSummary) ([]supervisorforge.PRSummary, error) {
	return a.c.HydratePRs(ctx, repo, prs)
}

// WorkflowRunsForSHA is every workflow run whose head commit is exactly sha.
func (a *PullRequestsAdapter) WorkflowRunsForSHA(ctx context.Context, repo hubstore.Repo, sha string) ([]github.WorkflowRun, error) {
	return a.c.WorkflowRunsForSHA(ctx, repo, sha)
}

// ViewRelease reads the release tagged tag.
func (a *PullRequestsAdapter) ViewRelease(ctx context.Context, repo hubstore.Repo, tag string) (*supervisorforge.ReleaseView, error) {
	return a.c.ViewRelease(ctx, repo, tag)
}

// ClosePR closes pull request number, first posting comment when non-empty.
func (a *PullRequestsAdapter) ClosePR(ctx context.Context, repo hubstore.Repo, number int, comment string) error {
	return a.c.ClosePR(ctx, repo, number, comment)
}

// ReopenPR reopens a closed pull request number.
func (a *PullRequestsAdapter) ReopenPR(ctx context.Context, repo hubstore.Repo, number int) error {
	return a.c.ReopenPR(ctx, repo, number)
}

// CIState is the pessimistic CI verdict on exactly headSHA.
func (a *PullRequestsAdapter) CIState(ctx context.Context, repo hubstore.Repo, headSHA string) (model.CiState, error) {
	return a.c.CIState(ctx, repo, headSHA)
}

// PRFiles is the repo-relative paths pull request number changes.
func (a *PullRequestsAdapter) PRFiles(ctx context.Context, repo hubstore.Repo, number int) ([]string, error) {
	return a.c.PRFiles(ctx, repo, number)
}

// ReadRepoFile reads the file at path on ref from repo; a 404 is (nil, false, nil).
func (a *PullRequestsAdapter) ReadRepoFile(ctx context.Context, repo hubstore.Repo, ref, path string) ([]byte, bool, error) {
	return a.c.ReadRepoFile(ctx, repo, ref, path)
}

// SupervisorClient is the supervisorforge.Client for repo (for
// hubsupervisor.DirectForges). The repoRoot arguments of its methods are
// ignored: nothing is cloned. It fails when repo has no valid owner/repo or is
// outside the allowlist.
func (c *Client) SupervisorClient(repo hubstore.Repo) (supervisorforge.Client, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	return &supervisorAdapter{c: c, ref: ref}, nil
}

type supervisorAdapter struct {
	c   *Client
	ref repoRef
}

var _ supervisorforge.Client = (*supervisorAdapter)(nil)

func (s *supervisorAdapter) ListOpenPRs(ctx context.Context, _ string, authors, labels []string) ([]supervisorforge.PRSummary, error) {
	return s.c.listOpenPRs(ctx, s.ref, authors, labels)
}

func (s *supervisorAdapter) PRFiles(ctx context.Context, _ string, number int) ([]string, error) {
	return s.c.prFiles(ctx, s.ref, number)
}

func (s *supervisorAdapter) EditPRTitle(ctx context.Context, _ string, number int, title string) error {
	return s.c.editPRTitle(ctx, s.ref, number, title)
}

func (s *supervisorAdapter) EditPRBody(ctx context.Context, _ string, number int, body string) error {
	return s.c.editPRBody(ctx, s.ref, number, body)
}

func (s *supervisorAdapter) MergePR(ctx context.Context, _ string, number int, headSHA string, method supervisorforge.MergeMethod) error {
	return s.c.mergePR(ctx, s.ref, number, headSHA, method)
}

func (s *supervisorAdapter) ClosePR(ctx context.Context, _ string, number int, comment string) error {
	return s.c.closePR(ctx, s.ref, number, comment)
}

func (s *supervisorAdapter) ReopenPR(ctx context.Context, _ string, number int) error {
	return s.c.reopenPR(ctx, s.ref, number)
}

func (s *supervisorAdapter) ViewRelease(ctx context.Context, _ string, tag string) (*supervisorforge.ReleaseView, error) {
	return s.c.viewRelease(ctx, s.ref, tag)
}

func (s *supervisorAdapter) DownloadReleaseAsset(ctx context.Context, _ string, tag, pattern, destDir string) error {
	return s.c.downloadReleaseAsset(ctx, s.ref, tag, pattern, destDir)
}

// ForgeFor is the forge.Forge for repo (for hubcloseout.Runner). Its methods
// carry no context, so each call is bounded by the configured timeout alone.
// Like every forge.Forge it has no merge.
func (c *Client) ForgeFor(repo hubstore.Repo) (forge.Forge, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	return &forgeAdapter{c: c, ref: ref}, nil
}

// forgeAdapter is the forge.Forge over REST for one repository.
type forgeAdapter struct {
	c   *Client
	ref repoRef
}

var _ forge.Forge = (*forgeAdapter)(nil)

// Name is forge.GitHubType.
func (f *forgeAdapter) Name() string { return forge.GitHubType }

// RateLimitWait is the remaining installation-wide rate-limit backoff on the
// underlying client, or 0 when requests may proceed.
func (f *forgeAdapter) RateLimitWait() time.Duration { return f.c.rateLimitWait() }

func toModelPR(w prWire) model.PullRequest {
	pr := model.NewPullRequest(int64(w.Number))
	pr.URL = w.HTMLURL
	pr.State = w.prState()
	pr.HeadSHA = w.Head.SHA
	pr.IsDraft = w.Draft
	pr.Commits = int64(w.Commits)
	if t, err := time.Parse(time.RFC3339, w.CreatedAt); err == nil {
		pr.CreatedAt = t
	}
	if pr.State == model.PrMerged {
		pr.MergeSHA = w.MergeCommit
	}
	return pr
}

// PullRequestForBranch is the most recently updated pull request whose head is
// branch, or nil (also when the read fails).
func (f *forgeAdapter) PullRequestForBranch(branch string) *model.PullRequest {
	if branch == "" {
		return nil
	}
	q := url.Values{
		"state": {"all"}, "head": {f.ref.owner + ":" + branch},
		"sort": {"updated"}, "direction": {"desc"}, "per_page": {"10"},
	}
	var list []prWire
	if err := f.c.do(context.Background(), http.MethodGet, f.c.repoPath(f.ref, "/pulls"), q, nil, &list); err != nil || len(list) == 0 {
		return nil
	}
	pr := toModelPR(list[0])
	return &pr
}

// Refresh re-reads pr (its state, review standing and commits) and, while it is
// open, attaches a CI verdict; a named requiredChecks list judges only those
// checks. When the read fails pr is returned as given.
func (f *forgeAdapter) Refresh(pr model.PullRequest, branch string, requiredChecks []string) model.PullRequest {
	ctx := context.Background()
	number := strconv.FormatInt(pr.Number, 10)
	var detail prWire
	if pr.Number <= 0 || f.c.do(ctx, http.MethodGet, f.c.repoPath(f.ref, "/pulls/"+number), nil, nil, &detail) != nil {
		return pr
	}
	cur := toModelPR(detail)
	cur.ReviewDecision, cur.ChangesRequested, cur.ForeignCommits = pr.ReviewDecision, pr.ChangesRequested, pr.ForeignCommits
	if reviews, err := f.reviews(ctx, pr.Number); err == nil {
		cur.ReviewDecision, cur.ChangesRequested = reviewStanding(reviews)
	}
	if detail.User != nil {
		q := url.Values{"per_page": {strconv.Itoa(perPage)}}
		commits, err := listInto[struct {
			Author *userWire `json:"author"`
		}](f.c, ctx, f.c.endpoint(f.c.repoPath(f.ref, "/pulls/"+number+"/commits"), q), 3)
		if err == nil {
			cur.ForeignCommits = foreignCommits(commits, detail.User.Login)
		}
	}
	if cur.State != model.PrOpen {
		return cur
	}
	if forge.NamedChecks(requiredChecks) {
		cur.CI = f.requiredCI(ctx, cur.HeadSHA, requiredChecks)
	} else {
		cur.CI = f.CIState(cur.HeadSHA, branch)
	}
	return cur
}

func foreignCommits(commits []struct {
	Author *userWire `json:"author"`
}, prAuthor string) int64 {
	var n int64
	for _, c := range commits {
		if prAuthor != "" && c.Author != nil && c.Author.Login != "" && c.Author.Login != prAuthor {
			n++
		}
	}
	return n
}

type reviewWire struct {
	ID          int64    `json:"id"`
	User        userWire `json:"user"`
	Body        string   `json:"body"`
	State       string   `json:"state"`
	SubmittedAt string   `json:"submitted_at"`
}

func (f *forgeAdapter) reviews(ctx context.Context, number int64) ([]reviewWire, error) {
	q := url.Values{"per_page": {strconv.Itoa(perPage)}}
	return listInto[reviewWire](f.c, ctx, f.c.endpoint(f.c.repoPath(f.ref, "/pulls/"+strconv.FormatInt(number, 10)+"/reviews"), q), 10)
}

// reviewStanding is the review decision (CHANGES_REQUESTED over APPROVED, from
// each reviewer's latest standing review) and the number of CHANGES_REQUESTED
// reviews.
func reviewStanding(reviews []reviewWire) (decision string, changesRequested int64) {
	latest := map[string]string{}
	for _, r := range reviews {
		if r.State == forge.ReviewChangesRequested {
			changesRequested++
		}
		switch r.State {
		case "APPROVED", forge.ReviewChangesRequested:
			latest[r.User.Login] = r.State
		case "DISMISSED":
			delete(latest, r.User.Login)
		}
	}
	for _, s := range latest {
		if s == forge.ReviewChangesRequested {
			return s, changesRequested
		}
	}
	for _, s := range latest {
		if s == "APPROVED" {
			return s, changesRequested
		}
	}
	return "", changesRequested
}

// requiredCI judges headSHA by the named checks only: an Actions workflow (by
// name, its newest run counting) or a commit status context. A named check
// that has not reported is pending; when none has, the verdict is unknown.
func (f *forgeAdapter) requiredCI(ctx context.Context, headSHA string, required []string) model.CiState {
	if !isHexSHA(headSHA) {
		return model.CiUnknown
	}
	found := map[string][]model.CiState{}
	if runs, err := f.c.runsForSHA(ctx, f.ref, headSHA, 4); err == nil {
		newest := map[string]runWire{}
		for _, r := range runs {
			if !slices.Contains(required, r.Name) {
				continue
			}
			if prev, ok := newest[r.Name]; !ok || r.ID > prev.ID {
				newest[r.Name] = r
			}
		}
		for name, r := range newest {
			found[name] = append(found[name], ciOf(runState(r.Status, r.Conclusion)))
		}
	}
	if combined, err := f.c.combinedStatus(ctx, f.ref, headSHA); err == nil {
		for _, s := range combined.Statuses {
			if slices.Contains(required, s.Context) {
				found[s.Context] = append(found[s.Context], ciOf(statusVerdict(s.State)))
			}
		}
	}
	if len(found) == 0 {
		return model.CiUnknown
	}
	states := []model.CiState{}
	for _, name := range required {
		reported, ok := found[name]
		if !ok {
			states = append(states, model.CiPending)
			continue
		}
		states = append(states, reported...)
	}
	return github.WorstCIState(states)
}

// CreatePullRequest opens the pull request (a draft when opts.Draft), then
// applies its review metadata; a metadata failure is a *forge.MetadataError
// returned with the opened pull request.
func (f *forgeAdapter) CreatePullRequest(opts forge.CreatePROptions) (*model.PullRequest, error) {
	ctx := context.Background()
	body := map[string]any{"title": opts.Title, "head": opts.Head, "base": opts.Base, "body": opts.Body, "draft": opts.Draft}
	var w prWire
	if err := f.c.do(ctx, http.MethodPost, f.c.repoPath(f.ref, "/pulls"), nil, body, &w); err != nil {
		return nil, err
	}
	pr := toModelPR(w)
	if err := f.ApplyReviewMetadata(pr.Number, opts.Reviewers, opts.Teams, opts.Labels); err != nil {
		return &pr, &forge.MetadataError{Err: err}
	}
	return &pr, nil
}

// MarkReady takes a draft pull request out of draft. REST cannot do this, so
// it uses the GraphQL mutation; a pull request already ready is a no-op.
func (f *forgeAdapter) MarkReady(number int64) error {
	return f.c.markReady(context.Background(), f.ref, number, "")
}

// ApplyReviewMetadata requests reviewers and teams (org/team slugs) and adds
// labels. Nothing to apply is no request.
func (f *forgeAdapter) ApplyReviewMetadata(number int64, reviewers, teams, labels []string) error {
	ctx := context.Background()
	n := strconv.FormatInt(number, 10)
	var errs []error
	if len(reviewers) > 0 || len(teams) > 0 {
		body := map[string][]string{}
		if len(reviewers) > 0 {
			body["reviewers"] = reviewers
		}
		if len(teams) > 0 {
			slugs := make([]string, 0, len(teams))
			for _, t := range teams {
				slugs = append(slugs, t[strings.LastIndex(t, "/")+1:])
			}
			body["team_reviewers"] = slugs
		}
		errs = append(errs, f.c.do(ctx, http.MethodPost, f.c.repoPath(f.ref, "/pulls/"+n+"/requested_reviewers"), nil, body, nil))
	}
	if len(labels) > 0 {
		errs = append(errs, f.c.do(ctx, http.MethodPost, f.c.repoPath(f.ref, "/issues/"+n+"/labels"), nil, map[string][]string{"labels": labels}, nil))
	}
	return errors.Join(errs...)
}

// ListReviewFeedback is the human review feedback on pull request number
// created after since, oldest first: reviews that request changes or comment
// with a body, and every inline comment. The pull request author's own
// feedback and bots' are dropped.
func (f *forgeAdapter) ListReviewFeedback(number int64, since time.Time) ([]forge.ReviewComment, error) {
	ctx := context.Background()
	n := strconv.FormatInt(number, 10)
	var pull prWire
	if err := f.c.do(ctx, http.MethodGet, f.c.repoPath(f.ref, "/pulls/"+n), nil, nil, &pull); err != nil {
		return nil, err
	}
	reviews, err := f.reviews(ctx, number)
	if err != nil {
		return nil, err
	}
	q := url.Values{"per_page": {strconv.Itoa(perPage)}}
	comments, err := listInto[struct {
		ID        int64    `json:"id"`
		User      userWire `json:"user"`
		Body      string   `json:"body"`
		Path      string   `json:"path"`
		Line      int      `json:"line"`
		CreatedAt string   `json:"created_at"`
	}](f.c, ctx, f.c.endpoint(f.c.repoPath(f.ref, "/pulls/"+n+"/comments"), q), 10)
	if err != nil {
		return nil, err
	}
	author := ""
	if pull.User != nil {
		author = pull.User.Login
	}
	human := func(u userWire) bool { return u.Login != "" && u.Login != author && u.Type != "Bot" }
	out := []forge.ReviewComment{}
	for _, r := range reviews {
		at, err := time.Parse(time.RFC3339, r.SubmittedAt)
		if err != nil || !at.After(since) || !human(r.User) {
			continue
		}
		if r.State != forge.ReviewChangesRequested && (r.State != "COMMENTED" || strings.TrimSpace(r.Body) == "") {
			continue
		}
		out = append(out, forge.ReviewComment{
			ID: "review-" + strconv.FormatInt(r.ID, 10), Author: r.User.Login, Body: r.Body, State: r.State, CreatedAt: at,
		})
	}
	for _, c := range comments {
		at, err := time.Parse(time.RFC3339, c.CreatedAt)
		if err != nil || !at.After(since) || !human(c.User) {
			continue
		}
		out = append(out, forge.ReviewComment{
			ID: strconv.FormatInt(c.ID, 10), Author: c.User.Login, Body: c.Body, Path: c.Path, Line: c.Line,
			State: "COMMENTED", CreatedAt: at,
		})
	}
	slices.SortStableFunc(out, func(a, b forge.ReviewComment) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

// ReplyToReviewComment answers one inline review comment (a numeric id).
func (f *forgeAdapter) ReplyToReviewComment(number int64, commentID, body string) error {
	if _, err := strconv.ParseUint(commentID, 10, 64); err != nil {
		return errors.New("hubforge: review comment id is not numeric")
	}
	p := f.c.repoPath(f.ref, "/pulls/"+strconv.FormatInt(number, 10)+"/comments/"+commentID+"/replies")
	return f.c.do(context.Background(), http.MethodPost, p, nil, map[string]string{"body": body}, nil)
}

// CIState is the pessimistic verdict of headSHA's Actions runs and combined
// commit status (Client.ciState: held action_required runs are unknown, not
// failed); model.CiUnknown when nothing reports or a read fails.
func (f *forgeAdapter) CIState(headSHA, _ string) model.CiState {
	if !isHexSHA(headSHA) {
		return model.CiUnknown
	}
	state, err := f.c.ciState(context.Background(), f.ref, headSHA)
	if err != nil {
		return model.CiUnknown
	}
	return state
}

// WorkflowRunsForSHA is every workflow run whose head commit is exactly
// headSHA; ok is false for a malformed SHA or a failed read (never an empty
// success).
func (f *forgeAdapter) WorkflowRunsForSHA(headSHA string) ([]github.WorkflowRun, bool) {
	if !isHexSHA(headSHA) {
		return nil, false
	}
	runs, err := f.c.runsForSHA(context.Background(), f.ref, headSHA, workflowRunPages)
	if err != nil {
		return nil, false
	}
	return toWorkflowRuns(runs), true
}

// WorkflowRunsForBranch is up to limit workflow runs whose head branch is
// exactly branch, newest first; ok is false for a bad argument or a failed
// read.
func (f *forgeAdapter) WorkflowRunsForBranch(branch string, limit int) ([]github.WorkflowRun, bool) {
	if branch == "" || limit <= 0 {
		return nil, false
	}
	runs, err := f.c.runsForBranch(context.Background(), f.ref, branch, limit)
	if err != nil {
		return nil, false
	}
	return toWorkflowRuns(runs), true
}

// baseListPages bounds how far PullRequestsForBase scans for a filtered state.
const baseListPages = 5

// PullRequestsForBase lists up to limit pull requests into base in state
// ("open", "closed", "merged" or "all"), most recently updated first. "closed"
// excludes merged ones, as gh does. ok is false for a bad argument or a failed
// read.
func (f *forgeAdapter) PullRequestsForBase(base, state string, limit int) ([]github.PullRequestRef, bool) {
	if base == "" || limit <= 0 {
		return nil, false
	}
	apiState := state
	switch state {
	case "open", "all":
	case "closed", "merged":
		apiState = "closed"
	default:
		return nil, false
	}
	q := url.Values{
		"base": {base}, "state": {apiState}, "sort": {"updated"}, "direction": {"desc"},
		"per_page": {strconv.Itoa(min(limit, perPage))},
	}
	out := []github.PullRequestRef{}
	err := f.c.pages(context.Background(), f.c.endpoint(f.c.repoPath(f.ref, "/pulls"), q), baseListPages, func(body []byte) error {
		var page []prWire
		if err := decode(body, &page); err != nil {
			return err
		}
		for _, w := range page {
			st := w.prState()
			if (state == "merged" && st != model.PrMerged) || (state == "closed" && st != model.PrClosed) {
				continue
			}
			if len(out) >= limit {
				return errStopPaging
			}
			ref := github.PullRequestRef{
				Number: int64(w.Number), URL: w.HTMLURL, State: st, HeadRefName: w.Head.Ref, BaseRefName: w.Base.Ref,
				HeadSHA: w.Head.SHA, Title: w.Title, Labels: w.labelNames(),
			}
			if st == model.PrMerged {
				ref.MergeSHA = w.MergeCommit
			}
			ref.CreatedAt, _ = time.Parse(time.RFC3339, w.CreatedAt)
			if w.MergedAt != nil {
				ref.MergedAt, _ = time.Parse(time.RFC3339, *w.MergedAt)
			}
			out = append(out, ref)
		}
		if len(out) >= limit {
			return errStopPaging
		}
		return nil
	})
	if err != nil {
		return nil, false
	}
	return out, true
}
