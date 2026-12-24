package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// fakeHub serves the hub JSON routes the supervisor reads: the client list
// and per-client state. It records the bearer tokens it saw.
type fakeHub struct {
	srv     *httptest.Server
	mu      sync.Mutex
	clients []*hubpb.ClientInfo
	states  map[string]*hubpb.RepoState
	tokens  []string
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	h := &fakeHub{states: map[string]*hubpb.RepoState{}}
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, m proto.Message) {
		raw, err := protojson.Marshal(m)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}
	mux.HandleFunc("GET /api/v1/clients", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.tokens = append(h.tokens, r.Header.Get("Authorization"))
		write(w, &hubpb.ClientList{Clients: h.clients})
	})
	mux.HandleFunc("GET /api/v1/clients/{id}/state", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		st, ok := h.states[r.PathValue("id")]
		if !ok {
			http.Error(w, `{"error":"not-found"}`, http.StatusNotFound)
			return
		}
		write(w, st)
	})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHub) client() *hubAPIClient {
	return &hubAPIClient{base: h.srv.URL, token: func() string { return "tok" }, http: h.srv.Client()}
}

// registeredRepo makes a repository under the test HOME, registers it in
// ~/.lotan/repos.json, and returns its root and key.
func registeredRepo(t *testing.T, localConfig string) (root, key string) {
	t.Helper()
	root = writeTempRepoLocal(t, "", localConfig)
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repos.Touch(layout, time.Now()); err != nil {
		t.Fatal(err)
	}
	return root, layout.RepoKey
}

func targetRoots(ts []supervisorTarget) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.RepoRoot)
	}
	slices.Sort(out)
	return out
}

func TestSupervisorTargetInRepoScopeIsOnlyThatRepo(t *testing.T) {
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	mine, key := registeredRepo(t, "")
	other, _ := registeredRepo(t, "") // registered, but not this supervisor's repository
	hub := newFakeHub(t)
	hub.clients = []*hubpb.ClientInfo{
		{ClientId: "mine-1", RepoKey: key, Host: "box", RepoRoot: mine, Status: hubpb.ClientStatus_CLIENT_STATUS_LIVE},
		{ClientId: "remote-1", RepoKey: "k2", Host: "elsewhere", RepoRoot: "/r", Status: hubpb.ClientStatus_CLIENT_STATUS_LIVE},
	}
	r := &supervisorTargetResolver{opts: options{repo: mine}, home: home, hub: hub.client(), host: func() string { return "box" }}
	got, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].RepoRoot != mine || !got[0].Local || got[0].ClientID != "mine-1" {
		t.Fatalf("targets = %+v, want only %s joined to client mine-1 (other repo %s and the remote client excluded)", got, mine, other)
	}
}

func TestSupervisorTargetOutsideRepoMergesRegistryAndHub(t *testing.T) {
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	withClient, keyA := registeredRepo(t, "")
	localOnly, _ := registeredRepo(t, "")
	broken, _ := registeredRepo(t, "this is [not toml")
	hub := newFakeHub(t)
	hub.clients = []*hubpb.ClientInfo{
		{ClientId: "a-1", RepoKey: keyA, Host: "box", RepoRoot: withClient, Status: hubpb.ClientStatus_CLIENT_STATUS_LIVE},
		{ClientId: "r-live", RepoKey: "kr", Host: "far", RepoRoot: "/srv/far", Status: hubpb.ClientStatus_CLIENT_STATUS_LIVE},
		{ClientId: "r-stale", RepoKey: "ks", Host: "far", RepoRoot: "/srv/stale", Status: hubpb.ClientStatus_CLIENT_STATUS_STALE},
	}
	var logs []string
	r := &supervisorTargetResolver{
		opts: options{}, home: home, hub: hub.client(), host: func() string { return "box" },
		inRepo: func(options) bool { return false },
		logf:   func(f string, a ...any) { logs = append(logs, strings.TrimSpace(fmt.Sprintf(f, a...))) },
	}
	got, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{withClient, localOnly, "/srv/far"}
	slices.Sort(want)
	if roots := targetRoots(got); !slices.Equal(roots, want) {
		t.Fatalf("target roots = %v, want %v (broken repo skipped, stale client dropped)", roots, want)
	}
	byRoot := map[string]supervisorTarget{}
	for _, tg := range got {
		byRoot[tg.RepoRoot] = tg
	}
	if tg := byRoot[withClient]; !tg.Local || tg.ClientID != "a-1" {
		t.Errorf("local repo with a hub client = %+v, want Local with ClientID a-1", tg)
	}
	if tg := byRoot[localOnly]; !tg.Local || tg.ClientID != "" {
		t.Errorf("local-only repo = %+v, want Local with no ClientID", tg)
	}
	if tg := byRoot["/srv/far"]; tg.Local || tg.ClientID != "r-live" || tg.Host != "far" {
		t.Errorf("remote client = %+v, want a non-Local target for r-live on far", tg)
	}
	if !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, broken) }) {
		t.Errorf("no warning names the skipped broken repo %s; logs = %q", broken, logs)
	}
	if len(hub.tokens) == 0 || hub.tokens[0] != "Bearer tok" {
		t.Errorf("hub saw authorization %q, want the bearer token", hub.tokens)
	}
}

func TestSupervisorTargetDegradesWhenHubIsDown(t *testing.T) {
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	a, _ := registeredRepo(t, "")
	dead := newFakeHub(t)
	client := dead.client()
	dead.srv.Close()
	var logs []string
	r := &supervisorTargetResolver{
		home: home, hub: client, host: func() string { return "box" },
		inRepo: func(options) bool { return false },
		logf:   func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
	}
	for range 2 {
		got, err := r.Resolve(context.Background())
		if err != nil {
			t.Fatalf("Resolve with the hub down: %v", err)
		}
		if len(got) != 1 || got[0].RepoRoot != a || !got[0].Local || got[0].ClientID != "" {
			t.Fatalf("targets = %+v, want the one local repo with no client id", got)
		}
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "hub clients unavailable") {
		t.Errorf("logs = %q, want the outage reported exactly once across passes", logs)
	}
}

func TestSupervisorTargetUserConfigErrorFailsFast(t *testing.T) {
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	if err := os.MkdirAll(home+"/.lotan", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.ServerConfigPath(home), []byte("[supervisor]\nnot valid ["), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &supervisorTargetResolver{home: home, inRepo: func(options) bool { return false }}
	if _, err := r.Resolve(context.Background()); err == nil {
		t.Fatal("Resolve succeeded with a broken user-global config, want an error")
	}
}

// recordingRelay records the calls it receives.
type recordingRelay struct{ calls []string }

func (r *recordingRelay) ClearExhausted(_ context.Context, id, run, _ string) error {
	r.calls = append(r.calls, "clear:"+id+":"+run)
	return nil
}

func (r *recordingRelay) DrainAdd(_ context.Context, id, bead, _ string) error {
	r.calls = append(r.calls, "drain:"+id+":"+bead)
	return nil
}

func (r *recordingRelay) KillPane(_ context.Context, id, run, pane, _ string) error {
	r.calls = append(r.calls, "kill:"+id+":"+run+":"+pane)
	return nil
}

type staticTargets []supervisorTarget

func (s staticTargets) Resolve(context.Context) ([]supervisorTarget, error) { return s, nil }

// localRecorder is the LocalActions of one repository.
type localRecorder struct {
	repo  string
	calls *[]string
}

func (l localRecorder) ClearExhausted(run, _ string) error {
	*l.calls = append(*l.calls, l.repo+":clear:"+run)
	return nil
}

func (l localRecorder) DrainAdd(bead, _ string) error {
	*l.calls = append(*l.calls, l.repo+":drain:"+bead)
	return nil
}

func (l localRecorder) KillPane(_ context.Context, run, pane, _ string) error {
	*l.calls = append(*l.calls, l.repo+":kill:"+run+":"+pane)
	return nil
}

func TestCompositeRelayRoutesByHubClient(t *testing.T) {
	ctx := context.Background()
	hub := &recordingRelay{}
	var local []string
	mk := func(cfg config.Config) supervisorflows.LocalActions {
		return localRecorder{repo: cfg.RepoRoot, calls: &local}
	}
	targets := staticTargets{
		{RepoRoot: "/a", Local: true, ClientID: "a-1", Config: config.Config{RepoRoot: "/a"}},
		{RepoRoot: "/b", Local: true, Config: config.Config{RepoRoot: "/b"}},
	}
	c := &compositeRelay{Hub: hub, Targets: targets, Local: mk}
	for _, call := range []func() error{
		func() error { return c.ClearExhausted(ctx, "a-1", "run-1", "r") },
		func() error { return c.DrainAdd(ctx, "a-1", "bd-1", "r") },
		func() error { return c.KillPane(ctx, "a-1", "run-1", "p1", "r") },
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"clear:a-1:run-1", "drain:a-1:bd-1", "kill:a-1:run-1:p1"}; !slices.Equal(hub.calls, want) {
		t.Errorf("hub calls = %v, want %v", hub.calls, want)
	}
	if len(local) != 0 {
		t.Errorf("a client id with the hub enabled ran locally: %v", local)
	}
}

func TestCompositeRelayRunsLocallyWithoutHubClient(t *testing.T) {
	ctx := context.Background()
	var local []string
	mk := func(cfg config.Config) supervisorflows.LocalActions {
		return localRecorder{repo: cfg.RepoRoot, calls: &local}
	}
	hub := &recordingRelay{}
	one := staticTargets{{RepoRoot: "/a", Local: true, Config: config.Config{RepoRoot: "/a"}}}

	// Hub enabled but no client id: the lone local repository.
	c := &compositeRelay{Hub: hub, Targets: one, Local: mk}
	if err := c.ClearExhausted(ctx, "", "run-1", "r"); err != nil {
		t.Fatal(err)
	}
	// Hub disabled: even a stray client id resolves to the repository that owns it.
	owned := staticTargets{
		{RepoRoot: "/a", Local: true, Config: config.Config{RepoRoot: "/a"}},
		{RepoRoot: "/b", Local: true, ClientID: "b-1", Config: config.Config{RepoRoot: "/b"}},
	}
	c = &compositeRelay{Targets: owned, Local: mk}
	if err := c.DrainAdd(ctx, "b-1", "bd-2", "r"); err != nil {
		t.Fatal(err)
	}
	if err := c.KillPane(ctx, "b-1", "run-3", "p9", "r"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/a:clear:run-1", "/b:drain:bd-2", "/b:kill:run-3:p9"}; !slices.Equal(local, want) {
		t.Errorf("local calls = %v, want %v", local, want)
	}
	if len(hub.calls) != 0 {
		t.Errorf("hub saw calls %v for hub-less repositories", hub.calls)
	}
}

func TestCompositeRelayRefusesAmbiguousLocalTarget(t *testing.T) {
	two := staticTargets{
		{RepoRoot: "/a", Local: true, Config: config.Config{RepoRoot: "/a"}},
		{RepoRoot: "/b", Local: true, Config: config.Config{RepoRoot: "/b"}},
	}
	var local []string
	mk := func(cfg config.Config) supervisorflows.LocalActions {
		return localRecorder{repo: cfg.RepoRoot, calls: &local}
	}
	c := &compositeRelay{Targets: two, Local: mk}
	err := c.ClearExhausted(context.Background(), "", "run-1", "r")
	if !errors.Is(err, supervisorflows.ErrRelayUnsupported) {
		t.Fatalf("err = %v, want ErrRelayUnsupported so the flow degrades to a wake or log", err)
	}
	if len(local) != 0 {
		t.Errorf("acted on a guessed repository: %v", local)
	}
}

func TestCompositeRelayHubRelayCarriesBearerToken(t *testing.T) {
	var auth, path string
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	dir := t.TempDir()
	tokenFile := dir + "/token"
	if err := os.WriteFile(tokenFile, []byte(hubTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hubURLEnv, srv.URL)
	c, err := newCompositeRelay(config.Server{Enabled: true, Address: "127.0.0.1:1", TokenFile: tokenFile}, staticTargets{}, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DrainAdd(context.Background(), "c-1", "bd-1", "r"); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer "+hubTestToken || path != "/api/v1/clients/c-1/drain-add" {
		t.Errorf("hub saw %q on %q, want the bearer token on the drain-add route", auth, path)
	}

	// [server] disabled while LOTAN_HUB still points at the server: the relay
	// must not reach it, and an unrouted action degrades to unsupported.
	before := hits.Load()
	off, err := newCompositeRelay(config.Server{}, staticTargets{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := off.DrainAdd(context.Background(), "c-1", "bd-1", "r"); !errors.Is(err, supervisorflows.ErrRelayUnsupported) {
		t.Errorf("[server] disabled: err = %v, want ErrRelayUnsupported", err)
	}
	if hits.Load() != before {
		t.Error("[server] disabled: the relay still called the hub")
	}
}

func TestCompositeRelayHubRelayActorHeader(t *testing.T) {
	var mu sync.Mutex
	var gotActors []string
	var gotPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotActors = append(gotActors, r.Header.Get(hubserver.HeaderLotanActor))
		gotPaths = append(gotPaths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(hubTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hubURLEnv, srv.URL)
	t.Setenv(config.SupervisorTokenFileEnv, "")
	t.Setenv(hubAdminTokenEnv, "")
	serverCfg := config.Server{Enabled: true, Address: "127.0.0.1:1", TokenFile: tokenFile}

	t.Run("outside supervisor runtime sends no X-Lotan-Actor", func(t *testing.T) {
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "")
		t.Setenv(supervisor.EnvSupervisorID, "sup-relay-1")
		mu.Lock()
		gotActors, gotPaths = nil, nil
		mu.Unlock()

		c, err := newCompositeRelay(serverCfg, staticTargets{}, func(string, ...any) {})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ClearExhausted(context.Background(), "c-1", "r-1", "retry"); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		actors, paths := slices.Clone(gotActors), slices.Clone(gotPaths)
		mu.Unlock()
		if !slices.Equal(actors, []string{""}) || !slices.Equal(paths, []string{"/api/v1/clients/c-1/clear-exhausted"}) {
			t.Fatalf("outside runtime: actors=%q paths=%q, want [\"\"] on clear-exhausted", actors, paths)
		}
	})

	t.Run("inside supervisor runtime sends X-Lotan-Actor on every relay action", func(t *testing.T) {
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
		t.Setenv(supervisor.EnvSupervisorID, "sup-relay-1")
		resetAdminFallbackWarnForTest(t)
		mu.Lock()
		gotActors, gotPaths = nil, nil
		mu.Unlock()

		c, err := newCompositeRelay(serverCfg, staticTargets{}, func(string, ...any) {})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ClearExhausted(context.Background(), "c-1", "r-1", "retry"); err != nil {
			t.Fatal(err)
		}
		if err := c.DrainAdd(context.Background(), "c-1", "bd-1", "drain"); err != nil {
			t.Fatal(err)
		}
		if err := c.KillPane(context.Background(), "c-1", "r-1", "%1", "stuck"); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		actors, paths := slices.Clone(gotActors), slices.Clone(gotPaths)
		mu.Unlock()
		wantActors := []string{"supervisor/sup-relay-1", "supervisor/sup-relay-1", "supervisor/sup-relay-1"}
		wantPaths := []string{
			"/api/v1/clients/c-1/clear-exhausted",
			"/api/v1/clients/c-1/drain-add",
			"/api/v1/clients/c-1/kill-pane",
		}
		if !slices.Equal(actors, wantActors) || !slices.Equal(paths, wantPaths) {
			t.Fatalf("inside runtime: actors=%q paths=%q, want actors=%q paths=%q", actors, paths, wantActors, wantPaths)
		}
	})
}

func TestCompositeRelayRoutesMultipleHublessLocalsByKeyOrRoot(t *testing.T) {
	ctx := context.Background()
	var local []string
	mk := func(cfg config.Config) supervisorflows.LocalActions {
		return localRecorder{repo: cfg.RepoRoot, calls: &local}
	}
	hubless := staticTargets{
		{RepoRoot: "/a", RepoKey: "ka", Local: true, Config: config.Config{RepoRoot: "/a"}},
		{RepoRoot: "/b", RepoKey: "kb", Local: true, Config: config.Config{RepoRoot: "/b"}},
	}
	// Hub disabled, and Hub enabled but down (no client ids): both route by key or root.
	hub := &recordingRelay{}
	for _, c := range []*compositeRelay{{Targets: hubless, Local: mk}, {Hub: hub, Targets: hubless, Local: mk}} {
		if err := c.ClearExhausted(ctx, "kb", "run-1", "r"); err != nil {
			t.Fatal(err)
		}
		if err := c.DrainAdd(ctx, "/a", "bd-1", "r"); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"/b:clear:run-1", "/a:drain:bd-1", "/b:clear:run-1", "/a:drain:bd-1"}
	if !slices.Equal(local, want) {
		t.Errorf("local calls = %v, want %v", local, want)
	}
	if len(hub.calls) != 0 {
		t.Errorf("hub saw calls %v for hub-less repositories", hub.calls)
	}

	// A mix: the Hub-joined repository goes through the Hub under its client
	// id even when named by key; the hub-less one stays local (also for an
	// empty id, the lone hub-less repo); a remote id unknown locally goes to
	// the Hub as given.
	local, hub.calls = nil, nil
	mixed := staticTargets{
		{RepoRoot: "/a", RepoKey: "ka", Local: true, ClientID: "a-1", Config: config.Config{RepoRoot: "/a"}},
		{RepoRoot: "/b", RepoKey: "kb", Local: true, Config: config.Config{RepoRoot: "/b"}},
		{RepoRoot: "/far", RepoKey: "kf", ClientID: "far-1"},
	}
	c := &compositeRelay{Hub: hub, Targets: mixed, Local: mk}
	for _, id := range []string{"ka", "kb", "far-1", ""} {
		if err := c.DrainAdd(ctx, id, "bd-2", "r"); err != nil {
			t.Fatal(err)
		}
	}
	if wantHub := []string{"drain:a-1:bd-2", "drain:far-1:bd-2"}; !slices.Equal(hub.calls, wantHub) {
		t.Errorf("hub calls = %v, want %v", hub.calls, wantHub)
	}
	if wantLocal := []string{"/b:drain:bd-2", "/b:drain:bd-2"}; !slices.Equal(local, wantLocal) { // by key, and "" = the lone hub-less repo
		t.Errorf("local calls = %v, want %v", local, wantLocal)
	}
}

func TestCompositeRelayMapsHubCodesToRelaySentinels(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{RepoRoot: t.TempDir(), StateDir: t.TempDir()}
	// Local is nil: the production local actions run against the temp StateDir.
	c := &compositeRelay{Targets: staticTargets{{RepoRoot: cfg.RepoRoot, RepoKey: "k", Local: true, Config: cfg}}}
	err := c.ClearExhausted(ctx, "", "run-1", "r")
	if !errors.Is(err, supervisorflows.ErrRelayNotFound) {
		t.Errorf("unknown run: err = %v, want ErrRelayNotFound", err)
	}
	if errors.Is(err, supervisorflows.ErrRelayRefused) || errors.Is(err, supervisorflows.ErrRelayUnsupported) {
		t.Errorf("unknown run: err = %v, must map to ErrRelayNotFound only", err)
	}
	// An id naming no repository, with no Hub, degrades to ErrRelayUnsupported.
	if err := c.ClearExhausted(ctx, "nope", "run-1", "r"); !errors.Is(err, supervisorflows.ErrRelayUnsupported) {
		t.Errorf("unrouted id: err = %v, want ErrRelayUnsupported", err)
	}
}

// Under strict worker auth [server] token_file holds a per-worker token the
// hub's admin APIs refuse, so the supervisor's hub client authenticates with
// the admin token: $LOTAN_HUB_ADMIN_TOKEN_FILE, else [server]
// admin_token_file, else token_file.
func TestHubAPIClientPrefersTheHubAdminToken(t *testing.T) {
	const (
		workerToken = "worker-worker-worker-worker-worker-0001"
		envToken    = "admin-env-admin-env-admin-env-admin-0002"
		cfgToken    = "admin-cfg-admin-cfg-admin-cfg-admin-0003"
	)
	dir := t.TempDir()
	write := func(name, tok string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	workerFile, envFile, cfgFile := write("worker", workerToken), write("env", envToken), write("cfg", cfgToken)
	cases := []struct {
		name, env, adminFile, want string
	}{
		{name: "environment beats config and token_file", env: envFile, adminFile: cfgFile, want: envToken},
		{name: "admin_token_file beats token_file", adminFile: cfgFile, want: cfgToken},
		{name: "blank environment is unset", env: "  ", adminFile: cfgFile, want: cfgToken},
		{name: "neither set falls back to token_file", want: workerToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := newFakeHub(t)
			t.Setenv(hubURLEnv, hub.srv.URL)
			t.Setenv(hubAdminTokenEnv, tc.env)
			server := config.Server{Enabled: true, Address: "127.0.0.1:1", TokenFile: workerFile, AdminTokenFile: tc.adminFile}
			c, err := newHubAPIClient(server, func(string, ...any) {}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Clients(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(hub.tokens) != 1 || hub.tokens[0] != "Bearer "+tc.want {
				t.Errorf("hub saw %q, want bearer %q", hub.tokens, tc.want)
			}
		})
	}
}

func TestHubAPIClientReadsClientsWithConfiguredToken(t *testing.T) {
	hub := newFakeHub(t)
	hub.clients = []*hubpb.ClientInfo{{ClientId: "c-1", Status: hubpb.ClientStatus_CLIENT_STATUS_LIVE}}
	tokenFile := t.TempDir() + "/token"
	if err := os.WriteFile(tokenFile, []byte(hubTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hubURLEnv, hub.srv.URL)
	c, err := newHubAPIClient(config.Server{Enabled: true, Address: "127.0.0.1:1", TokenFile: tokenFile}, func(string, ...any) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	list, err := c.Clients(context.Background())
	if err != nil || len(list.GetClients()) != 1 || list.GetClients()[0].GetClientId() != "c-1" {
		t.Fatalf("Clients() = %v, %v, want client c-1", list, err)
	}
	if len(hub.tokens) != 1 || hub.tokens[0] != "Bearer "+hubTestToken {
		t.Errorf("hub saw %q, want the configured bearer token", hub.tokens)
	}
	if off, err := newHubAPIClient(config.Server{}, nil, nil); err != nil || off != nil {
		t.Errorf("[server] disabled: client = %v, err = %v, want nil", off, err)
	}
}

// A read the hub refuses the runtime's token, through either hub client, is
// one hub-read-denied finding per repository and route: per-bead denials
// merge, and a list refused for a named hub_repo_id keeps that repository.
func TestRuntimeDeniedHubReadsAreOneFindingPerRoute(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"forbidden","message":"token does not cover this repository"}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv(hubURLEnv, srv.URL)
	tokenFile := filepath.Join(home, "token")
	if err := os.WriteFile(tokenFile, []byte(hubTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	c, err := newHubAPIClientFor(config.Server{Enabled: true, Address: "127.0.0.1:1", TokenFile: tokenFile}, true, "", nil, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, path := range []string{"/api/v1/leases?hub_repo_id=org%2Fb&state=all", "/api/v1/leases?hub_repo_id=org%2Fb"} {
		if err := c.getProto(ctx, path, &hubpb.ClientList{}); err == nil {
			t.Fatalf("getProto %s succeeded against a 403", path)
		}
	}
	for _, bead := range []string{"b-1", "b-2"} {
		if _, err := c.call(ctx, serverAction{method: http.MethodGet, path: "/api/v1/repos/org%2Fb/beads/" + bead}); err == nil {
			t.Fatalf("call bead %s succeeded against a 403", bead)
		}
	}
	recs, err := supervisorrun.NewEscalationStore(supervisorrun.NewStore(home), nil).List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range recs {
		if r.Kind == deniedReadKind {
			got[r.Target] = r.Repo
		}
	}
	want := map[string]string{
		"GET /api/v1/leases?hub_repo_id=org%2Fb": "org/b",
		"GET /api/v1/repos/org%2Fb/beads/{id}":   "org/b",
	}
	if len(got) != len(want) || got["GET /api/v1/leases?hub_repo_id=org%2Fb"] != "org/b" || got["GET /api/v1/repos/org%2Fb/beads/{id}"] != "org/b" {
		t.Errorf("hub-read-denied findings (target -> repo) = %v, want %v\nstderr: %s", got, want, stderr.String())
	}
}
