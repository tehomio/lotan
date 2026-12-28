package hubsupervisor_test

import (
	"context"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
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
	name string

	mu     sync.Mutex
	events []watcher.NotificationEvent
}

func (n *fakeNotifier) Name() string { return n.name }

func (n *fakeNotifier) Notify(_ context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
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
