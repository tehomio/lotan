package hubcmd

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/releasesoak"
)

var _ releasesoak.LogRateReader = (*LogCounter)(nil)

func TestLogCounterCountsWarnAndErrorAcrossDerivedHandlers(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	counter := NewLogCounterWithClock(func() time.Time { return now }, time.Hour)

	var buf bytes.Buffer
	base := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	logger := slog.New(counter.Wrap(base))

	logger.Debug("ignored debug")
	logger.Info("ignored info")
	logger.Warn("first warn")
	logger.With("component", "soak").Error("derived error")
	logger.WithGroup("grp").Warn("grouped warn")

	totals := counter.Totals()
	if totals.Warn != 2 || totals.Error != 1 || totals.Total() != 3 {
		t.Fatalf("Totals() = %+v, want {Warn:2 Error:1}", totals)
	}
	if rate := counter.RatePerMinute(time.Minute); rate != 3 {
		t.Fatalf("RatePerMinute(1m) = %v, want 3", rate)
	}
	gotRate, err := counter.ReadLogRate(context.Background(), 2*time.Minute)
	if err != nil {
		t.Fatalf("ReadLogRate: %v", err)
	}
	if gotRate != 1.5 {
		t.Fatalf("ReadLogRate(2m) = %v, want 1.5", gotRate)
	}
	if buf.Len() == 0 {
		t.Fatalf("wrapped handler did not forward log output")
	}

	// A wrapped ERROR-level handler still counts WARN lines without forwarding them.
	var errOnlyBuf bytes.Buffer
	errOnlyLogger := slog.New(counter.Wrap(slog.NewTextHandler(&errOnlyBuf, &slog.HandlerOptions{Level: slog.LevelError})))
	errOnlyLogger.Warn("warn filtered by next")
	if got := counter.Totals(); got.Warn != 3 || errOnlyBuf.Len() != 0 {
		t.Fatalf("ERROR-level wrapped handler: totals=%+v errOnlyBuf=%q, want Warn=3 and empty output", got, errOnlyBuf.String())
	}
}

func TestLogCounterWindowAndRetentionPruning(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	counter := NewLogCounterWithClock(func() time.Time { return now }, 5*time.Minute)
	logger := slog.New(counter.Wrap(nil))

	logger.Warn("at t=0")
	now = now.Add(30 * time.Second)
	logger.Error("at t=30s")

	if got := counter.Window(time.Minute); got.Total() != 2 {
		t.Fatalf("Window(1m) at t=30s = %+v, want total 2", got)
	}

	// At t=60s, the t=0 entry falls out of the half-open (now-1m, now] window.
	now = now.Add(30 * time.Second)
	if got := counter.Window(time.Minute); got.Warn != 0 || got.Error != 1 {
		t.Fatalf("Window(1m) at t=60s = %+v, want {Warn:0 Error:1}", got)
	}

	// Advance past retention; Window drops old buckets while Totals keeps them.
	now = now.Add(10 * time.Minute)
	logger.Warn("at t=11m")
	if got := counter.Window(5 * time.Minute); got.Warn != 1 || got.Error != 0 {
		t.Fatalf("Window(5m) after retention = %+v, want {Warn:1 Error:0}", got)
	}
	if totals := counter.Totals(); totals.Warn != 2 || totals.Error != 1 {
		t.Fatalf("Totals() after retention = %+v, want {Warn:2 Error:1}", totals)
	}
	if rate := counter.RatePerMinute(0); rate != 0 {
		t.Fatalf("RatePerMinute(0) = %v, want 0", rate)
	}
}

func TestLogCounterConcurrentAccess(t *testing.T) {
	t.Parallel()

	counter := NewLogCounter()
	logger := slog.New(counter.Wrap(nil))

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				logger.Warn("concurrent warn")
				logger.Error("concurrent error")
				_ = counter.RatePerMinute(time.Minute)
			}
		}()
	}
	wg.Wait()

	totals := counter.Totals()
	if totals.Warn != 400 || totals.Error != 400 {
		t.Fatalf("Totals() = %+v, want {Warn:400 Error:400}", totals)
	}
}
