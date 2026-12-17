package supervisorflows

import (
	"context"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// FakeFlow is a scripted Flow for tests of the registry and of the runner
// that drives it. The zero value is an enabled, periodic-less flow that
// returns no exceptions.
type FakeFlow struct {
	FlowName string
	// Disabled turns Enabled off.
	Disabled bool
	// Every is the Interval; 0 makes the flow explicit-only.
	Every time.Duration

	mu     sync.Mutex
	result []WakeException
	err    error
	envs   []Env
	// Ticked receives a value after every Tick when non-nil; give it room.
	Ticked chan struct{}
	// Hook, when set, runs inside Tick before it returns its script.
	Hook func(ctx context.Context, env Env)
}

// Set scripts what the next Ticks return.
func (f *FakeFlow) Set(err error, excs ...WakeException) {
	f.mu.Lock()
	f.result, f.err = excs, err
	f.mu.Unlock()
}

// Envs returns the Env of every Tick so far.
func (f *FakeFlow) Envs() []Env {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Env(nil), f.envs...)
}

// Name implements Flow.
func (f *FakeFlow) Name() string { return f.FlowName }

// Enabled implements Flow.
func (f *FakeFlow) Enabled(config.Supervisor) bool { return !f.Disabled }

// Interval implements Flow.
func (f *FakeFlow) Interval(config.Supervisor) time.Duration { return f.Every }

// Tick implements Flow.
func (f *FakeFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	if f.Hook != nil {
		f.Hook(ctx, env)
	}
	f.mu.Lock()
	f.envs = append(f.envs, env)
	excs, err := append([]WakeException(nil), f.result...), f.err
	f.mu.Unlock()
	if f.Ticked != nil {
		f.Ticked <- struct{}{}
	}
	return excs, err
}

// MemCounters is an in-memory Counters.
type MemCounters struct {
	mu sync.Mutex
	m  map[string]int
}

// Get implements Counters.
func (c *MemCounters) Get(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[key]
}

// Add implements Counters.
func (c *MemCounters) Add(key string, delta int) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]int{}
	}
	c.m[key] += delta
	return c.m[key], nil
}
