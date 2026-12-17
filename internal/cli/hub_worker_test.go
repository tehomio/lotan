package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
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

// hubDrainCall is one request the hub's drain API received.
type hubDrainCall struct {
	method, path, auth string
}

// realDrainHub serves the real lotan-server HTTP API (admin token
// hubTestToken) over a fresh hub store holding repository org/app, whose
// tracker is tracker. It returns the hub's address, its store and the
// requests it received.
func realDrainHub(t *testing.T, tracker *beads.Fake) (string, hubstore.Store, func() []hubDrainCall) {
	t.Helper()
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", DoltHost: "dolt", DoltPort: 3306, DoltDatabase: "app"}); err != nil {
		t.Fatal(err)
	}
	hub := hubserver.New(hubserver.Options{
		ServerVersion: "dev", AuthToken: hubTestToken, Store: st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
	})
	var (
		mu    sync.Mutex
		calls []hubDrainCall
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, hubDrainCall{method: r.Method, path: r.URL.EscapedPath(), auth: r.Header.Get("Authorization")})
		mu.Unlock()
		hub.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), st, func() []hubDrainCall {
		mu.Lock()
		defer mu.Unlock()
		out := append([]hubDrainCall(nil), calls...)
		calls = nil
		return out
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

func TestDrainInWorkerModeManagesTheHubsDrains(t *testing.T) {
	tracker := beads.NewFake()
	tracker.Records["app-7"] = beads.Bead("app-7", "ship", beads.WithField("issue_type", "epic"))
	tracker.ChildrenByParent["app-7"] = []beads.Record{beads.Bead("app-8", "part"), beads.Bead("app-9", "gated")}
	addr, st, calls := realDrainHub(t, tracker)
	repo, tokenFile := workerDrainRepo(t, addr)
	steps := []struct {
		name      string
		argv      []string
		envToken  bool // the admin token comes only from $LOTAN_HUB_ADMIN_TOKEN_FILE
		method    string
		path      string
		stdoutHas string
		stderrHas string
	}{
		{
			name: "add", argv: []string{"add", "app-7", "--max-priority", "2", "--note", "ship it"},
			method: http.MethodPost, path: "/api/v1/repos/org%2Fapp/drains", stdoutHas: "added hub drain app-7",
		},
		{
			name: "add if absent", argv: []string{"add", "app-7", "--if-absent"},
			method: http.MethodPost, path: "/api/v1/repos/org%2Fapp/drains", stdoutHas: "skipped hub drain app-7",
		},
		{
			name: "list", argv: []string{"list"},
			method: http.MethodGet, path: "/api/v1/repos/org%2Fapp/drains", stdoutHas: "app-7 [epic] ceiling P2 ship it",
		},
		{
			name: "status", argv: []string{"status", "app-7"},
			method: http.MethodGet, path: "/api/v1/repos/org%2Fapp/drains", stdoutHas: "app-7 [epic] 0/2 closed",
		},
		{
			name: "allow", argv: []string{"allow", "app-9", "--note", "ok"},
			method: http.MethodPost, path: "/api/v1/repos/org%2Fapp/drains/app-9/allow", stdoutHas: "allowed app-9",
		},
		{
			name: "remove", argv: []string{"remove", "app-7", "--note", "done"},
			method: http.MethodDelete, path: "/api/v1/repos/org%2Fapp/drains/app-7", stdoutHas: "removed hub drain app-7",
			stderrHas: "--note is not recorded",
		},
		{
			name: "admin token from the environment", argv: []string{"list"}, envToken: true,
			method: http.MethodGet, path: "/api/v1/repos/org%2Fapp/drains", stdoutHas: "no hub drain",
		},
	}
	for _, step := range steps {
		var stdout, stderr bytes.Buffer
		argv := append([]string{"--repo", repo, "drain"}, step.argv...)
		if step.envToken {
			t.Setenv(hubAdminTokenEnv, tokenFile)
		} else {
			argv = append(argv, "--hub-token-file", tokenFile)
		}
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("%s: exit %d stderr=%s", step.name, code, stderr.String())
		}
		got := calls()
		if len(got) != 1 || got[0].method != step.method || got[0].path != step.path {
			t.Fatalf("%s: calls = %+v, want one %s %s", step.name, got, step.method, step.path)
		}
		if got[0].auth != "Bearer "+hubTestToken {
			t.Errorf("%s: authorization = %q, want the admin bearer token", step.name, got[0].auth)
		}
		if !strings.Contains(stdout.String(), step.stdoutHas) {
			t.Errorf("%s: stdout = %q, want %q", step.name, stdout.String(), step.stdoutHas)
		}
		if step.stderrHas != "" && !strings.Contains(stderr.String(), step.stderrHas) {
			t.Errorf("%s: stderr = %q, want %q", step.name, stderr.String(), step.stderrHas)
		}
		if step.name == "allow" {
			drained, err := st.ListDrains(context.Background(), "org/app")
			if err != nil || len(drained) != 1 || !slices.Equal(drained[0].Allowed, []string{"app-9"}) {
				t.Fatalf("hub drains after allow = %+v (%v), want app-7 allowing app-9", drained, err)
			}
		}
	}
}

func TestDrainAddInWorkerModeReportsAHubSkipAsJSON(t *testing.T) {
	addr, st, _ := realDrainHub(t, beads.NewFake())
	if err := st.PutDrain(context.Background(), hubstore.Drain{HubRepoID: "org/app", BeadID: "app-1", Kind: "bead", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	repo, tokenFile := workerDrainRepo(t, addr)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--repo", repo, "--json", "drain", "add", "app-1", "--if-absent", "--hub-token-file", tokenFile}, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit %d stderr=%s", code, stderr.String())
	}
	var doc struct {
		Skipped bool   `json:"skipped"`
		BeadID  string `json:"bead_id"`
		Drains  struct {
			Drains []struct {
				BeadID string `json:"beadId"`
			} `json:"drains"`
		} `json:"drains"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
	if !doc.Skipped || doc.BeadID != "app-1" || len(doc.Drains.Drains) != 1 || doc.Drains.Drains[0].BeadID != "app-1" {
		t.Errorf("skip document = %+v, want app-1 skipped with the hub's drain list", doc)
	}
}

func TestDrainInWorkerModeExplainsAForbiddenToken(t *testing.T) {
	addr, st, _ := realDrainHub(t, beads.NewFake())
	workerToken, _, err := hubserver.MintToken(context.Background(), st, "w1", hubserver.RoleWorker, []string{"org/app"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := workerDrainRepo(t, addr)
	tokenFile := filepath.Join(t.TempDir(), "worker.token")
	if err := os.WriteFile(tokenFile, []byte(workerToken), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", repo, "drain", "list", "--hub-token-file", tokenFile}, &stdout, &stderr)
	if code == exitOK {
		t.Fatalf("exit %d with a worker token; want non-zero", code)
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
