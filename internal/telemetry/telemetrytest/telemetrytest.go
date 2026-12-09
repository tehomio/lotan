// Package telemetrytest installs in-memory telemetry providers for tests.
package telemetrytest

import (
	"context"
	"sync"
	"testing"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/tehomio/lotan/internal/telemetry"
)

// Version is the shachar version Install stamps on everything.
const Version = "telemetrytest"

// LogRecorder is an in-memory sdklog.Exporter.
type LogRecorder struct {
	mu      sync.Mutex
	records []sdklog.Record
}

// Export stores a clone of every record.
func (l *LogRecorder) Export(_ context.Context, records []sdklog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range records {
		l.records = append(l.records, records[i].Clone())
	}
	return nil
}

// Shutdown does nothing.
func (l *LogRecorder) Shutdown(context.Context) error { return nil }

// ForceFlush does nothing.
func (l *LogRecorder) ForceFlush(context.Context) error { return nil }

// Records returns a copy of the exported records.
func (l *LogRecorder) Records() []sdklog.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]sdklog.Record(nil), l.records...)
}

// Recorder holds the in-memory sinks behind an installed Providers.
type Recorder struct {
	Spans     *tracetest.InMemoryExporter
	Metrics   *sdkmetric.ManualReader
	Logs      *LogRecorder
	Providers *telemetry.Providers
}

// Collect collects the current metrics, failing t on error. Like the OTLP
// exporter Install builds, it reports Providers.MeterResource as the resource
// (the metric SDK alone would re-add OTEL_RESOURCE_ATTRIBUTES' session ids),
// so assert on metrics through Collect rather than Metrics.Collect.
func (r *Recorder) Collect(t testing.TB) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Metrics.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("telemetrytest: collect metrics: %v", err)
	}
	rm.Resource = r.Providers.MeterResource()
	return rm
}

// Install installs ShortLived in-memory providers as telemetry.Current for
// the duration of t, with service name "shachar" and Version.
func Install(t testing.TB) *Recorder {
	t.Helper()
	return InstallWith(t, telemetry.Options{Mode: telemetry.ShortLived, ServiceName: "shachar", Version: Version})
}

// InstallWith installs in-memory providers built with opts as
// telemetry.Current for the duration of t. Cleanup restores the previous
// Current and shuts the providers down.
func InstallWith(t testing.TB, opts telemetry.Options) *Recorder {
	t.Helper()
	prev := telemetry.Current()
	rec := &Recorder{
		Spans:   tracetest.NewInMemoryExporter(),
		Metrics: sdkmetric.NewManualReader(),
		Logs:    &LogRecorder{},
	}
	p, err := telemetry.NewProviders(context.Background(), opts, telemetry.Pipeline{
		SpanProcessor: sdktrace.NewSimpleSpanProcessor(rec.Spans),
		MetricReader:  rec.Metrics,
		LogProcessor:  sdklog.NewSimpleProcessor(rec.Logs),
	})
	if err != nil {
		t.Fatalf("telemetrytest: build providers: %v", err)
	}
	rec.Providers = p
	telemetry.SetCurrent(p)
	t.Cleanup(func() {
		telemetry.SetCurrent(prev)
		_ = p.Shutdown(context.Background())
	})
	return rec
}
