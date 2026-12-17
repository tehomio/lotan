package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/scheduler"
	"google.golang.org/protobuf/proto"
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
		stdoutNot string
		envToken  bool // the admin token comes only from $LOTAN_HUB_ADMIN_TOKEN_FILE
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
		{
			name: "status of one drain", argv: []string{"status", "app-7"},
			answer: `{"hubRepoId":"org/app","drains":[` +
				`{"beadId":"app-7","kind":"epic","progress":{"total":5,"closed":2,"workable":1,"blocked":["app-8"]}},` +
				`{"beadId":"app-9","kind":"epic","progress":{"total":1}}]}`,
			method: http.MethodGet, path: "/api/v1/repos/org%2Fapp/drains", stdoutHas: "app-7 [epic] 2/5 closed, 1 workable, 1 blocked", stdoutNot: "app-9",
		},
		{
			name: "admin token from the environment", argv: []string{"list"}, envToken: true,
			answer: `{"hubRepoId":"org/app","drains":[]}`,
			method: http.MethodGet, path: "/api/v1/repos/org%2Fapp/drains", stdoutHas: "no hub drain",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr, calls := fakeDrainAPI(t, http.StatusOK, tc.answer)
			repo, tokenFile := workerDrainRepo(t, addr)
			var stdout, stderr bytes.Buffer
			argv := append([]string{"--repo", repo, "drain"}, tc.argv...)
			if tc.envToken {
				t.Setenv(hubAdminTokenEnv, tokenFile)
			} else {
				argv = append(argv, "--hub-token-file", tokenFile)
			}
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
			if tc.stdoutNot != "" && strings.Contains(stdout.String(), tc.stdoutNot) {
				t.Errorf("stdout = %q, want no %q", stdout.String(), tc.stdoutNot)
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

// workerIdentityRepo is a git repository with committed config committed,
// home-local config local, user-wide [server] table server, origin set to
// remote (when non-empty) and a .beads/config.yaml carrying prefix (when
// non-empty).
func workerIdentityRepo(t *testing.T, committed, local, server, remote, prefix string) config.Config {
	t.Helper()
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.ServerConfigPath(home), []byte("[server]\n"+server), 0o600); err != nil {
		t.Fatal(err)
	}
	root := writeTempRepo(t, committed)
	gitRun := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init", "-q")
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	writeHomeLocal(t, layout, local)
	if remote != "" {
		gitRun("remote", "add", "origin", remote)
	}
	if prefix != "" {
		if err := os.MkdirAll(filepath.Join(root, ".beads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".beads", "config.yaml"), []byte("issue-prefix: \""+prefix+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(root, "")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestWorkerIdentityDescribesTheRepositoryToTheHub(t *testing.T) {
	cases := []struct {
		name, committed, local, server, remote, prefix string
		want                                           *hubpb.RepoTrackerInfo
		wantSlots                                      int32
		wantTags                                       []string
	}{
		{
			name:      "shared tracker",
			committed: "[tracker]\nshape = \"server\"\nserver_host = \"dolt.internal\"\nserver_port = 3307\nserver_database = \"app\"\n[worktree]\nbase_ref = \"origin/main\"\n",
			local:     "[zellij]\nmax_panes = 6\n",
			server:    "enabled = true\nmode = \"worker\"\nworker_tags = [\"gpu\", \"big\"]\n",
			remote:    "git@example.com:org/app.git", prefix: "app",
			want: &hubpb.RepoTrackerInfo{
				DoltHost: "dolt.internal", DoltPort: 3307, DoltDatabase: "app", DoltPrefix: "app",
				GitRemoteUrl: "git@example.com:org/app.git", DefaultBranch: "main",
			},
			wantSlots: 6, wantTags: []string{"gpu", "big"},
		},
		{
			name:      "local tracker, no remote, no prefix",
			committed: "[worktree]\nbase_ref = \"upstream/trunk\"\n",
			local:     "[zellij]\nmax_panes = 2\n",
			want:      &hubpb.RepoTrackerInfo{DefaultBranch: "trunk"},
			wantSlots: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := workerIdentityRepo(t, tc.committed, tc.local, tc.server, tc.remote, tc.prefix)
			req := &hubpb.RegisterRequest{}
			workerIdentity(req, cfg, serverFor(cfg))
			if req.GetMode() != hubclient.ModeWorker {
				t.Errorf("mode = %q, want %q", req.GetMode(), hubclient.ModeWorker)
			}
			if !proto.Equal(req.GetTracker(), tc.want) {
				t.Errorf("tracker = %v, want %v", req.GetTracker(), tc.want)
			}
			caps := req.GetCapabilities()
			if caps.GetMaxSlots() != tc.wantSlots {
				t.Errorf("max slots = %d, want max_panes %d", caps.GetMaxSlots(), tc.wantSlots)
			}
			if !slices.Equal(caps.GetTags(), tc.wantTags) {
				t.Errorf("tags = %v, want %v", caps.GetTags(), tc.wantTags)
			}
		})
	}
}
