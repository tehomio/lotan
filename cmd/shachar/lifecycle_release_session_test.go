package main

import (
	"bytes"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func releaseSessionRun(t *testing.T, opts options, runID string, keepBead bool) int {
	t.Helper()
	fake := new(lifecycleFakeBeads)
	old := newLifecycleBeads
	newLifecycleBeads = func(string) lifecycleBeads { return fake }
	t.Cleanup(func() { newLifecycleBeads = old })
	var out, errb bytes.Buffer
	args := []string{"--run", runID}
	if keepBead {
		args = append(args, "--keep-bead")
	}
	got := runReleaseSubcommand(args, opts, &out, &errb)
	if got != exitOK {
		t.Logf("stderr=%q", errb.String())
	}
	return got
}

func releaseSessionRunSpans(rec *telemetrytest.Recorder) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	for _, s := range rec.Spans.GetSpans() {
		if s.Name == "run" {
			out = append(out, s)
		}
	}
	return out
}

func releaseSessionAttr(attrs []attribute.KeyValue, key string) (string, bool) {
	for _, a := range attrs {
		if string(a.Key) == key {
			return a.Value.String(), true
		}
	}
	return "", false
}

func TestReleaseEmitsFinalFold(t *testing.T) {
	rec := telemetrytest.Install(t)
	opts, state := lifecycleOptions(t)
	const runID = "tevel-fold"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{"trace_id": releaseTelemetryT1})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
	if got := releaseSessionRun(t, opts, runID, true); got != exitOK {
		t.Fatalf("exit=%d", got)
	}
	runs := releaseSessionRunSpans(rec)
	if len(runs) != 1 {
		t.Fatalf("run spans=%d", len(runs))
	}
	sp := runs[0]
	tid, _ := trace.TraceIDFromHex(releaseTelemetryT1)
	if sp.SpanContext.TraceID() != tid || sp.SpanContext.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityRun) {
		t.Fatalf("ids=%v", sp.SpanContext)
	}
	for k, want := range map[string]string{
		"tevel.session.outcome": "released", "tevel.run.result": "released",
	} {
		if v, ok := releaseSessionAttr(sp.Attributes, k); !ok || v != want {
			t.Errorf("%s=%q ok=%v want %q", k, v, ok, want)
		}
	}
	if _, ok := releaseSessionAttr(sp.Attributes, "tevel.session.release_reason"); ok {
		t.Error("release_reason must be absent")
	}
	// T2
	sum := releaseTelemetrySummary(t, opts, runID)
	if sum[summaryRootSpanIDKey] != sp.SpanContext.SpanID().String() || sum[summaryTraceIDKey] != releaseTelemetryT1 {
		t.Fatalf("summary=%#v", sum)
	}
	// T7
	var count uint64
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricRunDuration {
				continue
			}
			count += releaseSessionHistCount(m.Data)
		}
	}
	if count != 1 {
		t.Fatalf("tevel.run.duration count=%d", count)
	}
}

func TestReleaseSkipsParkedSession(t *testing.T) {
	rec := telemetrytest.Install(t)
	opts, state := lifecycleOptions(t)
	const runID = "tevel-park"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{"trace_id": releaseTelemetryT1})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
	lifecycleRecord(t, state, runID, events.RunBlocked, map[string]any{})
	lifecycleRecord(t, state, runID, events.WorkerFinished, map[string]any{})
	if got := releaseSessionRun(t, opts, runID, true); got != exitOK {
		t.Fatalf("exit=%d", got)
	}
	if n := len(releaseSessionRunSpans(rec)); n != 0 {
		t.Fatalf("run spans=%d", n)
	}
	if sum := releaseTelemetrySummary(t, opts, runID); sum["run_id"] != runID {
		t.Fatalf("summary=%#v", sum)
	}
}

func TestReleaseSkipsTerminalRun(t *testing.T) {
	rec := telemetrytest.Install(t)
	opts, state := lifecycleOptions(t)
	const runID = "tevel-term"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{"trace_id": releaseTelemetryT1})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
	lifecycleRecord(t, state, runID, events.RunReaped, map[string]any{})
	if got := releaseSessionRun(t, opts, runID, true); got != exitOK {
		t.Fatalf("exit=%d", got)
	}
	if n := len(releaseSessionRunSpans(rec)); n != 0 {
		t.Fatalf("run spans=%d", n)
	}
}

func TestReleaseSkipsUntracedSession(t *testing.T) {
	rec := telemetrytest.Install(t)
	opts, state := lifecycleOptions(t)
	const runID = "tevel-untr"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
	if got := releaseSessionRun(t, opts, runID, true); got != exitOK {
		t.Fatalf("exit=%d", got)
	}
	if n := len(rec.Spans.GetSpans()); n != 0 {
		t.Fatalf("spans=%d", n)
	}
}

func TestArchiveOnlyEmitsNoRunSpan(t *testing.T) {
	rec := telemetrytest.Install(t)
	opts, state := lifecycleOptions(t)
	const runID = "tevel-arconly"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{"trace_id": releaseTelemetryT1})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
	var out, errb bytes.Buffer
	if got := runArchiveSubcommand([]string{"--run", runID}, opts, &out, &errb); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errb.String())
	}
	if n := len(releaseSessionRunSpans(rec)); n != 0 {
		t.Fatalf("run spans=%d", n)
	}
}

func releaseSessionHistCount(data metricdata.Aggregation) uint64 {
	var n uint64
	switch d := data.(type) {
	case metricdata.Histogram[int64]:
		for _, dp := range d.DataPoints {
			n += dp.Count
		}
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			n += dp.Count
		}
	}
	return n
}
