package telemetry_test

import (
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

const (
	sessionT1 = "4bf92f3577b34da6a3ce929d0e0e4736"
	sessionT2 = "0af7651916cd43dd8448eb211c80319c"
)

func sessionTID(t *testing.T, h string) trace.TraceID {
	t.Helper()
	id, err := trace.TraceIDFromHex(h)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Session trace per work session (R1)
func TestSessionFromRecordsPicksTheLastOpeningWithATraceID(t *testing.T) {
	t1, t2 := sessionTID(t, sessionT1), sessionTID(t, sessionT2)
	prevSpan := telemetry.DeriveSpanID(t1, telemetry.IdentityRun)
	recs := []events.Event{
		{Seq: 1, TS: "ts1", Event: events.RunClaimed, Data: map[string]any{"trace_id": sessionT1}},
		{Seq: 5, TS: "ts5", Event: "worker.started", Data: map[string]any{"trace_id": sessionT1}},
		{Seq: 9, TS: "ts9", Event: events.RunRevived, Data: map[string]any{
			"trace_id": sessionT2, "prev_trace_id": sessionT1, "prev_span_id": prevSpan.String(),
		}},
		{Seq: 12, TS: "ts12", Event: events.RunClaimed, Data: map[string]any{"trace_id": "NOT-HEX"}},
		{Seq: 13, TS: "ts13", Event: events.RunClaimed, Data: map[string]any{"trace_id": "4BF92F3577B34DA6A3CE929D0E0E4736"}},
		{Seq: 14, TS: "ts14", Event: events.RunClaimed, Data: map[string]any{"trace_id": 7}},
		{Seq: 15, TS: "ts15", Event: events.RunRevived, Data: map[string]any{}},
		{Seq: 16, TS: "ts16", Event: events.RunRevived},
	}
	s, ok := telemetry.SessionFromRecords(recs)
	if !ok {
		t.Fatal("not ok")
	}
	if s.TraceID != t2 || s.OpenedSeq != 9 || s.OpenedTS != "ts9" ||
		s.RunSpanID != telemetry.DeriveSpanID(t2, telemetry.IdentityRun) {
		t.Fatalf("session = %+v", s)
	}
	if s.Previous == nil || s.Previous.TraceID() != t1 || s.Previous.SpanID() != prevSpan ||
		!s.Previous.IsRemote() || s.Previous.TraceFlags() != trace.FlagsSampled {
		t.Fatalf("previous = %+v", s.Previous)
	}

	t.Run("invalid prev span", func(t *testing.T) {
		r := []events.Event{{Seq: 1, Event: events.RunRevived, Data: map[string]any{
			"trace_id": sessionT2, "prev_trace_id": sessionT1, "prev_span_id": "zz",
		}}}
		s, ok := telemetry.SessionFromRecords(r)
		if !ok || s.Previous != nil {
			t.Fatalf("got %+v %v", s, ok)
		}
	})
	t.Run("no opening", func(t *testing.T) {
		s, ok := telemetry.SessionFromRecords([]events.Event{{Seq: 1, Event: "worker.started", Data: map[string]any{"trace_id": sessionT1}}})
		if ok || s != (telemetry.Session{}) {
			t.Fatalf("got %+v %v", s, ok)
		}
		if _, ok := telemetry.SessionFromRecords(nil); ok {
			t.Fatal("nil records ok")
		}
	})
	t.Run("nil data skipped", func(t *testing.T) {
		r := []events.Event{
			{Seq: 1, TS: "a", Event: events.RunClaimed, Data: map[string]any{"trace_id": sessionT1}},
			{Seq: 2, TS: "b", Event: events.RunClaimed},
		}
		s, ok := telemetry.SessionFromRecords(r)
		if !ok || s.OpenedSeq != 1 || s.TraceID != t1 {
			t.Fatalf("got %+v %v", s, ok)
		}
	})
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Previous-session link (R1)
func TestSessionPreviousRequiresBothValidIDs(t *testing.T) {
	validSpan := telemetry.DeriveSpanID(sessionTID(t, sessionT1), telemetry.IdentityRun).String()
	cases := map[string]map[string]any{
		"prev_trace_id absent":       {"prev_span_id": validSpan},
		"prev_trace_id non-string":   {"prev_trace_id": 7, "prev_span_id": validSpan},
		"prev_trace_id invalid hex":  {"prev_trace_id": "zz", "prev_span_id": validSpan},
		"prev_span_id absent":        {"prev_trace_id": sessionT1},
		"prev_span_id non-string":    {"prev_trace_id": sessionT1, "prev_span_id": 7},
		"prev_span_id invalid hex":   {"prev_trace_id": sessionT1, "prev_span_id": "zz"},
		"no prev keys":               {},
		"prev_trace_id uppercase":    {"prev_trace_id": "4BF92F3577B34DA6A3CE929D0E0E4736", "prev_span_id": validSpan},
		"prev_trace_id zero trace":   {"prev_trace_id": "00000000000000000000000000000000", "prev_span_id": validSpan},
		"prev_span_id zero span id":  {"prev_trace_id": sessionT1, "prev_span_id": "0000000000000000"},
		"prev_span_id uppercase hex": {"prev_trace_id": sessionT1, "prev_span_id": "ABCDEF0123456789"},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			data := map[string]any{"trace_id": sessionT2}
			for k, v := range extra {
				data[k] = v
			}
			s, ok := telemetry.SessionFromRecords([]events.Event{{Seq: 1, Event: events.RunRevived, Data: data}})
			if !ok || s.Previous != nil {
				t.Fatalf("got %+v %v", s, ok)
			}
		})
	}
}

func TestSessionPreviousDoesNotLeakFromEarlierRecord(t *testing.T) {
	t1, t2 := sessionTID(t, sessionT1), sessionTID(t, sessionT2)
	span := telemetry.DeriveSpanID(t1, telemetry.IdentityRun).String()
	recs := []events.Event{
		{Seq: 1, Event: events.RunRevived, Data: map[string]any{
			"trace_id": sessionT1, "prev_trace_id": sessionT2, "prev_span_id": span,
		}},
		{Seq: 2, Event: events.RunClaimed, Data: map[string]any{"trace_id": sessionT2}},
	}
	s, ok := telemetry.SessionFromRecords(recs)
	if !ok || s.TraceID != t2 || s.OpenedSeq != 2 || s.Previous != nil {
		t.Fatalf("got %+v %v", s, ok)
	}
}
