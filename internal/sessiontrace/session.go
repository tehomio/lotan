package sessiontrace

import (
	"cmp"
	"math"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

// recordTimes parses each record's TS; an unparseable one carries the
// previous record's time forward (base for the first).
func recordTimes(records []events.Event, base time.Time) []time.Time {
	out := make([]time.Time, len(records))
	prev := base
	for i, r := range records {
		if t, ok := events.ParseTS(r.TS); ok {
			prev = t
		}
		out[i] = prev
	}
	return out
}

// seconds is the non-negative duration from..to in seconds, by a single
// division of nanoseconds (not Duration.Seconds, which splits whole and
// fractional parts and can differ in the last digit).
func seconds(from, to time.Time) float64 {
	v := float64(to.Sub(from).Nanoseconds()) / 1e9
	if v < 0 {
		return 0
	}
	return v
}

func dataString(data map[string]any, key string) string {
	s, _ := data[key].(string)
	return s
}

func dataToken(data map[string]any, key string) string {
	tok, ok := telemetry.SafeToken(dataString(data, key))
	if !ok {
		return ""
	}
	return tok
}

func dataInt(data map[string]any, key string) (int64, bool) {
	return events.IntValue(data[key])
}

// latestOpening is the index of the last run.claimed/run.revived, else -1.
func latestOpening(records []events.Event) int {
	for i := len(records) - 1; i >= 0; i-- {
		if e := records[i].Event; e == events.RunClaimed || e == events.RunRevived {
			return i
		}
	}
	return -1
}

// sessionScope is the package's one rule for which records form the latest
// session, shared by Parked, RunGaugeFor and the folds: the last opening that
// carries a valid trace id (as telemetry.SessionFromRecords picks it), so an
// untraced revive stays inside the session it follows; when no opening is
// traced, the last opening of any kind (latestOpening). open is that opening's
// index, -1 when there is none; traced reports whether sess is set.
func sessionScope(records []events.Event) (sess telemetry.Session, traced bool, open int) {
	if s, ok := telemetry.SessionFromRecords(records); ok {
		if i := sessionOpenIndex(records, s.OpenedSeq); i >= 0 {
			return s, true, i
		}
	}
	return telemetry.Session{}, false, latestOpening(records)
}

// The park reasons sessionView.ParkedOn carries.
const (
	parkedOnBlocked   = "blocked"
	parkedOnExhausted = "exhausted"
)

// parkedIndex returns the index of the session's last worker.finished and the
// park reason when an uncleared block or exhaustion precedes it, else (-1, "").
func parkedIndex(scope []events.Event) (int, string) {
	k := -1
	for i, r := range scope {
		if r.Event == events.WorkerFinished {
			k = i
		}
	}
	if k < 0 {
		return -1, ""
	}
	if on := parkedReason(scope[:k]); on != "" {
		return k, on
	}
	return -1, ""
}

// parkedReason is the park reason an uncleared block (checked first) or
// exhaustion in records leaves, else "".
func parkedReason(records []events.Event) string {
	blocked, exhausted := false, false
	for _, r := range records {
		switch r.Event {
		case events.RunBlocked:
			blocked = true
		case events.RunUnblocked:
			blocked = false
		case events.RunExhausted:
			exhausted = true
		case events.RunResumed:
			exhausted = false
		}
	}
	switch {
	case blocked:
		return parkedOnBlocked
	case exhausted:
		return parkedOnExhausted
	}
	return ""
}

// Parked reports whether the latest session parked: an uncleared block or
// exhaustion precedes its last worker.finished. The session is scoped as the
// folds scope it: from the last traced run.claimed/run.revived (an untraced
// revive stays inside it), else from the last opening; with no opening at all
// every record is scanned.
func Parked(records []events.Event) bool {
	scope := records
	if _, _, i := sessionScope(records); i >= 0 {
		scope = records[i:]
	}
	k, _ := parkedIndex(scope)
	return k >= 0
}

// sessionView is the scoped, timed view of one session shared by the folds.
type sessionView struct {
	RunID          string
	Session        telemetry.Session
	Records        []events.Event // opening record .. ending record inclusive (or to the end when none)
	Times          []time.Time    // parallel to Records, from recordTimes(…, opts.Now)
	Start          time.Time      // Times[0]
	Final          bool
	Ending         int                   // index into Records of the ending record, -1 when none
	EndKind        string                // OutcomeReaped | OutcomeReleased | OutcomeParked | OutcomeLost | ""
	Lost           bool                  // opts.Outcome == OutcomeLost and sessionEnding found no ending
	ParkedOn       string                // parkedOnBlocked | parkedOnExhausted | "" (only when EndKind == parked)
	End            time.Time             // Times[Ending] when Ending >= 0, else opts.Now
	EndSeq         int64                 // Records[Ending].Seq when Ending >= 0, else math.MaxInt64
	Released       bool                  // EndKind == released || a valid opts.Outcome == released
	SessionOutcome string                // a valid opts.Outcome when non-empty, else EndKind
	ReleaseKind    telemetry.ReleaseKind // opts.ReleaseKind when .Valid(), else ""
	AfterSeq       int64                 // opts.AfterSeq
	Epic, EpicRoot string                // dataToken(opening.Data, "epic"/"epic_root")
	FocusEpic      string
	FocusLink      *trace.SpanContext
	Common         []attribute.KeyValue // for every envelope span
	MetricCommon   []attribute.KeyValue // for every aggregate point
	// Truncated is set by Fold before the run span: a cap dropped part of this
	// session's derivations, so the run span carries tevel.run.truncated.
	Truncated bool
}

func newSessionView(runID string, records []events.Event, beadID string, opts Options) (sessionView, bool) {
	sess, traced, open := sessionScope(records)
	if !traced {
		return sessionView{}, false
	}
	outcome := opts.Outcome
	switch outcome {
	case OutcomeReaped, OutcomeReleased, OutcomeParked, OutcomeLost:
	default:
		outcome = ""
	}
	scope := records[open:]
	times := recordTimes(scope, opts.Now)

	v := sessionView{
		RunID: runID, Session: sess, Final: opts.Final, Ending: -1,
		AfterSeq: opts.AfterSeq,
	}
	e, kind, parkedOn := sessionEnding(scope)
	v.ParkedOn = parkedOn
	if e >= 0 {
		v.Records, v.Times = scope[:e+1], times[:e+1]
		v.Ending, v.EndKind = e, kind
		v.End, v.EndSeq = v.Times[e], v.Records[e].Seq
		if outcome == OutcomeLost {
			// An ending the journal already holds (parked, reaped or released)
			// wins over a lost outcome, so a re-export after a scheduler
			// restart between a park and a revive is identical to the first.
			outcome = ""
		}
	} else {
		v.Records, v.Times = scope, times
		v.End, v.EndSeq = opts.Now, math.MaxInt64
		if outcome == OutcomeLost {
			v.Lost = true
			if l := sessionLastLost(scope); l >= 0 {
				v.Records, v.Times = scope[:l+1], times[:l+1]
				v.Ending, v.EndKind = l, OutcomeLost
				v.End, v.EndSeq = v.Times[l], v.Records[l].Seq
			}
		}
	}
	v.Start = v.Times[0]
	v.Released = v.EndKind == OutcomeReleased || outcome == OutcomeReleased
	v.SessionOutcome = cmp.Or(outcome, v.EndKind)
	if opts.ReleaseKind.Valid() {
		v.ReleaseKind = opts.ReleaseKind
	}

	opening := scope[0]
	v.Epic = dataToken(opening.Data, "epic")
	v.EpicRoot = dataToken(opening.Data, "epic_root")
	v.FocusEpic, v.FocusLink = sessionFocusLink(opening)
	sessionAddToken(&v.Common, telemetry.AttrRunID, runID)
	sessionAddToken(&v.Common, telemetry.AttrBeadID, beadID)
	sessionAddToken(&v.Common, telemetry.AttrEpicID, v.Epic)
	sessionAddToken(&v.Common, telemetry.AttrEpicRoot, v.EpicRoot)
	sessionAddToken(&v.MetricCommon, telemetry.AttrEpicID, v.Epic)
	sessionAddToken(&v.MetricCommon, telemetry.AttrEpicRoot, v.EpicRoot)
	return v, true
}

// sessionOpenIndex is the index of the last run.claimed/run.revived with
// seq openedSeq, else -1.
func sessionOpenIndex(records []events.Event, openedSeq int64) int {
	open := -1
	for i, r := range records {
		if r.Seq == openedSeq && (r.Event == events.RunClaimed || r.Event == events.RunRevived) {
			open = i
		}
	}
	return open
}

// sessionEnding resolves where scope's session ends: the first run.reaped or
// run.released after the opener, unless the session parked earlier. e is -1
// (and kind "") when it has not ended; parkedOn is set only when it parked.
func sessionEnding(scope []events.Event) (e int, kind, parkedOn string) {
	e = -1
	for j := 1; j < len(scope); j++ {
		if scope[j].Event == events.RunReaped {
			e, kind = j, OutcomeReaped
			break
		}
		if scope[j].Event == events.RunReleased {
			e, kind = j, OutcomeReleased
			break
		}
	}
	if k, on := parkedIndex(scope); k >= 1 && (e < 0 || k < e) {
		return k, OutcomeParked, on
	}
	return e, kind, ""
}

// sessionLastLost is the index of the last run.lost after scope's opener, else -1.
func sessionLastLost(scope []events.Event) int {
	for j := len(scope) - 1; j >= 1; j-- {
		if scope[j].Event == events.RunLost {
			return j
		}
	}
	return -1
}

// sessionFocusLink is the focus epic and the link to its focus span a
// run.claimed opening carries; both are zero unless the opening is a claim
// with a safe focus_epic and a valid focus_trace_id.
func sessionFocusLink(opening events.Event) (string, *trace.SpanContext) {
	if opening.Event != events.RunClaimed {
		return "", nil
	}
	fe := dataToken(opening.Data, "focus_epic")
	tid, err := trace.TraceIDFromHex(dataString(opening.Data, "focus_trace_id"))
	if fe == "" || err != nil || !tid.IsValid() {
		return "", nil
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     telemetry.DeriveSpanID(tid, telemetry.IdentityFocus),
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	return fe, &sc
}

// sessionAddToken appends key=val to dst when val passes telemetry.TokenAttr.
func sessionAddToken(dst *[]attribute.KeyValue, key attribute.Key, val string) {
	if kv, ok := telemetry.TokenAttr(key, val); ok {
		*dst = append(*dst, kv)
	}
}
