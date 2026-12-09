package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
)

// lockedBuffer is a bytes.Buffer safe for concurrent writers.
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

// hubTestConfig loads a temp repository's config with a private HOME whose
// user-wide [server] address is address, and the real hub client wired in.
func hubTestConfig(t *testing.T, address string) config.Config {
	t.Helper()
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir()) // no shachar-server to auto-start
	if err := os.MkdirAll(filepath.Join(home, ".shachar"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.ServerConfigPath(home), []byte("[server]\naddress = \""+address+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(writeTempRepo(t, fleetSchedulerTOML), "")
	if err != nil {
		t.Fatal(err)
	}
	prev := hubClientFor
	hubClientFor = startHubClient
	t.Cleanup(func() { hubClientFor = prev })
	return cfg
}

func unusedLoopback(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 10s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestConductorHubClientIsBestEffortWhenTheHubIsUnreachable(t *testing.T) {
	cfg := hubTestConfig(t, unusedLoopback(t))
	var warnings lockedBuffer
	conducted := 0
	seams := conductor.Seams{OnConduct: func() { conducted++ }}
	stop := applyHubRole(&seams, cfg, func(m string) { _, _ = warnings.Write([]byte(m + "\n")) })

	seams.OnConduct()
	if conducted != 1 {
		t.Fatalf("the composed OnConduct ran the earlier hook %d times", conducted)
	}
	waitUntil(t, "the unreachable warning", func() bool { return strings.Contains(warnings.String(), "unreachable") })
	time.Sleep(300 * time.Millisecond) // several more retries
	began := time.Now()
	stop()
	if d := time.Since(began); d > hubStopWait+time.Second {
		t.Fatalf("stopping the hub client took %s", d)
	}
	lines := strings.Split(strings.TrimSpace(warnings.String()), "\n")
	var unreachable int
	for _, l := range lines {
		if strings.Contains(l, "unreachable") {
			unreachable++
		}
		if !strings.HasPrefix(l, "shachar: hub: ") {
			t.Errorf("warning without the hub prefix: %q", l)
		}
	}
	if unreachable != 1 {
		t.Fatalf("warnings = %q, want the unreachable warning exactly once", lines)
	}
}

func TestConductorRegistersWithTheHub(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { _ = hubserver.New(hubserver.Options{ServerVersion: "dev"}).Serve(ctx, l); close(served) }()
	t.Cleanup(func() { cancel(); <-served })
	cfg := hubTestConfig(t, l.Addr().String())
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		t.Fatal(err)
	}

	seams := conductor.Seams{}
	stop := applyHubRole(&seams, cfg, func(string) {})
	defer stop()
	seams.OnConduct()
	var list hubpb.ClientList
	waitUntil(t, "a registration with a pushed state", func() bool {
		resp, err := http.Get("http://" + l.Addr().String() + "/api/v1/clients")
		if err != nil {
			return false
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if protojson.Unmarshal(b, &list) != nil || len(list.GetClients()) != 1 {
			return false
		}
		st, err := http.Get("http://" + l.Addr().String() + "/api/v1/clients/" + list.GetClients()[0].GetClientId() + "/state")
		if err != nil {
			return false
		}
		_ = st.Body.Close()
		return st.StatusCode == http.StatusOK
	})
	if c := list.GetClients()[0]; c.GetRepoKey() != layout.RepoKey || c.GetRepoRoot() != cfg.RepoRoot {
		t.Fatalf("registered %v, want repo key %s", c, layout.RepoKey)
	}
}

// TestLoopConductorStartsTheHubClient pins the wiring: the loop's conductor
// starts the hub client from OnConduct and stops it when the run returns.
func TestLoopConductorStartsTheHubClient(t *testing.T) {
	prevRole, prevClient := hubRoleFor, hubClientFor
	t.Cleanup(func() { hubRoleFor, hubClientFor = prevRole, prevClient })
	hubRoleFor = applyHubRole
	started, stopped := 0, 0
	hubClientFor = func(config.Config, func(string)) func() {
		started++
		return func() { stopped++ }
	}
	stubConductorRun(t, func(s conductor.Seams) {
		if s.OnConduct == nil {
			t.Fatal("the conductor has no OnConduct hook")
		}
		s.OnConduct()
	})
	code, _, stderr := runServeWith(t, usageToml(t, true))
	if code != exitOK {
		t.Fatalf("exit %d stderr=%s", code, stderr)
	}
	if started != 1 || stopped != 1 {
		t.Fatalf("hub client started %d, stopped %d times; want 1 and 1", started, stopped)
	}
}
