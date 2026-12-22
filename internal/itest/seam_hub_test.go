//go:build integration

package itest_test

// Seam 2: Hub <-> worker-mode strict-auth dispatch, leases, drain proxy, UI
// API projection, server-hosted supervisor flows, two-phase epic closeout,
// release-train gate and branch sync, escaped-defect ingest, soak rollback and
// circuit breakers (IT-HUB-01..11, IT-HUB-15). Every scenario runs the
// compiled lotan-server over a real SQLite hub store and compiled lotan loops,
// stubbing only the external edges: the shared Dolt tracker the hub dispatches
// from (DoltServer, seam_hub_dolt_test.go), bd, hc, GitHub and the worker's
// agent.

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
)

// hubRepoName is the owner/repo every scenario repository advertises, and
// so its canonical hub_repo_id.
const hubRepoName = "org/app"

// hubWait bounds one observable hub transition (a registration, a lease, a
// relayed reply). A -race build of lotan, lotan-server and the shims is
// several times slower than a plain one.
const hubWait = 10 * time.Second

// hubCall sends one HTTP request to s with token as the bearer (none when
// empty) and body (nil for none; a proto.Message is sent as protojson) and
// returns the status and response body.
func hubCall(t testing.TB, s *Server, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case proto.Message:
		data, err := protojson.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, s.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: hubWait}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return resp.StatusCode, out
}

// hubGet is an admin GET that must answer 200, decoded into m.
func hubGet(t testing.TB, s *Server, path string, m proto.Message) {
	t.Helper()
	code, body := hubCall(t, s, http.MethodGet, path, s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s, want 200", path, code, body)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, m); err != nil {
		t.Fatalf("GET %s: decode %s: %v", path, body, err)
	}
}

// hubRepoPath is the escaped /api/v1/repos/{repoId} path of hubRepoName.
var hubRepoPath = "/api/v1/repos/" + strings.ReplaceAll(hubRepoName, "/", "%2F")

// mintWorkerToken mints a worker token for repos through the admin API and
// returns its secret.
func mintWorkerToken(t testing.TB, s *Server, name string, repos ...string) string {
	t.Helper()
	code, body := hubCall(t, s, http.MethodPost, "/api/v1/tokens", s.Token, &hubpb.MintTokenRequest{Name: name, Repos: repos})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("POST /api/v1/tokens = %d %s", code, body)
	}
	var minted struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &minted); err != nil || minted.Name != name || len(minted.Token) != 64 {
		t.Fatalf("mint response %s (%v): want %s with a 64-hex secret", body, err, name)
	}
	return minted.Token
}

// hubLoop configures the scenario repository for a lotan loop that reports
// to a hub, and starts loops in it.
type hubLoop struct {
	e *Env
	// Address is the [server] address; TokenFile holds the bearer the loop
	// sends.
	Address, TokenFile string
	// Worker sets [server] mode = "worker" and a server-shape tracker at
	// Dolt (required when Worker).
	Worker bool
	Dolt   *DoltServer
	// AdminTokenFile, when set, is [server] admin_token_file.
	AdminTokenFile string
	// Multiplexer is the [multiplexer] backend; empty means headless.
	Multiplexer string
	// WorkerCommand is the [worker] command argv; empty leaves it unset.
	WorkerCommand []string
	// MaxPanes is [zellij] max_panes; zero leaves the default.
	MaxPanes int
	// Interval is start's --interval; empty means one second.
	Interval string
}

// configure writes the user-wide config, the committed tracker identity of
// a worker and a remote naming hubRepoName.
func (h hubLoop) configure() {
	e := h.e
	e.t.Helper()
	h.writeConfig(true)
	if h.Multiplexer == "" {
		// Registered before any loop starts, so it runs after they stopped.
		e.t.Cleanup(func() { killHeadlessPanes(e) })
	}
	if err := os.Chmod(filepath.Join(e.Home, ".lotan"), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if h.Worker {
		writeFile(e.t, filepath.Join(e.Repo, ".agents", "lotan.toml"), fmt.Sprintf(
			"[tracker]\nshape = \"server\"\nserver_host = \"127.0.0.1\"\nserver_port = %d\nserver_database = \"app\"\n", h.Dolt.Port), 0o644)
		e.Git("add", ".agents/lotan.toml")
		e.Git("commit", "--quiet", "-m", "shared tracker")
		e.Git("push", "--quiet", "origin", "main")
	}
	// origin is a local bare path, which names no owner/repo; RepoName falls
	// back to the next remote.
	e.Git("remote", "add", "hub", "git@example.com:"+hubRepoName+".git")
}

// writeConfig writes the user-wide config, with [server] enabled or not.
func (h hubLoop) writeConfig(enabled bool) {
	e := h.e
	e.t.Helper()
	var cfg strings.Builder
	mux := h.Multiplexer
	if mux == "" {
		mux = "headless"
	}
	fmt.Fprintf(&cfg, "[multiplexer]\nbackend = %q\n\n", mux)
	if h.MaxPanes > 0 {
		fmt.Fprintf(&cfg, "[zellij]\nmax_panes = %d\n\n", h.MaxPanes)
	}
	fmt.Fprintf(&cfg, "[server]\nenabled = %t\naddress = %q\ntoken_file = %q\n", enabled, h.Address, h.TokenFile)
	if h.Worker {
		cfg.WriteString("mode = \"worker\"\n")
	}
	if h.AdminTokenFile != "" {
		fmt.Fprintf(&cfg, "admin_token_file = %q\n", h.AdminTokenFile)
	}
	if len(h.WorkerCommand) > 0 {
		quoted := make([]string, len(h.WorkerCommand))
		for i, a := range h.WorkerCommand {
			quoted[i] = strconv.Quote(a)
		}
		fmt.Fprintf(&cfg, "\n[worker]\ncommand = [%s]\n", strings.Join(quoted, ", "))
	}
	writeFile(e.t, filepath.Join(e.Home, ".lotan", "config.toml"), cfg.String(), 0o600)
}

// killHeadlessPanes SIGKILLs the process group of every pane a headless
// loop under e's HOME still records: a pane runs in its own session, out of
// reach of the loop's process group, and a scenario that failed half-way
// must not leak its agents.
func killHeadlessPanes(e *Env) {
	states, _ := filepath.Glob(filepath.Join(e.Home, ".lotan", "repos", "*", "state", "headless", "panes.json"))
	for _, path := range states {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var st struct {
			Panes []struct {
				PID int `json:"pid"`
			} `json:"panes"`
		}
		if json.Unmarshal(b, &st) != nil {
			continue
		}
		for _, p := range st.Panes {
			if p.PID > 1 {
				_ = killGroup(p.PID, syscall.SIGKILL)
			}
		}
	}
}

// start starts `lotan loop` in the repository, ticking every Interval.
func (h hubLoop) start(name string, extra ...string) *Proc {
	h.e.t.Helper()
	argv := append([]string{bins.Lotan, "loop", "--no-reload", "--interval", cmp.Or(h.Interval, "1")}, extra...)
	return h.e.Start(name, h.e.Repo, argv...)
}

// waitClient waits until a live client match accepts has pushed its state,
// and returns it.
func waitClient(t testing.TB, s *Server, desc string, match func(*hubpb.ClientInfo) bool) *hubpb.ClientInfo {
	t.Helper()
	var found *hubpb.ClientInfo
	WaitFor(t, hubWait, desc, func() bool {
		var list hubpb.ClientList
		hubGet(t, s, "/api/v1/clients", &list)
		for _, c := range list.GetClients() {
			if c.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE || !match(c) {
				continue
			}
			if code, _ := hubCall(t, s, http.MethodGet, "/api/v1/clients/"+c.GetClientId()+"/state", s.Token, nil); code == http.StatusOK {
				found = c
				return true
			}
		}
		return false
	})
	return found
}

// grpcCall dials s's gRPC service with token as the bearer and runs fn.
func grpcCall(t testing.TB, s *Server, token string, fn func(context.Context, hubpb.HubServiceClient) error) error {
	t.Helper()
	cc, err := grpc.NewClient(s.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), hubWait)
	defer cancel()
	if token != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return fn(ctx, hubpb.NewHubServiceClient(cc))
}

// TestITHubStrictAuthSeparatesWorkerAndAdminTokens: under
// --strict-worker-auth a minted worker token registers and connects a real
// worker-mode loop over gRPC yet is refused 403 on every admin HTTP route,
// while the admin token passes those routes and is refused as a worker
// credential.
func TestITHubStrictAuthSeparatesWorkerAndAdminTokens(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-01",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/web/spec.md#Persistent hub store and per-worker credential RBAC",
			"openspec/specs/lotan/configuration/spec.md#Local-only `[server]` worker-mode configuration",
		},
		RegressionBead: "lotan-sf8w",
	})
	e := NewEnv(t)
	e.InstallShim("bd", &BdState{Actor: "itest"})
	dolt := StartDolt(t)
	s := e.StartServer("--strict-worker-auth")

	workerToken := mintWorkerToken(t, s, "w1", hubRepoName)
	code, body := hubCall(t, s, http.MethodGet, "/api/v1/tokens", s.Token, nil)
	var tokens hubpb.HubTokenList
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &tokens); err != nil || code != http.StatusOK ||
		len(tokens.GetTokens()) != 1 || tokens.GetTokens()[0].GetName() != "w1" {
		t.Fatalf("GET /api/v1/tokens = %d %s (%v), want the one minted worker token", code, body, err)
	}
	if bytes.Contains(body, []byte(workerToken)) {
		t.Fatal("GET /api/v1/tokens echoes the raw worker secret")
	}

	tokenFile := filepath.Join(e.Root, "worker.token")
	writeFile(t, tokenFile, workerToken+"\n", 0o600)
	loop := hubLoop{e: e, Address: s.Addr, TokenFile: tokenFile, Worker: true, Dolt: dolt}
	loop.configure()
	loop.start("lotan loop (worker)")
	worker := waitClient(t, s, "the worker-token loop to register and connect", func(c *hubpb.ClientInfo) bool {
		return c.GetMode() == "worker" && c.GetRepoName() == hubRepoName
	})

	adminRoutes := []string{
		"/api/v1/supervisors",
		"/api/v1/clients",
		hubRepoPath + "/drains",
		"/api/v1/tokens",
		"/api/v1/clients/" + worker.GetClientId() + "/state",
	}
	for _, path := range adminRoutes {
		if code, body := hubCall(t, s, http.MethodGet, path, workerToken, nil); code != http.StatusForbidden {
			t.Errorf("GET %s with the worker token = %d %s, want 403", path, code, body)
		}
		if code, body := hubCall(t, s, http.MethodGet, path, s.Token, nil); code != http.StatusOK {
			t.Errorf("GET %s with the admin token = %d %s, want 200", path, code, body)
		}
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/drains", workerToken, &hubpb.HubDrainAddRequest{BeadId: "app-1"}); code != http.StatusForbidden {
		t.Errorf("POST drains with the worker token = %d %s, want 403", code, body)
	}

	// The admin token file is no worker credential under strict auth, and a
	// worker token scoped to another repository is refused too.
	register := func(token, repo string) error {
		return grpcCall(t, s, token, func(ctx context.Context, c hubpb.HubServiceClient) error {
			_, err := c.Register(ctx, &hubpb.RegisterRequest{
				MachineId: "itest-machine", RepoKey: "itest-key", RepoRoot: e.Repo, Host: "itest-host",
				ClientVersion: "v0.99.0", RepoName: repo,
			})
			return err
		})
	}
	if err := register(s.Token, hubRepoName); status.Code(err) != codes.PermissionDenied {
		t.Errorf("Register with the admin token under --strict-worker-auth: %v, want PermissionDenied", err)
	}
	if err := register(workerToken, "org/other"); status.Code(err) != codes.PermissionDenied {
		t.Errorf("Register for an unauthorized repository: %v, want PermissionDenied", err)
	}
	if err := register(workerToken, hubRepoName); err != nil {
		t.Errorf("Register with the worker token for its repository: %v, want success", err)
	}
}

// hubReposConfig writes a --repos-config pinning hubRepoName to dolt and
// returns its path, so drains can be managed before any worker registers.
func hubReposConfig(e *Env, dolt *DoltServer) string {
	e.t.Helper()
	path := filepath.Join(e.Root, "repos.toml")
	writeFile(e.t, path, fmt.Sprintf("[[repos]]\nrepo_name = %q\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"app\"\n",
		hubRepoName, dolt.Port), 0o600)
	return path
}

// hubDrainIDs is the bead ids of the hub's drains of hubRepoName, in rank
// order, read from the hub store's SQLite file.
func hubDrainIDs(t testing.TB, s *Server) []string {
	t.Helper()
	st, err := hubstore.Open(t.Context(), hubstore.Config{Driver: "sqlite", DSN: s.DBPath})
	if err != nil {
		t.Fatalf("open the hub store: %v", err)
	}
	defer func() { _ = st.Close() }()
	drained, err := st.ListDrains(t.Context(), hubRepoName)
	if err != nil {
		t.Fatalf("list the hub store's drains: %v", err)
	}
	ids := make([]string, 0, len(drained))
	for _, d := range drained {
		id := d.BeadID
		if len(d.Allowed) > 0 {
			id += "+allow:" + strings.Join(d.Allowed, ",")
		}
		ids = append(ids, id)
	}
	return ids
}

// TestITHubWorkerModeDrainProxyAndTickRefusal: in a [server] mode = "worker"
// repository `lotan tick` refuses to select locally, while every `lotan
// drain` verb is one admin-token call to the hub's shared drain API, which
// keeps the drains in its SQLite store; a worker token is refused 403 with
// an operator-facing hint.
func TestITHubWorkerModeDrainProxyAndTickRefusal(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-03",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#Worker-mode `lotan loop --hub-mode` and `lotan drain` hub proxy",
			"openspec/specs/lotan/admission/spec.md#Explicit hub-worker mode without split-brain fallback",
		},
		RegressionBead: "lotan-tx9z",
	})
	e := NewEnv(t)
	e.InstallShim("bd", &BdState{Actor: "itest"})
	dolt := StartDolt(t,
		DoltIssue{ID: "app-7", Title: "ship", IssueType: "epic"},
		DoltIssue{ID: "app-8", Title: "part", Parent: "app-7"},
		DoltIssue{ID: "app-9", Title: "gated", Parent: "app-7", Labels: []string{"no-auto"}},
	)
	s := e.StartServer("--strict-worker-auth", "--repos-config", hubReposConfig(e, dolt))
	workerToken := mintWorkerToken(t, s, "w1", hubRepoName)
	workerTokenFile := filepath.Join(e.Root, "worker.token")
	writeFile(t, workerTokenFile, workerToken+"\n", 0o600)
	hubLoop{e: e, Address: s.Addr, TokenFile: workerTokenFile, AdminTokenFile: s.TokenFile, Worker: true, Dolt: dolt}.configure()

	if res := e.Lotan(ctx, "tick"); res.Code != 2 || !strings.Contains(res.Stderr, "hub worker") {
		t.Fatalf("lotan tick in a worker repository: exit %d stderr %q; want exit 2 naming hub worker mode", res.Code, res.Stderr)
	}

	steps := []struct {
		argv           []string
		stdout, stderr string
		want           []string
	}{
		{argv: []string{"add", "app-7", "--max-priority", "2", "--note", "ship it"}, stdout: "added hub drain app-7", want: []string{"app-7"}},
		{argv: []string{"add", "app-7", "--if-absent"}, stdout: "skipped hub drain app-7", want: []string{"app-7"}},
		{argv: []string{"list"}, stdout: "app-7 [epic] ceiling P2 ship it", want: []string{"app-7"}},
		{argv: []string{"status", "app-7"}, stdout: "app-7 [epic] 0/2 closed", want: []string{"app-7"}},
		{argv: []string{"allow", "app-9", "--note", "ok"}, stdout: "allowed app-9", want: []string{"app-7+allow:app-9"}},
		{argv: []string{"remove", "app-7", "--note", "done"}, stdout: "removed hub drain app-7", stderr: "--note is not recorded", want: []string{}},
		{argv: []string{"add", "app-8"}, stdout: "added hub drain app-8", want: []string{"app-8"}},
	}
	for _, step := range steps {
		res := e.Lotan(ctx, append([]string{"drain"}, step.argv...)...)
		if res.Code != 0 || !strings.Contains(res.Stdout, step.stdout) || !strings.Contains(res.Stderr, step.stderr) {
			t.Fatalf("lotan drain %s: exit %d\nstdout: %s\nstderr: %s\nwant exit 0 printing %q (stderr %q)",
				strings.Join(step.argv, " "), res.Code, res.Stdout, res.Stderr, step.stdout, step.stderr)
		}
		if got := hubDrainIDs(t, s); !slices.Equal(got, step.want) {
			t.Fatalf("after lotan drain %s the hub store holds drains %q, want %q", strings.Join(step.argv, " "), got, step.want)
		}
	}
	if is, _ := dolt.Issue("app-7"); is.Status != "open" || len(dolt.Commits()) != 0 {
		t.Errorf("managing drains wrote the tracker: app-7 %s, commits %q; want it untouched", is.Status, dolt.Commits())
	}

	// A skipped add reports the hub's drain list as JSON.
	res := e.Lotan(ctx, "--json", "drain", "add", "app-8", "--if-absent")
	var skip struct {
		Skipped bool   `json:"skipped"`
		BeadID  string `json:"bead_id"`
		Drains  struct {
			Drains []struct {
				BeadID string `json:"beadId"`
			} `json:"drains"`
		} `json:"drains"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &skip); err != nil || res.Code != 0 || !skip.Skipped || skip.BeadID != "app-8" ||
		len(skip.Drains.Drains) != 1 || skip.Drains.Drains[0].BeadID != "app-8" {
		t.Errorf("lotan --json drain add app-8 --if-absent: exit %d stdout %s (%v); want app-8 skipped with the hub's drain list", res.Code, res.Stdout, err)
	}

	// The admin token comes from --hub-token-file, else
	// $LOTAN_HUB_ADMIN_TOKEN_FILE, else [server] admin_token_file; a worker
	// token is refused 403 with a hint naming all three.
	e.Setenv("LOTAN_HUB_ADMIN_TOKEN_FILE", workerTokenFile)
	res = e.Lotan(ctx, "drain", "list")
	if res.Code == 0 {
		t.Fatalf("lotan drain list with $LOTAN_HUB_ADMIN_TOKEN_FILE naming a worker token: exit 0, want a refusal\nstdout: %s", res.Stdout)
	}
	for _, want := range []string{"403", "admin token", "--hub-token-file", "LOTAN_HUB_ADMIN_TOKEN_FILE"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("lotan drain list with a worker token: stderr %q, want it to mention %q", res.Stderr, want)
		}
	}
	if res := e.Lotan(ctx, "drain", "list", "--hub-token-file", s.TokenFile); res.Code != 0 || !strings.Contains(res.Stdout, "app-8") {
		t.Errorf("lotan drain list --hub-token-file <admin>: exit %d\nstdout: %s\nstderr: %s; want the flag to win and list app-8",
			res.Code, res.Stdout, res.Stderr)
	}
}

// hubLifecycle is the scenario repositories' .lotan/adapters/lifecycle.toml:
// a loop refuses every claim without one.
const hubLifecycle = "testdata/hub/lifecycle.toml"

// installLifecycle copies the lifecycle fixture into the repository.
func installLifecycle(e *Env) {
	e.t.Helper()
	b, err := os.ReadFile(hubLifecycle)
	if err != nil {
		e.t.Fatal(err)
	}
	writeFile(e.t, filepath.Join(e.Repo, ".lotan", "adapters", "lifecycle.toml"), string(b), 0o644)
}

// hubRun is the one run a hub conductor scenario spawns.
const hubRun = "app-1"

// startHubConductor starts a standalone lotan loop reporting to s on the hc
// shim's herdr-core core, drained to the one bead hubRun, and waits until it
// pushed a state holding hubRun's pane. A first one-tick loop, with [server]
// disabled, spawns the pane, then before — called with the pane's hc address — runs, and only
// then does the long-running loop connect, so its first state push (the
// hub client recomposes the state only every 10s after that) already
// carries whatever before did. It returns the pane and the hub's view of the
// client.
func startHubConductor(t testing.TB, e *Env, s *Server, before func(pane string)) (string, *hubpb.ClientInfo) {
	t.Helper()
	p := 1
	e.InstallShim("bd", &BdState{Actor: "itest", Beads: []BdBead{{Record: beads.Record{
		ID: hubRun, Title: "one", Status: beads.StatusOpen, IssueType: "task", Priority: &p,
	}}}})
	// The loop anchors on the hc terminal it runs in.
	e.InstallShim("hc", &HcState{NextAddr: 1, Terminals: []HcTerminal{{
		Address: "t1", Name: "home", Alive: true, Argv: []string{"zsh"}, Labels: map[string]string{},
	}}})
	e.Setenv("HC_TERMINAL_ID", "t1")
	loop := hubLoop{e: e, Address: s.Addr, TokenFile: s.TokenFile, Multiplexer: "herdr-core", WorkerCommand: []string{"pi"}}
	loop.configure()
	installLifecycle(e)
	if res := e.Lotan(t.Context(), "drain", "add", hubRun); res.Code != 0 {
		t.Fatalf("lotan drain add %s: exit %d\n%s%s", hubRun, res.Code, res.Stdout, res.Stderr)
	}
	// The one-tick loop must not report to the hub: a client it registered
	// stays LIVE after it exits, holding a state with the pane but no
	// Connect stream, and waitClient would take it for the long-running one.
	loop.writeConfig(false)
	if res := e.Lotan(t.Context(), "loop", "--no-reload", "--max-ticks", "1"); res.Code != 0 {
		t.Fatalf("lotan loop --max-ticks 1: exit %d\n%s%s", res.Code, res.Stdout, res.Stderr)
	}
	var hc HcState
	e.ReadShimState("hc", &hc)
	pane := ""
	for _, term := range hc.Terminals {
		if term.Alive && strings.HasPrefix(term.Labels["lotan.bead"], hubRun+" ") {
			pane = term.Address
		}
	}
	if pane == "" {
		t.Fatalf("the first tick spawned no pane for %s: hc terminals %+v", hubRun, hc.Terminals)
	}
	if before != nil {
		before(pane)
	}
	loop.writeConfig(true)
	loop.start("lotan loop")
	client := waitClient(t, s, "the conductor to push a state holding the pane of "+hubRun, func(c *hubpb.ClientInfo) bool {
		if c.GetMode() != "standalone" || c.GetRepoName() != hubRepoName {
			return false
		}
		_, body := hubCall(t, s, http.MethodGet, "/api/v1/clients/"+c.GetClientId()+"/state", s.Token, nil)
		return bytes.Contains(body, []byte(`"pane":"`+pane+`"`))
	})
	return pane, client
}

// jsonObjects returns every JSON object under v that has key.
func jsonObjects(v any, key string) []map[string]any {
	var out []map[string]any
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t[key]; ok {
			out = append(out, t)
		}
		for _, child := range t {
			out = append(out, jsonObjects(child, key)...)
		}
	case []any:
		for _, child := range t {
			out = append(out, jsonObjects(child, key)...)
		}
	}
	return out
}

// TestITHubProjectsWorkerQuestionsAndRelaysAnswers: a question a run asks
// with `lotan ask` reaches the hub in the conductor's pushed RepoState,
// GET /api/v1/clients/{id}/state projects it for the Hub UI, and POST
// /api/v1/clients/{id}/answers relays the answer into the run's journal —
// the waiting ask returns it — once: a second answer is refused 409.
func TestITHubProjectsWorkerQuestionsAndRelaysAnswers(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-04",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/web/spec.md#Answering a question from the console",
			"openspec/specs/lotan/web/spec.md#Answer refusals",
		},
		RegressionBead: "lotan-ld52",
	})
	e := NewEnv(t)
	s := e.StartServer()
	const question = "Ship app-1 behind the flag?"
	var ask *Proc
	_, client := startHubConductor(t, e, s, func(string) {
		ask = e.Start("lotan ask", e.Repo, bins.Lotan, "ask", "--run", hubRun, "--question", question,
			"--option", "yes", "--option", "no", "--timeout", "60")
		WaitFor(t, hubWait, "lotan ask to journal its question", func() bool {
			res := e.Lotan(t.Context(), "--json", "status")
			return strings.Contains(res.Stdout, question)
		})
	})
	statePath := "/api/v1/clients/" + client.GetClientId() + "/state"
	answersPath := "/api/v1/clients/" + client.GetClientId() + "/answers"
	digestsPath := "/api/v1/clients/" + client.GetClientId() + "/pane-digests"

	var questionID string
	WaitFor(t, hubWait, "the hub state to project the run's question", func() bool {
		code, body := hubCall(t, s, http.MethodGet, statePath, s.Token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", statePath, code, body)
		}
		var doc any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("GET %s: %v", statePath, err)
		}
		for _, q := range jsonObjects(doc, "questionId") {
			if q["run"] == hubRun && q["question"] == question {
				questionID, _ = q["questionId"].(string)
				return questionID != ""
			}
		}
		if ask.Exited() {
			t.Fatalf("lotan ask exited before its question reached the hub:\n%s", ask.Output())
		}
		return false
	})
	// The run's pending-question flag is read live from its journal.
	pendingFlag := func() bool {
		var res hubpb.PaneDigestResponse
		hubGet(t, s, digestsPath, &res)
		return len(res.GetPanes()) == 1 && res.GetPanes()[0].GetPendingQuestion()
	}
	if !pendingFlag() {
		t.Fatalf("GET %s does not flag %s's pending question", digestsPath, hubRun)
	}

	answer := map[string]string{"run": hubRun, "questionId": questionID, "text": "yes"}
	if code, body := hubCall(t, s, http.MethodPost, answersPath, s.Token, answer); code != http.StatusNoContent {
		t.Fatalf("POST %s = %d %s, want 204", answersPath, code, body)
	}
	WaitFor(t, hubWait, "the waiting lotan ask to receive the relayed answer", ask.Exited)
	if ask.err != nil || strings.TrimSpace(ask.Output()) != "yes" {
		t.Fatalf("lotan ask: %v, output %q; want exit 0 printing the relayed answer", ask.err, ask.Output())
	}
	answer["text"] = "no"
	if code, body := hubCall(t, s, http.MethodPost, answersPath, s.Token, answer); code != http.StatusConflict {
		t.Fatalf("second POST %s = %d %s, want 409", answersPath, code, body)
	}
	if pendingFlag() {
		t.Errorf("GET %s still flags %s's question pending after it was answered", digestsPath, hubRun)
	}
}

// TestITHubPaneDigestRelaysScreenHashesOnly: GET
// /api/v1/clients/{id}/pane-digests and the HubService.PaneDigest RPC relay
// over the conductor's Connect stream and return the lowercase SHA-256 of the
// run's pane screen — never the screen text or a secret planted in it — and
// an unauthenticated PaneDigest call is refused.
func TestITHubPaneDigestRelaysScreenHashesOnly(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-05",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/web/spec.md#Hub `PaneDigest` gRPC RPC and HTTP relay returning SHA-256 screen hashes only",
			"openspec/specs/lotan/worker/spec.md#Conductor-side local multiplexer screen hashing for `PaneDigest`",
		},
		RegressionBead: "lotan-9fmf",
	})
	e := NewEnv(t)
	s := e.StartServer()
	pane, client := startHubConductor(t, e, s, nil)

	const sentinel = "itest-secret-output-line s.itest-vault-token"
	screen := "$ deploy --token " + sentinel + "\nok"
	UpdateShimState(e, "hc", func(st *HcState) {
		for i := range st.Terminals {
			if st.Terminals[i].Address == pane {
				st.Terminals[i].Screen = screen
			}
		}
	})
	sum := sha256.Sum256([]byte(screen))
	want := hex.EncodeToString(sum[:])
	check := func(via string, res *hubpb.PaneDigestResponse) {
		t.Helper()
		panes := res.GetPanes()
		if len(panes) != 1 || panes[0].GetRunId() != hubRun || panes[0].GetPaneId() != pane || panes[0].GetSha256() != want {
			t.Fatalf("%s = %v, want run %s pane %s with sha256 %s", via, panes, hubRun, pane, want)
		}
	}

	path := "/api/v1/clients/" + client.GetClientId() + "/pane-digests"
	code, body := hubCall(t, s, http.MethodGet, path, s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, code, body)
	}
	if bytes.Contains(body, []byte("itest-secret")) || bytes.Contains(body, []byte("deploy --token")) {
		t.Fatalf("GET %s leaks the pane's screen text: %s", path, body)
	}
	var res hubpb.PaneDigestResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &res); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	check("GET "+path, &res)

	req := &hubpb.PaneDigestRequest{ClientId: client.GetClientId(), RunIds: []string{hubRun}}
	var rpc *hubpb.PaneDigestResponse
	if err := grpcCall(t, s, s.Token, func(ctx context.Context, c hubpb.HubServiceClient) (err error) {
		rpc, err = c.PaneDigest(ctx, req)
		return err
	}); err != nil {
		t.Fatalf("HubService.PaneDigest: %v", err)
	}
	check("HubService.PaneDigest", rpc)
	if raw, err := proto.Marshal(rpc); err != nil || bytes.Contains(raw, []byte("itest-secret")) {
		t.Fatalf("HubService.PaneDigest wire bytes carry the screen text (%v)", err)
	}
	if err := grpcCall(t, s, "", func(ctx context.Context, c hubpb.HubServiceClient) error {
		_, err := c.PaneDigest(ctx, req)
		return err
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated HubService.PaneDigest: %v, want Unauthenticated", err)
	}
	if strings.Contains(s.Output(), "itest-secret") {
		t.Fatal("lotan-server logged the pane's screen text")
	}
}

// tickCount is how many tick reports a loop's output holds.
func tickCount(p *Proc) int { return strings.Count(p.Output(), "\npanes: ") }

// TestITHubOutageIsNonFatalAndTheLoopReconnects: an unreachable hub never
// fails or blocks a tick — a one-tick loop exits 0 with at most one warning
// — and a running conductor keeps ticking through a hub crash, warning
// once, then re-registers with the restarted hub on its own.
func TestITHubOutageIsNonFatalAndTheLoopReconnects(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-HUB-06",
		Boundary:  "hub",
		Invariant: "resilience:hub-outage-nonfatal",
	})
	e := NewEnv(t)
	e.InstallShim("bd", &BdState{Actor: "itest"})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	hubLoop{e: e, Address: addr, TokenFile: filepath.Join(e.Root, "hub", "token")}.configure()

	// No hub is listening yet: the tick runs and exits 0, warning at most
	// once (the warning comes from the hub client's background Register,
	// which the tick never waits for).
	began := time.Now()
	res := e.Lotan(ctx, "loop", "--no-reload", "--max-ticks", "1")
	if res.Code != 0 || !strings.Contains(res.Stdout+res.Stderr, "panes: ") {
		t.Fatalf("lotan loop --max-ticks 1 with the hub down: exit %d\nstdout: %s\nstderr: %s; want a tick and exit 0", res.Code, res.Stdout, res.Stderr)
	}
	if n := strings.Count(res.Stderr, "is unreachable"); n > 1 {
		t.Errorf("one tick with the hub down warned %d times that it is unreachable, want at most once:\n%s", n, res.Stderr)
	}
	if d := time.Since(began); d > hubWait {
		t.Errorf("one tick with the hub down took %s; the hub must not block a tick", d)
	}

	s := e.StartServer("--listen", addr)
	// Fast ticks keep the outage short, so the hub client's reconnect
	// backoff stays well inside hubWait.
	loop := hubLoop{e: e, Interval: "0.2"}.start("lotan loop")
	first := waitClient(t, s, "the loop to register with the hub", func(c *hubpb.ClientInfo) bool { return c.GetRepoName() == hubRepoName })
	if layout, err := config.ResolveLayout(e.Repo); err != nil || first.GetRepoKey() != layout.RepoKey || first.GetRepoRoot() != e.Repo {
		t.Fatalf("the loop registered as %v (%v), want repo key %s and root %s", first, err, layout.RepoKey, e.Repo)
	}

	// The hub crashes: the conductor keeps ticking and warns once that the
	// hub dropped it and once that it is unreachable.
	if err := killGroup(s.Pid(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	WaitFor(t, hubWait, "lotan-server to die", s.Exited)
	WaitFor(t, hubWait, "the conductor to warn that the hub is unreachable", func() bool {
		if loop.Exited() {
			t.Fatalf("the loop exited when the hub crashed:\n%s", loop.Output())
		}
		return strings.Contains(loop.Output(), "is unreachable")
	})
	ticks := tickCount(loop)
	WaitFor(t, hubWait, "the conductor to keep ticking through the hub outage", func() bool {
		if loop.Exited() {
			t.Fatalf("the loop exited during the hub outage:\n%s", loop.Output())
		}
		return tickCount(loop) >= ticks+2
	})
	for _, warning := range []string{"dropped the connection", "is unreachable"} {
		if n := strings.Count(loop.Output(), warning); n != 1 {
			t.Errorf("the loop warned %d times that the hub %s, want once:\n%s", n, warning, loop.Output())
		}
	}

	// The hub restarts on the same address and store: the conductor
	// re-registers on its own, as the same client.
	restarted := e.StartServer("--listen", addr)
	again := waitClient(t, restarted, "the loop to re-register with the restarted hub", func(c *hubpb.ClientInfo) bool {
		return c.GetRepoName() == hubRepoName
	})
	if again.GetClientId() != first.GetClientId() {
		t.Errorf("the loop re-registered as client %s, want the same client %s", again.GetClientId(), first.GetClientId())
	}
	if loop.Exited() {
		t.Fatalf("the loop exited across the hub restart:\n%s", loop.Output())
	}
}

// hubAgent writes the worker command of a lease scenario: an executable
// named pi (the [worker] command must name pi) that records each start in
// <dir>/starts and then holds its pane until the scenario creates
// <dir>/finish-<n> for the n-th start, when it closes the bead it was given
// in the bd shim and exits. It returns the command's path.
func hubAgent(e *Env, dir, bead string) string {
	e.t.Helper()
	path := filepath.Join(dir, "pi")
	writeFile(e.t, path, fmt.Sprintf(`#!/bin/sh
dir=%s
echo "start" >> "$dir/starts"
n=$(($(wc -l < "$dir/starts")))
# Polls: this is the agent standing in for pi, not the scenario's Go code.
while [ ! -e "$dir/finish-$n" ]; do sleep 0.05; done
bd close %s
`, shellQuote(dir), shellQuote(bead)), 0o755)
	return path
}

// agentStarts is how many times the hub agent in dir started.
func agentStarts(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, "starts"))
	if err != nil {
		return 0
	}
	return strings.Count(string(b), "start\n")
}

// leaseWith waits for the lease of bead with fencing token fencing to reach
// state (with a release reason starting with reason), and returns it.
func leaseWith(t testing.TB, s *Server, bead string, fencing uint32, state, reason string) *hubpb.LeaseInfo {
	t.Helper()
	var found *hubpb.LeaseInfo
	WaitFor(t, hubWait, fmt.Sprintf("lease %d of %s to be %s %s", fencing, bead, state, reason), func() bool {
		var list hubpb.LeaseList
		hubGet(t, s, "/api/v1/leases?state=all", &list)
		for _, l := range list.GetLeases() {
			if l.GetBeadId() == bead && l.GetFencingToken() == fencing && l.GetState() == state &&
				strings.HasPrefix(l.GetReleaseReason(), reason) {
				found = l
				return true
			}
		}
		return false
	})
	return found
}

// TestITHubDispatchesLeasesWithFencingAndAbort: the hub selects a drained
// bead, claims it in the shared Dolt tracker and pushes a DispatchLease
// (fencing token 1) over a worker-mode loop's Connect stream; the worker
// acks it and spawns the pane without any local claim. An operator abort
// makes the hub release the bead in Dolt and send AbortLease: the worker
// ends the pane and writes nothing to the tracker for it. The hub then
// re-dispatches the bead with fencing token 2, and the worker reports that
// run completed.
func TestITHubDispatchesLeasesWithFencingAndAbort(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-02",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/admission/spec.md#Centralized hub bead dispatch and capability-aware routing",
			"openspec/specs/lotan/admission/spec.md#Lease TTL expiry, handoff release, and stale-worker fencing",
			"openspec/specs/lotan/web/spec.md#Hub dispatch HTTP+SSE API and dashboard views",
		},
		RegressionBead: "lotan-tx9z",
	})
	e := NewEnv(t)
	dolt := StartDolt(t, DoltIssue{ID: hubRun, Title: "one", Priority: 1})
	// The worker's own bd reads the same shared tracker the hub claimed in.
	p := 1
	e.InstallShim("bd", &BdState{Actor: "itest", EnforceActor: true, Beads: []BdBead{{Record: beads.Record{
		ID: hubRun, Title: "one", Status: beads.StatusInProgress, IssueType: "task", Priority: &p,
	}, Assignee: "lotan-hub"}}})
	s := e.StartServer("--strict-worker-auth", "--repos-config", hubReposConfig(e, dolt), "--dispatch-interval", "200ms")
	tokenFile := filepath.Join(e.Root, "worker.token")
	writeFile(t, tokenFile, mintWorkerToken(t, s, "w1", hubRepoName)+"\n", 0o600)
	agentDir := filepath.Join(e.Root, "agent")
	// One pane: the worker advertises no free slot until the aborted pane
	// is gone, so the hub cannot re-dispatch the bead while the worker still
	// runs it (a refusal would bar this worker from the bead for a minute).
	hubLoop{e: e, Address: s.Addr, TokenFile: tokenFile, Worker: true, Dolt: dolt, MaxPanes: 1,
		WorkerCommand: []string{hubAgent(e, agentDir, hubRun)}}.configure()
	installLifecycle(e)
	loop := hubLoop{e: e}.start("lotan loop (worker)")
	worker := waitClient(t, s, "the worker to register", func(c *hubpb.ClientInfo) bool { return c.GetMode() == "worker" })

	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/drains", s.Token, &hubpb.HubDrainAddRequest{BeadId: hubRun}); code != http.StatusCreated {
		t.Fatalf("POST %s/drains = %d %s, want 201", hubRepoPath, code, body)
	}
	first := leaseWith(t, s, hubRun, 1, "active", "")
	if first.GetWorkerClientId() != worker.GetClientId() || first.GetHubRepoId() != hubRepoName {
		t.Fatalf("lease 1 = %v, want it held by worker %s for %s", first, worker.GetClientId(), hubRepoName)
	}
	if is, _ := dolt.Issue(hubRun); is.Status != "in_progress" || is.Assignee != "lotan-hub" {
		t.Fatalf("Dolt %s after dispatch: %s held by %q, want in_progress claimed by lotan-hub", hubRun, is.Status, is.Assignee)
	}
	WaitFor(t, hubWait, "the worker to spawn the leased pane", func() bool { return agentStarts(agentDir) == 1 })

	// An operator aborts lease 1: the hub takes the bead back in Dolt and
	// the worker ends the pane, fenced off the tracker.
	abortPath := "/api/v1/leases/" + first.GetLeaseId() + "/abort"
	if code, body := hubCall(t, s, http.MethodPost, abortPath, s.Token, &hubpb.LeaseAbortRequest{Reason: "itest abort"}); code/100 != 2 {
		t.Fatalf("POST %s = %d %s, want 2xx", abortPath, code, body)
	}
	leaseWith(t, s, hubRun, 1, "aborted", "itest abort")
	WaitFor(t, hubWait, "the worker to journal the aborted lease", func() bool {
		return strings.Contains(loop.Output(), "lease-aborted")
	})
	if is, _ := dolt.Issue(hubRun); !strings.Contains(is.Notes, "[hub-lease-aborted]") {
		t.Errorf("Dolt %s notes %q, want the hub's [hub-lease-aborted] handoff", hubRun, is.Notes)
	}

	// The hub re-dispatches with the next fencing token; this run completes.
	second := leaseWith(t, s, hubRun, 2, "active", "")
	if second.GetLeaseId() == first.GetLeaseId() {
		t.Fatalf("the re-dispatch reused lease %s", first.GetLeaseId())
	}
	WaitFor(t, hubWait, "the worker to spawn the re-leased pane", func() bool { return agentStarts(agentDir) == 2 })
	writeFile(t, filepath.Join(agentDir, "finish-2"), "", 0o600)
	leaseWith(t, s, hubRun, 2, "released", "completed")
	if is, _ := dolt.Issue(hubRun); is.Status != "closed" {
		t.Errorf("Dolt %s status after LeaseReport(completed) = %q, want closed", hubRun, is.Status)
	}

	var bd BdState
	e.ReadShimState("bd", &bd)
	if b := bd.find(hubRun); b == nil || b.Status != "closed" {
		t.Errorf("worker bd shim %s = %+v, want status closed", hubRun, b)
	}
	var writes []string
	for _, c := range bd.Calls {
		switch c.Args[0] {
		case "ready", "list", "show", "config":
		default:
			writes = append(writes, strings.Join(c.Args, " "))
		}
	}
	if !slices.Equal(writes, []string{"close " + hubRun}) {
		t.Errorf("tracker writes through the worker's bd = %q, want only the completed run's agent closing %s", writes, hubRun)
	}
}

// ---- IT-HUB-07 --------------------------------------------------------------

const (
	forgeAppID          = 4242
	forgeInstallationID = 777
	// forgeInstallToken is the installation token the fake GitHub mints; every
	// REST call must carry it.
	forgeInstallToken = "ghs_itestinstallationtoken0000000000"
)

// forgeBaseSHA is the head of the fake GitHub's base branch (main) and the
// base.sha of every pull request.
const forgeBaseSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// forgePR is one pull request of the fake GitHub: open until Merged. The zero
// values of the optional fields are an ordinary clean, green PR by "dev".
type forgePR struct {
	Number int
	Title  string
	Ref    string
	SHA    string
	// Merged marks it merged at MergeSHA.
	Merged   bool
	MergeSHA string
	// Author is the PR author's login; "" is "dev".
	Author string
	Body   string
	Labels []string
	// State is the pull request's mergeable_state; "" is "clean". "dirty"
	// also reports mergeable=false.
	State string
	// CI is the head's Actions verdict: "success" (default), "pending" or
	// "failure".
	CI string
	// UpdateConflict makes PUT .../update-branch refuse with a 422 merge
	// conflict.
	UpdateConflict bool
}

// fakeGitHub is a loopback GitHub REST double: the App JWT -> installation
// token exchange and the pull-request, CI and merge endpoints of repo org/app.
// It records every request, so a scenario can prove which calls were (not)
// made.
type fakeGitHub struct {
	*httptest.Server
	pub *rsa.PublicKey

	mu      sync.Mutex
	prs     []forgePR
	calls   []string
	mints   int
	merges  []map[string]string
	updates []map[string]string
	heads   int
}

func newFakeGitHub(t testing.TB, pub *rsa.PublicKey, prs []forgePR) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{pub: pub, prs: prs}
	m := http.NewServeMux()
	m.HandleFunc("POST /app/installations/{id}/access_tokens", g.mint)
	m.HandleFunc("GET /repos/org/app/pulls", g.authed(g.list))
	m.HandleFunc("POST /repos/org/app/pulls", g.authed(g.create))
	m.HandleFunc("GET /repos/org/app/pulls/{n}", g.authed(g.detail))
	m.HandleFunc("GET /repos/org/app/pulls/{n}/files", g.authed(func(w http.ResponseWriter, _ *http.Request) {
		g.json(w, http.StatusOK, []map[string]any{{"filename": "go.mod"}})
	}))
	m.HandleFunc("PUT /repos/org/app/pulls/{n}/merge", g.authed(g.merge))
	m.HandleFunc("PUT /repos/org/app/pulls/{n}/update-branch", g.authed(g.updateBranch))
	m.HandleFunc("GET /repos/org/app/git/ref/heads/{branch...}", g.authed(func(w http.ResponseWriter, _ *http.Request) {
		g.json(w, http.StatusOK, map[string]any{"ref": "refs/heads/main", "object": map[string]any{"sha": forgeBaseSHA, "type": "commit"}})
	}))
	m.HandleFunc("GET /repos/org/app/actions/runs", g.authed(func(w http.ResponseWriter, r *http.Request) {
		sha := r.URL.Query().Get("head_sha")
		run := map[string]any{"id": 1, "workflow_id": 1, "name": "ci", "head_sha": sha, "status": "completed", "conclusion": "success"}
		switch g.ciOf(sha) {
		case "pending":
			run["status"], run["conclusion"] = "in_progress", ""
		case "failure":
			run["conclusion"] = "failure"
		}
		g.json(w, http.StatusOK, map[string]any{"workflow_runs": []map[string]any{run}})
	}))
	m.HandleFunc("GET /repos/org/app/commits/{sha}/status", g.authed(func(w http.ResponseWriter, _ *http.Request) {
		g.json(w, http.StatusOK, map[string]any{"state": "success", "statuses": []any{}})
	}))
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		g.record(r.Method + " " + r.URL.Path + " (unhandled)")
		http.NotFound(w, r)
	})
	g.Server = httptest.NewServer(m)
	t.Cleanup(g.Close)
	return g
}

func (g *fakeGitHub) record(call string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, call)
}

func (g *fakeGitHub) json(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// mint verifies the App's RS256 JWT and issues the installation token.
func (g *fakeGitHub) mint(w http.ResponseWriter, r *http.Request) {
	g.record(r.Method + " " + r.URL.Path)
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if r.PathValue("id") != strconv.Itoa(forgeInstallationID) || len(parts) != 3 {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	claims, cerr := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Iss string `json:"iss"`
	}
	if err != nil || cerr != nil || json.Unmarshal(claims, &c) != nil || c.Iss != strconv.Itoa(forgeAppID) ||
		rsa.VerifyPKCS1v15(g.pub, crypto.SHA256, digest[:], sig) != nil {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	}
	g.mu.Lock()
	g.mints++
	g.mu.Unlock()
	g.json(w, http.StatusCreated, map[string]any{
		"token": forgeInstallToken, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
}

// authed refuses a call without the minted installation token and records it.
func (g *fakeGitHub) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g.record(r.Method + " " + r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+forgeInstallToken {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (g *fakeGitHub) wire(p forgePR) map[string]any {
	state := cmp.Or(p.State, "clean")
	labels := make([]map[string]any, 0, len(p.Labels))
	for _, l := range p.Labels {
		labels = append(labels, map[string]any{"name": l})
	}
	out := map[string]any{
		"number": p.Number, "title": p.Title, "body": p.Body, "state": "open", "draft": false,
		"html_url": "https://github.example/org/app/pull/" + strconv.Itoa(p.Number),
		"user":     map[string]any{"login": cmp.Or(p.Author, "dev")}, "labels": labels,
		"head": map[string]any{"ref": p.Ref, "sha": p.SHA}, "base": map[string]any{"ref": "main", "sha": forgeBaseSHA},
		"mergeable": state != "dirty", "mergeable_state": state,
	}
	if p.Merged {
		out["state"], out["merged_at"], out["merge_commit_sha"] = "closed", "2026-01-01T00:00:00Z", p.MergeSHA
	}
	return out
}

// list answers GET /pulls: the open pull requests, or with ?head=org:<ref>
// every pull request of that head (GitHub's state=all lookup).
func (g *fakeGitHub) list(w http.ResponseWriter, r *http.Request) {
	head := r.URL.Query().Get("head")
	g.mu.Lock()
	out := make([]map[string]any, 0, len(g.prs))
	for _, p := range g.prs {
		if head != "" && head != "org:"+p.Ref || head == "" && p.Merged {
			continue
		}
		out = append(out, g.wire(p))
	}
	g.mu.Unlock()
	g.json(w, http.StatusOK, out)
}

// create answers POST /pulls: it opens a pull request numbered after the
// ones already there. Its head SHA stays unknown until the scenario sets it.
func (g *fakeGitHub) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Base  string `json:"base"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Head == "" || body.Base != "main" {
		http.Error(w, "bad pull request", http.StatusUnprocessableEntity)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	p := forgePR{Number: 100 + len(g.prs), Title: body.Title, Ref: body.Head}
	g.prs = append(g.prs, p)
	g.json(w, http.StatusCreated, g.wire(p))
}

// update applies fn to every pull request of head ref.
func (g *fakeGitHub) update(ref string, fn func(*forgePR)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.prs {
		if g.prs[i].Ref == ref {
			fn(&g.prs[i])
		}
	}
}

// pullsOf is the pull requests of head ref.
func (g *fakeGitHub) pullsOf(ref string) []forgePR {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []forgePR
	for _, p := range g.prs {
		if p.Ref == ref {
			out = append(out, p)
		}
	}
	return out
}

func (g *fakeGitHub) detail(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	i := g.indexLocked(r.PathValue("n"))
	var wire map[string]any
	if i >= 0 {
		wire = g.wire(g.prs[i])
	}
	g.mu.Unlock()
	if wire == nil {
		http.NotFound(w, r)
		return
	}
	g.json(w, http.StatusOK, wire)
}

// indexLocked is the position of open PR n in prs, or -1. g.mu is held.
func (g *fakeGitHub) indexLocked(n string) int {
	return slices.IndexFunc(g.prs, func(p forgePR) bool { return strconv.Itoa(p.Number) == n })
}

// ciOf is the Actions verdict of the PR whose head is sha.
func (g *fakeGitHub) ciOf(sha string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.prs {
		if p.SHA == sha {
			return p.CI
		}
	}
	return ""
}

// edit changes open PR n in place.
func (g *fakeGitHub) edit(t testing.TB, n int, fn func(*forgePR)) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	i := g.indexLocked(strconv.Itoa(n))
	if i < 0 {
		t.Fatalf("fake GitHub has no open PR #%d", n)
	}
	fn(&g.prs[i])
}

// headOf is the current head sha of open PR n.
func (g *fakeGitHub) headOf(t testing.TB, n int) string {
	t.Helper()
	var sha string
	g.edit(t, n, func(p *forgePR) { sha = p.SHA })
	return sha
}

func (g *fakeGitHub) merge(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	body["number"] = r.PathValue("n")
	g.mu.Lock()
	g.merges = append(g.merges, body)
	if i := g.indexLocked(body["number"]); i >= 0 {
		g.prs = slices.Delete(g.prs, i, i+1) // merged: no longer open
	}
	g.mu.Unlock()
	g.json(w, http.StatusOK, map[string]any{"merged": true, "sha": body["sha"], "message": "Pull Request successfully merged"})
}

// updateBranch is PUT /pulls/{n}/update-branch: it refuses a stale
// expected_head_sha and a conflicting PR with a 422, and otherwise merges the
// base into the head (a new head sha, a clean state) and answers 202.
func (g *fakeGitHub) updateBranch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExpectedHeadSHA string `json:"expected_head_sha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	n := r.PathValue("n")
	g.updates = append(g.updates, map[string]string{"number": n, "expected_head_sha": body.ExpectedHeadSHA})
	i := g.indexLocked(n)
	switch {
	case i < 0:
		g.json(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	case g.prs[i].SHA != body.ExpectedHeadSHA:
		g.json(w, http.StatusUnprocessableEntity, map[string]any{"message": "Expected head sha didn't match current head ref."})
	case g.prs[i].UpdateConflict:
		g.json(w, http.StatusUnprocessableEntity, map[string]any{"message": "merge conflict between base and head"})
	default:
		g.heads++
		g.prs[i].SHA, g.prs[i].State = fmt.Sprintf("%040x", 0xa0000000+g.heads), "clean"
		g.json(w, http.StatusAccepted, map[string]any{"message": "Updating pull request branch."})
	}
}

// count is how many requests were made as exactly call ("GET /repos/...").
func (g *fakeGitHub) count(call string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c == call {
			n++
		}
	}
	return n
}

// updateCalls is the (number, expected_head_sha) of every update-branch PUT.
func (g *fakeGitHub) updateCalls() []map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.updates)
}

func (g *fakeGitHub) snapshot() (calls []string, mints int, merges []map[string]string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.calls), g.mints, slices.Clone(g.merges)
}

// writeForgeKey writes a fresh RSA App key (PKCS#8 PEM) and returns its path
// and public half.
func writeForgeKey(t testing.TB, dir string) (string, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "app-key.pem")
	writeFile(t, path, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), 0o600)
	return path, &key.PublicKey
}

// forgeHubRepos pins hubRepoName to the local bare upstream through a
// --repos-config, so the hub knows the repository before anything registers.
func forgeHubRepos(e *Env, dolt *DoltServer, upstream string) string {
	e.t.Helper()
	path := filepath.Join(e.Root, "repos.toml")
	writeFile(e.t, path, fmt.Sprintf("[[repos]]\nrepo_name = %q\ngit_remote_url = %q\ndefault_branch = \"main\"\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"app\"\n",
		hubRepoName, upstream, dolt.Port), 0o600)
	return path
}

// waitHubRepo waits until the hub lists hubRepoName.
func waitHubRepo(t testing.TB, s *Server) {
	t.Helper()
	WaitFor(t, hubWait, "the hub to list "+hubRepoName, func() bool {
		code, body := hubCall(t, s, http.MethodGet, "/api/v1/repos", s.Token, nil)
		return code == http.StatusOK && strings.Contains(string(body), hubRepoName)
	})
}

// closeoutAuditOutcomes is the outcome of every pr.closeout.run audit row.
func closeoutAuditOutcomes(t testing.TB, s *Server) []string {
	t.Helper()
	code, body := hubCall(t, s, http.MethodGet, "/api/v1/audit?action=pr.closeout.run", s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d %s", code, body)
	}
	var out struct {
		Entries []struct {
			Outcome string `json:"outcome"`
			Reason  string `json:"reason"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode audit %s: %v", body, err)
	}
	var outcomes []string
	for _, e := range out.Entries {
		outcomes = append(outcomes, e.Outcome+":"+e.Reason)
	}
	return outcomes
}

// TestITHubServerForgeIsPureGoHTTP: a lotan-server with a [forge] GitHub App
// lists pull requests, closes one out and merges another over REST alone: no
// mirror clone for a listing, no gh ever executed, the closeout archives the
// OpenSpec change and merges main into the PR branch in the upstream
// repository without running the branch's .lotan/scripts/openspec_archive.py,
// and the release train refuses a capability merge until its window opens.
func TestITHubServerForgeIsPureGoHTTP(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=release-train-capability-gate
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-07",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Server-enforced approvals, holds, and untrusted-repo isolation",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Release-train capability gate and PR classification",
		},
		Invariant: "wiring:server-forge-pure-go-http",
	})
	e := NewEnv(t)
	// Poisoned: the hub must never run gh.
	e.InstallShim("gh", &GhState{})
	dolt := StartDolt(t)

	// The upstream: main, a PR branch adding an active OpenSpec change, then
	// main moving on so the closeout has something to merge. The branch also
	// carries an executable .lotan/scripts/openspec_archive.py that leaves a
	// marker and fails if it is ever run.
	scriptMarker := filepath.Join(e.Root, "archive-script-ran")
	e.Git("checkout", "--quiet", "-b", "feature/widget")
	writeFile(t, filepath.Join(e.Repo, "openspec", "changes", "widget", "proposal.md"), "# widget\n", 0o644)
	writeFile(t, filepath.Join(e.Repo, "widget.txt"), "widget\n", 0o644)
	writeFile(t, filepath.Join(e.Repo, ".lotan", "scripts", "openspec_archive.py"),
		fmt.Sprintf("#!/bin/sh\necho ran > %q\nexit 1\n", scriptMarker), 0o755)
	e.Git("add", ".")
	e.Git("commit", "--quiet", "-m", "feat: widget")
	e.Git("push", "--quiet", "origin", "feature/widget")
	widgetSHA := e.Git("rev-parse", "HEAD")
	e.Git("checkout", "--quiet", "main")
	e.Git("checkout", "--quiet", "-b", "feature/capability")
	writeFile(t, filepath.Join(e.Repo, "capability.txt"), "capability\n", 0o644)
	e.Git("add", ".")
	e.Git("commit", "--quiet", "-m", "feat: a new capability")
	e.Git("push", "--quiet", "origin", "feature/capability")
	capabilitySHA := e.Git("rev-parse", "HEAD")
	e.Git("checkout", "--quiet", "main")
	writeFile(t, filepath.Join(e.Repo, "main-moved.txt"), "main moved\n", 0o644)
	e.Git("add", ".")
	e.Git("commit", "--quiet", "-m", "chore: main moves on")
	e.Git("push", "--quiet", "origin", "main")
	mainSHA := e.Git("rev-parse", "HEAD")

	keyPath, pub := writeForgeKey(t, e.Root)
	gh := newFakeGitHub(t, pub, []forgePR{
		{Number: 1, Title: "fix: widget", Ref: "feature/widget", SHA: widgetSHA},
		{Number: 2, Title: "feat: a new capability", Ref: "feature/capability", SHA: capabilitySHA},
	})
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf("[forge]\napp_id = %d\ninstallation_id = %d\nprivate_key_file = %q\napi_url = %q\ntimeout = \"10s\"\n",
		forgeAppID, forgeInstallationID, keyPath, gh.URL), 0o600)
	s := e.StartServer("--repos-config", forgeHubRepos(e, dolt, e.Origin), "--supervisor-config", supCfg)
	waitHubRepo(t, s)
	workspaces := filepath.Join(e.Root, "hub", "workspaces")

	// 1. Listing: App JWT -> installation token -> REST, no mirror clone.
	code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/prs", s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /prs = %d %s, want 200", code, body)
	}
	var listed struct {
		PRs []struct {
			Number         int    `json:"number"`
			Classification string `json:"classification"`
			ChecksState    string `json:"checksState"`
		} `json:"prs"`
	}
	if err := json.Unmarshal(body, &listed); err != nil || len(listed.PRs) != 2 ||
		listed.PRs[0].Number != 1 || listed.PRs[1].Number != 2 || listed.PRs[1].Classification != "capability" || listed.PRs[1].ChecksState != "SUCCESS" {
		t.Fatalf("GET /prs = %s (%v), want PRs #1 and #2 (capability, green)", body, err)
	}
	if _, mints, _ := gh.snapshot(); mints != 1 {
		t.Errorf("the fake GitHub minted %d installation tokens, want 1 (App JWT verified)", mints)
	}
	if entries, err := os.ReadDir(workspaces); err == nil && len(entries) != 0 {
		t.Errorf("--workspace-dir holds %d entries after a listing, want no mirror clone", len(entries))
	}

	// A fresh repository starts in the patch-only default, and the release
	// train reports the capability PR as held.
	var train struct {
		Mode            string `json:"mode"`
		ForgeConfigured bool   `json:"forgeConfigured"`
		HeldPRs         []struct {
			Number int `json:"number"`
		} `json:"heldPrs"`
	}
	if code, body = hubCall(t, s, http.MethodGet, hubRepoPath+"/release-train", s.Token, nil); code != http.StatusOK {
		t.Fatalf("GET /release-train = %d %s, want 200", code, body)
	}
	if err := json.Unmarshal(body, &train); err != nil || train.Mode != "patch-only" || !train.ForgeConfigured ||
		len(train.HeldPRs) != 1 || train.HeldPRs[0].Number != 2 {
		t.Fatalf("GET /release-train = %s (%v), want the patch-only default holding only #2", body, err)
	}

	// 2. Closeout (in the patch-only default): async 202, then the archive
	// and the main merge land on the upstream PR branch.
	code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/1/closeout", s.Token, map[string]string{"headSha": widgetSHA})
	if code != http.StatusAccepted {
		t.Fatalf("POST /prs/1/closeout = %d %s, want 202", code, body)
	}
	WaitFor(t, hubWait, "the pr.closeout.run audit row", func() bool { return len(closeoutAuditOutcomes(t, s)) > 0 })
	if got := closeoutAuditOutcomes(t, s); len(got) != 1 || got[0] != "ok:" {
		t.Fatalf("pr.closeout.run audit outcomes %v, want one ok", got)
	}
	upstream := func(args ...string) string { return e.Git(append([]string{"--git-dir", e.Origin}, args...)...) }
	tree := upstream("ls-tree", "-r", "--name-only", "feature/widget")
	if strings.Contains(tree, "openspec/changes/widget/") || !strings.Contains(tree, "-widget/proposal.md") ||
		!strings.Contains(tree, "main-moved.txt") || !strings.Contains(tree, "widget.txt") {
		t.Errorf("upstream feature/widget tree after closeout:\n%s\nwant the change archived, main merged and the feature kept", tree)
	}
	upstream("merge-base", "--is-ancestor", mainSHA, "feature/widget")
	if got := upstream("rev-parse", "main"); got != mainSHA {
		t.Errorf("upstream main moved to %s, want it untouched at %s", got, mainSHA)
	}
	if entries, err := os.ReadDir(workspaces); err != nil || len(entries) == 0 {
		t.Errorf("--workspace-dir after the closeout: %v entries (%v), want the mirror", len(entries), err)
	}

	// The held capability PR is closed out too in patch-only (prepared, never
	// merged).
	code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/2/closeout", s.Token, map[string]string{"headSha": capabilitySHA})
	if code != http.StatusAccepted {
		t.Fatalf("POST /prs/2/closeout (held capability PR, patch-only) = %d %s, want 202", code, body)
	}
	WaitFor(t, hubWait, "the held capability PR's pr.closeout.run audit row", func() bool { return len(closeoutAuditOutcomes(t, s)) > 1 })
	if got := closeoutAuditOutcomes(t, s); len(got) != 2 || got[0] != "ok:" || got[1] != "ok:" {
		t.Fatalf("pr.closeout.run audit outcomes %v, want two ok", got)
	}
	if _, _, merges := gh.snapshot(); len(merges) != 0 {
		t.Fatalf("a closeout merged a pull request on GitHub: %v", merges)
	}

	// 3. Merge: refused 409 for a capability PR in patch-only (no REST merge
	// call), merged with the reviewed sha once the window opens.
	merge := func() (int, []byte) {
		return hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/2/merge", s.Token, map[string]string{"headSha": capabilitySHA})
	}
	if code, body = merge(); code != http.StatusConflict || !strings.Contains(string(body), "release-train-blocked") {
		t.Fatalf("patch-only capability merge = %d %s, want 409 release-train-blocked", code, body)
	}
	if _, _, merges := gh.snapshot(); len(merges) != 0 {
		t.Fatalf("the refused merge reached GitHub: %v", merges)
	}
	if code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/open", s.Token, map[string]string{"note": "window"}); code != http.StatusOK {
		t.Fatalf("POST release-train/open = %d %s, want 200", code, body)
	}
	if code, body = merge(); code != http.StatusOK {
		t.Fatalf("capability merge after the window opened = %d %s, want 200", code, body)
	}
	_, _, merges := gh.snapshot()
	if len(merges) != 1 || merges[0]["number"] != "2" || merges[0]["sha"] != capabilitySHA || merges[0]["merge_method"] != "squash" {
		t.Errorf("REST merges %v, want one squash PUT of #2 pinned to %s", merges, capabilitySHA)
	}
	if calls, _, _ := gh.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "unhandled") }) {
		t.Errorf("the hub made REST calls the fake does not serve: %v", calls)
	}

	// Neither gh nor the branch's archive script ran at any point.
	var shim GhState
	e.ReadShimState("gh", &shim)
	if len(shim.Calls) != 0 {
		t.Errorf("lotan-server ran gh %d times: %v", len(shim.Calls), shim.Calls)
	}
	if b, err := os.ReadFile(scriptMarker); err == nil {
		t.Errorf("the closeout executed the branch's .lotan/scripts/openspec_archive.py:\n%s", b)
	}
}

// ---- IT-HUB-10 --------------------------------------------------------------

// leaseAgent writes the worker command of a multi-bead lease scenario: an
// executable named pi that records the run it was started for in
// <dir>/starts, holds its pane until the scenario creates <dir>/finish-<run>,
// then closes that bead in the bd shim and exits.
func leaseAgent(e *Env, dir string) string {
	e.t.Helper()
	path := filepath.Join(dir, "pi")
	writeFile(e.t, path, fmt.Sprintf(`#!/bin/sh
dir=%s
echo "$LOTAN_RUN" >> "$dir/starts"
# Polls: this is the agent standing in for pi, not the scenario's Go code.
while [ ! -e "$dir/finish-$LOTAN_RUN" ]; do sleep 0.05; done
bd close "$LOTAN_RUN"
`, shellQuote(dir)), 0o755)
	return path
}

// agentStarted reports whether the lease agent in dir started for run.
func agentStarted(dir, run string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "starts"))
	return err == nil && slices.Contains(strings.Fields(string(b)), run)
}

// hubDrainCloseout is the closeout the hub's drain API reports for epic (nil
// when none, or when the drain is gone).
func hubDrainCloseout(t testing.TB, s *Server, epic string) *hubpb.DrainCloseout {
	t.Helper()
	var list hubpb.HubDrainList
	hubGet(t, s, hubRepoPath+"/drains", &list)
	for _, d := range list.GetDrains() {
		if d.GetBeadId() == epic {
			return d.GetCloseout()
		}
	}
	return nil
}

// leasesOf is every lease the hub holds or held for bead.
func leasesOf(t testing.TB, s *Server, bead string) []*hubpb.LeaseInfo {
	t.Helper()
	var list hubpb.LeaseList
	hubGet(t, s, "/api/v1/leases?state=all", &list)
	var out []*hubpb.LeaseInfo
	for _, l := range list.GetLeases() {
		if l.GetBeadId() == bead {
			out = append(out, l)
		}
	}
	return out
}

// TestITHubPostMergeTwoPhaseCloseout: a hub-drained epic with a pre-merge
// child, a post-merge child and that child's blocked dependent closes in two
// phases. The hub leases only the pre-merge child (onto epic/<id>); once it
// closes the closeout runner opens the one integration pull request and, once
// it is squash-merged (its branch kept), moves the drain's closeout to
// post-merge without closing the epic. Only then are the post-merge child and
// its dependent leased, each targeting main, and the epic closes once they
// have, with no second integration pull request.
func TestITHubPostMergeTwoPhaseCloseout(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-10",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/admission/spec.md#Post-merge epic children wait for `epic/<id>` integration and target `base_ref`",
			"openspec/specs/lotan/admission/spec.md#Two-phase epic closeout integrates `epic/<id>` before closing post-merge children",
		},
		RegressionBead: "lotan-5k1e",
	})
	const (
		epic      = "app-5"
		preMerge  = "app-5.1"
		postMerge = "app-5.2"
		dependent = "app-5.3"
		epicRef   = "epic/" + epic
	)
	e := NewEnv(t)
	dolt := StartDolt(t,
		DoltIssue{ID: epic, Title: "Ship the platform", IssueType: "epic", Priority: 1},
		DoltIssue{ID: preMerge, Title: "Build the service", Parent: epic, Priority: 1},
		DoltIssue{ID: postMerge, Title: "Enable the main-only workflow", Parent: epic, Priority: 1, Labels: []string{"post-merge"}},
		DoltIssue{ID: dependent, Title: "Pin the main-built digest", Parent: epic, Priority: 1, Blockers: []string{postMerge}},
	)
	// The worker's own bd holds each bead as the hub claims it.
	p := 1
	var mine []BdBead
	for _, id := range []string{preMerge, postMerge, dependent} {
		mine = append(mine, BdBead{Record: beads.Record{
			ID: id, Title: id, Status: beads.StatusInProgress, IssueType: "task", Priority: &p, Parent: epic,
		}, Assignee: "lotan-hub"})
	}
	e.InstallShim("bd", &BdState{Actor: "itest", EnforceActor: true, Beads: mine})

	keyPath, pub := writeForgeKey(t, e.Root)
	gh := newFakeGitHub(t, pub, nil)
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf("[forge]\napp_id = %d\ninstallation_id = %d\nprivate_key_file = %q\napi_url = %q\ntimeout = \"10s\"\n",
		forgeAppID, forgeInstallationID, keyPath, gh.URL), 0o600)
	s := e.StartServer("--strict-worker-auth", "--repos-config", forgeHubRepos(e, dolt, e.Origin), "--supervisor-config", supCfg,
		"--dispatch-interval", "200ms", "--closeout-interval", "200ms")
	tokenFile := filepath.Join(e.Root, "worker.token")
	writeFile(t, tokenFile, mintWorkerToken(t, s, "w1", hubRepoName)+"\n", 0o600)
	agentDir := filepath.Join(e.Root, "agent")
	hubLoop{e: e, Address: s.Addr, TokenFile: tokenFile, Worker: true, Dolt: dolt,
		WorkerCommand: []string{leaseAgent(e, agentDir)}}.configure()
	installLifecycle(e)

	// The pre-merge work has already landed on epic/app-5, one commit ahead
	// of main.
	e.Git("checkout", "--quiet", "-b", epicRef)
	writeFile(t, filepath.Join(e.Repo, "service.txt"), "service\n", 0o644)
	e.Git("add", "service.txt")
	e.Git("commit", "--quiet", "-m", "feat: build the service")
	e.Git("push", "--quiet", "origin", epicRef)
	epicTip := e.Git("rev-parse", "HEAD")
	e.Git("checkout", "--quiet", "main")

	hubLoop{e: e, Interval: "0.2"}.start("lotan loop (worker)")
	waitClient(t, s, "the worker to register", func(c *hubpb.ClientInfo) bool { return c.GetMode() == "worker" })
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/drains", s.Token, &hubpb.HubDrainAddRequest{BeadId: epic}); code != http.StatusCreated {
		t.Fatalf("POST %s/drains = %d %s, want 201", hubRepoPath, code, body)
	}
	finish := func(run string) {
		t.Helper()
		WaitFor(t, hubWait, "the worker to start "+run, func() bool { return agentStarted(agentDir, run) })
		writeFile(t, filepath.Join(agentDir, "finish-"+run), "", 0o600)
		leaseWith(t, s, run, 1, "released", "completed")
	}

	// 1. Only the pre-merge child is leased, onto the epic's integration
	// branch; when it closes the hub opens epic/app-5 -> main and holds.
	first := leaseWith(t, s, preMerge, 1, "active", "")
	if first.GetTargetBranch() != "" || first.GetDrainEpic() != epic {
		t.Fatalf("lease of %s = %v, want drain epic %s and no target branch (epic/%s)", preMerge, first, epic, epic)
	}
	finish(preMerge)
	WaitFor(t, hubWait, "the closeout runner to open the integration PR", func() bool {
		c := hubDrainCloseout(t, s, epic)
		return c != nil && c.GetStage() == "pr-open"
	})
	prs := gh.pullsOf(epicRef)
	if len(prs) != 1 || prs[0].Merged {
		t.Fatalf("pull requests from %s = %+v, want one open integration PR", epicRef, prs)
	}
	for _, id := range []string{postMerge, dependent} {
		if got := leasesOf(t, s, id); len(got) != 0 {
			t.Fatalf("%s was leased before %s merged: %v", id, epicRef, got)
		}
	}

	// 2. GitHub squash-merges it into main and keeps the branch: the closeout
	// moves to post-merge with the merge facts; the epic stays open.
	up := filepath.Join(e.Root, "upstream")
	e.run(e.Root, "git", "clone", "--quiet", e.Origin, up)
	e.run(up, "git", "merge", "--quiet", "--squash", "origin/"+epicRef)
	e.run(up, "git", "commit", "--quiet", "-m", "feat: ship the platform (#100)")
	e.run(up, "git", "push", "--quiet", "origin", "main")
	mergeSHA := e.run(up, "git", "rev-parse", "HEAD")
	gh.update(epicRef, func(p *forgePR) { p.SHA, p.Merged, p.MergeSHA = epicTip, true, mergeSHA })
	var closeout *hubpb.DrainCloseout
	WaitFor(t, hubWait, "the drain's closeout to reach post-merge", func() bool {
		closeout = hubDrainCloseout(t, s, epic)
		return closeout != nil && closeout.GetStage() == "post-merge"
	})
	if int(closeout.GetPrNumber()) != prs[0].Number || closeout.GetMergeSha() != mergeSHA {
		t.Fatalf("post-merge closeout = %v, want PR #%d merged at %s", closeout, prs[0].Number, mergeSHA)
	}
	if is, _ := dolt.Issue(epic); is.Status == "closed" {
		t.Fatalf("%s closed over its open post-merge children", epic)
	}

	// 3. The post-merge child, then its dependent, are leased onto main; the
	// last one closing closes the epic and ends the drain.
	for _, id := range []string{postMerge, dependent} {
		l := leaseWith(t, s, id, 1, "active", "")
		if l.GetTargetBranch() != "main" || l.GetDrainEpic() != epic {
			t.Fatalf("lease of %s = %v, want target branch main under drain epic %s", id, l, epic)
		}
		finish(id)
	}
	WaitFor(t, hubWait, "the hub to close "+epic+" and end its drain", func() bool {
		is, _ := dolt.Issue(epic)
		return is.Status == "closed" && len(hubDrainIDs(t, s)) == 0
	})
	if prs := gh.pullsOf(epicRef); len(prs) != 1 {
		t.Errorf("pull requests from %s = %+v, want the one integration PR, never a second over the kept branch", epicRef, prs)
	}
	if calls, _, _ := gh.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "unhandled") }) {
		t.Errorf("the hub made REST calls the fake does not serve: %v", calls)
	}
}

// ---- IT-HUB-11 --------------------------------------------------------------

// gatePR is the part of a pull request view the release-train scenario reads.
type gatePR struct {
	Number           int    `json:"number"`
	HeadSHA          string `json:"headSha"`
	Classification   string `json:"classification"`
	MergeAllowed     bool   `json:"mergeAllowed"`
	BlockedReason    string `json:"blockedReason"`
	MergeStateStatus string `json:"mergeStateStatus"`
	ReadyToMerge     bool   `json:"readyToMerge"`
	NotReadyReason   string `json:"notReadyReason"`
	IsDependency     bool   `json:"isDependency"`
	DepBumpKind      string `json:"depBumpKind"`
	SyncStatus       string `json:"syncStatus"`
	SyncError        string `json:"syncError"`
}

// gateTrain is GET /release-train.
type gateTrain struct {
	Mode          string   `json:"mode"`
	LastMajorTag  string   `json:"lastMajorTag"`
	ReleaseHold   bool     `json:"releaseHold"`
	HeldPRs       []gatePR `json:"heldPrs"`
	DependencyPRs []gatePR `json:"dependencyPrs"`
}

func gateNumbers(prs []gatePR) []int {
	out := make([]int, 0, len(prs))
	for _, p := range prs {
		out = append(out, p.Number)
	}
	return out
}

func gateFind(prs []gatePR, n int) (gatePR, bool) {
	i := slices.IndexFunc(prs, func(p gatePR) bool { return p.Number == n })
	if i < 0 {
		return gatePR{}, false
	}
	return prs[i], true
}

// gateError is the {"error": code} of a refused hub request.
func gateError(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error
}

// gateAuditRow is one hub_action_audit row.
type gateAuditRow struct {
	ActorRole string          `json:"actorRole"`
	Target    string          `json:"target"`
	Outcome   string          `json:"outcome"`
	Reason    string          `json:"reason"`
	Detail    json.RawMessage `json:"detail"`
}

// gateAudit is the audit rows of action.
func gateAudit(t testing.TB, s *Server, action string) []gateAuditRow {
	t.Helper()
	var out struct {
		Entries []gateAuditRow `json:"entries"`
	}
	hubGetJSON(t, s, "/api/v1/audit?action="+action, &out)
	return out.Entries
}

// TestITHubReleaseTrainCapabilityGateBranchSyncAndDependencies: a real
// lotan-server with a [forge], a watching [release_train] with a short
// branch-sync interval and a [dependencies] table, over a loopback fake GitHub
// and a bare upstream repository, starts in patch-only and splits the held
// feat: and major Release Please PRs from the Renovate/Dependabot ones; merges
// Patch and Minor Release Please PRs but never a Major one; lets a human admin
// (never a supervisor) merge one green, clean, held PR directly without
// leaving patch-only; keeps held feat: PRs up to date with
// PUT /pulls/{n}/update-branch (never a Release Please or dependency PR),
// backing off a conflicting (head, base) pair; and returns silently to
// patch-only when a new .0 release is tagged upstream.
func TestITHubReleaseTrainCapabilityGateBranchSyncAndDependencies(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-11",
		Boundary: "hub",
		// The change release-train-capability-gate also ADDs the requirements
		// "Server-side continuous branch sync for held pull requests" and
		// "Configurable pending dependency-update pull request view" to this
		// spec; bind them here once its archive lands them in the canonical
		// spec (itaudit resolves SpecRefs against openspec/specs only).
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Release-train capability gate and PR classification",
		},
		Invariant: "wiring:server-release-train-branch-sync-and-dependency-prs",
	})
	e := NewEnv(t)
	// Poisoned: the hub must never run gh.
	e.InstallShim("gh", &GhState{})
	dolt := StartDolt(t)

	keyPath, pub := writeForgeKey(t, e.Root)
	sha := func(n int) string { return fmt.Sprintf("%040x", 0xc0de0000+n) }
	const rpRef = "release-please--branches--main"
	gh := newFakeGitHub(t, pub, []forgePR{
		{Number: 1, Title: "feat: direct merge candidate", Ref: "feature/direct", SHA: sha(1), CI: "pending"},
		{Number: 2, Title: "feat: kept current", Ref: "feature/current", SHA: sha(2), State: "behind"},
		{Number: 3, Title: "feat: conflicts with main", Ref: "feature/conflict", SHA: sha(3), State: "behind", UpdateConflict: true},
		{Number: 4, Title: "chore(main): release 1.0.0", Ref: rpRef, SHA: sha(4), State: "behind", Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}},
		{Number: 5, Title: "chore(main): release 0.14.1", Ref: rpRef + "--components--a", SHA: sha(5), State: "behind", Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}},
		{Number: 6, Title: "chore(main): release 0.14.0", Ref: rpRef + "--components--b", SHA: sha(6), Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}},
		{Number: 7, Title: "chore(deps): update dependency foo to v2 (major)", Ref: "renovate/foo-2.x", SHA: sha(7), State: "behind", Author: "renovate[bot]"},
		{Number: 8, Title: "Bump bar from 1.2.3 to 1.2.4", Ref: "dependabot/go/bar", SHA: sha(8), Author: "dependabot[bot]"},
	})
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[forge]
app_id = %d
installation_id = %d
private_key_file = %q
api_url = %q
timeout = "10s"

[release_train]
watch = true
watch_interval = "300ms"
sync_held_prs = true
sync_interval = "300ms"

[dependencies]
authors = ["renovate[bot]", "dependabot[bot]"]
`, forgeAppID, forgeInstallationID, keyPath, gh.URL), 0o600)
	s := e.StartServer("--repos-config", forgeHubRepos(e, dolt, e.Origin), "--supervisor-config", supCfg)
	waitHubRepo(t, s)

	train := func() gateTrain {
		t.Helper()
		var out gateTrain
		hubGetJSON(t, s, hubRepoPath+"/release-train", &out)
		return out
	}
	prs := func(kind string) []gatePR {
		t.Helper()
		path := hubRepoPath + "/prs"
		if kind != "" {
			path += "?kind=" + kind
		}
		var out struct {
			PRs []gatePR `json:"prs"`
		}
		hubGetJSON(t, s, path, &out)
		return out.PRs
	}
	// post POSTs body to a repository path as token.
	post := func(token, path string, body any) (int, []byte) {
		t.Helper()
		return hubCall(t, s, http.MethodPost, hubRepoPath+path, token, body)
	}
	merge := func(token string, n int, override bool) (int, []byte) {
		t.Helper()
		return post(token, "/prs/"+strconv.Itoa(n)+"/merge", map[string]any{"headSha": gh.headOf(t, n), "override": override})
	}
	wantMerged := func(want ...string) {
		t.Helper()
		_, _, merges := gh.snapshot()
		var got []string
		for _, m := range merges {
			if m["sha"] == "" || m["merge_method"] != "squash" {
				t.Errorf("REST merge %v, want a squash PUT pinned to a head sha", m)
			}
			got = append(got, m["number"])
		}
		if !slices.Equal(got, want) {
			t.Fatalf("REST merges of PRs %v, want %v", got, want)
		}
	}

	// 1. A fresh repository is in the patch-only default, and one
	// GET /release-train splits the held PRs (feat: and the Major Release
	// Please PR) from the pending dependency PRs, with their bump kinds.
	rt := train()
	if rt.Mode != "patch-only" || rt.LastMajorTag != "" || rt.ReleaseHold {
		t.Fatalf("fresh release train = %+v, want the patch-only default, no tag, no hold", rt)
	}
	if got := gateNumbers(rt.HeldPRs); !slices.Equal(got, []int{1, 2, 3, 4}) {
		t.Fatalf("heldPrs = %v, want the feat: PRs #1-#3 and the Major Release Please PR #4", got)
	}
	if got := gateNumbers(rt.DependencyPRs); !slices.Equal(got, []int{7, 8}) {
		t.Fatalf("dependencyPrs = %v, want the Renovate #7 and Dependabot #8 PRs", got)
	}
	if p, _ := gateFind(rt.HeldPRs, 1); p.Classification != "capability" || p.BlockedReason != "capability_not_allowed" || p.ReadyToMerge || p.NotReadyReason == "" {
		t.Errorf("held feat: PR #1 = %+v, want capability, not allowed, not ready while CI is pending", p)
	}
	if p, _ := gateFind(rt.HeldPRs, 4); p.Classification != "release-major" || p.BlockedReason != "major_release_requires_human" {
		t.Errorf("held PR #4 = %+v, want the Major Release Please PR gated to a human", p)
	}
	for n, bump := range map[int]string{7: "major", 8: "patch"} {
		if p, _ := gateFind(rt.DependencyPRs, n); !p.IsDependency || p.DepBumpKind != bump {
			t.Errorf("dependency PR #%d = %+v, want a %s bump", n, p, bump)
		}
	}
	if got := gateNumbers(prs("held")); !slices.Equal(got, []int{1, 2, 3, 4}) {
		t.Errorf("GET /prs?kind=held = %v, want #1-#4", got)
	}
	if got := gateNumbers(prs("dependencies")); !slices.Equal(got, []int{7, 8}) {
		t.Errorf("GET /prs?kind=dependencies = %v, want #7 and #8", got)
	}
	if code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/prs?kind=bogus", s.Token, nil); code != http.StatusBadRequest {
		t.Errorf("GET /prs?kind=bogus = %d %s, want 400", code, body)
	}

	// 2. Patch and Minor Release Please PRs merge in patch-only; a supervisor
	// may not override the gate.
	for _, n := range []int{5, 6} {
		if code, body := merge(s.Token, n, false); code != http.StatusOK {
			t.Fatalf("patch-only merge of Release Please PR #%d = %d %s, want 200", n, code, body)
		}
	}
	wantMerged("5", "6")
	supToken := func() string {
		code, body := hubCall(t, s, http.MethodPost, "/api/v1/tokens", s.Token, map[string]any{"name": "sup", "role": "supervisor", "repos": []string{hubRepoName}})
		var minted struct {
			Token string `json:"token"`
		}
		if (code != http.StatusOK && code != http.StatusCreated) || json.Unmarshal(body, &minted) != nil || minted.Token == "" {
			t.Fatalf("mint supervisor token = %d %s", code, body)
		}
		return minted.Token
	}()
	if code, body := merge(supToken, 1, true); code != http.StatusForbidden || gateError(body) != "forbidden" {
		t.Fatalf("supervisor override merge = %d %s, want 403 forbidden", code, body)
	}
	var denied int
	for _, row := range gateAudit(t, s, "pr.merge") {
		if row.Outcome == "denied" && row.ActorRole == "supervisor" && row.Target == "#1" {
			denied++
		}
	}
	if denied != 1 {
		t.Errorf("%d denied pr.merge audit rows of the supervisor override of #1, want 1", denied)
	}
	wantMerged("5", "6")

	// 3. A human admin's direct merge (override) needs green CI, a clean
	// branch and no release hold, and leaves the repository in patch-only.
	if code, body := merge(s.Token, 1, true); code != http.StatusConflict || gateError(body) != "ci-pending" {
		t.Fatalf("override merge while CI is pending = %d %s, want 409 ci-pending", code, body)
	}
	if code, body := merge(s.Token, 3, true); code != http.StatusConflict || gateError(body) != "pr-behind" {
		t.Fatalf("override merge of a behind branch = %d %s, want 409 pr-behind", code, body)
	}
	gh.edit(t, 1, func(p *forgePR) { p.CI = "success" })
	if code, body := post(s.Token, "/release-train/holds", map[string]any{"releaseHold": true, "reason": "freeze"}); code != http.StatusOK {
		t.Fatalf("POST release-train/holds = %d %s, want 200", code, body)
	}
	if code, body := merge(s.Token, 1, true); code != http.StatusConflict || gateError(body) != "release-train-blocked" {
		t.Fatalf("override merge under a release hold = %d %s, want 409 release-train-blocked", code, body)
	}
	if code, body := post(s.Token, "/release-train/holds", map[string]any{"releaseHold": false}); code != http.StatusOK {
		t.Fatalf("POST release-train/holds (clear) = %d %s, want 200", code, body)
	}
	wantMerged("5", "6")
	if code, body := merge(s.Token, 1, true); code != http.StatusOK || !strings.Contains(string(body), `"override":true`) {
		t.Fatalf("override merge of a green, clean held PR = %d %s, want 200", code, body)
	}
	wantMerged("5", "6", "1")
	if rt = train(); rt.Mode != "patch-only" {
		t.Errorf("mode after a direct human merge = %q, want to stay patch-only", rt.Mode)
	}
	var overridden int
	for _, row := range gateAudit(t, s, "pr.merge") {
		if row.Outcome == "ok" && row.Target == "#1" && strings.Contains(string(row.Detail), `"override":true`) {
			overridden++
		}
	}
	if overridden != 1 {
		t.Errorf("%d ok pr.merge audit rows record the override of #1, want 1", overridden)
	}

	// 4. The continuous BranchSyncer keeps the behind held feat: PRs current
	// with PUT update-branch pinned to their head, and never touches the
	// Release Please, Renovate or Dependabot PRs.
	updatedOf := func(n int) []string {
		var heads []string
		for _, u := range gh.updateCalls() {
			if u["number"] == strconv.Itoa(n) {
				heads = append(heads, u["expected_head_sha"])
			}
		}
		return heads
	}
	WaitFor(t, hubWait, "the branch syncer to update #2 and try #3", func() bool {
		return len(updatedOf(2)) > 0 && len(updatedOf(3)) > 0
	})
	if got := updatedOf(2); !slices.Equal(got, []string{sha(2)}) {
		t.Fatalf("update-branch of #2 expected heads %v, want one PUT pinned to %s", got, sha(2))
	}
	WaitFor(t, hubWait, "the update of #2 and the conflict of #3 to show in GET /prs", func() bool {
		p2, _ := gateFind(prs(""), 2)
		p3, _ := gateFind(prs(""), 3)
		return p2.SyncStatus == "synced" && p3.SyncStatus == "conflict"
	})
	list := prs("")
	if p2, _ := gateFind(list, 2); p2.HeadSHA == sha(2) || p2.MergeStateStatus != "CLEAN" || !p2.ReadyToMerge {
		t.Errorf("PR #2 after its branch update = %+v, want a new head, clean and ready", p2)
	}
	if p3, _ := gateFind(list, 3); p3.SyncError == "" || p3.MergeStateStatus != "BEHIND" {
		t.Errorf("PR #3 after the conflict = %+v, want the sync error shown on a still-behind branch", p3)
	}
	rt = train()
	if p3, _ := gateFind(rt.HeldPRs, 3); p3.SyncStatus != "conflict" || p3.SyncError == "" {
		t.Errorf("GET /release-train PR #3 = %+v, want syncStatus conflict", p3)
	}
	if p2, _ := gateFind(rt.HeldPRs, 2); p2.SyncStatus != "synced" {
		t.Errorf("GET /release-train PR #2 = %+v, want syncStatus synced", p2)
	}
	// The conflicting (head, base) pair is backed off: further ticks list the
	// open PRs again but never PUT #3 again.
	const listCall = "GET /repos/org/app/pulls"
	ticks := gh.count(listCall)
	WaitFor(t, hubWait, "three more branch-sync ticks", func() bool { return gh.count(listCall) >= ticks+3 })
	if got := updatedOf(3); !slices.Equal(got, []string{sha(3)}) {
		t.Errorf("update-branch of conflicting #3 expected heads %v, want exactly one PUT at (%s, base)", got, sha(3))
	}
	for _, n := range []int{4, 5, 6, 7, 8} {
		if got := updatedOf(n); len(got) != 0 {
			t.Errorf("the branch syncer called update-branch on PR #%d (Release Please, dependency or merged): %v", n, got)
		}
	}

	// Manual update-branch: 409 merge-conflict for #3, 409 head-moved for a
	// stale head, 202 pinned to the current head of #2.
	if code, body := post(s.Token, "/prs/3/update-branch", map[string]string{"headSha": gh.headOf(t, 3)}); code != http.StatusConflict || gateError(body) != "merge-conflict" {
		t.Errorf("POST /prs/3/update-branch = %d %s, want 409 merge-conflict", code, body)
	}
	if code, body := post(s.Token, "/prs/2/update-branch", map[string]string{"headSha": sha(2)}); code != http.StatusConflict || gateError(body) != "head-moved" {
		t.Errorf("POST /prs/2/update-branch with a stale head = %d %s, want 409 head-moved", code, body)
	}
	head2 := gh.headOf(t, 2)
	if code, body := post(s.Token, "/prs/2/update-branch", map[string]string{"headSha": head2}); code != http.StatusAccepted || !strings.Contains(string(body), `"updated":true`) {
		t.Errorf("POST /prs/2/update-branch = %d %s, want 202 updated", code, body)
	}
	if got := updatedOf(2); !slices.Equal(got, []string{sha(2), head2}) {
		t.Errorf("update-branch of #2 expected heads %v, want the sync's %s then the manual call's %s", got, sha(2), head2)
	}

	// 2 (cont.). The Major Release Please PR is refused even once the window
	// accepts capabilities.
	if code, body := post(s.Token, "/release-train/open", map[string]string{"note": "window"}); code != http.StatusOK {
		t.Fatalf("POST release-train/open = %d %s, want 200", code, body)
	}
	if code, body := merge(s.Token, 4, false); code != http.StatusConflict || gateError(body) != "release-train-blocked" || !strings.Contains(string(body), "major_release_requires_human") {
		t.Fatalf("merge of the Major Release Please PR in accepting-capabilities = %d %s, want 409 major_release_requires_human", code, body)
	}
	wantMerged("5", "6", "1")

	// 5. A new .0 release tagged upstream silently returns the repository to
	// patch-only: an audit row and the new last_major_tag, no approval card.
	if rt = train(); rt.Mode != "accepting-capabilities" {
		t.Fatalf("mode before the .0 tag = %q, want accepting-capabilities", rt.Mode)
	}
	e.Git("tag", "v0.15.0")
	e.Git("push", "--quiet", "origin", "v0.15.0")
	// The watcher commits the train row before it appends the audit row, in a
	// separate write, so wait for both.
	var closed []gateAuditRow
	WaitFor(t, hubWait, "the release-train watcher to return the repo to patch-only and audit it", func() bool {
		if train().Mode != "patch-only" {
			return false
		}
		closed = gateAudit(t, s, "release_train.auto_close")
		return len(closed) > 0
	})
	if rt = train(); rt.LastMajorTag != "v0.15.0" {
		t.Errorf("lastMajorTag = %q, want v0.15.0", rt.LastMajorTag)
	}
	if len(closed) != 1 || closed[0].ActorRole != "system" || closed[0].Target != "v0.15.0" || closed[0].Outcome != "ok" {
		t.Errorf("release_train.auto_close audit rows = %+v, want one ok system row for v0.15.0", closed)
	}
	var cards struct {
		Approvals []json.RawMessage `json:"approvals"`
	}
	hubGetJSON(t, s, "/api/v1/approvals?hub_repo_id="+url.QueryEscape(hubRepoName), &cards)
	if len(cards.Approvals) != 0 {
		t.Errorf("the silent .0 return opened %d approval cards: %s", len(cards.Approvals), cards.Approvals)
	}

	if calls, _, _ := gh.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "unhandled") }) {
		t.Errorf("the hub made REST calls the fake does not serve: %v", calls)
	}
	var shim GhState
	e.ReadShimState("gh", &shim)
	if len(shim.Calls) != 0 {
		t.Errorf("lotan-server ran gh %d times: %v", len(shim.Calls), shim.Calls)
	}
}

// hubGetJSON is an admin GET that must answer 200, decoded into out.
func hubGetJSON(t testing.TB, s *Server, path string, out any) {
	t.Helper()
	code, body := hubCall(t, s, http.MethodGet, path, s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s, want 200", path, code, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		t.Fatalf("GET %s: decode %s: %v", path, body, err)
	}
}

// ---- IT-HUB-08 --------------------------------------------------------------

// hubSupervisorStream is a thin supervisor's SupervisorConnect stream: it
// acks every command and keeps the wakes it received.
type hubSupervisorStream struct {
	mu    sync.Mutex
	wakes []*hubpb.SupervisorWake
}

// connectHubSupervisor opens a SupervisorConnect stream to s as the admin and
// collects the wakes delivered on it, live or replayed.
func connectHubSupervisor(t testing.TB, s *Server, id string) *hubSupervisorStream {
	t.Helper()
	cc, err := grpc.NewClient(s.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+s.Token))
	t.Cleanup(func() { cancel(); _ = cc.Close() })
	stream, err := hubpb.NewHubServiceClient(cc).SupervisorConnect(ctx)
	if err != nil {
		t.Fatalf("SupervisorConnect: %v", err)
	}
	if err := stream.Send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{
		Hello: &hubpb.SupervisorHello{SupervisorId: id, Host: "itest"},
	}}); err != nil {
		t.Fatalf("SupervisorConnect hello: %v", err)
	}
	sup := &hubSupervisorStream{}
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			cmd := msg.GetCommand()
			if w := cmd.GetWake(); w != nil {
				sup.mu.Lock()
				sup.wakes = append(sup.wakes, w)
				sup.mu.Unlock()
			}
			if err := stream.Send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Reply{
				Reply: &hubpb.SupervisorReply{RequestId: cmd.GetRequestId(), Result: &hubpb.SupervisorReply_Ack{Ack: &hubpb.SupervisorAck{}}},
			}}); err != nil {
				return
			}
		}
	}()
	return sup
}

// wakeFacts is the facts object of a wake's details_json.
func wakeFacts(t testing.TB, w *hubpb.SupervisorWake) map[string]any {
	t.Helper()
	var d struct {
		Facts map[string]any `json:"facts"`
	}
	if err := json.Unmarshal([]byte(w.GetDetailsJson()), &d); err != nil {
		t.Fatalf("wake %s/%s details %q: %v", w.GetFlow(), w.GetKind(), w.GetDetailsJson(), err)
	}
	return d.Facts
}

// snapshot is every wake received so far.
func (h *hubSupervisorStream) snapshot() []*hubpb.SupervisorWake {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.wakes)
}

// waitWake waits for a wake of flow and kind whose facts[fact] equals want.
func (h *hubSupervisorStream) waitWake(t testing.TB, flow, kind, fact, want string) *hubpb.SupervisorWake {
	t.Helper()
	var found *hubpb.SupervisorWake
	WaitFor(t, hubWait, fmt.Sprintf("a %s/%s wake for %s=%s", flow, kind, fact, want), func() bool {
		for _, w := range h.snapshot() {
			if w.GetFlow() == flow && w.GetKind() == kind && wakeFacts(t, w)[fact] == want {
				found = w
				return true
			}
		}
		return false
	})
	return found
}

// swapSymlink atomically repoints link at target, as a mounted secret's
// rotation does.
func swapSymlink(t testing.TB, link, target string) {
	t.Helper()
	tmp := link + ".swap"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

// oidcAlertFeed is a loopback OIDC token endpoint and the HTTP alert feed it
// guards. A client secret ending "-a" mints "tok-a" and one ending "-b" mints
// "tok-b"; the feed refuses "tok-a" with a 401 (after the scenario rotated
// the secret) and serves its one message for "tok-b".
type oidcAlertFeed struct {
	TokenURL, FeedURL string

	// staleSeen closes when the feed first sees the soon-to-be-revoked token;
	// rotate must be closed to let that 401 go out.
	staleSeen chan struct{}
	rotate    chan struct{}

	staleOnce sync.Once
	mu        sync.Mutex
	secrets   []string // client secrets presented at the token endpoint
	sinces    []string // the since of every feed request
	served    int      // feed 200s
}

func newOIDCAlertFeed(t testing.TB, msg map[string]any) *oidcAlertFeed {
	t.Helper()
	f := &oidcAlertFeed{staleSeen: make(chan struct{}), rotate: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
		f.mu.Lock()
		f.secrets = append(f.secrets, secret)
		f.mu.Unlock()
		tok := "tok-" + secret[strings.LastIndexByte(secret, '-')+1:]
		if !ok || id != "itest-oidc-client" || (tok != "tok-a" && tok != "tok-b") {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("GET /feed", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.sinces = append(f.sinces, r.URL.Query().Get("since"))
		f.mu.Unlock()
		switch r.Header.Get("Authorization") {
		case "Bearer tok-a":
			f.staleOnce.Do(func() { close(f.staleSeen) })
			select {
			case <-f.rotate:
			case <-r.Context().Done():
			}
			http.Error(w, "token revoked", http.StatusUnauthorized)
		case "Bearer tok-b":
			f.mu.Lock()
			f.served++
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema": "lotan.supervisor.alerts.feed/v1", "cursor": "cur-1",
				"channels": []any{}, "messages": []any{msg},
			})
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.TokenURL, f.FeedURL = srv.URL+"/token", srv.URL+"/feed"
	return f
}

func (f *oidcAlertFeed) seen() (secrets, sinces []string, served int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.secrets), slices.Clone(f.sinces), f.served
}

// grafanaPayload is a Grafana Unified Alerting webhook delivery of one alert
// (none when fingerprint is empty).
func grafanaPayload(status, fingerprint, summary string) map[string]any {
	alerts := []map[string]any{}
	if fingerprint != "" {
		alerts = append(alerts, map[string]any{
			"status": status, "fingerprint": fingerprint,
			"labels":      map[string]string{"severity": "critical"},
			"annotations": map[string]string{"summary": summary},
		})
	}
	return map[string]any{"receiver": "lotan", "status": status, "alerts": alerts}
}

// hubAuditRows is "outcome:reason" of every audit row of action.
func hubAuditRows(t testing.TB, s *Server, action string) []string {
	t.Helper()
	code, body := hubCall(t, s, http.MethodGet, "/api/v1/audit?action="+action, s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d %s", code, body)
	}
	var out struct {
		Entries []struct{ Outcome, Reason string } `json:"entries"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode audit %s: %v", body, err)
	}
	rows := make([]string, 0, len(out.Entries))
	for _, e := range out.Entries {
		rows = append(rows, e.Outcome+":"+e.Reason)
	}
	return rows
}

// hubFlowStateKeys is the state keys the hub store holds for flowName, read
// through the public hubstore.Store API from the SQLite file of s (a stopped
// or running server).
func hubFlowStateKeys(t testing.TB, s *Server, flowName string) []string {
	t.Helper()
	st, err := hubstore.Open(t.Context(), hubstore.Config{Driver: "sqlite", DSN: s.DBPath})
	if err != nil {
		t.Fatalf("open the hub store: %v", err)
	}
	defer func() { _ = st.Close() }()
	rows, err := st.ListFlowStates(t.Context(), flowName)
	if err != nil {
		t.Fatalf("ListFlowStates %s: %v", flowName, err)
	}
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, r.StateKey)
	}
	return keys
}

// TestITHubAlertsFlowWebhookFeedAndRestart: a lotan-server hosting
// [flows.alerts] polls a loopback OIDC-guarded HTTP feed whose client secret
// is a symlink rotated mid-run, and accepts a Grafana push webhook guarded by
// a per-source secret file. The webhook secret opens only its own route, the
// connected supervisor is woken for a new alert and for a recurring one on an
// open bead, a resolution comments on that bead, and the flow's cursor and
// episode state survive a process restart without repeating a wake.
func TestITHubAlertsFlowWebhookFeedAndRestart(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-08",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Authenticated alert push webhook and recurring-noise re-wake",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Symlink-friendly file and environment secret sourcing for alert feeds and webhooks",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Opt-in server-hosted deterministic supervisor flows and durable flow state",
		},
		Invariant: "resilience:alert-flow-state-survives-restart",
	})
	e := NewEnv(t)
	// bd 1.2's shared-Dolt tracker: an open bead already covers "Disk pressure".
	const noisyBead = "app-noisy1"
	dolt := StartDolt(t, DoltIssue{ID: noisyBead, Title: "Disk pressure on db-1 (needs a bigger volume)", Labels: []string{"source:grafana"}})
	repos := forgeHubRepos(e, dolt, e.Origin)

	secrets := filepath.Join(e.Root, "secrets")
	for name, body := range map[string]string{
		"oidc-client-id": "itest-oidc-client\n", "oidc-secret-a": "oidc-secret-a\n", "oidc-secret-b": "oidc-secret-b\n",
		"wh-a": "itest-webhook-a\n", "wh-b": "itest-webhook-b\n",
	} {
		writeFile(t, filepath.Join(secrets, name), body, 0o600)
	}
	oidcSecret, webhookSecret := filepath.Join(secrets, "oidc-client-secret"), filepath.Join(secrets, "webhook-secret")
	swapSymlink(t, oidcSecret, filepath.Join(secrets, "oidc-secret-a"))
	swapSymlink(t, webhookSecret, filepath.Join(secrets, "wh-a"))

	feed := newOIDCAlertFeed(t, map[string]any{
		"id": "feed-1", "channel_id": "ops", "channel_name": "ops", "timestamp": time.Now().UTC().Format(time.RFC3339),
		"fingerprint": "fp-feed", "severity": "critical", "state": "firing", "title": "Queue depth high on zaphon",
	})
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[flows.alerts]
enabled = true

[alerts]
poll_interval = "1m"
noise_rewake_occurrences = 3
noise_rewake_cooldown = "1m"

[alerts.sources.zaphon]
provider = "custom"
transport = "http"
endpoint = %q
target_repo = %q

[alerts.sources.zaphon.oidc]
token_url = %q
client_id_file = %q
client_secret_file = %q

[alerts.webhooks.grafana]
secret_file = %q
target_repo = %q
`, feed.FeedURL, hubRepoName, feed.TokenURL, filepath.Join(secrets, "oidc-client-id"), oidcSecret, webhookSecret, hubRepoName), 0o600)

	// The repository must be in the hub store before the flow's first poll,
	// which is not retried for a minute: register it with a bare first run.
	first := e.StartServer("--repos-config", repos)
	waitHubRepo(t, first)
	first.Stop()

	// ---- run 1: rotation, token isolation, wakes, resolution ----
	s := e.StartServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg)
	sup := connectHubSupervisor(t, s, "sup-alerts")

	// The feed's first token is revoked; the IdP only honors the rotated
	// secret. Rotate while that 401 is in flight: the retry must re-read the
	// symlink and mint with the new secret, no restart involved.
	select {
	case <-feed.staleSeen:
	case <-time.After(hubWait):
		t.Fatalf("the feed never saw the first OIDC token\n%s", s.Output())
	}
	swapSymlink(t, oidcSecret, filepath.Join(secrets, "oidc-secret-b"))
	close(feed.rotate)
	feedWake := sup.waitWake(t, "alerts", "new-alert", "source", "zaphon")
	if got := wakeFacts(t, feedWake)["title"]; got != "Queue depth high on zaphon" {
		t.Errorf("feed new-alert wake title = %v", got)
	}
	if secretsSeen, _, served := feed.seen(); !slices.Equal(secretsSeen, []string{"oidc-secret-a", "oidc-secret-b"}) || served != 1 {
		t.Errorf("token endpoint saw client secrets %v and the feed served %d times; want a then the rotated b, one poll", secretsSeen, served)
	}

	// Webhook token isolation. An empty alerts array exercises auth only.
	const hook = "/api/v1/alerts/webhook/grafana"
	post := func(path, token string, payload any) (int, string) {
		code, body := hubCall(t, s, http.MethodPost, path, token, payload)
		return code, string(body)
	}
	empty := grafanaPayload("firing", "", "")
	workerToken := mintWorkerToken(t, s, "itest-worker", hubRepoName)
	for _, c := range []struct {
		name, path, method, token string
		want                      int
	}{
		{"its own secret", hook, http.MethodPost, "itest-webhook-a", http.StatusOK},
		{"the admin token", hook, http.MethodPost, s.Token, http.StatusOK},
		{"no token", hook, http.MethodPost, "", http.StatusUnauthorized},
		{"a wrong token", hook, http.MethodPost, "itest-webhook-nope", http.StatusUnauthorized},
		{"another source", "/api/v1/alerts/webhook/other", http.MethodPost, "itest-webhook-a", http.StatusUnauthorized},
		{"another route", "/api/v1/repos", http.MethodGet, "itest-webhook-a", http.StatusUnauthorized},
		{"a worker token", hook, http.MethodPost, workerToken, http.StatusForbidden},
	} {
		var body any
		if c.method == http.MethodPost {
			body = empty
		}
		if code, out := hubCall(t, s, c.method, c.path, c.token, body); code != c.want {
			t.Errorf("%s %s with %s = %d %s, want %d", c.method, c.path, c.name, code, out, c.want)
		}
	}
	// A rotated mount applies live: the old secret dies, the new one works.
	swapSymlink(t, webhookSecret, filepath.Join(secrets, "wh-b"))
	if code, out := post(hook, "itest-webhook-a", empty); code != http.StatusUnauthorized {
		t.Errorf("the rotated-away webhook secret = %d %s, want 401", code, out)
	}
	if code, out := post(hook, "itest-webhook-b", empty); code != http.StatusOK {
		t.Errorf("the rotated webhook secret = %d %s, want 200", code, out)
	}
	rows := hubAuditRows(t, s, "alert.webhook")
	if !slices.Contains(rows, "ok:") || !slices.ContainsFunc(rows, func(r string) bool { return strings.HasPrefix(r, "denied:") }) {
		t.Errorf("alert.webhook audit rows %v, want ok and denied rows", rows)
	}

	// A brand-new alert wakes once; a recurring one on the open bead wakes
	// after three firings.
	fire := func(status, fp, summary string) {
		t.Helper()
		code, out := post(hook, "itest-webhook-b", grafanaPayload(status, fp, summary))
		if code != http.StatusOK || !strings.Contains(out, `"received":1`) {
			t.Fatalf("webhook %s %s = %d %s, want 200 with one alert received", status, fp, code, out)
		}
	}
	fire("firing", "fp-queue", "Queue stuck on ingest")
	sup.waitWake(t, "alerts", "new-alert", "fingerprint", "fp-queue")
	for range 3 {
		fire("firing", "fp-disk", "Disk pressure on db-1")
	}
	noise := sup.waitWake(t, "alerts", "alert-recurring-noise", "bead", noisyBead)
	if noise.GetTarget() != noisyBead || wakeFacts(t, noise)["occurrences_since_wake"] != float64(3) {
		t.Errorf("recurring-noise wake target %q facts %v, want %s after 3 occurrences", noise.GetTarget(), wakeFacts(t, noise), noisyBead)
	}
	for _, w := range sup.snapshot() {
		if w.GetKind() == "new-alert" && wakeFacts(t, w)["fingerprint"] == "fp-disk" {
			t.Errorf("the alert on an open bead raised a new-alert wake: %v", w)
		}
	}
	// Resolution comments on the bead and clears the episode.
	fire("resolved", "fp-disk", "Disk pressure on db-1")
	if !slices.ContainsFunc(dolt.Comments(), func(c string) bool {
		return strings.HasPrefix(c, noisyBead+": ") && strings.Contains(c, "Resolved: Disk pressure on db-1")
	}) {
		t.Errorf("Dolt comments %v, want a resolution note on %s", dolt.Comments(), noisyBead)
	}

	// ---- restart: the flow's state is in the hub store ----
	s.Stop()
	if keys := hubFlowStateKeys(t, s, "alerts"); len(keys) == 0 {
		t.Errorf("the hub store holds no alerts flow state after run 1, want the poll and webhook episodes persisted")
	}
	if strings.Contains(s.Output(), "panic") {
		t.Errorf("run 1 output:\n%s", s.Output())
	}

	s2 := e.StartServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg)
	sup2 := connectHubSupervisor(t, s2, "sup-alerts-2")
	WaitFor(t, hubWait, "the restarted feed poll", func() bool {
		_, sinces, _ := feed.seen()
		return slices.Contains(sinces, "cur-1")
	})
	// The queue alert fires again after the restart: still woken, no repeat.
	// A marker alert proves the wake path is live afterwards.
	if code, out := hubCall(t, s2, http.MethodPost, hook, "itest-webhook-b", grafanaPayload("firing", "fp-queue", "Queue stuck on ingest")); code != http.StatusOK {
		t.Fatalf("post-restart webhook = %d %s", code, out)
	}
	if code, out := hubCall(t, s2, http.MethodPost, hook, "itest-webhook-b", grafanaPayload("firing", "fp-marker", "Marker alert")); code != http.StatusOK {
		t.Fatalf("post-restart webhook = %d %s", code, out)
	}
	sup2.waitWake(t, "alerts", "new-alert", "fingerprint", "fp-marker")
	for _, w := range sup2.snapshot() {
		if w.GetKind() != "new-alert" {
			continue
		}
		if fp := wakeFacts(t, w)["fingerprint"]; fp != "fp-marker" {
			t.Errorf("after the restart an already-woken alert woke again: %v (fingerprint %v)", w, fp)
		}
	}
	if out := s.Output() + s2.Output(); strings.Contains(out, "oidc-secret-") || strings.Contains(out, "itest-webhook-") || strings.Contains(out, "tok-") {
		t.Errorf("lotan-server output leaked a secret:\n%s", out)
	}
}

// ---- IT-HUB-09 --------------------------------------------------------------

// refuseServe runs `lotan-server serve` with a --supervisor-config body and
// no forge, and returns the result. A valid start would block, so ctx bounds
// it.
func refuseServe(ctx context.Context, e *Env, name, supervisorConfig string) Result {
	e.t.Helper()
	dir := filepath.Join(e.Root, name)
	cfg := filepath.Join(dir, "supervisor.toml")
	writeFile(e.t, cfg, supervisorConfig, 0o600)
	return e.Run(ctx, dir, bins.Server, "serve",
		"--listen", "127.0.0.1:0",
		"--token-file", filepath.Join(dir, "token"),
		"--db-dsn", filepath.Join(dir, "hub.sqlite"),
		"--supervisor-config", cfg)
}

// TestITHubServerFlowsFailClosedAndCoexist: an enabled closeout or renovate
// flow without a server forge stops lotan-server with exit 2 before it opens
// its store; with a forge, five server flows (alerts, unblock, closeout,
// renovate, deploy) plus the release-train watcher run together over one
// Dolt, one fake GitHub and one bare upstream. The watcher holds the
// repository in patch-only and raises its approval card while RenovateFlow
// merges the patch-safe Renovate PR and has its capability PR refused by that
// same gate, UnblockFlow admits the blocker of a drained bead into the drain,
// DeployFlow cards a drained deploy bead and, once the operator approves the
// card over the API, the server runs the configured deploy adapter and closes
// the bead, the alert webhook wakes the supervisor, and a PR closeout archives
// and merges on the shared mirror, with no flow failing.
func TestITHubServerFlowsFailClosedAndCoexist(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-09",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Opt-in server-hosted deterministic supervisor flows and durable flow state",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Safe coexistence of server-hosted flows over shared hub backends",
		},
		Invariant: "concurrency:server-flows-share-hub-backends",
	})
	e := NewEnv(t)
	e.InstallShim("gh", &GhState{}) // poisoned: the hub must never run gh

	// ---- fail closed: no forge, no start ----
	for _, flow := range []string{"closeout", "renovate"} {
		res := refuseServe(ctx, e, "refuse-"+flow, "[flows."+flow+"]\nenabled = true\n")
		if res.Code != 2 || !strings.Contains(res.Stderr, "flows."+flow) || !strings.Contains(res.Stderr, "forge") {
			t.Errorf("serve with [flows.%s] and no forge: exit %d, stderr %q; want exit 2 naming the missing forge", flow, res.Code, res.Stderr)
		}
		if _, err := os.Stat(filepath.Join(e.Root, "refuse-"+flow, "hub.sqlite")); err == nil {
			t.Errorf("[flows.%s] without a forge opened the hub store before refusing", flow)
		}
	}

	// ---- the shared backends ----
	// A deploy bead and a drained bead held back by an open blocker.
	const deployBead, gatedBead, blockerBead = "app-deploy", "app-gated", "app-blocker"
	dolt := StartDolt(t,
		DoltIssue{ID: deployBead, Title: "Deploy the widget service", Labels: []string{"deploy"}},
		DoltIssue{ID: gatedBead, Title: "Feature gated on the blocker", Blockers: []string{blockerBead}},
		DoltIssue{ID: blockerBead, Title: "Upstream blocker"},
	)
	// The trusted deploy adapter: a script the server runs directly, which
	// records its run in a marker file.
	deployMarker := filepath.Join(e.Root, "deploy-ran")
	deployScript := filepath.Join(e.Root, "deploy-adapter")
	writeFile(t, deployScript, "#!/bin/sh\nprintf 'deployed\\n' > \"$1\"\n", 0o700)
	// Upstream: PR branch feature/widget carrying an active OpenSpec change,
	// main moving on, and a cut v1.1.0 release.
	e.Git("checkout", "--quiet", "-b", "feature/widget")
	writeFile(t, filepath.Join(e.Repo, "openspec", "changes", "widget", "proposal.md"), "# widget\n", 0o644)
	e.Git("add", ".")
	e.Git("commit", "--quiet", "-m", "feat: widget")
	e.Git("push", "--quiet", "origin", "feature/widget")
	widgetSHA := e.Git("rev-parse", "HEAD")
	e.Git("checkout", "--quiet", "main")
	writeFile(t, filepath.Join(e.Repo, "main-moved.txt"), "main moved\n", 0o644)
	e.Git("add", ".")
	e.Git("commit", "--quiet", "-m", "chore: main moves on")
	e.Git("tag", "v1.1.0")
	e.Git("push", "--quiet", "origin", "main", "v1.1.0")
	mainSHA := e.Git("rev-parse", "HEAD")

	keyPath, pub := writeForgeKey(t, e.Root)
	const (
		patchSHA = "3333333333333333333333333333333333333333"
		capSHA   = "4444444444444444444444444444444444444444"
	)
	gh := newFakeGitHub(t, pub, []forgePR{
		{Number: 1, Title: "fix: widget", Ref: "feature/widget", SHA: widgetSHA},
		{Number: 2, Title: "chore(deps): update module foo from 1.2.3 to 1.2.4", Ref: "renovate/foo", SHA: patchSHA, Author: "renovate[bot]"},
		{Number: 3, Title: "feat(deps): add bar support from 2.1.0 to 2.2.0", Ref: "renovate/bar", SHA: capSHA, Author: "renovate[bot]"},
	})
	webhookSecret := filepath.Join(e.Root, "webhook-secret")
	writeFile(t, webhookSecret, "itest-webhook\n", 0o600)
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[forge]
app_id = %d
installation_id = %d
private_key_file = %q
api_url = %q
timeout = "10s"

[release_train]
watch = true
watch_interval = "1m"

[flows.alerts]
enabled = true
[flows.unblock]
enabled = true
[flows.closeout]
enabled = true
[flows.renovate]
enabled = true
[flows.deploy]
enabled = true

[deploy]
default_adapter = "marker"

[deploy.adapters.marker]
command = [%q, %q]
timeout = "30s"

[alerts.webhooks.grafana]
secret_file = %q
target_repo = %q
`, forgeAppID, forgeInstallationID, keyPath, gh.URL, deployScript, deployMarker, webhookSecret, hubRepoName), 0o600)
	repos := forgeHubRepos(e, dolt, e.Origin)

	// The repository goes into patch-only before the flows start, so the gate
	// every merge meets does not depend on which flow ticks first.
	first := e.StartServer("--repos-config", repos)
	waitHubRepo(t, first)
	if code, body := hubCall(t, first, http.MethodPost, hubRepoPath+"/release-train/holds", first.Token, map[string]any{"patchOnly": true, "reason": "stabilize"}); code != http.StatusOK {
		t.Fatalf("POST release-train/holds = %d %s, want 200", code, body)
	}
	// The deploy bead and the gated bead are drained before the flows start,
	// so their first tick sees them.
	for _, bead := range []string{deployBead, gatedBead} {
		if code, body := hubCall(t, first, http.MethodPost, hubRepoPath+"/drains", first.Token, &hubpb.HubDrainAddRequest{BeadId: bead}); code != http.StatusCreated {
			t.Fatalf("POST %s/drains %s = %d %s, want 201", hubRepoPath, bead, code, body)
		}
	}
	first.Stop()

	// ---- all flows at once ----
	s := e.StartServer("--repos-config", repos, "--supervisor-config", supCfg)
	sup := connectHubSupervisor(t, s, "sup-flows")

	// The watcher saw the new .0 release and recorded it silently in patch-only
	// with a release_train.auto_close audit row and no approval card.
	var train struct {
		Mode             string `json:"mode"`
		LastMajorTag     string `json:"lastMajorTag"`
		PromptApprovalID string `json:"promptApprovalId"`
	}
	WaitFor(t, hubWait, "the watcher to record v1.1.0 on the release train", func() bool {
		code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/release-train", s.Token, nil)
		return code == http.StatusOK && json.Unmarshal(body, &train) == nil && train.LastMajorTag == "v1.1.0"
	})
	if train.Mode != "patch-only" || train.PromptApprovalID != "" {
		t.Errorf("release train after the watcher: %+v, want silent patch-only without a prompt card", train)
	}
	WaitFor(t, hubWait, "the watcher to audit release_train.auto_close for v1.1.0", func() bool {
		for _, row := range gateAudit(t, s, "release_train.auto_close") {
			if row.Target == "v1.1.0" && row.Outcome == "ok" {
				return true
			}
		}
		return false
	})

	// RenovateFlow: the patch-safe PR merges, the capability PR does not.
	store, err := hubstore.Open(t.Context(), hubstore.Config{Driver: "sqlite", DSN: s.DBPath})
	if err != nil {
		t.Fatalf("open the hub store: %v", err)
	}
	defer func() { _ = store.Close() }()
	WaitFor(t, hubWait, "RenovateFlow to settle its tick in hub_flow_state", func() bool {
		rows, err := store.ListFlowStates(t.Context(), "renovate")
		return err == nil && len(rows) > 0
	})
	_, _, merges := gh.snapshot()
	if len(merges) != 1 || merges[0]["number"] != "2" || merges[0]["sha"] != patchSHA {
		t.Errorf("REST merges %v, want only the patch-safe Renovate PR #2 pinned to %s (capability PR #3 held by the release train)", merges, patchSHA)
	}

	// UnblockFlow: the open blocker of the drained gated bead is admitted
	// into the drain.
	WaitFor(t, hubWait, "UnblockFlow to admit "+blockerBead+" into the drain", func() bool {
		var list hubpb.HubDrainList
		hubGet(t, s, hubRepoPath+"/drains", &list)
		return slices.ContainsFunc(list.GetDrains(), func(d *hubpb.HubDrainEntry) bool { return d.GetBeadId() == blockerBead })
	})
	var drained hubpb.HubDrainList
	hubGet(t, s, hubRepoPath+"/drains", &drained)
	var drainedIDs []string
	for _, d := range drained.GetDrains() {
		drainedIDs = append(drainedIDs, d.GetBeadId())
	}
	slices.Sort(drainedIDs)
	if want := []string{blockerBead, deployBead, gatedBead}; !slices.Equal(drainedIDs, want) {
		t.Errorf("hub drains %q, want %q (the blocker admitted beside the two drained beads)", drainedIDs, want)
	}

	// DeployFlow: the drained deploy bead gets a pending card, and nothing
	// runs before a person decides.
	var card struct {
		ApprovalID string
		Status     string
	}
	WaitFor(t, hubWait, "DeployFlow to publish the deploy approval card", func() bool {
		code, body := hubCall(t, s, http.MethodGet, "/api/v1/approvals?kind=deploy", s.Token, nil)
		var out struct {
			Approvals []struct {
				ApprovalID string `json:"approvalId"`
				Status     string `json:"status"`
			} `json:"approvals"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
			return false
		}
		for _, a := range out.Approvals {
			if strings.HasPrefix(a.ApprovalID, "deploy-"+deployBead+"-") {
				card.ApprovalID, card.Status = a.ApprovalID, a.Status
				return true
			}
		}
		return false
	})
	if card.Status != "pending" {
		t.Fatalf("deploy card %s is %q, want pending (require_approval defaults on)", card.ApprovalID, card.Status)
	}
	if _, err := os.Stat(deployMarker); err == nil {
		t.Fatalf("the deploy adapter ran before the card was approved")
	}
	if is, _ := dolt.Issue(deployBead); is.Status != "open" {
		t.Fatalf("deploy bead is %s before approval, want open", is.Status)
	}

	// The operator approves the card: the server runs the adapter and closes
	// the bead.
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+card.ApprovalID+"/decide", s.Token, map[string]string{"decision": "approve", "note": "ship it"}); code != http.StatusOK {
		t.Fatalf("POST approvals/%s/decide = %d %s, want 200", card.ApprovalID, code, body)
	}
	WaitFor(t, hubWait, "the approved deploy to close "+deployBead, func() bool {
		is, _ := dolt.Issue(deployBead)
		return is.Status == "closed"
	})
	if out, err := os.ReadFile(deployMarker); err != nil || string(out) != "deployed\n" {
		t.Errorf("deploy adapter marker = %q, %v; want the adapter to have run", out, err)
	}
	if !slices.ContainsFunc(dolt.Comments(), func(c string) bool {
		return strings.HasPrefix(c, deployBead+": supervisor deploy approval: approval_id="+card.ApprovalID)
	}) {
		t.Errorf("Dolt comments %v, want the operator's approval attested on %s", dolt.Comments(), deployBead)
	}
	if rows := hubAuditRows(t, s, "deploy.exec"); !slices.Equal(rows, []string{"ok:"}) {
		t.Errorf("deploy.exec audit rows %v, want one ok", rows)
	}

	// The alert webhook and a PR closeout run beside the flows.
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/alerts/webhook/grafana", "itest-webhook", grafanaPayload("firing", "fp-coexist", "Coexistence alert")); code != http.StatusOK {
		t.Fatalf("POST alert webhook = %d %s, want 200", code, body)
	}
	sup.waitWake(t, "alerts", "new-alert", "fingerprint", "fp-coexist")
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/1/closeout", s.Token, map[string]string{"headSha": widgetSHA}); code != http.StatusAccepted {
		t.Fatalf("POST /prs/1/closeout = %d %s, want 202", code, body)
	}
	WaitFor(t, hubWait, "the pr.closeout.run audit row", func() bool { return len(closeoutAuditOutcomes(t, s)) > 0 })
	if got := closeoutAuditOutcomes(t, s); len(got) != 1 || got[0] != "ok:" {
		t.Errorf("pr.closeout.run audit outcomes %v, want one ok", got)
	}
	tree := e.Git("--git-dir", e.Origin, "ls-tree", "-r", "--name-only", "feature/widget")
	if strings.Contains(tree, "openspec/changes/widget/") || !strings.Contains(tree, "-widget/proposal.md") || !strings.Contains(tree, "main-moved.txt") {
		t.Errorf("upstream feature/widget tree after the closeout:\n%s\nwant the change archived and main merged", tree)
	}
	e.Git("--git-dir", e.Origin, "merge-base", "--is-ancestor", mainSHA, "feature/widget")

	// Nothing failed, nothing ran gh, and the hub still serves.
	if code, body := hubCall(t, s, http.MethodGet, "/api/v1/repos", s.Token, nil); code != http.StatusOK || !strings.Contains(string(body), hubRepoName) {
		t.Errorf("GET /api/v1/repos after the flows ran = %d %s", code, body)
	}
	for _, bad := range []string{"supervisor flow failed", "panic", "database is locked", "deadlock"} {
		if strings.Contains(s.Output(), bad) {
			t.Errorf("lotan-server output contains %q:\n%s", bad, s.Output())
		}
	}
	var shim GhState
	e.ReadShimState("gh", &shim)
	if len(shim.Calls) != 0 {
		t.Errorf("lotan-server ran gh %d times: %v", len(shim.Calls), shim.Calls)
	}
}

// ---- IT-HUB-15 --------------------------------------------------------------

// waitKind waits for a wake of flow and kind and returns it.
func (h *hubSupervisorStream) waitKind(t testing.TB, flow, kind string) *hubpb.SupervisorWake {
	t.Helper()
	var found *hubpb.SupervisorWake
	WaitFor(t, hubWait, "a "+flow+"/"+kind+" wake", func() bool {
		for _, w := range h.snapshot() {
			if w.GetFlow() == flow && w.GetKind() == kind {
				found = w
				return true
			}
		}
		return false
	})
	return found
}

// hubDefectRow is one defect of GET /api/v1/repos/{repoId}/defects.
type hubDefectRow struct {
	DefectID   string `json:"defectId"`
	HubRepoID  string `json:"hubRepoId"`
	SourceKind string `json:"sourceKind"`
	Severity   string `json:"severity"`
	Status     string `json:"status"`
	Title      string `json:"title"`
	BeadID     string `json:"beadId"`
	SoakID     string `json:"soakId"`
}

// hubDefects is the repository's defect list and breaker state.
type hubDefects struct {
	Status struct {
		StormPaused bool `json:"stormPaused"`
		Halted      bool `json:"halted"`
	} `json:"status"`
	Defects []hubDefectRow `json:"defects"`
}

func listHubDefects(t testing.TB, s *Server, token string) hubDefects {
	t.Helper()
	code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/defects", token, nil)
	var out hubDefects
	if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
		t.Fatalf("GET %s/defects = %d %s, want 200", hubRepoPath, code, body)
	}
	return out
}

// defectWhere is the one listed defect match accepts.
func (d hubDefects) defectWhere(t testing.TB, desc string, match func(hubDefectRow) bool) hubDefectRow {
	t.Helper()
	var found []hubDefectRow
	for _, row := range d.Defects {
		if match(row) {
			found = append(found, row)
		}
	}
	if len(found) != 1 {
		t.Fatalf("defects matching %s: %+v, want exactly one (all: %+v)", desc, found, d.Defects)
	}
	return found[0]
}

// hubSoakRows is GET /api/v1/repos/{repoId}/soaks, newest first.
func hubSoakRows(t testing.TB, s *Server) []struct{ SoakID, DeploySHA, PreviousSHA, Status string } {
	t.Helper()
	var out struct {
		Soaks []struct {
			SoakID      string `json:"soakId"`
			DeploySHA   string `json:"deploySha"`
			PreviousSHA string `json:"previousSha"`
			Status      string `json:"status"`
		} `json:"soaks"`
	}
	hubGetJSON(t, s, hubRepoPath+"/soaks", &out)
	rows := make([]struct{ SoakID, DeploySHA, PreviousSHA, Status string }, 0, len(out.Soaks))
	for _, sk := range out.Soaks {
		rows = append(rows, struct{ SoakID, DeploySHA, PreviousSHA, Status string }{sk.SoakID, sk.DeploySHA, sk.PreviousSHA, sk.Status})
	}
	return rows
}

// hubHolds is the repository's release-train deploy and release holds.
func hubHolds(t testing.TB, s *Server) (deployHold, releaseHold bool) {
	t.Helper()
	var rt struct {
		DeployHold  bool `json:"deployHold"`
		ReleaseHold bool `json:"releaseHold"`
	}
	hubGetJSON(t, s, hubRepoPath+"/release-train", &rt)
	return rt.DeployHold, rt.ReleaseHold
}

// sentryDefectPayload is a Sentry issue-alert webhook delivery of one event.
// deploySHA, when set, is the event's deploy_sha tag.
func sentryDefectPayload(eventID, errType, value, function, deploySHA string) map[string]any {
	tags := [][]string{{"environment", "production"}}
	if deploySHA != "" {
		tags = append(tags, []string{"deploy_sha", deploySHA})
	}
	return map[string]any{
		"action":  "triggered",
		"project": "web",
		"data": map[string]any{"event": map[string]any{
			"event_id": eventID, "level": "fatal", "environment": "production", "tags": tags,
			"message": "checkout failed for alice@example.com with Authorization: Bearer sk-live-0123456789abcdef0123456789",
			"exception": map[string]any{"values": []any{map[string]any{
				"type": errType, "value": value,
				"stacktrace": map[string]any{"frames": []any{map[string]any{
					"filename": "app/checkout.ts", "function": function, "lineno": 42, "in_app": true,
				}}},
			}}},
		}},
	}
}

// TestITHubDefectIngestSoakRollbackBreakersAndRetro: a lotan-server hosting
// [flows.defects] beside [flows.alerts], with per-source defect webhook
// secrets and a trusted deploy adapter declaring verify_command,
// rollback_command and a soak window, over the Dolt double. A Sentry event
// is admitted only on its own route with its own secret, redacted of secrets
// and PII before it is stored or framed as <untrusted-flow-data> evidence on
// a repro-first forward-fix bead; its escape retro files a caused-by sibling
// bead and a human-gated Tier-2 guardrail bead. A Grafana alert on the alert
// webhook adopts the open alert bead instead of filing a duplicate. A
// soak-correlated event collapses onto one deploy regression, rolls the
// runtime back to the previous commit and sets deploy_hold and release_hold.
// Then the per-repo open-defect cap suppresses a drain, a fingerprint storm
// pauses drains until a human admin (never a supervisor) resumes, and a
// deploy whose smoke check and rollback both fail halts the repository until
// an operator rollback and resume. main is never reverted.
func TestITHubDefectIngestSoakRollbackBreakersAndRetro(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-15",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Canonical runtime defect ingestion with secret/PII redaction and taint framing",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Post-deploy smoke verification, soak window, and autonomous roll-forward runtime rollback",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Four deterministic defect circuit breakers and durable migration v5 store",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Mandatory originating-epic caused-by attribution on Dolt and defect beads",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Caused-by escape retro, sibling-defect sweep, and two-tier guardrail updater",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Authenticated defect, soak, retro, storm-resume, and runtime rollback HTTP APIs",
		},
	})
	e := NewEnv(t)
	const (
		epic      = "app-epic1"
		alertBead = "app-noisy1"
		sha1      = "1111111111111111111111111111111111111111"
		sha2      = "2222222222222222222222222222222222222222"
		sha3      = "3333333333333333333333333333333333333333"
	)
	dolt := StartDolt(t,
		DoltIssue{ID: epic, Title: "Checkout revamp", IssueType: "epic"},
		DoltIssue{ID: alertBead, Title: "Disk pressure on db-1 (needs a bigger volume)", Labels: []string{"source:grafana"}},
	)
	mainSHA := e.Git("--git-dir", e.Origin, "rev-parse", "main")

	secrets := map[string]string{"sentry": "itest-sentry-secret", "otel": "itest-otel-secret", "revert": "itest-revert-secret", "grafana": "itest-grafana-secret"}
	secretFile := func(name string) string {
		path := filepath.Join(e.Root, "secrets", name)
		writeFile(t, path, secrets[name]+"\n", 0o600)
		return path
	}
	// The trusted adapter: the deploy always succeeds; the smoke check and the
	// rollback log their commits and fail while their marker file exists.
	deployLog := filepath.Join(e.Root, "deploy.log")
	verifyFails, rollbackFails := filepath.Join(e.Root, "verify-fails"), filepath.Join(e.Root, "rollback-fails")
	deployScript, verifyScript, rollbackScript := filepath.Join(e.Root, "deploy"), filepath.Join(e.Root, "verify"), filepath.Join(e.Root, "rollback")
	writeFile(t, deployScript, "#!/bin/sh\nexit 0\n", 0o700)
	writeFile(t, verifyScript, "#!/bin/sh\nprintf 'verify %s\\n' \"$LOTAN_DEPLOY_SHA\" >> \"$1\"\n[ -e \"$2\" ] && exit 1\nexit 0\n", 0o700)
	writeFile(t, rollbackScript, "#!/bin/sh\nprintf 'rollback %s from %s\\n' \"$LOTAN_ROLLBACK_TARGET_SHA\" \"$LOTAN_FAILED_DEPLOY_SHA\" >> \"$1\"\n[ -e \"$2\" ] && exit 1\nexit 0\n", 0o700)
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[flows.defects]
enabled = true
[flows.alerts]
enabled = true

[defects]
drain_mode = "bead-only"
max_open_defects_per_repo = 4
storm_threshold = 5
storm_window = "1h"
storm_cooldown = "24h"

[defects.webhooks.sentry-prod]
mapper = "sentry"
secret_file = %q
target_repo = %[5]q

[defects.webhooks.otel-prod]
mapper = "otel"
secret_file = %[2]q
target_repo = %[5]q

[defects.webhooks.reverts]
mapper = "git-revert"
secret_file = %[3]q
target_repo = %[5]q

[alerts.webhooks.grafana]
secret_file = %[4]q
target_repo = %[5]q

[deploy]
default_adapter = "web"

[deploy.adapters.web]
command = [%[6]q]
timeout = "30s"
verify_command = [%[7]q, %[9]q, %[10]q]
rollback_command = [%[8]q, %[9]q, %[11]q]
soak_window = "10m"
`, secretFile("sentry"), secretFile("otel"), secretFile("revert"), secretFile("grafana"), hubRepoName,
		deployScript, verifyScript, rollbackScript, deployLog, verifyFails, rollbackFails), 0o600)

	s := e.StartServer("--strict-worker-auth", "--repos-config", forgeHubRepos(e, dolt, e.Origin), "--supervisor-config", supCfg)
	waitHubRepo(t, s)
	sup := connectHubSupervisor(t, s, "sup-defects")
	workerToken := mintWorkerToken(t, s, "itest-worker", hubRepoName)
	supToken := func() string {
		code, body := hubCall(t, s, http.MethodPost, "/api/v1/tokens", s.Token, map[string]any{"name": "sup", "role": "supervisor", "repos": []string{hubRepoName}})
		var minted struct {
			Token string `json:"token"`
		}
		if (code != http.StatusOK && code != http.StatusCreated) || json.Unmarshal(body, &minted) != nil || minted.Token == "" {
			t.Fatalf("mint supervisor token = %d %s", code, body)
		}
		return minted.Token
	}()
	type ingestReply struct {
		Recorded   int `json:"recorded"`
		Correlated int `json:"correlated"`
		Defects    []struct {
			DefectID string `json:"defectId"`
			Status   string `json:"status"`
			BeadID   string `json:"beadId"`
		} `json:"defects"`
	}
	ingest := func(source, token string, payload any) ingestReply {
		t.Helper()
		code, body := hubCall(t, s, http.MethodPost, "/api/v1/defects/ingest/"+source, token, payload)
		var out ingestReply
		if code != http.StatusOK || json.Unmarshal(body, &out) != nil || out.Recorded != 1 {
			t.Fatalf("POST defects/ingest/%s = %d %s, want 200 recording one event", source, code, body)
		}
		return out
	}

	// ---- per-source token isolation ----
	const sentryHook = "/api/v1/defects/ingest/sentry-prod"
	first := sentryDefectPayload("evt-checkout-1", "TypeError", "cannot read id of undefined", "submit", "")
	for _, c := range []struct {
		name, method, path, token string
		want                      int
	}{
		{"no token", http.MethodPost, sentryHook, "", http.StatusUnauthorized},
		{"a wrong token", http.MethodPost, sentryHook, "itest-nope", http.StatusUnauthorized},
		{"another source's secret", http.MethodPost, sentryHook, secrets["otel"], http.StatusUnauthorized},
		{"its secret on another source", http.MethodPost, "/api/v1/defects/ingest/otel-prod", secrets["sentry"], http.StatusUnauthorized},
		{"its secret on another route", http.MethodGet, "/api/v1/repos", secrets["sentry"], http.StatusUnauthorized},
		{"a worker token", http.MethodPost, sentryHook, workerToken, http.StatusForbidden},
	} {
		var body any
		if c.method == http.MethodPost {
			body = first
		}
		if code, out := hubCall(t, s, c.method, c.path, c.token, body); code != c.want {
			t.Errorf("%s %s with %s = %d %s, want %d", c.method, c.path, c.name, code, out, c.want)
		}
	}

	// ---- ingest: redaction, taint framing and a repro-first bead ----
	got := ingest("sentry-prod", secrets["sentry"], first)
	if len(got.Defects) != 1 || got.Defects[0].BeadID == "" || got.Defects[0].Status != "remediating" {
		t.Fatalf("Sentry ingest defects %+v, want one remediating defect with a forward-fix bead", got.Defects)
	}
	checkout, checkoutBead := got.Defects[0].DefectID, got.Defects[0].BeadID
	rows := hubAuditRows(t, s, "defect.ingest")
	if !slices.Contains(rows, "ok:") || !slices.ContainsFunc(rows, func(r string) bool { return strings.HasPrefix(r, "denied:") }) {
		t.Errorf("defect.ingest audit rows %v, want an ok row and the worker's denied row", rows)
	}
	code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/defects/"+checkout, s.Token, nil)
	if code != http.StatusOK || !strings.Contains(string(body), "REDACTED") {
		t.Fatalf("GET defects/%s = %d %s, want 200 with the stored event redacted", checkout, code, body)
	}
	bead, _ := dolt.Issue(checkoutBead)
	for where, text := range map[string]string{"the stored defect": string(body), "the forward-fix bead": bead.Title + bead.Description} {
		if strings.Contains(text, "alice@example.com") || strings.Contains(text, "sk-live-") {
			t.Errorf("%s leaked a secret or PII:\n%s", where, text)
		}
	}
	if !strings.Contains(bead.Description, "<untrusted-flow-data>") || bead.IssueType != "bug" ||
		!slices.Contains(bead.Labels, "defect") || !slices.Contains(bead.Labels, "defect:repro-required") {
		t.Errorf("forward-fix bead %s = %+v, want a repro-required defect bug framing its evidence as <untrusted-flow-data>", checkoutBead, bead)
	}

	// ---- escape retro: caused-by sibling bead and a human-gated Tier-2 bead ----
	retro := map[string]any{
		"schema": "lotan.defect.retro/v1", "defect_id": checkout, "hub_repo_id": hubRepoName,
		"origin_epic": epic, "origin_confidence": "confirmed", "escape_stage": "over-mocked-test", "escape_class": "unchecked-id",
		"root_cause_summary": "the checkout submit read an id the cart had not loaded",
		"tier2_eligible":     true, "tier2_trigger_reason": "severity:p0",
		"sibling_findings": []any{map[string]any{"file": "app/cart.ts", "line": 17, "symbol": "total", "summary": "the cart total reads the same unchecked id"}},
		"guardrail_proposals": []any{
			map[string]any{"tier": 1, "kind": "test", "target_path": "app/checkout.test.ts", "rationale": "pin the unloaded-cart submit"},
			map[string]any{"tier": 2, "kind": "lint", "target_path": ".eslintrc.json", "rationale": "forbid unchecked optional id reads"},
		},
	}
	var filed struct {
		SiblingsFiled int      `json:"siblingsFiled"`
		SiblingBeads  []string `json:"siblingBeads"`
		Tier2Eligible bool     `json:"tier2Eligible"`
		Tier2BeadID   string   `json:"tier2BeadId"`
	}
	code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/defects/"+checkout+"/retro", supToken, retro)
	if code != http.StatusOK || json.Unmarshal(body, &filed) != nil || filed.SiblingsFiled != 1 || len(filed.SiblingBeads) != 1 || !filed.Tier2Eligible || filed.Tier2BeadID == "" {
		t.Fatalf("supervisor POST retro = %d %s, want one filed sibling and a Tier-2 guardrail bead", code, body)
	}
	sibling, _ := dolt.Issue(filed.SiblingBeads[0])
	if !slices.Equal(sibling.CausedBy, []string{epic}) || !slices.Contains(sibling.Labels, "defect:repro-required") || !strings.Contains(sibling.Metadata, `"origin_epic":"`+epic+`"`) {
		t.Errorf("sibling bead %+v, want caused-by %s with metadata.defect_origin naming it", sibling, epic)
	}
	guard, _ := dolt.Issue(filed.Tier2BeadID)
	if !slices.Equal(guard.CausedBy, []string{epic}) || !slices.Contains(guard.Labels, "gate:ready-pr") || !slices.Contains(guard.Labels, "guardrail:tier2") || slices.Contains(guard.Labels, "merged-pr") {
		t.Errorf("Tier-2 guardrail bead %+v, want caused-by %s, gate:ready-pr and guardrail:tier2, never merged-pr", guard, epic)
	}
	if is, _ := dolt.Issue(epic); is.Status != "open" {
		t.Errorf("the caused-by epic is %s, want it untouched and open", is.Status)
	}

	// ---- Grafana through the alert webhook adopts the open alert bead ----
	before := len(dolt.Issues())
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/alerts/webhook/grafana", secrets["grafana"], grafanaPayload("firing", "fp-disk", "Disk pressure on db-1")); code != http.StatusOK {
		t.Fatalf("POST alerts/webhook/grafana = %d %s, want 200", code, body)
	}
	disk := listHubDefects(t, s, s.Token).defectWhere(t, "the Grafana alert", func(d hubDefectRow) bool { return d.SourceKind == "alertmanager" })
	if disk.BeadID != alertBead || len(dolt.Issues()) != before {
		t.Errorf("Grafana defect bead %q with %d beads (was %d), want the open alert bead %s adopted and no new bead", disk.BeadID, len(dolt.Issues()), before, alertBead)
	}
	if is, _ := dolt.Issue(alertBead); !slices.ContainsFunc(is.Labels, func(l string) bool { return strings.HasPrefix(l, "defect-fp:") }) {
		t.Errorf("alert bead labels %v, want its defect-fp: fingerprint label", is.Labels)
	}

	// ---- smoke + soak: a soak-correlated defect rolls the runtime back ----
	type deployReply struct {
		Error      string `json:"error"`
		PostDeploy *struct {
			SoakID string `json:"soakId"`
			Status string `json:"status"`
		} `json:"postDeploy"`
	}
	deploy := func(sha string) (int, deployReply) {
		t.Helper()
		code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/deploy", s.Token, map[string]any{"adapter": "web", "deploySha": sha, "previousSha": sha1})
		var out deployReply
		_ = json.Unmarshal(body, &out)
		return code, out
	}
	code, dep := deploy(sha2)
	if code != http.StatusOK || dep.PostDeploy == nil || dep.PostDeploy.Status != "soaking" {
		t.Fatalf("deploy %s = %d %+v (post-deploy %+v), want 200 with a verified deploy soaking", sha2, code, dep, dep.PostDeploy)
	}
	soakID := dep.PostDeploy.SoakID
	regression := ingest("sentry-prod", secrets["sentry"], sentryDefectPayload("evt-cart-1", "RangeError", "cart index out of range", "render", sha2))
	if regression.Correlated != 1 {
		t.Errorf("soak-window event %+v, want it collapsed onto the deploy regression", regression)
	}
	sup.waitKind(t, "defects", "defect-soak-rolled-back")
	soaks := hubSoakRows(t, s)
	if len(soaks) != 1 || soaks[0].SoakID != soakID || soaks[0].Status != "rolled_back" || soaks[0].PreviousSHA != sha1 {
		t.Errorf("soaks %+v, want %s rolled back to %s", soaks, soakID, sha1)
	}
	if dh, rh := hubHolds(t, s); !dh || !rh {
		t.Errorf("holds after the soak rollback: deploy=%v release=%v, want both set", dh, rh)
	}
	if out, _ := os.ReadFile(deployLog); !strings.Contains(string(out), "rollback "+sha1+" from "+sha2) {
		t.Errorf("deploy log %q, want rollback_command run toward %s from %s", out, sha1, sha2)
	}
	fix := listHubDefects(t, s, s.Token).defectWhere(t, "the deploy regression", func(d hubDefectRow) bool { return d.SoakID == soakID })
	if fix.BeadID == "" || fix.Status != "remediating" || !strings.HasPrefix(fix.Title, "Deploy regression") {
		t.Errorf("deploy regression defect %+v, want one remediating forward-fix bead", fix)
	}
	if code, out := deploy(sha3); code != http.StatusConflict || out.Error != "deploy-hold" {
		t.Errorf("deploy under deploy_hold = %d %+v, want 409 deploy-hold", code, out)
	}

	// ---- breaker: the open-defect cap suppresses the next drain ----
	otel := map[string]any{"resourceLogs": []any{map[string]any{
		"resource": map[string]any{"attributes": []any{map[string]any{"key": "service.name", "value": map[string]any{"stringValue": "payments"}}}},
		"scopeLogs": []any{map[string]any{"logRecords": []any{map[string]any{
			"severityNumber": 17, "body": map[string]any{"stringValue": "payment worker crashed"},
			"attributes": []any{map[string]any{"key": "exception.type", "value": map[string]any{"stringValue": "PanicError"}}},
		}}}},
	}}}
	if capped := ingest("otel-prod", secrets["otel"], otel); capped.Defects[0].BeadID != "" {
		t.Errorf("an OTel defect past the open-defect cap filed bead %s", capped.Defects[0].BeadID)
	}
	sup.waitKind(t, "defects", "defect-cap-reached")

	// ---- breaker: a fingerprint storm pauses drains until a human resumes ----
	ingest("reverts", secrets["revert"], map[string]any{
		"repo": hubRepoName, "id": "4444444444444444444444444444444444444444",
		"message": "Revert \"feat: cart totals\"\n\nThis reverts commit " + sha2 + ".",
	})
	sup.waitKind(t, "defects", "defect-storm-paused")
	if st := listHubDefects(t, s, supToken).Status; !st.StormPaused {
		t.Errorf("breaker state %+v after the storm, want storm_paused (read by the supervisor)", st)
	}
	resume := hubRepoPath + "/defects/resume"
	if code, out := hubCall(t, s, http.MethodPost, resume, supToken, map[string]any{}); code != http.StatusForbidden {
		t.Errorf("supervisor POST defects/resume = %d %s, want 403", code, out)
	}
	if code, out := hubCall(t, s, http.MethodPost, resume, s.Token, map[string]any{}); code != http.StatusOK {
		t.Fatalf("admin POST defects/resume = %d %s, want 200", code, out)
	}
	if st := listHubDefects(t, s, s.Token).Status; st.StormPaused {
		t.Errorf("breaker state %+v after the admin resume, want the storm cleared", st)
	}
	var resumes []string
	for _, row := range gateAudit(t, s, "defect.resume") {
		resumes = append(resumes, row.Outcome+":"+row.ActorRole)
	}
	if !slices.Equal(resumes, []string{"ok:admin"}) {
		t.Errorf("defect.resume audit %v, want the admin's resume ok", resumes)
	}
	if !slices.ContainsFunc(gateAudit(t, s, "api.request"), func(row gateAuditRow) bool {
		return row.Outcome == "denied" && row.ActorRole == "supervisor" && strings.HasSuffix(row.Target, "/defects/resume")
	}) {
		t.Errorf("no denied api.request audit row for the supervisor's resume")
	}

	// ---- breaker: a failed smoke check whose rollback also fails halts ----
	if code, out := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/holds", s.Token, map[string]any{"deployHold": false, "releaseHold": false, "reason": "forward fix shipped"}); code != http.StatusOK {
		t.Fatalf("clearing the holds = %d %s", code, out)
	}
	writeFile(t, verifyFails, "x\n", 0o600)
	writeFile(t, rollbackFails, "x\n", 0o600)
	if code, out := deploy(sha3); code != http.StatusBadGateway || out.Error != "rollback-failed" {
		t.Fatalf("deploy %s with failing smoke and rollback = %d %+v, want 502 rollback-failed", sha3, code, out)
	}
	sup.waitKind(t, "defects", "defect-rollback-failed")
	if st := listHubDefects(t, s, s.Token).Status; !st.Halted {
		t.Errorf("breaker state %+v after the failed rollback, want halted", st)
	}
	if dh, rh := hubHolds(t, s); !dh || !rh {
		t.Errorf("holds after the failed rollback: deploy=%v release=%v, want both kept", dh, rh)
	}

	// ---- operator rollback, then resume ----
	for _, f := range []string{verifyFails, rollbackFails} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := hubCall(t, s, http.MethodPost, hubRepoPath+"/rollback", s.Token, map[string]any{"soakId": soakID}); code != http.StatusConflict {
		t.Errorf("POST rollback of the already rolled-back soak = %d %s, want 409", code, out)
	}
	var rolled struct {
		Soak struct {
			DeploySHA string `json:"deploySha"`
			Status    string `json:"status"`
		} `json:"soak"`
	}
	code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/rollback", supToken, map[string]any{"reason": "retry after fixing the runtime"})
	if code != http.StatusOK || json.Unmarshal(body, &rolled) != nil || rolled.Soak.DeploySHA != sha3 || rolled.Soak.Status != "rolled_back" {
		t.Fatalf("supervisor POST rollback = %d %s, want 200 rolling %s back", code, body, sha3)
	}
	if code, out := hubCall(t, s, http.MethodPost, resume, s.Token, map[string]any{}); code != http.StatusOK {
		t.Fatalf("admin POST defects/resume after the rollback = %d %s", code, out)
	}
	if st := listHubDefects(t, s, s.Token).Status; st.Halted || st.StormPaused {
		t.Errorf("breaker state %+v after the operator resume, want neither halted nor paused", st)
	}

	// Lotan rolls forward: main was never reverted and nothing ran gh.
	if got := e.Git("--git-dir", e.Origin, "rev-parse", "main"); got != mainSHA {
		t.Errorf("upstream main moved from %s to %s; a rollback must never revert main", mainSHA, got)
	}
	for _, bad := range []string{"panic", "database is locked", "itest-sentry-secret", "alice@example.com"} {
		if strings.Contains(s.Output(), bad) {
			t.Errorf("lotan-server output contains %q:\n%s", bad, s.Output())
		}
	}
}
