package worker

import (
	"context"
	"sync"
	"time"
)

type fakeACPSession struct {
	mu           sync.Mutex
	pid          int
	exitCode     int
	startErr     error
	promptErr    error
	steerErr     error
	abortErr     error
	closeErr     error
	prompts      []string
	steers       []string
	abortCount   int
	abortCtxLive bool
	closeCount   int
	closeCtxLive bool

	events     chan ACPEvent
	startedCh  chan struct{}
	promptedCh chan string
	steeredCh  chan string
	abortedCh  chan struct{}
	closedCh   chan struct{}
}

func newFakeACPSession(pid int) *fakeACPSession {
	return &fakeACPSession{
		pid:        pid,
		events:     make(chan ACPEvent, 32),
		startedCh:  make(chan struct{}, 1),
		promptedCh: make(chan string, 8),
		steeredCh:  make(chan string, 16),
		abortedCh:  make(chan struct{}, 4),
		closedCh:   make(chan struct{}, 4),
	}
}

func (f *fakeACPSession) Start(_ context.Context) error {
	if f.startErr != nil {
		return f.startErr
	}
	select {
	case f.startedCh <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakeACPSession) Prompt(_ context.Context, text string) error {
	if f.promptErr != nil {
		return f.promptErr
	}
	f.mu.Lock()
	f.prompts = append(f.prompts, text)
	f.mu.Unlock()
	select {
	case f.promptedCh <- text:
	default:
	}
	return nil
}

func (f *fakeACPSession) Steer(_ context.Context, text string) error {
	if f.steerErr != nil {
		return f.steerErr
	}
	f.mu.Lock()
	f.steers = append(f.steers, text)
	f.mu.Unlock()
	select {
	case f.steeredCh <- text:
	default:
	}
	return nil
}

func (f *fakeACPSession) Abort(ctx context.Context) error {
	f.mu.Lock()
	f.abortCount++
	f.abortCtxLive = ctx.Err() == nil
	f.mu.Unlock()
	select {
	case f.abortedCh <- struct{}{}:
	default:
	}
	return f.abortErr
}

func (f *fakeACPSession) Close(ctx context.Context) error {
	f.mu.Lock()
	f.closeCount++
	f.closeCtxLive = ctx.Err() == nil
	f.mu.Unlock()
	select {
	case f.closedCh <- struct{}{}:
	default:
	}
	return f.closeErr
}

func (f *fakeACPSession) Events() <-chan ACPEvent { return f.events }

func (f *fakeACPSession) PID() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pid
}

func (f *fakeACPSession) ExitCode() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exitCode
}

func (f *fakeACPSession) Steers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.steers...)
}

type fakeTicker struct {
	ch chan time.Time
}

func newFakeTicker() *fakeTicker {
	return &fakeTicker{ch: make(chan time.Time, 8)}
}

func (t *fakeTicker) C() <-chan time.Time { return t.ch }
func (t *fakeTicker) Stop()               {}
func (t *fakeTicker) Tick(at time.Time) {
	t.ch <- at
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}
