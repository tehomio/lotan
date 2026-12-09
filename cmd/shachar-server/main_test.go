package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/tehomio/lotan/internal/hubpb"
)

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
		if !strings.Contains(stderr.String(), "usage: shachar-server") {
			t.Errorf("run(%q) stderr %q lacks the usage", args, stderr.String())
		}
	}
}

func TestServeAnswersHTTPAndGRPCOnOnePort(t *testing.T) {
	t.Setenv(envListen, "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	addrc := make(chan net.Addr, 1)
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, []string{"serve"}, io.Discard, io.Discard, func(a net.Addr) { addrc <- a })
	}()
	var addr string
	select {
	case a := <-addrc:
		addr = a.String()
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not start listening")
	}

	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz = %d", resp.StatusCode)
	}
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	reg, err := hubpb.NewHubServiceClient(cc).Register(ctx, &hubpb.RegisterRequest{RepoKey: "tevel", Host: "h", ClientVersion: "dev"})
	if err != nil || reg.GetServerVersion() != "dev" {
		t.Fatalf("Register = %v, %v; want server version dev", reg, err)
	}

	cancel()
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("serve exited %d after cancel, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop after cancel")
	}
}

// startServe runs `serve args...` on a free loopback port until the test ends
// and returns its address.
func startServe(t *testing.T, args ...string) string {
	t.Helper()
	t.Setenv(envListen, "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	addrc := make(chan net.Addr, 1)
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, append([]string{"serve"}, args...), io.Discard, io.Discard, func(a net.Addr) { addrc <- a })
	}()
	t.Cleanup(func() {
		cancel()
		<-exit
	})
	select {
	case a := <-addrc:
		return a.String()
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not start listening")
		return ""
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
	addr := startServe(t)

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
	addr := startServe(t, "--ui-dir", dir)

	if code, body := get(t, "http://"+addr+"/"); code != http.StatusOK || body != "custom ui" {
		t.Fatalf("GET / = %d %q, want the --ui-dir index.html", code, body)
	}
}
