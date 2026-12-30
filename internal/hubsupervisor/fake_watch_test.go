package hubsupervisor_test

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/watcher"
)

// fakeClock is an injected clock tests advance by hand.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fakeWatchRunner is one Connect stream attached to a WatchDispatcher: it
// keeps every message the hub sends it.
type fakeWatchRunner struct {
	clientID, session string
	detach            func()

	mu   sync.Mutex
	msgs []*hubpb.ConnectResponse
}

func attachWatchRunner(d *hubsupervisor.WatchDispatcher, clientID, repoName string, tags, plugins []string) *fakeWatchRunner {
	r := &fakeWatchRunner{clientID: clientID, session: clientID + "-s1"}
	r.detach = d.AttachRunner(hubserver.WatchRunner{
		ClientID: clientID, SessionID: r.session, Mode: "watcher-runner", RepoName: repoName, Host: clientID,
		Capabilities: &hubpb.WatchRunnerCapabilities{Plugins: plugins, Tags: tags, MaxConcurrent: 8},
		Send: func(msg *hubpb.ConnectResponse) error {
			r.mu.Lock()
			r.msgs = append(r.msgs, msg)
			r.mu.Unlock()
			return nil
		},
	})
	return r
}

// jobs are the WatchJobs sent to the runner, optionally of one kind.
func (r *fakeWatchRunner) jobs(kind string) []*hubpb.WatchJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*hubpb.WatchJob
	for _, m := range r.msgs {
		if j := m.GetDispatchWatchJob(); j != nil && (kind == "" || j.GetKind() == kind) {
			out = append(out, j)
		}
	}
	return out
}

func (r *fakeWatchRunner) aborts() []*hubpb.AbortWatchJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*hubpb.AbortWatchJob
	for _, m := range r.msgs {
		if a := m.GetAbortWatchJob(); a != nil {
			out = append(out, a)
		}
	}
	return out
}

// fakeNotifier is a NotifierPlugin recording every delivered event.
type fakeNotifier struct {
	name     string
	onNotify func(context.Context, watcher.NotifyRequest)

	mu     sync.Mutex
	events []watcher.NotificationEvent
}

func (n *fakeNotifier) Name() string { return n.name }

func (n *fakeNotifier) Notify(ctx context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
	if n.onNotify != nil {
		n.onNotify(ctx, req)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, req.Event)
	return watcher.NotifyResult{Delivered: true, Summary: "ok"}, nil
}

func (n *fakeNotifier) got(kind string) []watcher.NotificationEvent {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []watcher.NotificationEvent
	for _, e := range n.events {
		if kind == "" || e.EventKind == kind {
			out = append(out, e)
		}
	}
	return out
}

// resolveFailingStore fails every incident resolution.
type resolveFailingStore struct{ hubstore.Store }

var errResolveDown = errors.New("store down")

func (resolveFailingStore) ResolveIncident(context.Context, string, string, string, time.Time) (hubstore.Incident, error) {
	return hubstore.Incident{}, errResolveDown
}

// fakeApprovalsHook is the WatcherCoordinatorOptions.OnApprovalsChange hook
// of a test that builds the coordinator before its server: bind sets the
// publisher once the server exists, as hubcmd's late-read srv does.
type fakeApprovalsHook struct {
	mu sync.Mutex
	fn func(hubRepoID string)
}

func (f *fakeApprovalsHook) bind(fn func(hubRepoID string)) {
	f.mu.Lock()
	f.fn = fn
	f.mu.Unlock()
}

func (f *fakeApprovalsHook) changed(hubRepoID string) {
	f.mu.Lock()
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		fn(hubRepoID)
	}
}
