package telemetry

import (
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
)

// Session is the trace identity a run journal's latest opening record
// carries.
type Session struct {
	TraceID   trace.TraceID
	RunSpanID trace.SpanID
	OpenedSeq int64
	// OpenedTS is the opening record's TS verbatim.
	OpenedTS string
	// Previous links to the trace a revived run continues from, if recorded.
	Previous *trace.SpanContext
}

// SessionFromRecords scans records and returns the Session of the LAST
// run.claimed or run.revived record whose data carries a valid trace_id.
func SessionFromRecords(records []events.Event) (Session, bool) {
	var out Session
	found := false
	for _, rec := range records {
		if rec.Event != events.RunClaimed && rec.Event != events.RunRevived {
			continue
		}
		if rec.Data == nil {
			continue
		}
		raw, isStr := rec.Data["trace_id"].(string)
		if !isStr {
			continue
		}
		tid, err := trace.TraceIDFromHex(raw)
		if err != nil {
			continue
		}
		found = true
		out = Session{
			TraceID:   tid,
			RunSpanID: DeriveSpanID(tid, IdentityRun),
			OpenedSeq: rec.Seq,
			OpenedTS:  rec.TS,
			Previous:  sessionPrevious(rec.Data),
		}
	}
	if !found {
		return Session{}, false
	}
	return out, true
}

func sessionPrevious(data map[string]any) *trace.SpanContext {
	pt, ok := data["prev_trace_id"].(string)
	if !ok {
		return nil
	}
	ps, ok := data["prev_span_id"].(string)
	if !ok {
		return nil
	}
	tid, err := trace.TraceIDFromHex(pt)
	if err != nil {
		return nil
	}
	sid, err := trace.SpanIDFromHex(ps)
	if err != nil {
		return nil
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, Remote: true,
	})
	return &sc
}
