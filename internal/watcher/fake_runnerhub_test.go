package watcher_test

import (
	"context"
	"sync/atomic"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/watcher"
)

// recordingWatchRouter is a hubserver.WatchRouter test double that delivers
// runner attachments and watch frames over buffered channels.
type recordingWatchRouter struct {
	attached   chan hubserver.WatchRunner
	detached   chan string
	capacities chan *hubpb.WatchRunnerCapacity
	acks       chan *hubpb.WatchJobAck
	results    chan *hubpb.WatchJobResult
}

func newRecordingWatchRouter() *recordingWatchRouter {
	return &recordingWatchRouter{
		attached:   make(chan hubserver.WatchRunner, 8),
		detached:   make(chan string, 8),
		capacities: make(chan *hubpb.WatchRunnerCapacity, 16),
		acks:       make(chan *hubpb.WatchJobAck, 8),
		results:    make(chan *hubpb.WatchJobResult, 8),
	}
}

func (r *recordingWatchRouter) AttachRunner(runner hubserver.WatchRunner) func() {
	r.attached <- runner
	return func() {
		select {
		case r.detached <- runner.SessionID:
		default:
		}
	}
}

func (r *recordingWatchRouter) RunnerCapacity(_ context.Context, _, _ string, c *hubpb.WatchRunnerCapacity) {
	select {
	case r.capacities <- c:
	default:
	}
}

func (r *recordingWatchRouter) JobAck(_ context.Context, _, _ string, a *hubpb.WatchJobAck) {
	r.acks <- a
}

func (r *recordingWatchRouter) JobResult(_ context.Context, _, _ string, res *hubpb.WatchJobResult) {
	r.results <- res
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
