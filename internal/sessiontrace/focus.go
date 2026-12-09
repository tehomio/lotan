package sessiontrace

import (
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

const (
	focusOutcomeReplaced = "replaced"
	focusOutcomeCleared  = "cleared"
	focusOutcomeDrained  = "drained"
)

// focusOpen is one open drain: the raw epic, when and by which record
// it was set, and the trace id it was set under (zero when it carried none).
type focusOpen struct {
	epic    string
	setTime time.Time
	traceID trace.TraceID
}

// OpenFocus is one open drain: its raw epic, when it was set, and its trace id
// (zero when untraced).
type OpenFocus struct {
	Epic    string
	Since   time.Time
	TraceID trace.TraceID
}

// FocusState is the result of folding a scheduler journal's focus records. It
// holds every open drain in open order and, per record seq, the Emissions that
// record closed.
//
// EMITTED-ONCE CONTRACT: a FocusState is a pure function of the journal, so it
// remembers every closure it ever saw. The caller must emit ClosedAt only for
// the record it has JUST appended; asking for an older seq would re-emit spans
// that were already exported.
type FocusState struct {
	open   []*focusOpen
	closed map[int64][]Emission
}

// FoldFocus folds the focus.set / focus.cleared records of records, mirroring
// the model fold of the drain set (stringField reading of the epic, an empty epic on
// a set is ignored, a clear naming an unknown epic is stale). now stands in
// for the time of a record whose ts does not parse and that has no
// predecessor.
func FoldFocus(records []events.Event, now time.Time) FocusState {
	times := recordTimes(records, now)
	state := FocusState{closed: map[int64][]Emission{}}
	for i, rec := range records {
		switch rec.Event {
		case events.FocusSet:
			state.focusApplySet(rec, times[i])
		case events.FocusCleared:
			state.focusApplyCleared(rec, times[i])
		}
	}
	return state
}

// focusApplySet folds a focus.set at t: an empty epic is ignored; add mode
// appends a drain unless that epic is already open; any other mode closes
// every open drain as replaced and opens the new one, under the record's trace
// id when it carries a valid one. An add carrying update as a real JSON bool
// true only re-ceilings an open drain, so it never opens one: like the model
// fold, it is a no-op here whether or not the epic is open.
func (s *FocusState) focusApplySet(rec events.Event, t time.Time) {
	epic := focusText(rec.Data, "epic")
	if epic == "" {
		return
	}
	add := focusText(rec.Data, events.FocusSetModeKey) == events.FocusSetModeAdd
	if add {
		if update, _ := rec.Data[events.FocusSetUpdateKey].(bool); update {
			return
		}
		if slices.ContainsFunc(s.open, func(o *focusOpen) bool { return o.epic == epic }) {
			return
		}
	}
	open := &focusOpen{epic: epic, setTime: t}
	if tid, err := trace.TraceIDFromHex(dataString(rec.Data, "trace_id")); err == nil && tid.IsValid() {
		open.traceID = tid
	}
	if add {
		s.open = append(s.open, open)
		return
	}
	for _, o := range s.open {
		s.focusClose(o, rec.Seq, t, focusOutcomeReplaced)
	}
	s.open = []*focusOpen{open}
}

// focusApplyCleared folds a focus.cleared at t: with no epic it closes every
// open drain, with a named epic it closes that drain if open. The outcome is
// the record's kind when drained or cleared, else cleared.
func (s *FocusState) focusApplyCleared(rec events.Event, t time.Time) {
	ended := focusText(rec.Data, "epic")
	outcome := dataString(rec.Data, "kind")
	if outcome != focusOutcomeDrained && outcome != focusOutcomeCleared {
		outcome = focusOutcomeCleared
	}
	if ended == "" {
		for _, o := range s.open {
			s.focusClose(o, rec.Seq, t, outcome)
		}
		s.open = nil
		return
	}
	i := slices.IndexFunc(s.open, func(o *focusOpen) bool { return o.epic == ended })
	if i < 0 {
		return
	}
	s.focusClose(s.open[i], rec.Seq, t, outcome)
	s.open = slices.Delete(slices.Clone(s.open), i, i+1)
}

// focusText reads a field the way model.stringField does: a present scalar is its
// text, anything else (absent, null, list, table) is "".
func focusText(data map[string]any, key string) string {
	v, ok := data[key]
	if !ok {
		return ""
	}
	text, _ := events.ScalarText(v)
	return text
}

// focusClose closes o at seq; callers remove it from the open drains. Only a
// drain with a valid trace id produces an Emission.
func (s *FocusState) focusClose(o *focusOpen, seq int64, end time.Time, outcome string) {
	if !o.traceID.IsValid() {
		return
	}
	name := "focus"
	attrs := make([]attribute.KeyValue, 0, 2)
	if _, ok := telemetry.SafeToken(o.epic); ok {
		name = "focus " + o.epic
	}
	if kv, ok := telemetry.TokenAttr(telemetry.AttrFocusEpic, o.epic); ok {
		attrs = append(attrs, kv)
	}
	attrs = append(attrs, telemetry.AttrFocusOutcome.String(outcome))
	s.closed[seq] = append(s.closed[seq], Emission{
		TraceID:   o.traceID,
		Root:      telemetry.IdentityFocus,
		Watermark: seq,
		Spans: []Span{{
			Name:     name,
			Identity: telemetry.IdentityFocus,
			Start:    o.setTime,
			End:      end,
			Attrs:    attrs,
			Status:   codes.Ok,
		}},
		Metrics: []Metric{{
			Name:  telemetry.MetricFocusDuration,
			Value: seconds(o.setTime, end),
			Attrs: []attribute.KeyValue{telemetry.AttrFocusOutcome.String(outcome)},
		}},
	})
}

// ClosedAt returns one Emission per traced drain the record with seq closed,
// in open order; nil when it closed none. See FocusState for the emitted-once
// contract.
func (s FocusState) ClosedAt(seq int64) []Emission {
	return slices.Clone(s.closed[seq])
}

// Open returns the open drains in open order; nil when none is open. Untraced
// drains are included.
func (s FocusState) Open() []OpenFocus {
	if len(s.open) == 0 {
		return nil
	}
	out := make([]OpenFocus, 0, len(s.open))
	for _, o := range s.open {
		out = append(out, OpenFocus{Epic: o.epic, Since: o.setTime, TraceID: o.traceID})
	}
	return out
}
