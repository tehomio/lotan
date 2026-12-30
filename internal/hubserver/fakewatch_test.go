package hubserver

import (
	"context"
	"sync"

	"github.com/tehomio/lotan/internal/hubpb"
)

// fakeWatchRouter is a WatchRouter recording the runners attached to it and
// the watch frames it receives.
type fakeWatchRouter struct {
	mu       sync.Mutex
	runners  map[string]WatchRunner
	results  []*hubpb.WatchJobResult
	capacity []*hubpb.WatchRunnerCapacity
}

func newFakeWatchRouter() *fakeWatchRouter {
	return &fakeWatchRouter{runners: map[string]WatchRunner{}}
}

func (f *fakeWatchRouter) AttachRunner(r WatchRunner) func() {
	f.mu.Lock()
	f.runners[r.ClientID] = r
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		delete(f.runners, r.ClientID)
		f.mu.Unlock()
	}
}

func (f *fakeWatchRouter) runner(clientID string) (WatchRunner, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runners[clientID]
	return r, ok
}

func (f *fakeWatchRouter) RunnerCapacity(_ context.Context, _, _ string, c *hubpb.WatchRunnerCapacity) {
	f.mu.Lock()
	f.capacity = append(f.capacity, c)
	f.mu.Unlock()
}

func (f *fakeWatchRouter) JobAck(context.Context, string, string, *hubpb.WatchJobAck) {}

func (f *fakeWatchRouter) JobResult(_ context.Context, _, _ string, r *hubpb.WatchJobResult) {
	f.mu.Lock()
	f.results = append(f.results, r)
	f.mu.Unlock()
}

func (f *fakeWatchRouter) resultCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.results)
}
