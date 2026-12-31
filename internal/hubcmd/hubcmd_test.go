package hubcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/supervisorflows"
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
	for _, args := range [][]string{{"--bogus"}, nil, {"serve", "--stale-after=0"}, {"serve", "extra"}, {"serve", "--stale-after=1m", "--forget-after=30s"}, {"serve", "--allowed-origins=app.example"}, {"serve", "--allowed-origins=https://app.example/path"}} {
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
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan.hub.v1` gRPC service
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
	return serveWithSeams(t, stderr, nil, args...)
}

// serveWithSeams is serveUntilCleanup with Main's test seams opts.
func serveWithSeams(t *testing.T, stderr io.Writer, opts []Option, args ...string) string {
	t.Helper()
	setServerEnv(t, envListen, "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	addrc := make(chan net.Addr, 1)
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, append([]string{"serve"}, args...), io.Discard, stderr, func(a net.Addr) { addrc <- a }, opts...)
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

// @spec-drift-reviewed: lotan-tkyh
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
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

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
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
		dbPath := filepath.Join(t.TempDir(), "should-not-open.sqlite")
		var stderr bytes.Buffer
		args := []string{"serve", "--db-dsn", dbPath, "--supervisor-config", writeSupervisorConfig(t, "[release_train]\nwatch = true\nbogus = 1\n")}
		if code := run(context.Background(), args, io.Discard, &stderr, nil); code != 2 {
			t.Fatalf("serve = %d, want 2 (stderr %q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "supervisor-config") {
			t.Fatalf("stderr %q does not name --supervisor-config", stderr.String())
		}
		if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("hub store %s should not be opened on exit 2 (stat err = %v)", dbPath, err)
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

// TestServeForgeFlagsTurnTheForgeOn starts serve with the --forge-* flags over
// a loopback fake GitHub: the PR listing is served from REST alone (no mirror
// clone, gh never run). The list, closeout and merge flow through the compiled
// binary, and the supervisor-config [forge] table, are covered by IT-HUB-02.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Pure-Go GitHub REST client and explicit forge activation in `lotan-server`
func TestServeForgeFlagsTurnTheForgeOn(t *testing.T) {
	clearForgeEnv(t)
	ghRan := poisonedGH(t)
	const headSHA = "1111111111111111111111111111111111111111"
	fake := newFakeGitHub(t, "feature/x", headSHA)
	dir := t.TempDir()
	dsn := filepath.Join(dir, "hub.sqlite")
	workspace := filepath.Join(dir, "ws")
	seedHubRepo(t, dsn, filepath.Join(dir, "unused.git"))
	tokenFile := writeFile(t, filepath.Join(dir, "forge-token"), "ghs_"+strings.Repeat("a", 30)+"\n")

	addr := startServe(t, io.Discard, "--db-dsn", dsn, "--workspace-dir", workspace,
		"--forge-token-file", tokenFile, "--forge-api-url", fake.srv.URL)
	admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}

	code, body := api(t, http.MethodGet, "http://"+addr+repoURLPath+"/prs", admin, "")
	if code != http.StatusOK || !strings.Contains(body, "fix: tidy") {
		t.Fatalf("GET /prs = %d %s, want 200 listing the pull request", code, body)
	}
	if entries, _ := os.ReadDir(workspace); len(entries) != 0 {
		t.Fatalf("GET /prs cloned a mirror into the workspace: %v", entries)
	}
	if ghRan() {
		t.Fatal("the server ran gh")
	}
}

// TestServeWithoutAServerForgeAnswers503OnTheForgeRoutes pins the explicit
// opt-in: a --supervisor-config with only [deploy] does not enable the PR
// routes, and nothing falls back to gh.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Pure-Go GitHub REST client and explicit forge activation in `lotan-server`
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
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Pure-Go GitHub REST client and explicit forge activation in `lotan-server`
func TestServeRefusesAnInvalidOrConflictingServerForgeBeforeOpeningTheStore(t *testing.T) {
	forgeTable := "[forge]\ntoken_env = \"GH_TOKEN\"\n"
	for name, c := range map[string]struct {
		supervisor string
		env        map[serverEnv]string
		args       []string
		wantInErr  string
	}{
		"[forge] and a --forge flag": {supervisor: forgeTable, args: []string{"--forge-token-env", "OTHER"}, wantInErr: "only one place"},
		"a bad flag-mode forge":      {args: []string{"--forge-timeout", "5s"}},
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

func TestRunMirrorMaintenanceLoop(t *testing.T) {
	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	oldTS := now.Add(-25 * time.Hour)

	t.Run("evicts orphan mirrors and stops cleanly on cancel", func(t *testing.T) {
		wsDir := t.TempDir()
		mirrors := &hubcloseout.Mirrors{Dir: wsDir}
		orphanPath := mirrors.Path("org/orphan")
		if err := os.MkdirAll(orphanPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(orphanPath, "dummy"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(orphanPath, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}
		activePath := mirrors.Path("org/active")
		if err := os.MkdirAll(activePath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(activePath, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var calls int
		secondTick := make(chan struct{})
		listRepos := func(context.Context) ([]hubstore.Repo, error) {
			calls++
			if calls == 2 {
				close(secondTick)
			}
			return []hubstore.Repo{{HubRepoID: "org/active"}}, nil
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runMirrorMaintenance(ctx, mirrors, listRepos, 5*time.Millisecond, hubcloseout.MirrorGCOptions{
				Now: func() time.Time { return now },
			}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()

		select {
		case <-secondTick:
		case <-time.After(5 * time.Second):
			t.Fatal("maintenance loop did not tick")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("maintenance loop did not exit on cancel")
		}

		if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
			t.Errorf("orphan mirror %s was not evicted: %v", orphanPath, err)
		}
		if _, err := os.Stat(activePath); err != nil {
			t.Errorf("active mirror %s was evicted: %v", activePath, err)
		}
	})

	t.Run("skips mirror eviction when listRepos fails", func(t *testing.T) {
		wsDir := t.TempDir()
		mirrors := &hubcloseout.Mirrors{Dir: wsDir}
		orphanPath := mirrors.Path("org/orphan")
		if err := os.MkdirAll(orphanPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(orphanPath, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var calls int
		secondTick := make(chan struct{})
		listRepos := func(context.Context) ([]hubstore.Repo, error) {
			calls++
			if calls == 2 {
				close(secondTick)
			}
			return nil, errors.New("db unavailable")
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runMirrorMaintenance(ctx, mirrors, listRepos, 5*time.Millisecond, hubcloseout.MirrorGCOptions{
				Now: func() time.Time { return now },
			}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()

		select {
		case <-secondTick:
		case <-time.After(5 * time.Second):
			t.Fatal("maintenance loop did not tick")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("maintenance loop did not exit on cancel")
		}

		if _, err := os.Stat(orphanPath); err != nil {
			t.Errorf("orphan mirror %s was evicted despite listRepos error: %v", orphanPath, err)
		}
	})
}

func TestServeRefusesFlowsMissingRequiredBackendsBeforeOpeningStore(t *testing.T) {
	for name, c := range map[string]struct {
		supervisor string
		wantInErr  string
	}{
		"closeout without forge": {
			supervisor: "[flows.closeout]\nenabled = true\n",
			wantInErr:  "flows.closeout",
		},
		"renovate without forge": {
			supervisor: "[flows.renovate]\nenabled = true\n",
			wantInErr:  "flows.renovate",
		},
		"release_pipeline without forge": {
			supervisor: "[release_pipeline]\nenabled = true\n",
			wantInErr:  "release_pipeline",
		},
	} {
		t.Run(name, func(t *testing.T) {
			privateHome(t)
			clearForgeEnv(t)
			dsn := filepath.Join(t.TempDir(), "hub.sqlite")
			cfg := writeSupervisorConfig(t, c.supervisor)
			code, stderr := runServe(t, "--db-dsn", dsn, "--supervisor-config", cfg)
			if code != 2 {
				t.Fatalf("serve = %d, want 2 (stderr %q)", code, stderr)
			}
			if !strings.Contains(stderr, c.wantInErr) {
				t.Fatalf("stderr %q does not contain %q", stderr, c.wantInErr)
			}
			if _, err := os.Stat(dsn); !os.IsNotExist(err) {
				t.Fatalf("serve opened the hub store before refusing: %v", err)
			}
		})
	}
}

func TestServeWiresAlertWebhookRouteWithScopedAuth(t *testing.T) {
	clearForgeEnv(t)
	dir := t.TempDir()
	dsn := filepath.Join(dir, "hub.sqlite")
	seedHubRepo(t, dsn, filepath.Join(dir, "unused.git"))

	vaultSrv := newFakeVault(t)
	vaultTok := writeFile(t, filepath.Join(dir, "vault-tok"), "s.vault-test-token\n")
	forgeTok := writeFile(t, filepath.Join(dir, "forge-tok"), "ghs_"+strings.Repeat("c", 30)+"\n")
	whSecret := "wh-grafana-secret-123"
	whSecretFile := writeFile(t, filepath.Join(dir, "wh-secret"), whSecret+"\n")
	fakeGH := newFakeGitHub(t, "feature/x", "1111111111111111111111111111111111111111")

	doc := "[vault]\naddress = \"" + vaultSrv.srv.URL + "\"\ntoken_file = \"" + vaultTok + "\"\n" +
		"[forge]\ntoken_file = \"" + forgeTok + "\"\napi_url = \"" + fakeGH.srv.URL + "\"\n" +
		"[flows.vault]\nenabled = true\n" +
		"[flows.alerts]\nenabled = true\n" +
		"[flows.unblock]\nenabled = true\n" +
		"[flows.closeout]\nenabled = true\n" +
		"[flows.renovate]\nenabled = true\n" +
		"[flows.deploy]\nenabled = true\n" +
		"[alerts.webhooks.grafana]\nsecret_file = \"" + whSecretFile + "\"\ntarget_repo = \"org/app\"\n"

	var stderr lockedBuffer
	addr := startServe(t, &stderr, "--db-dsn", dsn, "--workspace-dir", filepath.Join(dir, "ws"),
		"--supervisor-config", writeSupervisorConfig(t, doc))
	base := "http://" + addr

	payload := `{"status":"firing","alerts":[{"status":"firing","fingerprint":"fp-1","labels":{"alertname":"HighCPU"},"annotations":{"summary":"CPU > 95%"}}]}`
	// Without a live Dolt tracker for org/app, the webhook passes scoped auth
	// and reaches AlertsFlow, which fails opening the repo's tracker rather than
	// failing with an uninitialized supervisor host.
	code, body := api(t, http.MethodPost, base+"/api/v1/alerts/webhook/grafana", whSecret, payload)
	if code != http.StatusInternalServerError {
		t.Fatalf("POST webhook with valid secret = %d %s, want 500 (stderr %q)", code, body, stderr.String())
	}
	logs := stderr.String()
	if strings.Contains(logs, "supervisor host is not initialized") {
		t.Fatalf("webhook hit uninitialized supervisor host instead of AlertsFlow: %s", logs)
	}
	if !strings.Contains(logs, "opening tracker for org/app") {
		t.Fatalf("expected AlertsFlow tracker-open failure in stderr, got: %s", logs)
	}
	if code, _ := api(t, http.MethodPost, base+"/api/v1/alerts/webhook/grafana", "wrong-secret", payload); code != http.StatusUnauthorized {
		t.Fatalf("POST webhook with wrong secret = %d, want 401", code)
	}
}

func TestServeWiresDevOpsIngestWithRepoScopedSecret(t *testing.T) {
	clearForgeEnv(t)
	dir := t.TempDir()
	dsn := filepath.Join(dir, "hub.sqlite")
	seedHubRepo(t, dsn, filepath.Join(dir, "unused.git"))
	secret := "devops-ingest-secret-123"
	secretFile := writeFile(t, filepath.Join(dir, "ingest-secret"), secret+"\n")
	doc := "[devops.ingest.\"org/app\"]\nsecret_file = \"" + secretFile + "\"\n"

	var stderr lockedBuffer
	addr := startServe(t, &stderr, "--db-dsn", dsn, "--workspace-dir", filepath.Join(dir, "ws"),
		"--supervisor-config", writeSupervisorConfig(t, doc))
	base := "http://" + addr + "/api/v1/repos/org%2Fapp/devops"

	report := `{"schema":"lotan.devops.report/v1","run_id":"42","attempt":1,"suite":"unit","duration_ms":1500,` +
		`"tests":[{"name":"TestA","package":"pkg","status":"pass","duration_ms":700}]}`
	code, body := api(t, http.MethodPost, base+"/ingest", secret, report)
	if code != http.StatusOK || !strings.Contains(body, `"testsStored":1`) {
		t.Fatalf("POST ingest with the repo secret = %d %s (stderr %q)", code, body, stderr.String())
	}
	if code, _ := api(t, http.MethodPost, base+"/ingest", "wrong-secret", report); code != http.StatusUnauthorized {
		t.Fatalf("POST ingest with a wrong secret = %d, want 401", code)
	}
	if code, _ := api(t, http.MethodGet, base+"/summary", secret, ""); code != http.StatusUnauthorized {
		t.Fatalf("GET summary with the ingest secret = %d, want 401", code)
	}
}

func TestSupervisorHostWiresAllSixFlowsAndApprovalTriggeredDeploy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dsn := filepath.Join(dir, "hub.sqlite")
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: DBDriverSQLite, DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Create a bare git remote with one commit so DeployAttester.HeadCommit works.
	remote := filepath.Join(dir, "remote.git")
	work := filepath.Join(dir, "work")
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--bare", "--initial-branch=main", remote)
	runGit("init", "--initial-branch=main", work)
	writeFile(t, filepath.Join(work, "README.md"), "hello\n")
	runGit("-C", work, "add", "README.md")
	runGit("-C", work, "commit", "-m", "init")
	runGit("-C", work, "remote", "add", "origin", remote)
	runGit("-C", work, "push", "-u", "origin", "main")

	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", GitRemoteURL: remote, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: "org/app", BeadID: "dep-1", Kind: "bead", SetBy: "test", SetAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	vaultSrv := newFakeVault(t)
	vaultTok := writeFile(t, filepath.Join(dir, "vault-tok"), "s.vault-test-token\n")
	forgeTok := writeFile(t, filepath.Join(dir, "forge-tok"), "ghs_"+strings.Repeat("d", 30)+"\n")
	fakeGH := newFakeGitHub(t, "feature/x", "1111111111111111111111111111111111111111")

	marker := filepath.Join(dir, "deployed")
	adapterScript := filepath.Join(dir, "deploy.sh")
	if err := os.WriteFile(adapterScript, []byte("#!/bin/sh\necho ok > '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // test deploy script
		t.Fatal(err)
	}

	whSecret := "wh-grafana-secret-456"
	whSecretFile := writeFile(t, filepath.Join(dir, "wh-secret"), whSecret+"\n")

	doc := "[vault]\naddress = \"" + vaultSrv.srv.URL + "\"\ntoken_file = \"" + vaultTok + "\"\n" +
		"[forge]\ntoken_file = \"" + forgeTok + "\"\napi_url = \"" + fakeGH.srv.URL + "\"\n" +
		"[flows.vault]\nenabled = true\n" +
		"[flows.alerts]\nenabled = true\n" +
		"[flows.unblock]\nenabled = true\n" +
		"[flows.closeout]\nenabled = true\n" +
		"[flows.renovate]\nenabled = true\n" +
		"[flows.deploy]\nenabled = true\n" +
		"[alerts.webhooks.grafana]\nsecret_file = \"" + whSecretFile + "\"\ntarget_repo = \"org/app\"\n" +
		"[deploy]\nrequire_approval = true\ndefault_adapter = \"k8s\"\n" +
		"[deploy.adapters.k8s]\ncommand = [\"" + adapterScript + "\"]\n"

	supCfg, err := ParseSupervisorConfig(doc)
	if err != nil {
		t.Fatal(err)
	}
	fakeBeads := beads.NewFake()
	fakeBeads.ChildrenByParent[""] = []beads.Record{{
		ID:     "dep-1",
		Title:  "Deploy app",
		Status: beads.StatusOpen,
		Labels: []string{"deploy"},
	}}
	var host *hubsupervisor.Host
	webhooks := supCfg.webhookRegistry(st)
	srv := hubserver.New(hubserver.Options{
		Store:         st,
		AuthToken:     "admin-tok",
		AlertWebhooks: &alertWebhookHandler{reg: webhooks, host: func() *hubsupervisor.Host { return host }},
	})
	mirrors := &hubcloseout.Mirrors{Dir: filepath.Join(dir, "ws")}
	host, err = supervisorHost(supCfg, supervisorHostDeps{
		Forge:    supCfg.Forge,
		Store:    st,
		Mirrors:  mirrors,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return fakeBeads, nil },
		Server:   srv,
		Changes:  srv.Registry(),
		Webhooks: webhooks,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify the alert webhook handler authenticates and ingests into AlertsFlow.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, cancelSrv := context.WithCancel(ctx)
	doneSrv := make(chan struct{})
	go func() { defer close(doneSrv); _ = srv.Serve(srvCtx, l) }()
	t.Cleanup(func() { cancelSrv(); <-doneSrv })

	payload := `{"status":"firing","alerts":[{"status":"firing","fingerprint":"fp-1","labels":{"alertname":"HighCPU"},"annotations":{"summary":"CPU > 95%"}}]}`
	if code, body := api(t, http.MethodPost, "http://"+l.Addr().String()+"/api/v1/alerts/webhook/grafana", whSecret, payload); code != http.StatusOK || !strings.Contains(body, `"wakes":1`) {
		t.Fatalf("POST webhook = %d %s, want 200 with 1 wake", code, body)
	}

	// Verify all 6 flows are registered and succeed against the fake backends.
	for _, flow := range []string{
		hubsupervisor.VaultFlowName,
		supervisorflows.AlertsFlowName,
		supervisorflows.UnblockFlowName,
		supervisorflows.CloseoutFlowName,
		supervisorflows.RenovateFlowName,
		supervisorflows.DeployFlowName,
	} {
		if err := host.RunFlow(ctx, flow); err != nil {
			if errors.Is(err, supervisorflows.ErrUnknownFlow) {
				t.Fatalf("flow %q is not registered on Host: %v", flow, err)
			}
			t.Fatalf("flow %q failed: %v", flow, err)
		}
	}

	// DeployFlow published a pending approval card for dep-1; approve it as an
	// operator and invoke ApprovalDecided to trigger DeployRunner.
	pending, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{Kind: supervisorflows.DeployCardKind, Status: hubstore.ApprovalPending})
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending deploy approvals = %d, err=%v; want 1", len(pending), err)
	}
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: pending[0].ApprovalID,
		Status:     hubstore.ApprovalApproved,
		DecidedBy:  "operator",
		Now:        time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	decided, err := st.GetApproval(ctx, pending[0].ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	host.ApprovalDecided(ctx, decided)

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("approval-triggered deploy adapter did not run: %v", err)
	}
	if len(fakeBeads.Closed) != 1 || fakeBeads.Closed[0] != "dep-1" {
		t.Fatalf("closed deploy beads = %v, want [dep-1]", fakeBeads.Closed)
	}

	// Verify supervisorHost wired VerifyCommit onto DeployRunner, which checks
	// the commit before it reads the hold, grant and labels: an
	// already-approved deploy card whose details.commit is a pushed commit on
	// a non-main branch must be refused without running the adapter.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	runGit("-C", work, "checkout", "-b", "epic/x")
	writeFile(t, filepath.Join(work, "epic.txt"), "branch only\n")
	runGit("-C", work, "add", "epic.txt")
	runGit("-C", work, "commit", "-m", "epic commit")
	runGit("-C", work, "push", "-u", "origin", "epic/x")
	epicSHA := runGit("-C", work, "rev-parse", "HEAD")

	fakeBeads.ChildrenByParent[""] = append(fakeBeads.ChildrenByParent[""], beads.Record{
		ID:     "dep-epic",
		Title:  "Deploy epic branch",
		Status: beads.StatusOpen,
		Labels: []string{"deploy"},
	})
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: "org/app", BeadID: "dep-epic", Kind: "bead", SetBy: "test", SetAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	epicCardID := supervisorflows.DeployCardID(supervisorflows.DeployBead{ClientID: "org/app", Repo: "org/app", Bead: "dep-epic"})
	epicCard, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID:  epicCardID,
		HubRepoID:   "org/app",
		Kind:        supervisorflows.DeployCardKind,
		TargetRef:   "dep-epic",
		Summary:     "Deploy epic branch commit",
		DetailsJSON: `{"commit":"` + epicSHA + `"}`,
		CreatedAt:   time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: epicCard.ApprovalID,
		Status:     hubstore.ApprovalApproved,
		DecidedBy:  "operator",
		Now:        time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	epicDecided, err := st.GetApproval(ctx, epicCard.ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	host.ApprovalDecided(ctx, epicDecided)

	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("non-main deploy adapter marker stat err = %v, want os.ErrNotExist", err)
	}
	auditRows, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: "org/app", Action: "deploy.exec"})
	if err != nil {
		t.Fatal(err)
	}
	var deniedFound bool
	for _, row := range auditRows {
		if row.Target == "dep-epic" && row.Outcome == hubstore.AuditDenied && strings.Contains(row.Reason, "default branch") {
			deniedFound = true
			break
		}
	}
	if !deniedFound {
		t.Fatalf("deploy.exec audit rows = %+v, want denied default-branch row for dep-epic", auditRows)
	}
}

// holdDuringVerifyStore sets deploy_hold on the first GetRepo that follows
// the deploy runner's release-train read. It arms once the deploy flow spends
// a deploy's exec one-shot (right before its wake reaches the runner), so the
// flow's own reads never trigger it.
type holdDuringVerifyStore struct {
	hubstore.Store
	mu                     sync.Mutex
	armed, trainRead, held bool
}

func (s *holdDuringVerifyStore) IncrementCounter(ctx context.Context, key string, now time.Time) (int, error) {
	n, err := s.Store.IncrementCounter(ctx, key, now)
	if strings.HasPrefix(key, "deploy:exec:") {
		s.mu.Lock()
		s.armed = true
		s.mu.Unlock()
	}
	return n, err
}

func (s *holdDuringVerifyStore) GetReleaseTrain(ctx context.Context, hubRepoID string) (hubstore.ReleaseTrain, error) {
	rt, err := s.Store.GetReleaseTrain(ctx, hubRepoID)
	s.mu.Lock()
	if s.armed {
		s.trainRead = true
	}
	s.mu.Unlock()
	return rt, err
}

func (s *holdDuringVerifyStore) GetRepo(ctx context.Context, hubRepoID string) (hubstore.Repo, error) {
	s.mu.Lock()
	fire := s.trainRead && !s.held
	s.held = s.held || fire
	s.mu.Unlock()
	if fire {
		if err := s.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
			HubRepoID: hubRepoID, Mode: hubstore.ModePatchOnly, DeployHold: true, HoldReason: "incident during the commit check",
		}); err != nil {
			return hubstore.Repo{}, err
		}
	}
	return s.Store.GetRepo(ctx, hubRepoID)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// The hosted deploy runner reads deploy_hold after the commit check's git
// wait, not before it: a hold set while the server verifies the commit of a
// blanket-settled deploy stops the adapter.
func TestSupervisorHostDeployRunnerRereadsHoldAfterTheCommitCheck(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	base, err := hubstore.Open(ctx, hubstore.Config{Driver: DBDriverSQLite, DSN: filepath.Join(dir, "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	st := &holdDuringVerifyStore{Store: base}

	remote, work := filepath.Join(dir, "remote.git"), filepath.Join(dir, "work")
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "--bare", "--initial-branch=main", remote)
	runGit("init", "--initial-branch=main", work)
	writeFile(t, filepath.Join(work, "README.md"), "hello\n")
	runGit("-C", work, "add", "README.md")
	runGit("-C", work, "commit", "-m", "init")
	runGit("-C", work, "push", remote, "main")

	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", GitRemoteURL: remote, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: "org/app", BeadID: "dep-1", Kind: "bead", SetBy: "test", SetAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
		HubRepoID: "org/app", GrantID: "g-1", GrantedBy: "alice", GrantedAt: time.Now().UTC(), NoExpiry: true,
	}); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "deployed")
	adapterScript := filepath.Join(dir, "deploy.sh")
	if err := os.WriteFile(adapterScript, []byte("#!/bin/sh\necho ok > '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // test deploy script
		t.Fatal(err)
	}
	supCfg, err := ParseSupervisorConfig("[flows.deploy]\nenabled = true\n" +
		"[deploy]\nrequire_approval = true\ndefault_adapter = \"k8s\"\n" +
		"[deploy.adapters.k8s]\ncommand = [\"" + adapterScript + "\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	fakeBeads := beads.NewFake()
	fakeBeads.ChildrenByParent[""] = []beads.Record{{ID: "dep-1", Title: "Deploy app", Status: beads.StatusOpen, Labels: []string{"deploy"}}}
	fakeBeads.Records["dep-1"] = fakeBeads.ChildrenByParent[""][0]
	srv := hubserver.New(hubserver.Options{Store: st, AuthToken: "admin-tok"})
	host, err := supervisorHost(supCfg, supervisorHostDeps{
		Store:    st,
		Mirrors:  &hubcloseout.Mirrors{Dir: filepath.Join(dir, "ws")},
		Trackers: func(hubstore.Repo) (beads.Client, error) { return fakeBeads, nil },
		Server:   srv,
		Changes:  srv.Registry(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// The flow settles dep-1's card under the grant and hands it to the runner.
	if err := host.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	held := st.held
	st.mu.Unlock()
	if !held {
		t.Fatal("the store never set deploy_hold: the blanket-settled deploy did not reach the runner's commit check")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deploy adapter marker stat err = %v, want os.ErrNotExist (deploy_hold set during the commit check)", err)
	}
	audits, err := base.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: "org/app", Action: "deploy.exec"})
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 || audits[0].Target != "dep-1" || audits[0].Outcome != hubstore.AuditDenied {
		t.Fatalf("deploy.exec audits = %+v, want one denied row for dep-1", audits)
	}
}

func TestReleaseResolverPrefersTheTrustedPolicyOverTheUserGlobalLayers(t *testing.T) {
	// The user-global layer says "workflow"; it must lose to the trusted
	// config of a configured repository and win for an unconfigured one.
	globalDir := filepath.Join(privateHome(t), ".lotan")
	if err := os.Mkdir(globalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(globalDir, "lifecycle.toml"), "[release]\nmode = \"workflow\"\nworkflows = [\"global-wf\"]\n")

	sup, err := ParseSupervisorConfig(`
[repos."org/rp".release]
mode = "release-please"
workflow_name = "publish"
release_pr_merge = "auto"
timeout_minutes = 30
[repos."org/wf".release]
mode = "workflow"
workflow_name = "ship"
[repos."org/off".release]
mode = "none"
[repos."org/unset".release]
allow_no_checks = true
`)
	if err != nil {
		t.Fatal(err)
	}
	resolve := releaseResolver(sup, globalDir)

	t.Run("release-please", func(t *testing.T) {
		rel, err := resolve(hubstore.Repo{HubRepoID: "org/rp"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if rel.Value != "release-please" || rel.WorkflowName.Value != "publish" || rel.ReleasePRMerge.Value != "auto" || rel.TimeoutMinutes.Value != 30 {
			t.Fatalf("release = %+v", rel)
		}
		if len(rel.Workflows.Value) != 0 {
			t.Fatalf("Workflows = %v, want none outside workflow mode", rel.Workflows.Value)
		}
	})
	t.Run("workflow mode names its workflow", func(t *testing.T) {
		rel, err := resolve(hubstore.Repo{HubRepoID: "org/wf"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if rel.Value != "workflow" || !slices.Equal(rel.Workflows.Value, []string{"ship"}) {
			t.Fatalf("release = %+v, want workflow mode over [ship]", rel)
		}
	})
	t.Run("none is a trusted choice too", func(t *testing.T) {
		rel, err := resolve(hubstore.Repo{HubRepoID: "org/off"}, nil)
		if err != nil || rel.Value != "none" {
			t.Fatalf("release = %+v, %v; want mode none", rel, err)
		}
	})
	for name, id := range map[string]string{"unconfigured": "org/other", "release table without a mode": "org/unset"} {
		t.Run(name+" falls back to the user-global layers", func(t *testing.T) {
			rel, err := resolve(hubstore.Repo{HubRepoID: id}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if rel.Value != "workflow" || !slices.Equal(rel.Workflows.Value, []string{"global-wf"}) {
				t.Fatalf("release = %+v, want the user-global workflow policy", rel)
			}
		})
	}
}

func TestSupervisorHostRunsTheReleasePRManagerForReleasePleaseRepos(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: DBDriverSQLite, DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	fakeGH := newFakeGitHub(t, "release-please--branches--main", "1111111111111111111111111111111111111111")
	tok := writeFile(t, filepath.Join(t.TempDir(), "forge-tok"), "ghs_"+strings.Repeat("d", 30)+"\n")
	forge := "[forge]\ntoken_file = \"" + tok + "\"\napi_url = \"" + fakeGH.srv.URL + "\"\n"

	syncOnce := func(t *testing.T, doc string) []hubstore.ReleasePR {
		t.Helper()
		sup, err := ParseSupervisorConfig(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteReleasePR(ctx, "org/app", 7); err != nil && !errors.Is(err, hubstore.ErrNotFound) {
			t.Fatal(err)
		}
		srv := hubserver.New(hubserver.Options{Store: st, AuthToken: "admin-tok"})
		host, err := supervisorHost(sup, supervisorHostDeps{
			Forge: sup.Forge, Store: st, Server: srv, Changes: srv.Registry(),
			Mirrors: &hubcloseout.Mirrors{Dir: t.TempDir()},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := host.SyncReleasePRs(ctx); err != nil {
			t.Fatalf("SyncReleasePRs = %v", err)
		}
		rows, err := st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{HubRepoID: "org/app"})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}

	t.Run("a release-please repo's Release Please PR is tracked", func(t *testing.T) {
		rows := syncOnce(t, forge+"[repos.\"org/app\".release]\nmode = \"release-please\"\n")
		if len(rows) != 1 || rows[0].PRNumber != 7 {
			t.Fatalf("hub_release_prs = %+v, want PR 7 tracked", rows)
		}
	})
	t.Run("another repo's policy leaves it alone", func(t *testing.T) {
		rows := syncOnce(t, forge+"[repos.\"org/other\".release]\nmode = \"release-please\"\n")
		if len(rows) != 0 {
			t.Fatalf("hub_release_prs = %+v, want none", rows)
		}
	})
}

func TestSupervisorHostWiresReleasePipelineAttestationGateAndSoakFreeze(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: DBDriverSQLite, DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}

	const headSHA = "1111111111111111111111111111111111111111"
	fakeGH := newFakeGitHub(t, "release-please--branches--main", headSHA)
	tok := writeFile(t, filepath.Join(t.TempDir(), "forge-tok"), "ghs_"+strings.Repeat("e", 30)+"\n")
	doc := fmt.Sprintf(`
[forge]
token_file = %q
api_url = %q

[release_pipeline]
enabled = true
require_attestation_for_release_pr = true

[repos."org/app".release]
mode = "release-please"
release_pr_merge = "auto"
allow_no_checks = true

[repos."org/app".release_pipeline]
archetype = "versioned-artifact"
freeze_on_soak_failure = true
auto_file_fix_bead = false
`, tok, fakeGH.srv.URL)
	sup, err := ParseSupervisorConfig(doc)
	if err != nil {
		t.Fatal(err)
	}

	srv := hubserver.New(hubserver.Options{Store: st, AuthToken: "admin-tok"})
	host, err := supervisorHost(sup, supervisorHostDeps{
		Forge: sup.Forge, Store: st, Server: srv, Changes: srv.Registry(),
		Mirrors: &hubcloseout.Mirrors{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. AttestationGate wired into ReleasePRManager holds unattested Release Please PR.
	if err := host.SyncReleasePRs(ctx); err != nil {
		t.Fatalf("SyncReleasePRs = %v", err)
	}
	rows, err := st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{HubRepoID: "org/app"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].State != hubstore.ReleasePRHeld || !strings.Contains(rows[0].LastError, "awaiting RC qualification") {
		t.Fatalf("hub_release_prs = %+v, want PR #7 held awaiting RC qualification", rows)
	}

	// 2. ReleasePipelineManager advances a draft patch plan to active.
	now := time.Now().UTC()
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-patch-1", HubRepoID: "org/app", Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanDraft,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := host.SyncReleasePipeline(ctx); err != nil {
		t.Fatalf("SyncReleasePipeline = %v", err)
	}
	plan, err := st.GetReleasePlan(ctx, "plan-patch-1")
	if err != nil {
		t.Fatal(err)
	}
	if plan.State != hubstore.ReleasePlanActive {
		t.Fatalf("plan.State = %q, want %q", plan.State, hubstore.ReleasePlanActive)
	}
}

func TestSupervisorHostReleasePipelineFailsClosedWhenForgeIsNil(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: DBDriverSQLite, DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}

	sup, err := ParseSupervisorConfig(`
[release_pipeline]
enabled = true
require_attestation_for_release_pr = true

[repos."org/app".release_pipeline]
archetype = "versioned-artifact"
`)
	if err != nil {
		t.Fatal(err)
	}
	srv := hubserver.New(hubserver.Options{Store: st, AuthToken: "admin-tok"})
	host, err := supervisorHost(sup, supervisorHostDeps{
		Forge: nil, Store: st, Server: srv, Changes: srv.Registry(),
		Mirrors: &hubcloseout.Mirrors{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}

	const (
		mainSHA = "1111111111111111111111111111111111111111"
		relSHA  = "2222222222222222222222222222222222222222"
	)
	now := time.Now().UTC()
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-promoting-1", HubRepoID: "org/app", Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanPromoting,
		RCHeadSHA: mainSHA, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: "org/app", PRNumber: 12, HeadRef: "release-please--branches--main", BaseRef: "main",
		HeadSHA: relSHA, BaseSHA: mainSHA, State: hubstore.ReleasePRReleased,
		Version: "1.2.3", BumpKind: hubstore.ReleasePRBumpPatch,
	}); err != nil {
		t.Fatal(err)
	}

	// With deps.Forge == nil, ReleasePipelineManager.Forge must remain an untyped
	// nil (no nil-pointer panic on base-commit verification) and fail closed.
	if err := host.SyncReleasePipeline(ctx); err != nil {
		t.Fatalf("SyncReleasePipeline = %v", err)
	}
	plan, err := st.GetReleasePlan(ctx, "plan-promoting-1")
	if err != nil {
		t.Fatal(err)
	}
	if plan.State != hubstore.ReleasePlanPromoting {
		t.Fatalf("plan.State = %q, want %q (must fail closed without forge)", plan.State, hubstore.ReleasePlanPromoting)
	}
}

func TestServeWiresReleasePipelineSoakFailureFreezeCallback(t *testing.T) {
	clearForgeEnv(t)
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "hub.sqlite")
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: DBDriverSQLite, DSN: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	const headSHA = "1111111111111111111111111111111111111111"
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-queued-1", HubRepoID: "org/app", Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanActive,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-1", HubRepoID: "org/app", PlanID: "plan-queued-1",
		ReleaseTag: "v0.19.0", CommitSHA: headSHA, Ring: hubstore.ReleaseRing1ProdSoak,
		Status: hubstore.ReleasePromoSoaking, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	fakeGH := newFakeGitHub(t, "release-please--branches--main", headSHA)
	tok := writeFile(t, filepath.Join(t.TempDir(), "forge-tok"), "ghs_"+strings.Repeat("f", 30)+"\n")
	cfgPath := writeFile(t, filepath.Join(t.TempDir(), "supervisor.toml"), fmt.Sprintf(`
[forge]
token_file = %q
api_url = %q

[release_pipeline]
enabled = true

[repos."org/app".release_pipeline]
archetype = "versioned-artifact"
freeze_on_soak_failure = true
auto_file_fix_bead = false
`, tok, fakeGH.srv.URL))

	var stderr lockedBuffer
	addr := startServe(t, &stderr, "--db-dsn", dbPath, "--supervisor-config", cfgPath)
	admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}

	code, body := api(t, http.MethodPost,
		"http://"+addr+"/api/v1/repos/org%2Fapp/release-promotions/promo-1/soak-result",
		admin, `{"result":"failed","reason":"error budget breached"}`)
	if code != http.StatusOK {
		t.Fatalf("POST soak-result = %d (%s), want 200", code, body)
	}
	var payload struct {
		Promotion struct {
			Status string `json:"status"`
		} `json:"promotion"`
		ReleaseHold bool   `json:"releaseHold"`
		Mode        string `json:"mode"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Promotion.Status != hubstore.ReleasePromoRollbackFailed || !payload.ReleaseHold || payload.Mode != hubstore.ModePatchOnly {
		t.Fatalf("soak-result payload = %+v, want status=rollback_failed releaseHold=true mode=patch-only", payload)
	}
	if logs := stderr.String(); strings.Contains(logs, "release soak failure callback failed") {
		t.Fatalf("soak failure callback returned an error instead of executing ReleasePipelineManager.soakFailed: %s", logs)
	}

	// Assert an outcome only ReleasePipelineManager.soakFailed produces:
	// the AuditActionReleasePromoSoakFail audit row for promo-1.
	auditCode, auditBody := api(t, http.MethodGet,
		"http://"+addr+"/api/v1/audit?hub_repo_id=org%2Fapp&action="+hubsupervisor.AuditActionReleasePromoSoakFail,
		admin, "")
	if auditCode != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d (%s), want 200", auditCode, auditBody)
	}
	var auditResp struct {
		Entries []struct {
			Action string `json:"action"`
			Target string `json:"target"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(auditBody), &auditResp); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, entry := range auditResp.Entries {
		if entry.Action == hubsupervisor.AuditActionReleasePromoSoakFail && entry.Target == "promo-1" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("audit entries = %+v, want %s row for target promo-1", auditResp.Entries, hubsupervisor.AuditActionReleasePromoSoakFail)
	}
}

// TestServeReleasePipelineOptInDecoupledFromAttestation verifies that an
// opted-in repository with require_attestation_for_release_pr = false accepts
// release-pipeline write routes (such as admin freeze) while a non-opted-in
// repository on the same server still gets 409 release-pipeline-disabled.
func TestServeReleasePipelineOptInDecoupledFromAttestation(t *testing.T) {
	privateHome(t)
	clearForgeEnv(t)
	dbPath := filepath.Join(t.TempDir(), "hub.sqlite")
	st, err := hubstore.Open(context.Background(), hubstore.Config{Driver: hubstore.DriverSQLite, DSN: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	for _, id := range []string{"org/app", "org/off"} {
		if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: id, RepoName: id, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-optin", HubRepoID: "org/app", Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanActive,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-off", HubRepoID: "org/off", Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanActive,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	const headSHA = "1111111111111111111111111111111111111111"
	fakeGH := newFakeGitHub(t, "release-please--branches--main", headSHA)
	tok := writeFile(t, filepath.Join(t.TempDir(), "forge-tok"), "ghs_"+strings.Repeat("f", 30)+"\n")
	cfgPath := writeSupervisorConfig(t, fmt.Sprintf(`
[forge]
token_file = %q
api_url = %q

[release_pipeline]
enabled = false

[repos."org/app".release_pipeline]
enabled = true
require_attestation_for_release_pr = false
`, tok, fakeGH.srv.URL))

	var stderr lockedBuffer
	addr := startServe(t, &stderr, "--db-dsn", dbPath, "--supervisor-config", cfgPath)
	admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}

	code, body := api(t, http.MethodPost,
		"http://"+addr+"/api/v1/repos/org%2Fapp/release-plans/plan-optin/freeze",
		admin, `{"reason":"manual freeze"}`)
	if code != http.StatusOK || !strings.Contains(body, `"frozen"`) {
		t.Fatalf("POST freeze on opted-in repo (require_attestation_for_release_pr=false) = %d (%s), want 200 frozen", code, body)
	}

	code, body = api(t, http.MethodPost,
		"http://"+addr+"/api/v1/repos/org%2Foff/release-plans/plan-off/freeze",
		admin, `{"reason":"should refuse"}`)
	if code != http.StatusConflict || !strings.Contains(body, "release-pipeline-disabled") {
		t.Fatalf("POST freeze on non-opted-in repo = %d (%s), want 409 release-pipeline-disabled", code, body)
	}
}

// TestServeWiresReleaseControlForTheEnabledRepositoryOnly serves a hub whose
// supervisor config enables release control for org/app and checks that its
// release run routes reach the controller, the claim route verifies OIDC
// tokens, and a repository without release control keeps refusing the writes.
func TestServeWiresReleaseControlForTheEnabledRepositoryOnly(t *testing.T) {
	privateHome(t)
	clearForgeEnv(t)
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "hub.sqlite")
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"org/app", "org/off"} {
		if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: id, RepoName: id, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{PlanID: "plan-1", HubRepoID: "org/app", State: hubstore.ReleaseRunNeedsHuman})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	fakeGH := newFakeGitHub(t, "release-please--branches--main", "1111111111111111111111111111111111111111")
	tok := writeFile(t, filepath.Join(t.TempDir(), "forge-tok"), "ghs_"+strings.Repeat("a", 30)+"\n")
	cfgPath := writeSupervisorConfig(t, fmt.Sprintf(`
[forge]
token_file = %q
api_url = %q

[release_pipeline]
enabled = true

[repos."org/app".release_control]
enabled = true
`, tok, fakeGH.srv.URL))

	var stderr lockedBuffer
	addr := startServe(t, &stderr, "--db-dsn", dbPath, "--supervisor-config", cfgPath)
	admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + addr + "/api/v1"

	// The controller answers what the run waits for: a person's decision.
	code, body := api(t, http.MethodGet, base+"/repos/org%2Fapp/release-runs/"+run.RunID, admin, "")
	if code != http.StatusOK || !strings.Contains(body, `"decision"`) {
		t.Fatalf("GET run = %d (%s), want 200 with the controller's open decision request", code, body)
	}
	code, body = api(t, http.MethodPost, base+"/repos/org%2Fapp/release-runs/"+run.RunID+"/cancel", admin, `{"reason":"test"}`)
	if code != http.StatusOK || !strings.Contains(body, hubstore.ReleaseRunCancelled) {
		t.Fatalf("POST cancel = %d (%s), want 200 cancelled", code, body)
	}
	code, body = api(t, http.MethodPost, base+"/repos/org%2Foff/release-runs/x/cancel", admin, `{"reason":"test"}`)
	if code != http.StatusConflict || !strings.Contains(body, "release-control-disabled") {
		t.Fatalf("POST cancel on a repository without release control = %d (%s), want 409 release-control-disabled", code, body)
	}

	// The claim route is the OIDC tier: a hub token is no credential there.
	code, body = api(t, http.MethodPost, base+"/release-steps/nope/claim", admin, `{"nonce":"n"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("POST claim with a hub token = %d (%s), want 401 from the OIDC verifier", code, body)
	}
}

func TestServeWiresVaultServiceAndDeployPreflight(t *testing.T) {
	privateHome(t)
	ctx := context.Background()
	dir := t.TempDir()

	vaultSrv := newFakeVault(t)

	// Create a bare git remote with one commit on main so POST /deploy's commit check passes.
	remote := filepath.Join(dir, "remote.git")
	work := filepath.Join(dir, "work")
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--bare", "--initial-branch=main", remote)
	runGit("init", "--initial-branch=main", work)
	writeFile(t, filepath.Join(work, "README.md"), "hello\n")
	runGit("-C", work, "add", "README.md")
	runGit("-C", work, "commit", "-m", "init")
	runGit("-C", work, "remote", "add", "origin", remote)
	runGit("-C", work, "push", "-u", "origin", "main")
	headSHA := runGit("-C", work, "rev-parse", "HEAD")

	dbPath := filepath.Join(dir, "hub.sqlite")
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "repo-1", RepoName: "Org/App", GitRemoteURL: remote, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(dir, "deployed")
	adapterScript := filepath.Join(dir, "deploy.sh")
	if err := os.WriteFile(adapterScript, []byte("#!/bin/sh\necho ok > '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // test deploy script
		t.Fatal(err)
	}

	vaultSrv.kvVer["app/deleted"] = 1
	vaultSrv.kvDeleted["app/deleted"] = true

	tokFile := writeFile(t, filepath.Join(dir, "vault-token"), "hvs.server-broker-token\n")
	cfgDoc := fmt.Sprintf(`
[vault]
address = %q
token_file = %q
probe_policy = "lotan-probe"
seed_policy = "lotan-seed"
probe_ttl = "30s"
seed_ttl = "30s"
default_mount = "kv"

[vault.secrets."app-key"]
repos = ["org/app"]
source = "mechanical"
path = "app/key"
generator = "random"
encoding = "hex"
length = 32
required_keys = ["value"]

[vault.secrets."ext-api"]
repos = ["org/app"]
source = "human"
path = "app/ext-api"
required_keys = ["api_token"]

[vault.secrets."deleted-key"]
repos = ["org/app"]
source = "mechanical"
path = "app/deleted"
generator = "random"
encoding = "hex"
length = 32
required_keys = ["value"]

[repos."org/app".vault]
probe_prefixes = ["kv/app/"]
seed_prefixes = ["kv/app/"]

[deploy.adapters.rollout]
command = [%q]

[[deploy.adapters.rollout.preflight_vault]]
secret_id = "app-key"
auto_seed_mechanical = true
seed_mode = "create-only"
`, vaultSrv.srv.URL, tokFile, adapterScript)

	cfgPath := writeSupervisorConfig(t, cfgDoc)
	var stderr lockedBuffer
	addr := startServe(t, &stderr, "--db-dsn", dbPath, "--supervisor-config", cfgPath)
	admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + addr + "/api/v1"

	// 1. GET /vault/status returns health + repo-scoped non-secret registry summary.
	code, body := api(t, http.MethodGet, base+"/repos/repo-1/vault/status", admin, "")
	if code != http.StatusOK {
		t.Fatalf("GET /vault/status = %d (%s), want 200", code, body)
	}
	var stResp hubserver.VaultStatus
	if err := json.Unmarshal([]byte(body), &stResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !stResp.Reachable || !stResp.TokenValid || stResp.DefaultMount != "kv" || len(stResp.Secrets) != 3 {
		t.Fatalf("unexpected VaultStatus: %+v", stResp)
	}

	// 2. POST /vault/probe reports missing before seeding.
	code, body = api(t, http.MethodPost, base+"/repos/repo-1/vault/probe", admin, `{"secretId":"app-key"}`)
	if code != http.StatusOK || !strings.Contains(body, `"verdict":"missing"`) {
		t.Fatalf("POST /vault/probe = %d (%s), want 200 verdict=missing", code, body)
	}

	// 3. POST /vault/seed refuses source="human" even under seed_prefixes.
	code, body = api(t, http.MethodPost, base+"/repos/repo-1/vault/seed", admin, `{"secretId":"ext-api"}`)
	if code != http.StatusForbidden || !strings.Contains(body, "human-secret-denied") {
		t.Fatalf("POST /vault/seed(human) = %d (%s), want 403 human-secret-denied", code, body)
	}

	// 4. POST /deploy with an extra missing human pre-flight spec auto-seeds the
	// adapter's mechanical secret, refuses the human secret, fails closed with
	// 409 vault-preflight-failed, and never executes the deploy adapter.
	deployReq := fmt.Sprintf(`{"adapter":"rollout","deploySha":%q,"preflightVault":[{"secretId":"ext-api","autoSeedMechanical":true}]}`, headSHA)
	code, body = api(t, http.MethodPost, base+"/repos/repo-1/deploy", admin, deployReq)
	if code != http.StatusConflict || !strings.Contains(body, "vault-preflight-failed") {
		t.Fatalf("POST /deploy (missing human secret) = %d (%s), want 409 vault-preflight-failed", code, body)
	}
	var pfErrResp struct {
		Error     string                           `json:"error"`
		Preflight []hubdeploy.VaultPreflightResult `json:"preflight"`
	}
	if err := json.Unmarshal([]byte(body), &pfErrResp); err != nil {
		t.Fatalf("decode 409 deploy body: %v", err)
	}
	if len(pfErrResp.Preflight) != 2 {
		t.Fatalf("len(preflight) = %d (%+v), want 2", len(pfErrResp.Preflight), pfErrResp.Preflight)
	}
	if pfErrResp.Preflight[0].Verdict != hubvault.VerdictPresent || !pfErrResp.Preflight[0].Seeded || pfErrResp.Preflight[0].SeedVersion != 1 {
		t.Fatalf("mechanical preflight result = %+v, want present + seeded v1", pfErrResp.Preflight[0])
	}
	if pfErrResp.Preflight[1].Verdict != hubvault.VerdictMissing || pfErrResp.Preflight[1].Seeded {
		t.Fatalf("human preflight result = %+v, want missing + not seeded", pfErrResp.Preflight[1])
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deploy adapter marker stat err = %v, want os.ErrNotExist on failed pre-flight", err)
	}

	// 4b. POST /deploy with a destroyed mechanical secret and add-missing-keys
	// auto-seed fails closed with ErrSecretDeleted and audits vault.seed as AuditDenied.
	deletedDeployReq := fmt.Sprintf(`{"adapter":"rollout","deploySha":%q,"preflightVault":[{"secretId":"deleted-key","autoSeedMechanical":true,"seedMode":"add-missing-keys"}]}`, headSHA)
	code, body = api(t, http.MethodPost, base+"/repos/repo-1/deploy", admin, deletedDeployReq)
	if code == http.StatusOK {
		t.Fatalf("POST /deploy (destroyed mechanical secret) = %d (%s), want non-200 failure", code, body)
	}

	// 5. POST /deploy with only the adapter's mechanical pre-flight (now seeded)
	// passes pre-flight and runs the deploy adapter.
	code, body = api(t, http.MethodPost, base+"/repos/repo-1/deploy", admin, fmt.Sprintf(`{"adapter":"rollout","deploySha":%q}`, headSHA))
	if code != http.StatusOK {
		t.Fatalf("POST /deploy (mechanical secret present) = %d (%s), want 200", code, body)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("deploy adapter did not run after pre-flight passed: %v", err)
	}

	// 6. Verify audit rows recorded vault.probe, vault.seed (ok + denied), and
	// deploy.exec with zero secret values echoed in audit or server logs.
	auditCode, auditBody := api(t, http.MethodGet, base+"/audit?hub_repo_id=repo-1&limit=50", admin, "")
	if auditCode != http.StatusOK {
		t.Fatalf("GET /audit = %d (%s), want 200", auditCode, auditBody)
	}
	var auditResp struct {
		Entries []struct {
			Action  string `json:"action"`
			Target  string `json:"target"`
			Outcome string `json:"outcome"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(auditBody), &auditResp); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	var sawProbe, sawSeedOK, sawSeedDenied, sawDeletedSeedDenied, sawDeployDenied, sawDeployOK bool
	for _, e := range auditResp.Entries {
		switch {
		case e.Action == "vault.probe" && e.Outcome == hubstore.AuditOK:
			sawProbe = true
		case e.Action == "vault.seed" && e.Outcome == hubstore.AuditOK:
			sawSeedOK = true
		case e.Action == "vault.seed" && e.Target == "deleted-key" && e.Outcome == hubstore.AuditDenied:
			sawDeletedSeedDenied = true
		case e.Action == "vault.seed" && e.Outcome == hubstore.AuditDenied:
			sawSeedDenied = true
		case e.Action == "deploy.exec" && e.Outcome == hubstore.AuditDenied:
			sawDeployDenied = true
		case e.Action == "deploy.exec" && e.Outcome == hubstore.AuditOK:
			sawDeployOK = true
		}
	}
	if !sawProbe || !sawSeedOK || !sawSeedDenied || !sawDeletedSeedDenied || !sawDeployDenied || !sawDeployOK {
		t.Fatalf("audit rows missing expected actions: probe=%v seedOK=%v seedDenied=%v deletedSeedDenied=%v deployDenied=%v deployOK=%v",
			sawProbe, sawSeedOK, sawSeedDenied, sawDeletedSeedDenied, sawDeployDenied, sawDeployOK)
	}
	secretVals := vaultSrv.writtenValues()
	if len(secretVals) == 0 {
		t.Fatal("expected fake Vault to record seeded secret value")
	}
	for _, sv := range secretVals {
		if strings.Contains(auditBody, sv) {
			t.Fatal("audit response leaked secret value")
		}
		if strings.Contains(stderr.String(), sv) {
			t.Fatal("server stderr leaked secret value")
		}
	}
}
