package telemetry

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// countingLogExporter is an in-memory sdklog.Exporter that keeps every
// exported record body.
type countingLogExporter struct {
	mu     sync.Mutex
	bodies []string
}

func (e *countingLogExporter) Export(_ context.Context, records []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range records {
		e.bodies = append(e.bodies, records[i].Body().AsString())
	}
	return nil
}

func (*countingLogExporter) Shutdown(context.Context) error   { return nil }
func (*countingLogExporter) ForceFlush(context.Context) error { return nil }

func (e *countingLogExporter) exported() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.bodies...)
}

func emitBody(p *Providers, body string) {
	var rec log.Record
	rec.SetBody(attribute.StringValue(body))
	p.Logger().Emit(context.Background(), rec)
}

// batchedLogProviders builds enabled Providers whose logs go through a batch
// processor with an interval long enough that nothing exports on its own.
func batchedLogProviders(t *testing.T) (*Providers, *countingLogExporter) {
	t.Helper()
	exp := &countingLogExporter{}
	proc := sdklog.NewBatchProcessor(exp, sdklog.WithExportInterval(time.Hour))
	p, err := NewProviders(context.Background(), Options{Mode: LongLived}, Pipeline{LogProcessor: proc})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return p, exp
}

// TestForceFlushExportsAndLeavesProvidersUsable proves ForceFlush exports a
// batched record without shutting the providers down: a record emitted after
// it still reaches the exporter on a later flush.
func TestForceFlushExportsAndLeavesProvidersUsable(t *testing.T) {
	isolate(t)
	p, exp := batchedLogProviders(t)
	emitBody(p, "first")
	if got := exp.exported(); len(got) != 0 {
		t.Fatalf("exported before flush = %v, want nothing (batched)", got)
	}
	if err := p.ForceFlush(context.Background()); err != nil {
		t.Fatalf("ForceFlush = %v", err)
	}
	if got := exp.exported(); len(got) != 1 || got[0] != "first" {
		t.Fatalf("exported after ForceFlush = %v, want [first]", got)
	}
	if !p.Enabled() {
		t.Fatal("ForceFlush disabled the providers")
	}
	emitBody(p, "second")
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
	if got := exp.exported(); len(got) != 2 || got[1] != "second" {
		t.Fatalf("exported after Shutdown = %v, want [first second]", got)
	}
}

// TestForceFlushIsANoOpOnDisabledAndNil proves ForceFlush on nil or Disabled
// providers returns nil immediately.
func TestForceFlushIsANoOpOnDisabledAndNil(t *testing.T) {
	var nilP *Providers
	for name, p := range map[string]*Providers{"nil": nilP, "disabled": Disabled()} {
		start := time.Now()
		if err := p.ForceFlush(context.Background()); err != nil {
			t.Errorf("%s: ForceFlush = %v, want nil", name, err)
		}
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Errorf("%s: ForceFlush took %v", name, d)
		}
	}
}

// TestForceFlushStopsWaitingAtTheBudget proves ForceFlush is bounded by the
// mode budget even when an SDK flush ignores its context.
func TestForceFlushStopsWaitingAtTheBudget(t *testing.T) {
	isolate(t)
	stuck := stuckProcessor{release: make(chan struct{})}
	t.Cleanup(func() { close(stuck.release) })
	p, err := NewProviders(context.Background(), Options{Mode: ShortLived}, Pipeline{SpanProcessor: stuck})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = p.ForceFlush(context.Background())
	if d := time.Since(start); d >= 3*time.Second || d < p.budget {
		t.Fatalf("ForceFlush took %v, want about the %v budget", d, p.budget)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ForceFlush = %v, want context.DeadlineExceeded", err)
	}
}

// failingFlushProcessor is an sdktrace.SpanProcessor whose ForceFlush fails.
type failingFlushProcessor struct{}

func (failingFlushProcessor) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (failingFlushProcessor) OnEnd(sdktrace.ReadOnlySpan)                     {}
func (failingFlushProcessor) Shutdown(context.Context) error                  { return nil }
func (failingFlushProcessor) ForceFlush(context.Context) error {
	return errors.New("trace flush failed")
}

// TestForceFlushWithMetricResultSeparatesTheMeterResult proves a trace flush
// failure shows in the joined error but not in the meter provider's own
// result, and that ForceFlushMetrics flushes the meter provider alone.
func TestForceFlushWithMetricResultSeparatesTheMeterResult(t *testing.T) {
	isolate(t)
	reader := sdkmetric.NewManualReader()
	p, err := NewProviders(context.Background(), Options{Mode: ShortLived},
		Pipeline{SpanProcessor: failingFlushProcessor{}, MetricReader: reader})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	all, metricErr := p.ForceFlushWithMetricResult(context.Background())
	if all == nil || metricErr != nil {
		t.Fatalf("ForceFlushWithMetricResult = (%v, %v), want (trace error, nil)", all, metricErr)
	}
	if err := p.ForceFlushMetrics(context.Background()); err != nil {
		t.Fatalf("ForceFlushMetrics = %v, want nil: the failing trace flush must not run", err)
	}
}

// TestForceFlushMetricsIsANoOpOnDisabledAndNil proves the metric-only flush
// and the metric-result flush return nil on nil or Disabled providers.
func TestForceFlushMetricsIsANoOpOnDisabledAndNil(t *testing.T) {
	var nilP *Providers
	for name, p := range map[string]*Providers{"nil": nilP, "disabled": Disabled()} {
		if err := p.ForceFlushMetrics(context.Background()); err != nil {
			t.Errorf("%s: ForceFlushMetrics = %v, want nil", name, err)
		}
		if all, metricErr := p.ForceFlushWithMetricResult(context.Background()); all != nil || metricErr != nil {
			t.Errorf("%s: ForceFlushWithMetricResult = (%v, %v), want (nil, nil)", name, all, metricErr)
		}
	}
}
