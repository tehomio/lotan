package supervisorrun

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// fakeClock is a manually advanced Clock. Advance fires due timers and
// tickers in time order; waitFor blocks until the code under test has armed a
// timer of a given duration, so a test never advances ahead of it.
type fakeClock struct {
	mu     sync.Mutex
	cond   *sync.Cond
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c      *fakeClock
	d      time.Duration
	at     time.Time
	period time.Duration // > 0 for a ticker
	ch     chan time.Time
	done   bool // stopped, or a one-shot that fired
}

func newFakeClock() *fakeClock {
	c := &fakeClock{now: time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) add(d, period time.Duration) *fakeTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, d: d, at: c.now.Add(d), period: period, ch: make(chan time.Time, 1)}
	c.timers = append(c.timers, t)
	c.cond.Broadcast()
	return t
}

func (c *fakeClock) NewTicker(d time.Duration) Timer { return c.add(d, d) }
func (c *fakeClock) NewTimer(d time.Duration) Timer  { return c.add(d, 0) }

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() {
	t.c.mu.Lock()
	t.done = true
	t.c.mu.Unlock()
}

// waitFor blocks until a live timer or ticker of duration d exists.
func (c *fakeClock) waitFor(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for !c.hasLocked(d) {
		c.cond.Wait()
	}
}

// createdCount returns how many timers of duration d have been created so far.
func (c *fakeClock) createdCount(d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.createdCountLocked(d)
}

// waitForCount blocks until at least n timers of duration d have been created.
func (c *fakeClock) waitForCount(d time.Duration, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.createdCountLocked(d) < n {
		c.cond.Wait()
	}
}

func (c *fakeClock) createdCountLocked(d time.Duration) int {
	n := 0
	for _, t := range c.timers {
		if t.d == d {
			n++
		}
	}
	return n
}

// waitForTimerExcept blocks until a live timer or ticker whose duration is
// not excluded exists.
func (c *fakeClock) waitForTimerExcept(excluded time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		for _, t := range c.timers {
			if !t.done && t.d != excluded {
				return
			}
		}
		c.cond.Wait()
	}
}

func (c *fakeClock) hasLocked(d time.Duration) bool {
	for _, t := range c.timers {
		if !t.done && t.d == d {
			return true
		}
	}
	return false
}

// Advance moves time forward by d, firing everything that falls due.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	target := c.now.Add(d)
	for {
		var next *fakeTimer
		for _, t := range c.timers {
			if !t.done && !t.at.After(target) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next == nil {
			break
		}
		c.now = next.at
		select {
		case next.ch <- next.at:
		default:
		}
		if next.period > 0 {
			next.at = next.at.Add(next.period)
		} else {
			next.done = true
		}
	}
	c.now = target
}

// fakeDriver is a scripted HarnessDriver: the test feeds Events and observes
// the calls the runner makes.
type fakeDriver struct {
	events chan DriverEvent

	mu          sync.Mutex
	starts      int
	startErrs   map[int]error // by 1-based start number
	promptFails int           // prompts still to fail with promptErr
	promptErr   error
	abortErr    error
	onAbort     func()
	closed      bool
	prompts     chan string
	aborts      chan struct{}
	newSessions chan string
}

func newFakeDriver() *fakeDriver {
	return &fakeDriver{
		events:      make(chan DriverEvent, 64),
		prompts:     make(chan string, 64),
		aborts:      make(chan struct{}, 64),
		newSessions: make(chan string, 64),
		startErrs:   map[int]error{},
	}
}

func (d *fakeDriver) Events() <-chan DriverEvent { return d.events }

func (d *fakeDriver) Start(context.Context, []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.starts++
	return d.startErrs[d.starts]
}

func (d *fakeDriver) failStart(n int, err error) {
	d.mu.Lock()
	d.startErrs[n] = err
	d.mu.Unlock()
}

func (d *fakeDriver) startCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.starts
}

// failPrompts fails the next n prompts with err; a failed prompt is not
// delivered.
func (d *fakeDriver) failPrompts(n int, err error) {
	d.mu.Lock()
	d.promptFails, d.promptErr = n, err
	d.mu.Unlock()
}

func (d *fakeDriver) Prompt(_ context.Context, text string) error {
	d.mu.Lock()
	if d.promptFails > 0 {
		d.promptFails--
		d.mu.Unlock()
		return d.promptErr
	}
	d.mu.Unlock()
	d.prompts <- text
	return nil
}

func (d *fakeDriver) Steer(context.Context, string) error { return nil }

func (d *fakeDriver) setAbortErr(err error) {
	d.mu.Lock()
	d.abortErr = err
	d.mu.Unlock()
}

func (d *fakeDriver) setOnAbort(fn func()) {
	d.mu.Lock()
	d.onAbort = fn
	d.mu.Unlock()
}

func (d *fakeDriver) Abort(context.Context) error {
	d.mu.Lock()
	err := d.abortErr
	fn := d.onAbort
	d.mu.Unlock()
	if fn != nil {
		fn()
	}
	d.aborts <- struct{}{}
	return err
}

func (d *fakeDriver) NewSession(_ context.Context, bootstrap string) error {
	if bootstrap != "" {
		d.events <- DriverEvent{Kind: EventAgentStart}
	}
	d.newSessions <- bootstrap
	return nil
}

func (d *fakeDriver) TrimContext(context.Context) error {
	return nil
}

func (d *fakeDriver) Close(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrDriverClosed
	}
	d.closed = true
	return nil
}

func (d *fakeDriver) emit(kind DriverEventKind) { d.events <- DriverEvent{Kind: kind} }

// fakeVault renews successfully unless err is set.
type fakeVault struct {
	err   error
	calls chan struct{}
}

func (v *fakeVault) Renew(context.Context) error {
	v.calls <- struct{}{}
	return v.err
}

// fakeTmp reports used[i] on the i-th measurement (the last one repeats).
type fakeTmp struct {
	mu     sync.Mutex
	used   []float64
	n      int
	prunes chan time.Time
}

func (t *fakeTmp) UsedPercent(context.Context) (float64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := t.used[min(t.n, len(t.used)-1)]
	t.n++
	return v, nil
}

func (t *fakeTmp) Prune(_ context.Context, cutoff time.Time) (int, error) {
	t.prunes <- cutoff
	return 1, nil
}

// fakeStatus returns the scripted anomalies on each Collect.
type fakeStatus struct {
	mu        sync.Mutex
	anomalies []Anomaly
	calls     chan struct{}
}

func (s *fakeStatus) set(a ...Anomaly) {
	s.mu.Lock()
	s.anomalies = a
	s.mu.Unlock()
}

func (s *fakeStatus) Collect(context.Context) (StatusReport, error) {
	s.mu.Lock()
	a := s.anomalies
	s.mu.Unlock()
	s.calls <- struct{}{}
	return StatusReport{SummaryText: "all quiet", Anomalies: a}, nil
}

// fakePlugins reports a settable fingerprint and plugin set.
type fakePlugins struct {
	mu      sync.Mutex
	fp      string
	plugins []PluginDescriptor
}

func (p *fakePlugins) set(fp string, plugins ...PluginDescriptor) {
	p.mu.Lock()
	p.fp = fp
	p.plugins = plugins
	p.mu.Unlock()
}

func (p *fakePlugins) Snapshot(context.Context) (PluginSnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	skills := []string{"lotan-supervisor"}
	if len(p.plugins) > 0 {
		skills = append(skills, "lotan-supervisor-closeout")
	}
	return PluginSnapshot{Fingerprint: p.fp, ActiveSkills: skills, Plugins: slices.Clone(p.plugins)}, nil
}

var errBoom = errors.New("boom")

// fakeBackingChecker implements BackingStateChecker for tests.
type fakeBackingChecker struct {
	mu              sync.Mutex
	closedApprovals map[string]string
	closedRuns      map[string]string
	closedBeads     map[string]string
	err             error
}

func (f *fakeBackingChecker) ApprovalClosed(_ context.Context, _, id string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, "", f.err
	}
	why, ok := f.closedApprovals[id]
	return ok, why, nil
}

func (f *fakeBackingChecker) DeployRunClosed(_ context.Context, _, id string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, "", f.err
	}
	why, ok := f.closedRuns[id]
	return ok, why, nil
}

func (f *fakeBackingChecker) BeadClosed(_ context.Context, _, id string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, "", f.err
	}
	why, ok := f.closedBeads[id]
	return ok, why, nil
}

func mustReceive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}
