package telemetry

import (
	"go.opentelemetry.io/otel/trace"
)

// Traceparent renders sc as a W3C traceparent header value. The flags are
// always 01 (sampled), whatever sc carries.
func Traceparent(sc trace.SpanContext) string {
	return "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-01"
}

// ParseTraceparent parses a version-00 W3C traceparent value strictly:
// exactly 55 bytes, lowercase hex, non-zero ids, no trimming. The returned
// context is marked Remote and keeps the parsed flags.
func ParseTraceparent(s string) (trace.SpanContext, bool) {
	if len(s) != 55 || s[2] != '-' || s[35] != '-' || s[52] != '-' || s[0:2] != "00" {
		return trace.SpanContext{}, false
	}
	tid, err := trace.TraceIDFromHex(s[3:35])
	if err != nil {
		return trace.SpanContext{}, false
	}
	sid, err := trace.SpanIDFromHex(s[36:52])
	if err != nil {
		return trace.SpanContext{}, false
	}
	hi, ok1 := traceparentHexVal(s[53])
	lo, ok2 := traceparentHexVal(s[54])
	if !ok1 || !ok2 {
		return trace.SpanContext{}, false
	}
	return trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.TraceFlags(hi<<4 | lo),
		Remote:     true,
	}), true
}

func traceparentHexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}
