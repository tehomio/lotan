package hubclient

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/worker"
)

func hubDispatchResponse() *hubpb.RegisterResponse {
	return &hubpb.RegisterResponse{
		ClientId: "c1", SessionId: "s1", ServerVersion: "dev", HeartbeatInterval: "10s",
		DispatchMode: dispatchModeHub, LeaseTtl: "5m0s", LeaseRenewInterval: "30ms", HubRepoId: "org/app",
	}
}

// kinds is the body kinds of msgs, in order, e.g. "hello", "capacity".
func kinds(msgs []*hubpb.ConnectRequest) []string {
	var out []string
	for _, m := range msgs {
		switch m.GetBody().(type) {
		case *hubpb.ConnectRequest_Hello:
			out = append(out, "hello")
		case *hubpb.ConnectRequest_Capacity:
			out = append(out, "capacity")
		case *hubpb.ConnectRequest_LeaseRenew:
			out = append(out, "renew")
		case *hubpb.ConnectRequest_LeaseReport:
			out = append(out, "report")
		case *hubpb.ConnectRequest_LeaseAck:
			out = append(out, "ack")
		case *hubpb.ConnectRequest_VaultProbe:
			out = append(out, "vault_probe")
		}
	}
	return out
}

func TestWorkerRegistersAdvertisesCapacityAndRelaysLeaseTraffic(t *testing.T) {
	hub := newFakeDispatchHub(hubDispatchResponse())
	addr := serveFakeHub(t, hub, "")
	w := newFakeWorker()
	w.renew = []string{"lease-1"}
	stateDir := t.TempDir()
	runWorkerClient(t, addr, w, stateDir, &lines{})

	waitFor(t, "capacity after hello", func() bool {
		k := kinds(hub.messages())
		return len(k) >= 2 && k[0] == "hello" && k[1] == "capacity"
	})
	if id, err := LoadHubRepoID(stateDir); err != nil || id != "org/app" {
		t.Errorf("recorded hub repo id = %q (%v), want org/app", id, err)
	}

	hub.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_DispatchLease{DispatchLease: &hubpb.DispatchLease{LeaseId: "lease-1", BeadId: "t-1"}}}
	hub.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_AbortLease{AbortLease: &hubpb.AbortLease{LeaseId: "lease-0", Reason: "expired"}}}
	hub.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_LeaseRenewed{LeaseRenewed: &hubpb.LeaseRenewed{LeaseId: "lease-9"}}}
	waitFor(t, "lease traffic handed to the worker", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.leases) == 1 && len(w.aborts) == 1 && len(w.renewed) == 1
	})

	w.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseAck{LeaseAck: &hubpb.LeaseAck{LeaseId: "lease-1", Accepted: true}}})
	waitFor(t, "the ack and a renewal of the held lease", func() bool {
		var renewed bool
		for _, m := range hub.messages() {
			if r := m.GetLeaseRenew(); r != nil && slices.Equal(r.GetLeaseIds(), []string{"lease-1"}) {
				renewed = true
			}
		}
		return renewed && slices.Contains(kinds(hub.messages()), "ack")
	})
}

func TestWorkerDeliversReportsQueuedWhileTheHubWasDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	w := newFakeWorker()
	w.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseReport{LeaseReport: &hubpb.LeaseReport{
		LeaseId: "lease-1", FencingToken: 2, Outcome: "completed",
	}}})
	warns := &lines{}
	runWorkerClient(t, addr, w, t.TempDir(), warns)
	waitFor(t, "the unreachable warning", func() bool {
		return slices.ContainsFunc(warns.all(), func(s string) bool { return strings.Contains(s, "unreachable") })
	})

	hub := newFakeDispatchHub(hubDispatchResponse())
	serveFakeHub(t, hub, addr)

	waitFor(t, "the queued report after hello and capacity", func() bool {
		return slices.Equal(kinds(hub.messages()), []string{"hello", "capacity", "report"})
	})
}

func TestWorkerStaysIdleWhenTheHubDoesNotDispatch(t *testing.T) {
	resp := hubDispatchResponse()
	resp.DispatchMode, resp.HubRepoId = "", ""
	hub := newFakeDispatchHub(resp)
	addr := serveFakeHub(t, hub, "")
	w := newFakeWorker()
	w.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseReport{LeaseReport: &hubpb.LeaseReport{LeaseId: "lease-1"}}})
	warns := &lines{}
	runWorkerClient(t, addr, w, t.TempDir(), warns)

	waitFor(t, "the no-dispatch warning", func() bool {
		return slices.ContainsFunc(warns.all(), func(s string) bool { return strings.Contains(s, "does not dispatch") })
	})
	if k := kinds(hub.messages()); slices.Contains(k, "capacity") || slices.Contains(k, "report") {
		t.Errorf("sent %v to a hub that does not dispatch; want no capacity and no report", k)
	}
}

func TestWorkerVaultProbeRoundTripStampsAuthoritativeFencingToken(t *testing.T) {
	hub := newFakeDispatchHub(hubDispatchResponse())
	var gotReq *hubpb.VaultProbeRequest
	hub.onVaultProbe = func(req *hubpb.VaultProbeRequest) *hubpb.VaultProbeResponse {
		gotReq = req
		return &hubpb.VaultProbeResponse{
			RequestId:      req.GetRequestId(),
			Verdict:        "present",
			Mount:          req.GetMount(),
			Path:           req.GetPath(),
			SecretExists:   true,
			CurrentVersion: 4,
			KeysChecked:    true,
			Keys:           []string{"private_key", "public_key"},
			ReaderChecked:  true,
			ReaderExists:   true,
			ReaderAllowed:  true,
			Source:         "mechanical",
		}
	}
	addr := serveFakeHub(t, hub, "")
	runDir := t.TempDir()
	w := newFakeWorker()
	w.heldDirs = []worker.HeldLeaseDir{{
		LeaseID:      "lease-1",
		FencingToken: 7,
		RunID:        "run-1",
		RunDir:       runDir,
	}}
	runWorkerClient(t, addr, w, t.TempDir(), &lines{}, func(o *Options) {
		o.vaultProbeScanInterval = 2 * time.Millisecond
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{
		LeaseID:         "lease-1",
		SecretID:        "jellyfin-ssh",
		Mount:           "kv",
		Path:            "jellyfin/rffmpeg-ssh",
		CheckKeys:       true,
		RequiredKeys:    []string{"private_key", "public_key"},
		ReaderPolicy:    "vso-jellyfin",
		ReaderAuthRole:  "jellyfin",
		ReaderAuthMount: "kubernetes",
	}, 2*time.Millisecond)
	if err != nil {
		t.Fatalf("RequestVaultProbe: %v", err)
	}
	if resp.ErrorCode != "" {
		t.Fatalf("unexpected error response: %+v", resp)
	}
	if resp.Result.Verdict != "present" || !resp.Result.SecretExists || resp.Result.CurrentVersion != 4 || !slices.Equal(resp.Result.Keys, []string{"private_key", "public_key"}) || resp.Result.Source != "mechanical" {
		t.Fatalf("unexpected result: %+v", resp.Result)
	}
	if gotReq == nil {
		t.Fatal("hub did not receive VaultProbeRequest")
	}
	if gotReq.GetLeaseId() != "lease-1" || gotReq.GetFencingToken() != 7 {
		t.Fatalf("hub received lease=(%q, %d), want (lease-1, 7)", gotReq.GetLeaseId(), gotReq.GetFencingToken())
	}
	if gotReq.GetSecretId() != "jellyfin-ssh" || gotReq.GetReaderPolicy() != "vso-jellyfin" || gotReq.GetReaderAuthRole() != "jellyfin" || gotReq.GetReaderAuthMount() != "kubernetes" {
		t.Fatalf("hub received wrong probe fields: %+v", gotReq)
	}
}

func TestWorkerVaultProbeRefusesMismatchedLeaseIDWithoutContactingHub(t *testing.T) {
	hub := newFakeDispatchHub(hubDispatchResponse())
	addr := serveFakeHub(t, hub, "")
	runDir := t.TempDir()
	w := newFakeWorker()
	w.heldDirs = []worker.HeldLeaseDir{{
		LeaseID:      "lease-1",
		FencingToken: 7,
		RunID:        "run-1",
		RunDir:       runDir,
	}}
	runWorkerClient(t, addr, w, t.TempDir(), &lines{}, func(o *Options) {
		o.vaultProbeScanInterval = 2 * time.Millisecond
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{
		LeaseID: "lease-forged",
		Path:    "jellyfin/rffmpeg-ssh",
	}, 2*time.Millisecond)
	if err != nil {
		t.Fatalf("RequestVaultProbe: %v", err)
	}
	if resp.ErrorCode != "refused" || resp.Reason != worker.VaultProbeReasonRefused {
		t.Fatalf("ErrorCode=%q Reason=%q, want refused/refused (resp=%+v)", resp.ErrorCode, resp.Reason, resp)
	}
	if slices.Contains(kinds(hub.messages()), "vault_probe") {
		t.Fatalf("mismatched lease_id reached the hub: %v", kinds(hub.messages()))
	}
}

func TestWorkerVaultProbeWritesErrorOnHubDisconnect(t *testing.T) {
	hub := newFakeDispatchHub(hubDispatchResponse())
	hub.onVaultProbe = func(*hubpb.VaultProbeRequest) *hubpb.VaultProbeResponse {
		select {
		case hub.drop <- struct{}{}:
		default:
		}
		return nil
	}
	addr := serveFakeHub(t, hub, "")
	runDir := t.TempDir()
	w := newFakeWorker()
	w.heldDirs = []worker.HeldLeaseDir{{
		LeaseID:      "lease-1",
		FencingToken: 3,
		RunID:        "run-1",
		RunDir:       runDir,
	}}
	runWorkerClient(t, addr, w, t.TempDir(), &lines{}, func(o *Options) {
		o.vaultProbeScanInterval = 2 * time.Millisecond
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{
		LeaseID: "lease-1",
		Path:    "jellyfin/rffmpeg-ssh",
	}, 2*time.Millisecond)
	if err != nil {
		t.Fatalf("RequestVaultProbe: %v", err)
	}
	if resp.ErrorCode != "unavailable" || resp.Reason != worker.VaultProbeReasonUnavailable {
		t.Fatalf("ErrorCode=%q Reason=%q, want unavailable/unavailable on disconnect (resp=%+v)", resp.ErrorCode, resp.Reason, resp)
	}
}

func TestWorkerVaultProbeWritesErrorOnHubTimeout(t *testing.T) {
	hub := newFakeDispatchHub(hubDispatchResponse())
	addr := serveFakeHub(t, hub, "")
	runDir := t.TempDir()
	w := newFakeWorker()
	w.heldDirs = []worker.HeldLeaseDir{{
		LeaseID:      "lease-1",
		FencingToken: 3,
		RunID:        "run-1",
		RunDir:       runDir,
	}}
	runWorkerClient(t, addr, w, t.TempDir(), &lines{}, func(o *Options) {
		o.vaultProbeScanInterval = 2 * time.Millisecond
		o.vaultProbeTimeout = 30 * time.Millisecond
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{
		LeaseID: "lease-1",
		Path:    "jellyfin/rffmpeg-ssh",
	}, 2*time.Millisecond)
	if err != nil {
		t.Fatalf("RequestVaultProbe: %v", err)
	}
	if resp.ErrorCode != "unavailable" || resp.Reason != worker.VaultProbeReasonUnavailable || !strings.Contains(resp.ErrorMessage, "timed out") {
		t.Fatalf("resp = %+v, want unavailable/unavailable timeout error", resp)
	}
}

func TestWorkerVaultProbeRelayPopulatesStableReasons(t *testing.T) {
	cases := []struct {
		name       string
		code       hubpb.ErrorCode
		msg        string
		wantReason string
	}{
		{"not-configured", hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "vault is not configured on this hub", worker.VaultProbeReasonNotConfigured},
		{"path-not-allowed", hubpb.ErrorCode_ERROR_CODE_REFUSED, "hubvault: vault path is not allowed for repository", worker.VaultProbeReasonPathNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := newFakeDispatchHub(hubDispatchResponse())
			hub.onVaultProbe = func(req *hubpb.VaultProbeRequest) *hubpb.VaultProbeResponse {
				return &hubpb.VaultProbeResponse{
					RequestId:    req.GetRequestId(),
					ErrorCode:    tc.code,
					ErrorMessage: tc.msg,
				}
			}
			addr := serveFakeHub(t, hub, "")
			runDir := t.TempDir()
			w := newFakeWorker()
			w.heldDirs = []worker.HeldLeaseDir{{
				LeaseID:      "lease-1",
				FencingToken: 3,
				RunID:        "run-1",
				RunDir:       runDir,
			}}
			runWorkerClient(t, addr, w, t.TempDir(), &lines{}, func(o *Options) {
				o.vaultProbeScanInterval = 2 * time.Millisecond
			})

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			resp, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{
				LeaseID: "lease-1",
				Path:    "jellyfin/rffmpeg-ssh",
			}, 2*time.Millisecond)
			if err != nil {
				t.Fatalf("RequestVaultProbe: %v", err)
			}
			if resp.Reason != tc.wantReason {
				t.Fatalf("Reason = %q, want %q (resp=%+v)", resp.Reason, tc.wantReason, resp)
			}
		})
	}
}

func TestWorkerLeaseRenewCarriesVaultTokenExpiriesAndRelaysRefreshedToken(t *testing.T) {
	hub := newFakeDispatchHub(hubDispatchResponse())
	addr := serveFakeHub(t, hub, "")
	w := newFakeWorker()
	w.renew = []string{"lease-1", "lease-2"}
	w.vaultExpiries = map[string]string{
		"lease-1": "2026-12-01T13:00:00Z",
	}
	runWorkerClient(t, addr, w, t.TempDir(), &lines{})

	waitFor(t, "LeaseRenew with vault_token_expires_at", func() bool {
		for _, m := range hub.messages() {
			r := m.GetLeaseRenew()
			if r == nil {
				continue
			}
			if slices.Equal(r.GetLeaseIds(), []string{"lease-1", "lease-2"}) &&
				r.GetVaultTokenExpiresAt()["lease-1"] == "2026-12-01T13:00:00Z" &&
				len(r.GetVaultTokenExpiresAt()) == 1 {
				return true
			}
		}
		return false
	})

	hub.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_LeaseRenewed{LeaseRenewed: &hubpb.LeaseRenewed{
		LeaseId:      "lease-1",
		FencingToken: 3,
		Valid:        true,
		VaultToken: &hubpb.LeaseVaultToken{
			Token:     "hvs.refreshed-token",
			Address:   "https://vault.example:8200",
			ExpiresAt: "2026-12-01T14:00:00Z",
		},
	}}}

	waitFor(t, "LeaseRenewed with refreshed vault_token reaches worker", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, r := range w.renewed {
			if r.GetLeaseId() == "lease-1" && r.GetValid() &&
				r.GetVaultToken().GetToken() == "hvs.refreshed-token" &&
				r.GetVaultToken().GetExpiresAt() == "2026-12-01T14:00:00Z" {
				return true
			}
		}
		return false
	})
}
