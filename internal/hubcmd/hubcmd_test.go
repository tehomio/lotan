package hubcmd

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
	const vault = "[vault]\ntoken_file = \"/tmp/t\"\n"
	for name, doc := range map[string]string{
		"empty vault address":                vault + "address = \"\"\n",
		"plain http vault":                   vault + "address = \"http://vault.example.com:8200\"\n",
		"vault address userinfo":             vault + "address = \"https://u:p@vault.example.com\"\n",
		"vault address no host":              vault + "address = \"https://\"\n",
		"vault without a token":              "[vault]\naddress = \"https://vault.example.com\"\n",
		"empty adapter command":              "[deploy.adapters.k8s]\ncommand = []\n",
		"relative adapter argv0":             "[deploy.adapters.k8s]\ncommand = [\"deploy\", \"--env\", \"prod\"]\n",
		"shell adapter argv0":                "[deploy.adapters.k8s]\ncommand = [\"/bin/sh\", \"-c\", \"x\"]\n",
		"adapter vault policy without vault": "[deploy.adapters.k8s]\ncommand = [\"/usr/bin/deploy\"]\nvault_policy = \"p\"\n",
		"unknown key":                        "[release_train]\nwatch = true\nbogus = 1\n",
		"unhosted flow":                      "[flows.deploy]\nenabled = true\n",
	} {
		t.Run(name, func(t *testing.T) {
			privateHome(t)
			setServerEnv(t, envListen, "127.0.0.1:0")
			var stderr bytes.Buffer
			args := []string{"serve", "--supervisor-config", writeSupervisorConfig(t, doc)}
			if code := run(context.Background(), args, io.Discard, &stderr, nil); code != 2 {
				t.Fatalf("serve = %d, want 2 (stderr %q)", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "supervisor-config") {
				t.Fatalf("stderr %q does not name --supervisor-config", stderr.String())
			}
		})
	}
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
