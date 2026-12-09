package sessiontrace

import (
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/telemetry"
)

// Options configures a fold.
type Options struct {
	Now         time.Time
	Final       bool
	Outcome     string                // "reaped" | "released" | "parked" | "lost" | ""; any other value is ignored (treated as "")
	ReleaseKind telemetry.ReleaseKind // empty unless released
	AfterSeq    int64
}

// Emission is the result of a fold: spans, metric points and a watermark.
type Emission struct {
	TraceID   trace.TraceID // the session's (or focus's) trace id; zero for an empty Emission
	Root      string        // identity of the trace root: telemetry.IdentityRun for Fold, telemetry.IdentityFocus for focus
	Spans     []Span
	Metrics   []Metric
	Watermark int64
}

// Span is one synthesized span.
type Span struct {
	Name, Identity, ParentIdentity string // ParentIdentity "" = root
	Start, End                     time.Time
	Attrs                          []attribute.KeyValue
	Events                         []SpanEvent
	Links                          []trace.SpanContext
	Status                         codes.Code // codes.Ok or codes.Error only
	StatusDescription              string     // "" when Ok
}

// SpanEvent is a timestamped event on a Span.
type SpanEvent struct {
	Name  string
	Time  time.Time
	Attrs []attribute.KeyValue
}

// Metric is one aggregate metric point; Name is a telemetry.Metric* constant.
type Metric struct {
	Name  string
	Value float64
	Attrs []attribute.KeyValue
}

// Session outcomes.
const (
	OutcomeReaped   = "reaped"
	OutcomeReleased = "released"
	OutcomeParked   = "parked"
	OutcomeLost     = "lost"
)

// Status descriptions shared by the fold packages.
const (
	statusIncomplete   = "incomplete"
	statusWorkerFailed = "worker failed"
	statusWorkerExit   = "worker exited non-zero"
	statusRunLost      = "run lost"
)
