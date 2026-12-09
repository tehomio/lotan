package main

import (
	"bytes"
	"testing"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
	"go.opentelemetry.io/otel/trace"
)

const (
	releaseTelemetryT1 = "0123456789abcdef0123456789abcdef"
	releaseTelemetryT2 = "fedcba9876543210fedcba9876543210"
)

func releaseTelemetrySummary(t *testing.T, opts options, runID string) map[string]any {
	t.Helper()
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatal(err)
	}
	sum, found, err := archive.LatestSummary(cfg.ArchiveDir(), runID)
	if err != nil || !found {
		t.Fatalf("LatestSummary found=%v err=%v", found, err)
	}
	return sum
}

func releaseTelemetrySpan(t *testing.T, hex string) string {
	t.Helper()
	tid, err := trace.TraceIDFromHex(hex)
	if err != nil {
		t.Fatal(err)
	}
	return telemetry.DeriveSpanID(tid, telemetry.IdentityRun).String()
}

func TestManualReleaseWritesSummaryExtras(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-rel"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{"trace_id": releaseTelemetryT1})
	lifecycleRecord(t, state, runID, events.RunRevived, map[string]any{"trace_id": releaseTelemetryT2})
	fake := new(lifecycleFakeBeads)
	old := newLifecycleBeads
	newLifecycleBeads = func(string) lifecycleBeads { return fake }
	t.Cleanup(func() { newLifecycleBeads = old })
	var out, errb bytes.Buffer
	if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &errb); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errb.String())
	}
	sum := releaseTelemetrySummary(t, opts, runID)
	if sum[summaryTraceIDKey] != releaseTelemetryT2 {
		t.Fatalf("otel_trace_id=%v", sum[summaryTraceIDKey])
	}
	if want := releaseTelemetrySpan(t, releaseTelemetryT2); sum[summaryRootSpanIDKey] != want {
		t.Fatalf("otel_root_span_id=%v want %s", sum[summaryRootSpanIDKey], want)
	}
	if sum["run_id"] != runID {
		t.Fatalf("run_id=%v", sum["run_id"])
	}
}

func TestManualArchiveWritesSummaryExtras(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-arc"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{"trace_id": releaseTelemetryT1})
	var out, errb bytes.Buffer
	if got := runArchiveSubcommand([]string{"--run", runID}, opts, &out, &errb); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errb.String())
	}
	sum := releaseTelemetrySummary(t, opts, runID)
	if sum[summaryTraceIDKey] != releaseTelemetryT1 || sum[summaryRootSpanIDKey] != releaseTelemetrySpan(t, releaseTelemetryT1) {
		t.Fatalf("summary=%#v", sum)
	}
}

func TestSummaryExtrasAbsentWithoutASession(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-nos"
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": ""})
	var out, errb bytes.Buffer
	if got := runArchiveSubcommand([]string{"--run", runID}, opts, &out, &errb); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errb.String())
	}
	sum := releaseTelemetrySummary(t, opts, runID)
	if _, ok := sum[summaryTraceIDKey]; ok {
		t.Fatalf("unexpected trace key: %#v", sum)
	}
	if _, ok := sum[summaryRootSpanIDKey]; ok {
		t.Fatalf("unexpected span key: %#v", sum)
	}
}
