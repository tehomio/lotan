package scheduler

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

const sessCoreTraceHex = "0123456789abcdef0123456789abcdef"

func sessCoreTrace(t *testing.T) trace.TraceID {
	t.Helper()
	tid, err := trace.TraceIDFromHex(sessCoreTraceHex)
	if err != nil {
		t.Fatal(err)
	}
	return tid
}

func sessCoreRecord(t *testing.T, s *Scheduler, id, event string, data map[string]any) {
	t.Helper()
	if _, err := s.Store.Record(id, event, data, "test"); err != nil {
		t.Fatalf("record %s: %v", event, err)
	}
}

func sessCoreRunSpans(rec *telemetrytest.Recorder, tid trace.TraceID) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	want := telemetry.DeriveSpanID(tid, telemetry.IdentityRun)
	for _, sp := range rec.Spans.GetSpans() {
		if sp.SpanContext.SpanID() == want && sp.SpanContext.TraceID() == tid {
			out = append(out, sp)
		}
	}
	return out
}

func sessCoreAttr(sp tracetest.SpanStub, key string) string {
	for _, kv := range sp.Attributes {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}
	return ""
}

func TestFinishSessionEmitsTheFinalRunSpanWithOutcomeAndReleaseKind(t *testing.T) {
	rec := telemetrytest.Install(t)
	s, _, _ := newTestScheduler(t)
	tid := sessCoreTrace(t)
	sessCoreRecord(t, s, "r1", events.RunClaimed, map[string]any{"trace_id": sessCoreTraceHex})
	sessCoreRecord(t, s, "r1", events.RunSpawned, map[string]any{})
	sessCoreRecord(t, s, "r1", events.RunReleased, map[string]any{"reason": "SENTINEL-s3cr3t"})
	s.watermarks["r1"] = sessionWatermark{traceID: tid, seq: 1}
	report := &TickReport{Domain: "rust"}

	s.finishSession("r1", sessiontrace.OutcomeReleased, telemetry.ReleaseDeadWorker, report)

	spans := sessCoreRunSpans(rec, tid)
	if len(spans) != 1 {
		t.Fatalf("run spans = %d, want 1", len(spans))
	}
	for key, want := range map[string]string{
		"lotan.session.outcome":        "released",
		"lotan.session.release_reason": "dead_worker",
	} {
		if got := sessCoreAttr(spans[0], key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	for _, sp := range rec.Spans.GetSpans() {
		for _, kv := range sp.Attributes {
			if strings.Contains(kv.Value.String(), "SENTINEL-s3cr3t") {
				t.Errorf("span %q attr %s leaks the sentinel", sp.Name, kv.Key)
			}
		}
	}
	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %v", report.Errors)
	}
	if len(s.finishedThisTick) != 1 {
		t.Fatalf("finishedThisTick = %v", s.finishedThisTick)
	}
	got := s.finishedThisTick[0]
	if got.RunID != "r1" || got.Outcome != "released" || !got.Run.IsValid() ||
		got.Run.TraceID() != tid || got.Run.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityRun) {
		t.Errorf("finishedThisTick[0] = %+v", got)
	}
	if _, ok := s.watermarks["r1"]; ok {
		t.Error("watermark not cleared")
	}
}

func TestFinishSessionParkedOnceThenSkipsTheSameSession(t *testing.T) {
	rec := telemetrytest.Install(t)
	s, _, _ := newTestScheduler(t)
	tid := sessCoreTrace(t)
	sessCoreRecord(t, s, "r2", events.RunClaimed, map[string]any{"trace_id": sessCoreTraceHex})
	sessCoreRecord(t, s, "r2", events.RunBlocked, map[string]any{})
	sessCoreRecord(t, s, "r2", events.WorkerFinished, map[string]any{})
	report := &TickReport{Domain: "rust"}

	s.finishSession("r2", sessiontrace.OutcomeParked, "", report)
	spans := sessCoreRunSpans(rec, tid)
	if len(spans) != 1 || sessCoreAttr(spans[0], "lotan.session.outcome") != "parked" {
		t.Fatalf("after park: run spans = %d (%v)", len(spans), spans)
	}
	if s.finished["r2"] != tid {
		t.Fatalf("finished[r2] = %v, want %v", s.finished["r2"], tid)
	}

	s.finishSession("r2", sessiontrace.OutcomeReaped, "", report)
	if n := len(sessCoreRunSpans(rec, tid)); n != 1 {
		t.Errorf("run spans after second finish = %d, want 1", n)
	}
	if len(s.finishedThisTick) != 2 {
		t.Errorf("finishedThisTick = %d, want 2", len(s.finishedThisTick))
	}
	if _, ok := s.finished["r2"]; ok {
		t.Error("finished[r2] must be cleared by the non-parked finish")
	}
}

func TestFinishSessionReportsAJournalReadFailure(t *testing.T) {
	rec := telemetrytest.Install(t)
	s, _, _ := newTestScheduler(t)
	// journal.Read yields (nil, nil) for a missing file AND for a directory, so
	// neither makes the journal unreadable. A symlink to itself does: Stat
	// fails (so it is not "not a file") and Open fails with ELOOP (not "not
	// exist"), even for root.
	jp := s.Store.JournalPath("r3")
	if err := os.MkdirAll(filepath.Dir(jp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(jp, jp); err != nil {
		t.Fatal(err)
	}
	report := &TickReport{Domain: "rust"}

	s.finishSession("r3", sessiontrace.OutcomeReaped, "", report)

	found := false
	for _, e := range report.Errors {
		if strings.HasPrefix(e, "r3: could not read the journal to measure it: ") {
			found = true
		}
	}
	if !found {
		t.Errorf("report.Errors = %v, want the journal-read error", report.Errors)
	}
	if n := len(rec.Spans.GetSpans()); n != 0 {
		t.Errorf("spans = %d, want 0", n)
	}
	if len(s.finishedThisTick) != 0 {
		t.Errorf("no bookkeeping expected, got %v", s.finishedThisTick)
	}
}

func TestFinishSessionOnAnUntracedJournalEmitsNothing(t *testing.T) {
	rec := telemetrytest.Install(t)
	s, _, _ := newTestScheduler(t)
	sessCoreRecord(t, s, "r4", events.RunClaimed, map[string]any{})
	report := &TickReport{Domain: "rust"}

	s.finishSession("r4", sessiontrace.OutcomeReaped, "", report)

	if n := len(rec.Spans.GetSpans()); n != 0 {
		t.Errorf("spans = %d, want 0", n)
	}
	if len(s.finishedThisTick) != 1 || s.finishedThisTick[0].RunID != "r4" || s.finishedThisTick[0].Run.IsValid() {
		t.Errorf("finishedThisTick = %+v", s.finishedThisTick)
	}
}

func TestSessionSummaryExtras(t *testing.T) {
	telemetrytest.Install(t)
	s, _, _ := newTestScheduler(t)
	tid := sessCoreTrace(t)
	sessCoreRecord(t, s, "traced", events.RunClaimed, map[string]any{"trace_id": sessCoreTraceHex})
	sessCoreRecord(t, s, "plain", events.RunClaimed, map[string]any{})

	want := map[string]any{
		"otel_trace_id":     tid.String(),
		"otel_root_span_id": telemetry.DeriveSpanID(tid, telemetry.IdentityRun).String(),
	}
	if got := s.sessionSummaryExtras("traced"); !reflect.DeepEqual(got, want) {
		t.Errorf("traced = %v, want %v", got, want)
	}
	if got := s.sessionSummaryExtras("plain"); got != nil {
		t.Errorf("untraced = %v, want nil", got)
	}
	if got := s.sessionSummaryExtras("missing"); got != nil {
		t.Errorf("missing = %v, want nil", got)
	}
}
