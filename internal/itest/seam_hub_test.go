//go:build integration

package itest_test

// Seam 2: Hub <-> worker-mode strict-auth dispatch, leases, drain proxy, UI
// API projection, server-hosted supervisor flows, two-phase epic closeout,
// release-train gate and branch sync, the epic acceptance gate, escaped-defect
// ingest, soak rollback and circuit breakers, the agentic release pipeline,
// and blanket deploy authorization and its worker mirror, and hub-mediated
// Vault pre-flight, mechanical seeding, and lease-bound worker probes
// (IT-HUB-01..04, 06, 09..20). Every
// scenario runs the compiled lotan-server over a real SQLite hub store and
// compiled lotan loops, stubbing only the external edges: the shared Dolt
// tracker the hub dispatches from (DoltServer, seam_hub_dolt_test.go), bd, hc,
// GitHub and the worker's agent.

import (
	"bufio"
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

	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
)

// hubRepoName is the owner/repo every scenario repository advertises, and
// so its canonical hub_repo_id.
const hubRepoName = "org/app"

// hubWait bounds one observable hub transition (a registration, a lease, a
// relayed reply). Scaled by raceScale under -race to match itest.Budget's
// RaceHeadroom, preventing spurious 10s timeouts during -race flake passes.
var hubWait = raceScale(10 * time.Second)

// waitQuestionJournaled waits for a running `lotan ask` process to append want
// to run's journal.jsonl on disk, failing fast if ask exits early. Reading the
// journal directly avoids spawning repeated `lotan --json status` subprocesses
// under -race contention.
func waitQuestionJournaled(t testing.TB, e *Env, ask *Proc, run, want string) {
	t.Helper()
	pattern := filepath.Join(e.Home, ".lotan", "repos", "*", "state", "runs", run, "journal.jsonl")
	WaitFor(t, hubWait, "lotan ask to journal its question", func() bool {
		if ask.Exited() {
			t.Fatalf("lotan ask exited before journaling its question:\n%s", ask.Output())
		}
		matches, _ := filepath.Glob(pattern)
		for _, p := range matches {
			if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), want) {
				return true
			}
		}
		return false
	})
}

// hubCall sends one HTTP request to s with token as the bearer (none when
// empty) and body (nil for none; a proto.Message is sent as protojson) and
// returns the status and response body.
func hubCall(t testing.TB, s *Server, method, path, token string, body any) (int, []byte) {
	t.Helper()
	return hubCallHeaders(t, s, method, path, token, nil, body)
}

// hubCallHeaders is hubCall with extra request headers.
func hubCallHeaders(t testing.TB, s *Server, method, path, token string, headers map[string]string, body any) (int, []byte) {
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
	for k, v := range headers {
		req.Header.Set(k, v)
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
	return mintToken(t, s, name, "", repos...)
}

// mintToken mints a token of role ("" is worker) for repos through the admin
// API and returns its secret.
func mintToken(t testing.TB, s *Server, name, role string, repos ...string) string {
	t.Helper()
	code, body := hubCall(t, s, http.MethodPost, "/api/v1/tokens", s.Token, &hubpb.MintTokenRequest{Name: name, Repos: repos, Role: role})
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
	// Interval is start's --interval; empty means 0.2s.
	Interval string
}

// configure writes the user-wide config, a worker's tracker identity (shape,
// host and port in the user layer ~/.lotan/overlay/config.toml, the database
// in bd's committed .beads/metadata.json) and a remote naming hubRepoName.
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
		writeFile(e.t, filepath.Join(e.Home, ".lotan", "overlay", "config.toml"), fmt.Sprintf(
			"[tracker]\nshape = \"server\"\nserver_host = \"127.0.0.1\"\nserver_port = %d\n", h.Dolt.Port), 0o600)
		writeFile(e.t, filepath.Join(e.Repo, ".beads", "metadata.json"), `{"backend":"dolt","dolt_mode":"server","dolt_database":"app"}`, 0o644)
		e.Git("add", "-f", ".beads/metadata.json")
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
	argv := append([]string{bins.Lotan, "loop", "--no-reload", "--interval", cmp.Or(h.Interval, "0.2")}, extra...)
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
// credential. It also verifies the cross-process release-owner lifecycle
// across the hub and Dolt: admin takes ownership (pushing a live release-train
// SSE event to dashboard subscribers), supervisor fix-bead creation under the
// owned epic is refused 409 release-owned-by-other without creating a bead,
// non-owner admin proceeds with a warning, returning ownership restores
// supervisor fix-bead creation, and every audited action names its actor
// (including admin-token-file + X-Lotan-Actor).
func TestITHubStrictAuthSeparatesWorkerAndAdminTokens(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=lotan-xc5p6.20
	// itaudit:drift-reviewed=lotan-tkyh
	// itaudit:drift-reviewed=lotan-cxpa7.25 (unfreeze route gating: hubserver TestReleasePlanUnfreezeIsAnAdminsAuditedActionUnderReleaseControl)
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-01",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/web/hub-api-and-auth/spec.md#Persistent hub store and per-worker credential RBAC",
			"openspec/specs/lotan/web/dashboard-ui/spec.md#The dashboard shows the release owner and the supervisor's credential",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[server]` worker-mode configuration",
			"openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Every audited action names its actor",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One recorded release owner per repository",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner",
			"openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Hub blanket deploy authorization persistence, RBAC API, and live worker push",
			"openspec/specs/lotan/cli/drains/spec.md#lotan drain deploy-auth manages repo-level blanket deploy authorization",
		},
		RegressionBead: "lotan-sf8w",
	})
	e := NewEnv(t)
	e.InstallShim("bd", &BdState{Actor: "itest"})
	dolt := StartDolt(t,
		DoltIssue{ID: "app-e1", Title: "release epic", IssueType: "epic"},
		DoltIssue{ID: "app-e1.1", Title: "release child", Parent: "app-e1"},
	)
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

	supToken := mintToken(t, s, "sup-itest", "supervisor", hubRepoName)
	aaronToken := mintToken(t, s, "aaron", "admin", "*")
	otherAdminToken := mintToken(t, s, "other-admin", "admin", "*")
	ownerPath := hubRepoPath + "/release-owner"

	// Default release owner is the supervisor; aaron takes over.
	type ownerView struct {
		Schema     string   `json:"schema"`
		OwnerRole  string   `json:"ownerRole"`
		OwnerName  string   `json:"ownerName"`
		Epics      []string `json:"epics"`
		PRs        []int    `json:"prs"`
		Generation int64    `json:"generation"`
	}
	readOwner := func(token string) ownerView {
		t.Helper()
		code, body := hubCall(t, s, http.MethodGet, ownerPath, token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200", ownerPath, code, body)
		}
		var v ownerView
		if err := json.Unmarshal(body, &v); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return v
	}
	if v := readOwner(supToken); v.OwnerRole != "supervisor" || v.OwnerName != "supervisor" || v.Generation != 0 {
		t.Errorf("default release owner = %+v, want supervisor gen 0", v)
	}

	// Release ownership is human-only: the supervisor token is refused 403 on
	// PUT and DELETE before any owner write, leaves the record the supervisor's
	// at generation 0, and each refusal is audited as a denied api.request
	// naming sup-itest as a supervisor.
	for _, m := range []struct {
		method string
		body   any
	}{
		{http.MethodPut, map[string]any{"epics": []string{"app-e1"}, "prs": []int{510}, "note": "supervisor take"}},
		{http.MethodDelete, nil},
	} {
		if code, body := hubCall(t, s, m.method, ownerPath, supToken, m.body); code != http.StatusForbidden {
			t.Errorf("%s %s as supervisor = %d %s, want 403", m.method, ownerPath, code, body)
		}
	}
	if v := readOwner(supToken); v.OwnerRole != "supervisor" || v.OwnerName != "supervisor" || v.Generation != 0 {
		t.Errorf("release owner after refused supervisor PUT/DELETE = %+v, want supervisor gen 0", v)
	}
	code, body = hubCall(t, s, http.MethodGet, "/api/v1/audit?action=api.request&limit=500", s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit?action=api.request = %d %s, want 200", code, body)
	}
	var deniedDoc struct {
		Entries []struct {
			ActorRole string `json:"actorRole"`
			ActorName string `json:"actorName"`
			Outcome   string `json:"outcome"`
			Target    string `json:"target"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &deniedDoc); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		found := false
		for _, row := range deniedDoc.Entries {
			if row.Outcome == "denied" && row.Target == method+" "+ownerPath && row.ActorName == "sup-itest" && row.ActorRole == "supervisor" {
				found = true
			}
		}
		if !found {
			t.Errorf("no denied api.request audit row for %s %s by sup-itest/supervisor; entries=%+v", method, ownerPath, deniedDoc.Entries)
		}
	}

	// Subscribe to the dashboard's SSE event stream before the take so we can
	// verify ownership changes are pushed live without a reload.
	sseCtx, sseCancel := context.WithCancel(t.Context())
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, s.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+s.Token)
	sseResp, err := (&http.Client{}).Do(sseReq)
	if err != nil {
		sseCancel()
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK {
		_ = sseResp.Body.Close()
		sseCancel()
		t.Fatalf("GET /api/v1/events = %d, want 200", sseResp.StatusCode)
	}
	releaseTrainEvents := make(chan string, 16)
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		sc := bufio.NewScanner(sseResp.Body)
		var event string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if event == "release-train" {
					select {
					case releaseTrainEvents <- strings.TrimPrefix(line, "data: "):
					case <-sseCtx.Done():
						return
					}
				}
			case line == "":
				event = ""
			}
		}
	}()
	t.Cleanup(func() {
		sseCancel()
		_ = sseResp.Body.Close()
		<-sseDone
	})

	code, body = hubCall(t, s, http.MethodPut, ownerPath, aaronToken, map[string]any{
		"epics": []string{"app-e1"}, "prs": []int{510}, "note": "hand release",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT %s as aaron = %d %s, want 200", ownerPath, code, body)
	}
	var taken ownerView
	if err := json.Unmarshal(body, &taken); err != nil || taken.OwnerRole != "admin" || taken.OwnerName != "aaron" || taken.Generation != 1 || !slices.Equal(taken.Epics, []string{"app-e1"}) || !slices.Equal(taken.PRs, []int{510}) {
		t.Fatalf("PUT %s reply = %s (%v), want aaron gen 1 with app-e1 and PR 510", ownerPath, body, err)
	}
	waitTimer := time.NewTimer(hubWait)
	defer waitTimer.Stop()
	select {
	case data := <-releaseTrainEvents:
		var ev struct {
			HubRepoID string `json:"hubRepoId"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil || ev.HubRepoID != hubRepoName {
			t.Errorf("release-train SSE data = %q (%v), want hubRepoId %q", data, err, hubRepoName)
		}
	case <-waitTimer.C:
		t.Fatalf("timed out waiting for release-train SSE event after PUT %s", ownerPath)
	}
	if v := readOwner(supToken); v.OwnerName != "aaron" || v.Generation != 1 {
		t.Errorf("GET %s after take = %+v, want aaron gen 1", ownerPath, v)
	}

	// While aaron owns the release, the supervisor token is refused 409
	// release-owned-by-other on a fix bead for app-e1's child (real Dolt parent
	// lookup) and creates no bead, while another admin proceeds with a
	// release-owned-by:aaron warning.
	beadsPath := hubRepoPath + "/beads"
	createdBefore := len(dolt.Created())
	code, body = hubCall(t, s, http.MethodPost, beadsPath, supToken, map[string]any{
		"title": "sup fix", "fixesBead": "app-e1.1",
	})
	if code != http.StatusConflict || !bytes.Contains(body, []byte("release-owned-by-other")) || !bytes.Contains(body, []byte("aaron")) {
		t.Errorf("POST %s as supervisor while aaron owns release = %d %s, want 409 release-owned-by-other naming aaron", beadsPath, code, body)
	}
	if got := dolt.Created(); len(got) != createdBefore {
		t.Errorf("refused supervisor POST %s created beads %v in Dolt; want none", beadsPath, got[createdBefore:])
	}
	code, body = hubCall(t, s, http.MethodPost, beadsPath, otherAdminToken, map[string]any{
		"title": "other admin fix", "fixesBead": "app-e1.1",
	})
	if code != http.StatusCreated {
		t.Fatalf("POST %s as non-owner admin = %d %s, want 201", beadsPath, code, body)
	}
	var created struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(body, &created); err != nil || !slices.Contains(created.Warnings, "release-owned-by:aaron") {
		t.Errorf("non-owner admin POST %s warnings = %q (%v), want release-owned-by:aaron", beadsPath, created.Warnings, err)
	}

	// Admin token file with X-Lotan-Actor records actorName "admin-token-file"
	// and detail.declaredActor.
	if code, body := hubCallHeaders(t, s, http.MethodPost, beadsPath, s.Token, map[string]string{"X-Lotan-Actor": "supervisor/sup-fallback"}, map[string]any{
		"title": "fallback fix",
	}); code != http.StatusCreated {
		t.Fatalf("POST %s with admin-token-file + X-Lotan-Actor = %d %s, want 201", beadsPath, code, body)
	}

	// Return release ownership to the supervisor; supervisor fix bead now succeeds.
	if code, body := hubCall(t, s, http.MethodDelete, ownerPath, aaronToken, nil); code != http.StatusOK {
		t.Fatalf("DELETE %s = %d %s, want 200", ownerPath, code, body)
	}
	if v := readOwner(supToken); v.OwnerRole != "supervisor" {
		t.Errorf("GET %s after return = %+v, want supervisor", ownerPath, v)
	}
	if code, body := hubCall(t, s, http.MethodPost, beadsPath, supToken, map[string]any{
		"title": "sup fix after return", "fixesBead": "app-e1.1",
	}); code != http.StatusCreated {
		t.Errorf("POST %s as supervisor after return = %d %s, want 201", beadsPath, code, body)
	}

	// Verify audited actions name their actors with the expected roles and detail.
	code, body = hubCall(t, s, http.MethodGet, "/api/v1/audit?hub_repo_id="+url.QueryEscape(hubRepoName)+"&limit=50", s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d %s, want 200", code, body)
	}
	var auditDoc struct {
		Entries []struct {
			ActorRole string         `json:"actorRole"`
			ActorName string         `json:"actorName"`
			Action    string         `json:"action"`
			Outcome   string         `json:"outcome"`
			Detail    map[string]any `json:"detail"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &auditDoc); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	var sawAaronTake, sawSupDenied, sawOtherAdminConflict, sawFallbackDeclared, sawAaronReturn, sawSupOK bool
	for _, row := range auditDoc.Entries {
		if row.ActorName == "" {
			t.Errorf("audit row %s/%s has empty actorName", row.Action, row.Outcome)
		}
		switch {
		case row.Action == "release_owner.take" && row.Outcome == "ok" && row.ActorName == "aaron" && row.ActorRole == "admin":
			sawAaronTake = true
		case row.Action == "bead.create" && row.Outcome == "denied" && row.ActorName == "sup-itest" && row.ActorRole == "supervisor":
			sawSupDenied = true
		case row.Action == "bead.create" && row.Outcome == "ok" && row.ActorName == "other-admin" && row.ActorRole == "admin" && row.Detail["ownerConflict"] == true:
			sawOtherAdminConflict = true
		case row.Action == "bead.create" && row.Outcome == "ok" && row.ActorName == "admin-token-file" && row.ActorRole == "admin" && row.Detail["declaredActor"] == "supervisor/sup-fallback":
			sawFallbackDeclared = true
		case row.Action == "release_owner.return" && row.Outcome == "ok" && row.ActorName == "aaron" && row.ActorRole == "admin":
			sawAaronReturn = true
		case row.Action == "bead.create" && row.Outcome == "ok" && row.ActorName == "sup-itest" && row.ActorRole == "supervisor":
			sawSupOK = true
		}
	}
	if !sawAaronTake || !sawSupDenied || !sawOtherAdminConflict || !sawFallbackDeclared || !sawAaronReturn || !sawSupOK {
		t.Errorf("audit rows missing expected actor entries: aaronTake=%v supDenied=%v otherAdminConflict=%v fallbackDeclared=%v aaronReturn=%v supOK=%v\nentries=%+v",
			sawAaronTake, sawSupDenied, sawOtherAdminConflict, sawFallbackDeclared, sawAaronReturn, sawSupOK, auditDoc.Entries)
	}
	// Formerly IT-HUB-18.
	t.Run("blanket_deploy_auth", func(t *testing.T) {
		runITHub18BlanketDeployAuthAPIAndWorkerMirror(t)
	})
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
// an operator-facing hint. Drains are ordered by their drain bead's priority,
// not their add order: a P0 drain added after a P2 drain is listed first by
// the drain API and `lotan drain list|status`, and a one-slot worker is
// leased its bead while the P2 drain waits. The hub-following worker that
// used to be its last leg is IT-HUB-24 (TestITHubFollowerWorkerMovesWithFleetTarget):
// it restarts the hub and swaps the worker's binary twice, which cost more
// than half of this scenario's budget on a slow runner.
func TestITHubWorkerModeDrainProxyAndTickRefusal(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-03",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/drains/spec.md#Worker-mode `lotan loop --hub-mode` and `lotan drain` hub proxy",
			"openspec/specs/lotan/admission/research-and-hub/spec.md#Explicit hub-worker mode without split-brain fallback",
			"openspec/specs/lotan/admission/drains-and-priority/spec.md#Strict work-conserving drain priority",
		},
		RegressionBead: "lotan-tx9z",
	})
	const (
		later  = "app-10" // a P2 drain, added first
		urgent = "app-11" // a P0 drain, added after it
	)
	e := NewEnv(t)
	p0 := 0
	// The worker's own bd reads the bead the hub leases it.
	e.InstallShim("bd", &BdState{Actor: "itest", Beads: []BdBead{{Record: beads.Record{
		ID: urgent, Title: "urgent", Status: beads.StatusInProgress, IssueType: "task", Priority: &p0,
	}, Assignee: "lotan-hub"}}})
	dolt := StartDolt(t,
		DoltIssue{ID: "app-7", Title: "ship", IssueType: "epic"},
		DoltIssue{ID: "app-8", Title: "part", Parent: "app-7"},
		DoltIssue{ID: "app-9", Title: "gated", Parent: "app-7", Labels: []string{"no-auto"}},
		DoltIssue{ID: later, Title: "later", Priority: 2},
		DoltIssue{ID: urgent, Title: "urgent", Priority: 0},
	)
	s := e.StartServer("--strict-worker-auth", "--repos-config", hubReposConfig(e, dolt), "--dispatch-interval", "100ms")
	workerToken := mintWorkerToken(t, s, "w1", hubRepoName)
	workerTokenFile := filepath.Join(e.Root, "worker.token")
	writeFile(t, workerTokenFile, workerToken+"\n", 0o600)
	agentDir := filepath.Join(e.Root, "agent")
	// One pane, so the worker takes exactly one lease once it starts.
	hubLoop{e: e, Address: s.Addr, TokenFile: workerTokenFile, AdminTokenFile: s.TokenFile, Worker: true, Dolt: dolt, MaxPanes: 1,
		WorkerCommand: []string{hubAgent(e, agentDir, urgent)}}.configure()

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
		// One summary line, then the indented detail lines the hub's progress
		// carries.
		{argv: []string{"status", "app-7"}, stdout: "app-7 [epic] P0 0/2 closed, 2 workable, 0 blocked, 0 need a person\n  no-auto: app-9\n", want: []string{"app-7"}},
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

	// --json status is the hub's HubDrainList with each drain's progress.
	res := e.Lotan(ctx, "--json", "drain", "status")
	var status hubpb.HubDrainList
	if err := (protojson.UnmarshalOptions{}).Unmarshal([]byte(res.Stdout), &status); err != nil || res.Code != 0 ||
		len(status.GetDrains()) != 1 || status.GetDrains()[0].GetBeadId() != "app-8" {
		t.Fatalf("lotan --json drain status: exit %d (%v)\nstdout: %s\nwant the hub's drain list holding app-8", res.Code, err, res.Stdout)
	}
	if p := status.GetDrains()[0].GetProgress(); p.GetTotal() != 1 || p.GetWorkable() != 1 || p.GetWedged() || p.GetWedgedReason() != "" || len(p.GetPostMerge()) != 0 {
		t.Errorf("lotan --json drain status progress of app-8 = %v, want 1 workable bead, not wedged, no post-merge beads", p)
	}

	// A skipped add reports the hub's drain list as JSON.
	res = e.Lotan(ctx, "--json", "drain", "add", "app-8", "--if-absent")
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

	// Drains are served by their drain bead's priority, not by when they were
	// added: a P0 drain added after a P2 one is listed, reported and leased
	// first.
	for _, argv := range [][]string{{"remove", "app-8"}, {"add", later}, {"add", urgent}} {
		if res := e.Lotan(ctx, append([]string{"drain"}, argv...)...); res.Code != 0 {
			t.Fatalf("lotan drain %s: exit %d\nstderr: %s", strings.Join(argv, " "), res.Code, res.Stderr)
		}
	}
	var ordered hubpb.HubDrainList
	hubGet(t, s, hubRepoPath+"/drains", &ordered)
	if d := ordered.GetDrains(); len(d) != 2 || d[0].GetBeadId() != urgent || d[0].GetRank() != 0 || d[0].GetProgress().GetRank() != 1 ||
		d[1].GetBeadId() != later || d[1].GetRank() != 1 || d[1].GetProgress().GetRank() != 2 {
		t.Fatalf("GET %s/drains = %v, want the P0 drain %s at rank 0 (progress.rank 1) ahead of the earlier-added P2 drain %s", hubRepoPath, d, urgent, later)
	}
	res = e.Lotan(ctx, "drain", "list")
	if i, j := strings.Index(res.Stdout, urgent+" [bead]"), strings.Index(res.Stdout, later+" [bead]"); res.Code != 0 || i < 0 || j < i {
		t.Errorf("lotan drain list: exit %d\nstdout: %s\nwant %s listed before %s", res.Code, res.Stdout, urgent, later)
	}
	res = e.Lotan(ctx, "drain", "status")
	if i, j := strings.Index(res.Stdout, urgent+" [bead] P0"), strings.Index(res.Stdout, later+" [bead] P2"); res.Code != 0 || i < 0 || j < i {
		t.Errorf("lotan drain status: exit %d\nstdout: %s\nwant %s (P0) reported before %s (P2)", res.Code, res.Stdout, urgent, later)
	}
	res = e.Lotan(ctx, "--json", "drain", "status")
	ordered.Reset()
	if err := (protojson.UnmarshalOptions{}).Unmarshal([]byte(res.Stdout), &ordered); err != nil || res.Code != 0 ||
		len(ordered.GetDrains()) != 2 || ordered.GetDrains()[0].GetBeadId() != urgent || ordered.GetDrains()[0].GetProgress().GetRank() != 1 {
		t.Errorf("lotan --json drain status: exit %d (%v)\nstdout: %s\nwant %s first with progress.rank 1", res.Code, err, res.Stdout, urgent)
	}
	// A one-slot worker gets the P0 drain's bead; the P2 drain waits for the
	// slot the P0 run holds.
	installLifecycle(e)
	worker := hubLoop{e: e}.start("lotan loop (worker)")
	leaseWith(t, s, urgent, 1, "active", "")
	WaitFor(t, hubWait, "the worker to spawn the leased pane", func() bool { return agentStarts(agentDir) == 1 })
	if got := leasesOf(t, s, later); len(got) != 0 {
		t.Errorf("leases of the P2 drain %s = %v while the one slot is busy, want none", later, got)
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
	if res := e.Lotan(ctx, "drain", "list", "--hub-token-file", s.TokenFile); res.Code != 0 || !strings.Contains(res.Stdout, urgent) {
		t.Errorf("lotan drain list --hub-token-file <admin>: exit %d\nstdout: %s\nstderr: %s; want the flag to win and list %s",
			res.Code, res.Stdout, res.Stderr, urgent)
	}

	worker.Stop()
	s.Stop()
}

// hubLifecycle is the scenario repositories' .lotan/adapters/lifecycle.toml:
// a loop refuses every claim without one.
const hubLifecycle = "testdata/hub/lifecycle.toml"

// installLifecycle copies the lifecycle fixture into the user core root.
func installLifecycle(e *Env) {
	e.t.Helper()
	b, err := os.ReadFile(hubLifecycle)
	if err != nil {
		e.t.Fatal(err)
	}
	writeFile(e.t, filepath.Join(e.Home, ".lotan", "user-assets", ".lotan", "adapters", "lifecycle.toml"), string(b), 0o644)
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

// TestITHub04QuestionsDigestsBench: a question a run asks
// with `lotan ask` reaches the hub in the conductor's pushed RepoState,
// GET /api/v1/clients/{id}/state projects it for the Hub UI, and POST
// /api/v1/clients/{id}/answers relays the answer into the run's journal —
// the waiting ask returns it — once: a second answer is refused 409. On the
// same conductor, GET /api/v1/clients/{id}/pane-digests and the
// HubService.PaneDigest RPC return the lowercase SHA-256 of the run's pane
// screen — never the screen text or a secret planted in it — and an
// unauthenticated PaneDigest call is refused; the same relay serves the
// client's stored benchmark runs read-only, and an unauthenticated read is
// refused.
func TestITHub04QuestionsDigestsBench(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=lotan-3ou1
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-04",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/web/dashboard-ui/spec.md#Answering a question from the console",
			"openspec/specs/lotan/web/dashboard-ui/spec.md#Answer refusals",
			"openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub `PaneDigest` gRPC RPC and HTTP relay returning SHA-256 screen hashes only",
			"openspec/specs/lotan/worker/multiplexer/spec.md#Conductor-side local multiplexer screen hashing for `PaneDigest`",
			"openspec/specs/lotan/bench/spec.md#Read-Only Hub Inspection Relay & UI",
		},
		RegressionBead: "lotan-ld52",
	})
	e := NewEnv(t)
	s := e.StartServer()
	const question = "Ship app-1 behind the flag?"
	var ask *Proc
	pane, client := startHubConductor(t, e, s, func(string) {
		ask = e.Start("lotan ask", e.Repo, bins.Lotan, "ask", "--run", hubRun, "--question", question,
			"--option", "yes", "--option", "no", "--timeout", "60")
		waitQuestionJournaled(t, e, ask, hubRun, question)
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

	// ---- pane-digest screen hashing (SHA-256 only, no screen text) -------------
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

	code, body := hubCall(t, s, http.MethodGet, digestsPath, s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", digestsPath, code, body)
	}
	if bytes.Contains(body, []byte("itest-secret")) || bytes.Contains(body, []byte("deploy --token")) {
		t.Fatalf("GET %s leaks the pane's screen text: %s", digestsPath, body)
	}
	var res hubpb.PaneDigestResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &res); err != nil {
		t.Fatalf("GET %s: %v", digestsPath, err)
	}
	check("GET "+digestsPath, &res)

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

	// ---- the benchmark relay ---------------------------------------------------
	paths := e.Run(t.Context(), e.Repo, bins.ReleaseLotan, "--json", "config", "--paths")
	var dirs struct {
		StateDir string `json:"effective_state_dir"`
	}
	if err := json.Unmarshal([]byte(paths.Stdout), &dirs); err != nil || dirs.StateDir == "" {
		t.Fatalf("lotan config --paths = %v\n%s%s", err, paths.Stdout, paths.Stderr)
	}
	seedBenchRun(t, dirs.StateDir, "run-itest", "golden")
	benchPath := "/api/v1/clients/" + client.GetClientId() + "/benchmarks"
	benchGet := func(path string, into proto.Message) {
		t.Helper()
		code, body := hubCall(t, s, http.MethodGet, path, s.Token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, code, body)
		}
		if bytes.Contains(body, []byte(benchTranscript)) || bytes.Contains(body, []byte(benchTrialError)) {
			t.Fatalf("GET %s leaks a trial's transcript or error: %s", path, body)
		}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, into); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
	}
	var list hubpb.BenchListResult
	benchGet(benchPath, &list)
	if runs := list.GetRuns(); len(runs) != 1 || runs[0].GetId() != "run-itest" || runs[0].GetHarnessVersion() != "1.11.0" {
		t.Fatalf("GET %s = %v, want the stored run with its harness version", benchPath, &list)
	}
	var detail hubpb.BenchRunDetail
	benchGet(benchPath+"/runs/run-itest", &detail)
	if arms := detail.GetArms(); len(arms) != 2 || !arms[0].GetMedianKnown() || arms[0].GetMedianTokens() != 90 || !arms[0].GetCostPerPassKnown() || !arms[0].GetEfficiencyKnown() {
		t.Fatalf("GET %s/runs/run-itest = %v, want both arms with median, cost-per-pass and efficiency", benchPath, &detail)
	}
	if code, body := hubCall(t, s, http.MethodGet, benchPath, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET %s = %d %s, want 401", benchPath, code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, benchPath, s.Token, nil); code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
		t.Fatalf("POST %s = %d %s, want no mutation route", benchPath, code, body)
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
	// itaudit:drift-reviewed=lotan-x98c4
	// The planned-PR exception of release control needs a controlled
	// repository; IT-HUB-21 drives it.
	// itaudit:drift-reviewed=lotan-cxpa7.14
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-02",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/admission/research-and-hub/spec.md#Centralized hub bead dispatch and capability-aware routing",
			"openspec/specs/lotan/admission/research-and-hub/spec.md#Lease TTL expiry, handoff release, and stale-worker fencing",
			"openspec/specs/lotan/admission/drains-and-priority/spec.md#One-bead drains",
			"openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub dispatch HTTP+SSE API and dashboard views",
			"openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Server-enforced approvals, holds, and untrusted-repo isolation",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release-train capability gate and PR classification",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Server-side async PR closeout worker over detached mirror worktrees",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-side continuous branch sync for held pull requests",
			"openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Server-backed PR ready action and `gate:draft-pr` approval flow",
		},
		Invariant:      "wiring:server-release-train-branch-sync-and-dependency-prs",
		RegressionBead: "lotan-tx9z",
	})
	e := NewEnv(t)
	dolt := StartDolt(t, DoltIssue{ID: hubRun, Title: "one", Priority: 1})
	// The worker's own bd reads the same shared tracker the hub claimed in.
	p := 1
	e.InstallShim("bd", &BdState{Actor: "itest", EnforceActor: true, Beads: []BdBead{{Record: beads.Record{
		ID: hubRun, Title: "one", Status: beads.StatusInProgress, IssueType: "task", Priority: &p,
	}, Assignee: "lotan-hub"}}})
	s := e.StartServer("--strict-worker-auth", "--repos-config", hubReposConfig(e, dolt), "--dispatch-interval", "100ms")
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
	WaitFor(t, hubWait, "the completed one-bead drain to be removed", func() bool {
		return !slices.Contains(hubDrainIDs(t, s), hubRun)
	})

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
	// Formerly IT-HUB-11 (invariant wiring:server-release-train-branch-sync-and-dependency-prs).
	t.Run("forge", func(t *testing.T) {
		runITHub11ServerForgeIsPureGoHTTP(t)
	})
	t.Run("train", func(t *testing.T) {
		runITHub11ReleaseTrainBranchSync(t)
	})
	t.Run("pr_ready", func(t *testing.T) {
		runITHub02PRReady(t)
	})
}

// ---- IT-HUB-11 (forge, folded into IT-HUB-02) -------------------------------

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
	// BaseSHA is base.sha of the pull request; "" defaults to g.mainSHA (or forgeBaseSHA).
	BaseSHA string
	// Merged marks it merged at MergeSHA. Closed marks it closed without merging.
	// Draft marks it as a draft pull request.
	Merged   bool
	Closed   bool
	Draft    bool
	MergeSHA string
	// Author is the PR author's login; "" is "dev".
	Author string
	Body   string
	Labels []string
	// Files is the PR's changed file paths; empty defaults to ["go.mod"].
	Files []string
	// State is the pull request's mergeable_state; "" is "clean". "dirty"
	// also reports mergeable=false.
	State string
	// CI is the head's Actions verdict: "success" (default), "pending",
	// "failure", "held" (action_required: GitHub holds a bot PR's runs for
	// approval), or "unknown" (no workflow runs).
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

	mu             sync.Mutex
	prs            []forgePR
	calls          []string
	mints          int
	merges         []map[string]string
	updates        []map[string]string
	patches        []map[string]string
	comments       []map[string]string
	readyMutations []string
	runs           map[string][]map[string]any
	heads          int
	// mainSHA is main's head; "" is forgeBaseSHA.
	mainSHA string
	// repoFullName is the owner/name reported in head.repo and base.repo; "" defaults to "org/app".
	repoFullName string
	// ext serves the routes a scenario mounts beyond these (mount).
	ext *http.ServeMux

	// actions is IT-HUB-14's (folded into IT-HUB-09) completed workflow-run history, newest first on
	// the wire; nil leaves the Actions list answering the per-SHA stub.
	actions []fakeActionsRun
}

// mount installs ext ahead of the fake's built-in routes, so ext can both add
// endpoints and override built-in ones.
func (g *fakeGitHub) mount(ext *http.ServeMux) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ext = ext
}

// setMain moves main's head to sha.
func (g *fakeGitHub) setMain(sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mainSHA = sha
}

func newFakeGitHub(t testing.TB, pub *rsa.PublicKey, prs []forgePR) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{pub: pub, prs: prs, runs: map[string][]map[string]any{}}
	m := http.NewServeMux()
	m.HandleFunc("POST /app/installations/{id}/access_tokens", g.mint)
	m.HandleFunc("GET /repos/org/app/pulls", g.authed(g.list))
	m.HandleFunc("POST /repos/org/app/pulls", g.authed(g.create))
	m.HandleFunc("GET /repos/org/app/pulls/{n}", g.authed(g.detail))
	m.HandleFunc("PATCH /repos/org/app/pulls/{n}", g.authed(g.patch))
	m.HandleFunc("POST /repos/org/app/issues/{n}/comments", g.authed(g.comment))
	m.HandleFunc("GET /repos/org/app/pulls/{n}/files", g.authed(func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.PathValue("n"))
		files := []string{"go.mod"}
		g.mu.Lock()
		for _, p := range g.prs {
			if p.Number == n && len(p.Files) > 0 {
				files = slices.Clone(p.Files)
				break
			}
		}
		g.mu.Unlock()
		out := make([]map[string]any, 0, len(files))
		for _, f := range files {
			out = append(out, map[string]any{"filename": f})
		}
		g.json(w, http.StatusOK, out)
	}))
	m.HandleFunc("PUT /repos/org/app/pulls/{n}/merge", g.authed(g.merge))
	m.HandleFunc("PUT /repos/org/app/pulls/{n}/update-branch", g.authed(g.updateBranch))
	m.HandleFunc("POST /graphql", g.authed(g.graphql))
	m.HandleFunc("GET /repos/org/app/git/ref/heads/{branch...}", g.authed(func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		sha := cmp.Or(g.mainSHA, forgeBaseSHA)
		g.mu.Unlock()
		g.json(w, http.StatusOK, map[string]any{"ref": "refs/heads/main", "object": map[string]any{"sha": sha, "type": "commit"}})
	}))
	m.HandleFunc("GET /repos/org/app/actions/runs/{id}/attempts/{attempt}/jobs", g.authed(g.actionsJobs))
	m.HandleFunc("GET /repos/org/app/actions/runs", g.authed(func(w http.ResponseWriter, r *http.Request) {
		if g.actionsRunList(w, r) {
			return
		}
		sha := r.URL.Query().Get("head_sha")
		if custom, ok := g.runsFor(sha); ok {
			g.json(w, http.StatusOK, map[string]any{"workflow_runs": custom})
			return
		}
		if g.ciOf(sha) == "unknown" || g.isMergeSHA(sha) {
			g.json(w, http.StatusOK, map[string]any{"workflow_runs": []map[string]any{}})
			return
		}
		run := map[string]any{"id": 1, "workflow_id": 1, "name": "ci", "head_sha": sha, "status": "completed", "conclusion": "success"}
		switch g.ciOf(sha) {
		case "pending":
			run["status"], run["conclusion"] = "in_progress", ""
		case "failure":
			run["conclusion"] = "failure"
		case "held":
			run["conclusion"] = "action_required"
		}
		g.json(w, http.StatusOK, map[string]any{"workflow_runs": []map[string]any{run}})
	}))
	m.HandleFunc("GET /repos/org/app/commits/{sha}/status", g.authed(func(w http.ResponseWriter, _ *http.Request) {
		g.json(w, http.StatusOK, map[string]any{"state": "success", "statuses": []any{}})
	}))
	m.HandleFunc("GET /repos/org/app/contents/{path...}", g.authed(func(w http.ResponseWriter, _ *http.Request) {
		g.json(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	}))
	m.HandleFunc("GET /repos/org/app/actions/workflows/{wf}/runs", g.authed(func(w http.ResponseWriter, _ *http.Request) {
		g.json(w, http.StatusOK, map[string]any{"total_count": 0, "workflow_runs": []any{}})
	}))
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		g.record(r.Method + " " + r.URL.Path + " (unhandled)")
		http.NotFound(w, r)
	})
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		ext := g.ext
		g.mu.Unlock()
		if ext != nil {
			if _, pattern := ext.Handler(r); pattern != "" {
				ext.ServeHTTP(w, r)
				return
			}
		}
		m.ServeHTTP(w, r)
	}))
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
	repo := cmp.Or(g.repoFullName, "org/app")
	out := map[string]any{
		"number": p.Number, "node_id": fmt.Sprintf("PR_kwDO%d", p.Number), "title": p.Title, "body": p.Body, "state": "open", "draft": p.Draft,
		"html_url": "https://github.example/" + repo + "/pull/" + strconv.Itoa(p.Number),
		"user":     map[string]any{"login": cmp.Or(p.Author, "dev")}, "labels": labels,
		"head":      map[string]any{"ref": p.Ref, "sha": p.SHA, "repo": map[string]any{"full_name": repo}},
		"base":      map[string]any{"ref": "main", "sha": cmp.Or(p.BaseSHA, g.mainSHA, forgeBaseSHA), "repo": map[string]any{"full_name": repo}},
		"mergeable": state != "dirty", "mergeable_state": state,
	}
	if p.Merged {
		out["state"], out["merged_at"], out["merge_commit_sha"] = "closed", "2026-01-01T00:00:00Z", p.MergeSHA
	} else if p.Closed {
		out["state"] = "closed"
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
		if head != "" && head != "org:"+p.Ref || head == "" && (p.Merged || p.Closed) {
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

// indexLocked is the position of PR n in prs (open, closed, or merged), or -1. g.mu is held.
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
	mergeSHA := body["sha"]
	g.mu.Lock()
	g.merges = append(g.merges, body)
	if i := g.indexLocked(body["number"]); i >= 0 {
		g.prs[i].Merged = true
		if g.prs[i].MergeSHA == "" {
			g.prs[i].MergeSHA = fmt.Sprintf("%040x", 0xdead0000+g.prs[i].Number)
		}
		mergeSHA = g.prs[i].MergeSHA
	}
	g.mu.Unlock()
	g.json(w, http.StatusOK, map[string]any{"merged": true, "sha": mergeSHA, "message": "Pull Request successfully merged"})
}

func (g *fakeGitHub) patch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	n := r.PathValue("n")
	g.mu.Lock()
	g.patches = append(g.patches, map[string]string{"number": n, "state": body.State})
	i := g.indexLocked(n)
	var wire map[string]any
	if i >= 0 {
		switch body.State {
		case "closed":
			g.prs[i].Closed = true
		case "open":
			g.prs[i].Closed = false
		}
		wire = g.wire(g.prs[i])
	}
	g.mu.Unlock()
	if wire == nil {
		http.NotFound(w, r)
		return
	}
	g.json(w, http.StatusOK, wire)
}

func (g *fakeGitHub) comment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	n := r.PathValue("n")
	g.mu.Lock()
	g.comments = append(g.comments, map[string]string{"number": n, "body": body.Body})
	id := len(g.comments)
	g.mu.Unlock()
	g.json(w, http.StatusCreated, map[string]any{"id": id, "body": body.Body})
}

func (g *fakeGitHub) setRuns(sha string, runs ...map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.runs[sha] = slices.Clone(runs)
}

func (g *fakeGitHub) runsFor(sha string) ([]map[string]any, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[sha]
	return slices.Clone(r), ok
}

func (g *fakeGitHub) isMergeSHA(sha string) bool {
	if sha == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.prs {
		if p.Merged && p.MergeSHA == sha {
			return true
		}
	}
	return false
}

func (g *fakeGitHub) patchCalls() []map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.patches)
}

func (g *fakeGitHub) commentCalls() []map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.comments)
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
	case i < 0 || g.prs[i].Merged:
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

func (g *fakeGitHub) graphql(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	id := body.Variables["id"]
	g.mu.Lock()
	g.readyMutations = append(g.readyMutations, id)
	for i := range g.prs {
		if fmt.Sprintf("PR_kwDO%d", g.prs[i].Number) == id {
			g.prs[i].Draft = false
		}
	}
	g.mu.Unlock()
	g.json(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"markPullRequestReadyForReview": map[string]any{
				"pullRequest": map[string]any{"isDraft": false},
			},
		},
	})
}

func (g *fakeGitHub) readyCalls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.readyMutations)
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
// lists pull requests, closes them out and merges another over REST alone: no
// mirror clone for a listing, no gh ever executed, a clean behind closeout
// archives the OpenSpec change without merging main into the PR branch and
// without running the branch's .lotan/scripts/openspec_archive.py, a
// conflicting closeout aborts cleanly with a failed merge-conflict audit row
// without pushing, and the release train refuses a capability merge until its
// window opens.
func runITHub11ServerForgeIsPureGoHTTP(t *testing.T) {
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
	e.Git("checkout", "--quiet", "-b", "feature/conflict")
	writeFile(t, filepath.Join(e.Repo, "main-moved.txt"), "branch conflict\n", 0o644)
	e.Git("add", ".")
	e.Git("commit", "--quiet", "-m", "fix: conflicting change")
	e.Git("push", "--quiet", "origin", "feature/conflict")
	conflictSHA := e.Git("rev-parse", "HEAD")
	e.Git("checkout", "--quiet", "main")
	writeFile(t, filepath.Join(e.Repo, "main-moved.txt"), "main moved\n", 0o644)
	e.Git("add", ".")
	e.Git("commit", "--quiet", "-m", "chore: main moves on")
	e.Git("push", "--quiet", "origin", "main")
	mainSHA := e.Git("rev-parse", "HEAD")

	keyPath, pub := writeForgeKey(t, e.Root)
	gh := newFakeGitHub(t, pub, []forgePR{
		{Number: 1, Title: "fix: widget", Ref: "feature/widget", SHA: widgetSHA, State: "behind"},
		{Number: 2, Title: "feat: a new capability", Ref: "feature/capability", SHA: capabilitySHA},
		{Number: 3, Title: "fix: conflict", Ref: "feature/conflict", SHA: conflictSHA, State: "dirty"},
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
	if err := json.Unmarshal(body, &listed); err != nil || len(listed.PRs) != 3 ||
		listed.PRs[0].Number != 1 || listed.PRs[1].Number != 2 || listed.PRs[1].Classification != "capability" || listed.PRs[1].ChecksState != "SUCCESS" ||
		listed.PRs[2].Number != 3 {
		t.Fatalf("GET /prs = %s (%v), want PRs #1, #2 (capability, green), and #3", body, err)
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
	// lands on the clean behind PR branch without merging main.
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
		strings.Contains(tree, "main-moved.txt") || !strings.Contains(tree, "widget.txt") {
		t.Errorf("upstream feature/widget tree after closeout:\n%s\nwant the change archived without merging main and the feature kept", tree)
	}
	if res := e.Run(t.Context(), e.Repo, "git", "--git-dir", e.Origin, "merge-base", "--is-ancestor", mainSHA, "feature/widget"); res.Code == 0 {
		t.Errorf("main (%s) was merged into clean behind feature/widget", mainSHA)
	}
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

	// A conflicting PR (State: "dirty") runs wt.Merge, aborts cleanly without
	// pushing, and records a failed pr.closeout.run audit row with reason
	// "merge-conflict".
	code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/3/closeout", s.Token, map[string]string{"headSha": conflictSHA})
	if code != http.StatusAccepted {
		t.Fatalf("POST /prs/3/closeout (conflicting PR) = %d %s, want 202", code, body)
	}
	WaitFor(t, hubWait, "the conflicting PR's pr.closeout.run audit row", func() bool { return len(closeoutAuditOutcomes(t, s)) > 2 })
	if got := closeoutAuditOutcomes(t, s); len(got) != 3 || !slices.Contains(got, "failed:merge-conflict") {
		t.Fatalf("pr.closeout.run audit outcomes %v, want failed:merge-conflict", got)
	}
	if got := upstream("rev-parse", "feature/conflict"); got != conflictSHA {
		t.Errorf("conflicting feature/conflict moved to %s, want it untouched at %s", got, conflictSHA)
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

// hubDrainEntry is the entry the hub's drain API reports for bead (nil when
// the drain is gone).
func hubDrainEntry(t testing.TB, s *Server, bead string) *hubpb.HubDrainEntry {
	t.Helper()
	var list hubpb.HubDrainList
	hubGet(t, s, hubRepoPath+"/drains", &list)
	for _, d := range list.GetDrains() {
		if d.GetBeadId() == bead {
			return d
		}
	}
	return nil
}

// hubDrainCloseout is the closeout the hub's drain API reports for epic (nil
// when none, or when the drain is gone).
func hubDrainCloseout(t testing.TB, s *Server, epic string) *hubpb.DrainCloseout {
	t.Helper()
	return hubDrainEntry(t, s, epic).GetCloseout()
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
// have, with no second integration pull request. Throughout, the hub's drain
// API and worker-mode `lotan drain status` (text and --json) surface the
// post-merge children and the post-merge closeout.
func TestITHubPostMergeTwoPhaseCloseout(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-10",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#Post-merge epic children wait for `epic/<id>` integration and target `base_ref`",
			"openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#Two-phase epic closeout integrates `epic/<id>` before closing post-merge children",
			"openspec/specs/lotan/web/dashboard-ui/spec.md#Mode and drain progress",
			"openspec/specs/lotan/cli/drains/spec.md#Worker-mode `lotan loop --hub-mode` and `lotan drain` hub proxy",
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
		"--dispatch-interval", "100ms", "--closeout-interval", "100ms")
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
	wantPostMerge := []string{postMerge, dependent}
	if p := hubDrainEntry(t, s, epic).GetProgress(); !slices.Equal(p.GetPostMerge(), wantPostMerge) || p.GetWedged() {
		t.Fatalf("drain progress of %s while its PR is open = %v, want postMerge %q and not wedged", epic, p, wantPostMerge)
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
	// The post-merge children stay unfinished until the scenario finishes
	// them, so the drain API and worker-mode `lotan drain status` (with the
	// admin token: the worker token is refused under --strict-worker-auth)
	// still report them beside the post-merge closeout.
	if p := hubDrainEntry(t, s, epic).GetProgress(); !slices.Equal(p.GetPostMerge(), wantPostMerge) || p.GetDone() || p.GetWedged() {
		t.Fatalf("drain progress of %s in post-merge = %v, want postMerge %q, not done and not wedged", epic, p, wantPostMerge)
	}
	res := e.Lotan(ctx, "drain", "status", epic, "--hub-token-file", s.TokenFile)
	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	wantCloseout := fmt.Sprintf("  closeout: post-merge (PR #%d", prs[0].Number)
	if res.Code != 0 || len(lines) < 3 || !strings.HasPrefix(lines[0], epic+" [epic] P1 1/3 closed, ") ||
		!strings.HasPrefix(lines[1], wantCloseout) || !slices.Contains(lines, "  post-merge: "+strings.Join(wantPostMerge, ", ")) ||
		strings.Contains(res.Stdout, "wedged:") {
		t.Fatalf("worker-mode lotan drain status %s: exit %d\nstdout: %s\nstderr: %s\nwant the summary line, %q... and the post-merge line, no wedged line",
			epic, res.Code, res.Stdout, res.Stderr, wantCloseout)
	}
	res = e.Lotan(ctx, "--json", "drain", "status", epic, "--hub-token-file", s.TokenFile)
	var status hubpb.HubDrainList
	if err := (protojson.UnmarshalOptions{}).Unmarshal([]byte(res.Stdout), &status); err != nil || res.Code != 0 || len(status.GetDrains()) != 1 ||
		status.GetDrains()[0].GetCloseout().GetStage() != "post-merge" ||
		!slices.Equal(status.GetDrains()[0].GetProgress().GetPostMerge(), wantPostMerge) {
		t.Fatalf("worker-mode lotan --json drain status %s: exit %d (%v)\nstdout: %s\nwant one drain in post-merge with progress.postMerge %q",
			epic, res.Code, err, res.Stdout, wantPostMerge)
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

// ---- IT-HUB-11 (folded into IT-HUB-02) --------------------------------------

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

// runITHub02PRReady proves the end-to-end hub -> Dolt -> hub_approvals ->
// hubforge GraphQL markPullRequestReadyForReview flow for POST .../prs/{n}/ready:
// a repo-scoped supervisor token is refused 409 approval-required for a draft PR
// whose bead carries gate:draft-pr, a human admin approves the card, and the
// retry marks the PR ready over GraphQL and audits pr.ready.
func runITHub02PRReady(t *testing.T) {
	e := NewEnv(t)
	e.InstallShim("gh", &GhState{})
	dolt := StartDolt(t, DoltIssue{
		ID: "app-p6l3j", Title: "gated draft pr", Priority: 1, Labels: []string{"gate:draft-pr"},
	})
	const gatedSHA = "1111111111111111111111111111111111111111"
	keyPath, pub := writeForgeKey(t, e.Root)
	gh := newFakeGitHub(t, pub, []forgePR{
		{Number: 71, Title: "feat: gated draft", Ref: "sched/p6l3j", SHA: gatedSHA, Draft: true},
	})
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf("[forge]\napp_id = %d\ninstallation_id = %d\nprivate_key_file = %q\napi_url = %q\ntimeout = \"10s\"\n",
		forgeAppID, forgeInstallationID, keyPath, gh.URL), 0o600)
	s := e.StartServer("--repos-config", forgeHubRepos(e, dolt, e.Origin), "--supervisor-config", supCfg)
	waitHubRepo(t, s)
	supToken := mintToken(t, s, "sup-pr-ready", "supervisor", hubRepoName)

	// 1. Gated draft PR opens a pending approval card and returns 409 approval-required.
	code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/71/ready", supToken,
		map[string]any{"headSha": gatedSHA, "reason": "checks green after fix"})
	if code != http.StatusConflict {
		t.Fatalf("gated draft without approval = %d %s, want 409", code, body)
	}
	var gatedResp struct {
		Error      string `json:"error"`
		ApprovalID string `json:"approvalId"`
		Approval   string `json:"approval"`
	}
	if err := json.Unmarshal(body, &gatedResp); err != nil || gatedResp.Error != "approval-required" || gatedResp.Approval != "pending" || gatedResp.ApprovalID == "" {
		t.Fatalf("gated response = %s, want approval-required pending with approvalId", body)
	}
	if got := gh.readyCalls(); len(got) != 0 {
		t.Fatalf("GraphQL mark-ready called before approval: %v", got)
	}

	// 2. Human admin approves the card; supervisor retries and succeeds over GraphQL.
	code, body = hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(gatedResp.ApprovalID)+"/decide", s.Token,
		map[string]any{"decision": "approve", "note": "approved for review"})
	if code != http.StatusOK {
		t.Fatalf("admin decide = %d %s, want 200", code, body)
	}
	code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/prs/71/ready", supToken,
		map[string]any{"headSha": gatedSHA, "reason": "checks green after fix"})
	if code != http.StatusOK {
		t.Fatalf("approved pr ready = %d %s, want 200", code, body)
	}
	var okResp struct {
		Ready        bool   `json:"ready"`
		Number       int    `json:"number"`
		HeadSHA      string `json:"headSha"`
		AlreadyReady bool   `json:"alreadyReady"`
		BeadID       string `json:"beadId"`
		ApprovalID   string `json:"approvalId"`
	}
	if err := json.Unmarshal(body, &okResp); err != nil || !okResp.Ready || okResp.Number != 71 || okResp.HeadSHA != gatedSHA || okResp.AlreadyReady || okResp.BeadID != "app-p6l3j" || okResp.ApprovalID != gatedResp.ApprovalID {
		t.Fatalf("200 body = %s, unexpected", body)
	}
	if got := gh.readyCalls(); !slices.Equal(got, []string{"PR_kwDO71"}) {
		t.Fatalf("GraphQL mark-ready calls = %v, want [PR_kwDO71]", got)
	}

	// 3. Audit log recorded the ok pr.ready row with the caller's reason.
	code, body = hubCall(t, s, http.MethodGet, "/api/v1/audit?action=pr.ready", s.Token, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"outcome":"ok"`) || !strings.Contains(string(body), `"checks green after fix"`) {
		t.Fatalf("audit pr.ready = %d %s, want ok row with reason", code, body)
	}
}

// runITHub11ReleaseTrainBranchSync (folded into IT-HUB-02): a real
// lotan-server with a [forge], a watching [release_train] with a short
// branch-sync interval and a [dependencies] table, over a loopback fake GitHub
// and a bare upstream repository, starts in patch-only and splits the held
// feat: and major Release Please PRs from the Renovate/Dependabot ones; merges
// Patch and Minor Release Please PRs but never a Major one; lets a human admin
// (never a supervisor) merge one green, clean, held PR directly without
// leaving patch-only; watches held feat: PRs for merge conflicts only (never a
// Release Please or dependency PR), making no PUT /pulls/{n}/update-branch
// call for a BEHIND PR, persisting a DIRTY PR's conflict and waking once per
// (head, base) pair, and clearing it once the PR is mergeable again; and
// returns silently to patch-only when a new .0 release is tagged upstream.
func runITHub11ReleaseTrainBranchSync(t *testing.T) {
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
		{Number: 3, Title: "feat: conflicts with main", Ref: "feature/conflict", SHA: sha(3), State: "dirty", UpdateConflict: true},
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
watch_interval = "100ms"
sync_held_prs = true
sync_interval = "100ms"

[dependencies]
authors = ["renovate[bot]", "dependabot[bot]"]
`, forgeAppID, forgeInstallationID, keyPath, gh.URL), 0o600)
	s := e.StartServer("--repos-config", forgeHubRepos(e, dolt, e.Origin), "--supervisor-config", supCfg)
	waitHubRepo(t, s)
	wakeSup := connectHubSupervisor(t, s, "it-hub-11")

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

	// 3. A human admin's direct merge (override) needs green CI, a
	// non-conflicting branch (BEHIND is allowed) and no release hold, and
	// leaves the repository in patch-only.
	if code, body := merge(s.Token, 1, true); code != http.StatusConflict || gateError(body) != "ci-pending" {
		t.Fatalf("override merge while CI is pending = %d %s, want 409 ci-pending", code, body)
	}
	gh.edit(t, 1, func(p *forgePR) { p.CI = "success"; p.State = "dirty" })
	if code, body := merge(s.Token, 1, true); code != http.StatusConflict || gateError(body) != "pr-conflicting" {
		t.Fatalf("override merge of a conflicting branch = %d %s, want 409 pr-conflicting", code, body)
	}
	gh.edit(t, 1, func(p *forgePR) { p.State = "behind"; p.UpdateConflict = true })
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
		t.Fatalf("override merge of a green, behind held PR = %d %s, want 200", code, body)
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

	// 4. The continuous BranchSyncer only watches held PRs for conflicts: it
	// never PUTs update-branch (not for the BEHIND #2, nor for the Release
	// Please #4/#5 or dependency #7 PRs), records the DIRTY #3 as a conflict
	// and wakes the supervisor once for its (head, base) pair.
	updatedOf := func(n int) []string {
		var heads []string
		for _, u := range gh.updateCalls() {
			if u["number"] == strconv.Itoa(n) {
				heads = append(heads, u["expected_head_sha"])
			}
		}
		return heads
	}
	// Only #3 counts: a tick may also see #1 in its short DIRTY phase above
	// and rightly wake for it.
	conflictWakes := func() (n int) {
		for _, w := range wakeSup.snapshot() {
			if w.GetFlow() == "branch-sync" && w.GetKind() == "branch-sync-conflict" && w.GetTarget() == "#3" {
				n++
			}
		}
		return n
	}
	WaitFor(t, hubWait, "the branch syncer to record the conflict of #3 in GET /prs", func() bool {
		p3, _ := gateFind(prs(""), 3)
		return p3.SyncStatus == "conflict"
	})
	wake := wakeSup.waitWake(t, "branch-sync", "branch-sync-conflict", "head_sha", sha(3))
	if facts := wakeFacts(t, wake); facts["number"] != float64(3) || facts["base_sha"] == "" {
		t.Errorf("branch-sync-conflict wake facts = %v, want PR #3 with its base sha", facts)
	}
	list := prs("")
	if p3, _ := gateFind(list, 3); p3.SyncError == "" || p3.MergeStateStatus != "DIRTY" || p3.ReadyToMerge {
		t.Errorf("PR #3 after the conflict = %+v, want the sync error shown on a dirty, not-ready branch", p3)
	}
	if p2, _ := gateFind(list, 2); p2.SyncStatus != "" || p2.HeadSHA != sha(2) || p2.MergeStateStatus != "BEHIND" || !p2.ReadyToMerge {
		t.Errorf("PR #2 = %+v, want an untouched BEHIND head that is ready to merge", p2)
	}
	rt = train()
	if p3, _ := gateFind(rt.HeldPRs, 3); p3.SyncStatus != "conflict" || p3.SyncError == "" {
		t.Errorf("GET /release-train PR #3 = %+v, want syncStatus conflict", p3)
	}
	// Further ticks list the open PRs again but never PUT update-branch and
	// never wake again for the unchanged (head, base) pair.
	const listCall = "GET /repos/org/app/pulls"
	ticks := gh.count(listCall)
	WaitFor(t, hubWait, "three more branch-sync ticks", func() bool { return gh.count(listCall) >= ticks+3 })
	if got := gh.updateCalls(); len(got) != 0 {
		t.Errorf("the branch syncer called update-branch: %v, want none (BEHIND PRs are mergeable, DIRTY #3 is only recorded)", got)
	}
	if n := conflictWakes(); n != 1 {
		t.Errorf("%d branch-sync-conflict wakes after several ticks, want exactly one for #3's (head, base) pair", n)
	}

	// Manual update-branch is unchanged: 409 merge-conflict for #3, 409
	// head-moved for a stale head, 202 pinned to the current head of #2.
	if code, body := post(s.Token, "/prs/3/update-branch", map[string]string{"headSha": gh.headOf(t, 3)}); code != http.StatusConflict || gateError(body) != "merge-conflict" {
		t.Errorf("POST /prs/3/update-branch = %d %s, want 409 merge-conflict", code, body)
	}
	if code, body := post(s.Token, "/prs/2/update-branch", map[string]string{"headSha": sha(99)}); code != http.StatusConflict || gateError(body) != "head-moved" {
		t.Errorf("POST /prs/2/update-branch with a stale head = %d %s, want 409 head-moved", code, body)
	}
	if code, body := post(s.Token, "/prs/2/update-branch", map[string]string{"headSha": sha(2)}); code != http.StatusAccepted || !strings.Contains(string(body), `"updated":true`) {
		t.Errorf("POST /prs/2/update-branch = %d %s, want 202 updated", code, body)
	}
	if got := updatedOf(2); !slices.Equal(got, []string{sha(2)}) {
		t.Errorf("update-branch of #2 expected heads %v, want only the manual call's %s", got, sha(2))
	}
	if p2, _ := gateFind(prs(""), 2); p2.SyncStatus != "synced" || p2.HeadSHA == sha(2) {
		t.Errorf("PR #2 after the manual update = %+v, want a new head and syncStatus synced", p2)
	}

	// The conflict resolves (#3 is now only BEHIND, hence MERGEABLE): the
	// syncer clears the stored conflict without updating the branch.
	gh.edit(t, 3, func(p *forgePR) { p.State = "behind" })
	WaitFor(t, hubWait, "the branch syncer to clear the resolved conflict of #3", func() bool {
		p3, _ := gateFind(prs(""), 3)
		return p3.SyncStatus == "synced" && p3.MergeStateStatus == "BEHIND"
	})
	if got := updatedOf(3); !slices.Equal(got, []string{sha(3)}) {
		t.Errorf("update-branch of #3 expected heads %v, want only the manual call's %s", got, sha(3))
	}
	for _, n := range []int{4, 5, 6, 7, 8} {
		if got := updatedOf(n); len(got) != 0 {
			t.Errorf("update-branch was called on PR #%d (Release Please, dependency or merged): %v", n, got)
		}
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

// ---- IT-HUB-09 (alerts) -----------------------------------------------------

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
	return connectHubSupervisorAs(t, s, id, s.Token)
}

// connectHubSupervisorAs is connectHubSupervisor with token as the bearer.
func connectHubSupervisorAs(t testing.TB, s *Server, id, token string) *hubSupervisorStream {
	t.Helper()
	cc, err := grpc.NewClient(s.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+token))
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
func runITHub09AlertsFlowWebhookFeedAndRestart(t *testing.T) {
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
// and merges on the shared mirror, with no flow failing. A drained epic whose
// only pre-merge child is blocked on a person is reported wedged by the drain
// API and wakes the supervisor once as epic-wedged, while its post-merge
// deploy child, not yet integrated, never gets a deploy card.
func TestITHub09FlowsAndAlerts(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=lotan-q81xw.4 (renovate-fix never merges, major file/stateful gating, rollout/soak/deploy holds: hubserver TestRenovateMergeRefusedDuringRolloutSoakDeployHoldAndForFixOrMajorBypass, TestSupervisorDirectMergeMajorRenovateFailsClosed; scheduler TestGrantsRenovateFixBeadIsNeverClaimedUnderAMerge)
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-09",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Authenticated alert push webhook and recurring-noise re-wake",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Symlink-friendly file and environment secret sourcing for alert feeds and webhooks",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Opt-in server-hosted deterministic supervisor flows and durable flow state",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Safe coexistence of server-hosted flows over shared hub backends",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Server-hosted `unblock` flow emits `epic-wedged` wakes for Hub-managed and standalone epic drains",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Server-hosted `deploy` flow withholds `post-merge` deploy beads until `CloseoutPostMerge`",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Renovate merge approvals and server-side execution",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Server-hosted deterministic DevOps flow and migration v10 time-series store",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Scoped DevOps telemetry ingestion and read-only query API",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Durable incident ledger (migration v15) and subscriber-based DefectsFlow integration",
			"openspec/specs/lotan/observability/metrics-and-logs/spec.md#Server-side OTLP telemetry and bounded-cardinality DevOps velocity metrics",
			"openspec/specs/lotan/configuration/lifecycle/spec.md#Committable numeric-only lifecycle devops SLOs and local-only supervisor devops policy",
		},
		Invariant: "concurrency:server-flows-share-hub-backends",
	})
	t.Run("alerts", func(t *testing.T) {
		runITHub09AlertsFlowWebhookFeedAndRestart(t)
	})
	t.Run("coexist", func(t *testing.T) {
		runITHub09ServerFlowsFailClosedAndCoexist(t, ctx)
	})
	// Formerly IT-HUB-14.
	t.Run("devops", func(t *testing.T) {
		runITHub14DevOpsVelocityFlowIngestAndMetrics(t, ctx)
	})
	t.Run("alerts_defects_subscriber", func(t *testing.T) {
		runITHub09AlertsDefectsSubscriber(t)
	})
}

// runITHub09AlertsDefectsSubscriber verifies the unified AlertsFlow ->
// DefectsFlow IncidentSubscriber path: a push alert webhook persists one open
// alert-sourced hub_incidents row visible on GET /incidents, and a repeat fire
// reuses that row with no extra bead.
func runITHub09AlertsDefectsSubscriber(t *testing.T) {
	e := NewEnv(t)
	dolt := StartDolt(t)
	repos := forgeHubRepos(e, dolt, e.Origin)
	whSecret := filepath.Join(e.Root, "grafana-secret")
	writeFile(t, whSecret, "itest-sub-webhook-secret\n", 0o600)
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[flows.alerts]
enabled = true

[flows.defects]
enabled = true

[defects]
drain_mode = "bead-only"
max_open_defects_per_repo = 4
storm_threshold = 10
storm_window = "1h"
storm_cooldown = "24h"

[alerts.webhooks.grafana]
secret_file = %q
target_repo = %q
`, whSecret, hubRepoName), 0o600)

	s := e.StartServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg)
	waitHubRepo(t, s)

	const hook = "/api/v1/alerts/webhook/grafana"
	fire := func(fp, summary string) {
		t.Helper()
		code, out := hubCall(t, s, http.MethodPost, hook, "itest-sub-webhook-secret", grafanaPayload("firing", fp, summary))
		if code != http.StatusOK {
			t.Fatalf("POST %s (%s) = %d %s, want 200", hook, fp, code, out)
		}
	}

	type incidentRow struct {
		IncidentID      string `json:"incidentId"`
		Source          string `json:"source"`
		SourceKind      string `json:"sourceKind"`
		Status          string `json:"status"`
		OccurrenceCount int    `json:"occurrenceCount"`
	}
	type incidentList struct {
		Incidents []incidentRow `json:"incidents"`
	}
	listIncidents := func() []incidentRow {
		code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/incidents", s.Token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET incidents = %d %s", code, body)
		}
		var doc incidentList
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode incidents: %v (%s)", err, body)
		}
		return doc.Incidents
	}

	// First fire: creates one open alert-sourced hub_incidents row and one bead.
	fire("fp-fresh-sub", "Fresh checkout latency spike")
	incs := listIncidents()
	if len(incs) != 1 || incs[0].Status != "open" || incs[0].SourceKind != "webhook" {
		t.Fatalf("incidents after first fire = %+v, want 1 open webhook-sourced hub_incidents row", incs)
	}
	firstID := incs[0].IncidentID
	if created := dolt.Created(); len(created) != 1 {
		t.Fatalf("Dolt created beads after first fire = %+v, want 1", created)
	}

	// Repeat fire: reuses the same hub_incidents row with no extra bead.
	fire("fp-fresh-sub", "Fresh checkout latency spike")
	incs = listIncidents()
	if len(incs) != 1 || incs[0].IncidentID != firstID {
		t.Fatalf("incidents after repeat fire = %+v, want same row %s reused", incs, firstID)
	}
	if created := dolt.Created(); len(created) != 1 {
		t.Fatalf("Dolt created beads after repeat fire = %+v, want 1 (no extra bead)", created)
	}
}

func runITHub09ServerFlowsFailClosedAndCoexist(t *testing.T, ctx context.Context) {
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
	// A deploy bead and a drained bead held back by an open blocker; an epic
	// wedged on its blocked, needs-human pre-merge child (which also keeps the
	// closeout runner from integrating it) beside a post-merge deploy child.
	const deployBead, gatedBead, blockerBead = "app-deploy", "app-gated", "app-blocker"
	const wedgedEpic, heldChild, postMergeDeploy = "app-wedged", "app-wedged.1", "app-wedged.2"
	dolt := StartDolt(t,
		DoltIssue{ID: deployBead, Title: "Deploy the widget service", Labels: []string{"deploy"}},
		DoltIssue{ID: gatedBead, Title: "Feature gated on the blocker", Blockers: []string{blockerBead}},
		DoltIssue{ID: blockerBead, Title: "Upstream blocker"},
		DoltIssue{ID: wedgedEpic, Title: "Ship the gadget", IssueType: "epic"},
		DoltIssue{ID: heldChild, Title: "Build the gadget", Parent: wedgedEpic, Status: "blocked", Labels: []string{"needs-human"}},
		DoltIssue{ID: postMergeDeploy, Title: "Deploy the gadget from main", Parent: wedgedEpic, Labels: []string{"deploy", "post-merge"}},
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
		majorSHA = "5555555555555555555555555555555555555555"
	)
	gh := newFakeGitHub(t, pub, []forgePR{
		{Number: 1, Title: "fix: widget", Ref: "feature/widget", SHA: widgetSHA, State: "behind"},
		{Number: 2, Title: "chore(deps): update module foo from 1.2.3 to 1.2.4", Ref: "renovate/foo", SHA: patchSHA, Author: "renovate[bot]",
			Files: []string{"infra/instances/infra/vault-secrets-operator/values.yaml"}},
		{Number: 3, Title: "feat(deps): add bar support from 2.1.0 to 2.2.0", Ref: "renovate/bar", SHA: capSHA, Author: "renovate[bot]"},
		{Number: 4, Title: "chore(deps): update major baz from 1.0.0 to 2.0.0", Ref: "renovate/baz", SHA: majorSHA, Author: "renovate[bot]"},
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
	// The deploy bead, the gated bead and the wedged epic are drained before
	// the flows start, so their first tick sees them.
	for _, bead := range []string{deployBead, gatedBead, wedgedEpic} {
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
		t.Errorf("REST merges %v, want only the patch-safe Renovate PR #2 pinned to %s (capability PR #3 held by the release train, major PR #4 awaiting approval)", merges, patchSHA)
	}

	// RenovateFlow opened a pending renovate-merge card for major PR #4;
	// operator approval executes the pinned merge server-side and audits it.
	var renCard struct {
		ApprovalID string
		Status     string
	}
	WaitFor(t, hubWait, "RenovateFlow to publish the renovate-merge approval card for #4", func() bool {
		code, body := hubCall(t, s, http.MethodGet, "/api/v1/approvals?kind=renovate-merge", s.Token, nil)
		var out struct {
			Approvals []struct {
				ApprovalID string `json:"approvalId"`
				TargetRef  string `json:"targetRef"`
				Status     string `json:"status"`
			} `json:"approvals"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
			return false
		}
		for _, a := range out.Approvals {
			if a.TargetRef == "#4" {
				renCard.ApprovalID, renCard.Status = a.ApprovalID, a.Status
				return true
			}
		}
		return false
	})
	if renCard.Status != "pending" {
		t.Fatalf("renovate-merge card %s is %q, want pending", renCard.ApprovalID, renCard.Status)
	}
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+renCard.ApprovalID+"/decide", s.Token, map[string]string{"decision": "approve", "note": "merge major"}); code != http.StatusOK {
		t.Fatalf("POST approvals/%s/decide = %d %s, want 200", renCard.ApprovalID, code, body)
	}
	_, _, merges = gh.snapshot()
	if len(merges) != 2 || merges[1]["number"] != "4" || merges[1]["sha"] != majorSHA {
		t.Errorf("REST merges after renovate-merge approval = %v, want PR #4 merged at %s", merges, majorSHA)
	}
	if rows := hubAuditRows(t, s, "pr.merge"); !slices.Equal(rows, []string{"ok:merge major"}) {
		t.Errorf("pr.merge audit rows = %v, want [ok:merge major]", rows)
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
	if want := []string{blockerBead, deployBead, gatedBead, wedgedEpic}; !slices.Equal(drainedIDs, want) {
		t.Errorf("hub drains %q, want %q (the blocker admitted beside the three drains)", drainedIDs, want)
	}

	// UnblockFlow: the drain API reports the epic wedged, and the supervisor
	// gets one epic-wedged wake for it under the hub repository's client.
	wedged := hubDrainEntry(t, s, wedgedEpic).GetProgress()
	if !wedged.GetWedged() || !strings.Contains(wedged.GetWedgedReason(), "needs-human: "+heldChild) ||
		!strings.Contains(wedged.GetWedgedReason(), "post-merge: "+postMergeDeploy) || wedged.GetWorkable() != 0 {
		t.Errorf("drain progress of %s = %v, want wedged with a reason naming %s (needs-human) and %s (post-merge), 0 workable",
			wedgedEpic, wedged, heldChild, postMergeDeploy)
	}
	wake := sup.waitWake(t, "unblock", "epic-wedged", "epic", wedgedEpic)
	var wakeDetails struct {
		Severity string `json:"severity"`
		DedupKey string `json:"dedup_key"`
	}
	if err := json.Unmarshal([]byte(wake.GetDetailsJson()), &wakeDetails); err != nil || wake.GetTarget() != wedgedEpic ||
		wakeDetails.Severity != "escalate" || wakeDetails.DedupKey != "unblock|epic-wedged|hub:"+hubRepoName+"|"+wedgedEpic {
		t.Errorf("epic-wedged wake = %v (%v), want target %s, escalate, dedup key unblock|epic-wedged|hub:%s|%s",
			wake, err, wedgedEpic, hubRepoName, wedgedEpic)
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
	// The decision reaches the supervisor as an actionable wake, so no
	// supervisor opens an escalation about what the operator just did.
	WaitFor(t, hubWait, "the actionable approval-decided wake for "+card.ApprovalID, func() bool {
		for _, w := range sup.snapshot() {
			var d struct{ Severity string }
			if w.GetKind() == "approval-decided" && w.GetTarget() == card.ApprovalID &&
				json.Unmarshal([]byte(w.GetDetailsJson()), &d) == nil && d.Severity == "actionable" {
				return true
			}
		}
		return false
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
	// DeployFlow ticked again to run the approved card, and every tick saw the
	// unintegrated post-merge deploy child: it never got a card.
	if code, body := hubCall(t, s, http.MethodGet, "/api/v1/approvals?kind=deploy", s.Token, nil); code != http.StatusOK ||
		strings.Contains(string(body), "deploy-"+postMergeDeploy+"-") {
		t.Errorf("GET /api/v1/approvals?kind=deploy = %d %s, want no card for the unintegrated post-merge %s", code, body, postMergeDeploy)
	}
	if n := slices.IndexFunc(sup.snapshot(), func(w *hubpb.SupervisorWake) bool {
		return w.GetKind() == "epic-wedged" && w.GetTarget() == wedgedEpic && w != wake
	}); n >= 0 {
		t.Errorf("the supervisor got a second epic-wedged wake for %s: %v", wedgedEpic, sup.snapshot()[n])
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
	if strings.Contains(tree, "openspec/changes/widget/") || !strings.Contains(tree, "-widget/proposal.md") || strings.Contains(tree, "main-moved.txt") {
		t.Errorf("upstream feature/widget tree after the closeout:\n%s\nwant the change archived without merging main", tree)
	}
	if res := e.Run(ctx, e.Repo, "git", "--git-dir", e.Origin, "merge-base", "--is-ancestor", mainSHA, "feature/widget"); res.Code == 0 {
		t.Errorf("main (%s) was merged into clean behind feature/widget", mainSHA)
	}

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

// hubDefectOrigin is the origin of GET /api/v1/repos/{repoId}/defects/{defectId}.
type hubDefectOrigin struct {
	Epic       string `json:"epic"`
	Bead       string `json:"bead"`
	Commit     string `json:"commit"`
	Confidence string `json:"confidence"`
}

func hubDefectOriginOf(t testing.TB, s *Server, defectID string) hubDefectOrigin {
	t.Helper()
	var out struct {
		Defect struct {
			Origin hubDefectOrigin `json:"origin"`
		} `json:"defect"`
	}
	hubGetJSON(t, s, hubRepoPath+"/defects/"+defectID, &out)
	return out.Defect.Origin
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
// a repro-first forward-fix bead; its escape retro links that bead caused-by
// to the confirmed epic and backfills the defect's origin, and files a
// caused-by sibling bead and a human-gated Tier-2 guardrail bead. A Grafana alert on the alert
// webhook adopts the open alert bead instead of filing a duplicate. A
// soak-correlated event collapses onto one deploy regression, rolls the
// runtime back to the previous commit and sets deploy_hold and release_hold;
// its forward-fix bead is linked caused-by to the epic of the deploy bead the
// soak recorded, while a deploy mapping to no epic falls back to its commit
// as legacy-unattributed.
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
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Canonical runtime defect ingestion with secret/PII redaction and taint framing",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Post-deploy smoke verification, soak window, and autonomous roll-forward runtime rollback",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Four deterministic defect circuit breakers and durable migration v7 store",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Mandatory originating-epic caused-by attribution on Dolt and defect beads",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Caused-by escape retro, sibling-defect sweep, and two-tier guardrail updater",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Authenticated defect, soak, retro, storm-resume, and runtime rollback HTTP APIs",
		},
	})
	e := NewEnv(t)
	const (
		epic       = "app-epic1"
		deployBead = "app-deploy1"
		alertBead  = "app-noisy1"
	)
	dolt := StartDolt(t,
		DoltIssue{ID: epic, Title: "Checkout revamp", IssueType: "epic"},
		DoltIssue{ID: deployBead, Title: "Deploy the checkout revamp", IssueType: "task", Parent: epic, Labels: []string{"deploy"}},
		DoltIssue{ID: alertBead, Title: "Disk pressure on db-1 (needs a bigger volume)", Labels: []string{"source:grafana"}},
	)
	// The hub deploys only commits that are on main.
	commit := func(subject string) string {
		e.Git("commit", "--quiet", "--allow-empty", "-m", subject)
		return e.Git("rev-parse", "HEAD")
	}
	sha1, sha2, sha3 := commit("chore: first release"), commit("feat: cart totals"), commit("chore: third release")
	e.Git("push", "--quiet", "origin", "main")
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
	// The event named no deploy and no soak exists yet: it correlates against
	// repository HEAD (mainSHA, which predates any epic) and falls back to
	// legacy-unattributed until the retro confirms the epic.
	if len(bead.CausedBy) != 0 || !slices.Contains(bead.Labels, "legacy-unattributed") ||
		!strings.Contains(bead.Metadata, `"origin_commit":"`+mainSHA+`"`) ||
		!strings.Contains(bead.Metadata, `"origin_confidence":"legacy-unattributed"`) {
		t.Errorf("forward-fix bead %s caused-by %v, labels %v, metadata %s; want legacy-unattributed on %s before the retro", checkoutBead, bead.CausedBy, bead.Labels, bead.Metadata, mainSHA)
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
	primary, _ := dolt.Issue(checkoutBead)
	if !slices.Equal(primary.CausedBy, []string{epic}) || slices.Contains(primary.Labels, "legacy-unattributed") ||
		!strings.Contains(primary.Metadata, `"origin_epic":"`+epic+`"`) ||
		!strings.Contains(primary.Metadata, `"origin_confidence":"confirmed"`) {
		t.Errorf("primary defect bead %s caused-by %v, labels %v, metadata %s; want the retro to link it caused-by %s with a confirmed defect_origin and clear legacy-unattributed", checkoutBead, primary.CausedBy, primary.Labels, primary.Metadata, epic)
	}
	if o := hubDefectOriginOf(t, s, checkout); o.Epic != epic || o.Confidence != "confirmed" {
		t.Errorf("defect %s origin %+v, want the retro's confirmed epic %s backfilled", checkout, o, epic)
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
	deploy := func(sha, bead string) (int, deployReply) {
		t.Helper()
		code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/deploy", s.Token, map[string]any{"adapter": "web", "beadId": bead, "deploySha": sha, "previousSha": sha1})
		var out deployReply
		_ = json.Unmarshal(body, &out)
		return code, out
	}
	code, dep := deploy(sha2, deployBead)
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
	fixBead, _ := dolt.Issue(fix.BeadID)
	if !slices.Equal(fixBead.CausedBy, []string{epic}) || !strings.Contains(fixBead.Metadata, `"origin_epic":"`+epic+`"`) ||
		!strings.Contains(fixBead.Metadata, `"origin_commit":"`+sha2+`"`) || slices.Contains(fixBead.Labels, "legacy-unattributed") {
		t.Errorf("deploy regression bead %+v, want caused-by %s (the deploy bead's epic) with defect_origin at %s", fixBead, epic, sha2)
	}
	if code, out := deploy(sha3, ""); code != http.StatusConflict || out.Error != "deploy-hold" {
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
	if code, out := deploy(sha3, ""); code != http.StatusBadGateway || out.Error != "rollback-failed" {
		t.Fatalf("deploy %s with failing smoke and rollback = %d %+v, want 502 rollback-failed", sha3, code, out)
	}
	sup.waitKind(t, "defects", "defect-rollback-failed")
	if st := listHubDefects(t, s, s.Token).Status; !st.Halted {
		t.Errorf("breaker state %+v after the failed rollback, want halted", st)
	}
	if dh, rh := hubHolds(t, s); !dh || !rh {
		t.Errorf("holds after the failed rollback: deploy=%v release=%v, want both kept", dh, rh)
	}
	// No deploy bead, attestation or merge commit maps sha3 to an epic.
	unmapped := listHubDefects(t, s, s.Token).defectWhere(t, "the unmapped deploy regression", func(d hubDefectRow) bool {
		return strings.HasPrefix(d.Title, "Deploy regression at "+sha3[:12])
	})
	if o := hubDefectOriginOf(t, s, unmapped.DefectID); o.Epic != "" || o.Commit != sha3 || o.Confidence != "legacy-unattributed" {
		t.Errorf("unmapped deploy regression origin %+v, want the legacy-unattributed fallback on %s", o, sha3)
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

	// Lotan rolls forward: main was never reverted.
	if got := e.Git("--git-dir", e.Origin, "rev-parse", "main"); got != mainSHA {
		t.Errorf("upstream main moved from %s to %s; a rollback must never revert main", mainSHA, got)
	}
	for _, bad := range []string{"panic", "database is locked", "itest-sentry-secret", "alice@example.com"} {
		if strings.Contains(s.Output(), bad) {
			t.Errorf("lotan-server output contains %q:\n%s", bad, s.Output())
		}
	}
}

// ---- IT-HUB-12 --------------------------------------------------------------

type releasePRItem struct {
	HubRepoID  string `json:"hubRepoId"`
	PRNumber   int    `json:"prNumber"`
	HeadRef    string `json:"headRef"`
	Component  string `json:"component"`
	Version    string `json:"version"`
	BumpKind   string `json:"bumpKind"`
	HeadSHA    string `json:"headSha"`
	State      string `json:"state"`
	CIState    string `json:"ciState"`
	ApprovalID string `json:"approvalId"`
	MergeSHA   string `json:"mergeSha"`
	LastError  string `json:"lastError"`
}

type approvalItem struct {
	ApprovalID string `json:"approvalId"`
	Kind       string `json:"kind"`
	TargetRef  string `json:"targetRef"`
	Status     string `json:"status"`
}

// TestITHubReleasePleasePRLifecycle: a real compiled lotan-server configured
// with [forge], [release_prs] (short intervals), and [repos."org/app".release]
// over a loopback fake GitHub, SQLite hubstore, and poisoned gh shim:
//  1. ignores legacy release-bump/* PRs while listing release-please--* PRs on
//     GET /api/v1/release-prs;
//  2. never updates a BEHIND Release Please PR's branch (zero UpdateBranch
//     calls, no syncing state) and performs exactly one durable close/reopen
//     nudge for a PR whose runs GitHub holds for approval, which persists
//     across a lotan-server restart;
//  3. merges two ready component PRs (one of them BEHIND) directly, one at a
//     time, holding the second until
//     the first's post-merge release workflow succeeds (-> released);
//  4. opens a release-pr-merge approval card for a major (1.0.0) PR, returns
//     409 (leaving the card pending) under release_hold (head-moved is covered
//     by the hubserver unit test), then returns 200 when clean and audits
//     approval.decide + pr.merge;
//  5. exercises the release-pipeline control plane:
//     refuses invalid [release_pipeline] startup configs with exit 2; scores a
//     migrations.go candidate as solo, detects a duplicate migration collision,
//     approves release-plan-approve, and refuses an incompatible capability PR
//     merge with 409 release-plan-blocked; holds a green Release Please PR at
//     SHA1 until an exact-head ReleaseReadiness attestation passes, refuses
//     RoleSupervisor 403 on /promote and /waive, supersedes SHA1 on SHA2, opens
//     the gate via RoleAdmin /waive + /promote, and merges at SHA2; freezes a
//     queued plan via /freeze and reports Ring 1 soak failure via /soak-result,
//     invoking rollback, release_hold + patch-only, freezing queued plans,
//     creating a caused-by defect:repro-required fix bead, and emitting SSE;
//  6. under release control and release_pr_merge = "human" (planCardLeg),
//     merges a run's minor Release Please PR on its approved plan's
//     authority with no release-pr-merge card, while the run of a major
//     version still opens the card.
func TestITHubReleasePleasePRLifecycle(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=lotan-x98c4
	// itaudit:drift-reviewed=lotan-xc5p6.20
	// Release control's changes to these rules apply only to a repository
	// with [repos."<id>".release_control]; this repository has none, and
	// IT-HUB-21 and the release control leg (planCardLeg) drive the
	// controlled variants.
	// itaudit:drift-reviewed=lotan-cxpa7.14
	// itaudit:drift-reviewed=lotan-cxpa7.20
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-12",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-side Release Please PR lifecycle manager",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release Please merge approval cards and fail-closed server execution",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Trusted per-repo release policy and multi-component epic closeout",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Deterministic release-plan risk scoring and migration collision gate",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Pre-release RC qualification gate before stable Release Please merge",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Risk-tiered release approval cards and human-only promotion or waiver",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Ringed post-release promotion and automatic train freeze on soak failure",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[release_pipeline]` config and trusted server `--supervisor-config` bounds",
			"openspec/specs/lotan/testing/spec.md#Release control integration journey",
		},
		Invariant: "wiring:server-release-please-pr-lifecycle",
	})
	e := NewEnv(t)
	// Poisoned: the hub must never run gh.
	e.InstallShim("gh", &GhState{})
	const originEpic = "app-epic17"
	dolt := StartDolt(t,
		DoltIssue{ID: originEpic, Title: "Ship v0.19.0 release pipeline", IssueType: "epic", Priority: 1},
	)

	keyPath, pub := writeForgeKey(t, e.Root)
	sha := func(n int) string { return fmt.Sprintf("%040x", 0xbeef0000+n) }
	const rpBase = "release-please--branches--main--components--"
	gh := newFakeGitHub(t, pub, []forgePR{
		{Number: 10, Title: "chore(main): release 0.14.1", Ref: "release-bump/0.14.1", SHA: sha(10), Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}},
		{Number: 11, Title: "chore(main): release comp-a 0.1.1", Ref: rpBase + "comp-a", SHA: sha(11), State: "behind", CI: "pending", Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}},
		{Number: 12, Title: "chore(main): release comp-b 0.2.0", Ref: rpBase + "comp-b", SHA: sha(12), State: "clean", CI: "held", Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}},
		{Number: 13, Title: "chore(main): release core 1.0.0", Ref: rpBase + "core", SHA: sha(13), State: "clean", CI: "success", Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}},
	})
	reposCfg := forgeHubRepos(e, dolt, e.Origin)
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[forge]
app_id = %d
installation_id = %d
private_key_file = %q
api_url = %q
timeout = "10s"

[release_prs]
poll_interval = "100ms"
nudge_after = "80ms"
sync_cooldown = "50ms" # accepted for compatibility; no longer used

[repos.%q.release]
mode = "release-please"
workflow_name = "release-please"
release_pr_merge = "auto"
merge_method = "squash"
`, forgeAppID, forgeInstallationID, keyPath, gh.URL, hubRepoName), 0o600)

	startHub := func() *Server {
		t.Helper()
		srv := e.StartServer("--repos-config", reposCfg, "--supervisor-config", supCfg)
		waitHubRepo(t, srv)
		return srv
	}
	s := startHub()

	listReleasePRs := func(srv *Server) map[int]releasePRItem {
		t.Helper()
		var out struct {
			ReleasePRs []releasePRItem `json:"releasePrs"`
		}
		hubGetJSON(t, srv, "/api/v1/release-prs?repo="+url.QueryEscape(hubRepoName), &out)
		byNum := make(map[int]releasePRItem, len(out.ReleasePRs))
		for _, item := range out.ReleasePRs {
			byNum[item.PRNumber] = item
		}
		return byNum
	}
	patchesFor := func(n int) []string {
		num := strconv.Itoa(n)
		var states []string
		for _, p := range gh.patchCalls() {
			if p["number"] == num {
				states = append(states, p["state"])
			}
		}
		return states
	}
	updatesFor := func(n int) []string {
		num := strconv.Itoa(n)
		var shas []string
		for _, u := range gh.updateCalls() {
			if u["number"] == num {
				shas = append(shas, u["expected_head_sha"])
			}
		}
		return shas
	}
	mergedNumbers := func() []string {
		_, _, merges := gh.snapshot()
		out := make([]string, 0, len(merges))
		for _, m := range merges {
			out = append(out, m["number"])
		}
		return out
	}

	// 1 & 2. Wait for discovery, #11 (BEHIND) waiting for CI with no
	// UpdateBranch, close/reopen nudge on #12 (runs held for approval), and
	// approval card creation on major #13.
	var items map[int]releasePRItem
	WaitFor(t, hubWait, "release PRs #11 (awaiting_ci), #12 (nudged), and #13 (awaiting_approval)", func() bool {
		items = listReleasePRs(s)
		p11, ok11 := items[11]
		p12, ok12 := items[12]
		p13, ok13 := items[13]
		return ok11 && ok12 && ok13 &&
			p11.State == "awaiting_ci" &&
			slices.Equal(patchesFor(12), []string{"closed", "open"}) &&
			p12.State == "awaiting_ci" &&
			p13.State == "awaiting_approval" && p13.ApprovalID != ""
	})
	if _, legacyTracked := items[10]; legacyTracked {
		t.Fatalf("legacy release-bump/* PR #10 appeared in GET /api/v1/release-prs: %+v", items[10])
	}
	if got := updatesFor(11); len(got) != 0 {
		t.Fatalf("BEHIND PR #11 received UpdateBranch: %v, want none", got)
	}
	if got := updatesFor(10); len(got) != 0 {
		t.Fatalf("legacy PR #10 received UpdateBranch: %v", got)
	}
	if got := gh.commentCalls(); len(got) != 1 || got[0]["number"] != "12" {
		t.Fatalf("nudge comments = %+v, want exactly 1 comment on #12", got)
	}
	approvalID := items[13].ApprovalID

	// 2 (cont.). Restart lotan-server against the same SQLite hubstore and
	// confirm the once-per-head nudge for #12 is NOT repeated.
	s.Stop()
	pollsBeforeRestart := gh.count("GET /repos/org/app/pulls")
	s = startHub()
	WaitFor(t, hubWait, "restarted ReleasePRManager to complete multiple polls", func() bool {
		return gh.count("GET /repos/org/app/pulls") >= pollsBeforeRestart+3
	})
	if got := patchesFor(12); !slices.Equal(got, []string{"closed", "open"}) {
		t.Fatalf("PR #12 patches after restart = %v, want exactly one close/reopen nudge [closed open]", got)
	}
	if got := gh.commentCalls(); len(got) != 1 {
		t.Fatalf("PR #12 nudge comments after restart = %+v, want 1", got)
	}

	// 3. Flip both component PRs (#11 and #12) to green CI simultaneously: they
	// must merge one at a time, with the second waiting until the first's
	// post-merge release-please workflow succeeds (-> released).
	gh.edit(t, 11, func(p *forgePR) { p.CI = "success" })
	gh.edit(t, 12, func(p *forgePR) { p.CI = "success" })

	var firstNum, secondNum int
	var firstMergeSHA string
	WaitFor(t, hubWait, "one of PR #11 or #12 to merge and enter verifying_release", func() bool {
		items = listReleasePRs(s)
		for _, pair := range [][2]int{{11, 12}, {12, 11}} {
			if p := items[pair[0]]; p.State == "verifying_release" && p.MergeSHA != "" {
				firstNum, secondNum, firstMergeSHA = pair[0], pair[1], p.MergeSHA
				return true
			}
		}
		return false
	})
	pollsWhileVerifying := gh.count("GET /repos/org/app/pulls")
	WaitFor(t, hubWait, "two more polls while first component PR is verifying_release", func() bool {
		return gh.count("GET /repos/org/app/pulls") >= pollsWhileVerifying+2
	})
	if got := mergedNumbers(); !slices.Equal(got, []string{strconv.Itoa(firstNum)}) {
		t.Fatalf("merged PRs while #%d is verifying_release = %v, want only [%d]", firstNum, got, firstNum)
	}
	if p2 := listReleasePRs(s)[secondNum]; p2.State == "merging" || p2.State == "verifying_release" || p2.State == "released" {
		t.Fatalf("PR #%d advanced to %q while #%d was still verifying_release", secondNum, p2.State, firstNum)
	}

	// Complete the first PR's post-merge release-please workflow -> first
	// becomes released and the second merges next.
	gh.setRuns(firstMergeSHA, map[string]any{
		"id": 201, "workflow_id": 2, "name": "release-please", "head_sha": firstMergeSHA,
		"status": "completed", "conclusion": "success",
		"html_url": "https://github.example/org/app/actions/runs/201", "created_at": time.Now().UTC().Format(time.RFC3339),
	})
	var secondMergeSHA string
	WaitFor(t, hubWait, "first component PR released and second merged into verifying_release", func() bool {
		items = listReleasePRs(s)
		if items[firstNum].State != "released" {
			return false
		}
		if items[secondNum].State == "verifying_release" && items[secondNum].MergeSHA != "" {
			secondMergeSHA = items[secondNum].MergeSHA
			return true
		}
		return false
	})
	gh.setRuns(secondMergeSHA, map[string]any{
		"id": 202, "workflow_id": 2, "name": "release-please", "head_sha": secondMergeSHA,
		"status": "completed", "conclusion": "success",
		"html_url": "https://github.example/org/app/actions/runs/202", "created_at": time.Now().UTC().Format(time.RFC3339),
	})
	WaitFor(t, hubWait, "second component PR to reach released", func() bool {
		return listReleasePRs(s)[secondNum].State == "released"
	})

	// 4. Major (1.0.0) PR #13 approval card: fail-closed 409 under release_hold
	// (leaving the card pending; head-moved is covered by the hubserver unit
	// test), then 200 when clean and audited with approval.decide + pr.merge.
	getApproval := func(status string) (approvalItem, bool) {
		t.Helper()
		var out struct {
			Approvals []approvalItem `json:"approvals"`
		}
		path := "/api/v1/approvals?hub_repo_id=" + url.QueryEscape(hubRepoName) + "&kind=release-pr-merge"
		if status != "" {
			path += "&status=" + status
		}
		hubGetJSON(t, s, path, &out)
		for _, a := range out.Approvals {
			if a.ApprovalID == approvalID {
				return a, true
			}
		}
		return approvalItem{}, false
	}
	if card, ok := getApproval("pending"); !ok || card.TargetRef != "#13" {
		t.Fatalf("pending release-pr-merge card %s = (%+v, %v), want pending for #13", approvalID, card, ok)
	}
	decide := func(note string) (int, []byte) {
		t.Helper()
		return hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(approvalID)+"/decide", s.Token, map[string]string{
			"decision": "approved",
			"note":     note,
		})
	}

	// 4a. Under release_hold -> 409 release-train-blocked, card stays pending.
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/holds", s.Token, map[string]bool{"releaseHold": true}); code != http.StatusOK {
		t.Fatalf("POST release-train/holds (true) = %d %s, want 200", code, body)
	}
	if code, body := decide("try under hold"); code != http.StatusConflict || gateError(body) != "release-train-blocked" {
		t.Fatalf("decide under release_hold = %d %s, want 409 release-train-blocked", code, body)
	}
	if _, ok := getApproval("pending"); !ok {
		t.Fatalf("approval card %s did not remain pending after release_hold refusal", approvalID)
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/holds", s.Token, map[string]bool{"releaseHold": false}); code != http.StatusOK {
		t.Fatalf("POST release-train/holds (false) = %d %s, want 200", code, body)
	}

	// 4b. Clean state -> 200 OK, card approved, PR #13 merged, audit records
	// both approval.decide and pr.merge.
	code, body := decide("ship 1.0.0")
	if code != http.StatusOK {
		t.Fatalf("clean decide = %d %s, want 200", code, body)
	}
	var decided approvalItem
	if err := json.Unmarshal(body, &decided); err != nil || decided.Status != "approved" {
		t.Fatalf("decide response = %s (err=%v), want status approved", body, err)
	}
	if got := mergedNumbers(); !slices.Equal(got, []string{strconv.Itoa(firstNum), strconv.Itoa(secondNum), "13"}) {
		t.Fatalf("merged PRs = %v, want [%d %d 13]", got, firstNum, secondNum)
	}
	// The BEHIND #11 merged directly once its CI turned green: the manager
	// never updated any Release Please branch.
	if got := gh.updateCalls(); len(got) != 0 {
		t.Fatalf("UpdateBranch calls = %v, want none for the BEHIND PR #11 or any other release PR", got)
	}
	hasOKAudit := func(action, target string) bool {
		for _, row := range gateAudit(t, s, action) {
			if row.Target == target && row.Outcome == "ok" {
				return true
			}
		}
		return false
	}
	if !hasOKAudit("approval.decide", approvalID) {
		t.Errorf("audit missing ok approval.decide for %s: %+v", approvalID, gateAudit(t, s, "approval.decide"))
	}
	if !hasOKAudit("pr.merge", "#13") {
		t.Errorf("audit missing ok pr.merge for #13: %+v", gateAudit(t, s, "pr.merge"))
	}

	// No unhandled REST calls from the Release Please phase.
	if calls, _, _ := gh.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "unhandled") }) {
		t.Errorf("the hub made REST calls the fake does not serve: %v", calls)
	}
	s.Stop()

	// 5. Release-pipeline control plane, reusing the
	// same env, forge key, Dolt, and repos config.
	if res := refuseServe(ctx, e, "rp-no-forge", "[release_pipeline]\nenabled = true\n"); res.Code != 2 {
		t.Fatalf("release_pipeline enabled without forge: exit %d\nstderr: %s\nwant exit 2", res.Code, res.Stderr)
	}
	if res := refuseServe(ctx, e, "rp-bad-cap", fmt.Sprintf("[forge]\napp_id = %d\ninstallation_id = %d\nprivate_key_file = %q\n\n[release_pipeline]\nenabled = true\nagentic_cap = \"25m\"\n",
		forgeAppID, forgeInstallationID, keyPath)); res.Code != 2 {
		t.Fatalf("release_pipeline agentic_cap 25m: exit %d\nstderr: %s\nwant exit 2", res.Code, res.Stderr)
	}

	sha1 := fmt.Sprintf("%040x", 0x17000001)
	sha2 := fmt.Sprintf("%040x", 0x17000002)
	capSHA := fmt.Sprintf("%040x", 0x17000003)
	ghRP := newFakeGitHub(t, pub, []forgePR{
		{Number: 2, Title: "feat: unrelated capability", Ref: "feature/unrelated", SHA: capSHA, CI: "success", State: "clean"},
		{Number: 11, Title: "chore(main): release 0.19.0", Ref: "release-please--branches--main", SHA: sha1, CI: "success", State: "clean", Author: "github-actions[bot]", Labels: []string{"autorelease: pending"}},
	})

	rollbackLog := filepath.Join(e.Root, "rollback.log")
	deployScript := filepath.Join(e.Root, "deploy.sh")
	rollbackScript := filepath.Join(e.Root, "rollback.sh")
	writeFile(t, deployScript, "#!/bin/sh\nexit 0\n", 0o700)
	writeFile(t, rollbackScript, fmt.Sprintf("#!/bin/sh\nprintf 'rolled-back %%s\\n' \"$LOTAN_FAILED_DEPLOY_SHA\" >> %q\nexit 0\n", rollbackLog), 0o700)

	supCfgRP := filepath.Join(e.Root, "supervisor-rp.toml")
	writeFile(t, supCfgRP, fmt.Sprintf(`[forge]
app_id = %d
installation_id = %d
private_key_file = %q
api_url = %q
timeout = "10s"

[release_prs]
poll_interval = "100ms"
nudge_after = "80ms"
sync_cooldown = "50ms"

[release_pipeline]
enabled = true
require_attestation_for_release_pr = true

[deploy]
default_adapter = "prod-soak"

[deploy.adapters.prod-soak]
command = [%q]
timeout = "30s"
rollback_command = [%q]
soak_window = "10m"

[repos.%q.release]
mode = "release-please"
workflow_name = "release-please"
release_pr_merge = "auto"
allow_no_checks = true
merge_method = "squash"

[repos.%[7]q.release_pipeline]
archetype = "versioned-artifact"
prod_soak_adapter = "prod-soak"
freeze_on_soak_failure = true
auto_file_fix_bead = true
`, forgeAppID, forgeInstallationID, keyPath, ghRP.URL, deployScript, rollbackScript, hubRepoName), 0o600)

	rpDBPath := filepath.Join(e.Root, "hub", "hub-rp.sqlite")
	rpDBDSN := "file:" + filepath.ToSlash(rpDBPath) + "?_pragma=synchronous(OFF)"
	sRP := e.StartServer("--db-dsn", rpDBDSN, "--repos-config", reposCfg, "--supervisor-config", supCfgRP)
	waitHubRepo(t, sRP)
	hasSSE := watchHubSSE(t, sRP)

	code, body = hubCall(t, sRP, http.MethodPost, "/api/v1/tokens", sRP.Token, map[string]any{
		"name": "sup-rp", "role": "supervisor", "repos": []string{hubRepoName},
	})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("mint supervisor token = %d %s", code, body)
	}
	var minted struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &minted); err != nil || minted.Token == "" {
		t.Fatalf("decode supervisor token %s (%v)", body, err)
	}
	supToken := minted.Token

	const migV10 = `package hubstore
var migrations = []migration{
	{version: 1}, {version: 2}, {version: 3}, {version: 4}, {version: 5},
	{version: 6}, {version: 7}, {version: 8}, {version: 9}, {version: 10},
}
`
	var planA struct {
		PlanID         string `json:"planId"`
		TrainKind      string `json:"trainKind"`
		State          string `json:"state"`
		PlanApprovalID string `json:"planApprovalId"`
		CollisionError string `json:"collisionError"`
	}
	code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-plans", sRP.Token, map[string]any{
		"planId":                "plan-solo-17",
		"archetype":             "versioned-artifact",
		"targetVersion":         "0.19.0",
		"title":                 "feat: add migration v10",
		"items":                 []string{originEpic},
		"changedFiles":          []string{"internal/hubstore/migrations.go"},
		"migrationsContent":     migV10,
		"mainMigrationVersions": []int{1, 2, 3, 4, 5, 6, 7, 8, 9},
	})
	if code != http.StatusCreated || json.Unmarshal(body, &planA) != nil ||
		planA.TrainKind != "solo" || planA.State != "awaiting_plan_approval" || planA.PlanApprovalID == "" || planA.CollisionError != "" {
		t.Fatalf("POST /release-plans (solo migration) = %d %s; want 201 solo awaiting_plan_approval with planApprovalId", code, body)
	}

	var planCollide struct {
		PlanID         string `json:"planId"`
		TrainKind      string `json:"trainKind"`
		PlanApprovalID string `json:"planApprovalId"`
		CollisionError string `json:"collisionError"`
	}
	code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-plans", sRP.Token, map[string]any{
		"planId":                "plan-collide-17",
		"archetype":             "versioned-artifact",
		"title":                 "feat: colliding migration v10",
		"changedFiles":          []string{"internal/hubstore/migrations.go"},
		"migrationsContent":     migV10,
		"mainMigrationVersions": []int{1, 2, 3, 4, 5, 6, 7, 8, 9},
	})
	if code != http.StatusCreated || json.Unmarshal(body, &planCollide) != nil ||
		planCollide.TrainKind != "solo" || !strings.Contains(planCollide.CollisionError, "migration-version-collision") {
		t.Fatalf("POST /release-plans (collision) = %d %s; want 201 solo with migration-version-collision", code, body)
	}

	var planList struct {
		Plans []struct {
			PlanID string `json:"planId"`
		} `json:"plans"`
	}
	hubGetJSON(t, sRP, hubRepoPath+"/release-plans", &planList)
	if len(planList.Plans) != 2 {
		t.Fatalf("GET /release-plans = %+v, want 2 plans", planList.Plans)
	}
	var planDetail struct {
		PlanID string `json:"planId"`
		State  string `json:"state"`
	}
	hubGetJSON(t, sRP, hubRepoPath+"/release-plans/"+planA.PlanID, &planDetail)
	if planDetail.PlanID != planA.PlanID {
		t.Fatalf("GET /release-plans/%s = %+v", planA.PlanID, planDetail)
	}

	if code, body = hubCall(t, sRP, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(planCollide.PlanApprovalID)+"/decide", sRP.Token, map[string]string{
		"decision": "rejected", "note": "duplicate migration v10",
	}); code != http.StatusOK {
		t.Fatalf("reject colliding plan approval = %d %s, want 200", code, body)
	}
	if code, body = hubCall(t, sRP, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(planA.PlanApprovalID)+"/decide", sRP.Token, map[string]string{
		"decision": "approved", "note": "admit solo plan",
	}); code != http.StatusOK {
		t.Fatalf("approve release-plan-approve = %d %s, want 200", code, body)
	}

	if code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/prs/2/merge", sRP.Token, map[string]string{
		"headSha": capSHA,
	}); code != http.StatusConflict || gateError(body) != "release-plan-blocked" {
		t.Fatalf("merge incompatible capability PR #2 = %d %s, want 409 release-plan-blocked", code, body)
	}
	if !slices.ContainsFunc(gateAudit(t, sRP, "pr.merge"), func(r gateAuditRow) bool {
		return r.Outcome == "denied" && r.Target == "#2"
	}) {
		t.Errorf("expected denied pr.merge audit row for #2, got %+v", gateAudit(t, sRP, "pr.merge"))
	}

	var freezeTarget struct {
		PlanID string `json:"planId"`
	}
	code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-plans", sRP.Token, map[string]any{
		"planId":        "plan-freeze-17",
		"archetype":     "versioned-artifact",
		"targetVersion": "0.19.2",
		"title":         "fix: freeze target",
		"changedFiles":  []string{"README.md"},
	})
	if code != http.StatusCreated || json.Unmarshal(body, &freezeTarget) != nil {
		t.Fatalf("POST /release-plans (freeze target) = %d %s, want 201", code, body)
	}
	if code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-plans/"+freezeTarget.PlanID+"/freeze", supToken, map[string]string{
		"reason": "manual freeze check",
	}); code != http.StatusOK || !strings.Contains(string(body), `"frozen"`) {
		t.Fatalf("POST /release-plans/%s/freeze = %d %s, want 200 frozen", freezeTarget.PlanID, code, body)
	}

	WaitFor(t, hubWait, "ReleasePRManager to hold unattested PR #11", func() bool {
		p, ok := listReleasePRs(sRP)[11]
		return ok && p.State == "held" && strings.Contains(p.LastError, "awaiting RC qualification")
	})

	attSHA1 := map[string]any{
		"schema":        "lotan.release.readiness/v1",
		"head_sha":      sha1,
		"rc_tag":        "v0.19.0-rc.1." + sha1[:7],
		"plan_id":       planA.PlanID,
		"cycle":         1,
		"verdict":       "passed",
		"layer1":        "passed",
		"layer2":        "skipped",
		"golden_tier_a": "passed",
	}
	var qual1 struct {
		QualID string `json:"qualId"`
		Status string `json:"status"`
	}
	code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-qualifications", supToken, map[string]any{
		"planId":            planA.PlanID,
		"headSha":           sha1,
		"rcTag":             "v0.19.0-rc.1." + sha1[:7],
		"cycle":             1,
		"status":            "passed",
		"layer1Status":      "passed",
		"layer1DurationMs":  12000,
		"layer2Status":      "skipped",
		"goldenTierAStatus": "passed",
		"attestation":       attSHA1,
	})
	if code != http.StatusCreated || json.Unmarshal(body, &qual1) != nil || qual1.Status != "passed" {
		t.Fatalf("POST /release-qualifications (SHA1) = %d %s, want 201 passed", code, body)
	}

	if code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-plans/"+planA.PlanID+"/promote", supToken, map[string]string{
		"headSha": sha1, "note": "sup try",
	}); code != http.StatusForbidden {
		t.Fatalf("supervisor POST /promote = %d %s, want 403", code, body)
	}
	if code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-qualifications/"+qual1.QualID+"/waive", supToken, map[string]string{
		"headSha": sha1, "reason": "sup try",
	}); code != http.StatusForbidden {
		t.Fatalf("supervisor POST /waive = %d %s, want 403", code, body)
	}
	deniedAuth := gateAudit(t, sRP, "api.request")
	for _, needle := range []string{"/promote", "/waive"} {
		if !slices.ContainsFunc(deniedAuth, func(r gateAuditRow) bool {
			return r.Outcome == "denied" && r.ActorRole == "supervisor" && strings.Contains(r.Target, needle)
		}) {
			t.Errorf("expected denied api.request audit row for supervisor %s, got %+v", needle, deniedAuth)
		}
	}

	ghRP.edit(t, 11, func(p *forgePR) { p.SHA = sha2 })
	var qual2 struct {
		QualID string `json:"qualId"`
		Status string `json:"status"`
	}
	code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-qualifications", supToken, map[string]any{
		"planId":            planA.PlanID,
		"headSha":           sha2,
		"rcTag":             "v0.19.0-rc.2." + sha2[:7],
		"cycle":             1,
		"status":            "failed",
		"layer1Status":      "failed",
		"layer1DurationMs":  5000,
		"layer2Status":      "skipped",
		"goldenTierAStatus": "failed",
	})
	if code != http.StatusCreated || json.Unmarshal(body, &qual2) != nil || qual2.Status != "failed" {
		t.Fatalf("POST /release-qualifications (SHA2 failed) = %d %s, want 201 failed", code, body)
	}
	var qualList struct {
		Qualifications []struct {
			QualID  string `json:"qualId"`
			HeadSHA string `json:"headSha"`
			Status  string `json:"status"`
		} `json:"qualifications"`
	}
	hubGetJSON(t, sRP, hubRepoPath+"/release-qualifications", &qualList)
	if !slices.ContainsFunc(qualList.Qualifications, func(q struct {
		QualID  string `json:"qualId"`
		HeadSHA string `json:"headSha"`
		Status  string `json:"status"`
	}) bool {
		return q.QualID == qual1.QualID && q.Status == "superseded"
	}) {
		t.Fatalf("GET /release-qualifications = %+v, want %s marked superseded", qualList.Qualifications, qual1.QualID)
	}

	if code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-qualifications/"+qual2.QualID+"/waive", sRP.Token, map[string]string{
		"headSha": sha2, "reason": "verified transient flake in staging",
	}); code != http.StatusOK || !strings.Contains(string(body), `"waived"`) {
		t.Fatalf("admin POST /waive = %d %s, want 200 waived", code, body)
	}
	if code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-plans/"+planA.PlanID+"/promote", sRP.Token, map[string]string{
		"headSha": sha2, "note": "ship v0.19.0",
	}); code != http.StatusOK || !strings.Contains(string(body), `"promoting"`) {
		t.Fatalf("admin POST /promote = %d %s, want 200 promoting", code, body)
	}
	WaitFor(t, hubWait, "ReleasePRManager to merge attested PR #11 at SHA2", func() bool {
		_, _, merges := ghRP.snapshot()
		return slices.ContainsFunc(merges, func(m map[string]string) bool {
			return m["number"] == "11" && m["sha"] == sha2
		})
	})

	var queuedPlan struct {
		PlanID string `json:"planId"`
	}
	code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-plans", sRP.Token, map[string]any{
		"planId":        "plan-queued-17",
		"archetype":     "versioned-artifact",
		"targetVersion": "0.19.1",
		"title":         "fix: small patch",
		"changedFiles":  []string{"README.md"},
	})
	if code != http.StatusCreated || json.Unmarshal(body, &queuedPlan) != nil {
		t.Fatalf("POST /release-plans (queued patch) = %d %s, want 201", code, body)
	}

	st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: rpDBPath})
	if err != nil {
		t.Fatalf("open hubstore %s: %v", rpDBPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC()
	const (
		soakID  = "soak-ring1-17"
		promoID = "promo-ring1-17"
	)
	if err := st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
		SoakID:         soakID,
		HubRepoID:      hubRepoName,
		Adapter:        "prod-soak",
		DeploySHA:      sha2,
		PreviousSHA:    sha1,
		Status:         "soaking",
		ErrorThreshold: 1,
		StartedAt:      now,
		SoakEndsAt:     now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("seed deploy soak: %v", err)
	}
	if _, err := st.UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID:    promoID,
		HubRepoID:  hubRepoName,
		PlanID:     planA.PlanID,
		ReleaseTag: "v0.19.0",
		CommitSHA:  sha2,
		Ring:       hubstore.ReleaseRing1ProdSoak,
		Status:     hubstore.ReleasePromoSoaking,
		SoakID:     soakID,
		OriginEpic: originEpic,
		StartedAt:  now,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed Ring 1 promotion: %v", err)
	}

	var soakResp struct {
		Promotion struct {
			Status    string `json:"status"`
			FixBeadID string `json:"fixBeadId"`
		} `json:"promotion"`
		ReleaseHold bool   `json:"releaseHold"`
		Mode        string `json:"mode"`
		FixBeadID   string `json:"fixBeadId"`
	}
	code, body = hubCall(t, sRP, http.MethodPost, hubRepoPath+"/release-promotions/"+promoID+"/soak-result", supToken, map[string]string{
		"result": "failed",
		"reason": "5xx spike after v0.19.0 rollout",
	})
	if code != http.StatusOK || json.Unmarshal(body, &soakResp) != nil ||
		soakResp.Promotion.Status != "rolled_back" || !soakResp.ReleaseHold || soakResp.Mode != "patch-only" ||
		soakResp.FixBeadID == "" {
		t.Fatalf("POST /release-promotions/%s/soak-result = %d %s, want 200 rolled_back + releaseHold + patch-only + fixBeadId", promoID, code, body)
	}
	if raw, err := os.ReadFile(rollbackLog); err != nil || !strings.Contains(string(raw), sha2) {
		t.Errorf("rollback adapter log = %q (%v), want rollback recorded for %s", string(raw), err, sha2)
	}

	var frozenDetail struct {
		State string `json:"state"`
	}
	hubGetJSON(t, sRP, hubRepoPath+"/release-plans/"+queuedPlan.PlanID, &frozenDetail)
	if frozenDetail.State != "frozen" {
		t.Errorf("queued plan %s state = %q, want frozen", queuedPlan.PlanID, frozenDetail.State)
	}
	var promoList struct {
		Promotions []struct {
			PromoID   string `json:"promoId"`
			Status    string `json:"status"`
			FixBeadID string `json:"fixBeadId"`
		} `json:"promotions"`
	}
	hubGetJSON(t, sRP, hubRepoPath+"/release-promotions?ring=ring1_prod_soak", &promoList)
	if len(promoList.Promotions) != 1 || promoList.Promotions[0].PromoID != promoID || promoList.Promotions[0].FixBeadID != soakResp.FixBeadID {
		t.Errorf("GET /release-promotions = %+v, want %s with fixBeadId %s", promoList.Promotions, promoID, soakResp.FixBeadID)
	}
	fixIssue, ok := dolt.Issue(soakResp.FixBeadID)
	if !ok || fixIssue.IssueType != "bug" || !slices.Contains(fixIssue.Labels, "defect:repro-required") || !slices.Contains(fixIssue.CausedBy, originEpic) {
		t.Errorf("fix bead %s in Dolt = (%+v, %v), want bug with defect:repro-required label and caused-by %s", soakResp.FixBeadID, fixIssue, ok, originEpic)
	}
	WaitFor(t, hubWait, "release-pipeline and release-train SSE events", func() bool {
		return hasSSE("release-pipeline") && hasSSE("release-train")
	})

	var shim GhState
	e.ReadShimState("gh", &shim)
	if len(shim.Calls) != 0 {
		t.Errorf("lotan-server ran gh %d times: %v", len(shim.Calls), shim.Calls)
	}
	sRP.Stop()

	// 6. Under release control the approved plan replaces the release PR
	// card, except for a major version (seam_hub_release_legs_test.go).
	t.Run("release control", planCardLeg)
}

// ---- IT-HUB-20 --------------------------------------------------------------

// startOldWorker registers a client for repo with the admin token and holds
// its Connect stream open, answering every relayed request ERROR_CODE
// _UNSUPPORTED as a worker predating that request does. It returns the
// client id.
func startOldWorker(t testing.TB, s *Server, repo string) string {
	t.Helper()
	cc, err := grpc.NewClient(s.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+s.Token))
	t.Cleanup(func() { cancel(); _ = cc.Close() })
	hub := hubpb.NewHubServiceClient(cc)
	reg, err := hub.Register(ctx, &hubpb.RegisterRequest{
		MachineId: "itest-old-machine", RepoKey: "itest-old-key", RepoRoot: "/srv/old", Host: "old-host",
		ClientVersion: "v0.99.0", RepoName: repo,
	})
	if err != nil {
		t.Fatalf("Register the old worker: %v", err)
	}
	stream, err := hub.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect the old worker: %v", err)
	}
	if err := stream.Send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Hello{
		Hello: &hubpb.Hello{ClientId: reg.GetClientId(), SessionId: reg.GetSessionId()},
	}}); err != nil {
		t.Fatalf("old worker hello: %v", err)
	}
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			req := msg.GetRequest()
			if req == nil {
				continue
			}
			if stream.Send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Reply{Reply: &hubpb.Reply{
				RequestId: req.GetRequestId(),
				Result:    &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "unsupported request"}},
			}}}) != nil {
				return
			}
		}
	}()
	// The stream is attached once a relayed request is no longer refused
	// client-offline.
	probe := "/api/v1/clients/" + reg.GetClientId() + "/runs/itest-probe/pane-tail"
	WaitFor(t, hubWait, "the old worker's Connect stream to attach", func() bool {
		code, _ := hubCall(t, s, http.MethodGet, probe, s.Token, nil)
		return code != http.StatusConflict
	})
	return reg.GetClientId()
}

// apiError is the "error" code of a JSON error body.
func apiError(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error
}

// TestITHubSupervisorReadGovernAndQuestionPush: a repo-scoped supervisor
// token discovers only its own repository and clients; reads the shared Dolt
// tracker's beads (filtered, wisps excluded) and a bead's ordered,
// secret-scrubbed comments; reads a live run's pane tail and journal over the
// worker's Connect stream (an older worker answers 501); is refused 409
// guardrail-blocked admitting or auto-draining a needs-human bead; files a
// deduplicated fix bead (a second one is 409 duplicate-fix-bead naming it)
// within the rolling 24h fix_bead budget (409 budget-exceeded past it, 403 on
// its own override, while an admin override passes); spends the standalone
// client's clear_exhausted budget the same way; and is pushed an actionable
// worker-question wake the moment a worker's state carries a new `lotan
// ask`, which a supervisor scoped to another repository never sees. Secrets
// planted in comments, pane text, questions and reasons never reach a
// response, a wake or the audit log; an out-of-bounds [supervisor.budgets]
// stops lotan-server with exit 2.
func TestITHubSupervisorReadGovernAndQuestionPush(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-20",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#The supervisor's own token answers every read its skills name",
		},
		Invariant:      "wiring:supervisor-llm-unblocker-judge-hub",
		RegressionBead: "lotan-ha3b9",
	})
	e := NewEnv(t)

	if res := refuseServe(ctx, e, "refuse-budgets", "[supervisor.budgets]\nmax_fix_beads_per_24h = -1\n"); res.Code != 2 ||
		!strings.Contains(res.Stderr, "max_fix_beads_per_24h") {
		t.Fatalf("serve with max_fix_beads_per_24h = -1: exit %d, stderr %q; want exit 2 naming the key", res.Code, res.Stderr)
	}

	const (
		otherRepo   = "org/other"
		blockedBead = "app-9"
		heldBead    = "app-held"
		secretHVS   = "hvs.itestCommentSecret42"
		secretQ     = "hvs.itestQuestionSecret42"
		secretPane  = "hvs.itestPaneSecret42"
		secretWhy   = "itestReasonSecret42"
	)
	dolt := StartDolt(t,
		DoltIssue{ID: blockedBead, Title: "Jellyfin rffmpeg argv check fails", IssueType: "bug", Status: "blocked", Labels: []string{"area:media"}},
		DoltIssue{ID: heldBead, Title: "Wire the rack PDU", Labels: []string{"needs-human"}},
		DoltIssue{ID: "app-done", Title: "Old work", Status: "closed"},
		DoltIssue{ID: "app-wisp", Title: "A wisp", Ephemeral: true},
	)
	// Written out of order: the read returns them by (created_at, id).
	dolt.AddComment(blockedBead, "c2", "ops", "second: the argv check rejects -hwaccel", 2*time.Minute)
	dolt.AddComment(blockedBead, "c1", "ops", "first: vault token "+secretHVS+" was seeded", time.Minute)

	repos := filepath.Join(e.Root, "repos.toml")
	writeFile(t, repos, fmt.Sprintf("[[repos]]\nrepo_name = %q\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"app\"\n\n"+
		"[[repos]]\nrepo_name = %q\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"other\"\n",
		hubRepoName, dolt.Port, otherRepo, dolt.Port), 0o600)
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, "[supervisor.budgets]\nmax_fix_beads_per_24h = 1\n", 0o600)
	s := e.StartServer("--repos-config", repos, "--supervisor-config", supCfg)
	waitHubRepo(t, s)

	supTok := mintToken(t, s, "sup-app", "supervisor", hubRepoName)
	otherTok := mintToken(t, s, "sup-other", "supervisor", otherRepo)
	supApp := connectHubSupervisorAs(t, s, "sup-app", supTok)
	supOther := connectHubSupervisorAs(t, s, "sup-other", otherTok)
	oldClient := startOldWorker(t, s, otherRepo)
	// Both supervisor streams are attached before any question can be pushed.
	WaitFor(t, hubWait, "sup-app and sup-other to attach", func() bool {
		_, _, app := hubSupervisorCounts(t, s, "sup-app")
		_, _, other := hubSupervisorCounts(t, s, "sup-other")
		return app && other
	})

	// The conductor's run asks a question before its loop connects, so the
	// loop's first state push carries the new question. The run is marked
	// exhausted only after the pane-tail and run-events reads: parking an
	// exhausted run culls its pane.
	const question = "Is the vault token " + secretQ + " still valid?"
	var ask *Proc
	pane, client := startHubConductor(t, e, s, func(string) {
		ask = e.Start("lotan ask", e.Repo, bins.Lotan, "ask", "--run", hubRun, "--question", question,
			"--option", "yes", "--option", "no", "--timeout", "60")
		waitQuestionJournaled(t, e, ask, hubRun, "still valid")
	})
	cid := client.GetClientId()

	// ---- immediate worker-question push, repo-scoped ----
	var wake *hubpb.SupervisorWake
	WaitFor(t, hubWait, "the worker-question wake to reach sup-app", func() bool {
		for _, w := range supApp.snapshot() {
			if w.GetFlow() == "question" && w.GetKind() == "worker-question" {
				wake = w
				return true
			}
		}
		return false
	})
	var facts map[string]any
	if err := json.Unmarshal([]byte(wake.GetDetailsJson()), &facts); err != nil {
		t.Fatalf("worker-question details %q: %v", wake.GetDetailsJson(), err)
	}
	if facts["severity"] != "actionable" || facts["client_id"] != cid || facts["run"] != hubRun || facts["question_id"] != wake.GetTarget() ||
		!strings.Contains(fmt.Sprint(facts["question"]), "still valid") {
		t.Errorf("worker-question wake %v details %v; want actionable, client %s, run %s, the question and its id as target", wake, facts, cid, hubRun)
	}
	if strings.Contains(wake.String(), secretQ) {
		t.Errorf("the worker-question wake leaks the question's secret: %v", wake)
	}

	// ---- scoped discovery ----
	listed := func(path, token string, names ...string) {
		t.Helper()
		code, body := hubCall(t, s, http.MethodGet, path, token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200", path, code, body)
		}
		for _, n := range []string{hubRepoName, otherRepo} {
			if want := slices.Contains(names, n); strings.Contains(string(body), `"`+n+`"`) != want {
				t.Errorf("GET %s lists %s = %v, want %v: %s", path, n, !want, want, body)
			}
		}
	}
	listed("/api/v1/repos", supTok, hubRepoName)
	listed("/api/v1/repos", s.Token, hubRepoName, otherRepo)
	listed("/api/v1/clients", supTok, hubRepoName)
	listed("/api/v1/clients", s.Token, hubRepoName, otherRepo)

	// ---- every read verb of the shipped supervisor skills, own token ----
	itHub20SkillReads(t, ctx, e, s, cid, otherRepo)

	// ---- bead reads ----
	beadIDs := func(query string) []string {
		t.Helper()
		code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/beads"+query, supTok, nil)
		var out struct {
			Beads []struct {
				ID string `json:"id"`
			} `json:"beads"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
			t.Fatalf("GET beads%s = %d %s, want 200", query, code, body)
		}
		ids := []string{}
		for _, b := range out.Beads {
			ids = append(ids, b.ID)
		}
		slices.Sort(ids)
		return ids
	}
	for query, want := range map[string][]string{
		"":                   {blockedBead, heldBead},
		"?status=all":        {blockedBead, "app-done", heldBead},
		"?label=needs-human": {heldBead},
		"?type=bug":          {blockedBead},
		"?q=RFFMPEG":         {blockedBead},
		"?limit=1":           {blockedBead},
	} {
		if got := beadIDs(query); !slices.Equal(got, want) {
			t.Errorf("GET beads%s = %q, want %q", query, got, want)
		}
	}
	code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/beads/"+blockedBead, supTok, nil)
	var shown struct {
		ID       string `json:"id"`
		Comments []struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		} `json:"comments"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &shown) != nil || shown.ID != blockedBead || len(shown.Comments) != 2 ||
		shown.Comments[0].ID != "c1" || shown.Comments[1].ID != "c2" || !strings.Contains(shown.Comments[0].Text, "[REDACTED]") {
		t.Fatalf("GET beads/%s = %d %s; want the bead with comments c1 (redacted) then c2", blockedBead, code, body)
	}
	if bytes.Contains(body, []byte(secretHVS)) {
		t.Fatalf("GET beads/%s leaks the comment's secret: %s", blockedBead, body)
	}
	otherPath := "/api/v1/repos/" + strings.ReplaceAll(otherRepo, "/", "%2F")
	if code, body := hubCall(t, s, http.MethodGet, otherPath+"/beads", supTok, nil); code != http.StatusForbidden {
		t.Errorf("GET %s/beads with the org/app supervisor token = %d %s, want 403", otherRepo, code, body)
	}

	// ---- pane-tail and run-events relays ----
	UpdateShimState(e, "hc", func(st *HcState) {
		for i := range st.Terminals {
			if st.Terminals[i].Address == pane {
				st.Terminals[i].Screen = "$ deploy --token " + secretPane + "\nargv check failed\n"
			}
		}
	})
	runPath := "/api/v1/clients/" + cid + "/runs/" + hubRun
	code, body = hubCall(t, s, http.MethodGet, runPath+"/pane-tail?lines=5", supTok, nil)
	var tail hubpb.PaneTailResponse
	if code != http.StatusOK || protojson.Unmarshal(body, &tail) != nil || tail.GetPaneId() != pane ||
		!strings.Contains(tail.GetText(), "argv check failed") || strings.Contains(tail.GetText(), secretPane) {
		t.Fatalf("GET pane-tail = %d %s; want pane %s's scrubbed tail", code, body, pane)
	}
	code, body = hubCall(t, s, http.MethodGet, runPath+"/events?limit=50", supTok, nil)
	var events hubpb.RunEventsResponse
	if code != http.StatusOK || protojson.Unmarshal(body, &events) != nil || len(events.GetEvents()) == 0 || events.GetRunId() != hubRun {
		t.Fatalf("GET events = %d %s; want the run's journal tail", code, body)
	}
	if bytes.Contains(body, []byte(secretQ)) || !bytes.Contains(body, []byte("still valid")) {
		t.Errorf("GET events = %s; want the journaled question with its secret redacted", body)
	}
	oldRun := "/api/v1/clients/" + oldClient + "/runs/" + hubRun
	if code, body := hubCall(t, s, http.MethodGet, oldRun+"/pane-tail", s.Token, nil); code != http.StatusNotImplemented {
		t.Errorf("GET pane-tail on an older worker = %d %s, want 501", code, body)
	}
	if code, body := hubCall(t, s, http.MethodGet, oldRun+"/events", supTok, nil); code != http.StatusForbidden {
		t.Errorf("GET events on an org/other client with the org/app supervisor token = %d %s, want 403", code, body)
	}

	// ---- guardrails ----
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/drains", supTok, &hubpb.HubDrainAddRequest{BeadId: heldBead}); code != http.StatusConflict ||
		apiError(body) != "guardrail-blocked" {
		t.Errorf("POST drains %s (needs-human) = %d %s, want 409 guardrail-blocked", heldBead, code, body)
	}
	guarded := map[string]any{"title": "Swap the PDU", "issueType": "bug", "labels": []string{"needs-human"}, "drain": true}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/beads", supTok, guarded); code != http.StatusConflict || apiError(body) != "guardrail-blocked" {
		t.Errorf("POST beads drain:true with needs-human = %d %s, want 409 guardrail-blocked", code, body)
	}
	if got := dolt.Created(); len(got) != 0 {
		t.Fatalf("a refused create wrote beads %q", got)
	}

	// ---- deduplicated fix beads within the fix_bead budget ----
	const dedup = "fix-for:app-9:rffmpeg-argv"
	fix := func(token, key string, override bool) (int, []byte) {
		t.Helper()
		return hubCall(t, s, http.MethodPost, hubRepoPath+"/beads", token, map[string]any{
			"title": "Fix the rffmpeg argv check", "issueType": "bug", "dedupKey": key, "fixesBead": blockedBead,
			"drain": true, "override": override,
		})
	}
	code, body = fix(supTok, dedup, false)
	var created struct {
		Bead struct {
			ID     string   `json:"id"`
			Labels []string `json:"labels"`
		} `json:"bead"`
		Drain *struct {
			BeadID string `json:"beadId"`
		} `json:"drain"`
	}
	if code != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.Drain == nil || created.Drain.BeadID != created.Bead.ID ||
		!slices.Contains(created.Bead.Labels, "dedup:"+dedup) {
		t.Fatalf("POST beads (fix, drain) = %d %s; want 201 with the dedup label, drained", code, body)
	}
	fixID := created.Bead.ID
	if is, ok := dolt.Issue(fixID); !ok || is.IssueType != "bug" || !strings.HasPrefix(fixID, "app-") || !slices.Contains(hubDrainIDs(t, s), fixID) {
		t.Fatalf("fix bead %s in Dolt %+v (%v), drains %q; want an app- bug bead in the drain", fixID, is, ok, hubDrainIDs(t, s))
	}
	code, body = fix(supTok, dedup, false)
	var dup struct {
		Error          string `json:"error"`
		ExistingBeadID string `json:"existingBeadId"`
	}
	if code != http.StatusConflict || json.Unmarshal(body, &dup) != nil || dup.Error != "duplicate-fix-bead" || dup.ExistingBeadID != fixID {
		t.Errorf("second POST beads with dedupKey %s = %d %s, want 409 duplicate-fix-bead naming %s", dedup, code, body, fixID)
	}
	code, body = fix(supTok, "fix-for:app-9:ssh", false)
	var spent struct {
		Error       string `json:"error"`
		Action      string `json:"action"`
		Target      string `json:"target"`
		Used        int    `json:"used"`
		Limit       int    `json:"limit"`
		WindowHours int    `json:"windowHours"`
	}
	if code != http.StatusConflict || json.Unmarshal(body, &spent) != nil || spent.Error != "budget-exceeded" || spent.Action != "fix_bead" ||
		spent.Target != blockedBead || spent.Used != 1 || spent.Limit != 1 || spent.WindowHours != 24 {
		t.Errorf("a second fix bead for %s = %d %s, want 409 budget-exceeded fix_bead 1/1 over 24h", blockedBead, code, body)
	}
	if code, body := fix(supTok, "fix-for:app-9:ssh", true); code != http.StatusForbidden {
		t.Errorf("a supervisor override of the fix_bead budget = %d %s, want 403", code, body)
	}
	if code, body := fix(s.Token, "fix-for:app-9:ssh", true); code != http.StatusCreated {
		t.Errorf("an admin override of the fix_bead budget = %d %s, want 201", code, body)
	}
	if got := dolt.Created(); len(got) != 2 || got[0] != fixID {
		t.Errorf("Dolt holds created beads %q, want %s and the admin's override", got, fixID)
	}

	// ---- the standalone client's clear_exhausted budget ----
	if res := e.Lotan(ctx, "exhausted", "--run", hubRun, "--reason", "retries spent", "--human"); res.Code != 0 {
		t.Fatalf("lotan exhausted: exit %d\n%s%s", res.Code, res.Stdout, res.Stderr)
	}
	clear := func(token string, override bool) (int, []byte) {
		t.Helper()
		return hubCall(t, s, http.MethodPost, "/api/v1/clients/"+cid+"/clear-exhausted", token,
			map[string]any{"runId": hubRun, "reason": "retry; token=" + secretWhy, "override": override})
	}
	if code, body := clear(supTok, false); code != http.StatusOK {
		t.Fatalf("POST clear-exhausted = %d %s, want 200", code, body)
	}
	if code, body := clear(supTok, false); code != http.StatusConflict || apiError(body) != "budget-exceeded" {
		t.Errorf("a second clear-exhausted within 24h = %d %s, want 409 budget-exceeded", code, body)
	}
	if code, body := clear(supTok, true); code != http.StatusForbidden {
		t.Errorf("a supervisor override of clear-exhausted = %d %s, want 403", code, body)
	}
	if res := e.Lotan(ctx, "exhausted", "--run", hubRun, "--reason", "retries spent again", "--human"); res.Code != 0 {
		t.Fatalf("lotan exhausted (again): exit %d\n%s%s", res.Code, res.Stdout, res.Stderr)
	}
	if code, body := clear(s.Token, true); code != http.StatusOK {
		t.Errorf("an admin override of clear-exhausted = %d %s, want 200", code, body)
	}
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: "sqlite", DSN: s.DBPath})
	if err != nil {
		t.Fatalf("open the hub store: %v", err)
	}
	defer func() { _ = st.Close() }()
	since := time.Now().Add(-time.Hour)
	if n, err := st.CountSupervisorBudgetSince(ctx, "client:"+cid, hubstore.BudgetActionClearExhausted, hubRun, since); err != nil || n != 2 {
		t.Errorf("clear_exhausted budget rows of client:%s = %d (%v), want 2 (the spend and the admin override)", cid, n, err)
	}
	if n, err := st.CountSupervisorBudgetSince(ctx, hubRepoName, hubstore.BudgetActionFixBead, blockedBead, since); err != nil || n != 2 {
		t.Errorf("fix_bead budget rows of %s = %d (%v), want 2", hubRepoName, n, err)
	}

	// ---- audit: every outcome recorded, no secret ----
	for action, want := range map[string][]string{
		"run.clear_exhausted": {"ok", "denied", "denied", "ok"},
		"drain.add":           {"denied"},
	} {
		var outcomes []string
		for _, row := range hubAuditRows(t, s, action) {
			outcomes = append(outcomes, strings.SplitN(row, ":", 2)[0])
		}
		slices.Sort(outcomes)
		slices.Sort(want)
		if !slices.Equal(outcomes, want) {
			t.Errorf("%s audit outcomes %q, want %q", action, outcomes, want)
		}
	}
	if code, body := hubCall(t, s, http.MethodGet, "/api/v1/audit", s.Token, nil); code != http.StatusOK || bytes.Contains(body, []byte(secretWhy)) {
		t.Errorf("GET /api/v1/audit = %d, leaks the reason's secret: %v", code, bytes.Contains(body, []byte(secretWhy)))
	}

	// The org/other supervisor never saw org/app's question, and nothing
	// secret reached the server log.
	for _, w := range supOther.snapshot() {
		if w.GetKind() == "worker-question" {
			t.Errorf("the org/other supervisor got org/app's worker question: %v", w)
		}
	}
	for _, secret := range []string{secretHVS, secretQ, secretPane, secretWhy} {
		if strings.Contains(s.Output(), secret) {
			t.Errorf("lotan-server logged the secret %q", secret)
		}
	}
	if ask.Exited() {
		t.Errorf("lotan ask exited while its question was pending:\n%s", ask.Output())
	}
}

// itHub20SkillReads runs every hub read verb the shipped lotan-supervisor*
// skills name through the compiled lotan, inside the supervisor runtime with
// the org/app supervisor's own token and no admin token (lotan-ha3b9): none is
// refused, the leases and audit lists without --hub-repo answer for org/app
// only (org/other's lease and audit rows stay invisible), and a read of
// org/other, which the token can never make, is one escalation finding that
// a repeat merges into instead of a silent retry.
func itHub20SkillReads(t *testing.T, ctx context.Context, e *Env, s *Server, cid, otherRepo string) {
	t.Helper()
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: "sqlite", DSN: s.DBPath})
	if err != nil {
		t.Fatalf("open the hub store: %v", err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now()
	leaseOf := map[string]string{}
	for _, repo := range []string{hubRepoName, otherRepo} {
		l, err := st.CreateLease(ctx, hubstore.NewLease{
			HubRepoID: repo, BeadID: "lease-bead", WorkerClientID: "w-" + repo, WorkerSessionID: "s1",
			Now: now, ExpiresAt: now.Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("seed a lease of %s: %v", repo, err)
		}
		leaseOf[repo] = l.LeaseID
		if _, err := st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: "apr-" + repo, HubRepoID: repo, Kind: "deploy", TargetRef: "lease-bead", Summary: "ship", CreatedAt: now,
		}); err != nil {
			t.Fatalf("seed an approval of %s: %v", repo, err)
		}
	}

	supFile := filepath.Join(e.Root, "sup-app.token")
	code, body := hubCall(t, s, http.MethodPost, "/api/v1/tokens", s.Token, &hubpb.MintTokenRequest{Name: "sup-app-cli", Repos: []string{hubRepoName}, Role: "supervisor"})
	var minted struct {
		Token string `json:"token"`
	}
	if (code != http.StatusOK && code != http.StatusCreated) || json.Unmarshal(body, &minted) != nil {
		t.Fatalf("mint the CLI supervisor token = %d %s", code, body)
	}
	writeFile(t, supFile, minted.Token+"\n", 0o600)
	// The runtime's supervisor token wins over [server] token_file (the
	// admin token here), so no read below can borrow admin power.
	e.Setenv("LOTAN_SUPERVISOR_RUNTIME", "1")
	e.Setenv("LOTAN_HUB_SUPERVISOR_TOKEN_FILE", supFile)
	defer func() {
		e.Setenv("LOTAN_SUPERVISOR_RUNTIME", "")
		e.Setenv("LOTAN_HUB_SUPERVISOR_TOKEN_FILE", "")
	}()

	reads := [][]string{
		{"supervisor", "repos", "--json"},
		{"supervisor", "fleet", "--json"},
		{"supervisor", "fleet", "--client", cid, "--json"},
		{"supervisor", "drains", "--hub-repo", hubRepoName, "--json"},
		{"supervisor", "leases", "--json"},
		{"supervisor", "leases", "--state", "all", "--json"},
		{"supervisor", "leases", "--hub-repo", hubRepoName, "--json"},
		{"supervisor", "audit", "--json"},
		{"supervisor", "audit", "--hub-repo", hubRepoName, "--json"},
		{"supervisor", "bead", "list", "--hub-repo", hubRepoName, "--type", "bug", "--query", "rffmpeg", "--json"},
		{"supervisor", "bead", "show", "--hub-repo", hubRepoName, "app-9", "--json"},
		{"supervisor", "release-train", "status", "--hub-repo", hubRepoName, "--json"},
		{"supervisor", "run", "pane", "--client", cid, hubRun, "--json"},
		{"supervisor", "run", "logs", "--client", cid, hubRun, "--json"},
		{"supervisor", "status", "--json"},
		{"supervisor", "escalation", "list", "--json"},
		{"supervisor", "plugins", "--json"},
		{"release", "owner", "--hub-repo", hubRepoName, "--json"},
		{"devops", "status", "--hub-repo", hubRepoName, "--json"},
		{"devops", "report", "--hub-repo", hubRepoName, "--json"},
	}
	out := map[string]Result{}
	for _, args := range reads {
		res := e.Lotan(ctx, args...)
		key := strings.Join(args, " ")
		out[key] = res
		if res.Code != 0 || strings.Contains(res.Stderr, "403") || strings.Contains(res.Stdout, `"forbidden"`) || strings.Contains(res.Stdout, "returned 403") || strings.Contains(res.Stderr, "admin token") {
			t.Errorf("lotan %s with the supervisor's own token: exit %d\nstdout: %s\nstderr: %s; want it answered", key, res.Code, res.Stdout, res.Stderr)
		}
	}
	// The forge-backed read answers whatever this hub can say about it, never
	// a refusal of the token.
	if res := e.Lotan(ctx, "supervisor", "pr", "list", "--hub-repo", hubRepoName, "--json"); strings.Contains(res.Stderr, "HTTP 403") {
		t.Errorf("lotan supervisor pr list with the supervisor's own token was refused:\n%s", res.Stderr)
	}

	// Nothing outside the token's scope leaks into the unnamed lists.
	var leases struct {
		Leases []struct {
			LeaseID   string `json:"leaseId"`
			HubRepoID string `json:"hubRepoId"`
		} `json:"leases"`
	}
	decodeJSON(t, "supervisor leases --state all", out["supervisor leases --state all --json"].Stdout, &leases)
	var ids []string
	for _, l := range leases.Leases {
		ids = append(ids, l.LeaseID)
		if l.HubRepoID != hubRepoName {
			t.Errorf("supervisor leases lists %s of %s; want org/app rows only", l.LeaseID, l.HubRepoID)
		}
	}
	if !slices.Contains(ids, leaseOf[hubRepoName]) || slices.Contains(ids, leaseOf[otherRepo]) {
		t.Errorf("supervisor leases --state all = %v; want org/app's %s, never org/other's %s", ids, leaseOf[hubRepoName], leaseOf[otherRepo])
	}

	// The approval list without hub_repo_id answers org/app's card only.
	code, body = hubCall(t, s, http.MethodGet, "/api/v1/approvals", minted.Token, nil)
	var approvals struct {
		Approvals []struct {
			ApprovalID string `json:"approvalId"`
			HubRepoID  string `json:"hubRepoId"`
		} `json:"approvals"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &approvals) != nil {
		t.Fatalf("supervisor GET /api/v1/approvals = %d %s, want 200", code, body)
	}
	var aprIDs []string
	for _, a := range approvals.Approvals {
		aprIDs = append(aprIDs, a.ApprovalID)
		if a.HubRepoID != hubRepoName {
			t.Errorf("supervisor GET /api/v1/approvals lists %s of %s; want org/app rows only", a.ApprovalID, a.HubRepoID)
		}
	}
	if !slices.Contains(aprIDs, "apr-"+hubRepoName) || slices.Contains(aprIDs, "apr-"+otherRepo) {
		t.Errorf("supervisor GET /api/v1/approvals = %v; want org/app's card, never org/other's", aprIDs)
	}

	// A read the token can never make: one finding, and a repeat merges into it.
	denied := []string{"supervisor", "bead", "list", "--hub-repo", otherRepo, "--json"}
	first, again := e.Lotan(ctx, denied...), e.Lotan(ctx, denied...)
	if first.Code == 0 || !strings.Contains(first.Stderr, "HTTP 403") || !strings.Contains(first.Stderr, "finding: this denied read is recorded as escalation") {
		t.Errorf("bead list of %s: exit %d stderr %s; want a 403 reported as a recorded finding", otherRepo, first.Code, first.Stderr)
	}
	if !strings.Contains(again.Stderr, "already recorded as escalation") {
		t.Errorf("a repeated denied read: stderr %s; want it merged into the open finding", again.Stderr)
	}
	var escs struct {
		Escalations []struct {
			Kind, Repo, Target, Summary string
		} `json:"escalations"`
	}
	res := e.Lotan(ctx, "supervisor", "escalation", "list", "--json")
	decodeJSON(t, "supervisor escalation list", res.Stdout, &escs)
	var findings int
	for _, x := range escs.Escalations {
		if x.Kind == "hub-read-denied" {
			findings++
			if x.Repo != otherRepo || !strings.Contains(x.Target, "/beads") || !strings.Contains(x.Summary, "403") {
				t.Errorf("hub-read-denied escalation %+v; want org/other's bead read with the 403 in its summary", x)
			}
		}
	}
	if findings != 1 {
		t.Errorf("%d hub-read-denied escalations after two denied reads, want one: %s", findings, res.Stdout)
	}

	// The audit list without --hub-repo shows org/app rows only (here the
	// denial of a human-only org/app route), never the org/other row the
	// denied read just wrote, nor a global row (the token mints).
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/open", minted.Token, nil); code != http.StatusForbidden {
		t.Fatalf("supervisor POST release-train/open = %d %s, want 403", code, body)
	}
	var audit struct {
		Entries []struct {
			HubRepoID string `json:"hubRepoId"`
			Target    string `json:"target"`
		} `json:"entries"`
	}
	res = e.Lotan(ctx, "supervisor", "audit", "--limit", "1000", "--json")
	decodeJSON(t, "supervisor audit", res.Stdout, &audit)
	if len(audit.Entries) == 0 {
		t.Errorf("supervisor audit lists no org/app rows: %s", res.Stdout)
	}
	for _, row := range audit.Entries {
		if row.HubRepoID != hubRepoName {
			t.Errorf("supervisor audit lists a row of %q (%s); want org/app rows only", row.HubRepoID, row.Target)
		}
	}
}

// ---- IT-HUB-13 --------------------------------------------------------------

// hubAcceptanceState is the acceptance_json of an epic's metadata.
type hubAcceptanceState struct {
	Status           string   `json:"status"`
	HeadSHA          string   `json:"head_sha"`
	RoundsUsed       int      `json:"rounds_used"`
	RemediationBeads []string `json:"remediation_beads"`
	EscalationReason string   `json:"escalation_reason"`
	Waiver           *struct {
		HeadSHA   string `json:"head_sha"`
		Actor     string `json:"actor"`
		ActorRole string `json:"actor_role"`
		Reason    string `json:"reason"`
	} `json:"waiver"`
}

// hubAcceptanceOf is the acceptance_json the Dolt tracker holds for epic, with
// the sibling metadata key openspec_change checked to survive every write.
func hubAcceptanceOf(t testing.TB, dolt *DoltServer, epic string) hubAcceptanceState {
	t.Helper()
	is, ok := dolt.Issue(epic)
	if !ok {
		t.Fatalf("Dolt has no %s", epic)
	}
	var meta struct {
		Change     string             `json:"openspec_change"`
		Acceptance hubAcceptanceState `json:"acceptance_json"`
	}
	if err := json.Unmarshal([]byte(is.Metadata), &meta); err != nil || meta.Change == "" {
		t.Fatalf("%s metadata = %q (%v), want acceptance_json beside its openspec_change", epic, is.Metadata, err)
	}
	return meta.Acceptance
}

// TestITHubEpicAcceptanceDispatchRemediationEscalationAndMergeGate: a
// lotan-server drains three finished epics that each carry an OpenSpec change.
// For each it leases the epic bead itself to the worker as an acceptance run
// pinned to the exact tip of epic/<id>, in a detached checkout at that tip,
// and refuses (409 acceptance-blocked, audited denied, no forge merge) to merge
// the epic's integration PR while the run is out. The worker's report alone
// decides: a remediable gap files one deduplicated child bead under its epic
// and leaves the epic remediating; a spec-contradiction escalates with no child
// bead and wakes the supervisor; a pass lets the merge through at that head. A
// supervisor token cannot waive (403, audited); an admin's waiver is pinned to
// one head and merges only there, never at a moved head, and leaves the epic's
// other metadata alone. An epic that finishes while every worker slot is busy
// is reported acceptance-queued, and the next free slot runs it ahead of a
// higher-priority ready bead drain (then acceptance-running).
func TestITHubEpicAcceptanceDispatchRemediationEscalationAndMergeGate(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-13",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#Epic acceptance gate holds `openspec_change` epic merge until `head_sha` pass or waiver",
			"openspec/specs/lotan/admission/closeout-and-acceptance/spec.md#Dispatched isolated acceptance worker with bounded remediation and guardrail escalation",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-enforced epic acceptance merge gate on pull-request merge and closeout",
			"openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#`RoleAdmin`-only audited epic acceptance waiver endpoint",
		},
	})
	const (
		fixable    = "app-6" // a remediable gap
		contradict = "app-7" // a spec contradiction
		passing    = "app-8" // a clean pass
		queued     = "app-9" // finished while every slot is busy
		competing  = "app-10"
	)
	epics := []string{fixable, contradict, passing}
	finished := append(slices.Clone(epics), queued)
	e := NewEnv(t)
	var issues []DoltIssue
	for _, id := range finished {
		issues = append(issues,
			DoltIssue{ID: id, Title: "Epic " + id, IssueType: "epic", Priority: 1, Metadata: `{"openspec_change":"change-` + id + `"}`},
			DoltIssue{ID: id + ".1", Title: "Build " + id, Parent: id, Priority: 1, Status: "closed"})
	}
	// A ready P0 bead whose drain competes with the queued acceptance run.
	issues = append(issues, DoltIssue{ID: competing, Title: "competing work", Priority: 0})
	dolt := StartDolt(t, issues...)
	p := 1
	var mine []BdBead
	for _, id := range finished {
		mine = append(mine, BdBead{Record: beads.Record{ID: id, Title: id, Status: beads.StatusInProgress, IssueType: "epic", Priority: &p}, Assignee: "lotan-hub"})
	}
	e.InstallShim("bd", &BdState{Actor: "itest", EnforceActor: true, Beads: mine})

	// Each epic branch is one commit ahead of main, pushed to the shared origin.
	tips := map[string]string{}
	for _, id := range finished {
		e.Git("checkout", "--quiet", "-b", "epic/"+id, "main")
		writeFile(t, filepath.Join(e.Repo, "feature-"+id+".txt"), id+"\n", 0o644)
		e.Git("add", "-A")
		e.Git("commit", "--quiet", "-m", "feat: "+id)
		e.Git("push", "--quiet", "origin", "epic/"+id)
		tips[id] = e.Git("rev-parse", "HEAD")
		e.Git("checkout", "--quiet", "main")
	}
	keyPath, pub := writeForgeKey(t, e.Root)
	var prs []forgePR
	for i, id := range finished {
		prs = append(prs, forgePR{Number: 6 + i, Title: "fix: ship " + id, Ref: "epic/" + id, SHA: tips[id]})
	}
	gh := newFakeGitHub(t, pub, prs)
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf("[forge]\napp_id = %d\ninstallation_id = %d\nprivate_key_file = %q\napi_url = %q\ntimeout = \"10s\"\n",
		forgeAppID, forgeInstallationID, keyPath, gh.URL), 0o600)
	s := e.StartServer("--strict-worker-auth", "--repos-config", forgeHubRepos(e, dolt, e.Origin), "--supervisor-config", supCfg,
		"--dispatch-interval", "100ms", "--closeout-interval", "100ms")
	sup := connectHubSupervisor(t, s, "itest-sup")

	// The acceptance worker is the pane's agent: it records its workflow,
	// pinned tip and checkout, then holds until the scenario releases it, and
	// writes the report prepared for that tip. (It must not exit before the
	// worker journals the spawn.)
	agentDir := filepath.Join(e.Root, "agent")
	writeFile(t, filepath.Join(agentDir, "pi"), fmt.Sprintf(`#!/bin/sh
dir=%s
echo "$LOTAN_WORKFLOW|$LOTAN_ACCEPTANCE_HEAD_SHA|$(git rev-parse HEAD)|$(git symbolic-ref -q HEAD || echo detached)" >> "$dir/starts"
# Polls: this is the agent standing in for pi, not the scenario's Go code.
while [ ! -e "$dir/finish-$LOTAN_ACCEPTANCE_HEAD_SHA" ]; do sleep 0.05; done
sed "s/HEADSHA/$LOTAN_ACCEPTANCE_HEAD_SHA/" "$dir/report-$LOTAN_ACCEPTANCE_HEAD_SHA.json" > "$LOTAN_ACCEPTANCE_OUTPUT"
`, shellQuote(agentDir)), 0o755)
	gapReport := func(epic, id, category, label string) string {
		return `{"schema":"lotan.epic.acceptance.report/v1","epic_id":"` + epic + `","head_sha":"HEADSHA","verdict":"fail","summary":"gaps found",` +
			`"gaps":[{"id":"` + id + `","title":"Gap ` + id + `","severity":"blocking","category":"` + category + `","owner":"mid-engineer",` +
			`"summary":"The requirement is not implemented.","labels":[` + label + `]}]}`
	}
	reports := map[string]string{
		fixable:    gapReport(fixable, "gap-1", "missing-requirement", `"worker-tag:remediation-pool"`),
		contradict: gapReport(contradict, "gap-2", "spec-contradiction", ""),
		passing: `{"schema":"lotan.epic.acceptance.report/v1","epic_id":"` + passing + `","head_sha":"HEADSHA","verdict":"pass",` +
			`"summary":"every requirement is implemented","checks":[{"name":"go:test:it","status":"pass"}]}`,
	}
	for id, report := range reports {
		writeFile(t, filepath.Join(agentDir, "report-"+tips[id]+".json"), report+"\n", 0o644)
	}
	tokenFile := filepath.Join(e.Root, "worker.token")
	writeFile(t, tokenFile, mintWorkerToken(t, s, "w1", hubRepoName)+"\n", 0o600)
	// Three panes: the three acceptance runs fill the worker.
	hubLoop{e: e, Address: s.Addr, TokenFile: tokenFile, Worker: true, Dolt: dolt, MaxPanes: 3,
		WorkerCommand: []string{filepath.Join(agentDir, "pi")}}.configure()
	installLifecycle(e)
	hubLoop{e: e, Interval: "0.2"}.start("lotan loop (worker)")
	waitClient(t, s, "the worker to register", func(c *hubpb.ClientInfo) bool { return c.GetMode() == "worker" })

	post := func(token, path string, body any) (int, []byte) {
		t.Helper()
		return hubCall(t, s, http.MethodPost, hubRepoPath+path, token, body)
	}
	prOf := func(epic string) int { return 6 + slices.Index(epics, epic) }
	merge := func(epic, head string) (int, []byte) {
		t.Helper()
		return post(s.Token, "/prs/"+strconv.Itoa(prOf(epic))+"/merge", map[string]any{"headSha": head})
	}
	mergedPRs := func() []string {
		_, _, merges := gh.snapshot()
		var got []string
		for _, m := range merges {
			got = append(got, m["number"])
		}
		return got
	}
	// denied is the reasons of the denied audit rows of action for target.
	denied := func(action, target string) []string {
		t.Helper()
		var reasons []string
		for _, row := range gateAudit(t, s, action) {
			if row.Outcome == "denied" && row.Target == target {
				reasons = append(reasons, row.Reason)
			}
		}
		return reasons
	}

	// 1. Each finished epic is leased to the worker as an acceptance run
	// pinned to its own epic/<id> tip. They are enrolled one at a time: the
	// worker starts one pane per tick, and a lease it refuses is barred from it
	// for a minute.
	startCount := func() int {
		b, _ := os.ReadFile(filepath.Join(agentDir, "starts"))
		return len(strings.Fields(string(b)))
	}
	for n, id := range epics {
		code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/drains", s.Token, &hubpb.HubDrainAddRequest{BeadId: id})
		if code != http.StatusCreated {
			t.Fatalf("POST %s/drains for %s = %d %s, want 201", hubRepoPath, id, code, body)
		}
		l := leaseWith(t, s, id, 1, "active", "")
		if l.GetWorkflow() != "acceptance" || l.GetTargetBranch() != "epic/"+id || l.GetDrainEpic() != id {
			t.Fatalf("lease of %s = %v, want the acceptance workflow onto epic/%s under drain epic %s", id, l, id, id)
		}
		if st := hubAcceptanceOf(t, dolt, id); st.Status != "running" || st.HeadSHA != tips[id] {
			t.Fatalf("%s acceptance_json = %+v, want running at %s", id, st, tips[id])
		}
		WaitFor(t, hubWait, "the acceptance pane of "+id+" to start", func() bool { return startCount() == n+1 })
	}
	b, _ := os.ReadFile(filepath.Join(agentDir, "starts"))
	for _, id := range epics {
		if want := "acceptance|" + tips[id] + "|" + tips[id] + "|detached"; !slices.Contains(strings.Fields(string(b)), want) {
			t.Errorf("acceptance panes started as %q, want one as %q (workflow, pinned tip, checkout HEAD, detached)", b, want)
		}
	}

	// 2. While a run is out its epic's integration PR cannot merge: 409 before
	// any forge merge call, audited denied.
	if code, body := merge(fixable, tips[fixable]); code != http.StatusConflict || gateError(body) != "acceptance-blocked" {
		t.Fatalf("merge while acceptance runs = %d %s, want 409 acceptance-blocked", code, body)
	}
	if got := denied("pr.merge", "#"+strconv.Itoa(prOf(fixable))); !slices.Equal(got, []string{"acceptance_running"}) {
		t.Errorf("denied pr.merge audit reasons = %v, want [acceptance_running]", got)
	}
	if got := mergedPRs(); len(got) != 0 {
		t.Fatalf("forge merges %v while acceptance runs, want none", got)
	}

	// 3. A fourth epic finishes while every slot is busy, behind a P0 bead
	// drain added before it. Its run is queued, not running; the next free
	// slot goes to it, ahead of the ready bead.
	for _, id := range []string{competing, queued} {
		if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/drains", s.Token, &hubpb.HubDrainAddRequest{BeadId: id}); code != http.StatusCreated {
			t.Fatalf("POST %s/drains for %s = %d %s, want 201", hubRepoPath, id, code, body)
		}
	}
	WaitFor(t, hubWait, "the drain API to report "+queued+" acceptance-queued", func() bool {
		return hubDrainCloseout(t, s, queued).GetStage() == "acceptance-queued"
	})
	if got := append(leasesOf(t, s, queued), leasesOf(t, s, competing)...); len(got) != 0 {
		t.Fatalf("leases %v while every slot is busy, want none", got)
	}
	writeFile(t, filepath.Join(agentDir, "finish-"+tips[passing]), "", 0o600)
	l := leaseWith(t, s, queued, 1, "active", "")
	if l.GetWorkflow() != "acceptance" || l.GetTargetBranch() != "epic/"+queued {
		t.Fatalf("lease of %s = %v, want the acceptance workflow onto epic/%s", queued, l, queued)
	}
	WaitFor(t, hubWait, "the drain API to report "+queued+" acceptance-running", func() bool {
		return hubDrainCloseout(t, s, queued).GetStage() == "acceptance-running"
	})
	WaitFor(t, hubWait, "the acceptance pane of "+queued+" to start", func() bool { return startCount() == len(finished) })
	if got := leasesOf(t, s, competing); len(got) != 0 {
		t.Fatalf("leases of the competing bead %s = %v, want none: the freed slot went to the acceptance run", competing, got)
	}
	// The queued run holds its pane to the end; the competing drain goes, so
	// the slots the other runs free stay with this journey's beads.
	if code, body := hubCall(t, s, http.MethodDelete, hubRepoPath+"/drains/"+competing, s.Token, nil); code/100 != 2 {
		t.Fatalf("DELETE %s/drains/%s = %d %s, want 2xx", hubRepoPath, competing, code, body)
	}

	// 4. The reports decide.
	for _, id := range epics {
		writeFile(t, filepath.Join(agentDir, "finish-"+tips[id]), "", 0o600)
	}
	for _, id := range epics {
		leaseWith(t, s, id, 1, "released", "")
	}
	// remediable: one deduplicated child under the epic, remediating, round 1.
	st := hubAcceptanceOf(t, dolt, fixable)
	var children []DoltIssue
	for _, c := range dolt.Children(fixable) {
		if c.ID != fixable+".1" {
			children = append(children, c)
		}
	}
	if st.Status != "remediating" || st.HeadSHA != tips[fixable] || st.RoundsUsed != 1 || len(children) != 1 || !slices.Equal(st.RemediationBeads, []string{children[0].ID}) {
		t.Fatalf("%s acceptance_json = %+v with children %+v, want remediating at %s in round 1 with one remediation bead", fixable, st, children, tips[fixable])
	}
	if c := children[0]; !strings.Contains(c.Description, "acceptance-dedup: acceptance:"+fixable+":") || !slices.Contains(c.Labels, "acceptance-remediation") || c.IssueType != "task" {
		t.Errorf("remediation bead = %+v, want an acceptance-remediation task carrying its dedup marker", c)
	}
	// contradiction: escalated, no child bead, the supervisor woken once.
	st = hubAcceptanceOf(t, dolt, contradict)
	if got := len(dolt.Children(contradict)); st.Status != "escalated" || st.EscalationReason == "" || got != 1 {
		t.Errorf("%s acceptance_json = %+v with %d children, want escalated with a reason and no remediation bead", contradict, st, got)
	}
	wake := sup.waitWake(t, "closeout", "epic-acceptance-escalated", "epic", contradict)
	if wakeFacts(t, wake)["head_sha"] != tips[contradict] {
		t.Errorf("escalation wake facts = %v, want head_sha %s", wakeFacts(t, wake), tips[contradict])
	}
	// pass: recorded at the tip.
	if st = hubAcceptanceOf(t, dolt, passing); st.Status != "passed" || st.HeadSHA != tips[passing] {
		t.Errorf("%s acceptance_json = %+v, want passed at %s", passing, st, tips[passing])
	}
	// each epic bead is given back, noting why.
	for _, id := range epics {
		if is, _ := dolt.Issue(id); is.Status != "open" || !strings.Contains(is.Notes, "[hub-acceptance]") {
			t.Errorf("%s = %s with notes %q, want it open again with a [hub-acceptance] note", id, is.Status, is.Notes)
		}
	}

	// 5. The gate follows the verdict: refused for the remediating and the
	// escalated epic, open for the passed one at exactly its head.
	if code, body := merge(contradict, tips[contradict]); code != http.StatusConflict || gateError(body) != "acceptance-blocked" {
		t.Fatalf("merge of the escalated epic = %d %s, want 409 acceptance-blocked", code, body)
	}
	if code, body := merge(fixable, tips[fixable]); code != http.StatusConflict || gateError(body) != "acceptance-blocked" {
		t.Fatalf("merge of the remediating epic = %d %s, want 409 acceptance-blocked", code, body)
	}
	if got := denied("pr.merge", "#"+strconv.Itoa(prOf(contradict))); !slices.Equal(got, []string{"acceptance_escalated"}) {
		t.Errorf("denied audit reasons of the escalated epic = %v, want [acceptance_escalated]", got)
	}
	if got := denied("pr.merge", "#"+strconv.Itoa(prOf(fixable))); !slices.Equal(got, []string{"acceptance_remediating", "acceptance_running"}) {
		t.Errorf("denied audit reasons of the remediating epic = %v, want remediating (newest) then running", got)
	}
	if code, body := merge(passing, tips[passing]); code != http.StatusOK {
		t.Fatalf("merge of the passed epic = %d %s, want 200", code, body)
	}
	if got := mergedPRs(); !slices.Equal(got, []string{strconv.Itoa(prOf(passing))}) {
		t.Fatalf("forge merges %v, want only the passed epic's PR", got)
	}

	// 6. Only an admin may waive; the waiver is pinned to one head.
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
	waivePath := "/epics/" + fixable + "/acceptance/waive"
	waive := map[string]any{"headSha": tips[fixable], "reason": "Emergency hotfix verified manually"}
	if code, body := post(supToken, waivePath, waive); code != http.StatusForbidden {
		t.Fatalf("supervisor waiver = %d %s, want 403", code, body)
	}
	if got := hubAcceptanceOf(t, dolt, fixable); got.Status != "remediating" || got.Waiver != nil {
		t.Fatalf("%s acceptance_json after the refused waiver = %+v, want it untouched", fixable, got)
	}
	// The route is refused before its handler, so the denial is audited as the
	// request itself.
	var refused int
	for _, row := range gateAudit(t, s, "api.request") {
		if row.Outcome == "denied" && row.ActorRole == "supervisor" && row.Target == "POST "+hubRepoPath+waivePath {
			refused++
		}
	}
	if refused != 1 {
		t.Errorf("%d denied audit rows for the supervisor's waiver request, want 1", refused)
	}
	if code, body := post(s.Token, waivePath, map[string]any{"headSha": tips[fixable], "reason": " "}); code != http.StatusBadRequest {
		t.Errorf("admin waiver without a reason = %d %s, want 400", code, body)
	}
	if code, body := post(s.Token, waivePath, map[string]any{"headSha": "abc123", "reason": "x"}); code != http.StatusBadRequest {
		t.Errorf("admin waiver with a short head = %d %s, want 400", code, body)
	}
	var waived hubAcceptanceState
	code, body := post(s.Token, waivePath, waive)
	if err := json.Unmarshal(body, &waived); code != http.StatusOK || err != nil || waived.Status != "waived" || waived.HeadSHA != tips[fixable] {
		t.Fatalf("admin waiver = %d %s (%v), want 200 returning the waived state at %s", code, body, err, tips[fixable])
	}
	if got := hubAcceptanceOf(t, dolt, fixable); got.Status != "waived" || got.Waiver == nil || got.Waiver.HeadSHA != tips[fixable] ||
		got.Waiver.ActorRole != "admin" || got.Waiver.Reason != "Emergency hotfix verified manually" || !slices.Equal(got.RemediationBeads, doltIDs(children)) {
		t.Fatalf("%s acceptance_json after the waiver = %+v, want the admin's waiver pinned to %s, remediation history kept", fixable, got, tips[fixable])
	}
	var ok int
	for _, row := range gateAudit(t, s, "epic.acceptance.waive") {
		if row.Outcome == "ok" && row.Target == fixable && strings.Contains(string(row.Detail), tips[fixable]) {
			ok++
		}
	}
	if ok != 1 {
		t.Errorf("%d ok epic.acceptance.waive audit rows at %s, want 1", ok, tips[fixable])
	}

	// 7. The waiver holds for its head only: a PR head that moved on is stale.
	moved := strings.Repeat("d", 40)
	gh.edit(t, prOf(fixable), func(p *forgePR) { p.SHA = moved })
	if code, body := merge(fixable, moved); code != http.StatusConflict || gateError(body) != "acceptance-blocked" {
		t.Fatalf("merge at a head the waiver does not cover = %d %s, want 409 acceptance-blocked", code, body)
	}
	if got := denied("pr.merge", "#"+strconv.Itoa(prOf(fixable))); !slices.Contains(got, "acceptance_stale") {
		t.Errorf("denied audit reasons = %v, want acceptance_stale among them", got)
	}
	gh.edit(t, prOf(fixable), func(p *forgePR) { p.SHA = tips[fixable] })
	if code, body := merge(fixable, tips[fixable]); code != http.StatusOK {
		t.Fatalf("merge at the waived head = %d %s, want 200", code, body)
	}
	if got := mergedPRs(); !slices.Equal(got, []string{strconv.Itoa(prOf(passing)), strconv.Itoa(prOf(fixable))}) {
		t.Errorf("forge merges %v, want the passed epic's PR then the waived epic's", got)
	}
}

// doltIDs is the ids of the remediation beads in children.
func doltIDs(children []DoltIssue) []string {
	ids := make([]string, len(children))
	for i, c := range children {
		ids[i] = c.ID
	}
	return ids
}

// ---- IT-HUB-18 (folded into IT-HUB-01) --------------------------------------

// hubDeployAuthView is the HubDeployAuthStatus of GET/PUT/DELETE
// /api/v1/repos/{repoId}/deploy-auth.
type hubDeployAuthView struct {
	Status     string `json:"status"`
	Active     bool   `json:"active"`
	Effective  bool   `json:"effective"`
	DeployHold bool   `json:"deployHold"`
	RevokedBy  string `json:"revokedBy"`
	RevokeNote string `json:"revokeNote"`
	Grant      *struct {
		GrantID  string `json:"grantId"`
		NoExpiry bool   `json:"noExpiry"`
		Note     string `json:"note"`
	} `json:"grant"`
}

// hubDeployAuthCall sends one deploy-auth request and decodes a 200 answer.
func hubDeployAuthCall(t testing.TB, s *Server, method, token string, body any) (int, hubDeployAuthView) {
	t.Helper()
	code, raw := hubCall(t, s, method, hubRepoPath+"/deploy-auth", token, body)
	var view hubDeployAuthView
	if code == http.StatusOK {
		if err := json.Unmarshal(raw, &view); err != nil {
			t.Fatalf("%s deploy-auth: decode %s: %v", method, raw, err)
		}
	}
	return code, view
}

// hubPaneDeployAuth is the lotan.drain.deploy-auth/v1 document a worker pane
// reads from `lotan --json drain deploy-auth`.
type hubPaneDeployAuth struct {
	Source    string `json:"source"`
	Active    bool   `json:"active"`
	Effective bool   `json:"effective"`
	Status    string `json:"status"`
	Reason    string `json:"reason"`
	Grant     *struct {
		GrantID string `json:"grant_id"`
	} `json:"grant"`
}

// hubPaneDeployAuthDoc runs `lotan --json drain deploy-auth` in e and decodes
// the document, requiring a clean exit and the v1 schema.
func hubPaneDeployAuthDoc(t testing.TB, e *Env) hubPaneDeployAuth {
	t.Helper()
	res := e.Lotan(t.Context(), "--json", "drain", "deploy-auth")
	if res.Code != 0 {
		t.Fatalf("lotan drain deploy-auth: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var doc struct {
		hubPaneDeployAuth
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil || doc.Schema != "lotan.drain.deploy-auth/v1" {
		t.Fatalf("lotan drain deploy-auth printed %q (%v), want lotan.drain.deploy-auth/v1", res.Stdout, err)
	}
	return doc.hubPaneDeployAuth
}

// TestITHubBlanketDeployAuthAPIAndWorkerMirror: a real lotan-server and a
// worker-mode loop over the hub's gRPC stream. The repository's blanket deploy
// authorization is readable with an admin, a repository-scoped supervisor or
// a repository-scoped worker token (never another repository's), but only a
// human admin may grant or revoke it: a worker and a supervisor get 403 and
// every malformed grant 400 with the grant unchanged. A grant and a
// revocation are audited, and the hub pushes each to the connected worker,
// whose host-side mirror <state>/hub-state/deploy-auth.json is replaced
// atomically (mode 0600, no temp file left behind) and is what a worker pane
// (`lotan drain deploy-auth` under $LOTAN_HUB_LEASE) reads. An admin taking
// release ownership pushes the grant out of effect (still active) and the pane
// honours the hub's effective=false; returning ownership restores it. When the hub goes
// away the mirror is rewritten disconnected, so the pane fails closed even
// though the last grant it saw was active.
func runITHub18BlanketDeployAuthAPIAndWorkerMirror(t *testing.T) {
	e := NewEnv(t)
	e.InstallShim("bd", &BdState{Actor: "itest"})
	dolt := StartDolt(t)
	s := e.StartServer("--strict-worker-auth", "--repos-config", hubReposConfig(e, dolt))
	waitHubRepo(t, s)
	workerToken := mintWorkerToken(t, s, "w-app", hubRepoName)
	otherWorker := mintWorkerToken(t, s, "w-other", "org/other")
	supToken := mintToken(t, s, "sup-app", "supervisor", hubRepoName)

	// ---- who may read ----
	for _, c := range []struct {
		name, token string
		want        int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"another repository's worker", otherWorker, http.StatusForbidden},
		{"the repository's worker", workerToken, http.StatusOK},
		{"the repository's supervisor", supToken, http.StatusOK},
		{"the admin", s.Token, http.StatusOK},
	} {
		code, view := hubDeployAuthCall(t, s, http.MethodGet, c.token, nil)
		if code != c.want || (code == http.StatusOK && (view.Status != "none" || view.Active || view.Effective)) {
			t.Errorf("GET deploy-auth with %s = %d %+v, want %d and no grant", c.name, code, view, c.want)
		}
	}
	if code, body := hubCall(t, s, http.MethodGet, "/api/v1/repos/org%2Fnone/deploy-auth", s.Token, nil); code != http.StatusNotFound {
		t.Errorf("GET deploy-auth of an unknown repository = %d %s, want 404", code, body)
	}

	// ---- who may write, and what ----
	grant := map[string]any{"duration": "1h", "note": "ship the sprint"}
	for _, c := range []struct{ name, token string }{{"a worker", workerToken}, {"a supervisor", supToken}, {"another repository's worker", otherWorker}} {
		if code, _ := hubDeployAuthCall(t, s, http.MethodPut, c.token, grant); code != http.StatusForbidden {
			t.Errorf("PUT deploy-auth by %s = %d, want 403", c.name, code)
		}
		if code, _ := hubDeployAuthCall(t, s, http.MethodDelete, c.token, nil); code != http.StatusForbidden {
			t.Errorf("DELETE deploy-auth by %s = %d, want 403", c.name, code)
		}
	}
	// One representative malformed body; the hubserver unit tests cover the rest.
	if code, _ := hubDeployAuthCall(t, s, http.MethodPut, s.Token, map[string]any{"duration": "1h", "noExpiry": true}); code != http.StatusBadRequest {
		t.Errorf("PUT deploy-auth with two lifetimes = %d, want 400", code)
	}
	if _, view := hubDeployAuthCall(t, s, http.MethodGet, s.Token, nil); view.Status != "none" {
		t.Fatalf("deploy-auth after refused writes = %+v, want none", view)
	}

	// ---- a connected worker mirrors every change ----
	tokenFile := filepath.Join(e.Root, "worker.token")
	writeFile(t, tokenFile, workerToken+"\n", 0o600)
	loop := hubLoop{e: e, Address: s.Addr, TokenFile: tokenFile, Worker: true, Dolt: dolt}
	loop.configure()
	loop.start("lotan loop (worker)")
	waitClient(t, s, "the worker-token loop to register and connect", func(c *hubpb.ClientInfo) bool {
		return c.GetMode() == "worker" && c.GetRepoName() == hubRepoName
	})
	paths := e.Run(t.Context(), e.Repo, bins.ReleaseLotan, "--json", "config", "--paths")
	var dirs struct {
		StateDir string `json:"effective_state_dir"`
	}
	if err := json.Unmarshal([]byte(paths.Stdout), &dirs); err != nil || dirs.StateDir == "" {
		t.Fatalf("lotan config --paths = %v\n%s%s", err, paths.Stdout, paths.Stderr)
	}
	waitMirror := func(desc string, ok func(hubclient.DeployAuthMirror) bool) hubclient.DeployAuthMirror {
		t.Helper()
		var m hubclient.DeployAuthMirror
		WaitFor(t, hubWait, "the worker's hub-state mirror to show "+desc, func() bool {
			var err error
			m, err = hubclient.LoadDeployAuthMirror(dirs.StateDir)
			return err == nil && ok(m)
		})
		return m
	}
	// The hub pushes the (empty) state as soon as the worker connects.
	waitMirror("a connected repository with no grant", func(m hubclient.DeployAuthMirror) bool {
		return m.Connected && m.Status == "none" && m.GrantID == ""
	})

	// A worker pane ($LOTAN_HUB_LEASE) reads that mirror.
	e.Setenv("LOTAN_HUB_LEASE", "lease-itest")
	pane := func() hubPaneDeployAuth { return hubPaneDeployAuthDoc(t, e) }
	if doc := pane(); doc.Source != "hub-mirror" || doc.Status != "none" || doc.Effective {
		t.Errorf("pane deploy-auth before any grant = %+v, want hub-mirror, none, not effective", doc)
	}

	code, granted := hubDeployAuthCall(t, s, http.MethodPut, s.Token, grant)
	if code != http.StatusOK || granted.Status != "active" || !granted.Active || !granted.Effective || granted.Grant == nil ||
		granted.Grant.GrantID == "" || granted.Grant.Note != "ship the sprint" {
		t.Fatalf("PUT deploy-auth = %d %+v, want 200 with an active, effective grant carrying its note", code, granted)
	}
	m := waitMirror("the new grant", func(m hubclient.DeployAuthMirror) bool { return m.GrantID == granted.Grant.GrantID })
	if !m.Connected || !m.Active || !m.Effective || m.Status != "active" || m.Note != "ship the sprint" || m.HubRepoID != hubRepoName {
		t.Errorf("mirror after the grant = %+v, want a connected, active, effective grant for %s", m, hubRepoName)
	}
	if doc := pane(); doc.Status != "active" || !doc.Effective || doc.Grant == nil || doc.Grant.GrantID != granted.Grant.GrantID {
		t.Errorf("pane deploy-auth after the grant = %+v, want the hub's grant %s", doc, granted.Grant.GrantID)
	}

	// The mirror is a private file in a private directory, and the atomic
	// replace leaves no temp file behind.
	dir := hubclient.HubStateDir(dirs.StateDir)
	if fi, err := os.Stat(hubclient.DeployAuthMirrorPath(dirs.StateDir)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mirror file: %v mode %v, want 0600", err, fi)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("hub-state directory: %v mode %v, want 0700", err, fi)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "deploy-auth.json" {
		t.Errorf("hub-state directory holds %v (%v), want only deploy-auth.json", entries, err)
	}

	// A re-grant replaces the grant; the revocation ends it, and is idempotent.
	code, regrant := hubDeployAuthCall(t, s, http.MethodPut, s.Token, map[string]any{"noExpiry": true})
	if code != http.StatusOK || regrant.Grant == nil || !regrant.Grant.NoExpiry || regrant.Grant.GrantID == granted.Grant.GrantID {
		t.Fatalf("PUT deploy-auth --no-expiry = %d %+v, want a new no-expiry grant replacing %s", code, regrant, granted.Grant.GrantID)
	}
	waitMirror("the replacing grant", func(m hubclient.DeployAuthMirror) bool { return m.GrantID == regrant.Grant.GrantID && m.NoExpiry })
	for i := range 2 {
		code, revoked := hubDeployAuthCall(t, s, http.MethodDelete, s.Token, map[string]any{"note": "freeze"})
		if code != http.StatusOK || revoked.Status != "revoked" || revoked.Active || revoked.Effective {
			t.Fatalf("DELETE deploy-auth #%d = %d %+v, want 200 and a revoked, not effective grant", i+1, code, revoked)
		}
	}
	waitMirror("the revocation", func(m hubclient.DeployAuthMirror) bool { return m.Status == "revoked" && !m.Active && !m.Effective })
	if doc := pane(); doc.Status != "revoked" || doc.Effective {
		t.Errorf("pane deploy-auth after the revocation = %+v, want revoked, not effective", doc)
	}

	// Both changes are audited: the two grants and the two revocations (the repeat is idempotent
	// but still audited).
	for action, want := range map[string]int{"deploy_auth.grant": 2, "deploy_auth.revoke": 2} {
		ok := 0
		for _, row := range gateAudit(t, s, action) {
			if row.Outcome == "ok" && row.ActorRole == "admin" {
				ok++
			}
		}
		if ok != want {
			t.Errorf("%s audit has %d admin ok rows, want %d (%v)", action, ok, want, gateAudit(t, s, action))
		}
	}

	// A grant outlives nothing: when the hub goes away the mirror is rewritten
	// disconnected, and the pane fails closed although the last grant it saw
	// was active.
	if code, view := hubDeployAuthCall(t, s, http.MethodPut, s.Token, map[string]any{"noExpiry": true}); code != http.StatusOK || !view.Effective {
		t.Fatalf("PUT deploy-auth before the outage = %d %+v, want an effective grant", code, view)
	}
	waitMirror("an active grant again", func(m hubclient.DeployAuthMirror) bool { return m.Connected && m.Effective })

	// An admin taking release ownership takes the grant out of effect without
	// revoking it: the hub pushes effective=false on the release-owner PUT,
	// the pane honours it with the reason, and returning ownership restores it.
	ownerPath := hubRepoPath + "/release-owner"
	if code, body := hubCall(t, s, http.MethodPut, ownerPath, s.Token, map[string]any{"note": "admin release"}); code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %s, want 200", code, body)
	}
	if _, view := hubDeployAuthCall(t, s, http.MethodGet, s.Token, nil); !view.Active || view.Effective {
		t.Errorf("deploy-auth under an admin release owner = %+v, want active but not effective", view)
	}
	waitMirror("the grant out of effect under an admin release owner", func(m hubclient.DeployAuthMirror) bool {
		return m.Connected && m.Active && !m.Effective
	})
	if doc := pane(); doc.Status != "active" || !doc.Active || doc.Effective ||
		doc.Reason != "lotan-server reports the grant not in effect (a release hold is set or an admin owns the release)" {
		t.Errorf("pane deploy-auth under an admin release owner = %+v, want active, not effective, with the hub's reason", doc)
	}
	if code, body := hubCall(t, s, http.MethodDelete, ownerPath, s.Token, nil); code != http.StatusOK {
		t.Fatalf("DELETE release-owner = %d %s, want 200", code, body)
	}
	waitMirror("the grant back in effect once ownership returns", func(m hubclient.DeployAuthMirror) bool {
		return m.Connected && m.Active && m.Effective
	})
	if doc := pane(); !doc.Effective {
		t.Errorf("pane deploy-auth after ownership returned = %+v, want effective", doc)
	}

	s.Stop()
	m = waitMirror("the hub gone", func(m hubclient.DeployAuthMirror) bool { return !m.Connected })
	if m.Effective {
		t.Errorf("mirror after the hub left = %+v, want it no longer effective", m)
	}
	if doc := pane(); doc.Status != "unavailable" || doc.Active || doc.Effective {
		t.Errorf("pane deploy-auth with the hub gone = %+v, want unavailable and never effective", doc)
	}
}

// ---- SSE helper -------------------------------------------------------------

// watchHubSSE subscribes to GET /api/v1/events and records every event name it
// sees until t ends.
func watchHubSSE(t testing.TB, s *Server) func(event string) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/api/v1/events", nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		_ = resp.Body.Close()
		t.Fatalf("GET /api/v1/events = %d, want 200", resp.StatusCode)
	}
	var (
		mu     sync.Mutex
		events = map[string]int{}
		done   = make(chan struct{})
	)
	go func() {
		defer close(done)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if name, ok := strings.CutPrefix(line, "event:"); ok {
				mu.Lock()
				events[strings.TrimSpace(name)]++
				mu.Unlock()
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return func(event string) bool {
		mu.Lock()
		defer mu.Unlock()
		return events[event] > 0
	}
}

// ---- IT-HUB-14 (folded into IT-HUB-09) --------------------------------------

// fakeActionsRun is one completed GitHub Actions run of the fake: created at
// Created, picked up QueueMS later and executing for RunMS. A CacheHit run's
// job names a cache-hit step.
type fakeActionsRun struct {
	ID       int64
	Workflow string
	SHA      string
	Created  time.Time
	QueueMS  int64
	RunMS    int64
	CacheHit bool
}

// withCacheHits marks every run a cache hit.
func withCacheHits(runs []fakeActionsRun) []fakeActionsRun {
	for i := range runs {
		runs[i].CacheHit = true
	}
	return runs
}

// runWire is the run as GET /actions/runs lists it.
func (r fakeActionsRun) runWire() map[string]any {
	started := r.Created.Add(time.Duration(r.QueueMS) * time.Millisecond)
	return map[string]any{
		"id": r.ID, "workflow_id": 1, "name": r.Workflow, "head_sha": r.SHA, "head_branch": "main",
		"event": "push", "status": "completed", "conclusion": "success", "run_attempt": 1,
		"created_at":     r.Created.Format(time.RFC3339),
		"run_started_at": started.Format(time.RFC3339),
		"updated_at":     started.Add(time.Duration(r.RunMS) * time.Millisecond).Format(time.RFC3339),
	}
}

// jobWire is the run's one job, which carries its queue wait and execution time.
func (r fakeActionsRun) jobWire() map[string]any {
	started := r.Created.Add(time.Duration(r.QueueMS) * time.Millisecond)
	job := map[string]any{
		"id": r.ID * 10, "run_id": r.ID, "run_attempt": 1, "name": "build", "status": "completed", "conclusion": "success",
		"labels":     []string{"ubuntu-latest"},
		"created_at": r.Created.Format(time.RFC3339), "started_at": started.Format(time.RFC3339),
		"completed_at": started.Add(time.Duration(r.RunMS) * time.Millisecond).Format(time.RFC3339),
	}
	if r.CacheHit {
		job["steps"] = []map[string]any{{"number": 1, "name": "Restore Go cache (cache hit)", "conclusion": "success"}}
	}
	return job
}

// setActionsRuns replaces the fake's Actions run history.
func (g *fakeGitHub) setActionsRuns(runs []fakeActionsRun) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.actions = slices.Clone(runs)
}

// actionsRunList answers GET /actions/runs from the fake's history, newest
// first, with an ETag (and a 304 for a matching If-None-Match). It reports
// false, answering nothing, when no history is set or the call is the
// per-SHA CI lookup.
func (g *fakeGitHub) actionsRunList(w http.ResponseWriter, r *http.Request) bool {
	g.mu.Lock()
	runs := slices.Clone(g.actions)
	g.mu.Unlock()
	if runs == nil || r.URL.Query().Get("head_sha") != "" {
		return false
	}
	wire := make([]map[string]any, 0, len(runs))
	for i := len(runs) - 1; i >= 0; i-- {
		wire = append(wire, runs[i].runWire())
	}
	body, err := json.Marshal(map[string]any{"workflow_runs": wire})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return true
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		g.record("actions runs 304")
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
	return true
}

// actionsJobs answers GET /actions/runs/{id}/attempts/{attempt}/jobs with the
// one job that carries the run's queue wait and execution time.
func (g *fakeGitHub) actionsJobs(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	g.mu.Lock()
	runs := slices.Clone(g.actions)
	g.mu.Unlock()
	for _, run := range runs {
		if run.ID != id {
			continue
		}
		g.json(w, http.StatusOK, map[string]any{"jobs": []map[string]any{run.jobWire()}})
		return
	}
	http.NotFound(w, r)
}

// actionsCalls counts the Actions run-list and per-run job requests the fake
// served, and the run lists it answered 304.
func (g *fakeGitHub) actionsCalls() (lists, jobs, notModified int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.calls {
		switch {
		case c == "GET /repos/org/app/actions/runs":
			lists++
		case strings.HasPrefix(c, "GET /repos/org/app/actions/runs/") && strings.HasSuffix(c, "/jobs"):
			jobs++
		case c == "actions runs 304":
			notModified++
		}
	}
	return lists, jobs, notModified
}

// devopsSHA is the deterministic head SHA of run i of workflow.
func devopsSHA(workflow string, i int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", workflow, i)))
	return hex.EncodeToString(sum[:])[:40]
}

// devopsHistory is the first n completed runs of each named workflow (ci, lint
// and nightly by default), one every two hours ending hours ago. A workflow
// executes 55s slower from run 10 on (a code regression, at a different commit
// for each); nightly executes as before but waits 146s longer for a runner
// from run 10 on (congestion, not a code change).
func devopsHistory(n int, now time.Time, names ...string) []fakeActionsRun {
	if len(names) == 0 {
		names = []string{"ci", "lint", "nightly"}
	}
	base := now.Add(-40 * time.Hour)
	var runs []fakeActionsRun
	for w, name := range names {
		for i := range n {
			run, queue := int64(40_000+1_000*(i%3)), int64(3_000)
			switch {
			case name == "nightly":
				run = 60_000 + 1_000*int64(i%3)
				if i >= 10 {
					queue = 150_000
				}
			case i >= 10:
				run += 55_000
			}
			runs = append(runs, fakeActionsRun{
				ID: int64(1000*(w+1) + i), Workflow: name, SHA: devopsSHA(name, i),
				Created: base.Add(time.Duration(2*i)*time.Hour + time.Duration(w)*time.Minute), QueueMS: queue, RunMS: run,
			})
		}
	}
	return runs
}

// otlpCollector is a loopback OTLP/HTTP metrics collector: it decodes every
// export and keeps the resource attributes and, per metric, the attribute keys
// of its data points.
type otlpCollector struct {
	*httptest.Server

	mu        sync.Mutex
	exports   int
	resources []map[string]string
	metrics   map[string]map[string]bool // metric name -> attribute keys on its points
}

func newOTLPCollector(t testing.TB) *otlpCollector {
	t.Helper()
	c := &otlpCollector{metrics: map[string]map[string]bool{}}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		if r.URL.Path != "/v1/metrics" {
			return // traces and logs: accepted, ignored
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req collectormetrics.ExportMetricsServiceRequest
		if err := proto.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.exports++
		for _, rm := range req.GetResourceMetrics() {
			res := map[string]string{}
			for _, kv := range rm.GetResource().GetAttributes() {
				res[kv.GetKey()] = kv.GetValue().GetStringValue()
			}
			c.resources = append(c.resources, res)
			for _, sm := range rm.GetScopeMetrics() {
				for _, m := range sm.GetMetrics() {
					keys := c.metrics[m.GetName()]
					if keys == nil {
						keys = map[string]bool{}
						c.metrics[m.GetName()] = keys
					}
					for _, attrs := range otlpPointAttributes(m) {
						for _, kv := range attrs {
							keys[kv.GetKey()] = true
						}
					}
				}
			}
		}
	}))
	t.Cleanup(c.Close)
	return c
}

// otlpPointAttributes is the attributes of every data point of m.
func otlpPointAttributes(m *metricspb.Metric) [][]*commonpb.KeyValue {
	var out [][]*commonpb.KeyValue
	for _, p := range m.GetGauge().GetDataPoints() {
		out = append(out, p.GetAttributes())
	}
	for _, p := range m.GetSum().GetDataPoints() {
		out = append(out, p.GetAttributes())
	}
	for _, p := range m.GetHistogram().GetDataPoints() {
		out = append(out, p.GetAttributes())
	}
	return out
}

// snapshot is the metrics received so far.
func (c *otlpCollector) snapshot() (metrics map[string][]string, resources []map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	metrics = map[string][]string{}
	for name, keys := range c.metrics {
		for k := range keys {
			metrics[name] = append(metrics[name], k)
		}
		slices.Sort(metrics[name])
	}
	return metrics, slices.Clone(c.resources)
}

// devopsLifecycle is the committed .agents/lifecycle.toml the hub reads from
// its bare mirror: generous limits, so only change-point detection fires.
// The cache and factory limits make the hub score (and export) those SLOs.
const devopsLifecycle = `[devops]
enabled = true
ci_wall_p50_seconds = 600
ci_wall_p90_seconds = 1200
ci_queue_p90_seconds = 900
min_cache_hit_ratio = 0.5
max_build_wall_p90_seconds = 7200
`

// devopsReport is a lotan.devops.report/v1 body completed now. A workflow with
// no suite is a whole CI run; a suite with tests is Layer 2 test timing.
func devopsReport(runID, workflow, suite string, tests ...devopsTestRow) map[string]any {
	now := time.Now().UTC()
	rep := map[string]any{
		"schema": "lotan.devops.report/v1", "run_id": runID, "attempt": 1, "branch": "main",
		"head_sha": devopsSHA("ingest", 1), "event": "push", "conclusion": "success", "source": "generic",
		"started_at": now.Add(-90 * time.Second).Format(time.RFC3339), "completed_at": now.Format(time.RFC3339),
		"duration_ms": 90_000, "queue_ms": 5_000,
	}
	if workflow != "" {
		rep["workflow"] = workflow
	}
	if suite != "" {
		rep["suite"] = suite
	}
	if len(tests) > 0 {
		rep["tests"] = tests
	}
	return rep
}

type devopsTestRow struct {
	Name       string `json:"name"`
	Package    string `json:"package"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
}

// devopsWakes is the devops wakes of sup, oldest first.
func devopsWakes(sup *hubSupervisorStream) []*hubpb.SupervisorWake {
	var out []*hubpb.SupervisorWake
	for _, w := range sup.snapshot() {
		if w.GetFlow() == "devops" {
			out = append(out, w)
		}
	}
	return out
}

// devopsRegression is one row of GET /devops/regressions.
type devopsRegression struct {
	Kind, Subject, Status, FirstBadSHA, LastGoodSHA string
}

func devopsRegressions(t testing.TB, s *Server) (hasData bool, rows []devopsRegression) {
	t.Helper()
	var out struct {
		HasData     bool               `json:"hasData"`
		Regressions []devopsRegression `json:"regressions"`
	}
	hubGetJSON(t, s, hubRepoPath+"/devops/regressions?status=open", &out)
	return out.HasData, out.Regressions
}

// devopsSummary is the parts of GET /devops/summary a scenario asserts.
type devopsSummary struct {
	HasData bool                    `json:"hasData"`
	Runs    int                     `json:"runs"`
	Wall    struct{ P90Ms float64 } `json:"wall"`
	Run     struct{ P90Ms float64 } `json:"run"`
	Queue   struct{ P90Ms float64 } `json:"queue"`
	Open    int                     `json:"openRegressions"`
}

func devopsSummaryOf(t testing.TB, s *Server) devopsSummary {
	t.Helper()
	var sum devopsSummary
	hubGetJSON(t, s, hubRepoPath+"/devops/summary", &sum)
	return sum
}

// TestITHub14DevOpsVelocityFlowIngestAndMetrics: a lotan-server hosting
// [flows.devops] over a loopback GitHub Actions API, a loopback OTLP/HTTP
// collector and the shared Dolt double refuses to start without a server forge
// (exit 2), then watches three workflows. A healthy history raises no
// regression and no wake. When two workflows slow down at different commits
// and a third waits longer for a runner, the hub reads the committed SLOs from
// its bare mirror, stores each run's queue wait apart from its execution
// time, attributes each code regression to its first bad commit (the queue
// spike to none), and wakes the connected supervisor once per regression: at
// most max_open_beads_per_repo regressions that the supervisor may drain, then
// one more once the next tick has room, and the queue congestion at once as
// needs_human. A restart neither re-imports runs nor repeats a wake. The
// per-repository ingest secret, a symlink rotated mid-run, admits only its own
// ingest route; every other credential and route answers 401 or 403, the
// audit trail keeps the ingest, and the read-only query API stays admin and
// supervisor only. The server exports bounded-cardinality lotan.devops.*
// metrics over OTLP, and keeps serving when the collector is gone.
func runITHub14DevOpsVelocityFlowIngestAndMetrics(t *testing.T, ctx context.Context) {
	e := NewEnv(t)
	e.InstallShim("gh", &GhState{}) // poisoned: the hub must never run gh
	dolt := StartDolt(t)
	repos := forgeHubRepos(e, dolt, e.Origin)

	// The committed SLOs the hub reads from its mirror of origin/main.
	writeFile(t, filepath.Join(e.Repo, ".agents", "lifecycle.toml"), devopsLifecycle, 0o644)
	e.Git("add", ".")
	e.Git("commit", "--quiet", "-m", "chore: declare the devops SLOs")
	e.Git("push", "--quiet", "origin", "main")

	keyPath, pub := writeForgeKey(t, e.Root)
	gh := newFakeGitHub(t, pub, nil)
	now := time.Now().UTC().Truncate(time.Second)
	gh.setActionsRuns(withCacheHits(devopsHistory(10, now)))
	collector := newOTLPCollector(t)

	secrets := filepath.Join(e.Root, "secrets")
	writeFile(t, filepath.Join(secrets, "devops-a"), "itest-devops-a\n", 0o600)
	writeFile(t, filepath.Join(secrets, "devops-b"), "itest-devops-b\n", 0o600)
	ingestSecret := filepath.Join(secrets, "devops-ingest")
	swapSymlink(t, ingestSecret, filepath.Join(secrets, "devops-a"))
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[forge]
app_id = %d
installation_id = %d
private_key_file = %q
api_url = %q
timeout = "10s"

[flows.devops]
enabled = true

[devops]
poll_interval = "5m"
max_open_beads_per_repo = 1
cooldown = "24h"

[devops.ingest.%q]
secret_file = %q
`, forgeAppID, forgeInstallationID, keyPath, gh.URL, hubRepoName, ingestSecret), 0o600)

	// ---- fail closed: no forge, or two ingest secret sources, no start ----
	res := refuseServe(ctx, e, "refuse-devops", "[flows.devops]\nenabled = true\n")
	if res.Code != 2 || !strings.Contains(res.Stderr, "flows.devops") || !strings.Contains(res.Stderr, "forge") {
		t.Errorf("serve with [flows.devops] and no forge: exit %d, stderr %q; want exit 2 naming the missing forge", res.Code, res.Stderr)
	}
	res = refuseServe(ctx, e, "refuse-ingest", fmt.Sprintf("[flows.devops]\nenabled = true\n\n[devops]\ngithub_poll = false\n\n[devops.ingest.%q]\nsecret_file = %q\nsecret_env = \"X\"\n", hubRepoName, ingestSecret))
	if res.Code != 2 || !strings.Contains(res.Stderr, "devops.ingest") {
		t.Errorf("serve with both secret_file and secret_env: exit %d, stderr %q; want exit 2 naming devops.ingest", res.Code, res.Stderr)
	}
	for _, dir := range []string{"refuse-devops", "refuse-ingest"} {
		if _, err := os.Stat(filepath.Join(e.Root, dir, "hub.sqlite")); err == nil {
			t.Errorf("%s opened the hub store before refusing", dir)
		}
	}

	// ---- run 0: no DevOps wiring. The repository registers; the read API is
	// empty and ingest is unconfigured. ----
	unwired := e.StartServer("--strict-worker-auth", "--repos-config", repos)
	waitHubRepo(t, unwired)
	if sum := devopsSummaryOf(t, unwired); sum.HasData || sum.Runs != 0 {
		t.Errorf("an unwired hub's DevOps summary = %+v, want no data", sum)
	}
	if code, out := hubCall(t, unwired, http.MethodPost, hubRepoPath+"/devops/ingest", unwired.Token, devopsReport("r0", "ci", "")); code != http.StatusServiceUnavailable {
		t.Errorf("ingest on a hub without DevOps = %d %s, want 503", code, out)
	}
	unwired.Stop()

	// ---- run 1: a healthy history raises nothing ----
	e.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	s1 := e.StartServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg)
	sup1 := connectHubSupervisor(t, s1, "sup-devops-1")
	WaitFor(t, hubWait, "the healthy history to be stored", func() bool { return devopsSummaryOf(t, s1).Runs == 30 })
	WaitFor(t, hubWait, "the first DevOps tick to save its state", func() bool { return len(hubFlowStateKeys(t, s1, "devops")) > 0 })
	if has, regs := devopsRegressions(t, s1); has || len(regs) != 0 {
		t.Errorf("a healthy history opened regressions %+v", regs)
	}
	if w := devopsWakes(sup1); len(w) != 0 {
		t.Errorf("a healthy history woke the supervisor: %v", w)
	}
	if lists, jobs, _ := gh.actionsCalls(); lists != 1 || jobs != 30 {
		t.Errorf("run 1 made %d run-list and %d job calls, want 1 and 30 (one per run)", lists, jobs)
	}

	// Scoped ingest. Only the repository's own secret, on its own route, opens.
	sse := watchHubSSE(t, s1)
	wrongRepo := "/api/v1/repos/org%2Fnope/devops/ingest"
	ingest := hubRepoPath + "/devops/ingest"
	workerToken := mintWorkerToken(t, s1, "itest-worker", hubRepoName)
	suiteReport := devopsReport("r-suite", "", "tier1", devopsTestRow{"TestA", "p", "pass", 1200}, devopsTestRow{"TestB", "p", "pass", 800})
	rerunReport := devopsReport("r2", "release", "")
	rerunReport["attempt"] = 2
	for _, c := range []struct {
		name, method, path, token string
		body                      any
		want                      int
	}{
		{"its own secret", http.MethodPost, ingest, "itest-devops-a", devopsReport("r1", "release", ""), http.StatusOK},
		{"its own secret, a suite report", http.MethodPost, ingest, "itest-devops-a", suiteReport, http.StatusOK},
		{"the admin token, a rerun", http.MethodPost, ingest, s1.Token, rerunReport, http.StatusOK},
		{"no token", http.MethodPost, ingest, "", devopsReport("r3", "release", ""), http.StatusUnauthorized},
		{"a wrong token", http.MethodPost, ingest, "itest-devops-nope", devopsReport("r3", "release", ""), http.StatusUnauthorized},
		{"another repository", http.MethodPost, wrongRepo, "itest-devops-a", devopsReport("r3", "release", ""), http.StatusUnauthorized},
		{"a worker token", http.MethodPost, ingest, workerToken, devopsReport("r3", "release", ""), http.StatusForbidden},
		{"its own secret on a read route", http.MethodGet, hubRepoPath + "/devops/summary", "itest-devops-a", nil, http.StatusUnauthorized},
		{"its own secret on another route", http.MethodGet, "/api/v1/repos", "itest-devops-a", nil, http.StatusUnauthorized},
		{"an invalid report", http.MethodPost, ingest, "itest-devops-a", map[string]any{"schema": "nope"}, http.StatusBadRequest},
	} {
		if code, out := hubCall(t, s1, c.method, c.path, c.token, c.body); code != c.want {
			t.Errorf("%s %s with %s = %d %s, want %d", c.method, c.path, c.name, code, out, c.want)
		}
	}
	// A rotated mount applies live: the old secret dies, the new one works.
	swapSymlink(t, ingestSecret, filepath.Join(secrets, "devops-b"))
	if code, out := hubCall(t, s1, http.MethodPost, ingest, "itest-devops-a", devopsReport("r4", "release", "")); code != http.StatusUnauthorized {
		t.Errorf("the rotated-away ingest secret = %d %s, want 401", code, out)
	}
	if code, out := hubCall(t, s1, http.MethodPost, ingest, "itest-devops-b", devopsReport("r4", "release", "")); code != http.StatusOK {
		t.Errorf("the rotated ingest secret = %d %s, want 200", code, out)
	}
	rows := hubAuditRows(t, s1, "devops.ingest")
	if n := countPrefix(rows, "ok:"); n != 4 || countPrefix(rows, "failed:") == 0 {
		t.Errorf("devops.ingest audit rows %v, want 4 ok rows and a failed one", rows)
	}
	WaitFor(t, hubWait, "the devops SSE event", func() bool { return sse("devops") })
	if sum := devopsSummaryOf(t, s1); !sum.HasData || sum.Runs != 33 {
		t.Errorf("after ingest the summary is %+v, want 30 polled and 3 ingested runs", sum)
	}
	if has, regs := devopsRegressions(t, s1); has || len(regs) != 0 {
		t.Errorf("ingesting healthy reports opened regressions %+v", regs)
	}
	s1.Stop()

	// ---- run 2: two code regressions and a runner queue spike ----
	gh.setActionsRuns(withCacheHits(devopsHistory(16, now)))
	s2 := e.StartServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg)
	sup2 := connectHubSupervisor(t, s2, "sup-devops-2")
	WaitFor(t, hubWait, "the regressions to be stored", func() bool {
		_, regs := devopsRegressions(t, s2)
		return len(regs) == 3
	})
	_, regs := devopsRegressions(t, s2)
	got := map[string]devopsRegression{}
	for _, r := range regs {
		got[r.Kind+":"+r.Subject] = r
	}
	for _, wf := range []string{"ci", "lint"} {
		r, ok := got["ci_latency:"+wf]
		if !ok || r.FirstBadSHA != devopsSHA(wf, 10) || r.LastGoodSHA != devopsSHA(wf, 9) {
			t.Errorf("regression for %s = %+v (present %v), want ci_latency attributed to run 10 (%s) after run 9 (%s)", wf, r, ok, devopsSHA(wf, 10), devopsSHA(wf, 9))
		}
	}
	if _, ok := got["ci_queue:nightly"]; !ok || len(got) != 3 {
		t.Errorf("open regressions %v, want ci_latency for ci and lint and ci_queue for nightly only", got)
	}
	// Queue wait is split from execution time: nightly's spike is a queue
	// change point and no latency one; the summary's run p90 stays under its
	// queue p90.
	var series struct {
		HasData      bool `json:"hasData"`
		ChangePoints []struct {
			Regression  bool   `json:"regression"`
			FirstBadSHA string `json:"firstBadSha"`
		} `json:"changePoints"`
	}
	hubGetJSON(t, s2, hubRepoPath+"/devops/series?kind=ci_queue&subject=nightly", &series)
	if len(series.ChangePoints) != 1 || !series.ChangePoints[0].Regression || series.ChangePoints[0].FirstBadSHA != devopsSHA("nightly", 10) {
		t.Errorf("nightly queue series change points %+v, want one regression at run 10", series.ChangePoints)
	}
	hubGetJSON(t, s2, hubRepoPath+"/devops/series?kind=ci_latency&subject=nightly", &series)
	if len(series.ChangePoints) != 0 {
		t.Errorf("nightly execution-time series change points %+v, want none: the spike is queue wait", series.ChangePoints)
	}
	if sum := devopsSummaryOf(t, s2); sum.Open != 3 || sum.Queue.P90Ms < 100_000 || sum.Run.P90Ms > 100_000 || sum.Wall.P90Ms < sum.Run.P90Ms+50_000 {
		t.Errorf("summary %+v, want 3 open regressions, a queue p90 over 100s and a run p90 under it", sum)
	}

	// The wakes: the bead cap (1) lets one code regression through; the
	// congested runner is needs_human and bypasses it.
	WaitFor(t, hubWait, "two devops wakes", func() bool { return len(devopsWakes(sup2)) >= 2 })
	var human, drainable []*hubpb.SupervisorWake
	for _, w := range devopsWakes(sup2) {
		if w.GetKind() != "ci-latency-regression" {
			t.Errorf("unexpected devops wake %s: %s", w.GetKind(), w.GetDetailsJson())
		}
		if wakeFacts(t, w)["needs_human"] == true {
			human = append(human, w)
		} else {
			drainable = append(drainable, w)
		}
	}
	if len(human) != 1 || wakeFacts(t, human[0])["series"] != "ci_queue" || wakeFacts(t, human[0])["subject"] != "nightly" {
		t.Errorf("needs_human wakes %v, want one for nightly's queue", human)
	}
	if len(drainable) != 1 {
		t.Fatalf("drainable wakes %v, want exactly one (the open-bead cap is 1)", drainable)
	}
	first := wakeFacts(t, drainable[0])
	subject, _ := first["subject"].(string)
	if first["series"] != "ci_latency" || (subject != "ci" && subject != "lint") || first["first_bad_sha"] != devopsSHA(subject, 10) ||
		first["last_good_sha"] != devopsSHA(subject, 9) || first["open_devops_beads"] != float64(0) || first["max_open_beads"] != float64(1) {
		t.Errorf("drainable wake facts %v, want a ci_latency regression attributed to run 10 of ci or lint under a cap of 1", first)
	}
	if lists, jobs, _ := gh.actionsCalls(); lists != 2 || jobs != 48 {
		t.Errorf("after run 2 the hub made %d run-list and %d job calls, want 2 and 48 (jobs only for the 18 new runs)", lists, jobs)
	}
	s2.Stop() // flushes the OTLP exporter

	metrics, resources := collector.snapshot()
	// All 18 lotan.devops.* metrics, the ingested runs and suite included.
	for _, name := range []string{
		"lotan.devops.ci.run.duration", "lotan.devops.ci.queue.duration", "lotan.devops.ci.runs",
		"lotan.devops.ci.reruns", "lotan.devops.ci.cache_hit_ratio", "lotan.devops.test.suite.duration",
		"lotan.devops.test.flake_rate", "lotan.devops.flake.waste", "lotan.devops.slo.compliance_ratio",
		"lotan.devops.slo.error_budget_remaining", "lotan.devops.slo.target", "lotan.devops.regressions.open",
		"lotan.devops.regressions.detected", "lotan.devops.self_heal.wakes", "lotan.devops.self_heal.open_beads",
		"lotan.devops.factory.ci_merge_wait_p90", "lotan.devops.factory.build_wall_p90", "lotan.devops.factory.retry_waste_ratio",
	} {
		if _, ok := metrics[name]; !ok {
			t.Errorf("the collector never received %s (got %d metrics)", name, len(metrics))
		}
	}
	for _, name := range []string{"lotan.devops.slo.compliance_ratio", "lotan.devops.slo.error_budget_remaining", "lotan.devops.slo.target"} {
		if !slices.Contains(metrics[name], "lotan.devops.slo_kind") {
			t.Errorf("metric %s carries %v, want lotan.devops.slo_kind", name, metrics[name])
		}
	}
	for name, keys := range metrics {
		if !strings.HasPrefix(name, "lotan.devops.") {
			continue
		}
		for _, banned := range []string{"head_sha", "run_id", "pr_number", "bead_id", "test_name"} {
			if slices.Contains(keys, banned) {
				t.Errorf("metric %s carries the high-cardinality attribute %s", name, banned)
			}
		}
	}
	if !slices.ContainsFunc(resources, func(r map[string]string) bool {
		return r["service.name"] == "lotan-server" && r["lotan.component"] == "server"
	}) {
		t.Errorf("collector resources %v, want service.name=lotan-server and lotan.component=server", resources)
	}

	// ---- run 3: restart, the collector gone ----
	e.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	s3 := e.StartServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg)
	sup3 := connectHubSupervisor(t, s3, "sup-devops-3")
	WaitFor(t, hubWait, "the restarted hub to poll again", func() bool {
		lists, _, _ := gh.actionsCalls()
		return lists == 3
	})
	// Regressions survived the restart, no run was imported twice, no job
	// fetched twice, and the one regression that the cap held back last time
	// is woken now; neither of the first two wakes repeats (their cooldown
	// lives in the hub store).
	WaitFor(t, hubWait, "the held-back regression's wake", func() bool { return len(devopsWakes(sup3)) >= 1 })
	if _, regs := devopsRegressions(t, s3); len(regs) != 3 {
		t.Errorf("after the restart the open regressions are %+v, want the same 3", regs)
	}
	if sum := devopsSummaryOf(t, s3); sum.Runs != 33+18 {
		t.Errorf("after the restart the summary counts %d runs, want %d (no run imported twice)", sum.Runs, 33+18)
	}
	if _, jobs, _ := gh.actionsCalls(); jobs != 48 {
		t.Errorf("after the restart the hub made %d job calls in all, want still 48", jobs)
	}
	var held []map[string]any
	for _, w := range devopsWakes(sup3) {
		held = append(held, wakeFacts(t, w))
	}
	if len(held) != 1 || held[0]["needs_human"] == true || held[0]["series"] != "ci_latency" || held[0]["subject"] == subject {
		t.Errorf("wakes after the restart %v, want exactly the other code regression (not %s, not the queue spike again)", held, subject)
	}
	// The read API keeps answering while the exporter fails.
	if code, body := hubCall(t, s3, http.MethodGet, hubRepoPath+"/devops/regressions", s3.Token, nil); code != http.StatusOK {
		t.Errorf("regressions with the OTLP collector down = %d %s, want 200", code, body)
	}
	if strings.Contains(s3.Output(), "panic") {
		t.Errorf("run 3 output:\n%s", s3.Output())
	}
	if out := serverOutputs(unwired, s1, s2, s3); strings.Contains(out, "itest-devops-") {
		t.Errorf("lotan-server output leaked an ingest secret:\n%s", out)
	}
	var ranGh GhState
	e.ReadShimState("gh", &ranGh)
	if len(ranGh.Calls) != 0 {
		t.Errorf("lotan-server ran gh %d times: %v", len(ranGh.Calls), ranGh.Calls)
	}
}

// countPrefix is how many of rows start with prefix.
func countPrefix(rows []string, prefix string) int {
	n := 0
	for _, r := range rows {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

// serverOutputs joins the output of several servers.
func serverOutputs(servers ...*Server) string {
	var b strings.Builder
	for _, s := range servers {
		b.WriteString(s.Output())
	}
	return b.String()
}

// ---- IT-HUB-16 --------------------------------------------------------------

// hubPostRaw POSTs body verbatim (a scanner report need not be one JSON
// value) with token as the bearer.
func hubPostRaw(t testing.TB, s *Server, path, token string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: hubWait}).Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("POST %s: read body: %v", path, err)
	}
	return resp.StatusCode, out
}

// hubSecurityFinding is the part of a GET /security/findings row a scenario
// asserts.
type hubSecurityFinding struct {
	FindingID   string `json:"findingId"`
	Kind        string `json:"kind"`
	Source      string `json:"source"`
	Severity    string `json:"severity"`
	Status      string `json:"status"`
	AdvisoryID  string `json:"advisoryId"`
	PackageName string `json:"packageName"`
	FilePath    string `json:"filePath"`
	LineNumber  int    `json:"lineNumber"`
	SecretType  string `json:"secretType"`
	BeadID      string `json:"beadId"`
	PRNumber    int    `json:"prNumber"`
	RotationID  string `json:"rotationId"`
}

func hubSecurityFindings(t testing.TB, s *Server, query string) []hubSecurityFinding {
	t.Helper()
	var out struct {
		Findings []hubSecurityFinding `json:"findings"`
	}
	hubGetJSON(t, s, hubRepoPath+"/security/findings"+query, &out)
	return out.Findings
}

// hubSecurityRotation is the part of a GET /security/rotations row a scenario
// asserts.
type hubSecurityRotation struct {
	RotationID   string `json:"rotationId"`
	RuleName     string `json:"ruleName"`
	TriggerKind  string `json:"triggerKind"`
	ApprovalID   string `json:"approvalId"`
	Status       string `json:"status"`
	VerifyPassed *bool  `json:"verifyPassed"`
}

func hubSecurityRotations(t testing.TB, s *Server, token string) []hubSecurityRotation {
	t.Helper()
	code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/security/rotations", token, nil)
	var out struct {
		Rotations []hubSecurityRotation `json:"rotations"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
		t.Fatalf("GET security/rotations = %d %s, want 200", code, body)
	}
	return out.Rotations
}

// doltIssuesLabelled is the Dolt double's issues carrying label.
func doltIssuesLabelled(dolt *DoltServer, label string) []DoltIssue {
	var out []DoltIssue
	for _, is := range dolt.Issues() {
		if slices.Contains(is.Labels, label) {
			out = append(out, is)
		}
	}
	return out
}

// TestITHub16SecurityIngestTriageAndRotation: a lotan-server hosting
// [flows.security] over a loopback GitHub (no Advanced Security: its alert
// APIs answer 404), the shared Dolt double, two per-source ingest webhooks
// and a trusted rotation adapter. A relative adapter argv refuses to start
// (exit 2) before the store opens. The gitleaks webhook admits only its own
// secret (no, a wrong or another source's secret answers 401, a worker token
// 403) and the ingest is audited; the leak, whose report carries the raw
// secret, is stored, filed as one P0 needs-human security-secret-leak bead
// kept off the drain list, woken urgently and published over SSE, and the
// raw secret appears in none of the findings API, the bead, the audit trail,
// the wakes or the server output. A govulncheck report fast-tracks the high
// CVE that a green non-major Dependabot PR fixes (merged pinned to its head),
// files one drained P1 security-cve bead for the high CVE with no fix PR and
// nothing for the medium one. The leak's rotation rule is not auto_rotate, so
// it waits on a security-rotate card: a supervisor token can neither rotate
// nor decide it (403); an admin approval runs the adapter and its verify
// command, is audited and leaves the rule in cooldown, so an immediate manual
// rotation is refused 409 and recorded cooldown_blocked. A manual audit of a
// repository with no [security_trigger] records a skipped audit.
func TestITHub16SecurityIngestTriageAndRotation(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-16",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Server-hosted SecurityFlow dual-source ingestion",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#High/Critical CVE correlation with Renovate PRs",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Zero-echo secret-leak containment",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Hybrid server-only credential rotation with approval and cooldown gates",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Periodic opt-in AppSec audits and read-only security HTTP/SSE routes",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Fail-closed server security and rotation configuration",
			"openspec/specs/lotan/testing/spec.md#Security integration journeys and sealed manifests",
		},
	})
	e := NewEnv(t)
	e.InstallShim("gh", &GhState{}) // poisoned: the hub must never run gh
	dolt := StartDolt(t)
	repos := forgeHubRepos(e, dolt, e.Origin)
	// The raw secret is assembled at run time so no scanner flags this file.
	rawSecret := "ghp_" + strings.Repeat("Qw7E", 9)

	yamlSHA := strings.Repeat("e1", 20)
	keyPath, pub := writeForgeKey(t, e.Root)
	gh := newFakeGitHub(t, pub, []forgePR{{
		Number: 11, Title: "chore(deps): bump github.com/example/yaml from 1.4.0 to 1.4.2", Ref: "dependabot/go_modules/github.com/example/yaml-1.4.2",
		SHA: yamlSHA, Author: "dependabot[bot]",
	}})

	secrets := filepath.Join(e.Root, "secrets")
	writeFile(t, filepath.Join(secrets, "gitleaks"), "itest-sec-gitleaks\n", 0o600)
	writeFile(t, filepath.Join(secrets, "govulncheck"), "itest-sec-govulncheck\n", 0o600)
	// The trusted adapter logs each rotation and verification.
	rotateLog := filepath.Join(e.Root, "rotate.log")
	rotateScript, verifyScript := filepath.Join(e.Root, "rotate"), filepath.Join(e.Root, "verify")
	writeFile(t, rotateScript, "#!/bin/sh\nprintf 'rotate %s %s\\n' \"$LOTAN_ROTATION_RULE\" \"$LOTAN_ROTATION_TRIGGER\" >> \"$1\"\n", 0o700)
	writeFile(t, verifyScript, "#!/bin/sh\nprintf 'verify %s\\n' \"$LOTAN_ROTATION_RULE\" >> \"$1\"\n", 0o700)
	securityCfg := func(command string) string {
		return fmt.Sprintf(`[flows.security]
enabled = true

[security]
min_severity = "high"
max_open_beads = 3

[security.ingest.webhooks.gitleaks]
format = "gitleaks"
secret_file = %q

[security.ingest.webhooks.govulncheck]
format = "govulncheck"
secret_file = %q

[security.rotation.adapters.eso]
command = [%q, %q]
verify_command = [%q, %q]
timeout = "10s"

[security.rotation.rules.gh-pat]
backend = "adapter"
adapter = "eso"
auto_rotate = false
rotation_cooldown = "1h"
secret_types = ["github-pat"]
`, filepath.Join(secrets, "gitleaks"), filepath.Join(secrets, "govulncheck"), command, rotateLog, verifyScript, rotateLog)
	}

	// ---- fail closed: a relative adapter argv never opens the store ----
	res := refuseServe(ctx, e, "refuse-security", strings.Replace(securityCfg("rotate"), "max_open_beads = 3\n", "max_open_beads = 3\npoll_github = false\n", 1))
	if res.Code != 2 || !strings.Contains(res.Stderr, "security.rotation.adapters.eso") {
		t.Errorf("serve with a relative rotation adapter argv: exit %d, stderr %q; want exit 2 naming the adapter", res.Code, res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(e.Root, "refuse-security", "hub.sqlite")); err == nil {
		t.Error("the refused hub opened its store")
	}

	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[forge]
app_id = %d
installation_id = %d
private_key_file = %q
api_url = %q
timeout = "10s"

`, forgeAppID, forgeInstallationID, keyPath, gh.URL)+securityCfg(rotateScript), 0o600)
	s := e.StartServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg)
	waitHubRepo(t, s)
	sup := connectHubSupervisor(t, s, "sup-security")
	sse := watchHubSSE(t, s)
	workerToken := mintWorkerToken(t, s, "itest-worker", hubRepoName)
	supToken := mintToken(t, s, "itest-sup", "supervisor", hubRepoName)

	// ---- the gitleaks webhook: per-source auth, then the leak ----
	gitleaksPath := "/api/v1/security/ingest/gitleaks?hub_repo_id=" + url.QueryEscape(hubRepoName)
	leakReport, err := json.Marshal([]map[string]any{{
		"Description": "GitHub Personal Access Token", "RuleID": "github-pat", "File": "deploy/app.env", "StartLine": 3,
		"Commit": strings.Repeat("c0", 20), "Secret": rawSecret, "Match": "TOKEN=" + rawSecret, "Message": "add " + rawSecret,
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, token string
		want        int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"a wrong secret", "itest-sec-nope", http.StatusUnauthorized},
		{"another source's secret", "itest-sec-govulncheck", http.StatusUnauthorized},
		{"a worker token", workerToken, http.StatusForbidden},
	} {
		if code, out := hubPostRaw(t, s, gitleaksPath, c.token, leakReport); code != c.want {
			t.Errorf("gitleaks ingest with %s = %d %s, want %d", c.name, code, out, c.want)
		}
	}
	code, out := hubPostRaw(t, s, gitleaksPath, "itest-sec-gitleaks", leakReport)
	var ingested struct {
		Stored     int      `json:"stored"`
		FindingIDs []string `json:"findingIds"`
	}
	if code != http.StatusOK || json.Unmarshal(out, &ingested) != nil || ingested.Stored != 1 {
		t.Fatalf("gitleaks ingest with its own secret = %d %s, want 200 storing one finding", code, out)
	}
	if rows := hubAuditRows(t, s, "security.ingest"); countPrefix(rows, "ok:") != 1 || countPrefix(rows, "denied:") == 0 {
		t.Errorf("security.ingest audit rows %v, want one ok row and the refusals", rows)
	}
	leaks := hubSecurityFindings(t, s, "?kind=secret_leak")
	if len(leaks) != 1 {
		t.Fatalf("secret_leak findings %+v, want the one ingested", leaks)
	}
	leak := leaks[0]
	leakBeads := doltIssuesLabelled(dolt, "security-secret-leak")
	if len(leakBeads) != 1 {
		t.Fatalf("security-secret-leak beads %+v, want one", leakBeads)
	}
	lb := leakBeads[0]
	if lb.Priority != 0 || !slices.Contains(lb.Labels, "needs-human") || !strings.Contains(lb.Description, "deploy/app.env:3") {
		t.Errorf("the leak bead %+v, want P0 needs-human naming deploy/app.env:3", lb)
	}
	if leak.Source != "gitleaks" || leak.Severity != "critical" || leak.SecretType != "github-pat" || leak.BeadID != lb.ID || leak.RotationID == "" {
		t.Errorf("the leak finding %+v, want a critical github-pat leak from gitleaks linked to bead %s and a rotation", leak, lb.ID)
	}
	if hubDrainEntry(t, s, lb.ID) != nil {
		t.Errorf("the needs-human leak bead %s was admitted to the drain list", lb.ID)
	}
	leakWake := sup.waitKind(t, "security", "security-secret-leak")
	if f := wakeFacts(t, leakWake); f["urgent"] != true || f["bead"] != lb.ID || f["file_path"] != "deploy/app.env" || fmt.Sprint(f["at_risk"]) != "[security]" {
		t.Errorf("the leak wake facts %v, want an urgent wake with security at risk (sev1) naming bead %s and deploy/app.env", f, lb.ID)
	}
	sup.waitKind(t, "security", "security-rotate-approval")
	WaitFor(t, hubWait, "the security SSE event", func() bool { return sse("security") })

	// ---- govulncheck: fast-track, P1 bead, medium stored ----
	vuln := func(id, alias, module, version, fixed, function string) string {
		osv, _ := json.Marshal(map[string]any{"osv": map[string]any{"id": id, "aliases": []string{alias}, "summary": module + " is vulnerable"}})
		frame := map[string]any{"module": module, "version": version}
		if function != "" {
			frame["package"], frame["function"] = module, function
		}
		finding, _ := json.Marshal(map[string]any{"finding": map[string]any{"osv": id, "fixed_version": fixed, "trace": []any{frame}}})
		return string(osv) + "\n" + string(finding) + "\n"
	}
	stream := vuln("GO-2026-0101", "CVE-2026-2101", "github.com/example/yaml", "v1.4.0", "v1.4.2", "Unmarshal") +
		vuln("GO-2026-0102", "CVE-2026-2102", "github.com/example/jwt", "v2.0.0", "v2.0.5", "Parse") +
		vuln("GO-2026-0103", "CVE-2026-2103", "github.com/example/color", "v1.0.0", "v1.0.1", "")
	vulnPath := "/api/v1/security/ingest/govulncheck?hub_repo_id=" + url.QueryEscape(hubRepoName)
	if code, out := hubPostRaw(t, s, vulnPath, "itest-sec-govulncheck", []byte(stream)); code != http.StatusOK {
		t.Fatalf("govulncheck ingest = %d %s, want 200", code, out)
	}
	byPkg := map[string]hubSecurityFinding{}
	for _, f := range hubSecurityFindings(t, s, "?kind=cve") {
		byPkg[f.PackageName] = f
	}
	yaml, jwt, color := byPkg["github.com/example/yaml"], byPkg["github.com/example/jwt"], byPkg["github.com/example/color"]
	if yaml.Severity != "high" || yaml.Status != "pr_linked" || yaml.PRNumber != 11 || yaml.BeadID != "" {
		t.Errorf("the yaml CVE %+v, want high and pr_linked to #11 with no bead", yaml)
	}
	calls, _, merges := gh.snapshot()
	if len(merges) != 1 || merges[0]["number"] != "11" || merges[0]["sha"] != yamlSHA {
		t.Errorf("REST merges %v, want only the fix PR #11 pinned to %s", merges, yamlSHA)
	}
	// Each triage polled the GitHub alert APIs, which answer 404 without
	// Advanced Security; the poll skipped them and triage went on.
	for _, api := range []string{"/dependabot/alerts", "/secret-scanning/alerts"} {
		if !slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, api) }) {
			t.Errorf("GitHub calls %v, want a poll of %s", calls, api)
		}
	}
	cveBeads := doltIssuesLabelled(dolt, "security-cve")
	if len(cveBeads) != 1 || jwt.Severity != "high" || jwt.BeadID != cveBeads[0].ID || cveBeads[0].Priority != 1 || slices.Contains(cveBeads[0].Labels, "needs-human") {
		t.Fatalf("the jwt CVE %+v and security-cve beads %+v, want one P1 bead for it", jwt, cveBeads)
	}
	if hubDrainEntry(t, s, cveBeads[0].ID) == nil {
		t.Errorf("the security-cve bead %s was not admitted to the drain list", cveBeads[0].ID)
	}
	if color.Severity != "medium" || color.Status != "open" || color.BeadID != "" {
		t.Errorf("the color CVE %+v, want a medium finding stored open with no bead", color)
	}

	// ---- rotation: approval-gated, admin only, then cooldown ----
	code, out = hubCall(t, s, http.MethodGet, "/api/v1/approvals?kind=security-rotate", s.Token, nil)
	var cards struct {
		Approvals []struct {
			ApprovalID string `json:"approvalId"`
			TargetRef  string `json:"targetRef"`
			Status     string `json:"status"`
		} `json:"approvals"`
	}
	if code != http.StatusOK || json.Unmarshal(out, &cards) != nil || len(cards.Approvals) != 1 {
		t.Fatalf("security-rotate cards = %d %s, want one", code, out)
	}
	card := cards.Approvals[0]
	if card.TargetRef != "gh-pat" || card.Status != "pending" {
		t.Fatalf("the security-rotate card %+v, want a pending card for gh-pat", card)
	}
	rotate := map[string]any{"rule": "gh-pat"}
	if code, out := hubCall(t, s, http.MethodPost, hubRepoPath+"/security/rotate", supToken, rotate); code != http.StatusForbidden {
		t.Errorf("a supervisor's manual rotation = %d %s, want 403", code, out)
	}
	if code, out := hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+card.ApprovalID+"/decide", supToken, map[string]string{"decision": "approve"}); code != http.StatusForbidden {
		t.Errorf("a supervisor's approval of the security-rotate card = %d %s, want 403", code, out)
	}
	if _, err := os.Stat(rotateLog); err == nil {
		t.Fatal("the adapter ran before an admin approved")
	}
	if rots := hubSecurityRotations(t, s, supToken); len(rots) != 1 || rots[0].Status != "pending_approval" || rots[0].ApprovalID != card.ApprovalID || rots[0].RotationID != leak.RotationID {
		t.Errorf("rotations read by the supervisor %+v, want the leak's pending_approval rotation", rots)
	}
	if code, out := hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+card.ApprovalID+"/decide", s.Token, map[string]string{"decision": "approve", "note": "rotate it"}); code != http.StatusOK {
		t.Fatalf("the admin approval = %d %s, want 200", code, out)
	}
	logBody, err := os.ReadFile(rotateLog)
	if err != nil || string(logBody) != "rotate gh-pat secret_leak\nverify gh-pat\n" {
		t.Errorf("the adapter log %q (%v), want one rotation of gh-pat for the leak and its verification", logBody, err)
	}
	if rots := hubSecurityRotations(t, s, s.Token); len(rots) != 1 || rots[0].Status != "succeeded" || rots[0].VerifyPassed == nil || !*rots[0].VerifyPassed {
		t.Errorf("rotations after the approval %+v, want the one rotation succeeded and verified", rots)
	}
	if rows := hubAuditRows(t, s, "approval.decide"); !slices.Equal(rows, []string{"ok:rotate it"}) {
		t.Errorf("approval.decide audit rows %v, want only the admin's approval", rows)
	}
	if rows := hubAuditRows(t, s, "api.request"); countPrefix(rows, "denied:") < 2 {
		t.Errorf("api.request audit rows %v, want the supervisor's two refusals", rows)
	}
	if code, out := hubCall(t, s, http.MethodPost, hubRepoPath+"/security/rotate", s.Token, rotate); code != http.StatusConflict || !strings.Contains(string(out), "rotation-cooldown") {
		t.Errorf("an immediate manual rotation = %d %s, want 409 rotation-cooldown", code, out)
	}
	if rows := hubAuditRows(t, s, "security.rotate"); countPrefix(rows, "ok:") != 1 || countPrefix(rows, "denied:") != 1 {
		t.Errorf("security.rotate audit rows %v, want the approved rotation and the cooldown refusal", rows)
	}
	statuses := map[string]int{}
	for _, r := range hubSecurityRotations(t, s, s.Token) {
		statuses[r.Status]++
	}
	if statuses["succeeded"] != 1 || statuses["cooldown_blocked"] != 1 {
		t.Errorf("rotation statuses %v, want one succeeded and one cooldown_blocked", statuses)
	}
	if logBody, _ := os.ReadFile(rotateLog); strings.Count(string(logBody), "rotate ") != 1 {
		t.Errorf("the adapter log %q, want exactly one rotation", logBody)
	}

	// ---- the read API and a manual audit ----
	var summary struct {
		OpenTotal  int            `json:"openTotal"`
		BySeverity map[string]int `json:"bySeverity"`
		ByKind     map[string]int `json:"byKind"`
	}
	hubGetJSON(t, s, hubRepoPath+"/security/summary", &summary)
	if summary.ByKind["cve"] != 3 || summary.BySeverity["medium"] != 1 {
		t.Errorf("security summary %+v, want 3 active CVEs, one of them medium", summary)
	}
	code, out = hubCall(t, s, http.MethodGet, hubRepoPath+"/security/findings/"+url.PathEscape(leak.FindingID), supToken, nil)
	if code != http.StatusOK || !strings.Contains(string(out), "deploy/app.env") {
		t.Errorf("GET the leak finding as the supervisor = %d %s, want 200", code, out)
	}
	code, out = hubCall(t, s, http.MethodPost, hubRepoPath+"/security/audit", supToken, nil)
	var audit struct {
		Status      string `json:"status"`
		TriggerKind string `json:"triggerKind"`
		BeadID      string `json:"beadId"`
	}
	if code != http.StatusOK || json.Unmarshal(out, &audit) != nil || audit.Status != "skipped" || audit.TriggerKind != "manual" || audit.BeadID != "" {
		t.Errorf("a manual audit without [security_trigger] = %d %s, want 200 recording a skipped audit and no bead", code, out)
	}
	if n := len(doltIssuesLabelled(dolt, "security-audit")); n != 0 {
		t.Errorf("the skipped audit filed %d security-audit beads, want none", n)
	}

	// ---- zero echo, everywhere ----
	_, auditAll := hubCall(t, s, http.MethodGet, "/api/v1/audit", s.Token, nil)
	_, findingsAll := hubCall(t, s, http.MethodGet, hubRepoPath+"/security/findings", s.Token, nil)
	_, leakDetail := hubCall(t, s, http.MethodGet, hubRepoPath+"/security/findings/"+url.PathEscape(leak.FindingID), s.Token, nil)
	haystacks := map[string]string{"the audit trail": string(auditAll), "the findings API": string(findingsAll), "the leak detail": string(leakDetail), "the server output": s.Output()}
	for _, is := range dolt.Issues() {
		haystacks["bead "+is.ID] = is.Title + "\n" + is.Description + "\n" + strings.Join(is.Labels, ",")
	}
	for _, w := range sup.snapshot() {
		haystacks["wake "+w.GetKind()] = w.GetDetailsJson()
	}
	for where, text := range haystacks {
		if strings.Contains(text, rawSecret) {
			t.Errorf("%s holds the raw secret", where)
		}
	}
	if strings.Contains(s.Output(), "itest-sec-") {
		t.Errorf("lotan-server output leaked an ingest secret:\n%s", s.Output())
	}
	var ranGh GhState
	e.ReadShimState("gh", &ranGh)
	if len(ranGh.Calls) != 0 {
		t.Errorf("lotan-server ran gh %d times: %v", len(ranGh.Calls), ranGh.Calls)
	}
}

// ---- IT-HUB-19 --------------------------------------------------------------

type itVaultMintedToken struct {
	token    string
	accessor string
	policies []string
}

type itVaultKVEntry struct {
	version int
	data    map[string]any
}

// fakeVaultIT is a loopback Vault HTTP server for IT-HUB-19 supporting health,
// broker token lookup/renew, ephemeral child token create/revoke, KV-v2
// metadata/data with CAS, ACL policy reads, and auth role reads.
type fakeVaultIT struct {
	*httptest.Server
	brokerToken string

	mu           sync.Mutex
	minted       []itVaultMintedToken
	revoked      map[string]bool
	opTokensUsed []string
	kv           map[string]*itVaultKVEntry
	aclPolicies  map[string]string
	authRoles    map[string]map[string]any
	denyPaths    map[string]bool
	secrets      []string
}

func newFakeVaultIT(t *testing.T, brokerToken string) *fakeVaultIT {
	t.Helper()
	v := &fakeVaultIT{
		brokerToken: brokerToken,
		revoked:     map[string]bool{},
		kv:          map[string]*itVaultKVEntry{},
		aclPolicies: map[string]string{},
		authRoles:   map[string]map[string]any{},
		denyPaths:   map[string]bool{},
	}
	v.Server = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.Close)
	return v
}

func (v *fakeVaultIT) setDenyPath(urlPath string, deny bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !deny {
		delete(v.denyPaths, urlPath)
		return
	}
	v.denyPaths[urlPath] = true
}

func (v *fakeVaultIT) setPolicy(name, hcl string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if hcl == "" {
		delete(v.aclPolicies, name)
		return
	}
	v.aclPolicies[name] = hcl
}

func (v *fakeVaultIT) setAuthRole(authMount, role string, policies []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	key := authMount + "/" + role
	if policies == nil {
		delete(v.authRoles, key)
		return
	}
	v.authRoles[key] = map[string]any{"token_policies": policies}
}

func (v *fakeVaultIT) seedKV(coord string, data map[string]any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	copied := make(map[string]any, len(data))
	for k, val := range data {
		copied[k] = val
		if s, ok := val.(string); ok && len(s) >= 8 {
			v.secrets = append(v.secrets, s)
		}
	}
	v.kv[coord] = &itVaultKVEntry{version: 1, data: copied}
}

func (v *fakeVaultIT) readKV(coord string) (int, map[string]any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.kv[coord]
	if !ok {
		return 0, nil
	}
	out := make(map[string]any, len(e.data))
	for k, val := range e.data {
		out[k] = val
	}
	return e.version, out
}

func (v *fakeVaultIT) secretValues() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := slices.Clone(v.secrets)
	out = append(out, v.brokerToken)
	for _, m := range v.minted {
		out = append(out, m.token)
	}
	return out
}

func (v *fakeVaultIT) ephemeralStats() (minted []itVaultMintedToken, revoked map[string]bool, opTokensUsed []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	minted = slices.Clone(v.minted)
	revoked = make(map[string]bool, len(v.revoked))
	for k, val := range v.revoked {
		revoked[k] = val
	}
	opTokensUsed = slices.Clone(v.opTokensUsed)
	return minted, revoked, opTokensUsed
}

func (v *fakeVaultIT) authorizedLocked(tok string) bool {
	if tok == v.brokerToken {
		return true
	}
	for _, m := range v.minted {
		if m.token == tok && !v.revoked[m.accessor] {
			return true
		}
	}
	return false
}

func (v *fakeVaultIT) serve(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if r.URL.Path == "/v1/sys/health" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"initialized":true,"sealed":false,"version":"1.18.0"}`)
		return
	}

	tok := r.Header.Get("X-Vault-Token")
	if !v.authorizedLocked(tok) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"errors":["permission denied"]}`)
		return
	}

	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}

	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/auth/token/lookup-self":
		_, _ = io.WriteString(w, `{"data":{"renewable":true,"ttl":3600,"policies":["lotan-broker"]}}`)
		return
	case "/v1/auth/token/renew-self":
		_, _ = io.WriteString(w, `{"auth":{"lease_duration":3600,"renewable":true}}`)
		return
	case "/v1/auth/token/create":
		if tok != v.brokerToken {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"errors":["permission denied"]}`)
			return
		}
		var pols []string
		if rawPols, ok := body["policies"].([]any); ok {
			for _, p := range rawPols {
				if s, ok := p.(string); ok {
					pols = append(pols, s)
				}
			}
		}
		n := len(v.minted) + 1
		m := itVaultMintedToken{
			token:    fmt.Sprintf("hvs.itest-ephemeral-%d", n),
			accessor: fmt.Sprintf("acc-itest-%d", n),
			policies: pols,
		}
		v.minted = append(v.minted, m)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"auth": map[string]any{
				"client_token":   m.token,
				"accessor":       m.accessor,
				"lease_duration": 60,
				"renewable":      false,
			},
		})
		return
	case "/v1/auth/token/revoke-accessor":
		acc, _ := body["accessor"].(string)
		for _, m := range v.minted {
			if m.accessor == acc {
				v.revoked[acc] = true
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"errors":["invalid accessor"]}`)
		return
	}

	v.opTokensUsed = append(v.opTokensUsed, tok)
	if v.denyPaths[r.URL.Path] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"errors":["permission denied"]}`)
		return
	}

	if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/sys/internal/ui/mounts/"); ok && r.Method == http.MethodGet {
		mount := rest
		if m, _, cut := strings.Cut(rest, "/metadata/"); cut {
			mount = m
		} else if m, _, cut := strings.Cut(rest, "/data/"); cut {
			mount = m
		} else if m, _, cut := strings.Cut(rest, "/"); cut {
			mount = m
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"path":    mount + "/",
				"type":    "kv",
				"options": map[string]string{"version": "2"},
			},
		})
		return
	}

	if polName, ok := strings.CutPrefix(r.URL.Path, "/v1/sys/policies/acl/"); ok && r.Method == http.MethodGet {
		raw, exists := v.aclPolicies[polName]
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"name": polName, "policy": raw},
		})
		return
	}

	if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/auth/"); ok && r.Method == http.MethodGet {
		if authMount, role, ok := strings.Cut(rest, "/role/"); ok {
			roleData, exists := v.authRoles[authMount+"/"+role]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": roleData})
			return
		}
	}

	if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/"); ok {
		if mount, secretPath, ok := strings.Cut(rest, "/metadata/"); ok && r.Method == http.MethodGet {
			sec, exists := v.kv[mount+"/"+secretPath]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"current_version": sec.version,
					"versions": map[string]any{
						strconv.Itoa(sec.version): map[string]any{"destroyed": false, "deletion_time": ""},
					},
				},
			})
			return
		}
		if mount, secretPath, ok := strings.Cut(rest, "/data/"); ok {
			coord := mount + "/" + secretPath
			switch r.Method {
			case http.MethodGet:
				sec, exists := v.kv[coord]
				if !exists {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data":     sec.data,
						"metadata": map[string]any{"version": sec.version, "destroyed": false, "deletion_time": ""},
					},
				})
				return
			case http.MethodPost:
				curVer := 0
				if sec, exists := v.kv[coord]; exists {
					curVer = sec.version
				}
				if opts, ok := body["options"].(map[string]any); ok {
					if casRaw, ok := opts["cas"].(float64); ok && int(casRaw) != curVer {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"errors":["check-and-set parameter did not match the current version"]}`)
						return
					}
				}
				dataIn, _ := body["data"].(map[string]any)
				copied := make(map[string]any, len(dataIn))
				for k, val := range dataIn {
					copied[k] = val
					if s, ok := val.(string); ok && len(s) >= 8 {
						// Do not flag SSH public keys as secret values.
						if !strings.HasPrefix(s, "ssh-ed25519 ") {
							v.secrets = append(v.secrets, s)
						}
					}
				}
				newVer := curVer + 1
				v.kv[coord] = &itVaultKVEntry{version: newVer, data: copied}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"version": newVer}})
				return
			}
		}
	}

	w.WriteHeader(http.StatusNotFound)
}

// hubVaultAgent writes its LOTAN_HUB_LEASE and run directory into dir and holds
// its pane until finish-1 appears, so the scenario can exercise real run-dir
// Vault probe IPC against a live worker lease.
func hubVaultAgent(e *Env, dir, bead string) string {
	e.t.Helper()
	path := filepath.Join(dir, "pi")
	writeFile(e.t, path, fmt.Sprintf(`#!/bin/sh
dir=%s
printf '%%s' "$LOTAN_HUB_LEASE" > "$dir/lease.tmp" && mv "$dir/lease.tmp" "$dir/lease"
printf '%%s' "$(dirname "$LOTAN_JOURNAL")" > "$dir/rundir.tmp" && mv "$dir/rundir.tmp" "$dir/rundir"
echo "start" >> "$dir/starts"
while [ ! -e "$dir/finish-1" ]; do sleep 0.05; done
bd close %s
`, shellQuote(dir), shellQuote(bead)), 0o755)
	return path
}

// TestITHub19VaultPreflightSeedingAndWorkerProbe exercises the end-to-end
// hub-mediated Vault pre-flight, mechanical seeding, deploy pre-flight, and
// lease-bound worker probe IPC seams across compiled lotan-server, compiled
// lotan CLI, SQLite hubstore, and a loopback fake Vault HTTP server.
func TestITHub19VaultPreflightSeedingAndWorkerProbe(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-19",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Server-mediated Vault diagnostics and ephemeral policy tokens",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Immutable server-generated mechanical secret seeding with CAS",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Fail-closed `hubdeploy` Vault pre-flight before adapter execution",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Lease-bound worker gRPC Vault probe on `HubService.Connect`",
			"openspec/specs/lotan/cli/supervisor/spec.md#Server-backed `lotan supervisor vault status|probe|seed` and deploy pre-flight flags",
			"openspec/specs/lotan/cli/supervisor/spec.md#Worker-scoped read-only `lotan vault probe` CLI command",
			"openspec/specs/lotan/worker/isolation/spec.md#Lease-bound run-directory Vault probe IPC for sandboxed worker panes",
		},
	})

	e := NewEnv(t)
	brokerToken := "hvs.itest-broker-" + strings.Repeat("B7", 12)
	fv := newFakeVaultIT(t, brokerToken)
	brokerTokenFile := filepath.Join(e.Root, "vault-broker.token")
	writeFile(t, brokerTokenFile, brokerToken+"\n", 0o600)

	deployLog := filepath.Join(e.Root, "deploy.log")
	deployScript := filepath.Join(e.Root, "deploy-adapter")
	writeFile(t, deployScript, "#!/bin/sh\nprintf 'deployed\\n' >> \"$1\"\n", 0o700)
	deployRuns := func() int {
		out, _ := os.ReadFile(deployLog)
		return strings.Count(string(out), "deployed\n")
	}

	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`[vault]
address = %q
token_file = %q
probe_policy = "lotan-vault-probe"
seed_policy = "lotan-vault-seed"
probe_ttl = "30s"
seed_ttl = "30s"
default_mount = "kv"
default_auth_mount = "kubernetes"

[vault.secrets."app-ssh"]
repos = ["org/app"]
source = "mechanical"
mount = "kv"
path = "app/rffmpeg-ssh"
reader_auth_role = "vso-app"
reader_auth_mount = "kubernetes"
generator = "ssh-ed25519"
comment = "lotan-itest-ssh"
required_keys = ["private_key", "public_key"]

[vault.secrets."app-multi"]
repos = ["org/app"]
source = "mechanical"
mount = "kv"
path = "app/multi"
[vault.secrets."app-multi".keys.existing_key]
generator = "random"
encoding = "hex"
length = 32
[vault.secrets."app-multi".keys.missing_key]
generator = "uuid"

[vault.secrets."app-human"]
repos = ["org/app"]
source = "human"
mount = "kv"
path = "app/human-api"
required_keys = ["api_key"]

[vault.secrets."deploy-mech"]
repos = ["org/app"]
source = "mechanical"
mount = "kv"
path = "app/deploy-token"
reader_auth_role = "vso-deploy-role"
reader_auth_mount = "kubernetes"
reader_policy = "VSO-Deploy"
generator = "random"
encoding = "hex"
length = 32
required_keys = ["value"]

[repos."org/app".vault]
default_mount = "kv"
default_auth_mount = "kubernetes"
probe_prefixes = ["kv/app/"]
seed_prefixes = ["kv/app/"]

[deploy]
default_adapter = "marker-strict"

[deploy.adapters.marker-strict]
command = [%q, %q]
timeout = "30s"
require_approval = false

[[deploy.adapters.marker-strict.preflight_vault]]
secret_id = "deploy-mech"
check_keys = true
auto_seed_mechanical = false

[deploy.adapters.marker-autoseed]
command = [%q, %q]
timeout = "30s"
require_approval = false

[[deploy.adapters.marker-autoseed.preflight_vault]]
secret_id = "deploy-mech"
check_keys = true
auto_seed_mechanical = true
`, fv.URL, brokerTokenFile, deployScript, deployLog, deployScript, deployLog), 0o600)

	p := 1
	dolt := StartDolt(t, DoltIssue{ID: hubRun, Title: "vault probe worker bead", Priority: 1})
	e.InstallShim("bd", &BdState{Actor: "itest", EnforceActor: true, Beads: []BdBead{{Record: beads.Record{
		ID: hubRun, Title: "vault probe worker bead", Status: beads.StatusInProgress, IssueType: "task", Priority: &p,
	}, Assignee: "lotan-hub"}}})
	repos := forgeHubRepos(e, dolt, e.Origin)
	mainSHA := e.Git("--git-dir", e.Origin, "rev-parse", "main")

	s := e.StartServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg, "--dispatch-interval", "100ms")
	waitHubRepo(t, s)

	supToken := mintToken(t, s, "sup-vault", "supervisor", hubRepoName)
	supTokenFile := filepath.Join(e.Root, "sup-vault.token")
	writeFile(t, supTokenFile, supToken+"\n", 0o600)

	workerToken := mintWorkerToken(t, s, "w-vault", hubRepoName)
	workerTokenFile := filepath.Join(e.Root, "worker-vault.token")
	writeFile(t, workerTokenFile, workerToken+"\n", 0o600)

	agentDir := filepath.Join(e.Root, "agent")
	hubLoop{
		e:             e,
		Address:       s.Addr,
		TokenFile:     workerTokenFile,
		Worker:        true,
		Dolt:          dolt,
		MaxPanes:      1,
		WorkerCommand: []string{hubVaultAgent(e, agentDir, hubRun)},
	}.configure()
	installLifecycle(e)

	// Collect CLI/HTTP outputs for the end-to-end zero-echo check.
	outputs := map[string]string{}

	// (a) Supervisor vault status|probe|seed, verdicts, ephemeral tokens, CAS, add-missing-keys, human 403, zero echo.
	t.Run("supervisor_vault_status_probe_seed", func(t *testing.T) {
		e.Setenv("LOTAN_SUPERVISOR_RUNTIME", "1")
		e.Setenv("LOTAN_HUB_SUPERVISOR_TOKEN_FILE", supTokenFile)
		defer func() {
			e.Setenv("LOTAN_SUPERVISOR_RUNTIME", "")
			e.Setenv("LOTAN_HUB_SUPERVISOR_TOKEN_FILE", "")
		}()

		// 1. status
		res := e.Lotan(ctx, "supervisor", "vault", "status", "--hub-repo", hubRepoName, "--json")
		if res.Code != 0 {
			t.Fatalf("supervisor vault status exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
		outputs["vault-status"] = res.Stdout
		var st struct {
			Reachable     bool     `json:"reachable"`
			Initialized   bool     `json:"initialized"`
			Sealed        bool     `json:"sealed"`
			TokenValid    bool     `json:"tokenValid"`
			ProbePrefixes []string `json:"probePrefixes"`
			SeedPrefixes  []string `json:"seedPrefixes"`
		}
		decodeJSON(t, "supervisor vault status", res.Stdout, &st)
		if !st.Reachable || !st.Initialized || st.Sealed || !st.TokenValid {
			t.Errorf("vault status = %+v, want reachable/initialized/unsealed/tokenValid", st)
		}
		if !slices.Contains(st.ProbePrefixes, "kv/app/") || !slices.Contains(st.SeedPrefixes, "kv/app/") {
			t.Errorf("vault status prefixes = probe:%v seed:%v, want kv/app/", st.ProbePrefixes, st.SeedPrefixes)
		}

		type probeView struct {
			Verdict       string   `json:"verdict"`
			SecretExists  bool     `json:"secretExists"`
			Keys          []string `json:"keys"`
			MissingKeys   []string `json:"missingKeys"`
			ReaderChecked bool     `json:"readerChecked"`
			ReaderAllowed bool     `json:"readerAllowed"`
		}
		probeCLI := func(name string, args ...string) probeView {
			t.Helper()
			r := e.Lotan(ctx, append([]string{"supervisor", "vault", "probe", "--hub-repo", hubRepoName, "--json"}, args...)...)
			if r.Code != 0 {
				t.Fatalf("supervisor vault probe (%s) exit %d\nstdout: %s\nstderr: %s", name, r.Code, r.Stdout, r.Stderr)
			}
			outputs["probe-"+name] = r.Stdout
			var v probeView
			decodeJSON(t, "probe "+name, r.Stdout, &v)
			return v
		}

		// 2. reader-missing (auth role vso-app not created yet)
		if v := probeCLI("reader-missing", "--secret-id", "app-ssh", "--check-keys"); v.Verdict != "reader-missing" {
			t.Errorf("probe without reader auth role = %+v, want verdict reader-missing", v)
		}

		// 3. policy-denied (auth role points to policy that omits read on kv/data/app/rffmpeg-ssh)
		fv.setAuthRole("kubernetes", "vso-app", []string{"vso-app-pol"})
		fv.setPolicy("vso-app-pol", `path "kv/data/other/*" { capabilities = ["read"] }`)
		if v := probeCLI("policy-denied", "--secret-id", "app-ssh", "--check-keys"); v.Verdict != "policy-denied" {
			t.Errorf("probe with denying policy = %+v, want verdict policy-denied", v)
		}

		// 4. missing (policy allows read, but secret has not been seeded yet)
		fv.setPolicy("vso-app-pol", `path "kv/data/app/rffmpeg-ssh" { capabilities = ["read"] }`)
		if v := probeCLI("missing", "--secret-id", "app-ssh", "--check-keys"); v.Verdict != "missing" || v.SecretExists {
			t.Errorf("probe before seed = %+v, want verdict missing, secretExists=false", v)
		}

		// 5. seed create-only (201) -> returns publicKey + SHA256 fingerprint, zero private key
		seedRes := e.Lotan(ctx, "supervisor", "vault", "seed", "--hub-repo", hubRepoName, "--secret-id", "app-ssh", "--json")
		if seedRes.Code != 0 {
			t.Fatalf("supervisor vault seed app-ssh exit %d\nstdout: %s\nstderr: %s", seedRes.Code, seedRes.Stdout, seedRes.Stderr)
		}
		outputs["seed-ssh"] = seedRes.Stdout
		var seeded struct {
			Version     int    `json:"version"`
			Mode        string `json:"mode"`
			PublicKey   string `json:"publicKey"`
			Fingerprint string `json:"fingerprint"`
		}
		decodeJSON(t, "seed app-ssh", seedRes.Stdout, &seeded)
		if seeded.Version != 1 || !strings.HasPrefix(seeded.PublicKey, "ssh-ed25519 ") || !strings.HasPrefix(seeded.Fingerprint, "SHA256:") {
			t.Errorf("seed app-ssh = %+v, want version=1, ssh-ed25519 publicKey, SHA256 fingerprint", seeded)
		}

		// 6. second create-only seed -> 409 already-exists
		code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/vault/seed", supToken, map[string]any{"secretId": "app-ssh"})
		outputs["seed-ssh-conflict"] = string(body)
		if code != http.StatusConflict || !strings.Contains(string(body), "already-exists") {
			t.Errorf("second create-only seed = %d %s, want 409 already-exists", code, body)
		}

		// 7. present (secret + required keys + reader ACL all satisfied)
		v := probeCLI("present", "--secret-id", "app-ssh", "--check-keys")
		if v.Verdict != "present" || !v.SecretExists || !slices.Equal(v.Keys, []string{"private_key", "public_key"}) {
			t.Errorf("probe after seed = %+v, want present with keys [private_key public_key]", v)
		}

		// 7b. request-level mixed-case readerPolicy matches Vault's lowercased role policy and ACL
		code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/vault/probe", supToken, map[string]any{
			"secretId":     "app-ssh",
			"checkKeys":    true,
			"readerPolicy": "VSO-App-Pol",
		})
		outputs["probe-mixed-case-reader-policy"] = string(body)
		if code != http.StatusOK {
			t.Errorf("probe with mixed-case readerPolicy = %d %s, want 200", code, body)
		} else {
			var mv probeView
			decodeJSON(t, "probe mixed-case readerPolicy", string(body), &mv)
			if mv.Verdict != "present" || !mv.SecretExists || !mv.ReaderChecked || !mv.ReaderAllowed {
				t.Errorf("probe with mixed-case readerPolicy = %+v, want verdict=present secretExists=true readerChecked=true readerAllowed=true", mv)
			}
		}

		// 8. opt-in add-missing-keys preserves existing key and adds only missing key
		origVal := "preserve-existing-" + strings.Repeat("Z9", 8)
		fv.seedKV("kv/app/multi", map[string]any{"existing_key": origVal})
		addRes := e.Lotan(ctx, "supervisor", "vault", "seed", "--hub-repo", hubRepoName, "--secret-id", "app-multi", "--mode", "add-missing-keys", "--json")
		if addRes.Code != 0 {
			t.Fatalf("seed app-multi add-missing-keys exit %d\nstdout: %s\nstderr: %s", addRes.Code, addRes.Stdout, addRes.Stderr)
		}
		outputs["seed-multi"] = addRes.Stdout
		ver, kvData := fv.readKV("kv/app/multi")
		if ver != 2 || kvData["existing_key"] != origVal || kvData["missing_key"] == "" {
			t.Errorf("kv/app/multi after add-missing-keys = ver=%d data=%v, want ver=2 preserving existing_key and adding missing_key", ver, kvData)
		}

		// 9. source="human" refused 403 even under seed_prefixes = ["kv/app/"]
		code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/vault/seed", supToken, map[string]any{"secretId": "app-human"})
		outputs["seed-human-denied"] = string(body)
		if code != http.StatusForbidden || !strings.Contains(string(body), "human-secret-denied") {
			t.Errorf("seed human secret = %d %s, want 403 human-secret-denied", code, body)
		}
		if ver, _ := fv.readKV("kv/app/human-api"); ver != 0 {
			t.Errorf("human secret was written to Vault (version %d), want 0", ver)
		}

		// 9b. Vault 403 during seeding maps to 403 policy-denied (not 502 vault-error) with zero writes.
		fv.setDenyPath("/v1/kv/data/app/policy-denied-seed", true)
		code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/vault/seed", supToken, map[string]any{
			"mount":     "kv",
			"path":      "app/policy-denied-seed",
			"generator": "uuid",
		})
		outputs["seed-vault-policy-denied"] = string(body)
		if code != http.StatusForbidden || !strings.Contains(string(body), "policy-denied") {
			t.Errorf("seed with Vault 403 = %d %s, want 403 policy-denied", code, body)
		}
		if ver, _ := fv.readKV("kv/app/policy-denied-seed"); ver != 0 {
			t.Errorf("policy-denied seed wrote to Vault (version %d), want 0", ver)
		}
		fv.setDenyPath("/v1/kv/data/app/policy-denied-seed", false)

		// 10. ephemeral probe_policy and seed_policy tokens minted, used, and revoked
		minted, revoked, opTokens := fv.ephemeralStats()
		var sawProbePol, sawSeedPol bool
		for _, m := range minted {
			if slices.Contains(m.policies, "lotan-vault-probe") {
				sawProbePol = true
			}
			if slices.Contains(m.policies, "lotan-vault-seed") {
				sawSeedPol = true
			}
			if !revoked[m.accessor] {
				t.Errorf("ephemeral token %s (%v) was not revoked", m.accessor, m.policies)
			}
		}
		if !sawProbePol || !sawSeedPol {
			t.Errorf("ephemeral minted policies: probe=%t seed=%t, want both true (%+v)", sawProbePol, sawSeedPol, minted)
		}
		for _, tok := range opTokens {
			if tok == brokerToken {
				t.Errorf("Vault operation used broker token instead of ephemeral child token")
			}
		}
	})

	// (b) Deploy pre-flight: fail-closed 409 vault-preflight-failed with zero adapter runs,
	// then opt-in auto_seed_mechanical=true seeding and adapter execution 200.
	t.Run("deploy_preflight_fail_closed_and_auto_seed", func(t *testing.T) {
		e.Setenv("LOTAN_SUPERVISOR_RUNTIME", "1")
		e.Setenv("LOTAN_HUB_SUPERVISOR_TOKEN_FILE", supTokenFile)
		defer func() {
			e.Setenv("LOTAN_SUPERVISOR_RUNTIME", "")
			e.Setenv("LOTAN_HUB_SUPERVISOR_TOKEN_FILE", "")
		}()

		// 1. Auth role binds lowercased "vso-deploy" matching config reader_policy="VSO-Deploy",
		//    but ACL policy is missing -> 409 vault-preflight-failed (reader-missing), zero adapter runs.
		fv.setAuthRole("kubernetes", "vso-deploy-role", []string{"vso-deploy"})
		code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/deploy", supToken, map[string]any{
			"adapter":   "marker-strict",
			"deploySha": mainSHA,
		})
		outputs["deploy-reader-missing"] = string(body)
		if code != http.StatusConflict || !strings.Contains(string(body), "vault-preflight-failed") || !strings.Contains(string(body), "reader-missing") {
			t.Errorf("deploy with reader-missing = %d %s, want 409 vault-preflight-failed (reader-missing)", code, body)
		}
		if deployRuns() != 0 {
			t.Fatalf("deploy adapter executed %d times after reader-missing pre-flight, want 0", deployRuns())
		}

		// 2. Reader policy denies read -> 409 vault-preflight-failed (policy-denied), zero adapter runs.
		fv.setPolicy("vso-deploy", `path "kv/data/other/*" { capabilities = ["read"] }`)
		code, body = hubCall(t, s, http.MethodPost, hubRepoPath+"/deploy", supToken, map[string]any{
			"adapter":   "marker-strict",
			"deploySha": mainSHA,
		})
		outputs["deploy-policy-denied"] = string(body)
		if code != http.StatusConflict || !strings.Contains(string(body), "vault-preflight-failed") || !strings.Contains(string(body), "policy-denied") {
			t.Errorf("deploy with policy-denied = %d %s, want 409 vault-preflight-failed (policy-denied)", code, body)
		}
		if deployRuns() != 0 {
			t.Fatalf("deploy adapter executed %d times after policy-denied pre-flight, want 0", deployRuns())
		}

		// 3. Policy allows read, secret is missing, auto_seed_mechanical=false -> CLI fails closed, zero adapter runs.
		fv.setPolicy("vso-deploy", `path "kv/data/app/deploy-token" { capabilities = ["read"] }`)
		res := e.Lotan(ctx, "supervisor", "deploy", "run", "--hub-repo", hubRepoName, "--adapter", "marker-strict", "--deploy-sha", mainSHA, "--json")
		outputs["deploy-strict-missing"] = res.Stdout + "\n" + res.Stderr
		if res.Code == 0 || !strings.Contains(res.Stderr+res.Stdout, "vault-preflight-failed") {
			t.Errorf("supervisor deploy run (auto_seed=false) = exit %d stdout=%s stderr=%s, want non-zero vault-preflight-failed", res.Code, res.Stdout, res.Stderr)
		}
		if deployRuns() != 0 {
			t.Fatalf("deploy adapter executed %d times after missing pre-flight, want 0", deployRuns())
		}

		// 4. Opt-in auto_seed_mechanical=true -> seeds deploy-mech, verifies present, runs adapter (200).
		res = e.Lotan(ctx, "supervisor", "deploy", "run", "--hub-repo", hubRepoName, "--adapter", "marker-autoseed", "--deploy-sha", mainSHA, "--json")
		outputs["deploy-autoseed-ok"] = res.Stdout
		if res.Code != 0 {
			t.Fatalf("supervisor deploy run (auto_seed=true) exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
		if deployRuns() != 1 {
			t.Errorf("deploy adapter ran %d times after auto_seed_mechanical=true, want 1", deployRuns())
		}
		if ver, data := fv.readKV("kv/app/deploy-token"); ver != 1 || data["value"] == "" {
			t.Errorf("kv/app/deploy-token after auto-seed = ver=%d data=%v, want ver=1 with value", ver, data)
		}
	})

	// (c) Worker `lotan vault probe` over real worker-mode Connect stream + run-dir IPC:
	// succeeds for a live lease with zero secret values, refuses a forged lease, and
	// stops relaying probes once a lease is aborted.
	t.Run("worker_vault_probe_ipc_live_and_fenced", func(t *testing.T) {
		loop := hubLoop{e: e}.start("lotan loop (worker)")
		waitClient(t, s, "the worker to register", func(c *hubpb.ClientInfo) bool {
			return c.GetMode() == "worker" && c.GetRepoName() == hubRepoName
		})

		if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/drains", s.Token, &hubpb.HubDrainAddRequest{BeadId: hubRun}); code != http.StatusCreated {
			t.Fatalf("POST %s/drains = %d %s, want 201", hubRepoPath, code, body)
		}
		liveLease := leaseWith(t, s, hubRun, 1, "active", "")
		var runDir, paneLease string
		WaitFor(t, hubWait, "the worker pane to record its lease and run dir", func() bool {
			lb, err1 := os.ReadFile(filepath.Join(agentDir, "lease"))
			rb, err2 := os.ReadFile(filepath.Join(agentDir, "rundir"))
			if err1 != nil || err2 != nil || len(lb) == 0 || len(rb) == 0 {
				return false
			}
			paneLease = strings.TrimSpace(string(lb))
			runDir = strings.TrimSpace(string(rb))
			return true
		})
		if paneLease != liveLease.GetLeaseId() {
			t.Fatalf("pane lease = %q, want live lease %q", paneLease, liveLease.GetLeaseId())
		}

		// 1. Live lease probe over run-dir IPC -> Connect -> lotan-server -> fake Vault.
		e.Setenv("LOTAN_HUB_LEASE", liveLease.GetLeaseId())
		res := e.Lotan(ctx, "vault", "probe", "--secret-id", "app-ssh", "--check-keys", "--run", runDir, "--json")
		outputs["worker-probe-live"] = res.Stdout
		if res.Code != 0 {
			t.Fatalf("worker lotan vault probe (live lease) exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
		var workerResp struct {
			ErrorCode string `json:"error_code"`
			Result    struct {
				Verdict      string   `json:"verdict"`
				SecretExists bool     `json:"secret_exists"`
				Keys         []string `json:"keys"`
			} `json:"result"`
		}
		decodeJSON(t, "worker vault probe", res.Stdout, &workerResp)
		if workerResp.ErrorCode != "" || workerResp.Result.Verdict != "present" || !workerResp.Result.SecretExists ||
			!slices.Equal(workerResp.Result.Keys, []string{"private_key", "public_key"}) {
			t.Errorf("worker vault probe = %+v, want verdict=present keys=[private_key public_key]", workerResp)
		}

		// 2. Forged lease ID in run-dir IPC -> refused with error_code="refused".
		e.Setenv("LOTAN_HUB_LEASE", "forged-lease-id")
		forgedRes := e.Lotan(ctx, "vault", "probe", "--secret-id", "app-ssh", "--run", runDir, "--timeout", "5s", "--json")
		outputs["worker-probe-forged"] = forgedRes.Stdout + "\n" + forgedRes.Stderr
		if forgedRes.Code == 0 {
			t.Errorf("worker lotan vault probe with forged lease succeeded: stdout=%s", forgedRes.Stdout)
		}
		var forgedResp struct {
			ErrorCode    string `json:"error_code"`
			ErrorMessage string `json:"error_message"`
		}
		decodeJSON(t, "forged worker vault probe", forgedRes.Stdout, &forgedResp)
		if forgedResp.ErrorCode != "refused" || !strings.Contains(forgedRes.Stderr, "refused") {
			t.Errorf("forged worker vault probe = %+v stderr=%q, want error_code=refused and stderr containing refused", forgedResp, forgedRes.Stderr)
		}

		// 3. Aborted lease is replaced by fencing=2 in HubWorker.HeldLeaseDirs; probing with
		// the stale aborted lease ID is refused locally by the worker (error_code="refused")
		// and never relayed to lotan-server (server-side gRPC lease fencing is covered by
		// TestWorkerVaultProbeLeaseFencingAndNonBlockingStream).
		abortPath := "/api/v1/leases/" + liveLease.GetLeaseId() + "/abort"
		if code, body := hubCall(t, s, http.MethodPost, abortPath, s.Token, &hubpb.LeaseAbortRequest{Reason: "itest stale lease"}); code/100 != 2 {
			t.Fatalf("POST %s = %d %s, want 2xx", abortPath, code, body)
		}
		leaseWith(t, s, hubRun, 1, "aborted", "itest stale lease")
		WaitFor(t, hubWait, "the worker to journal the aborted lease", func() bool {
			return strings.Contains(loop.Output(), "lease-aborted")
		})
		lease2 := leaseWith(t, s, hubRun, 2, "active", "")
		WaitFor(t, hubWait, "the worker pane to start the replacement lease", func() bool {
			lb, err := os.ReadFile(filepath.Join(agentDir, "lease"))
			return err == nil && strings.TrimSpace(string(lb)) == lease2.GetLeaseId()
		})
		countWorkerProbeAudit := func() int {
			code, raw := hubCall(t, s, http.MethodGet, "/api/v1/audit?action=vault.probe&limit=500", s.Token, nil)
			if code != http.StatusOK {
				t.Fatalf("GET /api/v1/audit?action=vault.probe = %d %s, want 200", code, raw)
			}
			var doc struct {
				Entries []struct {
					ActorRole string `json:"actorRole"`
					Action    string `json:"action"`
				} `json:"entries"`
			}
			decodeJSON(t, "worker vault.probe audit", string(raw), &doc)
			n := 0
			for _, row := range doc.Entries {
				if row.Action == "vault.probe" && row.ActorRole == "worker" {
					n++
				}
			}
			return n
		}
		mintedBefore, _, opsBefore := fv.ephemeralStats()
		workerAuditBefore := countWorkerProbeAudit()

		e.Setenv("LOTAN_HUB_LEASE", liveLease.GetLeaseId())
		staleRes := e.Lotan(ctx, "vault", "probe", "--secret-id", "app-ssh", "--run", runDir, "--timeout", "5s", "--json")
		e.Setenv("LOTAN_HUB_LEASE", "")
		outputs["worker-probe-stale"] = staleRes.Stdout + "\n" + staleRes.Stderr
		if staleRes.Code == 0 {
			t.Errorf("worker lotan vault probe with stale aborted lease succeeded: stdout=%s", staleRes.Stdout)
		}
		var staleResp struct {
			ErrorCode    string `json:"error_code"`
			ErrorMessage string `json:"error_message"`
		}
		decodeJSON(t, "stale worker vault probe", staleRes.Stdout, &staleResp)
		if staleResp.ErrorCode != "refused" || !strings.Contains(staleRes.Stderr, "refused") {
			t.Errorf("stale worker vault probe = %+v stderr=%q, want error_code=refused and stderr containing refused", staleResp, staleRes.Stderr)
		}
		mintedAfter, _, opsAfter := fv.ephemeralStats()
		if len(mintedAfter) != len(mintedBefore) || len(opsAfter) != len(opsBefore) {
			t.Errorf("stale-lease probe touched Vault: minted %d->%d ops %d->%d, want no new calls", len(mintedBefore), len(mintedAfter), len(opsBefore), len(opsAfter))
		}
		if workerAuditAfter := countWorkerProbeAudit(); workerAuditAfter != workerAuditBefore {
			t.Errorf("stale-lease probe recorded worker vault.probe audit row: %d->%d, want unchanged", workerAuditBefore, workerAuditAfter)
		}
	})

	// Zero secret values anywhere in CLI stdout, HTTP responses, GET /api/v1/audit, or server logs.
	code, auditRaw := hubCall(t, s, http.MethodGet, "/api/v1/audit?limit=500", s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d %s, want 200", code, auditRaw)
	}
	outputs["audit"] = string(auditRaw)
	outputs["server-log"] = s.Output()

	// Verify expected audit rows exist (vault.probe by supervisor & worker, vault.seed ok & policy-denied, denied deploy.exec).
	var auditDoc struct {
		Entries []struct {
			ActorRole string `json:"actorRole"`
			Action    string `json:"action"`
			Target    string `json:"target"`
			Outcome   string `json:"outcome"`
		} `json:"entries"`
	}
	decodeJSON(t, "hub audit", string(auditRaw), &auditDoc)
	var sawSupProbe, sawWorkerProbe, sawSeed, sawDeniedSeed, sawDeniedDeploy bool
	for _, row := range auditDoc.Entries {
		switch {
		case row.Action == "vault.probe" && row.ActorRole == "supervisor":
			sawSupProbe = true
		case row.Action == "vault.probe" && row.ActorRole == "worker":
			sawWorkerProbe = true
		case row.Action == "vault.seed" && row.Outcome == "ok":
			sawSeed = true
		case row.Action == "vault.seed" && row.Outcome == "denied" && row.Target == "kv/app/policy-denied-seed":
			sawDeniedSeed = true
		case row.Action == "deploy.exec" && row.Outcome == "denied":
			sawDeniedDeploy = true
		}
	}
	if !sawSupProbe || !sawWorkerProbe || !sawSeed || !sawDeniedSeed || !sawDeniedDeploy {
		t.Errorf("GET /api/v1/audit missing expected rows: supervisor vault.probe=%t worker vault.probe=%t vault.seed ok=%t vault.seed policy-denied=%t denied deploy.exec=%t",
			sawSupProbe, sawWorkerProbe, sawSeed, sawDeniedSeed, sawDeniedDeploy)
	}
	for _, secret := range fv.secretValues() {
		if secret == "" {
			continue
		}
		for where, text := range outputs {
			if strings.Contains(text, secret) {
				t.Errorf("zero-echo violation: %s contains secret value", where)
			}
		}
	}
}
