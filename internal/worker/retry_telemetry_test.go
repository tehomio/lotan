package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Dynamic fleet operational metrics
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Structured fleet audit log records (lotan.fleet.audit/v1)
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Fleet audit record redaction and bounds
func TestRunACPWithRetryEmitsMetricsAndRedactedAudit(t *testing.T) {
	rec := telemetrytest.Install(t)

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		now = now.Add(time.Second)
		return now
	}

	attempt := 0
	code, err := RunACPWithRetry(context.Background(), func(_ context.Context, _ int) (ACPSession, error) {
		attempt++
		if attempt == 1 {
			return nil, errors.New("HTTP 429 rate_limit with Bearer secret-retry-token")
		}
		sess := newFakeACPSession(16)
		go func() {
			sess.events <- ACPEvent{Kind: ACPEventAgentStart}
			sess.events <- ACPEvent{Kind: ACPEventAgentEnd}
		}()
		return sess, nil
	}, ACPRunOptions{
		Harness: "agy",
		Clock:   clock,
		Retry: &RetryPolicy{
			MaxAttempts: 3,
			BaseDelay:   100 * time.Millisecond,
			MaxDelay:    time.Second,
			Jitter:      func(d time.Duration) time.Duration { return d },
			Sleep:       func(context.Context, time.Duration) error { return nil },
		},
	})
	if err != nil || code != 0 {
		t.Fatalf("RunACPWithRetry = (%d, %v), want (0, nil)", code, err)
	}

	rm := rec.Collect(t)
	var retryCount, acpEvents int64
	var backoffSamples, acpDurSamples uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case telemetry.MetricFleetWorkerRetries:
				if s, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range s.DataPoints {
						retryCount += dp.Value
					}
				}
			case telemetry.MetricFleetWorkerRetryBackoff:
				if h, ok := m.Data.(metricdata.Histogram[float64]); ok {
					for _, dp := range h.DataPoints {
						backoffSamples += dp.Count
					}
				}
			case telemetry.MetricFleetACPEvents:
				if s, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range s.DataPoints {
						acpEvents += dp.Value
					}
				}
			case telemetry.MetricFleetACPDuration:
				if h, ok := m.Data.(metricdata.Histogram[float64]); ok {
					for _, dp := range h.DataPoints {
						acpDurSamples += dp.Count
					}
				}
			}
		}
	}
	if retryCount != 2 {
		t.Errorf("%s = %d, want 2 (retry + recovered)", telemetry.MetricFleetWorkerRetries, retryCount)
	}
	if backoffSamples != 1 {
		t.Errorf("%s samples = %d, want 1", telemetry.MetricFleetWorkerRetryBackoff, backoffSamples)
	}
	if acpEvents != 2 {
		t.Errorf("%s = %d, want 2 (start + complete)", telemetry.MetricFleetACPEvents, acpEvents)
	}
	if acpDurSamples != 1 {
		t.Errorf("%s samples = %d, want 1", telemetry.MetricFleetACPDuration, acpDurSamples)
	}

	seen := map[string]bool{}
	for _, lr := range rec.Logs.Records() {
		seen[lr.Body().AsString()] = true
		lr.WalkAttributes(func(kv attribute.KeyValue) bool {
			if strings.Contains(kv.Value.AsString(), "secret-retry-token") {
				t.Errorf("audit record %q leaked secret in %s", lr.Body().AsString(), kv.Key)
			}
			return true
		})
	}
	for _, want := range []string{"audit.worker.retry", "audit.acp.start", "audit.acp.exit", "audit.worker.retry.recovered"} {
		if !seen[want] {
			t.Errorf("missing audit record %q (saw %v)", want, seen)
		}
	}
}
