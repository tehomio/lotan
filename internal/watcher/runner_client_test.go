package watcher_test

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/watcher"
)

func startRealWatcherHub(t *testing.T, opts hubserver.Options) (addr string, stop func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := hubserver.New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, lis) }()
	var stopped atomic.Bool
	stopFn := func() {
		if !stopped.CompareAndSwap(false, true) {
			return
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("hubserver.Serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for hubserver.Serve to stop")
		}
	}
	t.Cleanup(stopFn)
	return lis.Addr().String(), stopFn
}

func waitRecv[T any](t *testing.T, ch <-chan T, timeout time.Duration, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", desc)
		var zero T
		return zero
	}
}

func TestRunnerClientReconnectAndWatchJobExecution(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(dir, "hub.sqlite"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	workerToken, _, err := hubserver.MintToken(ctx, st, "watcher-runner-1", hubserver.RoleWorker, []string{"tehomio/lotan"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	router := newRecordingWatchRouter()
	hubOpts := hubserver.Options{
		Store:             st,
		StrictWorkerAuth:  true,
		Watch:             router,
		HeartbeatInterval: 100 * time.Millisecond,
	}

	addr1, stopHub1 := startRealWatcherHub(t, hubOpts)
	var activeAddr atomic.Pointer[string]
	activeAddr.Store(&addr1)

	// Set up a local secret_ref backed by a symlinked file.
	secretTarget := filepath.Join(dir, "secret-v1")
	if err := os.WriteFile(secretTarget, []byte("super-secret-token-xyz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretLink := filepath.Join(dir, "api-key")
	if err := os.Symlink(secretTarget, secretLink); err != nil {
		t.Fatal(err)
	}
	resolver, err := watcher.NewSecretResolver(map[string]watcher.SecretSource{
		"target_api_key": {File: secretLink},
	})
	if err != nil {
		t.Fatal(err)
	}

	reg := watcher.NewRegistry()
	if err := reg.Register(secretEchoProbe{}); err != nil {
		t.Fatal(err)
	}
	rem := &stubRemediator{}
	if err := reg.Register(rem); err != nil {
		t.Fatal(err)
	}

	connected := make(chan string, 4)
	client, err := watcher.NewRunnerClient(watcher.RunnerClientOptions{
		Address:           "passthrough:///hub-test",
		RepoName:          "tehomio/lotan",
		Host:              "runner-test-host",
		Tags:              []string{"in-cluster", "media"},
		MaxConcurrent:     4,
		Registry:          reg,
		Secrets:           resolver,
		Token:             func() string { return workerToken },
		BackoffMin:        20 * time.Millisecond,
		BackoffMax:        50 * time.Millisecond,
		HeartbeatInterval: 100 * time.Millisecond,
		OnConnected: func(_, sessionID string) {
			connected <- sessionID
		},
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(func(dialCtx context.Context, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dialCtx, "tcp", *activeAddr.Load())
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	// Wait for initial attach against hub #1 and assert registered metadata.
	runner1 := waitRecv(t, router.attached, 5*time.Second, "initial AttachRunner")
	_ = waitRecv(t, connected, 5*time.Second, "initial OnConnected")
	if runner1.Mode != watcher.ModeWatcherRunner {
		t.Fatalf("expected mode=%q, got %q", watcher.ModeWatcherRunner, runner1.Mode)
	}
	if runner1.RepoName != "tehomio/lotan" {
		t.Fatalf("expected repo_name=tehomio/lotan, got %q", runner1.RepoName)
	}
	if !slices.Equal(runner1.Capabilities.GetTags(), []string{"in-cluster", "media"}) {
		t.Fatalf("unexpected tags: %v", runner1.Capabilities.GetTags())
	}
	plugins := runner1.Capabilities.GetPlugins()
	if !slices.Contains(plugins, "echo-probe") || !slices.Contains(plugins, "stub-rem") {
		t.Fatalf("expected echo-probe and stub-rem in plugins, got %v", plugins)
	}

	// Simulate hub restart: start hub #2 on a fresh listener, switch dialer, stop hub #1.
	addr2, stopHub2 := startRealWatcherHub(t, hubOpts)
	activeAddr.Store(&addr2)
	stopHub1()

	runner2 := waitRecv(t, router.attached, 5*time.Second, "reconnected AttachRunner")
	_ = waitRecv(t, connected, 5*time.Second, "reconnected OnConnected")
	if runner2.Mode != watcher.ModeWatcherRunner || runner2.RepoName != "tehomio/lotan" {
		t.Fatalf("unexpected reconnected runner: mode=%q repo=%q", runner2.Mode, runner2.RepoName)
	}
	if runner2.SessionID == runner1.SessionID {
		t.Fatalf("expected new session ID after hub restart, got same %q", runner2.SessionID)
	}

	// Verify capacity frame arrives on the reconnected hub.
	_ = waitRecv(t, router.capacities, 3*time.Second, "WatchRunnerCapacity")

	// Dispatch a probe WatchJob using secret_ref and verify scrubbing.
	probeSpec, err := (watcher.JobSpec{
		Check:     "test_check",
		Service:   "media",
		SecretRef: "target_api_key",
		Params:    map[string]any{"secret_ref": "target_api_key"},
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := runner2.Send(&hubpb.ConnectResponse{
		Body: &hubpb.ConnectResponse_DispatchWatchJob{
			DispatchWatchJob: &hubpb.WatchJob{
				JobId:      "job-probe-1",
				Attempt:    1,
				HubRepoId:  "repo-1",
				Kind:       watcher.JobKindProbe,
				Plugin:     "echo-probe",
				TargetName: "media",
				SpecJson:   probeSpec,
				Timeout:    "5s",
			},
		},
	}); err != nil {
		t.Fatalf("Send probe job: %v", err)
	}

	ack := waitRecv(t, router.acks, 3*time.Second, "probe WatchJobAck")
	if !ack.GetAccepted() || ack.GetJobId() != "job-probe-1" {
		t.Fatalf("unexpected ack: %+v", ack)
	}

	res := waitRecv(t, router.results, 3*time.Second, "probe WatchJobResult")
	if res.GetJobId() != "job-probe-1" || res.GetStatus() != string(watcher.StatusDegraded) {
		t.Fatalf("unexpected probe result: %+v", res)
	}
	if strings.Contains(res.GetSummary(), "super-secret-token-xyz") || strings.Contains(res.GetEvidenceJson(), "super-secret-token-xyz") {
		t.Fatalf("raw secret leaked in WatchJobResult: summary=%q evidence=%q", res.GetSummary(), res.GetEvidenceJson())
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(res.GetEvidenceJson()), &ev); err != nil {
		t.Fatalf("evidence_json is not valid JSON: %v", err)
	}

	// Dispatch a remediation WatchJob with shell metacharacter -> must fail closed!
	badRemSpec, err := (watcher.JobSpec{
		Action: "sync",
		Params: map[string]any{"id": "abc;rm -rf /"},
		AllowedParams: watcher.ParamSchema{
			"id": {Type: watcher.ParamTypeString, Required: true, Pattern: "^[a-z0-9]+$"},
		},
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := runner2.Send(&hubpb.ConnectResponse{
		Body: &hubpb.ConnectResponse_DispatchWatchJob{
			DispatchWatchJob: &hubpb.WatchJob{
				JobId:      "job-rem-bad",
				Attempt:    1,
				Kind:       watcher.JobKindRemediate,
				Plugin:     "stub-rem",
				TargetName: "media",
				SpecJson:   badRemSpec,
				Timeout:    "5s",
			},
		},
	}); err != nil {
		t.Fatalf("Send bad remediation job: %v", err)
	}
	badAck := waitRecv(t, router.acks, 3*time.Second, "bad remediation WatchJobAck")
	if !badAck.GetAccepted() || badAck.GetJobId() != "job-rem-bad" {
		t.Fatalf("unexpected bad-rem ack: %+v", badAck)
	}
	badRes := waitRecv(t, router.results, 3*time.Second, "bad remediation WatchJobResult")
	if badRes.GetStatus() != string(watcher.StatusRefused) {
		t.Fatalf("expected refused status for bad params, got %q", badRes.GetStatus())
	}
	if rem.executed.Load() != 0 {
		t.Fatalf("remediator should not have executed on bad params")
	}

	// Dispatch a valid remediation WatchJob -> PreCheck, Execute, PostVerify succeed.
	goodRemSpec, err := (watcher.JobSpec{
		Action: "sync",
		Params: map[string]any{"id": "abc123"},
		AllowedParams: watcher.ParamSchema{
			"id": {Type: watcher.ParamTypeString, Required: true, Pattern: "^[a-z0-9]+$"},
		},
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := runner2.Send(&hubpb.ConnectResponse{
		Body: &hubpb.ConnectResponse_DispatchWatchJob{
			DispatchWatchJob: &hubpb.WatchJob{
				JobId:      "job-rem-ok",
				Attempt:    1,
				Kind:       watcher.JobKindRemediate,
				Plugin:     "stub-rem",
				TargetName: "media",
				SpecJson:   goodRemSpec,
				Timeout:    "5s",
			},
		},
	}); err != nil {
		t.Fatalf("Send good remediation job: %v", err)
	}
	goodAck := waitRecv(t, router.acks, 3*time.Second, "good remediation WatchJobAck")
	if !goodAck.GetAccepted() || goodAck.GetJobId() != "job-rem-ok" {
		t.Fatalf("unexpected good-rem ack: %+v", goodAck)
	}
	goodRes := waitRecv(t, router.results, 3*time.Second, "good remediation WatchJobResult")
	if goodRes.GetStatus() != string(watcher.StatusOK) || !goodRes.GetPreCheckPassed() || !goodRes.GetPostVerifyPassed() {
		t.Fatalf("expected ok remediation with pre/post passed, got %+v", goodRes)
	}
	if rem.executed.Load() != 1 {
		t.Fatalf("expected remediator Execute called once, got %d", rem.executed.Load())
	}

	cancel()
	if err := waitRecv(t, done, 3*time.Second, "RunnerClient.Run shutdown"); err != nil {
		t.Fatalf("RunnerClient.Run returned error on cancel: %v", err)
	}
	stopHub2()
}

func TestRunnerClientPromotesStorageFaultProbeToSev1(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(t.TempDir(), "hub.sqlite"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	workerToken, _, err := hubserver.MintToken(ctx, st, "watcher-runner-sev1", hubserver.RoleWorker, []string{"tehomio/lotan"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	router := newRecordingWatchRouter()
	addr, stopHub := startRealWatcherHub(t, hubserver.Options{
		Store:             st,
		StrictWorkerAuth:  true,
		Watch:             router,
		HeartbeatInterval: 100 * time.Millisecond,
	})
	defer stopHub()

	reg := watcher.NewRegistry()
	if err := reg.Register(&fakeProbePlugin{
		name:   "pbs-probe",
		status: watcher.StatusFailing,
		result: &watcher.ProbeResult{
			Status:   watcher.StatusFailing,
			Severity: watcher.SeveritySev3,
			Summary:  "backup stale",
			Evidence: map[string]any{"alertname": "PbsBackupStale"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	client, err := watcher.NewRunnerClient(watcher.RunnerClientOptions{
		Address:           addr,
		RepoName:          "tehomio/lotan",
		Host:              "runner-sev1-host",
		MaxConcurrent:     2,
		Registry:          reg,
		Token:             func() string { return workerToken },
		BackoffMin:        20 * time.Millisecond,
		BackoffMax:        50 * time.Millisecond,
		HeartbeatInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	runner := waitRecv(t, router.attached, 5*time.Second, "AttachRunner")
	spec, err := (watcher.JobSpec{Check: "pbs_backup", Service: "pbs"}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Send(&hubpb.ConnectResponse{
		Body: &hubpb.ConnectResponse_DispatchWatchJob{
			DispatchWatchJob: &hubpb.WatchJob{
				JobId:      "job-pbs-stale",
				Attempt:    1,
				HubRepoId:  "repo-1",
				Kind:       watcher.JobKindProbe,
				Plugin:     "pbs-probe",
				TargetName: "pbs",
				SpecJson:   spec,
				Timeout:    "5s",
			},
		},
	}); err != nil {
		t.Fatalf("Send probe job: %v", err)
	}

	ack := waitRecv(t, router.acks, 3*time.Second, "WatchJobAck")
	if !ack.GetAccepted() || ack.GetJobId() != "job-pbs-stale" {
		t.Fatalf("unexpected ack: %+v", ack)
	}
	res := waitRecv(t, router.results, 3*time.Second, "WatchJobResult")
	if res.GetJobId() != "job-pbs-stale" || res.GetSeverity() != string(watcher.SeveritySev1) {
		t.Fatalf("probe result = %+v, want severity %q", res, watcher.SeveritySev1)
	}

	cancel()
	if err := waitRecv(t, done, 3*time.Second, "RunnerClient.Run shutdown"); err != nil {
		t.Fatalf("RunnerClient.Run returned error on cancel: %v", err)
	}
}
