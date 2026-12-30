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
	startBlock   bool // Start blocks until its ctx is cancelled (a wedged handshake)
	abortBlock   bool
	onSteer      func(text string)
	steers       []string
	abortCount   int
	abortCtxLive bool
	closeCount   int
	closeCtxLive bool

	events     chan ACPEvent
	startedCh  chan struct{}
	promptedCh chan string
	steeredCh  chan string
}

func newFakeACPSession(pid int) *fakeACPSession {
	return &fakeACPSession{
		pid:        pid,
		events:     make(chan ACPEvent, 32),
		startedCh:  make(chan struct{}, 1),
		promptedCh: make(chan string, 8),
		steeredCh:  make(chan string, 16),
	}
}

func (f *fakeACPSession) Start(ctx context.Context) error {
	f.mu.Lock()
	err, block := f.startErr, f.startBlock
	f.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case f.startedCh <- struct{}{}:
	default:
	}
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (f *fakeACPSession) Prompt(_ context.Context, text string) error {
	select {
	case f.promptedCh <- text:
	default:
	}
	return nil
}

func (f *fakeACPSession) Steer(_ context.Context, text string) error {
	f.mu.Lock()
	f.steers = append(f.steers, text)
	hook := f.onSteer
	f.mu.Unlock()
	if hook != nil {
		hook(text)
	}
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
	block := f.abortBlock
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (f *fakeACPSession) Close(ctx context.Context) error {
	f.mu.Lock()
	f.closeCount++
	f.closeCtxLive = ctx.Err() == nil
	f.mu.Unlock()
	return nil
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

type fakeNetTimeoutErr struct {
	msg string
}

func (e fakeNetTimeoutErr) Error() string   { return e.msg }
func (e fakeNetTimeoutErr) Timeout() bool   { return true }
func (e fakeNetTimeoutErr) Temporary() bool { return true }
