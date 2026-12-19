package skilleval

import (
	"context"
	"sync"
	"time"
)

// fakeRunner is a concurrency-safe scripted Runner: it holds every trial for
// hold, answers with out, and records the specs it ran and the most trials
// it saw in flight at once.
type fakeRunner struct {
	hold time.Duration
	out  func(TrialSpec) TrialOutput

	mu          sync.Mutex
	calls       []TrialSpec
	inFlight    int
	maxInFlight int
}

func (f *fakeRunner) Run(_ context.Context, s TrialSpec) (TrialOutput, error) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	f.mu.Unlock()
	time.Sleep(f.hold)
	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()
	return f.out(s), nil
}

func (f *fakeRunner) ran() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}
