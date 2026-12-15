package sessiontrace

import (
	"context"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/telemetry"
)

// Emit exports e through p's tracer and meter. It does nothing when p is nil.
//
// Identity rule: every span's id is telemetry.DeriveSpanID(e.TraceID, identity)
// and a child's parent is DeriveSpanID(e.TraceID, ParentIdentity), so ids match
// what other processes derive from the same trace id. Spans are exported only
// when e.TraceID is valid.
//
// Root rule: a span with an empty ParentIdentity is a root of e.TraceID and is
// started with trace.WithNewRoot, so a current span in ctx (the scheduler's
// tick span) never adopts it.
//
// Exemplar rule: metrics are recorded under a sampled span context of
// e.TraceID whose span id is DeriveSpanID(e.TraceID, e.Root) (IdentityRun when
// Root is empty), so histogram exemplars link to the trace root. Metrics are
// recorded even without a valid trace id. lotan.run.step.subagents is the
// exception: it is observable (subagents.go), carries no exemplar, and each
// series reports 0 at its first collection. Unknown metric names are skipped.
func Emit(ctx context.Context, p *telemetry.Providers, e Emission) {
	if p == nil {
		return
	}
	if e.TraceID.IsValid() {
		emitSpans(ctx, p, e)
	}
	emitMetrics(ctx, p, e)
}

func emitSpans(ctx context.Context, p *telemetry.Providers, e Emission) {
	tr := p.Tracer()
	for _, s := range e.Spans {
		id := telemetry.DeriveSpanID(e.TraceID, s.Identity)
		var c context.Context
		opts := []trace.SpanStartOption{
			trace.WithTimestamp(s.Start),
			trace.WithAttributes(s.Attrs...),
		}
		if s.ParentIdentity == "" {
			c = telemetry.WithRootIDs(ctx, e.TraceID, id)
			opts = append(opts, trace.WithNewRoot())
		} else {
			pc := trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    e.TraceID,
				SpanID:     telemetry.DeriveSpanID(e.TraceID, s.ParentIdentity),
				TraceFlags: trace.FlagsSampled,
				Remote:     true,
			})
			c = telemetry.WithSpanID(trace.ContextWithRemoteSpanContext(ctx, pc), id)
		}
		if len(s.Links) > 0 {
			links := make([]trace.Link, 0, len(s.Links))
			for _, sc := range s.Links {
				links = append(links, trace.Link{SpanContext: sc})
			}
			opts = append(opts, trace.WithLinks(links...))
		}
		_, span := tr.Start(c, s.Name, opts...)
		for _, ev := range s.Events {
			span.AddEvent(ev.Name, trace.WithTimestamp(ev.Time), trace.WithAttributes(ev.Attrs...))
		}
		span.SetStatus(s.Status, s.StatusDescription)
		span.End(trace.WithTimestamp(s.End))
	}
}

func emitMetrics(ctx context.Context, p *telemetry.Providers, e Emission) {
	mctx := emitExemplarContext(ctx, e)
	m := p.Meter()
	for _, pt := range e.Metrics {
		if pt.Name == telemetry.MetricRunStepSubagents {
			if p.Enabled() {
				subagentCounterFor(p).add(int64(pt.Value), pt.Attrs)
			}
			continue
		}
		emitPoint(mctx, m, pt)
	}
}

// emitExemplarContext is ctx carrying the sampled span context of e's root,
// so histogram exemplars link to it; ctx itself when e.TraceID is invalid.
func emitExemplarContext(ctx context.Context, e Emission) context.Context {
	if !e.TraceID.IsValid() {
		return ctx
	}
	root := e.Root
	if root == "" {
		root = telemetry.IdentityRun
	}
	return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    e.TraceID,
		SpanID:     telemetry.DeriveSpanID(e.TraceID, root),
		TraceFlags: trace.FlagsSampled,
	}))
}

// emitPoint records pt on its instrument; an unknown name, or an instrument
// the meter cannot create, is skipped.
func emitPoint(mctx context.Context, m metric.Meter, pt Metric) {
	at := metric.WithAttributes(pt.Attrs...)
	switch pt.Name {
	case telemetry.MetricWorkflowDuration, telemetry.MetricRunStepDuration,
		telemetry.MetricRunWaitDuration, telemetry.MetricRunDuration, telemetry.MetricRunWallClock, telemetry.MetricFocusDuration:
		if h, err := m.Float64Histogram(pt.Name, metric.WithUnit("s"),
			metric.WithDescription("Duration in seconds of "+pt.Name)); err == nil {
			h.Record(mctx, pt.Value, at)
		}
	case telemetry.MetricRunStepRounds:
		emitInt64Histogram(mctx, m, pt, "{round}", "Rounds a workflow step ran")
	case telemetry.MetricRunStalls:
		if c, err := m.Int64Counter(pt.Name, metric.WithUnit("{stall}"),
			metric.WithDescription("Run stalls")); err == nil {
			c.Add(mctx, int64(pt.Value), at)
		}
	case telemetry.MetricRunExhaustions:
		if c, err := m.Int64Counter(pt.Name, metric.WithUnit("{exhaustion}"),
			metric.WithDescription("Run exhaustions")); err == nil {
			c.Add(mctx, int64(pt.Value), at)
		}
	}
}

// emitInt64Histogram records pt on the int64 histogram of its name.
func emitInt64Histogram(mctx context.Context, m metric.Meter, pt Metric, unit, desc string) {
	if h, err := m.Int64Histogram(pt.Name, metric.WithUnit(unit), metric.WithDescription(desc)); err == nil {
		h.Record(mctx, int64(pt.Value), metric.WithAttributes(pt.Attrs...))
	}
}
