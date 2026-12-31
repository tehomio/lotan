package telemetry_test

import (
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/telemetry"
)

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Worker trace context propagation (R10)
func TestTraceparentRoundTrip(t *testing.T) {
	tid := telemetry.NewTraceID()
	sid := telemetry.DeriveSpanID(tid, "x")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: 0})
	s := telemetry.Traceparent(sc)
	if len(s) != 55 || !strings.HasPrefix(s, "00-") || !strings.HasSuffix(s, "-01") {
		t.Fatalf("bad render %q", s)
	}
	got, ok := telemetry.ParseTraceparent(s)
	if !ok || got.TraceID() != tid || got.SpanID() != sid || got.TraceFlags() != 0x01 || !got.IsRemote() {
		t.Fatalf("round trip failed: %v %v", got, ok)
	}

	const T = "4bf92f3577b34da6a3ce929d0e0e4736"
	const S = "00f067aa0ba902b7"
	good := "00-" + T + "-" + S + "-01"
	if _, ok := telemetry.ParseTraceparent(good); !ok {
		t.Fatal("good vector rejected")
	}
	bad := map[string]string{
		"uppercase":    "00-" + strings.ToUpper(T) + "-" + S + "-01",
		"version01":    "01-" + T + "-" + S + "-01",
		"zero trace":   "00-" + strings.Repeat("0", 32) + "-" + S + "-01",
		"zero span":    "00-" + T + "-" + strings.Repeat("0", 16) + "-01",
		"len54":        good[:54],
		"len56":        good + "0",
		"separator":    "00_" + T + "-" + S + "-01",
		"flags nonhex": "00-" + T + "-" + S + "-zz",
		"flags upper":  "00-" + T + "-" + S + "-0A",
		"leading":      " " + good[:54],
		"trailing":     good[1:] + " ",
		"empty":        "",
	}
	for name, s := range bad {
		if got, ok := telemetry.ParseTraceparent(s); ok || got.IsValid() {
			t.Errorf("%s: accepted %q", name, s)
		}
	}

	got, ok = telemetry.ParseTraceparent("00-" + T + "-" + S + "-00")
	if !ok || got.TraceFlags() != 0 {
		t.Fatalf("flags 00: %v %v", got, ok)
	}
	got, ok = telemetry.ParseTraceparent("00-" + T + "-" + S + "-ab")
	if !ok || got.TraceFlags() != 0xab {
		t.Fatalf("flags ab: %v %v", got, ok)
	}
}
