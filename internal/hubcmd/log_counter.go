package hubcmd

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// DefaultLogCounterRetention is how long per-second WARN/ERROR buckets are
// retained in memory. Two hours covers a 60-minute soak baseline with headroom.
const DefaultLogCounterRetention = 2 * time.Hour

// LogCounts holds WARN and ERROR log line counts.
type LogCounts struct {
	Warn  int64
	Error int64
}

// Total returns the combined WARN and ERROR count.
func (c LogCounts) Total() int64 { return c.Warn + c.Error }

// LogCounter counts WARN and ERROR records passing through a wrapped
// slog.Handler so the release soak evaluator can compare the hub's live log
// rate against its pre-rollout baseline (design §8).
//
// All handlers derived via Wrap, WithAttrs, and WithGroup share the same
// counter safely across goroutines.
type LogCounter struct {
	now       func() time.Time
	retention time.Duration

	mu         sync.Mutex
	totalWarn  int64
	totalError int64
	buckets    map[int64]LogCounts // keyed by unix second
	lastPrune  int64
}

// NewLogCounter creates a LogCounter using time.Now and
// DefaultLogCounterRetention.
func NewLogCounter() *LogCounter {
	return NewLogCounterWithClock(nil, DefaultLogCounterRetention)
}

// NewLogCounterWithClock creates a LogCounter with an injected clock (default
// time.Now) and bucket retention window (default DefaultLogCounterRetention).
func NewLogCounterWithClock(now func() time.Time, retention time.Duration) *LogCounter {
	if now == nil {
		now = time.Now
	}
	if retention <= 0 {
		retention = DefaultLogCounterRetention
	}
	return &LogCounter{
		now:       now,
		retention: retention,
		buckets:   make(map[int64]LogCounts),
	}
}

// Wrap returns a slog.Handler that forwards to next while counting every
// handled WARN and ERROR (or higher) record in c. If next is nil, records at
// WARN and above are still enabled and counted while otherwise discarded.
func (c *LogCounter) Wrap(next slog.Handler) slog.Handler {
	if next == nil {
		next = discardWarnHandler{}
	}
	return &logCounterHandler{counter: c, next: next}
}

type discardWarnHandler struct{}

func (discardWarnHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}
func (discardWarnHandler) Handle(context.Context, slog.Record) error { return nil }
func (h discardWarnHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h discardWarnHandler) WithGroup(string) slog.Handler           { return h }

// Totals returns the monotonic WARN and ERROR counts observed since c was
// created.
func (c *LogCounter) Totals() LogCounts {
	c.mu.Lock()
	defer c.mu.Unlock()
	return LogCounts{Warn: c.totalWarn, Error: c.totalError}
}

// Window returns the WARN and ERROR counts recorded in the half-open interval
// (now - window, now]. A non-positive window returns zero counts.
func (c *LogCounter) Window(window time.Duration) LogCounts {
	if window <= 0 {
		return LogCounts{}
	}
	now := c.now()
	nowSec := now.Unix()
	cutoffSec := now.Add(-window).Unix()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(nowSec)
	var out LogCounts
	for sec, b := range c.buckets {
		if sec > cutoffSec && sec <= nowSec {
			out.Warn += b.Warn
			out.Error += b.Error
		}
	}
	return out
}

// RatePerMinute returns the combined WARN+ERROR rate in lines per minute over
// (now - window, now]. A non-positive window returns 0.
func (c *LogCounter) RatePerMinute(window time.Duration) float64 {
	if window <= 0 {
		return 0
	}
	return float64(c.Window(window).Total()) / window.Minutes()
}

// ReadLogRate satisfies releasesoak.LogRateReader without coupling hubcmd to
// releasesoak.
func (c *LogCounter) ReadLogRate(_ context.Context, window time.Duration) (float64, error) {
	return c.RatePerMinute(window), nil
}

func (c *LogCounter) record(level slog.Level) {
	if level < slog.LevelWarn {
		return
	}
	nowSec := c.now().Unix()
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.buckets[nowSec]
	if level >= slog.LevelError {
		c.totalError++
		b.Error++
	} else {
		c.totalWarn++
		b.Warn++
	}
	c.buckets[nowSec] = b
	if nowSec-c.lastPrune >= 60 {
		c.pruneLocked(nowSec)
	}
}

func (c *LogCounter) pruneLocked(nowSec int64) {
	keepAfter := nowSec - int64(c.retention/time.Second)
	for sec := range c.buckets {
		if sec < keepAfter {
			delete(c.buckets, sec)
		}
	}
	c.lastPrune = nowSec
}

type logCounterHandler struct {
	counter *LogCounter
	next    slog.Handler
}

func (h *logCounterHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn || h.next.Enabled(ctx, level)
}

func (h *logCounterHandler) Handle(ctx context.Context, r slog.Record) error {
	h.counter.record(r.Level)
	if !h.next.Enabled(ctx, r.Level) {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h *logCounterHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &logCounterHandler{counter: h.counter, next: h.next.WithAttrs(attrs)}
}

func (h *logCounterHandler) WithGroup(name string) slog.Handler {
	return &logCounterHandler{counter: h.counter, next: h.next.WithGroup(name)}
}
