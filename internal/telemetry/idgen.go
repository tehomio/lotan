package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

type spanIDKey struct{}

// anchoredIDs is the WithSpanID or WithRootIDs value: the ids to use, plus
// the trace and span id of the span the value is anchored to (zero for none):
// WithSpanID anchors to the span current in its ctx, WithRootIDs always to
// none, so only a root span can take a WithRootIDs value. traceID is zero for
// WithSpanID.
type anchoredIDs struct {
	traceID     trace.TraceID
	spanID      trace.SpanID
	parentTrace trace.TraceID
	parentSpan  trace.SpanID
}

// WithSpanID returns a context under which a span started by a telemetry
// tracer directly from it gets exactly id as its span id. "Directly" means the
// span's parent is whatever span (none, local or remote) was current in ctx
// when WithSpanID was called. Any span started from a context whose current
// span differs from that one, which includes every descendant of the span
// that took id, gets a random id instead, so id is used at most once per
// parent. Calling Start twice on the returned context itself makes two
// siblings that both get id. An invalid id is stored but ignored, and the span
// then gets a random id. A root span started this way still gets a fresh
// trace id; use WithRootIDs to choose that too.
//
// trace.WithNewRoot hides the current span from the id generator, so when ctx
// carried no current span, a span started with trace.WithNewRoot from any
// context derived from the returned one, a descendant's included, also gets
// id. Do not start such spans below it.
func WithSpanID(ctx context.Context, id trace.SpanID) context.Context {
	parent := trace.SpanContextFromContext(ctx)
	return context.WithValue(ctx, spanIDKey{}, anchoredIDs{
		spanID:      id,
		parentTrace: parent.TraceID(),
		parentSpan:  parent.SpanID(),
	})
}

// WithRootIDs returns a context under which a root span started by a
// telemetry tracer from it gets exactly traceID as its trace id and spanID as
// its span id, so a run, focus or workflow root can be emitted under the
// journaled session trace id. The span is a root when ctx carries no current
// span, or when it is started with trace.WithNewRoot. A span that is not a
// root ignores both ids: every child, so every descendant of the root that
// took them, gets a random span id in its parent's trace. Calling Start twice
// on the returned context itself makes two roots with the same ids, and, as
// for WithSpanID, a span started with trace.WithNewRoot from a descendant's
// context also takes them, so do not start such spans below it. An invalid
// traceID or spanID is ignored on its own: the root then gets a fresh trace id
// or a random span id respectively.
func WithRootIDs(ctx context.Context, traceID trace.TraceID, spanID trace.SpanID) context.Context {
	// Anchored to "no current span", the state the generator sees for every
	// root and never for a child, whatever span ctx carries.
	return context.WithValue(ctx, spanIDKey{}, anchoredIDs{traceID: traceID, spanID: spanID})
}

// idsFrom returns the value stored by WithSpanID or WithRootIDs, if any, when
// the span current in ctx is the one that was current when it was stored.
func idsFrom(ctx context.Context) (anchoredIDs, bool) {
	a, ok := ctx.Value(spanIDKey{}).(anchoredIDs)
	if !ok {
		return anchoredIDs{}, false
	}
	cur := trace.SpanContextFromContext(ctx)
	if cur.TraceID() != a.parentTrace || cur.SpanID() != a.parentSpan {
		return anchoredIDs{}, false
	}
	return a, true
}

// ctxIDGenerator is the sdktrace.IDGenerator that honours WithSpanID and
// WithRootIDs.
type ctxIDGenerator struct{}

// NewIDs returns the ids of a root span.
func (ctxIDGenerator) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	tid, sid := NewTraceID(), randomSpanID()
	if a, ok := idsFrom(ctx); ok {
		if a.traceID.IsValid() {
			tid = a.traceID
		}
		if a.spanID.IsValid() {
			sid = a.spanID
		}
	}
	return tid, sid
}

// NewSpanID returns the span id of a child span. A WithRootIDs value never
// matches here: a child has a valid parent, and that value is anchored to none.
func (ctxIDGenerator) NewSpanID(ctx context.Context, _ trace.TraceID) trace.SpanID {
	if a, ok := idsFrom(ctx); ok && a.spanID.IsValid() {
		return a.spanID
	}
	return randomSpanID()
}
