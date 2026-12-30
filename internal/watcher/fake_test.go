package watcher_test

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/watcher"
)

type stubPlugin struct {
	name       string
	runnerOnly bool
}

func (s stubPlugin) Name() string     { return s.name }
func (s stubPlugin) RunnerOnly() bool { return s.runnerOnly }
func (s stubPlugin) Probe(context.Context, watcher.ProbeRequest) (watcher.ProbeResult, error) {
	return watcher.ProbeResult{Status: watcher.StatusOK, Summary: "ok"}, nil
}
func (s stubPlugin) QueryChanges(context.Context, watcher.ChangeQueryRequest) (watcher.ChangeQueryResult, error) {
	return watcher.ChangeQueryResult{Summary: "ok"}, nil
}

type fakeHostResolver struct {
	ips []netip.Addr
}

func (f fakeHostResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return f.ips, nil
}

type fakeProbePlugin struct {
	name    string
	status  watcher.Status
	result  *watcher.ProbeResult
	err     error
	onProbe func()
}

func (f *fakeProbePlugin) Name() string     { return f.name }
func (f *fakeProbePlugin) RunnerOnly() bool { return false }
func (f *fakeProbePlugin) Probe(context.Context, watcher.ProbeRequest) (watcher.ProbeResult, error) {
	if f.onProbe != nil {
		f.onProbe()
	}
	if f.err != nil {
		return watcher.ProbeResult{}, f.err
	}
	if f.result != nil {
		return *f.result, nil
	}
	return watcher.ProbeResult{Status: f.status, Summary: string(f.status)}, nil
}

type fakeSilencePlugin struct {
	name     string
	silenced bool
	reason   string
}

func (f *fakeSilencePlugin) Name() string     { return f.name }
func (f *fakeSilencePlugin) RunnerOnly() bool { return false }
func (f *fakeSilencePlugin) CheckSilence(context.Context, watcher.SilenceQueryRequest) (watcher.SilenceResult, error) {
	return watcher.SilenceResult{Silenced: f.silenced, Reason: f.reason}, nil
}

type fakeRemediationPlugin struct {
	name     string
	executed atomic.Int32
}

func (f *fakeRemediationPlugin) Name() string     { return f.name }
func (f *fakeRemediationPlugin) RunnerOnly() bool { return false }
func (f *fakeRemediationPlugin) PreCheck(context.Context, watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return watcher.RemediationStepResult{Passed: true, Status: watcher.StatusOK, Summary: "pre ok"}, nil
}
func (f *fakeRemediationPlugin) Execute(context.Context, watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	f.executed.Add(1)
	return watcher.RemediationStepResult{Passed: true, Status: watcher.StatusOK, Summary: "exec ok"}, nil
}
func (f *fakeRemediationPlugin) PostVerify(context.Context, watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return watcher.RemediationStepResult{Passed: true, Status: watcher.StatusOK, Summary: "post ok"}, nil
}

type fakeNotifierPlugin struct {
	name   string
	mu     sync.Mutex
	events []watcher.NotificationEvent
}

func (f *fakeNotifierPlugin) Name() string     { return f.name }
func (f *fakeNotifierPlugin) RunnerOnly() bool { return false }
func (f *fakeNotifierPlugin) Notify(_ context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, req.Event)
	return watcher.NotifyResult{Delivered: true, StatusCode: 200, Summary: "ok"}, nil
}

func (f *fakeNotifierPlugin) countKind(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, ev := range f.events {
		if ev.EventKind == kind {
			n++
		}
	}
	return n
}

type fakeResolveOnApproveStore struct {
	hubstore.Store
	resolveAt  time.Time
	resolveErr error
}

func (f *fakeResolveOnApproveStore) TransitionIncidentAction(
	ctx context.Context,
	expectedStatus string,
	a hubstore.IncidentAction,
) (bool, error) {
	claimed, err := f.Store.TransitionIncidentAction(ctx, expectedStatus, a)
	if err != nil || !claimed {
		return claimed, err
	}
	if expectedStatus == "pending_approval" && a.Status == "approved" {
		_, f.resolveErr = f.ResolveIncident(ctx, a.IncidentID, "watcher-standalone", "check recovered", f.resolveAt)
	}
	return claimed, nil
}
