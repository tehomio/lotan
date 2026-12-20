package hubcmd

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
)

// lockedBuffer is a bytes.Buffer safe for the serving goroutine to write.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestVersionPrintsTheStampedVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"--version"}, &stdout, &stderr, nil); code != 0 {
		t.Fatalf("run(--version) = %d, stderr %q", code, stderr.String())
	}
	if got := stdout.String(); got != "dev\n" {
		t.Fatalf("stdout = %q, want %q", got, "dev\n")
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, nil, {"serve", "--stale-after=0"}, {"serve", "extra"}, {"serve", "--stale-after=1m", "--forget-after=30s"}} {
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), args, &stdout, &stderr, nil); code != 2 {
			t.Errorf("run(%q) = %d, want 2", args, code)
		}
		if !strings.Contains(stderr.String(), "usage: lotan-server") {
			t.Errorf("run(%q) stderr %q lacks the usage", args, stderr.String())
		}
	}
}

// setServerEnv sets e to v, so an operator's environment cannot leak into a test.
func setServerEnv(t *testing.T, e serverEnv, v string) {
	t.Helper()
	t.Setenv(string(e), v)
}

// TestServeReadsLotanServerEnvOnly pins that LOTAN_SERVER_* sets the serve
// default and that the legacy SHACHAR_SERVER_* spelling is ignored. The refusal
// names the variable that supplied the value.
func TestServeReadsLotanServerEnvOnly(t *testing.T) {
	t.Run("canonical is read", func(t *testing.T) {
		t.Setenv(string(envStaleAfter), "nope")
		var stderr bytes.Buffer
		if code := run(context.Background(), []string{"serve"}, io.Discard, &stderr, nil); code != 2 {
			t.Fatalf("serve = %d, want 2 (stderr %q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "LOTAN_SERVER_STALE_AFTER: ") {
			t.Fatalf("stderr %q does not name LOTAN_SERVER_STALE_AFTER", stderr.String())
		}
	})
	t.Run("legacy is ignored", func(t *testing.T) {
		t.Setenv(string(envStaleAfter), "")
		t.Setenv("SHACHAR_SERVER_STALE_AFTER", "nope")
		got, err := envDuration(envStaleAfter, time.Minute)
		if err != nil || got != time.Minute {
			t.Fatalf("envDuration = %v, %v; want the default and no error", got, err)
		}
	})
}

// privateHome points HOME at a fresh owner-only directory so serve's token
// lands there.
func privateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	setServerEnv(t, envTokenFile, "")
	return home
}

// startServe runs `serve args...` on a free loopback port with a private
// HOME until the test ends and returns its address.
func startServe(t *testing.T, stderr io.Writer, args ...string) string {
	t.Helper()
	privateHome(t)
	return serveUntilCleanup(t, stderr, args...)
}

// serveUntilCleanup runs `serve args...` on a free loopback port in the
// caller's environment until the test ends, requiring a clean exit then, and
// returns its address.
func serveUntilCleanup(t *testing.T, stderr io.Writer, args ...string) string {
	t.Helper()
	setServerEnv(t, envListen, "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	addrc := make(chan net.Addr, 1)
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, append([]string{"serve"}, args...), io.Discard, stderr, func(a net.Addr) { addrc <- a })
	}()
	t.Cleanup(func() {
		cancel()
		if code := <-exit; code != 0 {
			t.Errorf("serve exited %d after cancel, want 0", code)
		}
	})
	select {
	case a := <-addrc:
		return a.String()
	case code := <-exit:
		t.Fatalf("serve exited %d before listening", code)
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not start listening")
	}
	return ""
}

type bearerCreds string

func (b bearerCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}
func (bearerCreds) RequireTransportSecurity() bool { return false }

func register(t *testing.T, addr string, opts ...grpc.DialOption) error {
	t.Helper()
	cc, err := grpc.NewClient(addr, append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	reg, err := hubpb.NewHubServiceClient(cc).Register(context.Background(), &hubpb.RegisterRequest{RepoKey: "tevel", Host: "h", ClientVersion: "dev"})
	if err == nil && reg.GetServerVersion() != "dev" {
		t.Fatalf("Register server version = %q, want dev", reg.GetServerVersion())
	}
	return err
}

func TestHubServeAnswersHTTPAndGRPCOnOnePortWithTheCreatedToken(t *testing.T) {
	addr := startServe(t, io.Discard)
	token, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatalf("serve did not create the token: %v", err)
	}

	if code, _ := get(t, "http://"+addr+"/healthz"); code != http.StatusOK {
		t.Fatalf("/healthz = %d", code)
	}
	if code, _ := get(t, "http://"+addr+"/api/v1/hub"); code != http.StatusUnauthorized {
		t.Fatalf("/api/v1/hub without a token = %d, want 401", code)
	}
	if err := register(t, addr); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("Register without a token = %v, want Unauthenticated", err)
	}
	if err := register(t, addr, grpc.WithPerRPCCredentials(bearerCreds(token))); err != nil {
		t.Fatalf("Register with the token = %v", err)
	}
}

func TestHubServeInsecureNoAuthWarnsAndServesWithoutAToken(t *testing.T) {
	var stderr lockedBuffer
	addr := startServe(t, &stderr, "--insecure-no-auth")
	if !strings.Contains(stderr.String(), "WARNING: --insecure-no-auth") {
		t.Fatalf("stderr %q lacks the insecure warning", stderr.String())
	}
	if code, _ := get(t, "http://"+addr+"/api/v1/hub"); code != http.StatusOK {
		t.Fatalf("/api/v1/hub = %d, want 200 without auth", code)
	}
	if err := register(t, addr); err != nil {
		t.Fatalf("Register = %v", err)
	}
	if _, err := os.Stat(config.DefaultServerTokenFile()); !os.IsNotExist(err) {
		t.Fatalf("--insecure-no-auth touched the token file: %v", err)
	}
}

func TestHubServeRefusesAnUnsafeTokenFile(t *testing.T) {
	home := privateHome(t)
	p := filepath.Join(home, "token")
	if err := os.WriteFile(p, []byte(strings.Repeat("a", 64)), 0o644); err != nil { //nolint:gosec // the unsafe mode under test
		t.Fatal(err)
	}
	setServerEnv(t, envListen, "127.0.0.1:0")
	var stderr bytes.Buffer
	if code := run(context.Background(), []string{"serve", "--token-file", p}, io.Discard, &stderr, nil); code != 1 {
		t.Fatalf("serve with a 0644 token = %d, want 1 (stderr %q)", code, stderr.String())
	}
	if strings.Contains(stderr.String(), strings.Repeat("a", 64)) {
		t.Fatal("the error echoes the token")
	}
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func TestServeServesTheEmbeddedDashboardByDefault(t *testing.T) {
	addr := startServe(t, io.Discard)

	for _, p := range []string{"/", "/repos/abc/backlog"} {
		code, body := get(t, "http://"+addr+p)
		if code != http.StatusOK || !strings.Contains(body, `<div id="root">`) {
			t.Fatalf("GET %s = %d %q, want the dashboard's index.html", p, code, body)
		}
	}
	_, index := get(t, "http://"+addr+"/")
	asset := regexp.MustCompile(`src="(/assets/[^"]+\.js)"`).FindStringSubmatch(index)
	if asset == nil {
		t.Fatalf("index.html references no script bundle: %q", index)
	}
	if code, _ := get(t, "http://"+addr+asset[1]); code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", asset[1], code)
	}
}

func TestServeUIDirOverridesTheEmbeddedDashboard(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("custom ui"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := startServe(t, io.Discard, "--ui-dir", dir)

	if code, body := get(t, "http://"+addr+"/"); code != http.StatusOK || body != "custom ui" {
		t.Fatalf("GET / = %d %q, want the --ui-dir index.html", code, body)
	}
}

func TestServeWiresTheHubStoreAuthConfigAndTheDispatchAPI(t *testing.T) {
	secret := strings.Repeat("c", 64)
	cfg := filepath.Join(t.TempDir(), "auth.toml")
	doc := "[[workers]]\nname = \"mac\"\nrepos = [\"org/app\"]\ntoken_hash = \"" + hubstore.HashToken(secret) + "\"\n"
	if err := os.WriteFile(cfg, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := startServe(t, io.Discard, "--auth-config", cfg, "--strict-worker-auth")
	admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}

	// The declared worker token is synced into the store: it registers for
	// its repository only, and the admin token no longer registers workers.
	registerRepo := func(repo string, tok string) error {
		cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithPerRPCCredentials(bearerCreds(tok)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cc.Close() }()
		_, err = hubpb.NewHubServiceClient(cc).Register(context.Background(), &hubpb.RegisterRequest{RepoKey: "k", RepoName: repo, Host: "h", ClientVersion: "dev"})
		return err
	}
	if err := registerRepo("org/app", secret); err != nil {
		t.Fatalf("Register with the --auth-config token for its repo = %v", err)
	}
	if err := registerRepo("org/other", secret); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Register with the --auth-config token for another repo = %v, want PermissionDenied", err)
	}
	if err := registerRepo("org/app", admin); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Register with the admin token under --strict-worker-auth = %v, want PermissionDenied", err)
	}

	// The admin token reads the dispatch API; the hub store file is the default.
	for _, p := range []string{"/api/v1/repos", "/api/v1/leases", "/api/v1/tokens"} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+p, nil)
		req.Header.Set("Authorization", "Bearer "+admin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s with the admin token = %d, want 200", p, resp.StatusCode)
		}
	}
	home, _ := os.UserHomeDir()
	if _, err := os.Stat(filepath.Join(home, ".lotan", "hub.sqlite")); err != nil {
		t.Fatalf("serve did not create the default hub store: %v", err)
	}
}

func TestServeRefusesAnUnreadableAuthConfig(t *testing.T) {
	privateHome(t)
	setServerEnv(t, envListen, "127.0.0.1:0")
	var stderr bytes.Buffer
	args := []string{"serve", "--auth-config", filepath.Join(t.TempDir(), "missing.toml")}
	if code := run(context.Background(), args, io.Discard, &stderr, nil); code != 1 || !strings.Contains(stderr.String(), "auth config") {
		t.Fatalf("serve with a missing --auth-config = %d (stderr %q), want 1 naming the auth config", code, stderr.String())
	}
}

// writeSupervisorConfig writes doc to a temp --supervisor-config file.
func writeSupervisorConfig(t *testing.T, doc string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "supervisor.toml")
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestServeRefusesAnInvalidSupervisorConfigWithAUsageError(t *testing.T) {
	// One representative invalid document: ParseSupervisorConfig's own cases
	// are covered by TestParseSupervisorConfigRefusesInvalidDocuments.
	t.Run("invalid document", func(t *testing.T) {
		privateHome(t)
		setServerEnv(t, envListen, "127.0.0.1:0")
		var stderr bytes.Buffer
		args := []string{"serve", "--supervisor-config", writeSupervisorConfig(t, "[release_train]\nwatch = true\nbogus = 1\n")}
		if code := run(context.Background(), args, io.Discard, &stderr, nil); code != 2 {
			t.Fatalf("serve = %d, want 2 (stderr %q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "supervisor-config") {
			t.Fatalf("stderr %q does not name --supervisor-config", stderr.String())
		}
	})
	t.Run("missing file", func(t *testing.T) {
		privateHome(t)
		var stderr bytes.Buffer
		args := []string{"serve", "--supervisor-config", filepath.Join(t.TempDir(), "missing.toml")}
		if code := run(context.Background(), args, io.Discard, &stderr, nil); code != 2 {
			t.Fatalf("serve = %d, want 2 (stderr %q)", code, stderr.String())
		}
	})
}

// TestServeHostsTheSupervisorFlowsFromTheSupervisorConfig starts serve with a
// trusted config and checks the flow host runs (it renews the server's own
// Vault token), then that serve shuts down cleanly (startServe's cleanup
// requires exit 0).
func TestServeHostsTheSupervisorFlowsFromTheSupervisorConfig(t *testing.T) {
	renewed := make(chan struct{})
	var once sync.Once
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "server-token" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/v1/auth/token/lookup-self":
			_, _ = io.WriteString(w, `{"data":{"renewable":true}}`)
		case "/v1/auth/token/renew-self":
			_, _ = io.WriteString(w, `{"auth":{}}`)
			once.Do(func() { close(renewed) })
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.Close)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "vault-token")
	if err := os.WriteFile(tokenFile, []byte("server-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := "[vault]\naddress = \"" + fake.URL + "\"\ntoken_file = \"" + tokenFile + "\"\nworker_policy = \"lotan-worker\"\n" +
		"[deploy.adapters.k8s]\ncommand = [\"/usr/local/bin/lotan-deploy-k8s\", \"--env\", \"prod\"]\n" +
		"timeout = \"10m\"\nrequire_approval = true\nvault_policy = \"lotan-deploy\"\n" +
		"[flows.vault]\nenabled = true\n[release_train]\nwatch = false\n"

	var stderr lockedBuffer
	addr := startServe(t, &stderr, "--supervisor-config", writeSupervisorConfig(t, doc))

	if code, _ := get(t, "http://"+addr+"/healthz"); code != http.StatusOK {
		t.Fatalf("/healthz = %d", code)
	}
	select {
	case <-renewed:
	case <-time.After(10 * time.Second):
		t.Fatalf("the supervisor host never renewed the server's Vault token (stderr %q)", stderr.String())
	}
}

// ---- the server forge ----

// clearForgeEnv blanks every LOTAN_SERVER_FORGE_* variable so an operator's
// environment cannot leak into a test.
func clearForgeEnv(t *testing.T) {
	t.Helper()
	for _, e := range forgeEnvs {
		setServerEnv(t, e, "")
	}
}

// runServe runs `serve args...` to completion (it must exit by itself) and
// returns its exit code and stderr.
func runServe(t *testing.T, args ...string) (int, string) {
	t.Helper()
	setServerEnv(t, envListen, "127.0.0.1:0")
	var stderr bytes.Buffer
	code := run(context.Background(), append([]string{"serve"}, args...), io.Discard, &stderr, nil)
	return code, stderr.String()
}

func writeFile(t *testing.T, p, content string) string {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// gitIn runs git in dir under a hermetic configuration and returns its output.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// seedUpstream creates a bare upstream whose feature/x branch (headSHA) is
// behind main: feature/x has a commit main lacks, and main has one feature/x
// lacks, so a closeout has to merge main into feature/x.
func seedUpstream(t *testing.T) (bare, headSHA string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "upstream.git")
	work := filepath.Join(root, "work")
	gitIn(t, root, "init", "--bare", "-b", "main", bare)
	gitIn(t, root, "init", "-b", "main", work)
	gitIn(t, work, "remote", "add", "origin", bare)
	commit := func(file string) {
		writeFile(t, filepath.Join(work, file), file)
		gitIn(t, work, "add", file)
		gitIn(t, work, "commit", "-m", "add "+file)
	}
	commit("base.txt")
	gitIn(t, work, "push", "origin", "main")
	gitIn(t, work, "checkout", "-b", "feature/x")
	commit("feature.txt")
	gitIn(t, work, "push", "origin", "feature/x")
	headSHA = gitIn(t, work, "rev-parse", "HEAD")
	gitIn(t, work, "checkout", "main")
	commit("main-only.txt")
	gitIn(t, work, "push", "origin", "main")
	return bare, headSHA
}

// seedHubRepo registers org/app (cloned from remote) in the SQLite hub store
// at dsn before serve opens it.
func seedHubRepo(t *testing.T, dsn, remote string) {
	t.Helper()
	st, err := hubstore.Open(context.Background(), hubstore.Config{Driver: DBDriverSQLite, DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", GitRemoteURL: remote, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
}

// api calls the hub API with tok and a JSON body (empty for none).
func api(t *testing.T, method, url, tok, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

const repoURLPath = "/api/v1/repos/org%2Fapp"

// waitForAudit polls the audit log until a row for action with outcome exists.
func waitForAudit(t *testing.T, base, tok, action, outcome string) {
	t.Helper()
	deadline := time.After(30 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		_, body := api(t, http.MethodGet, base+"/api/v1/audit?action="+action, tok, "")
		if strings.Contains(body, `"outcome":"`+outcome+`"`) {
			return
		}
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatalf("no %s audit row with outcome %s; last answer %s", action, outcome, body)
		}
	}
}

// TestServeWithAServerForgeServesPRsMergesAndClosesOutWithoutGH starts serve
// with a server forge, from flags or from a [forge] table, over a loopback
// fake GitHub: listing, merging and closing out a pull request all work, the
// closeout merges main into the PR head and pushes it, and the gh CLI is
// never run.
func TestServeWithAServerForgeServesPRsMergesAndClosesOutWithoutGH(t *testing.T) {
	for name, source := range map[string]func(t *testing.T, tokenFile, apiURL string) []string{
		"flags": func(_ *testing.T, tokenFile, apiURL string) []string {
			return []string{"--forge-token-file", tokenFile, "--forge-api-url", apiURL}
		},
		"supervisor-config [forge]": func(t *testing.T, tokenFile, apiURL string) []string {
			doc := "[forge]\ntoken_file = \"" + tokenFile + "\"\napi_url = \"" + apiURL + "\"\n"
			return []string{"--supervisor-config", writeFile(t, filepath.Join(t.TempDir(), "supervisor.toml"), doc)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearForgeEnv(t)
			ghRan := poisonedGH(t)
			bare, headSHA := seedUpstream(t)
			fake := newFakeGitHub(t, "feature/x", headSHA)
			dir := t.TempDir()
			dsn := filepath.Join(dir, "hub.sqlite")
			workspace := filepath.Join(dir, "ws")
			seedHubRepo(t, dsn, bare)
			tokenFile := writeFile(t, filepath.Join(dir, "forge-token"), "ghs_"+strings.Repeat("a", 30)+"\n")

			args := append([]string{"--db-dsn", dsn, "--workspace-dir", workspace}, source(t, tokenFile, fake.srv.URL)...)
			addr := startServe(t, io.Discard, args...)
			base := "http://" + addr
			admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
			if err != nil {
				t.Fatal(err)
			}

			code, body := api(t, http.MethodGet, base+repoURLPath+"/prs", admin, "")
			if code != http.StatusOK || !strings.Contains(body, "fix: tidy") {
				t.Fatalf("GET /prs = %d %s, want 200 listing the pull request", code, body)
			}
			if entries, _ := os.ReadDir(workspace); len(entries) != 0 {
				t.Fatalf("GET /prs cloned a mirror into the workspace: %v", entries)
			}

			code, body = api(t, http.MethodPost, base+repoURLPath+"/prs/7/closeout", admin, `{"headSha":"`+headSHA+`"}`)
			if code != http.StatusAccepted {
				t.Fatalf("POST /closeout = %d %s, want 202", code, body)
			}
			waitForAudit(t, base, admin, "pr.closeout.run", "ok")
			if got := gitIn(t, bare, "merge-base", "--is-ancestor", "main", "feature/x"); got != "" {
				t.Fatalf("merge-base: %q", got)
			}
			if gitIn(t, bare, "rev-parse", "feature/x") == headSHA {
				t.Fatal("the closeout did not push the merged head")
			}

			code, body = api(t, http.MethodPost, base+repoURLPath+"/prs/7/merge", admin, `{"headSha":"`+headSHA+`"}`)
			if code != http.StatusOK {
				t.Fatalf("POST /merge = %d %s, want 200", code, body)
			}
			merges := fake.mergeBodies()
			if len(merges) != 1 || !strings.Contains(merges[0], headSHA) {
				t.Fatalf("merge API calls = %v, want one pinned to %s", merges, headSHA)
			}
			if ghRan() {
				t.Fatal("the server ran gh")
			}
		})
	}
}

// TestServeWithoutAServerForgeAnswers503OnTheForgeRoutes pins the explicit
// opt-in: a --supervisor-config with only [deploy] does not enable the PR
// routes, and nothing falls back to gh.
func TestServeWithoutAServerForgeAnswers503OnTheForgeRoutes(t *testing.T) {
	clearForgeEnv(t)
	ghRan := poisonedGH(t)
	dir := t.TempDir()
	dsn := filepath.Join(dir, "hub.sqlite")
	seedHubRepo(t, dsn, filepath.Join(dir, "unused.git"))
	cfg := writeSupervisorConfig(t, "[deploy.adapters.k8s]\ncommand = [\"/usr/local/bin/lotan-deploy-k8s\"]\n")
	addr := startServe(t, io.Discard, "--db-dsn", dsn, "--workspace-dir", filepath.Join(dir, "ws"), "--supervisor-config", cfg)
	base := "http://" + addr
	admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/prs", ""},
		{http.MethodPost, "/prs/7/merge", `{"headSha":"0123456789abcdef"}`},
		{http.MethodPost, "/prs/7/closeout", `{}`},
	} {
		if code, body := api(t, c.method, base+repoURLPath+c.path, admin, c.body); code != http.StatusServiceUnavailable {
			t.Errorf("%s %s without a forge = %d %s, want 503", c.method, c.path, code, body)
		}
	}
	if code, _ := api(t, http.MethodGet, base+repoURLPath+"/release-train", admin, ""); code != http.StatusOK {
		t.Errorf("GET /release-train without a forge = %d, want 200", code)
	}
	if ghRan() {
		t.Fatal("the server ran gh")
	}
}

// TestServeRefusesAnInvalidOrConflictingServerForgeBeforeOpeningTheStore pins
// exit 2 for a forge configured twice or badly, with the hub store untouched.
func TestServeRefusesAnInvalidOrConflictingServerForgeBeforeOpeningTheStore(t *testing.T) {
	forgeTable := "[forge]\ntoken_env = \"GH_TOKEN\"\n"
	for name, c := range map[string]struct {
		supervisor string
		env        map[serverEnv]string
		args       []string
		wantInErr  string
	}{
		"[forge] and a --forge flag": {supervisor: forgeTable, args: []string{"--forge-token-env", "OTHER"}, wantInErr: "only one place"},
		"[forge] and a forge env":    {supervisor: forgeTable, env: map[serverEnv]string{envForgeTokenFile: "/tmp/token"}, wantInErr: "only one place"},
		"a bad flag-mode forge":      {args: []string{"--forge-timeout", "5s"}},
		"mixed modes by flags":       {args: []string{"--forge-token-env", "X", "--forge-token-file", "/tmp/t"}},
		"a bad env-mode forge":       {env: map[serverEnv]string{envForgeAppID: "7"}},
		"an unparsable env app id":   {env: map[serverEnv]string{envForgeAppID: "seven"}},
		"an invalid [forge] table":   {supervisor: "[forge]\ntoken_env = \"A\"\ntoken_file = \"/tmp/t\"\n"},
	} {
		t.Run(name, func(t *testing.T) {
			privateHome(t)
			clearForgeEnv(t)
			for e, v := range c.env {
				setServerEnv(t, e, v)
			}
			dsn := filepath.Join(t.TempDir(), "hub.sqlite")
			args := append([]string{"--db-dsn", dsn}, c.args...)
			if c.supervisor != "" {
				args = append(args, "--supervisor-config", writeSupervisorConfig(t, c.supervisor))
			}
			if code, stderr := runServe(t, args...); code != 2 {
				t.Fatalf("serve = %d, want 2 (stderr %q)", code, stderr)
			} else if !strings.Contains(stderr, c.wantInErr) {
				t.Fatalf("stderr %q does not contain %q", stderr, c.wantInErr)
			}
			if _, err := os.Stat(dsn); !os.IsNotExist(err) {
				t.Fatalf("serve opened the hub store before refusing: %v", err)
			}
		})
	}
}

// TestServeStartsCleanlyWithoutAUsableHome pins the read-only-rootfs case: with
// HOME empty or "/" and every path explicit, serve (with a server forge too)
// starts and stops cleanly.
func TestServeStartsCleanlyWithoutAUsableHome(t *testing.T) {
	for name, home := range map[string]string{"HOME empty": "", "HOME root": "/"} {
		t.Run(name, func(t *testing.T) {
			clearForgeEnv(t)
			dir := t.TempDir()
			t.Setenv("HOME", home)
			addr := serveUntilCleanup(t, io.Discard,
				"--db-dsn", filepath.Join(dir, "hub.sqlite"), "--workspace-dir", filepath.Join(dir, "ws"),
				"--token-file", filepath.Join(dir, "token"),
				"--forge-token-file", writeFile(t, filepath.Join(dir, "forge-token"), "ghs_"+strings.Repeat("b", 30)))
			if code, _ := get(t, "http://"+addr+"/healthz"); code != http.StatusOK {
				t.Fatalf("/healthz = %d", code)
			}
		})
	}
}
