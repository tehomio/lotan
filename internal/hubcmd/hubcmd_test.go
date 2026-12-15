package hubcmd

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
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

// setServerEnv sets e's canonical LOTAN_SERVER_* spelling to v and clears the
// legacy one, so an operator's environment cannot leak into a test.
func setServerEnv(t *testing.T, e serverEnv, v string) {
	t.Helper()
	t.Setenv(e.canonical, v)
	t.Setenv(e.legacy, "")
}

// TestServeReadsLotanServerEnvBeforeTheLegacySpelling pins the Expand
// dual-read: LOTAN_SERVER_* wins when both spellings are set, and
// SHACHAR_SERVER_* alone still sets the default. The refusal names the
// variable that supplied the value.
func TestServeReadsLotanServerEnvBeforeTheLegacySpelling(t *testing.T) {
	for _, tc := range []struct {
		name, canonical, legacy, want string
	}{
		{"canonical wins", "nope", "1m", "LOTAN_SERVER_STALE_AFTER"},
		{"legacy alone", "", "nope", "SHACHAR_SERVER_STALE_AFTER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envStaleAfter.canonical, tc.canonical)
			t.Setenv(envStaleAfter.legacy, tc.legacy)
			var stderr bytes.Buffer
			if code := run(context.Background(), []string{"serve"}, io.Discard, &stderr, nil); code != 2 {
				t.Fatalf("serve = %d, want 2 (stderr %q)", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want+": ") {
				t.Fatalf("stderr %q does not name %s", stderr.String(), tc.want)
			}
		})
	}
}

// TestShacharServerBinaryUsesTheLegacyProgramName builds the real
// cmd/shachar-server alias and runs it with no arguments: the usage it prints
// must carry the pre-rebrand name.
func TestShacharServerBinaryUsesTheLegacyProgramName(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "shachar-server")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/shachar-server").CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/shachar-server: %v\n%s", err, out)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(bin)
	cmd.Stderr = &stderr
	_ = cmd.Run()
	if code := cmd.ProcessState.ExitCode(); code != 2 {
		t.Fatalf("shachar-server exited %d, want 2 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "usage: shachar-server") {
		t.Fatalf("stderr %q lacks the shachar-server usage", stderr.String())
	}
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
