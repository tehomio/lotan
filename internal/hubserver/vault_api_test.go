package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/worker"
)

func TestVaultHTTPRoutesStatusProbeSeedAndErrors(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)

	// 1. Nil Options.Vault answers 503 unavailable on all 3 routes.
	_, uncfgBase := startServer(t, Options{AuthToken: testToken, Store: st})
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, actionRepoURL + "/vault/status", ""},
		{http.MethodPost, actionRepoURL + "/vault/probe", `{"secretId":"app-ssh"}`},
		{http.MethodPost, actionRepoURL + "/vault/seed", `{"secretId":"app-ssh"}`},
	} {
		code, resp := apiJSON(t, tc.method, uncfgBase+tc.path, testToken, tc.body)
		if code != http.StatusServiceUnavailable || resp["error"] != "unavailable" {
			t.Fatalf("%s %s with nil Vault = %d %v, want 503 unavailable", tc.method, tc.path, code, resp)
		}
	}

	vault := &fakeVaultService{}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Vault: vault})

	// 2. GET /vault/status returns 200 with StatusResult + repo policy summary.
	code, statusBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/vault/status", testToken, "")
	if code != http.StatusOK || statusBody["reachable"] != true || statusBody["defaultMount"] != "kv" {
		t.Fatalf("GET /vault/status = %d %v, want 200 reachable=true defaultMount=kv", code, statusBody)
	}

	// 3. POST /vault/probe: happy path, DisallowUnknownFields, error mappings, audit zero-echo.
	code, badProbe := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/probe", testToken, `{"path":"app/x","bogus":true}`)
	if code != http.StatusBadRequest || badProbe["error"] != "bad-request" {
		t.Fatalf("probe unknown field = %d %v, want 400 bad-request", code, badProbe)
	}
	code, emptyProbe := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/probe", testToken, `{}`)
	if code != http.StatusBadRequest {
		t.Fatalf("probe empty target = %d %v, want 400", code, emptyProbe)
	}

	vault.probeFn = func(_ context.Context, repo hubstore.Repo, req hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
		if repo.HubRepoID != actionRepo {
			t.Errorf("probe repo = %q, want %q", repo.HubRepoID, actionRepo)
		}
		return hubvault.ProbeResult{
			Verdict:        hubvault.VerdictPresent,
			Mount:          "kv",
			Path:           "app/ssh",
			SecretExists:   true,
			CurrentVersion: 3,
			KeysChecked:    true,
			KeysOK:         true,
			Keys:           []string{"private_key", "public_key"},
			ReaderChecked:  true,
			ReaderExists:   true,
			ReaderAllowed:  true,
			Source:         hubvault.SourceMechanical,
		}, nil
	}
	code, probeBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/probe", testToken, `{"secretId":"app-ssh","checkKeys":true}`)
	if code != http.StatusOK || probeBody["verdict"] != hubvault.VerdictPresent || probeBody["currentVersion"] != float64(3) {
		t.Fatalf("POST /vault/probe = %d %v, want 200 present v3", code, probeBody)
	}

	prevProbeRows := len(auditRows(t, base, testToken, "action=vault.probe&hub_repo_id="+actionRepo))
	for _, tc := range []struct {
		name     string
		err      error
		wantHTTP int
		wantCode string
		wantOut  string
	}{
		{"path-not-allowed", hubvault.ErrPathNotAllowed, http.StatusForbidden, "path-not-allowed", AuditDenied},
		{"human-secret-denied", hubvault.ErrHumanSecretDenied, http.StatusForbidden, "human-secret-denied", AuditDenied},
		{"unsupported-kv-version", hubvault.ErrUnsupportedKVVersion, http.StatusUnprocessableEntity, "unsupported-kv-version", AuditDenied},
		{"invalid-reader-policy", mustAuthorizeProbeErr(t, hubvault.ProbeRequest{Path: "app/x", ReaderPolicy: "../escape"}), http.StatusBadRequest, "bad-request", AuditDenied},
		{"invalid-reader-role", mustAuthorizeProbeErr(t, hubvault.ProbeRequest{Path: "app/x", ReaderAuthRole: "../escape"}), http.StatusBadRequest, "bad-request", AuditDenied},
		{"invalid-overlong-path", mustAuthorizeProbeErr(t, hubvault.ProbeRequest{Path: strings.Repeat("a", 513)}), http.StatusBadRequest, "bad-request", AuditDenied},
		{"vault-reauth", hubvault.ErrReauth, http.StatusServiceUnavailable, "unavailable", AuditFailed},
		{"vault-generic", errors.New("vault unreachable"), http.StatusBadGateway, "vault-error", AuditFailed},
	} {
		vault.probeFn = func(context.Context, hubstore.Repo, hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
			return hubvault.ProbeResult{}, tc.err
		}
		target := "app/" + tc.name
		code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/probe", testToken, `{"path":"`+target+`"}`)
		if code != tc.wantHTTP || resp["error"] != tc.wantCode {
			t.Fatalf("probe %s = %d %v, want %d %s", tc.name, code, resp, tc.wantHTTP, tc.wantCode)
		}
		rows := auditRows(t, base, testToken, "action=vault.probe&hub_repo_id="+actionRepo)
		if len(rows) != prevProbeRows+1 {
			t.Fatalf("probe %s audit row count = %d, want %d", tc.name, len(rows), prevProbeRows+1)
		}
		prevProbeRows = len(rows)
		if !hasAudit(rows, actionVaultProbe, tc.wantOut, RoleAdmin, target) {
			t.Fatalf("probe %s missing %s audit row for target %q in %v", tc.name, tc.wantOut, target, rows)
		}
	}

	// 4. POST /vault/seed: reject literal value fields, support both nested spec and flat fields,
	// return 201 on create and 200 on add-missing-keys noop, and map all sentinel errors.
	code, literalResp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/seed", testToken, `{"path":"app/tok","value":"super-secret-literal"}`)
	if code != http.StatusBadRequest || literalResp["error"] != "bad-request" {
		t.Fatalf("seed with literal value field = %d %v, want 400 bad-request", code, literalResp)
	}
	code, mixedResp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/seed", testToken, `{"path":"app/tok","generator":"random","spec":{"generator":"uuid"}}`)
	if code != http.StatusBadRequest || mixedResp["error"] != "bad-request" {
		t.Fatalf("seed mixing spec and flat fields = %d %v, want 400 bad-request", code, mixedResp)
	}

	var gotSeedReq hubvault.SeedRequest
	vault.seedFn = func(_ context.Context, _ hubstore.Repo, req hubvault.SeedRequest) (hubvault.SeedResult, error) {
		gotSeedReq = req
		return hubvault.SeedResult{
			Mount:       "kv",
			Path:        "app/ssh",
			Mode:        hubvault.SeedModeCreateOnly,
			Version:     1,
			Noop:        false,
			PublicKey:   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest lotan",
			Fingerprint: "SHA256:abcdef",
		}, nil
	}
	// Nested spec shape (CLI).
	code, seedBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/seed", testToken,
		`{"mount":"kv","path":"app/ssh","mode":"create-only","spec":{"generator":"ssh-ed25519","comment":"lotan"}}`)
	if code != http.StatusCreated || seedBody["version"] != float64(1) || gotSeedReq.Spec.Generator != hubvault.GeneratorSSHEd25519 {
		t.Fatalf("POST /vault/seed (nested spec) = %d %v (req=%+v), want 201", code, seedBody, gotSeedReq)
	}
	// Flat generator fields shape (design §3.3) with Noop: true -> 200 OK.
	vault.seedFn = func(_ context.Context, _ hubstore.Repo, req hubvault.SeedRequest) (hubvault.SeedResult, error) {
		gotSeedReq = req
		return hubvault.SeedResult{
			Mount:        "kv",
			Path:         "app/tok",
			Mode:         hubvault.SeedModeAddMissingKeys,
			Version:      2,
			Noop:         true,
			ExistingKeys: []string{"value"},
		}, nil
	}
	code, noopBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/seed", testToken,
		`{"mount":"kv","path":"app/tok","mode":"add-missing-keys","generator":"random","length":32}`)
	if code != http.StatusOK || noopBody["noop"] != true || gotSeedReq.Spec.Generator != hubvault.GeneratorRandom || gotSeedReq.Spec.Length != 32 {
		t.Fatalf("POST /vault/seed (flat noop) = %d %v (req=%+v), want 200 noop=true", code, noopBody, gotSeedReq)
	}

	prevSeedRows := len(auditRows(t, base, testToken, "action=vault.seed&hub_repo_id="+actionRepo))
	for _, tc := range []struct {
		name     string
		err      error
		wantHTTP int
		wantCode string
		wantOut  string
	}{
		{"human-secret-denied", hubvault.ErrHumanSecretDenied, http.StatusForbidden, "human-secret-denied", AuditDenied},
		{"path-not-allowed", hubvault.ErrPathNotAllowed, http.StatusForbidden, "path-not-allowed", AuditDenied},
		{"seed-mode-not-allowed", hubvault.ErrAddMissingKeysUnregistered, http.StatusForbidden, "seed-mode-not-allowed", AuditDenied},
		{"already-exists", hubvault.ErrAlreadyExists, http.StatusConflict, "already-exists", AuditDenied},
		{"cas-conflict", hubvault.ErrCASConflict, http.StatusConflict, "cas-conflict", AuditDenied},
		{"partial-pair-exists", hubvault.ErrPartialPairExists, http.StatusConflict, "partial-pair-exists", AuditDenied},
		{"secret-deleted", hubvault.ErrSecretDeleted, http.StatusConflict, "secret-deleted", AuditDenied},
		{"unsupported-kv-version", hubvault.ErrUnsupportedKVVersion, http.StatusUnprocessableEntity, "unsupported-kv-version", AuditDenied},
		{"invalid-length", mustAuthorizeSeedErr(t, hubvault.SeedRequest{Path: "app/x", Spec: hubvault.SecretGeneratorSpec{Generator: hubvault.GeneratorRandom, Length: 4}}), http.StatusBadRequest, "bad-request", AuditDenied},
		{"invalid-encoding", mustAuthorizeSeedErr(t, hubvault.SeedRequest{Path: "app/x", Spec: hubvault.SecretGeneratorSpec{Generator: hubvault.GeneratorRandom, Encoding: "bogus"}}), http.StatusBadRequest, "bad-request", AuditDenied},
		{"invalid-unknown-generator", mustAuthorizeSeedErr(t, hubvault.SeedRequest{Path: "app/x", Spec: hubvault.SecretGeneratorSpec{Generator: "nope"}}), http.StatusBadRequest, "bad-request", AuditDenied},
		{"invalid-missing-generator", mustAuthorizeSeedErr(t, hubvault.SeedRequest{Path: "app/x"}), http.StatusBadRequest, "bad-request", AuditDenied},
		{"reauth", hubvault.ErrReauth, http.StatusServiceUnavailable, "unavailable", AuditFailed},
	} {
		vault.seedFn = func(context.Context, hubstore.Repo, hubvault.SeedRequest) (hubvault.SeedResult, error) {
			return hubvault.SeedResult{}, tc.err
		}
		target := "sec-" + tc.name
		code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/seed", testToken, `{"secretId":"`+target+`"}`)
		if code != tc.wantHTTP || resp["error"] != tc.wantCode {
			t.Fatalf("seed %s = %d %v, want %d %s", tc.name, code, resp, tc.wantHTTP, tc.wantCode)
		}
		rows := auditRows(t, base, testToken, "action=vault.seed&hub_repo_id="+actionRepo)
		if len(rows) != prevSeedRows+1 {
			t.Fatalf("seed %s audit row count = %d, want %d", tc.name, len(rows), prevSeedRows+1)
		}
		prevSeedRows = len(rows)
		if !hasAudit(rows, actionVaultSeed, tc.wantOut, RoleAdmin, target) {
			t.Fatalf("seed %s missing %s audit row for target %q in %v", tc.name, tc.wantOut, target, rows)
		}
	}

	seedRows := auditRows(t, base, testToken, "action=vault.seed&hub_repo_id="+actionRepo)
	if !hasAudit(seedRows, actionVaultSeed, AuditOK, RoleAdmin, "kv/app/ssh") {
		t.Fatalf("missing vault.seed ok audit row in %v", seedRows)
	}
	rawAudit, _ := json.Marshal(seedRows)
	if strings.Contains(string(rawAudit), "BEGIN OPENSSH PRIVATE KEY") || strings.Contains(string(rawAudit), "super-secret-literal") {
		t.Fatalf("audit rows leaked secret material: %s", string(rawAudit))
	}
}

func TestWorkerVaultProbeLeaseFencingAndNonBlockingStream(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	st := openTestStore(t)
	seedRepo(t, st)

	vault := &fakeVaultService{}
	_, base := startServer(t, Options{
		ServerVersion: "dev",
		AuthToken:     testToken,
		Store:         st,
		Vault:         vault,
		Now:           func() time.Time { return now },
	})

	// Register and connect a worker client.
	hub := dial(t, base)
	authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+testToken))
	reg, err := hub.Register(authCtx, registerRequest(actionRepo))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	streamCtx, cancelStream := context.WithCancel(authCtx)
	defer cancelStream()
	stream, err := hub.Connect(streamCtx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := stream.Send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_Hello{Hello: &hubpb.Hello{ClientId: reg.GetClientId(), SessionId: reg.GetSessionId()}},
	}); err != nil {
		t.Fatalf("Send Hello: %v", err)
	}

	// Create a live active lease owned by this worker.
	liveLease, err := st.CreateLease(ctx, hubstore.NewLease{
		LeaseID:         "lease-live",
		HubRepoID:       actionRepo,
		BeadID:          "bead-1",
		WorkerClientID:  reg.GetClientId(),
		WorkerSessionID: reg.GetSessionId(),
		Now:             now,
		ExpiresAt:       now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateLease live: %v", err)
	}
	if err := st.TransitionLease(ctx, hubstore.LeaseTransition{
		LeaseID: liveLease.LeaseID, Fencing: liveLease.FencingToken,
		From: []hubstore.LeaseState{hubstore.LeasePendingAck}, To: hubstore.LeaseActive, Now: now,
	}); err != nil {
		t.Fatalf("TransitionLease active: %v", err)
	}

	// Create a foreign lease, a released lease, and an expired lease.
	foreignLease, err := st.CreateLease(ctx, hubstore.NewLease{
		LeaseID: "lease-foreign", HubRepoID: actionRepo, BeadID: "bead-2",
		WorkerClientID: "other-worker", WorkerSessionID: "other-sess",
		Now: now, ExpiresAt: now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateLease foreign: %v", err)
	}
	releasedLease, err := st.CreateLease(ctx, hubstore.NewLease{
		LeaseID: "lease-released", HubRepoID: actionRepo, BeadID: "bead-3",
		WorkerClientID: reg.GetClientId(), WorkerSessionID: reg.GetSessionId(),
		Now: now, ExpiresAt: now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateLease released: %v", err)
	}
	if err := st.TransitionLease(ctx, hubstore.LeaseTransition{
		LeaseID: releasedLease.LeaseID, Fencing: releasedLease.FencingToken,
		From: []hubstore.LeaseState{hubstore.LeasePendingAck}, To: hubstore.LeaseReleased, Now: now,
	}); err != nil {
		t.Fatalf("TransitionLease released: %v", err)
	}
	expiredLease, err := st.CreateLease(ctx, hubstore.NewLease{
		LeaseID: "lease-expired", HubRepoID: actionRepo, BeadID: "bead-4",
		WorkerClientID: reg.GetClientId(), WorkerSessionID: reg.GetSessionId(),
		Now: now.Add(-10 * time.Minute), ExpiresAt: now.Add(-time.Second),
	})
	if err != nil {
		t.Fatalf("CreateLease expired: %v", err)
	}

	sendAndRecv := func(req *hubpb.VaultProbeRequest) *hubpb.VaultProbeResponse {
		t.Helper()
		if err := stream.Send(&hubpb.ConnectRequest{
			Body: &hubpb.ConnectRequest_VaultProbe{VaultProbe: req},
		}); err != nil {
			t.Fatalf("Send VaultProbe %s: %v", req.GetRequestId(), err)
		}
		for {
			msg, err := stream.Recv()
			if err != nil {
				t.Fatalf("Recv for %s: %v", req.GetRequestId(), err)
			}
			if res := msg.GetVaultProbeResult(); res != nil {
				return res
			}
		}
	}

	// 1. Live lease succeeds and audits RoleWorker + clientID.
	vault.probeFn = func(_ context.Context, repo hubstore.Repo, req hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
		if repo.HubRepoID != actionRepo {
			t.Errorf("worker probe repo = %q, want %q", repo.HubRepoID, actionRepo)
		}
		return hubvault.ProbeResult{
			Verdict:        hubvault.VerdictPresent,
			Mount:          "kv",
			Path:           "app/ssh",
			SecretExists:   true,
			CurrentVersion: 2,
			KeysChecked:    true,
			KeysOK:         true,
			Keys:           []string{"public_key"},
			Source:         hubvault.SourceMechanical,
		}, nil
	}
	res := sendAndRecv(&hubpb.VaultProbeRequest{
		RequestId:    "req-ok",
		LeaseId:      liveLease.LeaseID,
		FencingToken: liveLease.FencingToken,
		SecretId:     "app-ssh",
		CheckKeys:    true,
	})
	if res.GetRequestId() != "req-ok" || res.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_UNSPECIFIED ||
		res.GetVerdict() != hubvault.VerdictPresent || res.GetCurrentVersion() != 2 {
		t.Fatalf("live worker probe = %+v, want present v2 with no error", res)
	}

	// 2. All fenced failure cases return ERROR_CODE_REFUSED.
	for _, tc := range []struct {
		name string
		req  *hubpb.VaultProbeRequest
	}{
		{"empty-lease", &hubpb.VaultProbeRequest{RequestId: "r-empty", SecretId: "app-ssh"}},
		{"unknown-lease", &hubpb.VaultProbeRequest{RequestId: "r-unk", LeaseId: "no-such", FencingToken: 1, SecretId: "app-ssh"}},
		{"foreign-worker", &hubpb.VaultProbeRequest{RequestId: "r-for", LeaseId: foreignLease.LeaseID, FencingToken: foreignLease.FencingToken, SecretId: "app-ssh"}},
		{"stale-fencing", &hubpb.VaultProbeRequest{RequestId: "r-fence", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken + 99, SecretId: "app-ssh"}},
		{"released-lease", &hubpb.VaultProbeRequest{RequestId: "r-rel", LeaseId: releasedLease.LeaseID, FencingToken: releasedLease.FencingToken, SecretId: "app-ssh"}},
		{"expired-lease", &hubpb.VaultProbeRequest{RequestId: "r-exp", LeaseId: expiredLease.LeaseID, FencingToken: expiredLease.FencingToken, SecretId: "app-ssh"}},
	} {
		got := sendAndRecv(tc.req)
		if got.GetRequestId() != tc.req.GetRequestId() || got.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_REFUSED {
			t.Fatalf("%s = %+v, want ERROR_CODE_REFUSED", tc.name, got)
		}
	}

	// Path not allowed also returns ERROR_CODE_REFUSED.
	vault.probeFn = func(context.Context, hubstore.Repo, hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
		return hubvault.ProbeResult{}, hubvault.ErrPathNotAllowed
	}
	got := sendAndRecv(&hubpb.VaultProbeRequest{
		RequestId: "r-denied-path", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken, Path: "secret/other",
	})
	if got.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_REFUSED {
		t.Fatalf("path-not-allowed = %+v, want ERROR_CODE_REFUSED", got)
	}

	// Verify RoleWorker audit rows (both ok and denied) with worker clientID.
	rows := auditRows(t, base, testToken, "action=vault.probe&hub_repo_id="+actionRepo)
	if !hasAudit(rows, actionVaultProbe, AuditOK, RoleWorker, "app-ssh") {
		t.Fatalf("missing RoleWorker vault.probe ok audit row in %v", rows)
	}
	if !hasAudit(rows, actionVaultProbe, AuditDenied, RoleWorker, "app-ssh") {
		t.Fatalf("missing RoleWorker vault.probe denied audit row in %v", rows)
	}
	foundActor := false
	for _, r := range rows {
		if r["actorRole"] == RoleWorker && r["actorName"] == reg.GetClientId() && r["outcome"] == AuditOK {
			foundActor = true
		}
	}
	if !foundActor {
		t.Fatalf("expected RoleWorker audit row with actorName=%q in %v", reg.GetClientId(), rows)
	}

	// 3. Slow VaultProbe must not block the Connect receive loop: a fast probe
	// refused before any vault call must complete before the slow probe is released.
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSlow := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseSlow()

	vault.probeFn = func(ctx context.Context, _ hubstore.Repo, _ hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
		close(started)
		select {
		case <-release:
			return hubvault.ProbeResult{Verdict: hubvault.VerdictPresent, Mount: "kv", Path: "app/slow", SecretExists: true, CurrentVersion: 1}, nil
		case <-ctx.Done():
			return hubvault.ProbeResult{}, ctx.Err()
		}
	}
	if err := stream.Send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_VaultProbe{VaultProbe: &hubpb.VaultProbeRequest{
			RequestId: "r-slow", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken, Path: "app/slow",
		}},
	}); err != nil {
		t.Fatalf("Send slow VaultProbe: %v", err)
	}
	<-started

	if err := stream.Send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_VaultProbe{VaultProbe: &hubpb.VaultProbeRequest{
			RequestId: "r-fast", LeaseId: "",
		}},
	}); err != nil {
		t.Fatalf("Send fast VaultProbe while slow probe blocked: %v", err)
	}

	type recvResult struct {
		res *hubpb.VaultProbeResponse
		err error
	}
	recvProbe := func(deadline time.Duration) (*hubpb.VaultProbeResponse, error) {
		rctx, cancel := context.WithTimeout(ctx, deadline)
		defer cancel()
		ch := make(chan recvResult, 1)
		go func() {
			for {
				msg, err := stream.Recv()
				if err != nil {
					ch <- recvResult{err: err}
					return
				}
				if res := msg.GetVaultProbeResult(); res != nil {
					ch <- recvResult{res: res}
					return
				}
			}
		}()
		select {
		case r := <-ch:
			return r.res, r.err
		case <-rctx.Done():
			cancelStream()
			return nil, rctx.Err()
		}
	}

	fastRes, err := recvProbe(2 * time.Second)
	if err != nil {
		t.Fatalf("Recv r-fast while r-slow blocked: %v", err)
	}
	if fastRes.GetRequestId() != "r-fast" || fastRes.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_REFUSED {
		t.Fatalf("r-fast result while r-slow blocked = %+v, want r-fast ERROR_CODE_REFUSED", fastRes)
	}

	releaseSlow()
	slowRes, err := recvProbe(2 * time.Second)
	if err != nil {
		t.Fatalf("Recv r-slow: %v", err)
	}
	if slowRes.GetRequestId() != "r-slow" || slowRes.GetVerdict() != hubvault.VerdictPresent {
		t.Fatalf("slow probe result = %+v, want r-slow present", slowRes)
	}
}

func TestVaultHTTPAuditTargetScrubbedAndBounded(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)

	vault := &fakeVaultService{
		probeFn: func(context.Context, hubstore.Repo, hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
			return hubvault.ProbeResult{}, hubvault.ErrPathNotAllowed
		},
		seedFn: func(context.Context, hubstore.Repo, hubvault.SeedRequest) (hubvault.SeedResult, error) {
			return hubvault.SeedResult{}, hubvault.ErrPathNotAllowed
		},
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Vault: vault})

	vaultTok := "hvs.CAESIqaBigVaultTokenValue0123456789abcdef"
	ghTok := "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	bigSecret := vaultTok + strings.Repeat("x", 4096)

	for _, body := range []string{
		`{"secretId":"` + vaultTok + `"}`,
		`{"secretId":"` + ghTok + `"}`,
		`{"secretId":"` + bigSecret + `"}`,
		`{"mount":"kv","path":"app/` + ghTok + `"}`,
	} {
		for _, ep := range []string{"/vault/probe", "/vault/seed"} {
			code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+ep, testToken, body)
			if code != http.StatusForbidden {
				t.Fatalf("POST %s = %d %v, want 403", ep, code, resp)
			}
		}
	}

	// Trailing data after JSON body is rejected with 400 bad-request.
	for _, ep := range []string{"/vault/probe", "/vault/seed"} {
		code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+ep, testToken, `{"secretId":"app-ssh"}{"extra":1}`)
		if code != http.StatusBadRequest || resp["error"] != "bad-request" {
			t.Fatalf("POST %s trailing JSON = %d %v, want 400 bad-request", ep, code, resp)
		}
	}

	// Success responses with secret-bearing or oversized mount/path scrub and bound detail fields.
	vault.probeFn = func(context.Context, hubstore.Repo, hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
		return hubvault.ProbeResult{
			Verdict:      hubvault.VerdictPresent,
			Mount:        ghTok,
			Path:         "app/" + bigSecret,
			SecretExists: true,
		}, nil
	}
	vault.seedFn = func(context.Context, hubstore.Repo, hubvault.SeedRequest) (hubvault.SeedResult, error) {
		return hubvault.SeedResult{
			Mount:   ghTok,
			Path:    "app/" + bigSecret,
			Mode:    hubvault.SeedModeCreateOnly,
			Version: 1,
		}, nil
	}
	if code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/probe", testToken, `{"path":"app/ok"}`); code != http.StatusOK {
		t.Fatalf("POST /vault/probe ok = %d %v, want 200", code, resp)
	}
	if code, resp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/vault/seed", testToken, `{"path":"app/ok"}`); code != http.StatusCreated {
		t.Fatalf("POST /vault/seed ok = %d %v, want 201", code, resp)
	}

	for _, action := range []string{actionVaultProbe, actionVaultSeed} {
		rows := auditRows(t, base, testToken, "action="+action+"&hub_repo_id="+actionRepo)
		if len(rows) < 5 {
			t.Fatalf("expected at least 5 %s audit rows, got %d", action, len(rows))
		}
		var okSeen int
		for _, row := range rows {
			target, _ := row["target"].(string)
			if len(target) > maxVaultAuditTargetBytes {
				t.Fatalf("%s audit target length %d exceeds cap %d", action, len(target), maxVaultAuditTargetBytes)
			}
			if target != redact.Placeholder {
				t.Fatalf("%s audit target = %q, want %q", action, target, redact.Placeholder)
			}
			if row["outcome"] == AuditOK {
				okSeen++
				detail, _ := row["detail"].(map[string]any)
				for _, field := range []string{"mount", "path"} {
					val, _ := detail[field].(string)
					if len(val) > maxVaultAuditTargetBytes {
						t.Fatalf("%s audit detail[%q] length %d exceeds cap %d", action, field, len(val), maxVaultAuditTargetBytes)
					}
					if val != redact.Placeholder {
						t.Fatalf("%s audit detail[%q] = %q, want %q", action, field, val, redact.Placeholder)
					}
				}
			}
		}
		if okSeen != 1 {
			t.Fatalf("expected 1 %s ok audit row, got %d", action, okSeen)
		}
		raw, _ := json.Marshal(rows)
		s := string(raw)
		for _, leaked := range []string{"hvs.CAESI", "ghp_abc", strings.Repeat("x", 256)} {
			if strings.Contains(s, leaked) {
				t.Fatalf("%s audit rows leaked %q", action, leaked)
			}
		}
	}
}

func TestWorkerVaultProbeAuditTargetScrubbedAndBounded(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	st := openTestStore(t)
	seedRepo(t, st)

	vault := &fakeVaultService{
		probeFn: func(context.Context, hubstore.Repo, hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
			return hubvault.ProbeResult{}, hubvault.ErrPathNotAllowed
		},
	}
	_, base := startServer(t, Options{
		ServerVersion: "dev",
		AuthToken:     testToken,
		Store:         st,
		Vault:         vault,
		Now:           func() time.Time { return now },
	})

	hub := dial(t, base)
	authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+testToken))
	reg, err := hub.Register(authCtx, registerRequest(actionRepo))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	streamCtx, cancelStream := context.WithCancel(authCtx)
	defer cancelStream()
	stream, err := hub.Connect(streamCtx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := stream.Send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_Hello{Hello: &hubpb.Hello{ClientId: reg.GetClientId(), SessionId: reg.GetSessionId()}},
	}); err != nil {
		t.Fatalf("Send Hello: %v", err)
	}

	liveLease, err := st.CreateLease(ctx, hubstore.NewLease{
		LeaseID:         "lease-live-audit",
		HubRepoID:       actionRepo,
		BeadID:          "bead-audit",
		WorkerClientID:  reg.GetClientId(),
		WorkerSessionID: reg.GetSessionId(),
		Now:             now,
		ExpiresAt:       now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateLease: %v", err)
	}

	sendAndRecv := func(req *hubpb.VaultProbeRequest) *hubpb.VaultProbeResponse {
		t.Helper()
		if err := stream.Send(&hubpb.ConnectRequest{
			Body: &hubpb.ConnectRequest_VaultProbe{VaultProbe: req},
		}); err != nil {
			t.Fatalf("Send VaultProbe %s: %v", req.GetRequestId(), err)
		}
		for {
			msg, err := stream.Recv()
			if err != nil {
				t.Fatalf("Recv for %s: %v", req.GetRequestId(), err)
			}
			if res := msg.GetVaultProbeResult(); res != nil {
				return res
			}
		}
	}

	vaultTok := "hvs.CAESIqaBigVaultTokenValue0123456789abcdef"
	ghTok := "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	hugeTarget := vaultTok + strings.Repeat("x", 2<<20)

	// 1. Pre-lease denial with 2 MiB secret-bearing SecretId (empty lease_id).
	got := sendAndRecv(&hubpb.VaultProbeRequest{RequestId: "r-big-empty", SecretId: hugeTarget})
	if got.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_REFUSED {
		t.Fatalf("empty lease probe = %+v, want REFUSED", got)
	}
	// 2. Pre-lease denial with unknown secret-bearing LeaseId and SecretId.
	got = sendAndRecv(&hubpb.VaultProbeRequest{RequestId: "r-unk-gh", LeaseId: ghTok, FencingToken: 1, SecretId: ghTok})
	if got.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_REFUSED {
		t.Fatalf("unknown lease probe = %+v, want REFUSED", got)
	}
	// 3. Post-lease denial with secret-bearing SecretId.
	got = sendAndRecv(&hubpb.VaultProbeRequest{
		RequestId: "r-post-tok", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken, SecretId: vaultTok,
	})
	if got.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_REFUSED {
		t.Fatalf("post-lease probe = %+v, want REFUSED", got)
	}

	rows := auditRows(t, base, testToken, "action="+actionVaultProbe)
	if len(rows) < 3 {
		t.Fatalf("expected at least 3 vault.probe audit rows, got %d", len(rows))
	}
	var preLeaseSeen, postLeaseSeen int
	for _, row := range rows {
		target, _ := row["target"].(string)
		if len(target) > maxVaultAuditTargetBytes {
			t.Fatalf("worker vault.probe audit target length %d exceeds cap %d", len(target), maxVaultAuditTargetBytes)
		}
		reason, _ := row["reason"].(string)
		if reason == "lease_id is required" || reason == "lease not found" {
			preLeaseSeen++
			if target != "" {
				t.Fatalf("pre-lease denial (%q) target = %q, want empty", reason, target)
			}
		} else if row["hubRepoId"] == actionRepo {
			postLeaseSeen++
			if target != redact.Placeholder {
				t.Fatalf("post-lease denial target = %q, want %q", target, redact.Placeholder)
			}
		}
	}
	if preLeaseSeen < 2 || postLeaseSeen < 1 {
		t.Fatalf("expected >=2 pre-lease and >=1 post-lease rows, got pre=%d post=%d", preLeaseSeen, postLeaseSeen)
	}
	raw, _ := json.Marshal(rows)
	s := string(raw)
	for _, leaked := range []string{"hvs.CAESI", "ghp_abc", strings.Repeat("x", 256)} {
		if strings.Contains(s, leaked) {
			t.Fatalf("worker vault.probe audit rows leaked %q", leaked)
		}
	}
}

func TestWorkerVaultProbeUnsupportedKV(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// ErrUnsupportedKVVersion maps to ERROR_CODE_UNSUPPORTED on Connect stream.
	st := openTestStore(t)
	seedRepo(t, st)
	vault := &fakeVaultService{
		probeFn: func(context.Context, hubstore.Repo, hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
			return hubvault.ProbeResult{}, hubvault.ErrUnsupportedKVVersion
		},
	}
	_, base := startServer(t, Options{
		ServerVersion: "dev",
		AuthToken:     testToken,
		Store:         st,
		Vault:         vault,
		Now:           func() time.Time { return now },
	})
	hub := dial(t, base)
	authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+testToken))
	reg, err := hub.Register(authCtx, registerRequest(actionRepo))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	streamCtx, cancel := context.WithCancel(authCtx)
	defer cancel()
	stream, err := hub.Connect(streamCtx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := stream.Send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_Hello{Hello: &hubpb.Hello{ClientId: reg.GetClientId(), SessionId: reg.GetSessionId()}},
	}); err != nil {
		t.Fatalf("Send Hello: %v", err)
	}
	lease, err := st.CreateLease(ctx, hubstore.NewLease{
		LeaseID:         "lease-kv1",
		HubRepoID:       actionRepo,
		BeadID:          "bead-kv1",
		WorkerClientID:  reg.GetClientId(),
		WorkerSessionID: reg.GetSessionId(),
		Now:             now,
		ExpiresAt:       now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateLease: %v", err)
	}
	if err := stream.Send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_VaultProbe{VaultProbe: &hubpb.VaultProbeRequest{
			RequestId: "req-kv1", LeaseId: lease.LeaseID, FencingToken: lease.FencingToken, Path: "app/sec",
		}},
	}); err != nil {
		t.Fatalf("Send VaultProbe: %v", err)
	}
	var got *hubpb.VaultProbeResponse
	for got == nil {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		got = msg.GetVaultProbeResult()
	}
	if got.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED {
		t.Fatalf("KV v1 worker probe = %+v, want ERROR_CODE_UNSUPPORTED", got)
	}
}

// TestWorkerVaultProbeHubErrorReasonContract feeds the real Connect responses
// emitted by Server.handleWorkerVaultProbe into worker.VaultProbeErrorReason so
// any wording drift on the hub side breaks this contract test immediately.
func TestWorkerVaultProbeHubErrorReasonContract(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	codeString := func(code hubpb.ErrorCode) string {
		if code == hubpb.ErrorCode_ERROR_CODE_UNSPECIFIED {
			return ""
		}
		return strings.ToLower(strings.TrimPrefix(code.String(), "ERROR_CODE_"))
	}

	probeOnce := func(t *testing.T, opts Options, req *hubpb.VaultProbeRequest) *hubpb.VaultProbeResponse {
		t.Helper()
		_, base := startServer(t, opts)
		hub := dial(t, base)
		authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+testToken))
		reg, err := hub.Register(authCtx, registerRequest(actionRepo))
		if err != nil {
			t.Fatalf("Register: %v", err)
		}
		streamCtx, cancel := context.WithCancel(authCtx)
		defer cancel()
		stream, err := hub.Connect(streamCtx)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if err := stream.Send(&hubpb.ConnectRequest{
			Body: &hubpb.ConnectRequest_Hello{Hello: &hubpb.Hello{ClientId: reg.GetClientId(), SessionId: reg.GetSessionId()}},
		}); err != nil {
			t.Fatalf("Send Hello: %v", err)
		}
		if err := stream.Send(&hubpb.ConnectRequest{
			Body: &hubpb.ConnectRequest_VaultProbe{VaultProbe: req},
		}); err != nil {
			t.Fatalf("Send VaultProbe: %v", err)
		}
		for {
			msg, err := stream.Recv()
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			if res := msg.GetVaultProbeResult(); res != nil {
				return res
			}
		}
	}

	t.Run("vault nil maps to not-configured", func(t *testing.T) {
		st := openTestStore(t)
		seedRepo(t, st)
		got := probeOnce(t, Options{
			ServerVersion: "dev",
			AuthToken:     testToken,
			Store:         st,
			Now:           func() time.Time { return now },
		}, &hubpb.VaultProbeRequest{RequestId: "r-novault", LeaseId: "lease-1", Path: "app/sec"})
		if reason := worker.VaultProbeErrorReason(codeString(got.GetErrorCode()), got.GetErrorMessage()); reason != worker.VaultProbeReasonNotConfigured {
			t.Fatalf("nil Vault -> (%v, %q) -> reason %q, want %q", got.GetErrorCode(), got.GetErrorMessage(), reason, worker.VaultProbeReasonNotConfigured)
		}
	})

	t.Run("store nil maps to unavailable not not-configured", func(t *testing.T) {
		got := probeOnce(t, Options{
			ServerVersion: "dev",
			AuthToken:     testToken,
			Vault:         &fakeVaultService{},
			Now:           func() time.Time { return now },
		}, &hubpb.VaultProbeRequest{RequestId: "r-nostore", LeaseId: "lease-1", Path: "app/sec"})
		if reason := worker.VaultProbeErrorReason(codeString(got.GetErrorCode()), got.GetErrorMessage()); reason != worker.VaultProbeReasonUnavailable {
			t.Fatalf("nil Store -> (%v, %q) -> reason %q, want %q", got.GetErrorCode(), got.GetErrorMessage(), reason, worker.VaultProbeReasonUnavailable)
		}
	})

	// Drive all lease-authenticated hub error paths against one live server.
	st := openTestStore(t)
	seedRepo(t, st)
	vault := &fakeVaultService{}
	_, base := startServer(t, Options{
		ServerVersion: "dev",
		AuthToken:     testToken,
		Store:         st,
		Vault:         vault,
		Now:           func() time.Time { return now },
	})
	hub := dial(t, base)
	authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+testToken))
	reg, err := hub.Register(authCtx, registerRequest(actionRepo))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	streamCtx, cancel := context.WithCancel(authCtx)
	defer cancel()
	stream, err := hub.Connect(streamCtx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := stream.Send(&hubpb.ConnectRequest{
		Body: &hubpb.ConnectRequest_Hello{Hello: &hubpb.Hello{ClientId: reg.GetClientId(), SessionId: reg.GetSessionId()}},
	}); err != nil {
		t.Fatalf("Send Hello: %v", err)
	}
	liveLease, err := st.CreateLease(ctx, hubstore.NewLease{
		LeaseID:         "lease-contract",
		HubRepoID:       actionRepo,
		BeadID:          "bead-contract",
		WorkerClientID:  reg.GetClientId(),
		WorkerSessionID: reg.GetSessionId(),
		Now:             now,
		ExpiresAt:       now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateLease: %v", err)
	}
	sendAndRecv := func(req *hubpb.VaultProbeRequest) *hubpb.VaultProbeResponse {
		t.Helper()
		if err := stream.Send(&hubpb.ConnectRequest{
			Body: &hubpb.ConnectRequest_VaultProbe{VaultProbe: req},
		}); err != nil {
			t.Fatalf("Send %s: %v", req.GetRequestId(), err)
		}
		for {
			msg, err := stream.Recv()
			if err != nil {
				t.Fatalf("Recv %s: %v", req.GetRequestId(), err)
			}
			if res := msg.GetVaultProbeResult(); res != nil {
				return res
			}
		}
	}

	cases := []struct {
		name       string
		probeErr   error
		req        *hubpb.VaultProbeRequest
		wantReason string
	}{
		{
			name:       "path-not-allowed",
			probeErr:   hubvault.ErrPathNotAllowed,
			req:        &hubpb.VaultProbeRequest{RequestId: "c-pna", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken, Path: "app/sec"},
			wantReason: worker.VaultProbeReasonPathNotAllowed,
		},
		{
			name:       "invalid-empty-target",
			req:        &hubpb.VaultProbeRequest{RequestId: "c-inv", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken},
			wantReason: worker.VaultProbeReasonInvalid,
		},
		{
			name:       "malformed-reader-policy-is-invalid",
			probeErr:   mustAuthorizeProbeErr(t, hubvault.ProbeRequest{Path: "app/sec", ReaderPolicy: "../escape"}),
			req:        &hubpb.VaultProbeRequest{RequestId: "c-rp", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken, Path: "app/sec", ReaderPolicy: "../escape"},
			wantReason: worker.VaultProbeReasonInvalid,
		},
		{
			name:       "malformed-reader-role-is-invalid",
			probeErr:   mustAuthorizeProbeErr(t, hubvault.ProbeRequest{Path: "app/sec", ReaderAuthRole: "../escape"}),
			req:        &hubpb.VaultProbeRequest{RequestId: "c-rr", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken, Path: "app/sec", ReaderAuthRole: "../escape"},
			wantReason: worker.VaultProbeReasonInvalid,
		},
		{
			name:       "overlong-path-is-invalid",
			probeErr:   mustAuthorizeProbeErr(t, hubvault.ProbeRequest{Path: strings.Repeat("a", 513)}),
			req:        &hubpb.VaultProbeRequest{RequestId: "c-long", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken, Path: strings.Repeat("a", 513)},
			wantReason: worker.VaultProbeReasonInvalid,
		},
		{
			name:       "unparsable-deletion-time-arrives-as-unavailable",
			probeErr:   errors.New("hubvault: vault kv metadata: invalid deletion_time"),
			req:        &hubpb.VaultProbeRequest{RequestId: "c-deltime", LeaseId: liveLease.LeaseID, FencingToken: liveLease.FencingToken, Path: "app/sec"},
			wantReason: worker.VaultProbeReasonUnavailable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vault.probeFn = func(context.Context, hubstore.Repo, hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
				return hubvault.ProbeResult{}, tc.probeErr
			}
			got := sendAndRecv(tc.req)
			reason := worker.VaultProbeErrorReason(codeString(got.GetErrorCode()), got.GetErrorMessage())
			if reason != tc.wantReason {
				t.Fatalf("%s -> (%v, %q) -> reason %q, want %q", tc.name, got.GetErrorCode(), got.GetErrorMessage(), reason, tc.wantReason)
			}
		})
	}
}

// vaultAuthzResolver is a real hubvault policy resolver whose seed prefix
// admits app/ for repo "o/r", so malformed inputs fail inside the authorizer
// exactly as they do on a live hub.
func vaultAuthzResolver(t *testing.T) *hubvault.PolicyResolver {
	t.Helper()
	r, err := hubvault.NewPolicyResolver(hubvault.VaultPolicyConfig{
		ProbePolicy:      "lotan-probe",
		SeedPolicy:       "lotan-seed",
		DefaultMount:     "kv",
		DefaultAuthMount: "kubernetes",
		Repos:            map[string]hubvault.RepoVaultPolicy{"o/r": {SeedPrefixes: []string{"kv/app/"}}},
	})
	if err != nil {
		t.Fatalf("NewPolicyResolver: %v", err)
	}
	return r
}

// mustAuthorizeProbeErr returns the error the real resolver yields for req.
func mustAuthorizeProbeErr(t *testing.T, req hubvault.ProbeRequest) error {
	t.Helper()
	_, err := vaultAuthzResolver(t).AuthorizeProbe("o/r", "r", req)
	if err == nil {
		t.Fatalf("AuthorizeProbe(%+v) succeeded, want validation error", req)
	}
	return err
}

// mustAuthorizeSeedErr returns the error the real resolver yields for req.
func mustAuthorizeSeedErr(t *testing.T, req hubvault.SeedRequest) error {
	t.Helper()
	_, err := vaultAuthzResolver(t).AuthorizeSeed("o/r", "r", req)
	if err == nil {
		t.Fatalf("AuthorizeSeed(%+v) succeeded, want validation error", req)
	}
	return err
}
