package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubcmd"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/hubversion"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/worker"
)

// seamClock is a thread-safe controllable clock shared by hubdispatch and
// hubvault in the Vault refresh seam test.
type seamClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *seamClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *seamClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// seamVault is an in-process httptest Vault server recording token mints
// (asserting renewable == false) and accessor revocations.
type seamVault struct {
	server *httptest.Server

	mu         sync.Mutex
	mints      int
	policies   []string
	revoked    []string
	unexpected []string
}

func newSeamVault(t *testing.T, serverToken, wantNamespace string, ttlSeconds int, allowedPolicies ...string) *seamVault {
	t.Helper()
	v := &seamVault{}
	v.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != serverToken {
			v.recordUnexpected(fmt.Sprintf("bad token header on %s %s", r.Method, r.URL.Path))
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Vault-Namespace") != wantNamespace {
			v.recordUnexpected(fmt.Sprintf("namespace=%q want %q on %s", r.Header.Get("X-Vault-Namespace"), wantNamespace, r.URL.Path))
			http.Error(w, `{"errors":["bad namespace"]}`, http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/token/create":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				v.recordUnexpected(fmt.Sprintf("decode token/create: %v", err))
				http.Error(w, `{"errors":["bad json"]}`, http.StatusBadRequest)
				return
			}
			renewable, ok := body["renewable"].(bool)
			if !ok || renewable {
				v.recordUnexpected(fmt.Sprintf("token/create renewable=%v (present=%v), want false", body["renewable"], ok))
				http.Error(w, `{"errors":["renewable must be false"]}`, http.StatusBadRequest)
				return
			}
			pols, _ := body["policies"].([]any)
			polStr, _ := func() (string, bool) {
				if len(pols) != 1 {
					return "", false
				}
				s, ok := pols[0].(string)
				return s, ok
			}()
			if polStr == "" || !slices.Contains(allowedPolicies, polStr) {
				v.recordUnexpected(fmt.Sprintf("token/create policies=%v, want one of %v", body["policies"], allowedPolicies))
				http.Error(w, `{"errors":["bad policy"]}`, http.StatusBadRequest)
				return
			}
			v.mu.Lock()
			v.mints++
			n := v.mints
			v.policies = append(v.policies, polStr)
			v.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"auth": map[string]any{
					"client_token":   fmt.Sprintf("hvs.seam-token-%d", n),
					"accessor":       fmt.Sprintf("acc-%d", n),
					"lease_duration": ttlSeconds,
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/token/revoke-accessor":
			var body struct {
				Accessor string `json:"accessor"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Accessor == "" {
				v.recordUnexpected(fmt.Sprintf("decode revoke-accessor: %v (%q)", err, body.Accessor))
				http.Error(w, `{"errors":["bad accessor"]}`, http.StatusBadRequest)
				return
			}
			v.mu.Lock()
			v.revoked = append(v.revoked, body.Accessor)
			v.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		default:
			v.recordUnexpected(fmt.Sprintf("unexpected %s %s", r.Method, r.URL.Path))
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(v.server.Close)
	return v
}

func (v *seamVault) recordUnexpected(msg string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.unexpected = append(v.unexpected, msg)
}

func (v *seamVault) mintCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.mints
}

func (v *seamVault) mintedPolicies() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.policies)
}

func (v *seamVault) revokedAccessors() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.revoked)
}

func (v *seamVault) assertClean(t *testing.T) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.unexpected) > 0 {
		t.Fatalf("unexpected Vault requests: %v", v.unexpected)
	}
}

func waitForSeam(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", desc)
		case <-ticker.C:
			if cond() {
				return
			}
		}
	}
}

// TestHubVaultTokenRefreshAndRevocationSeam composes the real production seam
// end to end over loopback gRPC without mocking any seam boundary:
// httptest Vault -> hubvault.Broker -> SQLite hubstore -> hubdispatch.Dispatcher
// (controllable clock) -> hubserver.Service -> hubclient.Run -> scheduler.HubWorker.
func TestHubVaultTokenRefreshAndRevocationSeam(t *testing.T) {
	const (
		serverToken   = "hvs.seam-server-token"
		vaultNS       = "team"
		workerPolicy  = "lotan-worker"
		hubRepoID     = "org/app"
		beadID        = "tevel-seam"
		token1        = "hvs.seam-token-1"
		token2        = "hvs.seam-token-2"
		tokenTTL      = 10 * time.Minute
		leaseTTL      = 10 * time.Minute
		renewInterval = time.Minute
	)

	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clk := &seamClock{now: t0}

	// 1. Real httptest Vault + real hubvault.Client + real hubvault.Broker.
	vault := newSeamVault(t, serverToken, vaultNS, int(tokenTTL/time.Second), workerPolicy)
	vc, err := hubvault.New(hubvault.Config{
		Address:   vault.server.URL,
		Token:     serverToken,
		Namespace: vaultNS,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("hubvault.New: %v", err)
	}
	broker := &hubvault.Broker{
		Client: vc,
		Policy: func(repo, workflow string) string {
			if repo == hubRepoID && workflow == "build" {
				return workerPolicy
			}
			return ""
		},
		TTL: tokenTTL,
	}

	// 2. Real SQLite hubstore + real hubdispatch.Dispatcher with controllable clock.
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatalf("hubstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hubTracker := beads.NewFake()
	hubTracker.ReadyBeads = []beads.Record{beads.Bead(beadID, "vault refresh seam work")}
	disp, err := hubdispatch.New(hubdispatch.Options{
		Store:         st,
		Trackers:      func(hubstore.Repo) (beads.Client, error) { return hubTracker, nil },
		Repos:         hubdispatch.DefaultReposConfig(),
		LeaseTTL:      leaseTTL,
		RenewInterval: renewInterval,
		VaultBroker:   broker,
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("hubdispatch.New: %v", err)
	}

	// 3. Real hubserver.Server / hubserver.Service over loopback gRPC.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	hubSrv := hubserver.New(hubserver.Options{
		AllowUnauthenticated: true,
		Dispatcher:           disp,
		HeartbeatInterval:    time.Minute,
		StaleAfter:           time.Hour,
	})
	srvCtx, cancelSrv := context.WithCancel(ctx)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- hubSrv.Serve(srvCtx, lis)
	}()
	t.Cleanup(func() {
		cancelSrv()
		if err := <-serveDone; err != nil {
			t.Errorf("hubserver.Serve: %v", err)
		}
	})

	// 4. Real scheduler.HubWorker + leased-run harness + real hubclient.Run.
	w, hw, _ := newWorkerWorld(t)
	// Initial tick advertises free slots before hubclient connects.
	w.tick()

	clientCtx, cancelClient := context.WithCancel(ctx)
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		hubclient.Run(clientCtx, hubclient.Options{
			Address: lis.Addr().String(),
			Identity: &hubpb.RegisterRequest{
				MachineId:     "seam-machine",
				Host:          "seam-host",
				RepoKey:       "seam-repo",
				RepoName:      "Org/App",
				StateDir:      w.S.Config.StateDir,
				ClientVersion: hubversion.Min(),
				Mode:          hubclient.ModeWorker,
				Capabilities:  &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, Os: "linux", MaxSlots: 2},
				Tracker:       &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "app"},
			},
			Worker:             hw,
			LeaseRenewInterval: 20 * time.Millisecond,
			Warn:               func(msg string) { t.Logf("hubclient warn: %s", msg) },
		})
	}()
	t.Cleanup(func() {
		cancelClient()
		<-clientDone
	})

	// Wait for the worker to register the repo, then drain the bead and dispatch.
	waitForSeam(t, "worker repo registration", func() bool {
		_, err := st.GetRepo(ctx, hubRepoID)
		return err == nil
	})
	if err := st.PutDrain(ctx, hubstore.Drain{
		HubRepoID: hubRepoID,
		BeadID:    beadID,
		Kind:      "bead",
		SetAt:     clk.Now(),
	}); err != nil {
		t.Fatalf("PutDrain: %v", err)
	}

	// Dispatch the lease once the worker's capacity reaches the hub.
	waitForSeam(t, "initial lease dispatch and T1 mint", func() bool {
		if err := disp.Tick(ctx); err != nil {
			t.Fatalf("disp.Tick: %v", err)
		}
		return vault.mintCount() == 1
	})

	// Tick the scheduler until the pushed DispatchLease is staged and spawned.
	var spawnArgv []string
	waitForSeam(t, "worker spawns leased pane", func() bool {
		w.tick()
		for _, sp := range w.Zellij.Spawns {
			if slices.Contains(sp.Argv, beadID) {
				spawnArgv = sp.Argv
				return true
			}
		}
		return false
	})

	tokenPath := flagValue(spawnArgv, worker.FlagVaultTokenFile)
	if tokenPath == "" {
		t.Fatalf("spawn argv missing %s: %q", worker.FlagVaultTokenFile, spawnArgv)
	}
	if filepath.Dir(tokenPath) != w.S.Config.RunDir(beadID) || !strings.HasPrefix(filepath.Base(tokenPath), vaultTokenPrefix) {
		t.Fatalf("token path = %q, want %s* under %q", tokenPath, vaultTokenPrefix, w.S.Config.RunDir(beadID))
	}

	// Wait for LeaseAck to reach the hub and activate the lease.
	var leaseID string
	waitForSeam(t, "lease active on hub", func() bool {
		l, err := st.ActiveLease(ctx, hubRepoID, beadID)
		if err != nil || l.State != hubstore.LeaseActive {
			return false
		}
		leaseID = l.LeaseID
		return true
	})

	// Verify stage 1: staged token file holds T1 (0600), no revocations yet.
	assertTokenFile(t, tokenPath, token1)
	wantT1Exp := t0.Add(tokenTTL).UTC().Format(time.RFC3339)
	if got := hw.VaultTokenExpiries()[leaseID]; got != wantT1Exp {
		t.Fatalf("VaultTokenExpiries()[%s] = %q, want %q", leaseID, got, wantT1Exp)
	}
	if got := vault.revokedAccessors(); len(got) != 0 {
		t.Fatalf("revoked accessors while live = %v, want none", got)
	}

	// Stage 2: advance dispatcher/vault clock into the refresh window
	// (tokenTTL=10m, renewInterval=1m => margin=3m20s; +7m leaves 3m <= 3m20s,
	// while leaseTTL=10m keeps the lease live).
	clk.Advance(7 * time.Minute)
	wantT2Exp := clk.Now().Add(tokenTTL).UTC().Format(time.RFC3339)

	waitForSeam(t, "LeaseRenew/LeaseRenewed rotates token file to T2", func() bool {
		b, err := os.ReadFile(tokenPath)
		return err == nil && string(b) == token2 && hw.VaultTokenExpiries()[leaseID] == wantT2Exp
	})

	assertTokenFile(t, tokenPath, token2)
	if got := vault.mintCount(); got != 2 {
		t.Fatalf("Vault token/create count = %d, want 2", got)
	}
	if got := vault.revokedAccessors(); len(got) != 0 {
		t.Fatalf("revoked accessors before lease end = %v, want none", got)
	}
	rows, err := st.ListVaultLeases(ctx, leaseID)
	if err != nil {
		t.Fatalf("ListVaultLeases: %v", err)
	}
	if len(rows) != 2 || rows[0].TokenAccessor != "acc-1" || rows[1].TokenAccessor != "acc-2" ||
		rows[0].RevokedAt != nil || rows[1].RevokedAt != nil {
		t.Fatalf("hub_vault_leases after refresh = %+v, want acc-1 and acc-2 both unrevoked", rows)
	}

	// Verify zero raw T1/T2 bytes anywhere in argv or state/journal except tokenPath.
	for _, sp := range w.Zellij.Spawns {
		joined := strings.Join(sp.Argv, "\x00")
		if strings.Contains(joined, token1) || strings.Contains(joined, token2) {
			t.Fatalf("spawn argv leaked raw token: %q", sp.Argv)
		}
	}
	if err := filepath.WalkDir(w.S.Config.StateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == tokenPath {
			return err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		if strings.Contains(string(b), token1) || strings.Contains(string(b), token2) {
			t.Errorf("%s contains raw Vault token bytes", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDir(%s): %v", w.S.Config.StateDir, err)
	}

	// Stage 3: end the lease via normal completion -> LeaseReport over gRPC ->
	// both accessors revoked at Vault and in SQLite, token file removed.
	w.Beads.WorkerCloses(beadID)
	w.tick()
	w.tick()

	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("token file survived lease completion: %v", err)
	}

	waitForSeam(t, "both accessors revoked at Vault and in hub_vault_leases", func() bool {
		rev := vault.revokedAccessors()
		if !slices.Contains(rev, "acc-1") || !slices.Contains(rev, "acc-2") {
			return false
		}
		leases, err := st.ListVaultLeases(ctx, leaseID)
		if err != nil || len(leases) != 2 {
			return false
		}
		return leases[0].RevokedAt != nil && leases[1].RevokedAt != nil
	})

	rev := vault.revokedAccessors()
	slices.Sort(rev)
	if !slices.Equal(rev, []string{"acc-1", "acc-2"}) {
		t.Fatalf("revoked accessors = %v, want [acc-1 acc-2]", rev)
	}
	rows, err = st.ListVaultLeases(ctx, leaseID)
	if err != nil {
		t.Fatalf("ListVaultLeases after end: %v", err)
	}
	if len(rows) != 2 || rows[0].RevokedAt == nil || rows[1].RevokedAt == nil {
		t.Fatalf("hub_vault_leases after end = %+v, want both rows revoked", rows)
	}
	vault.assertClean(t)
}

func assertTokenFile(t *testing.T, path, want string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode = %v, want 0600", path, info.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(b) != want {
		t.Fatalf("%s holds %q, want %q", path, string(b), want)
	}
}

// TestHubDeployApprovalVaultElevationAndRevocationSeam composes the real
// deploy-elevation seam end to end: hubcmd.ParseSupervisorConfig ->
// httptest Vault -> hubvault.Broker -> SQLite hubstore -> hubdispatch.Dispatcher
// -> hubserver.Server (HTTP + gRPC) -> hubclient.Run -> scheduler.HubWorker.
func TestHubDeployApprovalVaultElevationAndRevocationSeam(t *testing.T) {
	const (
		serverToken   = "hvs.seam-deploy-server-token"
		vaultNS       = "team"
		workerPolicy  = "lotan-worker"
		deployPolicy  = "lotan-app-deploy"
		hubRepoID     = "org/app"
		beadID        = "tevel-deploy-seam"
		token1        = "hvs.seam-token-1"
		token2        = "hvs.seam-token-2"
		tokenTTL      = 10 * time.Minute
		leaseTTL      = 10 * time.Minute
		renewInterval = time.Minute
	)

	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clk := &seamClock{now: t0}

	// 1. Real httptest Vault + real ParseSupervisorConfig + real hubvault.Broker.
	vault := newSeamVault(t, serverToken, vaultNS, int(tokenTTL/time.Second), workerPolicy, deployPolicy)
	tokenFile := filepath.Join(t.TempDir(), "server-vault-token")
	if err := os.WriteFile(tokenFile, []byte(serverToken), 0o600); err != nil {
		t.Fatalf("WriteFile(tokenFile): %v", err)
	}
	cfgDoc := fmt.Sprintf(`
[vault]
address = %q
token_file = %q
namespace = %q
worker_policy = %q

[vault.worker_policies]
"Org/App/deploy" = %q
`, vault.server.URL, tokenFile, vaultNS, workerPolicy, deployPolicy)
	supCfg, err := hubcmd.ParseSupervisorConfig(cfgDoc)
	if err != nil {
		t.Fatalf("ParseSupervisorConfig: %v", err)
	}
	vc, err := hubvault.New(hubvault.Config{
		Address:   vault.server.URL,
		Token:     serverToken,
		Namespace: vaultNS,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("hubvault.New: %v", err)
	}
	broker := &hubvault.Broker{
		Client: vc,
		Policy: supCfg.WorkerPolicy,
		TTL:    tokenTTL,
	}

	// 2. Real SQLite hubstore + real hubdispatch.Dispatcher.
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatalf("hubstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hubTracker := beads.NewFake()
	hubTracker.ReadyBeads = []beads.Record{
		beads.Bead(beadID, "deploy seam work", beads.WithLabels([]string{"deploy"})),
	}
	disp, err := hubdispatch.New(hubdispatch.Options{
		Store:         st,
		Trackers:      func(hubstore.Repo) (beads.Client, error) { return hubTracker, nil },
		Repos:         hubdispatch.DefaultReposConfig(),
		LeaseTTL:      leaseTTL,
		RenewInterval: renewInterval,
		VaultBroker:   broker,
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("hubdispatch.New: %v", err)
	}

	// 3. Real hubserver.Server (HTTP + gRPC) over loopback.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	hubSrv := hubserver.New(hubserver.Options{
		AllowUnauthenticated: true,
		Store:                st,
		Dispatcher:           disp,
		DeployCommitCheck:    func(context.Context, hubstore.Repo, string) error { return nil },
		HeartbeatInterval:    time.Minute,
		StaleAfter:           time.Hour,
	})
	srvCtx, cancelSrv := context.WithCancel(ctx)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- hubSrv.Serve(srvCtx, lis)
	}()
	t.Cleanup(func() {
		cancelSrv()
		if err := <-serveDone; err != nil {
			t.Errorf("hubserver.Serve: %v", err)
		}
	})

	// 4. Real scheduler.HubWorker + real hubclient.Run.
	w, hw, _ := newWorkerWorld(t)
	w.tick()

	clientCtx, cancelClient := context.WithCancel(ctx)
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		hubclient.Run(clientCtx, hubclient.Options{
			Address: lis.Addr().String(),
			Identity: &hubpb.RegisterRequest{
				MachineId:     "seam-deploy-machine",
				Host:          "seam-deploy-host",
				RepoKey:       "seam-deploy-repo",
				RepoName:      "Org/App",
				StateDir:      w.S.Config.StateDir,
				ClientVersion: hubversion.Min(),
				Mode:          hubclient.ModeWorker,
				Capabilities:  &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, Os: "linux", MaxSlots: 2},
				Tracker:       &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "app"},
			},
			Worker:             hw,
			LeaseRenewInterval: 20 * time.Millisecond,
			Warn:               func(msg string) { t.Logf("hubclient warn: %s", msg) },
		})
	}()
	t.Cleanup(func() {
		cancelClient()
		<-clientDone
	})

	waitForSeam(t, "worker repo registration", func() bool {
		_, err := st.GetRepo(ctx, hubRepoID)
		return err == nil
	})
	if err := st.PutDrain(ctx, hubstore.Drain{
		HubRepoID: hubRepoID, BeadID: beadID, Kind: "bead", SetAt: clk.Now(),
	}); err != nil {
		t.Fatalf("PutDrain: %v", err)
	}

	// Stage 1: unapproved deploy bead dispatches with workflow="deploy" and base policy.
	waitForSeam(t, "initial deploy lease dispatch and T1 mint", func() bool {
		if err := disp.Tick(ctx); err != nil {
			t.Fatalf("disp.Tick: %v", err)
		}
		return vault.mintCount() == 1
	})

	var spawnArgv []string
	waitForSeam(t, "worker spawns deploy leased pane", func() bool {
		w.tick()
		for _, sp := range w.Zellij.Spawns {
			if slices.Contains(sp.Argv, beadID) {
				spawnArgv = sp.Argv
				return true
			}
		}
		return false
	})
	tokenPath := flagValue(spawnArgv, worker.FlagVaultTokenFile)
	if tokenPath == "" {
		t.Fatalf("spawn argv missing %s: %q", worker.FlagVaultTokenFile, spawnArgv)
	}

	var leaseID string
	waitForSeam(t, "deploy lease active on hub", func() bool {
		l, err := st.ActiveLease(ctx, hubRepoID, beadID)
		if err != nil || l.State != hubstore.LeaseActive {
			return false
		}
		if l.Workflow != events.WorkflowDeploy {
			t.Fatalf("lease workflow = %q, want %q", l.Workflow, events.WorkflowDeploy)
		}
		leaseID = l.LeaseID
		return true
	})

	assertTokenFile(t, tokenPath, token1)
	if got := vault.mintedPolicies(); !slices.Equal(got, []string{workerPolicy}) {
		t.Fatalf("initial Vault policies = %v, want [%s]", got, workerPolicy)
	}

	// Stage 2: LeaseRenew runs before approval -> stays on base policy (no elevation).
	clk.Advance(time.Minute)
	waitForSeam(t, "LeaseRenew extends lease without elevating", func() bool {
		l, err := st.GetLease(ctx, leaseID)
		return err == nil && l.ExpiresAt.After(t0.Add(leaseTTL))
	})
	assertTokenFile(t, tokenPath, token1)
	if got := vault.mintCount(); got != 1 {
		t.Fatalf("Vault mint count before approval = %d, want 1", got)
	}

	// Stage 3: approve deploy card via real HTTP API -> immediately elevates to deployPolicy.
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID:  "deploy-seam-card",
		HubRepoID:   hubRepoID,
		Kind:        supervisorflows.DeployCardKind,
		TargetRef:   beadID,
		Summary:     "Deploy " + beadID,
		DetailsJSON: fmt.Sprintf(`{"bead":%q,"commit":"abc1234"}`, beadID),
		CreatedAt:   clk.Now(),
	}); err != nil {
		t.Fatalf("PutApproval: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+lis.Addr().String()+"/api/v1/approvals/deploy-seam-card/decide",
		strings.NewReader(`{"decision":"approve","note":"ship it"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/approvals/deploy-seam-card/decide: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST approve status = %d, want 200", resp.StatusCode)
	}

	wantT2Exp := clk.Now().Add(tokenTTL).UTC().Format(time.RFC3339)
	waitForSeam(t, "unsolicited LeaseRenewed elevates token file to T2", func() bool {
		b, err := os.ReadFile(tokenPath)
		return err == nil && string(b) == token2 && hw.VaultTokenExpiries()[leaseID] == wantT2Exp
	})
	assertTokenFile(t, tokenPath, token2)
	if got := vault.mintedPolicies(); !slices.Equal(got, []string{workerPolicy, deployPolicy}) {
		t.Fatalf("Vault policies after approval = %v, want [%s %s]", got, workerPolicy, deployPolicy)
	}

	// Stage 4: complete lease -> token file removed and both accessors revoked.
	w.Beads.WorkerCloses(beadID)
	w.tick()
	w.tick()

	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("token file survived lease completion: %v", err)
	}
	waitForSeam(t, "both base and elevated accessors revoked at Vault and in hub_vault_leases", func() bool {
		rev := vault.revokedAccessors()
		if !slices.Contains(rev, "acc-1") || !slices.Contains(rev, "acc-2") {
			return false
		}
		rows, err := st.ListVaultLeases(ctx, leaseID)
		if err != nil || len(rows) != 2 {
			return false
		}
		return rows[0].RevokedAt != nil && rows[1].RevokedAt != nil
	})
	rev := vault.revokedAccessors()
	slices.Sort(rev)
	if !slices.Equal(rev, []string{"acc-1", "acc-2"}) {
		t.Fatalf("revoked accessors = %v, want [acc-1 acc-2]", rev)
	}
	vault.assertClean(t)
}
