package hubforge

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Compile-time proof that the adapter is what the hub server consumes.
var _ hubserver.PullRequests = (*PullRequestsAdapter)(nil)
var _ hubserver.PRFileLister = (*PullRequestsAdapter)(nil)

const (
	testToken = "ghs_" + "T0kenT0kenT0kenT0kenT0ken12"
	sha40     = "0123456789abcdef0123456789abcdef01234567"
)

type recorded struct {
	method string
	path   string
	query  url.Values
	auth   string
	accept string
	body   string
}

func (r recorded) String() string { return r.method + " " + r.path }

// fakeGitHub is an httptest GitHub REST API that records every request.
type fakeGitHub struct {
	srv  *httptest.Server
	mux  *http.ServeMux
	mu   sync.Mutex
	reqs []recorded
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{mux: http.NewServeMux()}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.reqs = append(g.reqs, recorded{
			method: r.Method, path: r.URL.Path, query: r.URL.Query(),
			auth: r.Header.Get("Authorization"), accept: r.Header.Get("Accept"), body: string(body),
		})
		g.mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		g.mux.ServeHTTP(w, r)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) handle(pattern string, h http.HandlerFunc) { g.mux.HandleFunc(pattern, h) }

// json registers a fixed JSON answer.
func (g *fakeGitHub) json(pattern string, status int, v any) {
	g.handle(pattern, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status, v) })
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (g *fakeGitHub) requests() []recorded {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]recorded(nil), g.reqs...)
}

func (g *fakeGitHub) count() int { return len(g.requests()) }

// find is the recorded requests whose "METHOD path" is exactly key.
func (g *fakeGitHub) find(key string) []recorded {
	var out []recorded
	for _, r := range g.requests() {
		if r.String() == key {
			out = append(out, r)
		}
	}
	return out
}

// newTestClient is a token_file-mode Client against g.
func newTestClient(t *testing.T, g *fakeGitHub, repos ...string) *Client {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, []byte(testToken+"\n"))
	cfg := Config{TokenFile: tokenFile, APIURL: g.srv.URL, Timeout: 10 * time.Second}
	if len(repos) > 0 {
		t.Fatal("allowlists need the App mode; use newAllowlistClient")
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var repoLotan = hubstore.Repo{HubRepoID: "lotan", RepoName: "tehomio/lotan"}

// ---- ResolveOwnerRepo ----

func TestResolveOwnerRepo(t *testing.T) {
	c, err := New(Config{TokenEnv: "X"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		repo           hubstore.Repo
		owner, project string
		wantErr        bool
	}{
		{"repo_name", hubstore.Repo{RepoName: "tehomio/lotan"}, "tehomio", "lotan", false},
		{"repo_name wins over remote", hubstore.Repo{RepoName: "a/b", GitRemoteURL: "https://github.com/c/d.git"}, "a", "b", false},
		{"https remote", hubstore.Repo{RepoName: "lotan", GitRemoteURL: "https://github.com/tehomio/lotan.git"}, "tehomio", "lotan", false},
		{"scp remote", hubstore.Repo{GitRemoteURL: "git@github.com:tehomio/lotan.git"}, "tehomio", "lotan", false},
		{"ssh remote", hubstore.Repo{GitRemoteURL: "ssh://git@ghe.example.com:2222/tehomio/lotan"}, "tehomio", "lotan", false},
		{"hub_repo_id", hubstore.Repo{RepoName: "lotan", HubRepoID: "tehomio/lotan"}, "tehomio", "lotan", false},
		{"path traversal", hubstore.Repo{RepoName: "../etc/passwd"}, "", "", true},
		{"dotdot owner", hubstore.Repo{RepoName: "../lotan"}, "", "", true},
		{"query injection", hubstore.Repo{RepoName: "a/b?x=1"}, "", "", true},
		{"nothing", hubstore.Repo{HubRepoID: "lotan", RepoName: "lotan"}, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, name, err := c.ResolveOwnerRepo(tc.repo)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolved to %s/%s, want an error", owner, name)
				}
				return
			}
			if err != nil || owner != tc.owner || name != tc.project {
				t.Fatalf("got %s/%s, %v; want %s/%s", owner, name, err, tc.owner, tc.project)
			}
		})
	}
}

// ---- App mode end to end, allowlist, 401 retry ----

// newAppClient is an App-mode Client whose mint endpoint is g itself.
func newAppClient(t *testing.T, g *fakeGitHub, repos ...string) *Client {
	t.Helper()
	a, _ := testKeys(t)
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, keyFile, pkcs1PEM(a))
	c, err := New(Config{
		AppID: 7, InstallationID: 99, PrivateKeyFile: keyFile, Repositories: repos,
		APIURL: g.srv.URL, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mintHandler(tokens ...string) (http.HandlerFunc, *int) {
	n := new(int)
	return func(w http.ResponseWriter, _ *http.Request) {
		tok := tokens[min(*n, len(tokens)-1)]
		*n++
		writeJSON(w, http.StatusCreated, map[string]string{"token": tok, "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
	}, n
}

func TestClientRetriesOnceWithAFreshTokenAfter401(t *testing.T) {
	g := newFakeGitHub(t)
	mint, mints := mintHandler("ghs_"+strings.Repeat("1", 30), "ghs_"+strings.Repeat("2", 30))
	g.handle("POST /app/installations/99/access_tokens", mint)
	g.handle("GET /repos/tehomio/lotan/pulls/5/files", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer ghs_"+strings.Repeat("1", 30) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
			return
		}
		writeJSON(w, http.StatusOK, []map[string]string{{"filename": "a.go"}})
	})
	c := newAppClient(t, g)
	sc, err := c.SupervisorClient(repoLotan)
	if err != nil {
		t.Fatal(err)
	}
	files, err := sc.PRFiles(context.Background(), "", 5)
	if err != nil || len(files) != 1 || files[0] != "a.go" {
		t.Fatalf("PRFiles = %v, %v", files, err)
	}
	if *mints != 2 {
		t.Errorf("mints = %d, want 2 (one stale, one fresh)", *mints)
	}
}

func TestClientDoesNotRetryAStorm(t *testing.T) {
	g := newFakeGitHub(t)
	mint, mints := mintHandler("ghs_" + strings.Repeat("1", 30))
	g.handle("POST /app/installations/99/access_tokens", mint)
	g.json("GET /repos/tehomio/lotan/pulls/5/files", http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
	c := newAppClient(t, g)
	sc, _ := c.SupervisorClient(repoLotan)

	_, err := sc.PRFiles(context.Background(), "", 5)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("err = %v, want the second 401", err)
	}
	if *mints != 2 || len(g.find("GET /repos/tehomio/lotan/pulls/5/files")) != 2 {
		t.Errorf("mints=%d api calls=%d; want exactly one retry", *mints, len(g.find("GET /repos/tehomio/lotan/pulls/5/files")))
	}
}

func TestClientReusesTheCachedInstallationToken(t *testing.T) {
	g := newFakeGitHub(t)
	mint, mints := mintHandler("ghs_" + strings.Repeat("1", 30))
	g.handle("POST /app/installations/99/access_tokens", mint)
	g.json("GET /repos/tehomio/lotan/pulls/5/files", http.StatusOK, []any{})
	sc, _ := newAppClient(t, g).SupervisorClient(repoLotan)
	for range 3 {
		if _, err := sc.PRFiles(context.Background(), "", 5); err != nil {
			t.Fatal(err)
		}
	}
	if *mints != 1 {
		t.Errorf("mints = %d, want 1", *mints)
	}
}

func TestAllowlistRefusesOutOfScopeReposBeforeAnyRequest(t *testing.T) {
	g := newFakeGitHub(t)
	mint, _ := mintHandler("ghs_" + strings.Repeat("1", 30))
	g.handle("POST /app/installations/99/access_tokens", mint)
	c := newAppClient(t, g, "lotan", "Other/Tevel")

	for _, repo := range []hubstore.Repo{
		{RepoName: "tehomio/zaphon"},
		{RepoName: "tehomio/tevel"}, // owner mismatch for the owner-qualified entry
	} {
		if _, err := c.ListOpenPRs(context.Background(), repo, nil, nil); !errors.Is(err, ErrRepoNotAllowed) {
			t.Errorf("%s: err = %v, want ErrRepoNotAllowed", repo.RepoName, err)
		}
		if _, err := c.SupervisorClient(repo); !errors.Is(err, ErrRepoNotAllowed) {
			t.Errorf("%s: SupervisorClient err = %v", repo.RepoName, err)
		}
		if _, err := c.ForgeFor(repo); !errors.Is(err, ErrRepoNotAllowed) {
			t.Errorf("%s: ForgeFor err = %v", repo.RepoName, err)
		}
		if err := c.MergePR(context.Background(), repo, hubcloseout.MergeRequest{Number: 1, HeadSHA: sha40, Mode: releasetrain.ModeAcceptingCapabilities}); !errors.Is(err, ErrRepoNotAllowed) {
			t.Errorf("%s: MergePR err = %v", repo.RepoName, err)
		}
	}
	if g.count() != 0 {
		t.Errorf("%d requests were made for out-of-scope repositories", g.count())
	}
	// In scope, case-insensitively, by bare name and by owner/repo.
	for _, name := range []string{"tehomio/LOTAN", "other/tevel"} {
		if _, _, err := c.ResolveOwnerRepo(hubstore.Repo{RepoName: name}); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
}

// ---- token modes ----

func TestTokenFileClientSendsCurrentTokenAndHeaders(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/5/files", http.StatusOK, []any{})
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, []byte("first-token"))
	c, err := New(Config{TokenFile: tokenFile, APIURL: g.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	sc, _ := c.SupervisorClient(repoLotan)
	if _, err := sc.PRFiles(context.Background(), "", 5); err != nil {
		t.Fatal(err)
	}
	writeFile(t, tokenFile, []byte("rotated-token"))
	if _, err := sc.PRFiles(context.Background(), "", 5); err != nil {
		t.Fatal(err)
	}
	reqs := g.requests()
	if reqs[0].auth != "Bearer first-token" || reqs[1].auth != "Bearer rotated-token" {
		t.Errorf("Authorization = %q then %q", reqs[0].auth, reqs[1].auth)
	}
	if reqs[0].accept != "application/vnd.github+json" {
		t.Errorf("Accept = %q", reqs[0].accept)
	}
}

func TestEnvTokenClientSendsTheEnvironmentToken(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/5/files", http.StatusOK, []any{})
	t.Setenv("HUBFORGE_CLIENT_TOKEN", "env-token")
	c, err := New(Config{TokenEnv: "HUBFORGE_CLIENT_TOKEN", APIURL: g.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	sc, _ := c.SupervisorClient(repoLotan)
	if _, err := sc.PRFiles(context.Background(), "", 5); err != nil {
		t.Fatal(err)
	}
	if got := g.requests()[0].auth; got != "Bearer env-token" {
		t.Errorf("Authorization = %q", got)
	}
	if tok, err := c.Token(context.Background()); err != nil || tok != "env-token" {
		t.Errorf("Client.Token = %q, %v", tok, err)
	}
}

// ---- ListOpenPRs ----

func pr(n int, author, head string, labels ...string) map[string]any {
	ls := []map[string]string{}
	for _, l := range labels {
		ls = append(ls, map[string]string{"name": l})
	}
	return map[string]any{
		"number": n, "title": fmt.Sprintf("PR %d", n), "body": "b", "draft": false,
		"html_url": fmt.Sprintf("https://github.com/tehomio/lotan/pull/%d", n),
		"user":     map[string]string{"login": author}, "labels": ls,
		"head": map[string]string{"ref": fmt.Sprintf("branch-%d", n), "sha": head}, "base": map[string]string{"ref": "main", "sha": sha('b')},
	}
}

func sha(c byte) string { return strings.Repeat(string(c), 40) }

func TestListOpenPRsPaginatesFiltersAndFoldsCI(t *testing.T) {
	g := newFakeGitHub(t)
	var page2URL string
	g.handle("GET /repos/tehomio/lotan/pulls", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "3" {
			t.Error("a third page was requested; ListOpenPRs reads at most 200 pull requests")
		}
		switch r.URL.Query().Get("page") {
		case "2":
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/tehomio/lotan/pulls?state=open&per_page=100&page=3>; rel="next"`, g.srv.URL))
			writeJSON(w, 200, []any{pr(3, "someone", sha('3'), "bug")})
		default:
			w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <x>; rel="last"`, page2URL))
			writeJSON(w, 200, []any{pr(1, "renovate[bot]", sha('1'), "dependencies"), pr(2, "alice", sha('2'), "feature")})
		}
	})
	page2URL = g.srv.URL + "/repos/tehomio/lotan/pulls?state=open&per_page=100&page=2"

	// Detail: mergeable true/false/null with mergeable_state.
	g.json("GET /repos/tehomio/lotan/pulls/1", 200, map[string]any{"mergeable": true, "mergeable_state": "clean"})
	g.json("GET /repos/tehomio/lotan/pulls/2", 200, map[string]any{"mergeable": false, "mergeable_state": "dirty"})
	g.json("GET /repos/tehomio/lotan/pulls/3", 200, map[string]any{"mergeable": nil, "mergeable_state": "unknown"})

	run := func(id, wf int64, status, concl string, head string) map[string]any {
		return map[string]any{"id": id, "workflow_id": wf, "head_sha": head, "status": status, "conclusion": concl}
	}
	runs := map[string][]any{
		// PR 1: a superseded failure, then a newer success of the same workflow; plus a green one.
		sha('1'): {run(1, 7, "completed", "failure", sha('1')), run(2, 7, "completed", "success", sha('1')), run(3, 8, "completed", "skipped", sha('1'))},
		// PR 2: success run, but a pending combined status.
		sha('2'): {run(4, 7, "completed", "success", sha('2')), run(5, 9, "completed", "success", "ffffffffffffffffffffffffffffffffffffffff")},
		// PR 3: a failing run.
		sha('3'): {run(6, 7, "completed", "timed_out", sha('3'))},
	}
	g.handle("GET /repos/tehomio/lotan/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"workflow_runs": runs[r.URL.Query().Get("head_sha")]})
	})
	g.handle("GET /repos/tehomio/lotan/commits/{sha}/status", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("sha") == sha('2') {
			writeJSON(w, 200, map[string]any{"state": "pending", "statuses": []any{map[string]string{"context": "ci", "state": "pending"}}})
			return
		}
		writeJSON(w, 200, map[string]any{"state": "pending", "statuses": []any{}})
	})

	c := newTestClient(t, g)
	prs, err := c.ListOpenPRs(context.Background(), repoLotan, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 3 {
		t.Fatalf("got %d pull requests, want 3", len(prs))
	}
	want := []struct{ mergeable, state, checks string }{
		{"MERGEABLE", "CLEAN", "SUCCESS"}, // newest run per workflow wins; empty statuses ignored
		{"CONFLICTING", "DIRTY", "PENDING"},
		{"UNKNOWN", "UNKNOWN", "FAILURE"},
	}
	for i, w := range want {
		got := prs[i]
		if got.Mergeable != w.mergeable || got.MergeStateStatus != w.state || got.ChecksState != w.checks {
			t.Errorf("PR %d = {%s %s %s}, want %+v", got.Number, got.Mergeable, got.MergeStateStatus, got.ChecksState, w)
		}
	}
	if prs[0].Number != 1 || prs[0].Author != "renovate[bot]" || prs[0].HeadRef != "branch-1" || prs[0].BaseRef != "main" ||
		prs[0].HeadSHA != sha('1') || prs[0].BaseSHA != sha('b') || len(prs[0].Labels) != 1 || prs[0].URL == "" {
		t.Errorf("PR 1 fields = %+v", prs[0])
	}
	list := g.find("GET /repos/tehomio/lotan/pulls")
	if list[0].query.Get("per_page") != "100" || list[0].query.Get("state") != "open" {
		t.Errorf("list query = %v", list[0].query)
	}
	for _, r := range g.requests() {
		if r.auth != "Bearer "+testToken {
			t.Errorf("%s sent Authorization %q", r, r.auth)
		}
	}

	// Author and label filters (bot login shapes fold together).
	g2, err := c.ListOpenPRs(context.Background(), repoLotan, []string{"app/Renovate"}, []string{"DEPENDENCIES"})
	if err != nil || len(g2) != 1 || g2[0].Number != 1 {
		t.Fatalf("filtered = %v, %v; want only PR 1", g2, err)
	}
}

func TestListOpenPRsNonCommitHeadIsPendingAndReadFailureIsAnError(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls", 200, []any{pr(1, "a", "not-a-sha")})
	g.json("GET /repos/tehomio/lotan/pulls/1", 200, map[string]any{"mergeable": true, "mergeable_state": "clean"})
	c := newTestClient(t, g)
	prs, err := c.ListOpenPRs(context.Background(), repoLotan, nil, nil)
	if err != nil || prs[0].ChecksState != "PENDING" {
		t.Fatalf("prs=%v err=%v; want PENDING for a non-commit head", prs, err)
	}
	if len(g.find("GET /repos/tehomio/lotan/actions/runs")) != 0 {
		t.Error("CI was read for a head that is not a commit id")
	}

	g2 := newFakeGitHub(t)
	g2.json("GET /repos/tehomio/lotan/pulls", 200, []any{pr(1, "a", sha('1'))})
	g2.json("GET /repos/tehomio/lotan/pulls/1", 200, map[string]any{"mergeable": true})
	g2.json("GET /repos/tehomio/lotan/actions/runs", 403, map[string]string{"message": "Resource not accessible"})
	if _, err := newTestClient(t, g2).ListOpenPRs(context.Background(), repoLotan, nil, nil); err == nil {
		t.Fatal("a failed CI read was folded into a result instead of an error")
	}
}

func TestListOpenPRSummariesReadsOnlyThePullList(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls", 200, []any{pr(1, "a", sha('1'), "feature"), pr(2, "b", sha('2'))})
	prs, err := newTestClient(t, g).PullRequests().ListOpenPRSummaries(context.Background(), repoLotan)
	if err != nil || len(prs) != 2 || prs[0].Number != 1 || prs[0].Title != "PR 1" || len(prs[0].Labels) != 1 || prs[0].ChecksState != "" {
		t.Fatalf("prs=%+v err=%v; want both listed with labels and no check state", prs, err)
	}
	if n := len(g.requests()); n != 1 {
		t.Errorf("%d requests, want only the /pulls list", n)
	}
}

func TestListOpenPRsHydratesDetailsAndChecksConcurrently(t *testing.T) {
	const count = 15
	g := newFakeGitHub(t)
	list := make([]any, 0, count)
	for i := 1; i <= count; i++ {
		h := fmt.Sprintf("%040x", i)
		list = append(list, pr(i, "dev", h))
	}
	g.json("GET /repos/tehomio/lotan/pulls", 200, list)

	var (
		mu          sync.Mutex
		inFlight    int
		maxInFlight int
		parallelHit sync.Once
	)
	parallel := make(chan struct{})
	track := func(r *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		if inFlight >= 2 {
			parallelHit.Do(func() { close(parallel) })
		}
		mu.Unlock()
		// Hold until at least two hydration requests overlap, proving
		// ListOpenPRs does not regress to serial N+1 roundtrips.
		select {
		case <-parallel:
		case <-r.Context().Done():
		}
		mu.Lock()
		inFlight--
		mu.Unlock()
	}

	g.handle("GET /repos/tehomio/lotan/pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		track(r)
		writeJSON(w, 200, map[string]any{"mergeable": true, "mergeable_state": "clean"})
	})
	g.handle("GET /repos/tehomio/lotan/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		track(r)
		headSHA := r.URL.Query().Get("head_sha")
		writeJSON(w, 200, map[string]any{
			"workflow_runs": []any{map[string]any{"id": 1, "workflow_id": 1, "head_sha": headSHA, "status": "completed", "conclusion": "success"}},
		})
	})
	g.handle("GET /repos/tehomio/lotan/commits/{sha}/status", func(w http.ResponseWriter, r *http.Request) {
		track(r)
		writeJSON(w, 200, map[string]any{"state": "success", "statuses": []any{}})
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	prs, err := newTestClient(t, g).PullRequests().ListOpenPRs(ctx, repoLotan)
	if err != nil {
		t.Fatalf("ListOpenPRs: %v", err)
	}
	if len(prs) != count {
		t.Fatalf("len(prs) = %d, want %d", len(prs), count)
	}
	for i, got := range prs {
		if got.Number != i+1 || got.Mergeable != "MERGEABLE" || got.MergeStateStatus != "CLEAN" || got.ChecksState != "SUCCESS" {
			t.Fatalf("prs[%d] = %+v, want #%d MERGEABLE/CLEAN/SUCCESS", i, got, i+1)
		}
	}
	mu.Lock()
	peak := maxInFlight
	mu.Unlock()
	if peak < 2 {
		t.Fatalf("peak concurrent hydration calls = %d, want >= 2", peak)
	}
}

func TestPaginationNeverFollowsALinkOffTheAPIHost(t *testing.T) {
	g := newFakeGitHub(t)
	g.handle("GET /repos/tehomio/lotan/pulls/5/files", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<https://evil.example.com/steal>; rel="next"`)
		writeJSON(w, 200, []any{})
	})
	sc, _ := newTestClient(t, g).SupervisorClient(repoLotan)
	if _, err := sc.PRFiles(context.Background(), "", 5); err == nil || !strings.Contains(err.Error(), "leaves the GitHub API host") {
		t.Fatalf("err = %v, want a refusal to follow the foreign link", err)
	}
}

// ---- merge ----

func TestMergePRRequestShapeAndNoBranchDelete(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("PUT /repos/tehomio/lotan/pulls/7/merge", 200, map[string]any{"merged": true, "sha": "abc"})
	c := newTestClient(t, g)
	ok := hubcloseout.MergeRequest{Number: 7, HeadSHA: sha40, Mode: releasetrain.ModeAcceptingCapabilities}

	if err := c.PullRequests().MergePR(context.Background(), repoLotan, ok); err != nil {
		t.Fatal(err)
	}
	ok.Method = supervisorforge.MergeRebase
	if err := c.MergePR(context.Background(), repoLotan, ok); err != nil {
		t.Fatal(err)
	}
	merges := g.find("PUT /repos/tehomio/lotan/pulls/7/merge")
	if len(merges) != 2 {
		t.Fatalf("%d merge requests, want 2", len(merges))
	}
	if merges[0].body != fmt.Sprintf(`{"merge_method":"squash","sha":%q}`, sha40) {
		t.Errorf("default merge body = %s", merges[0].body)
	}
	if merges[1].body != fmt.Sprintf(`{"merge_method":"rebase","sha":%q}`, sha40) {
		t.Errorf("rebase merge body = %s", merges[1].body)
	}
	for _, r := range g.requests() {
		if r.method == http.MethodDelete || strings.Contains(r.path, "/git/refs") {
			t.Errorf("merge touched a branch: %s", r)
		}
	}
}

func TestMergePRReleaseTrainGateRefusesBeforeAnyHTTP(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("PUT /repos/tehomio/lotan/pulls/7/merge", 200, map[string]any{"merged": true})
	c := newTestClient(t, g)

	held := hubcloseout.MergeRequest{Number: 7, HeadSHA: sha40, Mode: releasetrain.ModeAcceptingCapabilities, ReleaseHold: true}
	err := c.PullRequests().MergePR(context.Background(), repoLotan, held)
	var blocked *hubcloseout.MergeBlockedError
	if !errors.Is(err, hubcloseout.ErrMergeBlocked) || !errors.As(err, &blocked) || blocked.Reason != "release_hold" {
		t.Fatalf("err = %v, want a release_hold block", err)
	}
	patch := hubcloseout.MergeRequest{Number: 7, HeadSHA: sha40, Mode: releasetrain.ModePatchOnly, Title: "feat: a capability"}
	if err := c.MergePR(context.Background(), repoLotan, patch); !errors.Is(err, hubcloseout.ErrMergeBlocked) {
		t.Fatalf("patch-only capability err = %v, want ErrMergeBlocked", err)
	}
	if g.count() != 0 {
		t.Errorf("%d requests reached GitHub for a blocked merge", g.count())
	}
}

func TestMergePRRefusesUnverifiedRequestsWithoutHTTP(t *testing.T) {
	g := newFakeGitHub(t)
	c := newTestClient(t, g)
	sc, _ := c.SupervisorClient(repoLotan)
	open := func(r hubcloseout.MergeRequest) hubcloseout.MergeRequest {
		r.Mode = releasetrain.ModeAcceptingCapabilities
		return r
	}
	for name, err := range map[string]error{
		"empty sha":     c.MergePR(context.Background(), repoLotan, open(hubcloseout.MergeRequest{Number: 1})),
		"short sha":     c.MergePR(context.Background(), repoLotan, open(hubcloseout.MergeRequest{Number: 1, HeadSHA: "abc"})),
		"non-hex sha":   c.MergePR(context.Background(), repoLotan, open(hubcloseout.MergeRequest{Number: 1, HeadSHA: "zzzzzzzz"})),
		"zero number":   c.MergePR(context.Background(), repoLotan, open(hubcloseout.MergeRequest{HeadSHA: sha40})),
		"bad method":    c.MergePR(context.Background(), repoLotan, open(hubcloseout.MergeRequest{Number: 1, HeadSHA: sha40, Method: "fast-forward"})),
		"sup empty":     sc.MergePR(context.Background(), "", 1, "", supervisorforge.MergeSquash),
		"sup no method": sc.MergePR(context.Background(), "", 1, sha40, ""),
	} {
		if err == nil {
			t.Errorf("%s: merge was not refused", name)
		}
	}
	if g.count() != 0 {
		t.Errorf("%d requests reached GitHub", g.count())
	}
}

func TestMergePRSurfacesHeadMismatchAsAPIError(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("PUT /repos/tehomio/lotan/pulls/7/merge", http.StatusConflict, map[string]string{"message": "Head branch was modified. Review and try the merge again."})
	sc, _ := newTestClient(t, g).SupervisorClient(repoLotan)
	err := sc.MergePR(context.Background(), "", 7, sha40, supervisorforge.MergeSquash)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 409 || !strings.Contains(apiErr.Message, "Head branch was modified") {
		t.Fatalf("err = %v, want a 409 APIError", err)
	}

	g2 := newFakeGitHub(t)
	g2.json("PUT /repos/tehomio/lotan/pulls/7/merge", 200, map[string]any{"merged": false, "message": "not mergeable"})
	sc2, _ := newTestClient(t, g2).SupervisorClient(repoLotan)
	if err := sc2.MergePR(context.Background(), "", 7, sha40, supervisorforge.MergeSquash); err == nil {
		t.Fatal("a 200 answer with merged=false counted as a merge")
	}
}

// ---- branch sync ----

func updateBranchErr(t *testing.T, status int, header map[string]string, message string) error {
	t.Helper()
	g := newFakeGitHub(t)
	g.handle("PUT /repos/tehomio/lotan/pulls/7/update-branch", func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		writeJSON(w, status, map[string]string{"message": message})
	})
	return newTestClient(t, g).PullRequests().UpdateBranch(context.Background(), repoLotan, 7, sha40)
}

// @spec-ref: openspec/specs/lotan/forge/spec.md#Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads
func TestUpdateBranchAcceptedSendsExpectedHead(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("PUT /repos/tehomio/lotan/pulls/7/update-branch", http.StatusAccepted, map[string]string{"message": "Updating pull request branch."})
	if err := newTestClient(t, g).PullRequests().UpdateBranch(context.Background(), repoLotan, 7, sha40); err != nil {
		t.Fatal(err)
	}
	reqs := g.find("PUT /repos/tehomio/lotan/pulls/7/update-branch")
	if len(reqs) != 1 || reqs[0].body != `{"expected_head_sha":"`+sha40+`"}` {
		t.Fatalf("requests = %+v", reqs)
	}
}

// @spec-ref: openspec/specs/lotan/forge/spec.md#Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads
func TestUpdateBranchMapsFailuresToTypedErrors(t *testing.T) {
	var apiErr *APIError
	err := updateBranchErr(t, 422, nil, "merge conflict between base and head")
	if !errors.Is(err, supervisorforge.ErrUpdateBranchConflict) || errors.Is(err, supervisorforge.ErrUpdateBranchHeadMismatch) ||
		!errors.As(err, &apiErr) || apiErr.Status != 422 {
		t.Errorf("conflict err = %v", err)
	}
	err = updateBranchErr(t, 422, nil, "expected head sha didn't match current head ref.")
	if !errors.Is(err, supervisorforge.ErrUpdateBranchHeadMismatch) || errors.Is(err, supervisorforge.ErrUpdateBranchConflict) {
		t.Errorf("mismatch err = %v", err)
	}

	for name, tc := range map[string]struct {
		status int
		header map[string]string
		want   time.Duration
		approx bool
	}{
		"429 Retry-After":          {429, map[string]string{"Retry-After": "42"}, 42 * time.Second, false},
		"429 clamps up":            {429, map[string]string{"Retry-After": "1"}, 5 * time.Second, false},
		"429 clamps down":          {429, map[string]string{"Retry-After": "86400"}, 15 * time.Minute, false},
		"429 without a hint":       {429, nil, 5 * time.Second, false},
		"403 X-RateLimit-Reset":    {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": fmt.Sprint(time.Now().Add(2 * time.Minute).Unix())}, 2 * time.Minute, true},
		"403 Reset already passed": {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1"}, 5 * time.Second, false},
	} {
		err := updateBranchErr(t, tc.status, tc.header, "rate limited")
		var rl *supervisorforge.RateLimitError
		if !errors.Is(err, supervisorforge.ErrRateLimited) || !errors.As(err, &rl) {
			t.Errorf("%s: err = %v, want a rate-limit error", name, err)
			continue
		}
		if d := rl.RetryAfter - tc.want; (!tc.approx && d != 0) || (tc.approx && (d > 0 || d < -5*time.Second)) {
			t.Errorf("%s: RetryAfter = %s, want %s", name, rl.RetryAfter, tc.want)
		}
	}

	// A plain 403 is a permission failure, not a rate limit.
	err = updateBranchErr(t, 403, map[string]string{"X-RateLimit-Remaining": "4999"}, "Resource not accessible")
	if errors.Is(err, supervisorforge.ErrRateLimited) || !errors.As(err, &apiErr) || apiErr.Status != 403 {
		t.Errorf("403 err = %v, want a plain 403 APIError", err)
	}
}

func TestUpdateBranchRefusesBadInputsWithoutHTTP(t *testing.T) {
	g := newFakeGitHub(t)
	c := newTestClient(t, g)
	for name, err := range map[string]error{
		"zero number": c.UpdateBranch(context.Background(), repoLotan, 0, sha40),
		"empty sha":   c.UpdateBranch(context.Background(), repoLotan, 7, ""),
		"non-hex sha": c.UpdateBranch(context.Background(), repoLotan, 7, "zzzzzzzz"),
	} {
		if err == nil {
			t.Errorf("%s: update-branch was not refused", name)
		}
	}
	if g.count() != 0 {
		t.Errorf("%d requests reached GitHub", g.count())
	}
}

// @spec-ref: openspec/specs/lotan/forge/spec.md#Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads
func TestBranchHeadSHA(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/git/ref/heads/release/v1.2", 200, map[string]any{"object": map[string]string{"sha": sha40}})
	g.json("GET /repos/tehomio/lotan/git/ref/heads/odd", 200, map[string]any{"object": map[string]string{"sha": "not-a-sha"}})
	g.json("GET /repos/tehomio/lotan/git/ref/heads/gone", 404, map[string]string{"message": "Not Found"})
	c := newTestClient(t, g)

	got, err := c.PullRequests().BranchHeadSHA(context.Background(), repoLotan, "release/v1.2")
	if err != nil || got != sha40 {
		t.Fatalf("BranchHeadSHA = %q, %v; want %s", got, err, sha40)
	}
	for _, branch := range []string{"odd", "gone"} {
		if _, err := c.BranchHeadSHA(context.Background(), repoLotan, branch); err == nil {
			t.Errorf("%s: a bad answer was accepted", branch)
		}
	}
	before := g.count()
	for _, branch := range []string{"", "-x", "a\nb", "a/../b", "a//b"} {
		if _, err := c.BranchHeadSHA(context.Background(), repoLotan, branch); err == nil {
			t.Errorf("branch %q was not refused", branch)
		}
	}
	if g.count() != before {
		t.Error("an invalid branch reached GitHub")
	}
}

func TestListOpenPRsBaseSHAPrefersDetail(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls", 200, []any{pr(1, "a", sha('1'))})
	g.json("GET /repos/tehomio/lotan/pulls/1", 200, map[string]any{"mergeable": true, "base": map[string]string{"ref": "main", "sha": sha('c')}})
	g.json("GET /repos/tehomio/lotan/actions/runs", 200, map[string]any{"workflow_runs": []any{}})
	g.json("GET /repos/tehomio/lotan/commits/{sha}/status", 200, map[string]any{"state": "pending", "statuses": []any{}})
	prs, err := newTestClient(t, g).ListOpenPRs(context.Background(), repoLotan, nil, nil)
	if err != nil || len(prs) != 1 || prs[0].BaseSHA != sha('c') {
		t.Fatalf("prs=%+v err=%v; want the detail's base sha", prs, err)
	}
}

// ---- supervisor writes ----

func TestSupervisorClientPullRequestWrites(t *testing.T) {
	g := newFakeGitHub(t)
	g.handle("GET /repos/tehomio/lotan/pulls/5/files", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			writeJSON(w, 200, []any{map[string]string{"filename": "c.go"}})
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/tehomio/lotan/pulls/5/files?per_page=100&page=2>; rel="next"`, g.srv.URL))
		writeJSON(w, 200, []any{map[string]string{"filename": "a.go"}, map[string]string{"filename": "b/b.go"}})
	})
	g.json("PATCH /repos/tehomio/lotan/pulls/5", 200, map[string]any{})
	g.json("POST /repos/tehomio/lotan/issues/5/comments", 201, map[string]any{})
	sc, err := newTestClient(t, g).SupervisorClient(repoLotan)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	files, err := sc.PRFiles(ctx, "", 5)
	if err != nil || strings.Join(files, ",") != "a.go,b/b.go,c.go" {
		t.Fatalf("PRFiles = %v, %v", files, err)
	}
	if err := sc.EditPRTitle(ctx, "", 5, "new title"); err != nil {
		t.Fatal(err)
	}
	if err := sc.EditPRBody(ctx, "", 5, "new body"); err != nil {
		t.Fatal(err)
	}
	if err := sc.ClosePR(ctx, "", 5, "closing"); err != nil {
		t.Fatal(err)
	}
	if err := sc.ReopenPR(ctx, "", 5); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []error{sc.EditPRTitle(ctx, "", 5, "  "), sc.EditPRTitle(ctx, "", 0, "t"), sc.ClosePR(ctx, "", -1, ""), sc.ReopenPR(ctx, "", 0)} {
		if bad == nil {
			t.Error("an invalid edit was accepted")
		}
	}

	var bodies []string
	for _, r := range g.requests() {
		if r.method == "PATCH" || r.method == "POST" {
			bodies = append(bodies, r.String()+" "+r.body)
		}
	}
	want := []string{
		`PATCH /repos/tehomio/lotan/pulls/5 {"title":"new title"}`,
		`PATCH /repos/tehomio/lotan/pulls/5 {"body":"new body"}`,
		`POST /repos/tehomio/lotan/issues/5/comments {"body":"closing"}`, // comment first, then close
		`PATCH /repos/tehomio/lotan/pulls/5 {"state":"closed"}`,
		`PATCH /repos/tehomio/lotan/pulls/5 {"state":"open"}`,
	}
	if strings.Join(bodies, "\n") != strings.Join(want, "\n") {
		t.Errorf("write requests:\n%s\nwant:\n%s", strings.Join(bodies, "\n"), strings.Join(want, "\n"))
	}
}

func TestViewRelease(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/releases/tags/v1.2.3", 200, map[string]any{
		"tag_name": "v1.2.3", "draft": false, "prerelease": true,
		"assets": []any{map[string]any{"id": 1, "name": "lotan.tgz", "browser_download_url": "https://x/lotan.tgz", "digest": "sha256:ab"}},
	})
	sc, _ := newTestClient(t, g).SupervisorClient(repoLotan)
	rel, err := sc.ViewRelease(context.Background(), "", "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if rel.TagName != "v1.2.3" || !rel.Prerelease || rel.Draft || len(rel.Assets) != 1 ||
		rel.Assets[0] != (supervisorforge.ReleaseAsset{Name: "lotan.tgz", URL: "https://x/lotan.tgz", Digest: "sha256:ab"}) {
		t.Errorf("release = %+v", rel)
	}
	for _, tag := range []string{"", "-flag"} {
		if _, err := sc.ViewRelease(context.Background(), "", tag); err == nil {
			t.Errorf("tag %q accepted", tag)
		}
	}
}

// ---- release asset download ----

func TestDownloadReleaseAssetStripsAuthorizationOnCrossHostRedirect(t *testing.T) {
	var storageAuth, storageAccept string
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageAuth, storageAccept = r.Header.Get("Authorization"), r.Header.Get("Accept")
		_, _ = io.WriteString(w, "binary-content")
	}))
	t.Cleanup(storage.Close)

	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/releases/tags/v1", 200, map[string]any{"tag_name": "v1", "assets": []any{
		map[string]any{"id": 11, "name": "lotan-linux.tgz"},
		map[string]any{"id": 12, "name": "other.zip"},
	}})
	g.handle("GET /repos/tehomio/lotan/releases/assets/11", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/signed?sig=abc", http.StatusFound)
	})
	sc, _ := newTestClient(t, g).SupervisorClient(repoLotan)
	dir := t.TempDir()

	if err := sc.DownloadReleaseAsset(context.Background(), "", "v1", "lotan-*.tgz", dir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "lotan-linux.tgz"))
	if err != nil || string(got) != "binary-content" {
		t.Fatalf("downloaded %q, %v", got, err)
	}
	if storageAuth != "" {
		t.Errorf("the redirect target received Authorization %q", storageAuth)
	}
	if storageAccept != "application/octet-stream" {
		t.Errorf("redirect Accept = %q", storageAccept)
	}
	api := g.find("GET /repos/tehomio/lotan/releases/assets/11")
	if len(api) != 1 || api[0].auth != "Bearer "+testToken || api[0].accept != "application/octet-stream" {
		t.Errorf("asset API request = %+v", api)
	}
	if len(g.find("GET /repos/tehomio/lotan/releases/assets/12")) != 0 {
		t.Error("an asset outside the pattern was downloaded")
	}

	// Never overwrite.
	writeFile(t, filepath.Join(dir, "lotan-linux.tgz"), []byte("precious"))
	if err := sc.DownloadReleaseAsset(context.Background(), "", "v1", "lotan-*.tgz", dir); err == nil {
		t.Fatal("an existing file was overwritten")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "lotan-linux.tgz")); string(got) != "precious" {
		t.Errorf("existing file now holds %q", got)
	}
	if err := sc.DownloadReleaseAsset(context.Background(), "", "v1", "nomatch*", dir); err == nil {
		t.Error("a pattern matching no asset succeeded")
	}
}

func TestDownloadReleaseAssetKeepsAuthorizationOnSameHostRedirectAndRefusesUnsafeNames(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/releases/tags/v1", 200, map[string]any{"tag_name": "v1", "assets": []any{
		map[string]any{"id": 21, "name": "ok.bin"},
		map[string]any{"id": 22, "name": ".."},
	}})
	g.handle("GET /repos/tehomio/lotan/releases/assets/21", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/internal/blob", http.StatusFound)
	})
	g.handle("GET /internal/blob", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "x") })
	sc, _ := newTestClient(t, g).SupervisorClient(repoLotan)

	if err := sc.DownloadReleaseAsset(context.Background(), "", "v1", "ok.*", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if got := g.find("GET /internal/blob"); len(got) != 1 || got[0].auth != "Bearer "+testToken {
		t.Errorf("same-host redirect request = %+v", got)
	}
	dir := t.TempDir()
	if err := sc.DownloadReleaseAsset(context.Background(), "", "v1", "*", dir); err == nil {
		t.Error("an asset named .. was accepted")
	}
	if err := sc.DownloadReleaseAsset(context.Background(), "", "v1", "ok.*", filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing destination directory was accepted")
	}
}

func TestStripAuthOnForeignRedirect(t *testing.T) {
	req := func(raw string) *http.Request {
		r, _ := http.NewRequest("GET", raw, nil)
		r.Header.Set("Authorization", "Bearer x")
		return r
	}
	origin := req("https://api.github.com/a")
	for _, tc := range []struct {
		name string
		next string
		via  []*http.Request
		keep bool
	}{
		{"same host", "https://api.github.com/b", []*http.Request{origin}, true},
		{"other host", "https://objects.example.com/b", []*http.Request{origin}, false},
		{"scheme downgrade", "http://api.github.com/b", []*http.Request{origin}, false},
		{"other port", "https://api.github.com:8443/b", []*http.Request{origin}, false},
		{"back home after a foreign hop", "https://api.github.com/c", []*http.Request{origin, req("https://objects.example.com/b")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := req(tc.next)
			if err := stripAuthOnForeignRedirect(next, tc.via); err != nil {
				t.Fatal(err)
			}
			if kept := next.Header.Get("Authorization") != ""; kept != tc.keep {
				t.Errorf("Authorization kept = %v, want %v", kept, tc.keep)
			}
		})
	}
	via := make([]*http.Request, maxRedirects)
	for i := range via {
		via[i] = origin
	}
	if err := stripAuthOnForeignRedirect(req("https://api.github.com/x"), via); err == nil {
		t.Error("an over-long redirect chain was followed")
	}
}

func TestAPIRedirectsAreNeverFollowed(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("an API redirect was followed")
	}))
	t.Cleanup(target.Close)
	g := newFakeGitHub(t)
	g.handle("GET /repos/tehomio/lotan/pulls/5/files", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	})
	sc, _ := newTestClient(t, g).SupervisorClient(repoLotan)
	if _, err := sc.PRFiles(context.Background(), "", 5); err == nil {
		t.Fatal("a 302 from the API counted as success")
	}
}

// ---- error scrubbing ----

func TestErrorsNeverCarryTokensPEMOrControlSequences(t *testing.T) {
	leak := "ghp_" + strings.Repeat("L", 30)
	g := newFakeGitHub(t)
	g.handle("GET /repos/tehomio/lotan/pulls/5/files", func(w http.ResponseWriter, r *http.Request) {
		// A hostile or buggy server reflecting everything it can.
		writeJSON(w, 500, map[string]string{"message": "oops " + testToken + " " + leak + " " + r.Header.Get("Authorization") +
			" \x1b]0;pwned\x07 -----BEGIN RSA PRIVATE KEY-----\nMIIBOgIBAAJBAK\n-----END RSA PRIVATE KEY-----"})
	})
	c := newTestClient(t, g)
	sc, _ := c.SupervisorClient(repoLotan)
	_, err := sc.PRFiles(context.Background(), "", 5)
	if err == nil {
		t.Fatal("a 500 was not an error")
	}
	for _, bad := range []string{testToken, leak, "\x1b", "\x07", "MIIBOg", "BEGIN RSA"} {
		if strings.Contains(err.Error(), bad) {
			t.Errorf("error leaks %q: %q", bad, err)
		}
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 500 || !strings.Contains(err.Error(), "oops") {
		t.Errorf("err = %v; want the 500 with its readable text", err)
	}

	// A dead server: the transport error is scrubbed and still attributable.
	g.srv.Close()
	if _, err := sc.PRFiles(context.Background(), "", 5); err == nil || strings.Contains(err.Error(), testToken) {
		t.Errorf("transport error = %v", err)
	}
}

func TestMissingCredentialsFailAtCallTimeWithoutSendingARequest(t *testing.T) {
	g := newFakeGitHub(t)
	c, err := New(Config{TokenFile: filepath.Join(t.TempDir(), "absent"), APIURL: g.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	sc, _ := c.SupervisorClient(repoLotan)
	if _, err := sc.PRFiles(context.Background(), "", 5); err == nil {
		t.Fatal("a missing token file still made a call")
	}
	if g.count() != 0 {
		t.Error("an unauthenticated request was sent")
	}
}

// ---- forge.Forge ----

func TestForgeForReadsPullRequestsAndCI(t *testing.T) {
	g := newFakeGitHub(t)
	g.handle("GET /repos/tehomio/lotan/pulls", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("head") != "":
			writeJSON(w, 200, []any{map[string]any{
				"number": 9, "html_url": "https://github.com/tehomio/lotan/pull/9", "state": "closed", "draft": false,
				"merged_at": "2030-01-02T03:04:05Z", "merge_commit_sha": sha('9'), "created_at": "2030-01-01T00:00:00Z",
				"head": map[string]string{"ref": "feat", "sha": sha('a')}, "base": map[string]string{"ref": "main"},
			}})
		default:
			writeJSON(w, 200, []any{
				map[string]any{"number": 1, "state": "open", "title": "open one", "html_url": "u1", "created_at": "2030-01-01T00:00:00Z", "labels": []any{map[string]string{"name": "x"}},
					"head": map[string]string{"ref": "h1", "sha": sha('1')}, "base": map[string]string{"ref": "main"}},
				map[string]any{"number": 2, "state": "closed", "merged_at": "2030-01-03T00:00:00Z", "merge_commit_sha": sha('m'),
					"head": map[string]string{"ref": "h2", "sha": sha('2')}, "base": map[string]string{"ref": "main"}},
				map[string]any{"number": 3, "state": "closed", "merged_at": nil,
					"head": map[string]string{"ref": "h3", "sha": sha('3')}, "base": map[string]string{"ref": "main"}},
			})
		}
	})
	g.json("GET /repos/tehomio/lotan/actions/runs", 200, map[string]any{"workflow_runs": []any{
		map[string]any{"id": 1, "workflow_id": 1, "name": "ci", "head_sha": sha('a'), "head_branch": "feat", "event": "push", "status": "completed", "conclusion": "success", "html_url": "r1", "created_at": "2030-01-01T00:00:00Z"},
		map[string]any{"id": 2, "workflow_id": 2, "name": "lint", "head_sha": sha('b'), "status": "completed", "conclusion": "success"},
	}})
	g.json("GET /repos/tehomio/lotan/commits/"+sha('a')+"/status", 200, map[string]any{"state": "failure", "statuses": []any{map[string]string{"context": "ext", "state": "failure"}}})
	f, err := newTestClient(t, g).ForgeFor(repoLotan)
	if err != nil {
		t.Fatal(err)
	}
	if f.Name() != forge.GitHubType {
		t.Errorf("Name = %q", f.Name())
	}

	p := f.PullRequestForBranch("feat")
	if p == nil || p.Number != 9 || p.State != model.PrMerged || p.MergeSHA != sha('9') || p.HeadSHA != sha('a') || p.CI != model.CiUnknown {
		t.Fatalf("PullRequestForBranch = %+v", p)
	}
	if h := g.find("GET /repos/tehomio/lotan/pulls")[0].query.Get("head"); h != "tehomio:feat" {
		t.Errorf("head filter = %q", h)
	}

	if got := f.CIState(sha('a'), "feat"); got != model.CiFailure { // red status beats green run
		t.Errorf("CIState = %q, want failure", got)
	}
	if got := f.CIState("nope", "feat"); got != model.CiUnknown {
		t.Errorf("CIState of a non-commit = %q", got)
	}
	runs, ok := f.WorkflowRunsForSHA(sha('a'))
	if !ok || len(runs) != 1 || runs[0].WorkflowName != "ci" || runs[0].DatabaseID != 1 || runs[0].Event != "push" || runs[0].CreatedAt.IsZero() {
		t.Errorf("WorkflowRunsForSHA = %+v ok=%v (only runs whose head is exactly the sha count)", runs, ok)
	}
	if _, ok := f.WorkflowRunsForSHA("../x"); ok {
		t.Error("a non-hex sha was queried")
	}

	branchRuns, ok := f.WorkflowRunsForBranch("feat", 10)
	if !ok || len(branchRuns) != 1 || branchRuns[0].DatabaseID != 1 || branchRuns[0].HeadBranch != "feat" {
		t.Errorf("WorkflowRunsForBranch = %+v ok=%v, want only feat run 1", branchRuns, ok)
	}
	if mainRuns, ok := f.WorkflowRunsForBranch("main", 10); !ok || len(mainRuns) != 0 {
		t.Errorf("WorkflowRunsForBranch(main) = %+v ok=%v, want empty and ok", mainRuns, ok)
	}
	if _, ok := f.WorkflowRunsForBranch("", 10); ok {
		t.Error("an empty branch was accepted")
	}
	if _, ok := f.WorkflowRunsForBranch("main", 0); ok {
		t.Error("a zero limit was accepted")
	}

	merged, ok := f.PullRequestsForBase("main", "merged", 10)
	if !ok || len(merged) != 1 || merged[0].Number != 2 || merged[0].State != model.PrMerged || merged[0].MergeSHA != sha('m') || merged[0].MergedAt.IsZero() {
		t.Errorf("merged = %+v ok=%v", merged, ok)
	}
	closed, _ := f.PullRequestsForBase("main", "closed", 10)
	if len(closed) != 1 || closed[0].Number != 3 {
		t.Errorf("closed (merged excluded) = %+v", closed)
	}
	all, _ := f.PullRequestsForBase("main", "all", 2)
	if len(all) != 2 {
		t.Errorf("all with limit 2 = %d", len(all))
	}
	if _, ok := f.PullRequestsForBase("main", "bogus", 5); ok {
		t.Error("an unknown state was accepted")
	}
	if _, ok := f.PullRequestsForBase("main", "open", 0); ok {
		t.Error("a zero limit was accepted")
	}
}

func TestForgeReadsDegradeOnFailure(t *testing.T) {
	g := newFakeGitHub(t) // every route 404s
	f, _ := newTestClient(t, g).ForgeFor(repoLotan)
	if f.PullRequestForBranch("feat") != nil {
		t.Error("PullRequestForBranch of a failed read is not nil")
	}
	if f.CIState(sha('a'), "feat") != model.CiUnknown {
		t.Error("CIState of a failed read is not unknown")
	}
	if _, ok := f.WorkflowRunsForSHA(sha('a')); ok {
		t.Error("WorkflowRunsForSHA of a failed read is ok")
	}
	if _, ok := f.WorkflowRunsForBranch("main", 10); ok {
		t.Error("WorkflowRunsForBranch of a failed read is ok")
	}
	if _, ok := f.PullRequestsForBase("main", "open", 5); ok {
		t.Error("PullRequestsForBase of a failed read is ok")
	}
	in := model.NewPullRequest(4)
	in.CI = model.CiSuccess
	if got := f.Refresh(in, "feat", nil); got.CI != model.CiSuccess || got.Number != 4 {
		t.Errorf("Refresh of a failed read = %+v, want pr as given", got)
	}
}

func TestForgeRefreshReadsDetailReviewsAndRequiredChecks(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/4", 200, map[string]any{
		"number": 4, "state": "open", "draft": true, "commits": 2, "user": map[string]string{"login": "me"},
		"head": map[string]string{"sha": sha('c')}, "created_at": "2030-01-01T00:00:00Z",
	})
	g.json("GET /repos/tehomio/lotan/pulls/4/reviews", 200, []any{
		map[string]any{"id": 1, "user": map[string]string{"login": "r1"}, "state": "CHANGES_REQUESTED"},
		map[string]any{"id": 2, "user": map[string]string{"login": "r2"}, "state": "APPROVED"},
	})
	g.json("GET /repos/tehomio/lotan/pulls/4/commits", 200, []any{
		map[string]any{"author": map[string]string{"login": "me"}},
		map[string]any{"author": map[string]string{"login": "bot"}},
		map[string]any{"author": nil},
	})
	g.json("GET /repos/tehomio/lotan/actions/runs", 200, map[string]any{"workflow_runs": []any{
		map[string]any{"id": 1, "workflow_id": 1, "name": "ci", "head_sha": sha('c'), "status": "completed", "conclusion": "failure"},
		map[string]any{"id": 2, "workflow_id": 1, "name": "ci", "head_sha": sha('c'), "status": "completed", "conclusion": "success"},
		map[string]any{"id": 3, "workflow_id": 2, "name": "docs", "head_sha": sha('c'), "status": "completed", "conclusion": "failure"},
	}})
	g.json("GET /repos/tehomio/lotan/commits/"+sha('c')+"/status", 200, map[string]any{"state": "success", "statuses": []any{map[string]string{"context": "ext", "state": "success"}}})
	f, _ := newTestClient(t, g).ForgeFor(repoLotan)

	got := f.Refresh(model.NewPullRequest(4), "feat", []string{"ci", "ext"})
	if got.State != model.PrOpen || !got.IsDraft || got.Commits != 2 || got.HeadSHA != sha('c') ||
		got.ReviewDecision != "CHANGES_REQUESTED" || got.ChangesRequested != 1 || got.ForeignCommits != 1 {
		t.Errorf("Refresh = %+v", got)
	}
	if got.CI != model.CiSuccess { // only the named checks count: ci (newest run) + ext
		t.Errorf("CI with named checks = %q, want success", got.CI)
	}
	if all := f.Refresh(model.NewPullRequest(4), "feat", nil); all.CI != model.CiFailure { // docs fails
		t.Errorf("CI judging every check = %q, want failure", all.CI)
	}
	if none := f.Refresh(model.NewPullRequest(4), "feat", []string{"nonexistent"}); none.CI != model.CiUnknown {
		t.Errorf("CI of a check nothing reported = %q, want unknown", none.CI)
	}
	if pending := f.Refresh(model.NewPullRequest(4), "feat", []string{"ci", "never-ran"}); pending.CI != model.CiPending {
		t.Errorf("CI with a named check not yet reported = %q, want pending", pending.CI)
	}
}

func TestForgeCreatePullRequestAndMetadata(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("POST /repos/tehomio/lotan/pulls", 201, map[string]any{
		"number": 12, "state": "open", "draft": true, "html_url": "u", "head": map[string]string{"sha": sha('d')},
	})
	g.json("POST /repos/tehomio/lotan/pulls/12/requested_reviewers", 201, map[string]any{})
	g.json("POST /repos/tehomio/lotan/issues/12/labels", 200, []any{})
	f, _ := newTestClient(t, g).ForgeFor(repoLotan)

	p, err := f.CreatePullRequest(forge.CreatePROptions{
		Head: "feat", Base: "main", Title: "T", Body: "B", Draft: true,
		Reviewers: []string{"alice"}, Teams: []string{"tehomio/core"}, Labels: []string{"lotan"},
	})
	if err != nil || p.Number != 12 || !p.IsDraft || p.State != model.PrOpen {
		t.Fatalf("CreatePullRequest = %+v, %v", p, err)
	}
	create := g.find("POST /repos/tehomio/lotan/pulls")[0]
	var sent map[string]any
	_ = json.Unmarshal([]byte(create.body), &sent)
	if sent["head"] != "feat" || sent["base"] != "main" || sent["title"] != "T" || sent["body"] != "B" || sent["draft"] != true {
		t.Errorf("create body = %s", create.body)
	}
	if got := g.find("POST /repos/tehomio/lotan/pulls/12/requested_reviewers")[0].body; got != `{"reviewers":["alice"],"team_reviewers":["core"]}` {
		t.Errorf("reviewers body = %s", got)
	}
	if got := g.find("POST /repos/tehomio/lotan/issues/12/labels")[0].body; got != `{"labels":["lotan"]}` {
		t.Errorf("labels body = %s", got)
	}

	// Metadata failing after a successful create: the PR comes back with a *MetadataError.
	g2 := newFakeGitHub(t)
	g2.json("POST /repos/tehomio/lotan/pulls", 201, map[string]any{"number": 13, "state": "open"})
	g2.json("POST /repos/tehomio/lotan/issues/13/labels", 500, map[string]string{"message": "boom"})
	f2, _ := newTestClient(t, g2).ForgeFor(repoLotan)
	p2, err := f2.CreatePullRequest(forge.CreatePROptions{Head: "h", Base: "main", Title: "T", Labels: []string{"x"}})
	var meta *forge.MetadataError
	if !errors.As(err, &meta) || p2 == nil || p2.Number != 13 {
		t.Fatalf("pr=%+v err=%v; want the PR with a *MetadataError", p2, err)
	}
	if err := f2.ApplyReviewMetadata(13, nil, nil, nil); err != nil {
		t.Errorf("empty metadata = %v, want no-op", err)
	}
}

func TestForgeMarkReadyUsesGraphQLOnlyForDrafts(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/20", 200, map[string]any{"number": 20, "draft": true, "node_id": "PR_node20"})
	g.json("GET /repos/tehomio/lotan/pulls/21", 200, map[string]any{"number": 21, "draft": false, "node_id": "PR_node21"})
	g.json("POST /graphql", 200, map[string]any{"data": map[string]any{}})
	f, _ := newTestClient(t, g).ForgeFor(repoLotan)

	if err := f.MarkReady(20); err != nil {
		t.Fatal(err)
	}
	gql := g.find("POST /graphql")
	if len(gql) != 1 || !strings.Contains(gql[0].body, "markPullRequestReadyForReview") || !strings.Contains(gql[0].body, "PR_node20") {
		t.Fatalf("graphql requests = %+v", gql)
	}
	if err := f.MarkReady(21); err != nil || len(g.find("POST /graphql")) != 1 {
		t.Errorf("a ready PR triggered a mutation (err=%v)", err)
	}

	g2 := newFakeGitHub(t)
	g2.json("GET /repos/tehomio/lotan/pulls/20", 200, map[string]any{"number": 20, "draft": true, "node_id": "n"})
	g2.json("POST /graphql", 200, map[string]any{"errors": []any{map[string]string{"message": "denied"}}})
	f2, _ := newTestClient(t, g2).ForgeFor(repoLotan)
	if err := f2.MarkReady(20); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("GraphQL errors = %v, want a failure", err)
	}
}

func TestGraphQLEndpointForGHES(t *testing.T) {
	// MarkReady derives https://ghe.example.com/api/graphql from /api/v3.
	g := newFakeGitHub(t)
	g.json("GET /api/v3/repos/tehomio/lotan/pulls/1", 200, map[string]any{"draft": true, "node_id": "n"})
	g.json("POST /api/graphql", 200, map[string]any{"data": map[string]any{}})
	tokenFile := filepath.Join(t.TempDir(), "t")
	writeFile(t, tokenFile, []byte("tok"))
	c2, err := New(Config{TokenFile: tokenFile, APIURL: g.srv.URL + "/api/v3"})
	if err != nil {
		t.Fatal(err)
	}
	fa, _ := c2.ForgeFor(repoLotan)
	if err := fa.MarkReady(1); err != nil {
		t.Fatal(err)
	}
	if len(g.find("POST /api/graphql")) != 1 {
		t.Errorf("requests = %v", g.requests())
	}
}

func TestForgeListReviewFeedbackAndReply(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/3", 200, map[string]any{"number": 3, "user": map[string]string{"login": "author"}})
	g.json("GET /repos/tehomio/lotan/pulls/3/reviews", 200, []any{
		map[string]any{"id": 1, "user": map[string]string{"login": "rev"}, "state": "CHANGES_REQUESTED", "body": "fix", "submitted_at": "2030-01-02T00:00:00Z"},
		map[string]any{"id": 2, "user": map[string]string{"login": "rev"}, "state": "COMMENTED", "body": " ", "submitted_at": "2030-01-02T00:00:00Z"},
		map[string]any{"id": 3, "user": map[string]string{"login": "author"}, "state": "CHANGES_REQUESTED", "submitted_at": "2030-01-02T00:00:00Z"},
		map[string]any{"id": 4, "user": map[string]string{"login": "rev"}, "state": "APPROVED", "submitted_at": "2030-01-02T00:00:00Z"},
		map[string]any{"id": 5, "user": map[string]string{"login": "old"}, "state": "CHANGES_REQUESTED", "submitted_at": "2029-01-01T00:00:00Z"},
	})
	g.json("GET /repos/tehomio/lotan/pulls/3/comments", 200, []any{
		map[string]any{"id": 77, "user": map[string]string{"login": "rev"}, "body": "inline", "path": "a.go", "line": 4, "created_at": "2030-01-01T00:00:00Z"},
		map[string]any{"id": 78, "user": map[string]string{"login": "robot", "type": "Bot"}, "body": "bot", "created_at": "2030-01-03T00:00:00Z"},
	})
	g.json("POST /repos/tehomio/lotan/pulls/3/comments/77/replies", 201, map[string]any{})
	f, _ := newTestClient(t, g).ForgeFor(repoLotan)

	got, err := f.ListReviewFeedback(3, time.Date(2029, 6, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range got {
		ids = append(ids, c.ID)
	}
	if strings.Join(ids, ",") != "77,review-1" { // oldest first; author, bot, empty COMMENTED, APPROVED and old dropped
		t.Errorf("feedback ids = %v", ids)
	}
	if got[0].Path != "a.go" || got[0].Line != 4 || got[0].State != "COMMENTED" || got[1].State != forge.ReviewChangesRequested {
		t.Errorf("feedback = %+v", got)
	}
	if err := f.ReplyToReviewComment(3, "77", "done"); err != nil {
		t.Fatal(err)
	}
	if body := g.find("POST /repos/tehomio/lotan/pulls/3/comments/77/replies")[0].body; body != `{"body":"done"}` {
		t.Errorf("reply body = %s", body)
	}
	if err := f.ReplyToReviewComment(3, "../x", "b"); err == nil {
		t.Error("a non-numeric comment id was accepted")
	}
}

// ---- closeout: CIState, MarkReady, CreatePR ----

// @spec-ref: openspec/specs/lotan/forge/spec.md#Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads
func TestCloseoutCIStateFoldsRunsAndStatusPessimistically(t *testing.T) {
	for name, tc := range map[string]struct {
		runs   []map[string]any
		status map[string]any
		want   model.CiState
	}{
		"nothing reports": {want: model.CiUnknown},
		"green run": {
			runs: []map[string]any{{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "success"}},
			want: model.CiSuccess,
		},
		"red run beats green status": {
			runs:   []map[string]any{{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "failure"}},
			status: map[string]any{"state": "success", "statuses": []any{map[string]string{"context": "x", "state": "success"}}},
			want:   model.CiFailure,
		},
		"running run is pending": {
			runs: []map[string]any{{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "in_progress", "conclusion": ""}},
			want: model.CiPending,
		},
		"status alone counts": {
			status: map[string]any{"state": "success", "statuses": []any{map[string]string{"context": "x", "state": "success"}}},
			want:   model.CiSuccess,
		},
		"held run (action_required, no jobs) is unknown, not failure": {
			runs: []map[string]any{{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "action_required"}},
			want: model.CiUnknown,
		},
		"held run beside a green run is unknown": {
			runs: []map[string]any{
				{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "action_required"},
				{"id": 2, "workflow_id": 8, "head_sha": sha40, "status": "completed", "conclusion": "success"},
			},
			want: model.CiUnknown,
		},
		"held run beside a real failure is failure": {
			runs: []map[string]any{
				{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "action_required"},
				{"id": 2, "workflow_id": 8, "head_sha": sha40, "status": "completed", "conclusion": "failure"},
			},
			want: model.CiFailure,
		},
		"held run beside a failing status is failure": {
			runs:   []map[string]any{{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "action_required"}},
			status: map[string]any{"state": "failure", "statuses": []any{map[string]string{"context": "x", "state": "failure"}}},
			want:   model.CiFailure,
		},
		"held run superseded by a green rerun is success": {
			runs: []map[string]any{
				{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "action_required"},
				{"id": 2, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "success"},
			},
			want: model.CiSuccess,
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.handle("GET /repos/tehomio/lotan/actions/runs", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("head_sha") != sha40 {
					t.Errorf("head_sha = %q", r.URL.Query().Get("head_sha"))
				}
				writeJSON(w, http.StatusOK, map[string]any{"workflow_runs": tc.runs})
			})
			if tc.status == nil {
				tc.status = map[string]any{"state": "pending", "statuses": []any{}}
			}
			g.json("GET /repos/tehomio/lotan/commits/"+sha40+"/status", http.StatusOK, tc.status)
			got, err := newTestClient(t, g).CIState(context.Background(), repoLotan, sha40)
			if err != nil || got != tc.want {
				t.Fatalf("CIState = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestForgeForCIStateTreatsHeldRunsAsUnknownNotFailure(t *testing.T) {
	held := map[string]any{"id": 1, "workflow_id": 9, "head_sha": sha40, "status": "completed", "conclusion": "action_required"}
	failed := map[string]any{"id": 2, "workflow_id": 8, "head_sha": sha40, "status": "completed", "conclusion": "failure"}
	for name, tc := range map[string]struct {
		runs []map[string]any
		want model.CiState
	}{
		"held only is unknown":                 {runs: []map[string]any{held}, want: model.CiUnknown},
		"held beside a real failure is failed": {runs: []map[string]any{held, failed}, want: model.CiFailure},
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.json("GET /repos/tehomio/lotan/actions/runs", http.StatusOK, map[string]any{"workflow_runs": tc.runs})
			g.json("GET /repos/tehomio/lotan/commits/"+sha40+"/status", http.StatusOK, map[string]any{"state": "pending", "statuses": []any{}})
			f, err := newTestClient(t, g).ForgeFor(repoLotan)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.CIState(sha40, "feat"); got != tc.want {
				t.Fatalf("ForgeFor CIState = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCloseoutCIStateRefusesMalformedSHAAndSurfacesReadErrors(t *testing.T) {
	g := newFakeGitHub(t)
	c := newTestClient(t, g)
	if got, err := c.CIState(context.Background(), repoLotan, "not-a-sha"); err == nil || got != model.CiUnknown {
		t.Fatalf("malformed SHA: %v, %v; want an error and CiUnknown", got, err)
	}
	if g.count() != 0 {
		t.Errorf("a malformed SHA made %d requests", g.count())
	}
	g.json("GET /repos/tehomio/lotan/actions/runs", http.StatusInternalServerError, map[string]string{"message": "boom " + testToken})
	g.json("GET /repos/tehomio/lotan/commits/"+sha40+"/status", http.StatusOK, map[string]any{"state": "success"})
	got, err := c.CIState(context.Background(), repoLotan, sha40)
	if err == nil || got != model.CiUnknown {
		t.Fatalf("read failure: %v, %v; want an error and CiUnknown", got, err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Errorf("token leaked into %q", err)
	}
}

func TestCloseoutMarkReadyUsesTheGraphQLNodeAndScrubsErrors(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/20", 200, map[string]any{"number": 20, "draft": true, "node_id": "PR_node20"})
	g.json("POST /graphql", 200, map[string]any{"data": map[string]any{}})
	if err := newTestClient(t, g).MarkReady(context.Background(), repoLotan, 20); err != nil {
		t.Fatal(err)
	}
	gql := g.find("POST /graphql")
	if len(gql) != 1 || !strings.Contains(gql[0].body, "markPullRequestReadyForReview") || !strings.Contains(gql[0].body, `"id":"PR_node20"`) {
		t.Fatalf("graphql requests = %+v", gql)
	}

	g2 := newFakeGitHub(t)
	g2.json("GET /repos/tehomio/lotan/pulls/20", 200, map[string]any{"draft": true, "node_id": "n"})
	g2.json("POST /graphql", 200, map[string]any{"errors": []any{map[string]string{"message": "denied for " + testToken}}})
	err := newTestClient(t, g2).MarkReady(context.Background(), repoLotan, 20)
	if err == nil || !strings.Contains(err.Error(), "denied") || strings.Contains(err.Error(), testToken) {
		t.Errorf("GraphQL error = %v; want a scrubbed failure", err)
	}

	before := g2.count()
	if err := newTestClient(t, g2).MarkReady(context.Background(), repoLotan, 0); err == nil {
		t.Error("PR number 0 accepted")
	}
	if g2.count() != before {
		t.Errorf("PR number 0 made %d requests", g2.count()-before)
	}
}

// @spec-ref: openspec/specs/lotan/forge/spec.md#Head-pinned ready-for-review transition in `internal/hubforge`
func TestMarkPRReadyRefusesInvalidInputsWithoutHTTP(t *testing.T) {
	g := newFakeGitHub(t)
	c := newTestClient(t, g)
	ctx := context.Background()
	for name, err := range map[string]error{
		"zero number": c.MarkPRReady(ctx, repoLotan, 0, sha40),
		"empty sha":   c.MarkPRReady(ctx, repoLotan, 7, ""),
		"short sha":   c.MarkPRReady(ctx, repoLotan, 7, "abcdef"),
		"non-hex sha": c.MarkPRReady(ctx, repoLotan, 7, "zzzzzzzz"),
	} {
		if err == nil {
			t.Errorf("%s: MarkPRReady was not refused", name)
		}
	}
	if g.count() != 0 {
		t.Errorf("%d requests reached GitHub", g.count())
	}
}

// @spec-ref: openspec/specs/lotan/forge/spec.md#Head-pinned ready-for-review transition in `internal/hubforge`
func TestMarkPRReadyDraftAndAlreadyReady(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/20", 200, map[string]any{
		"number":  20,
		"draft":   true,
		"node_id": "PR_node20",
		"head":    map[string]any{"sha": sha40},
	})
	g.json("GET /repos/tehomio/lotan/pulls/21", 200, map[string]any{
		"number":  21,
		"draft":   false,
		"node_id": "PR_node21",
		"head":    map[string]any{"sha": sha40},
	})
	g.json("POST /graphql", 200, map[string]any{"data": map[string]any{}})

	prs := newTestClient(t, g).PullRequests()
	if err := prs.MarkPRReady(context.Background(), repoLotan, 20, strings.ToUpper(sha40)); err != nil {
		t.Fatalf("draft MarkPRReady = %v", err)
	}
	gql := g.find("POST /graphql")
	if len(gql) != 1 || !strings.Contains(gql[0].body, "markPullRequestReadyForReview") || !strings.Contains(gql[0].body, `"id":"PR_node20"`) {
		t.Fatalf("graphql requests = %+v", gql)
	}

	if err := prs.MarkPRReady(context.Background(), repoLotan, 21, sha40); err != nil {
		t.Fatalf("already-ready MarkPRReady = %v", err)
	}
	if len(g.find("POST /graphql")) != 1 {
		t.Errorf("already-ready PR triggered a GraphQL mutation: %+v", g.find("POST /graphql"))
	}
}

// @spec-ref: openspec/specs/lotan/forge/spec.md#Head-pinned ready-for-review transition in `internal/hubforge`
func TestMarkPRReadyHeadMismatchRefusesBeforeNoOp(t *testing.T) {
	otherSHA := strings.Repeat("b", 40)
	for _, draft := range []bool{true, false} {
		name := "draft"
		if !draft {
			name = "already-ready"
		}
		t.Run(name, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.json("GET /repos/tehomio/lotan/pulls/22", 200, map[string]any{
				"number":  22,
				"draft":   draft,
				"node_id": "PR_node22",
				"head":    map[string]any{"sha": otherSHA},
			})
			g.json("POST /graphql", 200, map[string]any{"data": map[string]any{}})

			err := newTestClient(t, g).PullRequests().MarkPRReady(context.Background(), repoLotan, 22, sha40)
			if !errors.Is(err, supervisorforge.ErrMarkReadyHeadMismatch) {
				t.Fatalf("err = %v, want ErrMarkReadyHeadMismatch", err)
			}
			if len(g.find("POST /graphql")) != 0 {
				t.Errorf("head mismatch triggered GraphQL mutation: %+v", g.find("POST /graphql"))
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/forge/spec.md#Head-pinned ready-for-review transition in `internal/hubforge`
func TestMarkPRReadyRefusesDisallowedRepoWithoutHTTP(t *testing.T) {
	g := newFakeGitHub(t)
	mint, _ := mintHandler("ghs_" + strings.Repeat("1", 30))
	g.handle("POST /app/installations/99/access_tokens", mint)
	c := newAppClient(t, g, "lotan")
	out := hubstore.Repo{RepoName: "tehomio/zaphon"}
	if err := c.MarkPRReady(context.Background(), out, 1, sha40); !errors.Is(err, ErrRepoNotAllowed) {
		t.Fatalf("err = %v, want ErrRepoNotAllowed", err)
	}
	if g.count() != 0 {
		t.Errorf("%d requests for a disallowed repository", g.count())
	}
}

func TestCloseoutCreatePRRequestShapeAndValidation(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("POST /repos/tehomio/lotan/pulls", http.StatusCreated, map[string]any{"number": 77, "html_url": "https://github.com/tehomio/lotan/pull/77"})
	c := newTestClient(t, g)
	pr, err := c.CreatePR(context.Background(), repoLotan, "epic/x", "main", "feat: x", "body", true)
	if err != nil || pr.Number != 77 || pr.URL != "https://github.com/tehomio/lotan/pull/77" {
		t.Fatalf("CreatePR = %+v, %v", pr, err)
	}
	reqs := g.find("POST /repos/tehomio/lotan/pulls")
	if len(reqs) != 1 {
		t.Fatalf("requests = %v", g.requests())
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(reqs[0].body), &sent); err != nil {
		t.Fatal(err)
	}
	if sent["head"] != "epic/x" || sent["base"] != "main" || sent["title"] != "feat: x" || sent["body"] != "body" || sent["draft"] != true {
		t.Errorf("request body = %v", sent)
	}

	before := g.count()
	for _, args := range [][3]string{{"", "main", "t"}, {"h", " ", "t"}, {"h", "main", ""}} {
		if _, err := c.CreatePR(context.Background(), repoLotan, args[0], args[1], args[2], "", false); err == nil {
			t.Errorf("CreatePR(%q,%q,%q) accepted", args[0], args[1], args[2])
		}
	}
	if g.count() != before {
		t.Errorf("invalid CreatePR made %d requests", g.count()-before)
	}
}

func TestCloseoutRefusesDisallowedReposBeforeAnyRequest(t *testing.T) {
	g := newFakeGitHub(t)
	mint, _ := mintHandler("ghs_" + strings.Repeat("1", 30))
	g.handle("POST /app/installations/99/access_tokens", mint)
	c := newAppClient(t, g, "lotan")
	out := hubstore.Repo{RepoName: "tehomio/zaphon"}
	ctx := context.Background()
	if _, err := c.CIState(ctx, out, sha40); !errors.Is(err, ErrRepoNotAllowed) {
		t.Errorf("CIState err = %v", err)
	}
	if err := c.MarkReady(ctx, out, 1); !errors.Is(err, ErrRepoNotAllowed) {
		t.Errorf("MarkReady err = %v", err)
	}
	if _, err := c.CreatePR(ctx, out, "h", "main", "t", "", false); !errors.Is(err, ErrRepoNotAllowed) {
		t.Errorf("CreatePR err = %v", err)
	}
	if g.count() != 0 {
		t.Errorf("%d requests for a disallowed repository", g.count())
	}
}

func TestETagConditionalGETServesCachedBodyOn304(t *testing.T) {
	var (
		mu       sync.Mutex
		sawINM   = map[string]int{}
		notMods  = map[string]int{}
		prsETag  = `"prs-v1"`
		prsTitle = "PR 1"
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		serve := func(etag string, body any, link string) {
			if inm := r.Header.Get("If-None-Match"); inm != "" {
				sawINM[key]++
				if inm == etag {
					notMods[key]++
					w.Header().Set("ETag", etag)
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", etag)
			if link != "" {
				w.Header().Set("Link", link)
			}
			_ = json.NewEncoder(w).Encode(body)
		}
		switch r.URL.Path {
		case "/repos/tehomio/lotan/pulls":
			p := pr(1, "alice", sha40)
			p["title"] = prsTitle
			serve(prsETag, []any{p}, "")
		case "/repos/tehomio/lotan/pulls/1":
			serve(`"pr1-v1"`, map[string]any{"mergeable": true, "mergeable_state": "clean"}, "")
		case "/repos/tehomio/lotan/pulls/1/files":
			if r.URL.Query().Get("page") == "2" {
				serve(`"files-p2"`, []map[string]string{{"filename": "b.go"}}, "")
			} else {
				next := fmt.Sprintf("<%s/repos/tehomio/lotan/pulls/1/files?page=2&per_page=100>; rel=\"next\"", srv.URL)
				serve(`"files-p1"`, []map[string]string{{"filename": "a.go"}}, next)
			}
		case "/repos/tehomio/lotan/actions/runs":
			serve(`"runs-v1"`, map[string]any{"workflow_runs": []map[string]any{
				{"id": 1, "workflow_id": 10, "head_sha": sha40, "status": "completed", "conclusion": "success"},
			}}, "")
		case "/repos/tehomio/lotan/commits/" + sha40 + "/status":
			serve(`"status-v1"`, map[string]any{"state": "success", "statuses": []any{}}, "")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tokFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokFile, []byte(testToken+"\n"))
	c, err := New(Config{TokenFile: tokFile, APIURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	// First pass warms ETag cache for ListOpenPRs, PRFiles (2 pages), and CIState.
	prs, err := c.ListOpenPRs(ctx, repoLotan, nil, nil)
	if err != nil || len(prs) != 1 || prs[0].Title != "PR 1" || prs[0].ChecksState != "SUCCESS" {
		t.Fatalf("first ListOpenPRs = %+v err=%v", prs, err)
	}
	files, err := c.PRFiles(ctx, repoLotan, 1)
	if err != nil || len(files) != 2 || files[0] != "a.go" || files[1] != "b.go" {
		t.Fatalf("first PRFiles = %v err=%v", files, err)
	}
	ci, err := c.CIState(ctx, repoLotan, sha40)
	if err != nil || ci != model.CiSuccess {
		t.Fatalf("first CIState = %v err=%v", ci, err)
	}

	// Second pass must send If-None-Match and receive 304, serving cached bodies
	// (including Link pagination on PRFiles page 1 -> page 2).
	prs, err = c.ListOpenPRs(ctx, repoLotan, nil, nil)
	if err != nil || len(prs) != 1 || prs[0].Title != "PR 1" || prs[0].ChecksState != "SUCCESS" {
		t.Fatalf("second ListOpenPRs = %+v err=%v", prs, err)
	}
	files, err = c.PRFiles(ctx, repoLotan, 1)
	if err != nil || len(files) != 2 || files[0] != "a.go" || files[1] != "b.go" {
		t.Fatalf("second PRFiles = %v err=%v", files, err)
	}
	ci, err = c.CIState(ctx, repoLotan, sha40)
	if err != nil || ci != model.CiSuccess {
		t.Fatalf("second CIState = %v err=%v", ci, err)
	}

	mu.Lock()
	for _, key := range []string{
		"/repos/tehomio/lotan/pulls?per_page=100&state=open",
		"/repos/tehomio/lotan/pulls/1",
		"/repos/tehomio/lotan/pulls/1/files?per_page=100",
		"/repos/tehomio/lotan/pulls/1/files?page=2&per_page=100",
		"/repos/tehomio/lotan/actions/runs?head_sha=" + sha40 + "&per_page=100",
		"/repos/tehomio/lotan/commits/" + sha40 + "/status",
	} {
		if notMods[key] == 0 {
			t.Errorf("%s: expected >= 1 304 Not Modified hit (sawINM=%d)", key, sawINM[key])
		}
	}
	// Mutate upstream ETag and body; next read must return fresh data.
	prsETag = `"prs-v2"`
	prsTitle = "PR 1 updated"
	mu.Unlock()

	prs, err = c.ListOpenPRs(ctx, repoLotan, nil, nil)
	if err != nil || len(prs) != 1 || prs[0].Title != "PR 1 updated" {
		t.Fatalf("updated ListOpenPRs = %+v err=%v", prs, err)
	}

	// Bounded memory: LRU evicts the oldest entry past capacity.
	cache := newETagCache(2)
	cache.put("u1", "e1", []byte("1"), nil)
	cache.put("u2", "e2", []byte("2"), nil)
	_, _ = cache.get("u1") // u1 is now MRU; u2 is LRU
	cache.put("u3", "e3", []byte("3"), nil)
	if _, ok := cache.get("u2"); ok {
		t.Error("expected LRU entry u2 to be evicted")
	}
	if _, ok := cache.get("u1"); !ok {
		t.Error("expected MRU entry u1 to remain cached")
	}
}

func TestRateLimitBackoffShortCircuitsUntilReset(t *testing.T) {
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	var (
		mu      sync.Mutex
		hits    int
		mode    = "403-rl"
		resetAt = now.Add(2 * time.Minute)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		m := mode
		rst := resetAt
		mu.Unlock()
		switch m {
		case "403-rl":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(rst.Unix()))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded for installation ID 191035289"}`))
		case "low-remaining":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-RateLimit-Remaining", "10")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(rst.Unix()))
			_, _ = w.Write([]byte(`[]`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	tokFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokFile, []byte(testToken+"\n"))
	c, err := New(Config{TokenFile: tokFile, APIURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.now = func() time.Time { return now }
	ctx := context.Background()

	// 1. Reactive 403 rate limit records installation-wide backoff.
	_, err = c.ListOpenPRs(ctx, repoLotan, nil, nil)
	var rl *supervisorforge.RateLimitError
	if !errors.Is(err, supervisorforge.ErrRateLimited) || !errors.As(err, &rl) || rl.RetryAfter != 2*time.Minute {
		t.Fatalf("first call err = %v, want 2m RateLimitError", err)
	}

	// Subsequent requests short-circuit without touching the server.
	now = now.Add(30 * time.Second)
	if _, err := c.PRFiles(ctx, repoLotan, 1); !errors.Is(err, supervisorforge.ErrRateLimited) {
		t.Fatalf("short-circuit PRFiles err = %v, want ErrRateLimited", err)
	}
	if _, err := c.CIState(ctx, repoLotan, sha40); !errors.Is(err, supervisorforge.ErrRateLimited) {
		t.Fatalf("short-circuit CIState err = %v, want ErrRateLimited", err)
	}
	fg, err := c.ForgeFor(repoLotan)
	if err != nil {
		t.Fatalf("ForgeFor: %v", err)
	}
	aware, ok := fg.(interface{ RateLimitWait() time.Duration })
	if !ok || aware.RateLimitWait() != 90*time.Second {
		t.Fatalf("ForgeFor RateLimitWait = %v (ok=%v), want 90s", aware.RateLimitWait(), ok)
	}
	mu.Lock()
	if hits != 1 {
		t.Fatalf("server hits during backoff = %d, want 1", hits)
	}
	// 2. Advance past reset: server returns 200 OK with very low remaining ->
	// current call succeeds, next call pauses proactively until reset.
	now = resetAt.Add(time.Second)
	resetAt = now.Add(90 * time.Second)
	mode = "low-remaining"
	mu.Unlock()

	if _, err := c.ListOpenPRs(ctx, repoLotan, nil, nil); err != nil {
		t.Fatalf("post-reset ListOpenPRs err = %v, want nil", err)
	}
	if _, err := c.ListOpenPRs(ctx, repoLotan, nil, nil); !errors.Is(err, supervisorforge.ErrRateLimited) {
		t.Fatalf("proactive low-remaining pause err = %v, want ErrRateLimited", err)
	}
	mu.Lock()
	if hits != 2 {
		t.Fatalf("server hits after proactive pause = %d, want 2", hits)
	}
	now = resetAt.Add(time.Second)
	mode = "ok"
	mu.Unlock()

	if _, err := c.ListOpenPRs(ctx, repoLotan, nil, nil); err != nil {
		t.Fatalf("resumed ListOpenPRs err = %v, want nil", err)
	}
}

// ---- release PR reads ----

func TestGetPRHydratesAnOpenPRFromOneDetailRead(t *testing.T) {
	g := newFakeGitHub(t)
	head := sha('1')
	g.handle("GET /repos/tehomio/lotan/pulls/7", func(w http.ResponseWriter, _ *http.Request) {
		d := pr(7, "release-bot", head, "autorelease: pending")
		d["state"] = "open"
		d["mergeable"] = true
		d["mergeable_state"] = "clean"
		writeJSON(w, 200, d)
	})
	g.json("GET /repos/tehomio/lotan/actions/runs", 200, map[string]any{
		"workflow_runs": []any{map[string]any{"id": 1, "workflow_id": 1, "head_sha": head, "status": "completed", "conclusion": "success"}},
	})
	g.json("GET /repos/tehomio/lotan/commits/"+head+"/status", 200, map[string]any{"state": "pending", "statuses": []any{}})

	got, mergeCommit, merged, err := newTestClient(t, g).PullRequests().GetPR(context.Background(), repoLotan, 7)
	if err != nil || merged || mergeCommit != "" {
		t.Fatalf("GetPR = merge=%q merged=%v err=%v; want open", mergeCommit, merged, err)
	}
	if got.Number != 7 || got.HeadSHA != head || got.Author != "release-bot" || got.Mergeable != "MERGEABLE" ||
		got.MergeStateStatus != "CLEAN" || got.ChecksState != "SUCCESS" {
		t.Fatalf("summary = %+v, want hydrated MERGEABLE/CLEAN/SUCCESS", got)
	}
	if n := len(g.find("GET /repos/tehomio/lotan/pulls/7")); n != 1 {
		t.Errorf("%d detail reads, want 1", n)
	}
}

func TestGetPRMergedReportsMergeCommitWithoutHydration(t *testing.T) {
	g := newFakeGitHub(t)
	g.handle("GET /repos/tehomio/lotan/pulls/8", func(w http.ResponseWriter, _ *http.Request) {
		d := pr(8, "release-bot", sha('2'))
		d["state"] = "closed"
		d["merged_at"] = "2026-01-01T00:00:00Z"
		d["merge_commit_sha"] = sha('9')
		writeJSON(w, 200, d)
	})
	got, mergeCommit, merged, err := newTestClient(t, g).GetPR(context.Background(), repoLotan, 8)
	wantMergedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err != nil || !merged || mergeCommit != sha('9') || got.Number != 8 || got.ChecksState != "" || !got.MergedAt.Equal(wantMergedAt) {
		t.Fatalf("GetPR = %+v merge=%q merged=%v err=%v", got, mergeCommit, merged, err)
	}
	if n := g.count(); n != 1 {
		t.Errorf("%d requests, want only the detail read for a merged PR", n)
	}

	g2 := newFakeGitHub(t)
	g2.handle("GET /repos/tehomio/lotan/pulls/9", func(w http.ResponseWriter, _ *http.Request) {
		d := pr(9, "release-bot", sha('3'))
		d["state"] = "closed"
		d["merge_commit_sha"] = sha('8') // GitHub reports a test-merge sha on closed unmerged PRs
		writeJSON(w, 200, d)
	})
	_, mergeCommit, merged, err = newTestClient(t, g2).GetPR(context.Background(), repoLotan, 9)
	if err != nil || merged || mergeCommit != "" {
		t.Fatalf("closed unmerged: merge=%q merged=%v err=%v; want no merge commit", mergeCommit, merged, err)
	}
}

func TestGetPRRefusesBadNumberAndSurfacesReadErrors(t *testing.T) {
	g := newFakeGitHub(t)
	c := newTestClient(t, g)
	if _, _, _, err := c.GetPR(context.Background(), repoLotan, 0); err == nil {
		t.Error("want an error for PR number 0")
	}
	if g.count() != 0 {
		t.Errorf("%d requests for a refused number, want 0", g.count())
	}
	g.json("GET /repos/tehomio/lotan/pulls/404", 404, map[string]string{"message": "Not Found"})
	if _, _, _, err := c.GetPR(context.Background(), repoLotan, 404); err == nil {
		t.Error("want an error for a missing PR")
	}
}

func TestHydratePRsMarksRunsHeldForApproval(t *testing.T) {
	run := func(id, wf int64, concl string) map[string]any {
		return map[string]any{"id": id, "workflow_id": wf, "head_sha": sha('b'), "status": "completed", "conclusion": concl}
	}
	for name, tc := range map[string]struct {
		runs   []any
		status string
		checks string
		held   bool
	}{
		"only held runs":               {runs: []any{run(1, 7, "action_required"), run(2, 8, "action_required")}, checks: "FAILURE", held: true},
		"held beside a green run":      {runs: []any{run(1, 7, "action_required"), run(2, 8, "success")}, checks: "FAILURE", held: true},
		"held beside a real failure":   {runs: []any{run(1, 7, "action_required"), run(2, 8, "failure")}, checks: "FAILURE"},
		"held beside a failing status": {runs: []any{run(1, 7, "action_required")}, status: "failure", checks: "FAILURE"},
		"held run superseded":          {runs: []any{run(1, 7, "action_required"), run(2, 7, "success")}, checks: "SUCCESS"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.json("GET /repos/tehomio/lotan/pulls/2", 200, map[string]any{"mergeable": true, "mergeable_state": "unstable"})
			g.json("GET /repos/tehomio/lotan/actions/runs", 200, map[string]any{"workflow_runs": tc.runs})
			statuses := []any{}
			if tc.status != "" {
				statuses = append(statuses, map[string]string{"context": "x", "state": tc.status})
			}
			g.json("GET /repos/tehomio/lotan/commits/"+sha('b')+"/status", 200, map[string]any{"state": tc.status, "statuses": statuses})
			out, err := newTestClient(t, g).PullRequests().HydratePRs(context.Background(), repoLotan, []supervisorforge.PRSummary{{Number: 2, HeadSHA: sha('b')}})
			if err != nil {
				t.Fatal(err)
			}
			if out[0].ChecksState != tc.checks || out[0].ChecksHeld != tc.held {
				t.Errorf("checks = %q held=%v, want %q held=%v", out[0].ChecksState, out[0].ChecksHeld, tc.checks, tc.held)
			}
		})
	}
}

func TestHydratePRsReadsOnlyTheSelectedPRs(t *testing.T) {
	g := newFakeGitHub(t)
	headB := sha('b')
	g.handle("GET /repos/tehomio/lotan/pulls/{number}", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"mergeable": true, "mergeable_state": "clean", "base": map[string]string{"sha": sha('c')}})
	})
	g.json("GET /repos/tehomio/lotan/actions/runs", 200, map[string]any{"workflow_runs": []any{}})
	g.json("GET /repos/tehomio/lotan/commits/"+headB+"/status", 200, map[string]any{"state": "failure", "statuses": []any{map[string]string{"context": "x", "state": "failure"}}})

	in := []supervisorforge.PRSummary{{Number: 2, HeadSHA: headB}}
	out, err := newTestClient(t, g).PullRequests().HydratePRs(context.Background(), repoLotan, in)
	if err != nil || len(out) != 1 {
		t.Fatalf("HydratePRs = %+v, %v", out, err)
	}
	if out[0].Number != 2 || out[0].Mergeable != "MERGEABLE" || out[0].MergeStateStatus != "CLEAN" ||
		out[0].ChecksState != "FAILURE" || out[0].BaseSHA != sha('c') {
		t.Fatalf("hydrated = %+v", out[0])
	}
	if in[0].ChecksState != "" {
		t.Error("HydratePRs mutated its input")
	}
	// Exactly the selected PR's detail, its runs and its combined status.
	if n := g.count(); n != 3 {
		t.Errorf("request count = %d, want 3", n)
	}
	if n := len(g.find("GET /repos/tehomio/lotan/pulls/2")); n != 1 {
		t.Errorf("GET pulls/2 = %d times, want exactly 1", n)
	}
	c := newTestClient(t, g)
	before := g.count()
	if out, err := c.HydratePRs(context.Background(), repoLotan, nil); err != nil || len(out) != 0 {
		t.Errorf("empty selection = %+v, %v", out, err)
	}
	if _, err := c.HydratePRs(context.Background(), repoLotan, []supervisorforge.PRSummary{{Number: 0}}); err == nil {
		t.Error("want an error for a non-positive PR number")
	}
	if g.count() != before {
		t.Error("an empty selection or invalid PR number must not reach the API")
	}
}

func TestWorkflowRunsForSHA(t *testing.T) {
	g := newFakeGitHub(t)
	head := sha('d')
	g.handle("GET /repos/tehomio/lotan/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("head_sha") != head {
			t.Errorf("head_sha = %q", r.URL.Query().Get("head_sha"))
		}
		writeJSON(w, 200, map[string]any{"workflow_runs": []any{
			map[string]any{"id": 5, "name": "ci", "head_sha": head, "head_branch": "release-please--branches--main", "event": "push",
				"status": "completed", "conclusion": "success", "html_url": "https://x/5", "created_at": "2026-01-01T00:00:00Z"},
			map[string]any{"id": 6, "name": "other", "head_sha": sha('e'), "status": "completed"},
		}})
	})
	c := newTestClient(t, g)
	runs, err := c.PullRequests().WorkflowRunsForSHA(context.Background(), repoLotan, head)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, err = %v; want only the exact-SHA run", runs, err)
	}
	if r := runs[0]; r.DatabaseID != 5 || r.WorkflowName != "ci" || r.Conclusion != "success" || r.URL != "https://x/5" || r.CreatedAt.IsZero() {
		t.Fatalf("run = %+v", r)
	}
	before := g.count()
	if _, err := c.WorkflowRunsForSHA(context.Background(), repoLotan, "not-a-sha"); err == nil {
		t.Error("want an error for a malformed SHA")
	}
	if g.count() != before {
		t.Error("a malformed SHA must not reach the API")
	}
	bad := newFakeGitHub(t)
	bad.json("GET /repos/tehomio/lotan/actions/runs", 500, map[string]string{"message": "boom"})
	if runs, err := newTestClient(t, bad).WorkflowRunsForSHA(context.Background(), repoLotan, head); err == nil {
		t.Errorf("failed read = %+v, nil; want an error, never an empty success", runs)
	}
}

// ---- workflow dispatch, rerun, branch commit and revert PR ----

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
func TestDispatchWorkflowSendsRefAndInputsAndNeverRetries(t *testing.T) {
	g := newFakeGitHub(t)
	g.handle("POST /repos/tehomio/lotan/actions/workflows/infra_deploy_safe.yml/dispatches", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	g.json("POST /repos/tehomio/lotan/actions/workflows/denied.yml/dispatches", http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
	c := newTestClient(t, g)
	ctx := context.Background()

	if err := c.DispatchWorkflow(ctx, repoLotan, "infra_deploy_safe.yml", "main", map[string]string{"step_id": "s1", "nonce": "n"}); err != nil {
		t.Fatal(err)
	}
	reqs := g.find("POST /repos/tehomio/lotan/actions/workflows/infra_deploy_safe.yml/dispatches")
	if len(reqs) != 1 || reqs[0].auth != "Bearer "+testToken {
		t.Fatalf("requests = %+v", reqs)
	}
	var sent struct {
		Ref    string            `json:"ref"`
		Inputs map[string]string `json:"inputs"`
	}
	if err := json.Unmarshal([]byte(reqs[0].body), &sent); err != nil || sent.Ref != "main" || sent.Inputs["step_id"] != "s1" || sent.Inputs["nonce"] != "n" {
		t.Errorf("body = %s (%v)", reqs[0].body, err)
	}

	var apiErr *APIError
	err := c.DispatchWorkflow(ctx, repoLotan, "denied.yml", "main", nil)
	if !errors.As(err, &apiErr) || apiErr.Status != 403 || len(g.find("POST /repos/tehomio/lotan/actions/workflows/denied.yml/dispatches")) != 1 {
		t.Errorf("denied dispatch err = %v", err)
	}

	before := g.count()
	for name, err := range map[string]error{
		"path in workflow": c.DispatchWorkflow(ctx, repoLotan, "../x.yml", "main", nil),
		"not a workflow":   c.DispatchWorkflow(ctx, repoLotan, "build.sh", "main", nil),
		"option as ref":    c.DispatchWorkflow(ctx, repoLotan, "a.yml", "-x", nil),
		"empty ref":        c.DispatchWorkflow(ctx, repoLotan, "a.yml", "", nil),
	} {
		if err == nil {
			t.Errorf("%s: dispatch was not refused", name)
		}
	}
	if g.count() != before {
		t.Error("a refused dispatch reached GitHub")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
func TestListWorkflowRunsNarrowsToDispatchRunsSince(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/actions/workflows/hosts_apply.yml/runs", 200, map[string]any{"workflow_runs": []map[string]any{
		{"id": 9, "name": "hosts", "head_sha": sha40, "head_branch": "main", "event": "workflow_dispatch", "status": "in_progress", "html_url": "https://x/9", "created_at": "2026-03-01T10:01:00Z", "updated_at": "2026-03-01T10:11:00Z"},
	}})
	c := newTestClient(t, g)
	since := time.Date(2026, 3, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))

	runs, err := c.ListWorkflowFileRuns(context.Background(), repoLotan, "hosts_apply.yml", WorkflowRunQuery{Event: "workflow_dispatch", Branch: "main", HeadSHA: sha40, Since: since})
	wantUpdated := time.Date(2026, 3, 1, 10, 11, 0, 0, time.UTC)
	if err != nil || len(runs) != 1 || runs[0].DatabaseID != 9 || runs[0].Status != "in_progress" || runs[0].CreatedAt.IsZero() || !runs[0].UpdatedAt.Equal(wantUpdated) {
		t.Fatalf("runs = %+v, %v (want UpdatedAt=%s)", runs, err, wantUpdated)
	}
	q := g.requests()[0].query
	if q.Get("event") != "workflow_dispatch" || q.Get("branch") != "main" || q.Get("head_sha") != sha40 || q.Get("created") != ">=2026-03-01T09:00:00Z" {
		t.Errorf("query = %v", q)
	}

	g.json("GET /repos/tehomio/lotan/actions/workflows/broken.yml/runs", 500, map[string]string{"message": "boom"})
	if runs, err := c.ListWorkflowFileRuns(context.Background(), repoLotan, "broken.yml", WorkflowRunQuery{}); err == nil || runs != nil {
		t.Errorf("a failed read answered %+v, %v; want an error", runs, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed
func TestRerunWorkflowRun(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("POST /repos/tehomio/lotan/actions/runs/42/rerun-failed-jobs", http.StatusCreated, map[string]string{})
	g.json("POST /repos/tehomio/lotan/actions/runs/43/rerun", http.StatusCreated, map[string]string{})
	g.json("POST /repos/tehomio/lotan/actions/runs/44/rerun-failed-jobs", http.StatusForbidden, map[string]string{"message": "Workflow is already running"})
	c := newTestClient(t, g)
	ctx := context.Background()

	if err := c.RerunFailedJobs(ctx, repoLotan, 42); err != nil {
		t.Fatal(err)
	}
	if err := c.RerunWorkflowRun(ctx, repoLotan, 43); err != nil {
		t.Fatal(err)
	}
	var apiErr *APIError
	if err := c.RerunFailedJobs(ctx, repoLotan, 44); !errors.As(err, &apiErr) || apiErr.Status != 403 {
		t.Errorf("running run err = %v, want a 403 APIError", err)
	}
	before := g.count()
	if c.RerunFailedJobs(ctx, repoLotan, 0) == nil || c.RerunWorkflowRun(ctx, repoLotan, -1) == nil {
		t.Error("a non-positive run id was accepted")
	}
	if g.count() != before {
		t.Error("a refused rerun reached GitHub")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
func TestGetFileAndCommitFile(t *testing.T) {
	g := newFakeGitHub(t)
	body := "tag: v1\n# {\"$imagepolicy\": \"flux:lotan\"}\n"
	g.handle("GET /repos/tehomio/lotan/contents/deploy/image tag.yaml", func(w http.ResponseWriter, _ *http.Request) {
		enc := base64.StdEncoding.EncodeToString([]byte(body))
		writeJSON(w, 200, map[string]any{"type": "file", "encoding": "base64", "sha": sha40, "content": enc[:10] + "\n" + enc[10:] + "\n"})
	})
	g.json("GET /repos/tehomio/lotan/contents/deploy", 200, []map[string]string{{"type": "file"}})
	g.handle("PUT /repos/tehomio/lotan/contents/deploy/image tag.yaml", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["sha"] != sha40 {
			writeJSON(w, 409, map[string]string{"message": "deploy/image tag.yaml does not match " + in["sha"]})
			return
		}
		writeJSON(w, 200, map[string]any{"commit": map[string]string{"sha": "fedcba9876543210fedcba9876543210fedcba98"}})
	})
	c := newTestClient(t, g)
	ctx := context.Background()

	f, err := c.GetFile(ctx, repoLotan, "release/v2", "deploy/image tag.yaml")
	if err != nil || string(f.Content) != body || f.BlobSHA != sha40 {
		t.Fatalf("GetFile = %+v, %v", f, err)
	}
	if got := g.requests()[0].query.Get("ref"); got != "release/v2" {
		t.Errorf("ref = %q", got)
	}
	if _, err := c.GetFile(ctx, repoLotan, "main", "deploy"); err == nil {
		t.Error("a directory was read as a file")
	}

	next := strings.Replace(body, "v1", "v2", 1)
	commit, err := c.CommitFile(ctx, repoLotan, "release/v2", "deploy/image tag.yaml", "chore: bump to v2", []byte(next), f.BlobSHA)
	if err != nil || commit != "fedcba9876543210fedcba9876543210fedcba98" {
		t.Fatalf("CommitFile = %q, %v", commit, err)
	}
	put := g.find("PUT /repos/tehomio/lotan/contents/deploy/image tag.yaml")
	var sent map[string]string
	if err := json.Unmarshal([]byte(put[0].body), &sent); err != nil || sent["branch"] != "release/v2" || sent["message"] != "chore: bump to v2" || sent["sha"] != sha40 {
		t.Fatalf("body = %s (%v)", put[0].body, err)
	}
	if raw, _ := base64.StdEncoding.DecodeString(sent["content"]); string(raw) != next {
		t.Errorf("content = %q", raw)
	}

	// A file that changed since it was read is a conflict, not a write.
	stale := "1111111111111111111111111111111111111111"
	if _, err := c.CommitFile(ctx, repoLotan, "release/v2", "deploy/image tag.yaml", "m", []byte(next), stale); !errors.Is(err, ErrCommitConflict) {
		t.Errorf("stale commit err = %v, want ErrCommitConflict", err)
	}

	before := g.count()
	for name, err := range map[string]error{
		"absolute path": func() error { _, e := c.CommitFile(ctx, repoLotan, "b", "/etc/x", "m", nil, ""); return e }(),
		"dotdot path":   func() error { _, e := c.CommitFile(ctx, repoLotan, "b", "a/../x", "m", nil, ""); return e }(),
		"empty message": func() error { _, e := c.CommitFile(ctx, repoLotan, "b", "x", " ", nil, ""); return e }(),
		"bad blob":      func() error { _, e := c.CommitFile(ctx, repoLotan, "b", "x", "m", nil, "zz"); return e }(),
		"bad branch":    func() error { _, e := c.CommitFile(ctx, repoLotan, "-b", "x", "m", nil, ""); return e }(),
	} {
		if err == nil {
			t.Errorf("%s: commit was not refused", name)
		}
	}
	if g.count() != before {
		t.Error("a refused commit reached GitHub")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
func TestOpenRevertPR(t *testing.T) {
	req := RevertPRRequest{Commit: sha40, Base: "main", Branch: "revert/v2", Title: "Revert v2 rollout", Body: "rollback"}
	newEnv := func(open []map[string]any) (*fakeGitHub, *Client) {
		g := newFakeGitHub(t)
		g.json("GET /repos/tehomio/lotan/pulls", 200, open)
		g.json("POST /repos/tehomio/lotan/pulls", http.StatusCreated, map[string]any{"number": 12, "html_url": "https://github.com/tehomio/lotan/pull/12"})
		return g, newTestClient(t, g)
	}

	t.Run("pushes the revert then opens the pull request", func(t *testing.T) {
		g, c := newEnv(nil)
		rev := &hubcloseout.FakeReverter{Result: hubcloseout.RevertResult{Head: sha40}}
		pr, err := c.OpenRevertPR(context.Background(), repoLotan, rev, req)
		if err != nil || pr.Number != 12 {
			t.Fatalf("OpenRevertPR = %+v, %v", pr, err)
		}
		if got := rev.Requests(); len(got) != 1 || got[0] != (hubcloseout.RevertRequest{Commit: sha40, Base: "main", Branch: "revert/v2"}) {
			t.Errorf("revert requests = %+v", got)
		}
		list := g.find("GET /repos/tehomio/lotan/pulls")
		if len(list) != 1 || list[0].query.Get("head") != "tehomio:revert/v2" || list[0].query.Get("state") != "open" {
			t.Errorf("lookup = %+v", list)
		}
		var sent map[string]any
		post := g.find("POST /repos/tehomio/lotan/pulls")
		if len(post) != 1 || json.Unmarshal([]byte(post[0].body), &sent) != nil || sent["head"] != "revert/v2" || sent["base"] != "main" || sent["draft"] != false {
			t.Errorf("create = %+v", post)
		}
	})

	t.Run("adopts an open pull request without reverting again", func(t *testing.T) {
		g, c := newEnv([]map[string]any{{"number": 9, "html_url": "https://github.com/tehomio/lotan/pull/9", "head": map[string]string{"ref": "revert/v2"}}})
		rev := &hubcloseout.FakeReverter{}
		pr, err := c.OpenRevertPR(context.Background(), repoLotan, rev, req)
		if err != nil || pr.Number != 9 || len(rev.Requests()) != 0 || len(g.find("POST /repos/tehomio/lotan/pulls")) != 0 {
			t.Fatalf("OpenRevertPR = %+v, %v; reverts %v", pr, err, rev.Requests())
		}
	})

	t.Run("a conflict opens nothing", func(t *testing.T) {
		g, c := newEnv(nil)
		rev := &hubcloseout.FakeReverter{Result: hubcloseout.RevertResult{Conflict: true, Files: []string{"a.yaml", "b.yaml"}}}
		_, err := c.OpenRevertPR(context.Background(), repoLotan, rev, req)
		if !errors.Is(err, ErrRevertConflict) || !strings.Contains(err.Error(), "a.yaml, b.yaml") || len(g.find("POST /repos/tehomio/lotan/pulls")) != 0 {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("a failed push opens nothing", func(t *testing.T) {
		g, c := newEnv(nil)
		boom := errors.New("push rejected")
		_, err := c.OpenRevertPR(context.Background(), repoLotan, &hubcloseout.FakeReverter{Err: boom}, req)
		if !errors.Is(err, boom) || len(g.find("POST /repos/tehomio/lotan/pulls")) != 0 {
			t.Errorf("err = %v", err)
		}
	})
}

type testZipEntry struct {
	name  string
	mode  os.FileMode
	body  []byte
	store bool
}

func makeTestZip(t *testing.T, entries []testZipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		method := zip.Deflate
		if e.store {
			method = zip.Store
		}
		hdr := &zip.FileHeader{Name: e.name, Method: method}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadRepoFile(t *testing.T) {
	ctx := context.Background()
	g := newFakeGitHub(t)
	g.handle("GET /repos/tehomio/lotan/contents/release-please-config.json", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("ref") {
		case sha40:
			writeJSON(w, http.StatusOK, map[string]any{
				"type":     "file",
				"encoding": "base64",
				"sha":      sha40,
				"content":  base64.StdEncoding.EncodeToString([]byte(`{"packages":{".":{}}}`)),
			})
		case "missing-ref":
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		case "dir-ref":
			writeJSON(w, http.StatusOK, map[string]any{"type": "dir", "sha": sha40})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "boom"})
		}
	})
	c := newTestClient(t, g)

	// 200 -> (content, true, nil) on both Client and PullRequestsAdapter.
	data, found, err := c.PullRequests().ReadRepoFile(ctx, repoLotan, sha40, "release-please-config.json")
	if err != nil || !found || string(data) != `{"packages":{".":{}}}` {
		t.Fatalf("200 ReadRepoFile = (%q, %v, %v)", string(data), found, err)
	}

	// 404 -> (nil, false, nil).
	data, found, err = c.ReadRepoFile(ctx, repoLotan, "missing-ref", "release-please-config.json")
	if err != nil || found || data != nil {
		t.Fatalf("404 ReadRepoFile = (%v, %v, %v), want (nil, false, nil)", data, found, err)
	}

	// Non-file -> (nil, false, err).
	data, found, err = c.ReadRepoFile(ctx, repoLotan, "dir-ref", "release-please-config.json")
	if err == nil || found || data != nil {
		t.Fatalf("non-file ReadRepoFile = (%v, %v, %v), want error", data, found, err)
	}

	// 500 -> (nil, false, err).
	data, found, err = c.ReadRepoFile(ctx, repoLotan, "err-ref", "release-please-config.json")
	if err == nil || found || data != nil {
		t.Fatalf("500 ReadRepoFile = (%v, %v, %v), want error", data, found, err)
	}
}

func TestReadWorkflowArtifactFile(t *testing.T) {
	ctx := context.Background()

	t.Run("follows foreign redirect stripping Authorization and picks newest non-expired", func(t *testing.T) {
		wantJSON := []byte(`{"schema":"lotan.release.sandbox/v1","verdict":"passed"}`)
		zipPayload := makeTestZip(t, []testZipEntry{
			{name: "lotan-rc-sandbox-report.json", body: wantJSON},
		})
		var foreignAuth string
		blobSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			foreignAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipPayload)
		}))
		t.Cleanup(blobSrv.Close)

		g := newFakeGitHub(t)
		g.json("GET /repos/tehomio/lotan/actions/runs/77/artifacts", http.StatusOK, map[string]any{
			"artifacts": []map[string]any{
				{"id": 10, "name": "rc-sandbox-report", "expired": false, "created_at": "2026-12-25T10:00:00Z"},
				{"id": 12, "name": "rc-sandbox-report", "expired": true, "created_at": "2026-12-25T12:00:00Z"},
				{"id": 11, "name": "rc-sandbox-report", "expired": false, "created_at": "2026-12-25T11:00:00Z"},
			},
		})
		g.handle("GET /repos/tehomio/lotan/actions/artifacts/11/zip", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, blobSrv.URL+"/artifact.zip", http.StatusFound)
		})
		c := newTestClient(t, g)

		got, err := c.ReadWorkflowArtifactFile(ctx, repoLotan, 77, "rc-sandbox-report", "lotan-rc-sandbox-report.json")
		if err != nil {
			t.Fatalf("ReadWorkflowArtifactFile: %v", err)
		}
		if string(got) != string(wantJSON) {
			t.Fatalf("content = %q, want %q", string(got), string(wantJSON))
		}
		if foreignAuth != "" {
			t.Fatalf("Authorization leaked to foreign redirect host: %q", foreignAuth)
		}
	})

	t.Run("missing or expired artifact returns ErrArtifactNotFound", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.json("GET /repos/tehomio/lotan/actions/runs/88/artifacts", http.StatusOK, map[string]any{
			"artifacts": []map[string]any{
				{"id": 20, "name": "rc-sandbox-report", "expired": true, "created_at": "2026-12-25T10:00:00Z"},
				{"id": 21, "name": "other-artifact", "expired": false, "created_at": "2026-12-25T10:00:00Z"},
			},
		})
		c := newTestClient(t, g)
		if _, err := c.ReadWorkflowArtifactFile(ctx, repoLotan, 88, "rc-sandbox-report", "lotan-rc-sandbox-report.json"); !errors.Is(err, ErrArtifactNotFound) {
			t.Fatalf("err = %v, want ErrArtifactNotFound", err)
		}
	})

	t.Run("rejects oversized zip", func(t *testing.T) {
		const chunkSize = 1500 << 10 // ~1.5 MiB, each under maxArtifactEntryBytes
		entries := []testZipEntry{
			{name: "lotan-rc-sandbox-report.json", body: []byte(`{"schema":"lotan.release.sandbox/v1","verdict":"passed"}`)},
		}
		for i := range 3 {
			blob := make([]byte, chunkSize)
			if _, err := rand.Read(blob); err != nil {
				t.Fatal(err)
			}
			entries = append(entries, testZipEntry{
				name:  fmt.Sprintf("padding-%d.bin", i),
				body:  blob,
				store: true,
			})
		}
		oversizedZip := makeTestZip(t, entries)
		if len(oversizedZip) <= maxArtifactZipBytes {
			t.Fatalf("test zip size %d is not larger than maxArtifactZipBytes (%d)", len(oversizedZip), maxArtifactZipBytes)
		}
		g := newFakeGitHub(t)
		g.json("GET /repos/tehomio/lotan/actions/runs/90/artifacts", http.StatusOK, map[string]any{
			"artifacts": []map[string]any{{"id": 30, "name": "rc-sandbox-report", "expired": false}},
		})
		g.handle("GET /repos/tehomio/lotan/actions/artifacts/30/zip", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(oversizedZip)
		})
		c := newTestClient(t, g)
		_, err := c.ReadWorkflowArtifactFile(ctx, repoLotan, 90, "rc-sandbox-report", "lotan-rc-sandbox-report.json")
		if err == nil {
			t.Fatal("oversized zip was not rejected")
		}
		if errors.Is(err, ErrArtifactNotFound) {
			t.Fatalf("oversized zip returned ErrArtifactNotFound (%v), want size-limit error", err)
		}
	})

	t.Run("rejects oversized uncompressed entry", func(t *testing.T) {
		bigEntryZip := makeTestZip(t, []testZipEntry{
			{name: "lotan-rc-sandbox-report.json", body: bytes.Repeat([]byte("a"), maxArtifactEntryBytes+1)},
		})
		g := newFakeGitHub(t)
		g.json("GET /repos/tehomio/lotan/actions/runs/91/artifacts", http.StatusOK, map[string]any{
			"artifacts": []map[string]any{{"id": 31, "name": "rc-sandbox-report", "expired": false}},
		})
		g.handle("GET /repos/tehomio/lotan/actions/artifacts/31/zip", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(bigEntryZip)
		})
		c := newTestClient(t, g)
		if _, err := c.ReadWorkflowArtifactFile(ctx, repoLotan, 91, "rc-sandbox-report", "lotan-rc-sandbox-report.json"); err == nil {
			t.Fatal("oversized uncompressed entry was not rejected")
		}
	})

	t.Run("rejects zip-slip and symlink entries", func(t *testing.T) {
		cases := map[string][]byte{
			"zip-slip": makeTestZip(t, []testZipEntry{
				{name: "../evil.json", body: []byte(`{}`)},
				{name: "lotan-rc-sandbox-report.json", body: []byte(`{}`)},
			}),
			"symlink": makeTestZip(t, []testZipEntry{
				{name: "lotan-rc-sandbox-report.json", mode: os.ModeSymlink | 0o777, body: []byte("/etc/passwd")},
			}),
		}
		for name, payload := range cases {
			t.Run(name, func(t *testing.T) {
				g := newFakeGitHub(t)
				g.json("GET /repos/tehomio/lotan/actions/runs/92/artifacts", http.StatusOK, map[string]any{
					"artifacts": []map[string]any{{"id": 32, "name": "rc-sandbox-report", "expired": false}},
				})
				g.handle("GET /repos/tehomio/lotan/actions/artifacts/32/zip", func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write(payload)
				})
				c := newTestClient(t, g)
				if _, err := c.ReadWorkflowArtifactFile(ctx, repoLotan, 92, "rc-sandbox-report", "lotan-rc-sandbox-report.json"); err == nil {
					t.Fatalf("%s zip was not rejected", name)
				}
			})
		}
	})
}

func TestCreateEmptyCommit(t *testing.T) {
	ctx := context.Background()
	const (
		parentSHA = "1111111111111111111111111111111111111111"
		treeSHA   = "2222222222222222222222222222222222222222"
		newSHA    = "3333333333333333333333333333333333333333"
	)

	t.Run("reuses tree omits author/committer and fast-forwards with force false", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.json("GET /repos/tehomio/lotan/git/commits/"+parentSHA, http.StatusOK, map[string]any{
			"sha":  parentSHA,
			"tree": map[string]string{"sha": treeSHA},
		})
		g.json("POST /repos/tehomio/lotan/git/commits", http.StatusCreated, map[string]any{
			"sha": newSHA,
		})
		g.json("PATCH /repos/tehomio/lotan/git/refs/heads/flux/rollout", http.StatusOK, map[string]any{
			"ref": "refs/heads/flux/rollout",
		})
		c := newTestClient(t, g)

		got, err := c.CreateEmptyCommit(ctx, repoLotan, "flux/rollout", parentSHA, "chore: trigger checks")
		if err != nil || got != newSHA {
			t.Fatalf("CreateEmptyCommit = (%q, %v), want (%q, nil)", got, err, newSHA)
		}
		posts := g.find("POST /repos/tehomio/lotan/git/commits")
		if len(posts) != 1 {
			t.Fatalf("POST /git/commits count = %d, want 1", len(posts))
		}
		var commitBody map[string]any
		if err := json.Unmarshal([]byte(posts[0].body), &commitBody); err != nil {
			t.Fatal(err)
		}
		if commitBody["tree"] != treeSHA || commitBody["message"] != "chore: trigger checks" {
			t.Fatalf("commit payload = %v", commitBody)
		}
		if _, hasAuthor := commitBody["author"]; hasAuthor {
			t.Fatalf("commit payload unexpectedly included author: %v", commitBody)
		}
		if _, hasCommitter := commitBody["committer"]; hasCommitter {
			t.Fatalf("commit payload unexpectedly included committer: %v", commitBody)
		}
		parents, _ := commitBody["parents"].([]any)
		if len(parents) != 1 || parents[0] != parentSHA {
			t.Fatalf("parents = %v, want [%s]", parents, parentSHA)
		}
		patches := g.find("PATCH /repos/tehomio/lotan/git/refs/heads/flux/rollout")
		if len(patches) != 1 {
			t.Fatalf("PATCH ref count = %d, want 1", len(patches))
		}
		var patchBody map[string]any
		if err := json.Unmarshal([]byte(patches[0].body), &patchBody); err != nil {
			t.Fatal(err)
		}
		if patchBody["sha"] != newSHA || patchBody["force"] != false {
			t.Fatalf("patch payload = %v, want sha=%s force=false", patchBody, newSHA)
		}
	})

	t.Run("maps 422 on ref update to ErrCommitConflict", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.json("GET /repos/tehomio/lotan/git/commits/"+parentSHA, http.StatusOK, map[string]any{
			"sha":  parentSHA,
			"tree": map[string]string{"sha": treeSHA},
		})
		g.json("POST /repos/tehomio/lotan/git/commits", http.StatusCreated, map[string]any{"sha": newSHA})
		g.json("PATCH /repos/tehomio/lotan/git/refs/heads/flux/rollout", http.StatusUnprocessableEntity, map[string]any{
			"message": "Update is not a fast forward",
		})
		c := newTestClient(t, g)

		if _, err := c.CreateEmptyCommit(ctx, repoLotan, "flux/rollout", parentSHA, "chore: trigger checks"); !errors.Is(err, ErrCommitConflict) {
			t.Fatalf("err = %v, want ErrCommitConflict", err)
		}
	})
}

func TestPRFilesIncludesPreviousFilenameAndRunAttempt(t *testing.T) {
	ctx := context.Background()
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/42/files", http.StatusOK, []map[string]any{
		{"filename": "CHANGELOG.md", "previous_filename": "docs/OLD_CHANGELOG.md"},
		{"filename": ".release-please-manifest.json"},
	})
	g.json("GET /repos/tehomio/lotan/actions/workflows/rc_qualify.yml/runs", http.StatusOK, map[string]any{
		"workflow_runs": []map[string]any{
			{
				"id":          501,
				"name":        "RC Qualify",
				"head_sha":    sha40,
				"head_branch": "main",
				"event":       "push",
				"status":      "completed",
				"conclusion":  "success",
				"run_attempt": 3,
			},
		},
	})
	c := newTestClient(t, g)

	files, err := c.PullRequests().PRFiles(ctx, repoLotan, 42)
	if err != nil {
		t.Fatalf("PRFiles: %v", err)
	}
	wantFiles := []string{"CHANGELOG.md", "docs/OLD_CHANGELOG.md", ".release-please-manifest.json"}
	if strings.Join(files, ",") != strings.Join(wantFiles, ",") {
		t.Fatalf("PRFiles = %v, want %v", files, wantFiles)
	}

	runs, err := c.ListWorkflowFileRuns(ctx, repoLotan, "rc_qualify.yml", WorkflowRunQuery{Branch: "main", HeadSHA: sha40})
	if err != nil {
		t.Fatalf("ListWorkflowFileRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].RunAttempt != 3 {
		t.Fatalf("runs = %+v, want 1 run with RunAttempt=3", runs)
	}
}

func TestGetPRAndListOpenPRSummariesPopulateHeadAndBaseRepo(t *testing.T) {
	ctx := context.Background()
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/pulls/10", http.StatusOK, map[string]any{
		"number": 10, "state": "open", "title": "same repo", "html_url": "https://github.com/tehomio/lotan/pull/10",
		"head": map[string]any{"ref": "flux", "sha": sha40, "repo": map[string]any{"full_name": "tehomio/lotan"}},
		"base": map[string]any{"ref": "main", "sha": sha40, "repo": map[string]any{"full_name": "tehomio/lotan"}},
	})
	g.json("GET /repos/tehomio/lotan/commits/"+sha40+"/check-runs", http.StatusOK, map[string]any{"check_runs": []any{}})
	g.json("GET /repos/tehomio/lotan/commits/"+sha40+"/status", http.StatusOK, map[string]any{"state": "pending", "statuses": []any{}})
	g.json("GET /repos/tehomio/lotan/actions/runs", http.StatusOK, map[string]any{"workflow_runs": []any{}})
	g.json("GET /repos/tehomio/lotan/pulls", http.StatusOK, []map[string]any{
		{
			"number": 11, "state": "open", "title": "fork pr", "html_url": "https://github.com/tehomio/lotan/pull/11",
			"head": map[string]any{"ref": "flux", "sha": sha40, "repo": map[string]any{"full_name": "attacker/lotan"}},
			"base": map[string]any{"ref": "main", "sha": sha40, "repo": map[string]any{"full_name": "tehomio/lotan"}},
		},
		{
			"number": 12, "state": "open", "title": "deleted fork pr", "html_url": "https://github.com/tehomio/lotan/pull/12",
			"head": map[string]any{"ref": "flux", "sha": sha40, "repo": nil},
			"base": map[string]any{"ref": "main", "sha": sha40, "repo": map[string]any{"full_name": "tehomio/lotan"}},
		},
	})
	c := newTestClient(t, g)

	pr10, _, _, err := c.GetPR(ctx, repoLotan, 10)
	if err != nil {
		t.Fatalf("GetPR(10): %v", err)
	}
	if !pr10.HeadInBaseRepo() || pr10.HeadRepo != "tehomio/lotan" || pr10.BaseRepo != "tehomio/lotan" {
		t.Fatalf("pr10 = (%q, %q, same=%v), want same-repo tehomio/lotan", pr10.HeadRepo, pr10.BaseRepo, pr10.HeadInBaseRepo())
	}

	prs, err := c.ListOpenPRSummaries(ctx, repoLotan)
	if err != nil || len(prs) != 2 {
		t.Fatalf("ListOpenPRSummaries = (%+v, %v), want 2 PRs", prs, err)
	}
	if prs[0].HeadInBaseRepo() || prs[0].HeadRepo != "attacker/lotan" || prs[0].BaseRepo != "tehomio/lotan" {
		t.Fatalf("fork pr11 = (%q, %q, same=%v), want fork false", prs[0].HeadRepo, prs[0].BaseRepo, prs[0].HeadInBaseRepo())
	}
	if prs[1].HeadInBaseRepo() || prs[1].HeadRepo != "" || prs[1].BaseRepo != "tehomio/lotan" {
		t.Fatalf("deleted-fork pr12 = (%q, %q, same=%v), want empty head repo and false", prs[1].HeadRepo, prs[1].BaseRepo, prs[1].HeadInBaseRepo())
	}
}
