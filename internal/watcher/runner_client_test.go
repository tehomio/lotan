package watcher_test

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/watcher"
)

type fakeWatcherHub struct {
	hubpb.UnimplementedHubServiceServer

	mu            sync.Mutex
	registers     []*hubpb.RegisterRequest
	authTokens    []string
	dropFirst     bool
	connectCount  atomic.Int32
	jobToDispatch chan *hubpb.WatchJob
	acks          chan *hubpb.WatchJobAck
	results       chan *hubpb.WatchJobResult
	heartbeats    chan struct{}
	capacities    chan *hubpb.WatchRunnerCapacity
}

func newFakeWatcherHub(dropFirst bool) *fakeWatcherHub {
	return &fakeWatcherHub{
		dropFirst:     dropFirst,
		jobToDispatch: make(chan *hubpb.WatchJob, 8),
		acks:          make(chan *hubpb.WatchJobAck, 8),
		results:       make(chan *hubpb.WatchJobResult, 8),
		heartbeats:    make(chan struct{}, 16),
		capacities:    make(chan *hubpb.WatchRunnerCapacity, 16),
	}
}

func (f *fakeWatcherHub) Register(ctx context.Context, req *hubpb.RegisterRequest) (*hubpb.RegisterResponse, error) {
	f.mu.Lock()
	f.registers = append(f.registers, req)
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			f.authTokens = append(f.authTokens, vals[0])
		}
	}
	f.mu.Unlock()
	return &hubpb.RegisterResponse{
		ClientId:          "cli-watcher-1",
		SessionId:         "sess-" + time.Now().UTC().Format("150405.000000"),
		ServerVersion:     "0.28.0",
		MinVersion:        "0.1.0",
		HeartbeatInterval: "100ms",
	}, nil
}

func (f *fakeWatcherHub) Connect(stream grpc.BidiStreamingServer[hubpb.ConnectRequest, hubpb.ConnectResponse]) error {
	n := f.connectCount.Add(1)
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.GetHello() == nil {
		return status.Error(codes.InvalidArgument, "expected hello")
	}
	if f.dropFirst && n == 1 {
		return status.Error(codes.Unavailable, "simulated hub restart")
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	// Forward queued WatchJobs to the runner.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case job := <-f.jobToDispatch:
				_ = stream.Send(&hubpb.ConnectResponse{
					Body: &hubpb.ConnectResponse_DispatchWatchJob{DispatchWatchJob: job},
				})
			}
		}
	}()

	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		switch b := msg.GetBody().(type) {
		case *hubpb.ConnectRequest_Heartbeat:
			select {
			case f.heartbeats <- struct{}{}:
			default:
			}
		case *hubpb.ConnectRequest_WatchRunnerCapacity:
			select {
			case f.capacities <- b.WatchRunnerCapacity:
			default:
			}
		case *hubpb.ConnectRequest_WatchJobAck:
			f.acks <- b.WatchJobAck
		case *hubpb.ConnectRequest_WatchJobResult:
			f.results <- b.WatchJobResult
		}
	}
}

type secretEchoProbe struct{}

func (secretEchoProbe) Name() string { return "echo-probe" }
func (secretEchoProbe) Probe(ctx context.Context, req watcher.ProbeRequest) (watcher.ProbeResult, error) {
	ref, _ := req.Params["secret_ref"].(string)
	val, err := req.Secrets.Resolve(ctx, ref)
	if err != nil {
		return watcher.ProbeResult{}, err
	}
	return watcher.ProbeResult{
		Status:   watcher.StatusDegraded,
		Severity: watcher.SeveritySev2,
		Summary:  "probe saw secret=" + val,
		Evidence: map[string]any{"leaked": val, "ok": true},
	}, nil
}

type stubRemediator struct {
	executed atomic.Int32
}

func (s *stubRemediator) Name() string { return "stub-rem" }
func (s *stubRemediator) PreCheck(_ context.Context, _ watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return watcher.RemediationStepResult{Passed: true, Status: watcher.StatusOK, Summary: "pre ok"}, nil
}
func (s *stubRemediator) Execute(_ context.Context, _ watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	s.executed.Add(1)
	return watcher.RemediationStepResult{Passed: true, Status: watcher.StatusOK, Summary: "exec ok"}, nil
}
func (s *stubRemediator) PostVerify(_ context.Context, _ watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return watcher.RemediationStepResult{Passed: true, Status: watcher.StatusOK, Summary: "post ok"}, nil
}

func TestRunnerClientReconnectAndWatchJobExecution(t *testing.T) {
	t.Parallel()

	lis := bufconn.Listen(1 << 20)
	t.Cleanup(func() { _ = lis.Close() })

	hub := newFakeWatcherHub(true) // drops first stream to verify reconnect
	srv := grpc.NewServer()
	hubpb.RegisterHubServiceServer(srv, hub)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	// Set up symlink-rotated local secret_ref.
	dir := t.TempDir()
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
		Address:           "passthrough:///bufnet",
		RepoName:          "tehomio/lotan",
		Host:              "runner-test-host",
		Tags:              []string{"in-cluster", "media"},
		MaxConcurrent:     4,
		Registry:          reg,
		Secrets:           resolver,
		Token:             func() string { return "worker-bearer-123" },
		BackoffMin:        20 * time.Millisecond,
		BackoffMax:        50 * time.Millisecond,
		HeartbeatInterval: 100 * time.Millisecond,
		OnConnected: func(clientID, sessionID string) {
			connected <- sessionID
		},
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	// Wait for second connection (after first is dropped).
	for i := 0; i < 2; i++ {
		select {
		case <-connected:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for runner connect #%d", i+1)
		}
	}

	// Verify heartbeat arrived.
	select {
	case <-hub.heartbeats:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runner heartbeat")
	}

	// Verify Register payload and auth metadata.
	hub.mu.Lock()
	if len(hub.registers) < 2 {
		t.Fatalf("expected >= 2 Register calls across reconnect, got %d", len(hub.registers))
	}
	regReq := hub.registers[0]
	if regReq.GetMode() != watcher.ModeWatcherRunner {
		t.Fatalf("expected mode=%q, got %q", watcher.ModeWatcherRunner, regReq.GetMode())
	}
	if regReq.GetRepoName() != "tehomio/lotan" {
		t.Fatalf("expected repo_name=tehomio/lotan, got %q", regReq.GetRepoName())
	}
	if len(hub.authTokens) == 0 || hub.authTokens[0] != "Bearer worker-bearer-123" {
		t.Fatalf("expected bearer token metadata, got %v", hub.authTokens)
	}
	hub.mu.Unlock()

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
	hub.jobToDispatch <- &hubpb.WatchJob{
		JobId:      "job-probe-1",
		Attempt:    1,
		HubRepoId:  "repo-1",
		Kind:       watcher.JobKindProbe,
		Plugin:     "echo-probe",
		TargetName: "media",
		SpecJson:   probeSpec,
		Timeout:    "5s",
	}

	select {
	case ack := <-hub.acks:
		if !ack.GetAccepted() || ack.GetJobId() != "job-probe-1" {
			t.Fatalf("unexpected ack: %+v", ack)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WatchJobAck")
	}

	select {
	case res := <-hub.results:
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
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WatchJobResult")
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
	hub.jobToDispatch <- &hubpb.WatchJob{
		JobId:      "job-rem-bad",
		Attempt:    1,
		Kind:       watcher.JobKindRemediate,
		Plugin:     "stub-rem",
		TargetName: "media",
		SpecJson:   badRemSpec,
		Timeout:    "5s",
	}
	<-hub.acks
	badRes := <-hub.results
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
	hub.jobToDispatch <- &hubpb.WatchJob{
		JobId:      "job-rem-ok",
		Attempt:    1,
		Kind:       watcher.JobKindRemediate,
		Plugin:     "stub-rem",
		TargetName: "media",
		SpecJson:   goodRemSpec,
		Timeout:    "5s",
	}
	<-hub.acks
	goodRes := <-hub.results
	if goodRes.GetStatus() != string(watcher.StatusOK) || !goodRes.GetPreCheckPassed() || !goodRes.GetPostVerifyPassed() {
		t.Fatalf("expected ok remediation with pre/post passed, got %+v", goodRes)
	}
	if rem.executed.Load() != 1 {
		t.Fatalf("expected remediator Execute called once, got %d", rem.executed.Load())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunnerClient.Run returned error on cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RunnerClient to stop")
	}
}
