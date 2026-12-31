package sessiontrace

import (
	"math"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
)

func TestRecordTimes(t *testing.T) {
	base := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	good := time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)
	recs := []events.Event{
		{TS: "garbage"},
		{TS: events.FormatTS(good)},
		{TS: "also bad"},
	}
	got := recordTimes(recs, base)
	if len(got) != 3 {
		t.Fatalf("len = %d", len(got))
	}
	if !got[0].Equal(base) || !got[1].Equal(good) || !got[2].Equal(good) {
		t.Fatalf("times = %v", got)
	}
	if len(recordTimes(nil, base)) != 0 {
		t.Fatal("empty input must give empty output")
	}
}

func TestSeconds(t *testing.T) {
	from := time.Date(2026, 1, 1, 23, 30, 42, 0, time.UTC)
	to := from.Add(1137698 * time.Microsecond)
	d := to.Sub(from)
	// The fixture must discriminate the d.Seconds() mutant.
	if d.Seconds() == float64(d.Nanoseconds())/1e9 {
		t.Fatal("fixture does not discriminate Duration.Seconds from single division")
	}
	if got := seconds(from, to); got != 1.137698 {
		t.Fatalf("seconds = %v, want 1.137698", got)
	}
	if got := seconds(to, from); got != 0 {
		t.Fatalf("negative must clamp to 0, got %v", got)
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#A parked worker's exit ends its session (R1)
func TestParked(t *testing.T) {
	tests := []struct {
		name string
		seq  func(j *testJournal)
		want bool
	}{
		{"blocked then finished", func(j *testJournal) {
			j.claim(nil)
			j.add(events.RunBlocked, nil)
			j.add(events.WorkerFinished, nil)
		}, true},
		{"exhausted then finished", func(j *testJournal) {
			j.claim(nil)
			j.add(events.RunExhausted, nil)
			j.add(events.WorkerFinished, nil)
		}, true},
		{"unblocked before finished", func(j *testJournal) {
			j.claim(nil)
			j.add(events.RunBlocked, nil)
			j.add(events.RunUnblocked, nil)
			j.add(events.WorkerFinished, nil)
		}, false},
		{"resumed before finished", func(j *testJournal) {
			j.claim(nil)
			j.add(events.RunExhausted, nil)
			j.add(events.RunResumed, nil)
			j.add(events.WorkerFinished, nil)
		}, false},
		{"no worker.finished", func(j *testJournal) {
			j.claim(nil)
			j.add(events.RunBlocked, nil)
			j.phase("build", "")
		}, false},
		{"earlier claim block does not leak across revive", func(j *testJournal) {
			j.claim(nil)
			j.add(events.RunBlocked, nil)
			j.add(events.WorkerFinished, nil)
			j.add(events.RunRevived, map[string]any{"trace_id": testFocusTraceHex})
			j.add(events.WorkerFinished, nil)
		}, false},
		{"no opening scans everything", func(j *testJournal) {
			j.add(events.RunBlocked, nil)
			j.add(events.WorkerFinished, nil)
		}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			j := newTestJournal(t, "bead-1")
			tc.seq(j)
			if got := Parked(j.records()); got != tc.want {
				t.Fatalf("Parked = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewSessionViewPicksLastOpening(t *testing.T) {
	j := newTestJournal(t, "bead-1")
	j.claim(nil)
	j.phase("a", "")
	second := j.add(events.RunRevived, map[string]any{"trace_id": testFocusTraceHex})
	j.add(events.RunRevived, map[string]any{"bead": "no trace"})
	j.phase("b", "")
	now := j.at(second).Add(time.Hour)
	v, ok := newSessionView("bead-1", j.records(), "bead-1", Options{Now: now, Final: true})
	if !ok {
		t.Fatal("no view")
	}
	if v.Records[0].Seq != second || v.Session.OpenedSeq != second {
		t.Fatalf("opening seq = %d", v.Records[0].Seq)
	}
	if len(v.Records) != 3 || len(v.Times) != 3 || !v.Start.Equal(j.at(second)) || !v.Final {
		t.Fatalf("records=%d times=%d start=%v", len(v.Records), len(v.Times), v.Start)
	}
	if v.Ending != -1 || v.EndKind != "" || v.EndSeq != math.MaxInt64 || !v.End.Equal(now) {
		t.Fatalf("no-ending fields: %d %q %d %v", v.Ending, v.EndKind, v.EndSeq, v.End)
	}
	if v.SessionOutcome != "" || v.Released {
		t.Fatalf("outcome=%q released=%v", v.SessionOutcome, v.Released)
	}
}

func TestNewSessionViewTruncatesAtReaped(t *testing.T) {
	j := newTestJournal(t, "bead-1")
	j.claim(nil)
	j.phase("a", "")
	reaped := j.add(events.RunReaped, nil)
	j.phase("late", "")
	v, ok := newSessionView("bead-1", j.records(), "bead-1", Options{Now: j.at(reaped).Add(time.Hour), AfterSeq: 7})
	if !ok {
		t.Fatal("no view")
	}
	if len(v.Records) != 3 || v.Ending != 2 || v.EndKind != OutcomeReaped || v.EndSeq != reaped ||
		!v.End.Equal(j.at(reaped)) || v.SessionOutcome != OutcomeReaped || v.Released ||
		v.AfterSeq != 7 || v.RunID != "bead-1" {
		t.Fatalf("unexpected view: %+v", v)
	}
}

func TestNewSessionViewParkedBeatsLaterRelease(t *testing.T) {
	j := newTestJournal(t, "bead-1")
	j.claim(nil)
	j.add(events.RunBlocked, nil)
	fin := j.add(events.WorkerFinished, nil)
	j.add(events.RunReleased, nil)
	v, ok := newSessionView("bead-1", j.records(), "bead-1", Options{Now: j.at(fin)})
	if !ok {
		t.Fatal("no view")
	}
	if v.EndKind != OutcomeParked || v.ParkedOn != "blocked" || v.EndSeq != fin || len(v.Records) != 3 || v.Released {
		t.Fatalf("unexpected view: kind=%q on=%q endseq=%d n=%d", v.EndKind, v.ParkedOn, v.EndSeq, len(v.Records))
	}

	// A release before the parking worker.finished ends the session as released.
	j = newTestJournal(t, "bead-1")
	j.claim(nil)
	j.add(events.RunBlocked, nil)
	rel := j.add(events.RunReleased, nil)
	j.add(events.WorkerFinished, nil)
	v, _ = newSessionView("bead-1", j.records(), "bead-1", Options{Now: j.at(rel)})
	if v.EndKind != OutcomeReleased || v.EndSeq != rel || v.ParkedOn != "" || !v.Released {
		t.Fatalf("unexpected view: kind=%q on=%q", v.EndKind, v.ParkedOn)
	}

	// Exhausted park.
	j = newTestJournal(t, "bead-1")
	j.claim(nil)
	j.add(events.RunExhausted, nil)
	j.add(events.WorkerFinished, nil)
	v, _ = newSessionView("bead-1", j.records(), "bead-1", Options{})
	if v.EndKind != OutcomeParked || v.ParkedOn != "exhausted" {
		t.Fatalf("kind=%q on=%q", v.EndKind, v.ParkedOn)
	}
}

func TestNewSessionViewReleasedByOption(t *testing.T) {
	j := newTestJournal(t, "bead-1")
	j.claim(nil)
	j.phase("a", "")
	v, _ := newSessionView("bead-1", j.records(), "bead-1", Options{
		Outcome: OutcomeReleased, ReleaseKind: telemetry.ReleaseKind("bogus-kind"),
	})
	if !v.Released || v.SessionOutcome != OutcomeReleased || v.EndKind != "" {
		t.Fatalf("released=%v outcome=%q endkind=%q", v.Released, v.SessionOutcome, v.EndKind)
	}
	if v.ReleaseKind != "" {
		t.Fatalf("invalid release kind must be dropped, got %q", v.ReleaseKind)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Typed journal derivations are bounded (R11)
func TestNewSessionViewValidReleaseKind(t *testing.T) {
	j := newTestJournal(t, "bead-1")
	j.claim(nil)
	v, _ := newSessionView("bead-1", j.records(), "bead-1", Options{ReleaseKind: telemetry.ReleaseDeadWorker})
	if v.ReleaseKind != telemetry.ReleaseDeadWorker {
		t.Fatalf("release kind = %q", v.ReleaseKind)
	}
}

func TestNewSessionViewFocusLink(t *testing.T) {
	j := newTestJournal(t, "bead-1")
	j.claim(map[string]any{"focus_epic": "epic-9", "focus_trace_id": testFocusTraceHex})
	v, _ := newSessionView("bead-1", j.records(), "bead-1", Options{})
	tid, _ := trace.TraceIDFromHex(testFocusTraceHex)
	if v.FocusEpic != "epic-9" || v.FocusLink == nil {
		t.Fatalf("focus not linked: %+v", v.FocusLink)
	}
	l := *v.FocusLink
	if l.TraceID() != tid || l.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityFocus) ||
		!l.IsRemote() || l.TraceFlags() != trace.FlagsSampled {
		t.Fatalf("bad link: %v", l)
	}

	cases := map[string]map[string]any{
		"invalid hex":   {"focus_epic": "epic-9", "focus_trace_id": "nothex"},
		"zero trace id": {"focus_epic": "epic-9", "focus_trace_id": "00000000000000000000000000000000"},
		"no epic":       {"focus_trace_id": testFocusTraceHex},
		"bad epic":      {"focus_epic": "has space", "focus_trace_id": testFocusTraceHex},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			j := newTestJournal(t, "bead-1")
			j.claim(extra)
			v, _ := newSessionView("bead-1", j.records(), "bead-1", Options{})
			if v.FocusLink != nil || v.FocusEpic != "" {
				t.Fatalf("expected no focus link: %+v", v.FocusLink)
			}
		})
	}

	j = newTestJournal(t, "bead-1")
	j.add(events.RunRevived, map[string]any{
		"trace_id": testTraceHex, "focus_epic": "epic-9", "focus_trace_id": testFocusTraceHex,
	})
	v, _ = newSessionView("bead-1", j.records(), "bead-1", Options{})
	if v.FocusLink != nil || v.FocusEpic != "" {
		t.Fatal("run.revived must not produce a focus link")
	}
}

func TestNewSessionViewCommon(t *testing.T) {
	j := newTestJournal(t, "bead-1")
	j.claim(map[string]any{"epic": "epic-1", "epic_root": "root-1"})
	v, _ := newSessionView("bead-1", j.records(), "bead-2", Options{})
	wantCommon := []attribute.KeyValue{
		telemetry.AttrRunID.String("bead-1"), telemetry.AttrBeadID.String("bead-2"),
		telemetry.AttrEpicID.String("epic-1"),
		telemetry.AttrEpicRoot.String("root-1"),
	}
	if !kvsEqual(v.Common, wantCommon) {
		t.Fatalf("Common = %v", v.Common)
	}
	wantMetric := wantCommon[2:]
	if !kvsEqual(v.MetricCommon, wantMetric) {
		t.Fatalf("MetricCommon = %v", v.MetricCommon)
	}
	if v.Epic != "epic-1" || v.EpicRoot != "root-1" {
		t.Fatalf("epic=%q root=%q", v.Epic, v.EpicRoot)
	}

	// Invalid epic token omitted.
	j = newTestJournal(t, "bead-1")
	j.claim(map[string]any{"epic": "bad epic!", "epic_root": "root-1"})
	v, _ = newSessionView("bead-1", j.records(), "bead-2", Options{})
	want := []attribute.KeyValue{
		telemetry.AttrRunID.String("bead-1"), telemetry.AttrBeadID.String("bead-2"),
		telemetry.AttrEpicRoot.String("root-1"),
	}
	if !kvsEqual(v.Common, want) || v.Epic != "" {
		t.Fatalf("Common = %v epic=%q", v.Common, v.Epic)
	}
	if !kvsEqual(v.MetricCommon, want[2:]) {
		t.Fatalf("MetricCommon = %v", v.MetricCommon)
	}
}

func kvsEqual(a, b []attribute.KeyValue) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSessionScopeUntracedReviveStaysInTheTracedSession pins the one scoping
// rule: an untraced run.revived does not open a session, so Parked, RunGaugeFor
// and Fold all read the session opened by the earlier traced claim.
func TestSessionScopeUntracedReviveStaysInTheTracedSession(t *testing.T) {
	j := newTestJournal(t, "tevel-sc1")
	claim := j.claim(map[string]any{"epic": "tevel-e1"})
	j.phase("build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1")
	j.add(events.RunBlocked, map[string]any{"reason": "bead open"})
	finished := j.add(events.WorkerFinished, nil)
	j.add(events.RunRevived, map[string]any{"epic": "tevel-e2"}) // no trace_id
	recs := j.records()
	now := j.base.Add(time.Hour)

	if _, traced, open := sessionScope(recs); !traced || recs[open].Seq != claim {
		t.Fatalf("sessionScope = traced %v open %d, want the traced claim", traced, open)
	}
	if !Parked(recs) {
		t.Error("Parked = false, want true: the untraced revive is inside the parked session")
	}

	run := model.Replay(j.runID, recs)
	g := RunGaugeFor(run, recs, now, false)
	if g.State != StateBlocked {
		t.Errorf("gauge state = %q, want %q", g.State, StateBlocked)
	}
	if g.Workflow != "build" || g.Step != "intake" || g.Epic != "tevel-e1" {
		t.Errorf("gauge = %s.%s epic %q, want build.intake epic tevel-e1", g.Workflow, g.Step, g.Epic)
	}

	v, ok := newSessionView(j.runID, recs, run.BeadID, Options{Now: now, Final: true})
	if !ok {
		t.Fatal("no view")
	}
	if v.Session.OpenedSeq != claim || v.EndKind != OutcomeParked || v.EndSeq != finished || v.ParkedOn != parkedOnBlocked {
		t.Fatalf("view opened %d ended %q at %d on %q, want parked at %d", v.Session.OpenedSeq, v.EndKind, v.EndSeq, v.ParkedOn, finished)
	}
	if em := Fold(j.runID, recs, Options{Now: now, Final: true}); em.TraceID.String() != testTraceHex {
		t.Fatalf("Fold trace = %s, want the claim's %s", em.TraceID, testTraceHex)
	}
}

// TestSessionScopeWithoutATracedOpeningFallsBackToTheLatestOpening keeps
// Parked and RunGaugeFor working on a journal with no trace id at all.
func TestSessionScopeWithoutATracedOpeningFallsBackToTheLatestOpening(t *testing.T) {
	j := newTestJournal(t, "tevel-sc2")
	j.add(events.RunClaimed, map[string]any{"bead": j.runID, "epic": "tevel-old"})
	j.phase("build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1")
	j.add(events.RunBlocked, nil)
	j.add(events.WorkerFinished, nil)
	revive := j.add(events.RunRevived, map[string]any{"epic": "tevel-new"})
	j.phase("build.review-gate", "step=tevel-mol-s2 mol=tevel-mol-b1")
	recs := j.records()

	if _, traced, open := sessionScope(recs); traced || recs[open].Seq != revive {
		t.Fatalf("sessionScope = traced %v open %d, want the untraced revive", traced, open)
	}
	if Parked(recs) {
		t.Error("Parked = true, want false: the earlier park is outside the latest opening")
	}
	g := RunGaugeFor(model.Replay(j.runID, recs), recs, j.base.Add(time.Hour), false)
	if g.Workflow != "build" || g.Step != "review-gate" || g.Round != 1 || g.Epic != "tevel-new" {
		t.Errorf("gauge = %s.%s round %d epic %q, want build.review-gate round 1 epic tevel-new", g.Workflow, g.Step, g.Round, g.Epic)
	}
	if _, ok := newSessionView(j.runID, recs, j.runID, Options{}); ok {
		t.Error("newSessionView without a traced opening must not fold")
	}
}

func TestSessionBoundOutcomeClosedSet(t *testing.T) {
	build := func(reaped bool, outcome string) sessionView {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		if reaped {
			j.add(events.RunReaped, nil)
		}
		sv, ok := newSessionView("run-1", j.records(), "bead-1",
			Options{Now: j.at(1).Add(time.Hour), Outcome: outcome})
		if !ok {
			t.Fatal("no session")
		}
		return sv
	}
	if sv := build(true, "bogus\n"); sv.SessionOutcome != OutcomeReaped || sv.Released {
		t.Fatalf("reaped+bogus: outcome=%q released=%v", sv.SessionOutcome, sv.Released)
	}
	if sv := build(false, "bogus\n"); sv.SessionOutcome != "" || sv.Released {
		t.Fatalf("open+bogus: outcome=%q released=%v", sv.SessionOutcome, sv.Released)
	}
	for _, o := range []string{OutcomeReaped, OutcomeReleased, OutcomeParked} {
		sv := build(false, o)
		if sv.SessionOutcome != o || sv.Released != (o == OutcomeReleased) {
			t.Errorf("%s: outcome=%q released=%v", o, sv.SessionOutcome, sv.Released)
		}
	}
}
