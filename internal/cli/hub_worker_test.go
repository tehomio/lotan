package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/scheduler"
)

func TestLoopHubWorkerModeRefusesToStartWithoutAHubOrSharedTracker(t *testing.T) {
	cases := []struct {
		name, server, flag, want string
	}{
		{name: "server disabled", server: "enabled = false\n", flag: "worker", want: "enabled = true"},
		{name: "local tracker", server: "enabled = true\naddress = \"127.0.0.1:1\"\n", flag: "worker", want: "shared tracker"},
		{name: "config mode, local tracker", server: "enabled = true\naddress = \"127.0.0.1:1\"\nmode = \"worker\"\n", want: "shared tracker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := hubTestConfigWith(t, tc.server)
			conducted := false
			stubConductorRun(t, func(conductor.Seams) { conducted = true })
			argv := []string{"--repo", cfg.RepoRoot, "loop", "--max-ticks", "1", "--no-reload"}
			if tc.flag != "" {
				argv = append(argv, "--hub-mode", tc.flag)
			}
			var stdout, stderr bytes.Buffer
			code := run(argv, &stdout, &stderr)
			if code == exitOK || conducted {
				t.Fatalf("exit %d, conducted %v; want a refusal before any tick (stderr=%s)", code, conducted, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("stderr = %q, want it to name %q", stderr.String(), tc.want)
			}
		})
	}
}

func TestTickRefusesInAHubWorkerRepository(t *testing.T) {
	cfg := hubTestConfigWith(t, "enabled = true\naddress = \"127.0.0.1:1\"\nmode = \"worker\"\n")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--repo", cfg.RepoRoot, "tick"}, &stdout, &stderr); code == exitOK || !strings.Contains(stderr.String(), "hub worker") {
		t.Fatalf("exit %d stderr=%q; want a hub-worker refusal", code, stderr.String())
	}
}

// hubDrainCall is one request the fake drain API received.
type hubDrainCall struct {
	method, path, auth, body string
}

// fakeDrainAPI serves the hub's drain API, recording every call and
// answering status with body.
func fakeDrainAPI(t *testing.T, status int, body string) (string, func() []hubDrainCall) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []hubDrainCall
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, hubDrainCall{method: r.Method, path: r.URL.EscapedPath(), auth: r.Header.Get("Authorization"), body: string(b)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), func() []hubDrainCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]hubDrainCall(nil), calls...)
	}
}

// workerDrainRepo is a worker-mode repository whose [server] address is
// address and whose hub repository id is org/app, with an admin token file.
func workerDrainRepo(t *testing.T, address string) (repo, tokenFile string) {
	t.Helper()
	cfg := hubTestConfigWith(t, "enabled = true\naddress = \""+address+"\"\nmode = \"worker\"\n")
	if err := hubclient.SaveHubRepoID(cfg.StateDir, "org/app"); err != nil {
		t.Fatal(err)
	}
	tokenFile = filepath.Join(t.TempDir(), "admin.token")
	if err := os.WriteFile(tokenFile, []byte(hubTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg.RepoRoot, tokenFile
}

func TestDrainInWorkerModeCallsTheHubDrainAPI(t *testing.T) {
	cases := []struct {
		name      string
		argv      []string
		answer    string
		method    string
		path      string
		body      map[string]any
		stdoutHas string
	}{
		{
			name: "add", argv: []string{"add", "app-7", "--max-priority", "2", "--note", "ship it"},
			answer: `{"hubRepoId":"org/app","beadId":"app-7","kind":"epic"}`,
			method: http.MethodPost, path: "/api/v1/repos/org%2Fapp/drains",
			body: map[string]any{"beadId": "app-7", "maxPriority": float64(2), "note": "ship it"}, stdoutHas: "app-7",
		},
		{
			name: "list", argv: []string{"list"},
			answer: `{"hubRepoId":"org/app","drains":[{"beadId":"app-7","kind":"epic","note":"ship it"}]}`,
			method: http.MethodGet, path: "/api/v1/repos/org%2Fapp/drains", stdoutHas: "app-7 [epic]",
		},
		{
			name: "remove", argv: []string{"remove", "app-7"}, answer: `{}`,
			method: http.MethodDelete, path: "/api/v1/repos/org%2Fapp/drains/app-7", stdoutHas: "removed",
		},
		{
			name: "allow", argv: []string{"allow", "app-9", "--note", "ok"}, answer: `{}`,
			method: http.MethodPost, path: "/api/v1/repos/org%2Fapp/drains/app-9/allow",
			body: map[string]any{"note": "ok"}, stdoutHas: "allowed app-9",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr, calls := fakeDrainAPI(t, http.StatusOK, tc.answer)
			repo, tokenFile := workerDrainRepo(t, addr)
			var stdout, stderr bytes.Buffer
			argv := append([]string{"--repo", repo, "drain"}, append(tc.argv, "--hub-token-file", tokenFile)...)
			if code := run(argv, &stdout, &stderr); code != exitOK {
				t.Fatalf("exit %d stderr=%s", code, stderr.String())
			}
			got := calls()
			if len(got) != 1 || got[0].method != tc.method || got[0].path != tc.path {
				t.Fatalf("calls = %+v, want one %s %s", got, tc.method, tc.path)
			}
			if got[0].auth != "Bearer "+hubTestToken {
				t.Errorf("authorization = %q, want the admin bearer token", got[0].auth)
			}
			if tc.body != nil {
				var decoded map[string]any
				if err := json.Unmarshal([]byte(got[0].body), &decoded); err != nil {
					t.Fatalf("body %q: %v", got[0].body, err)
				}
				if !reflect.DeepEqual(decoded, tc.body) {
					t.Errorf("body = %v, want %v", decoded, tc.body)
				}
			}
			if !strings.Contains(stdout.String(), tc.stdoutHas) {
				t.Errorf("stdout = %q, want %q", stdout.String(), tc.stdoutHas)
			}
		})
	}
}

func TestDrainInWorkerModeExplainsAForbiddenToken(t *testing.T) {
	addr, _ := fakeDrainAPI(t, http.StatusForbidden, `{"error":"forbidden","message":"worker tokens cannot use the HTTP API"}`)
	repo, tokenFile := workerDrainRepo(t, addr)
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", repo, "drain", "list", "--hub-token-file", tokenFile}, &stdout, &stderr)
	if code == exitOK {
		t.Fatalf("exit %d on HTTP 403; want non-zero", code)
	}
	for _, want := range []string{"403", "admin token", "--hub-token-file", hubAdminTokenEnv} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, want it to mention %q", stderr.String(), want)
		}
	}
}

func TestWorkerConductorWakesForALease(t *testing.T) {
	hw := scheduler.NewHubWorker()
	seams := conductor.Seams{}
	applyHubWorker(&seams, hw)
	go func() {
		time.Sleep(50 * time.Millisecond)
		hw.Lease(&hubpb.DispatchLease{LeaseId: "lease-1", BeadId: "app-1"})
	}()
	began := time.Now()
	seams.Sleep(30)
	if d := time.Since(began); d > 5*time.Second {
		t.Fatalf("the cadence slept %s through an arriving lease", d)
	}
}
