package sessiontrace

import (
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/testutil/corpus"
)

func focusAttrMap(t *testing.T, kvs []attribute.KeyValue) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, kv := range kvs {
		m[string(kv.Key)] = kv.Value.String()
	}
	return m
}

func focusSetData(epic string) map[string]any {
	return map[string]any{"epic": epic, "trace_id": testFocusTraceHex}
}

// focusCaseJournals builds the journals of the TestFocusSpanFromSetToCleared
// cases (also replayed prefix by prefix against the board fold).
func focusCaseJournals(t *testing.T) map[string]*testJournal {
	t.Helper()
	out := map[string]*testJournal{}
	mk := func(name string, f func(j *testJournal)) {
		j := newTestJournal(t, config.SchedulerRunID)
		f(j)
		out[name] = j
	}
	mk("drained", func(j *testJournal) {
		j.add(events.FocusSet, focusSetData("tevel-e1"))
		j.add(events.FocusCleared, map[string]any{"kind": "drained"})
	})
	mk("replaced", func(j *testJournal) {
		j.add(events.FocusSet, focusSetData("tevel-a"))
		j.add(events.FocusSet, focusSetData("tevel-b"))
	})
	mk("untraced", func(j *testJournal) {
		j.add(events.FocusSet, map[string]any{"epic": "tevel-a"})
		j.add(events.FocusCleared, map[string]any{"kind": "drained"})
	})
	mk("open", func(j *testJournal) { j.add(events.FocusSet, focusSetData("tevel-a")) })
	mk("stale", func(j *testJournal) {
		j.add(events.FocusSet, focusSetData("tevel-a"))
		j.add(events.FocusSet, focusSetData("tevel-b"))
		j.add(events.FocusCleared, map[string]any{"epic": "tevel-a", "kind": "drained"})
	})
	mk("epicless", func(j *testJournal) {
		j.add(events.FocusSet, focusSetData("tevel-a"))
		j.add(events.FocusCleared, map[string]any{"kind": "drained"})
	})
	mk("nokind", func(j *testJournal) {
		j.add(events.FocusSet, focusSetData("tevel-a"))
		j.add(events.FocusCleared, map[string]any{})
	})
	mk("emptyset", func(j *testJournal) {
		j.add(events.FocusSet, focusSetData("tevel-a"))
		j.add(events.FocusSet, map[string]any{"epic": "", "trace_id": testFocusTraceHex})
	})
	mk("scalar-epic", func(j *testJournal) {
		j.add(events.FocusSet, map[string]any{"epic": 42, "trace_id": testFocusTraceHex})
		j.add(events.FocusSet, map[string]any{"epic": []any{"x"}})
		j.add(events.FocusCleared, map[string]any{"epic": 42})
	})
	return out
}

// closedBy is the first Emission ClosedAt returns for seq; ok is false when
// that record closed no traced drain.
func closedBy(s FocusState, seq int64) (Emission, bool) {
	ems := s.ClosedAt(seq)
	if len(ems) == 0 {
		return Emission{}, false
	}
	return ems[0], true
}

// current is the first open drain's raw epic and set time; ok is false when
// none is open.
func current(s FocusState) (epic string, since time.Time, ok bool) {
	open := s.Open()
	if len(open) == 0 {
		return "", time.Time{}, false
	}
	return open[0].Epic, open[0].Since, true
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Focus span for an epic drain (R2)
func TestFocusSpanFromSetToCleared(t *testing.T) {
	t.Run("drained", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		set := j.add(events.FocusSet, focusSetData("tevel-e1"))
		clr := j.add(events.FocusCleared, map[string]any{"kind": "drained"})
		st := FoldFocus(j.records(), j.at(clr))
		if _, ok := closedBy(st, set); ok {
			t.Fatal("the set record closed a focus")
		}
		em, ok := closedBy(st, clr)
		if !ok {
			t.Fatal("clear closed nothing")
		}
		if em.TraceID.String() != testFocusTraceHex || em.Root != telemetry.IdentityFocus || em.Watermark != clr {
			t.Fatalf("emission header = %v %q %d", em.TraceID, em.Root, em.Watermark)
		}
		if len(em.Spans) != 1 {
			t.Fatalf("spans = %d", len(em.Spans))
		}
		sp := em.Spans[0]
		if sp.Identity != telemetry.IdentityFocus || sp.ParentIdentity != "" || sp.Name != "focus tevel-e1" {
			t.Fatalf("span = %q %q %q", sp.Identity, sp.ParentIdentity, sp.Name)
		}
		if sp.Status != codes.Ok || sp.StatusDescription != "" {
			t.Fatalf("status = %v %q", sp.Status, sp.StatusDescription)
		}
		if !sp.Start.Equal(j.at(set)) || !sp.End.Equal(j.at(clr)) {
			t.Fatalf("span window = %v..%v", sp.Start, sp.End)
		}
		attrs := focusAttrMap(t, sp.Attrs)
		want := map[string]string{"lotan.focus.epic": "tevel-e1", "lotan.focus.outcome": "drained"}
		if len(attrs) != 2 || attrs["lotan.focus.epic"] != want["lotan.focus.epic"] || attrs["lotan.focus.outcome"] != "drained" {
			t.Fatalf("attrs = %v", attrs)
		}
		if foldHasAttr(sp.Attrs, attribute.Key("lotan."+"domain")) {
			t.Fatal("focus span carries retired domain")
		}
		if len(em.Metrics) != 1 {
			t.Fatalf("metrics = %d", len(em.Metrics))
		}
		m := em.Metrics[0]
		if m.Name != telemetry.MetricFocusDuration || m.Value != 1 {
			t.Fatalf("metric = %q %v", m.Name, m.Value)
		}
		if got := focusAttrMap(t, m.Attrs); len(got) != 1 || got["lotan.focus.outcome"] != "drained" {
			t.Fatalf("metric attrs = %v (must be exactly the outcome: no domain, no epic)", got)
		}
	})

	t.Run("duration is the set-to-close span", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, focusSetData("tevel-e1"))
		j.phase("x", "y") // unrelated records widen the window
		j.phase("x", "y")
		clr := j.add(events.FocusCleared, map[string]any{"kind": "cleared"})
		em, ok := closedBy(FoldFocus(j.records(), j.at(clr)), clr)
		if !ok || em.Metrics[0].Value != 3 {
			t.Fatalf("duration = %v ok=%v, want 3", em.Metrics, ok)
		}
	})

	t.Run("replaced", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		a := j.add(events.FocusSet, focusSetData("tevel-a"))
		b := j.add(events.FocusSet, focusSetData("tevel-b"))
		st := FoldFocus(j.records(), j.at(b))
		if _, ok := closedBy(st, a); ok {
			t.Fatal("first set closed something")
		}
		em, ok := closedBy(st, b)
		if !ok {
			t.Fatal("second set closed nothing")
		}
		attrs := focusAttrMap(t, em.Spans[0].Attrs)
		if attrs["lotan.focus.outcome"] != "replaced" || attrs["lotan.focus.epic"] != "tevel-a" {
			t.Fatalf("attrs = %v", attrs)
		}
		if got := focusAttrMap(t, em.Metrics[0].Attrs); got["lotan.focus.outcome"] != "replaced" {
			t.Fatalf("metric attrs = %v", got)
		}
		if epic, since, ok := current(st); !ok || epic != "tevel-b" || !since.Equal(j.at(b)) {
			t.Fatalf("current = %q %v %v", epic, since, ok)
		}
	})

	t.Run("untraced focus emits nothing", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, map[string]any{"epic": "tevel-a"})
		clr := j.add(events.FocusCleared, map[string]any{"kind": "drained"})
		st := FoldFocus(j.records(), j.at(clr))
		if _, ok := closedBy(st, clr); ok {
			t.Fatal("untraced focus produced an emission")
		}
		if _, _, ok := current(st); ok {
			t.Fatal("focus still open after the clear")
		}
	})

	t.Run("invalid trace id emits nothing", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, map[string]any{"epic": "tevel-a", "trace_id": "zz"})
		j.add(events.FocusSet, map[string]any{"epic": "tevel-b", "trace_id": "00000000000000000000000000000000"})
		clr := j.add(events.FocusCleared, map[string]any{})
		st := FoldFocus(j.records(), j.at(clr))
		for seq := int64(0); seq <= clr+1; seq++ {
			if _, ok := closedBy(st, seq); ok {
				t.Fatalf("seq %d closed a traced focus", seq)
			}
		}
	})

	t.Run("open focus", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		set := j.add(events.FocusSet, focusSetData("tevel-a"))
		j.phase("x", "y")
		st := FoldFocus(j.records(), j.at(set))
		for seq := int64(-1); seq <= 5; seq++ {
			if _, ok := closedBy(st, seq); ok {
				t.Fatalf("open focus closed by seq %d", seq)
			}
		}
		if epic, since, ok := current(st); !ok || epic != "tevel-a" || !since.Equal(j.at(set)) {
			t.Fatalf("current = %q %v %v", epic, since, ok)
		}
		if _, _, ok := current(FoldFocus(nil, time.Time{})); ok {
			t.Fatal("empty journal has a focus")
		}
	})

	t.Run("untraced open focus is still current", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		set := j.add(events.FocusSet, map[string]any{"epic": "tevel-a"})
		if epic, _, ok := current(FoldFocus(j.records(), j.at(set))); !ok || epic != "tevel-a" {
			t.Fatalf("current = %q %v", epic, ok)
		}
	})

	t.Run("stale clear", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, focusSetData("tevel-a"))
		j.add(events.FocusSet, focusSetData("tevel-b"))
		stale := j.add(events.FocusCleared, map[string]any{"epic": "tevel-a", "kind": "drained"})
		st := FoldFocus(j.records(), j.at(stale))
		if _, ok := closedBy(st, stale); ok {
			t.Fatal("stale clear closed the new focus")
		}
		if epic, _, ok := current(st); !ok || epic != "tevel-b" {
			t.Fatalf("current = %q %v, want tevel-b", epic, ok)
		}
		// a clear naming the CURRENT epic does close it.
		named := j.add(events.FocusCleared, map[string]any{"epic": "tevel-b", "kind": "drained"})
		st = FoldFocus(j.records(), j.at(named))
		em, ok := closedBy(st, named)
		if !ok || focusAttrMap(t, em.Spans[0].Attrs)["lotan.focus.epic"] != "tevel-b" {
			t.Fatalf("named clear = %v %v", em, ok)
		}
	})

	t.Run("epic-less clear", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, focusSetData("tevel-a"))
		clr := j.add(events.FocusCleared, map[string]any{"kind": "drained"})
		st := FoldFocus(j.records(), j.at(clr))
		if _, ok := closedBy(st, clr); !ok {
			t.Fatal("epic-less clear did not close the focus")
		}
		if _, _, ok := current(st); ok {
			t.Fatal("focus still open")
		}
	})

	t.Run("kind defaults to cleared", func(t *testing.T) {
		for name, data := range map[string]map[string]any{
			"absent":  {},
			"unknown": {"kind": "weird"},
			"cleared": {"kind": "cleared"},
			"nonstr":  {"kind": 7},
		} {
			j := newTestJournal(t, config.SchedulerRunID)
			j.add(events.FocusSet, focusSetData("tevel-a"))
			clr := j.add(events.FocusCleared, data)
			em, ok := closedBy(FoldFocus(j.records(), j.at(clr)), clr)
			if !ok {
				t.Fatalf("%s: nothing closed", name)
			}
			if got := focusAttrMap(t, em.Spans[0].Attrs)["lotan.focus.outcome"]; got != "cleared" {
				t.Fatalf("%s: outcome = %q", name, got)
			}
		}
	})

	t.Run("empty-epic set ignored", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		a := j.add(events.FocusSet, focusSetData("tevel-a"))
		blank := j.add(events.FocusSet, map[string]any{"epic": "", "trace_id": testFocusTraceHex})
		noKey := j.add(events.FocusSet, map[string]any{"trace_id": testFocusTraceHex})
		st := FoldFocus(j.records(), j.at(noKey))
		for _, seq := range []int64{a, blank, noKey} {
			if _, ok := closedBy(st, seq); ok {
				t.Fatalf("seq %d closed a focus", seq)
			}
		}
		if epic, since, ok := current(st); !ok || epic != "tevel-a" || !since.Equal(j.at(a)) {
			t.Fatalf("current = %q %v %v", epic, since, ok)
		}
	})

	t.Run("unsafe epic keeps a bare name and no epic attribute", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, map[string]any{"epic": "bad epic/with space", "trace_id": testFocusTraceHex})
		clr := j.add(events.FocusCleared, map[string]any{"kind": "drained"})
		em, ok := closedBy(FoldFocus(j.records(), j.at(clr)), clr)
		if !ok {
			t.Fatal("nothing closed")
		}
		if em.Spans[0].Name != "focus" {
			t.Fatalf("name = %q", em.Spans[0].Name)
		}
		if _, has := focusAttrMap(t, em.Spans[0].Attrs)["lotan.focus.epic"]; has {
			t.Fatal("unsafe epic became an attribute")
		}
	})

	t.Run("unparseable ts carries the previous time forward", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		set := j.add(events.FocusSet, focusSetData("tevel-a"))
		clr := j.add(events.FocusCleared, map[string]any{"kind": "drained"})
		recs := j.records()
		recs[1].TS = "garbage"
		em, ok := closedBy(FoldFocus(recs, time.Time{}), clr)
		if !ok || em.Metrics[0].Value != 0 || !em.Spans[0].End.Equal(j.at(set)) {
			t.Fatalf("emission = %+v ok=%v", em, ok)
		}
	})
}

func TestFocusFoldMatchesTheBoardFold(t *testing.T) {
	base, ok := events.ParseTS(corpus.Base)
	if !ok {
		t.Fatalf("corpus base %q does not parse", corpus.Base)
	}
	var corpusRecs []events.Event
	for _, st := range corpus.Steps() {
		if st.Run != config.SchedulerRunID {
			continue
		}
		seq := int64(len(corpusRecs) + 1)
		corpusRecs = append(corpusRecs, events.Event{
			Run: st.Run, Seq: seq, Event: st.Event, Actor: st.Actor, Data: st.Data,
			TS: events.FormatTS(base.Add(time.Duration(st.Offset) * time.Second)),
		})
	}
	sets, clears := 0, 0
	for _, r := range corpusRecs {
		switch r.Event {
		case events.FocusSet:
			sets++
		case events.FocusCleared:
			clears++
		}
	}
	if sets < 2 || clears < 1 {
		t.Fatalf("fixture is hollow: %d focus.set, %d focus.cleared in the corpus", sets, clears)
	}

	journals := map[string][]events.Event{"corpus": corpusRecs}
	for name, j := range focusCaseJournals(t) {
		journals[name] = j.records()
	}
	now := base.Add(time.Hour)
	for name, recs := range journals {
		sawFocus, sawNone := false, false
		for i := range recs {
			prefix := recs[:i+1]
			epic, _, ok := current(FoldFocus(prefix, now))
			if !ok {
				epic = ""
			}
			want := ""
			if fs := model.Replay(config.SchedulerRunID, prefix).Focuses; len(fs) > 0 {
				want = fs[0].Epic
			}
			if epic != want {
				t.Fatalf("%s prefix %d (%s): FoldFocus epic %q, board fold %q", name, i+1, recs[i].Event, epic, want)
			}
			if want != "" {
				sawFocus = true
			} else {
				sawNone = true
			}
		}
		if name == "corpus" && (!sawFocus || !sawNone) {
			t.Fatalf("corpus never both had and lacked a focus (focus=%v none=%v)", sawFocus, sawNone)
		}
	}
}

const focusTestTraceHexB = "0123456789abcdef0123456789abcdef"

func focusAddData(epic, traceHex string) map[string]any {
	d := map[string]any{"epic": epic, events.FocusSetModeKey: events.FocusSetModeAdd}
	if traceHex != "" {
		d["trace_id"] = traceHex
	}
	return d
}

func focusOutcomeOf(t *testing.T, em Emission) string {
	t.Helper()
	return focusAttrMap(t, em.Spans[0].Attrs)["lotan.focus.outcome"]
}

func TestFoldFocusLegacyReplaceStillClosesAsReplaced(t *testing.T) {
	check := func(t *testing.T, j *testJournal, a, b int64) {
		t.Helper()
		st := FoldFocus(j.records(), j.at(b))
		ems := st.ClosedAt(b)
		if len(ems) != 1 {
			t.Fatalf("ClosedAt = %d emissions, want 1", len(ems))
		}
		if ems[0].Spans[0].Name != "focus tevel-a" || focusOutcomeOf(t, ems[0]) != "replaced" ||
			ems[0].TraceID.String() != testFocusTraceHex || ems[0].Watermark != b {
			t.Fatalf("emission = %+v", ems[0])
		}
		open := st.Open()
		if len(open) != 1 || open[0].Epic != "tevel-b" || !open[0].Since.Equal(j.at(b)) {
			t.Fatalf("Open = %+v", open)
		}
		if len(st.ClosedAt(a)) != 0 {
			t.Fatal("first set closed something")
		}
	}
	t.Run("legacy", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		a := j.add(events.FocusSet, focusSetData("tevel-a"))
		b := j.add(events.FocusSet, focusSetData("tevel-b"))
		check(t, j, a, b)
	})
	t.Run("add then modeless", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		a := j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
		b := j.add(events.FocusSet, focusSetData("tevel-b"))
		check(t, j, a, b)
	})
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Focus span for an epic drain (R2)
func TestFoldFocusTwoDrainsCloseIndependently(t *testing.T) {
	t.Run("named then bare clear", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		a := j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
		b := j.add(events.FocusSet, focusAddData("tevel-b", focusTestTraceHexB))
		st := FoldFocus(j.records(), j.at(b))
		if len(st.ClosedAt(a))+len(st.ClosedAt(b)) != 0 {
			t.Fatal("add closed something")
		}
		open := st.Open()
		if len(open) != 2 || open[0].Epic != "tevel-a" || open[1].Epic != "tevel-b" ||
			!open[0].Since.Equal(j.at(a)) || !open[1].Since.Equal(j.at(b)) ||
			open[0].TraceID.String() != testFocusTraceHex || open[1].TraceID.String() != focusTestTraceHexB {
			t.Fatalf("Open = %+v", open)
		}
		dup := j.add(events.FocusSet, focusAddData("tevel-a", focusTestTraceHexB))
		unk := j.add(events.FocusCleared, map[string]any{"epic": "tevel-zzz", "kind": "cleared"})
		st = FoldFocus(j.records(), j.at(unk))
		if len(st.ClosedAt(dup))+len(st.ClosedAt(unk)) != 0 || len(st.Open()) != 2 ||
			st.Open()[0].TraceID.String() != testFocusTraceHex {
			t.Fatalf("dup/unknown changed state: %+v", st.Open())
		}
		na := j.add(events.FocusCleared, map[string]any{"epic": "tevel-a", "kind": "cleared"})
		st = FoldFocus(j.records(), j.at(na))
		ems := st.ClosedAt(na)
		if len(ems) != 1 || ems[0].Spans[0].Name != "focus tevel-a" || ems[0].TraceID.String() != testFocusTraceHex {
			t.Fatalf("named clear = %+v", ems)
		}
		if o := st.Open(); len(o) != 1 || o[0].Epic != "tevel-b" {
			t.Fatalf("Open = %+v", o)
		}
		bare := j.add(events.FocusCleared, map[string]any{"kind": "cleared"})
		st = FoldFocus(j.records(), j.at(bare))
		ems = st.ClosedAt(bare)
		if len(ems) != 1 || ems[0].Spans[0].Name != "focus tevel-b" || ems[0].TraceID.String() != focusTestTraceHexB {
			t.Fatalf("bare clear = %+v", ems)
		}
		if st.Open() != nil {
			t.Fatalf("Open = %+v, want nil", st.Open())
		}
	})
	t.Run("bare clear closes every traced drain", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
		j.add(events.FocusSet, focusAddData("tevel-b", focusTestTraceHexB))
		j.add(events.FocusSet, focusAddData("tevel-c", ""))
		bare := j.add(events.FocusCleared, map[string]any{"kind": "drained"})
		st := FoldFocus(j.records(), j.at(bare))
		pre := FoldFocus(j.records()[:3], j.at(bare)).Open()
		if len(pre) != 3 || pre[0].Epic != "tevel-a" || pre[1].Epic != "tevel-b" || pre[2].Epic != "tevel-c" ||
			pre[2].TraceID.IsValid() || pre[2].TraceID != (trace.TraceID{}) {
			t.Fatalf("Open before the clear = %+v", pre)
		}
		ems := st.ClosedAt(bare)
		if len(ems) != 2 {
			t.Fatalf("emissions = %d, want 2", len(ems))
		}
		if ems[0].TraceID.String() != testFocusTraceHex || ems[1].TraceID.String() != focusTestTraceHexB {
			t.Fatalf("trace ids = %v %v", ems[0].TraceID, ems[1].TraceID)
		}
		for _, em := range ems {
			if focusOutcomeOf(t, em) != "drained" {
				t.Fatalf("outcome = %q", focusOutcomeOf(t, em))
			}
		}
	})
}

const focusTestTraceHexC = "fedcba9876543210fedcba9876543210"

func TestFoldFocusModelessSetClosesEveryOpenDrain(t *testing.T) {
	j := newTestJournal(t, config.SchedulerRunID)
	j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
	j.add(events.FocusSet, focusAddData("tevel-b", focusTestTraceHexB))
	j.add(events.FocusSet, focusAddData("tevel-c", focusTestTraceHexC))
	d := j.add(events.FocusSet, focusSetData("tevel-d"))
	st := FoldFocus(j.records(), j.at(d))
	ems := st.ClosedAt(d)
	if len(ems) != 3 {
		t.Fatalf("emissions = %d, want 3", len(ems))
	}
	wantNames := []string{"focus tevel-a", "focus tevel-b", "focus tevel-c"}
	wantTraces := []string{testFocusTraceHex, focusTestTraceHexB, focusTestTraceHexC}
	for i, em := range ems {
		if em.Spans[0].Name != wantNames[i] || em.TraceID.String() != wantTraces[i] || focusOutcomeOf(t, em) != "replaced" {
			t.Fatalf("emission %d = %q %v %q", i, em.Spans[0].Name, em.TraceID, focusOutcomeOf(t, em))
		}
	}
	if o := st.Open(); len(o) != 1 || o[0].Epic != "tevel-d" {
		t.Fatalf("Open = %+v", o)
	}
}

func TestFoldFocusUnrecognisedModeReplaces(t *testing.T) {
	for _, mode := range []any{"replace", "ADD", "", 7} {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
		j.add(events.FocusSet, focusAddData("tevel-b", focusTestTraceHexB))
		d := map[string]any{"epic": "tevel-c", events.FocusSetModeKey: mode, "trace_id": focusTestTraceHexC}
		c := j.add(events.FocusSet, d)
		st := FoldFocus(j.records(), j.at(c))
		ems := st.ClosedAt(c)
		if len(ems) != 2 || focusOutcomeOf(t, ems[0]) != "replaced" || focusOutcomeOf(t, ems[1]) != "replaced" {
			t.Fatalf("mode %v: emissions = %+v", mode, ems)
		}
		if o := st.Open(); len(o) != 1 || o[0].Epic != "tevel-c" {
			t.Fatalf("mode %v: Open = %+v", mode, o)
		}
	}
}

func TestFoldFocusClosedAtReturnsACopy(t *testing.T) {
	j := newTestJournal(t, config.SchedulerRunID)
	j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
	j.add(events.FocusSet, focusAddData("tevel-b", focusTestTraceHexB))
	bare := j.add(events.FocusCleared, map[string]any{"kind": "cleared"})
	st := FoldFocus(j.records(), j.at(bare))
	first := st.ClosedAt(bare)
	first[0] = Emission{}
	first = first[:1]
	if len(first) != 1 {
		t.Fatal("caller slice was not shortened")
	}
	again := st.ClosedAt(bare)
	if len(again) != 2 || again[0].Spans[0].Name != "focus tevel-a" || again[1].Spans[0].Name != "focus tevel-b" {
		t.Fatalf("ClosedAt changed after caller mutation: %+v", again)
	}
}

func TestFoldFocusNamedClearKeepsOpenOrder(t *testing.T) {
	j := newTestJournal(t, config.SchedulerRunID)
	j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
	j.add(events.FocusSet, focusAddData("tevel-b", focusTestTraceHexB))
	j.add(events.FocusSet, focusAddData("tevel-c", focusTestTraceHexC))
	clr := j.add(events.FocusCleared, map[string]any{"epic": "tevel-b", "kind": "cleared"})
	o := FoldFocus(j.records(), j.at(clr)).Open()
	if len(o) != 2 || o[0].Epic != "tevel-a" || o[1].Epic != "tevel-c" {
		t.Fatalf("Open = %+v", o)
	}
}

func TestFoldFocusFirstOpenDrain(t *testing.T) {
	j := newTestJournal(t, config.SchedulerRunID)
	a := j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
	b := j.add(events.FocusSet, focusAddData("tevel-b", focusTestTraceHexB))
	epic, since, ok := current(FoldFocus(j.records(), j.at(b)))
	if !ok || epic != "tevel-a" || !since.Equal(j.at(a)) {
		t.Fatalf("first open = %q %v %v, want tevel-a", epic, since, ok)
	}
	clr := j.add(events.FocusCleared, map[string]any{"epic": "tevel-a", "kind": "cleared"})
	epic, since, ok = current(FoldFocus(j.records(), j.at(clr)))
	if !ok || epic != "tevel-b" || !since.Equal(j.at(b)) {
		t.Fatalf("first open after clearing a = %q %v %v, want tevel-b", epic, since, ok)
	}
}

// TestFoldFocusUpdateNeverOpensADrain pins focus.set{mode:add, update:true}
// to the model fold: an update re-ceilings an open drain and never creates
// one, so on an epic with no open drain it is a no-op here too. Only a real
// JSON bool true is an update; a string "true" is a plain add, as in the
// model fold.
func TestFoldFocusUpdateNeverOpensADrain(t *testing.T) {
	update := func(epic string, v any) map[string]any {
		d := focusAddData(epic, testFocusTraceHex)
		d[events.FocusSetUpdateKey] = v
		return d
	}
	boardEpics := func(recs []events.Event) []string {
		var out []string
		for _, f := range model.Replay(config.SchedulerRunID, recs).Focuses {
			out = append(out, f.Epic)
		}
		return out
	}
	openEpics := func(st FocusState) []string {
		var out []string
		for _, o := range st.Open() {
			out = append(out, o.Epic)
		}
		return out
	}
	t.Run("no drain", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		u := j.add(events.FocusSet, update("tevel-a", true))
		st := FoldFocus(j.records(), j.at(u))
		if got := openEpics(st); len(got) != 0 {
			t.Fatalf("Open = %v, want none", got)
		}
		if got := boardEpics(j.records()); len(got) != 0 {
			t.Fatalf("board fold opened %v", got)
		}
	})
	t.Run("drain retired before the update", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
		j.add(events.FocusCleared, map[string]any{"epic": "tevel-a", "kind": "drained"})
		u := j.add(events.FocusSet, update("tevel-a", true))
		st := FoldFocus(j.records(), j.at(u))
		if got := openEpics(st); len(got) != 0 {
			t.Fatalf("Open = %v, want none", got)
		}
		if got := boardEpics(j.records()); len(got) != 0 {
			t.Fatalf("board fold opened %v", got)
		}
	})
	t.Run("open drain keeps its span", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		a := j.add(events.FocusSet, focusAddData("tevel-a", testFocusTraceHex))
		u := j.add(events.FocusSet, update("tevel-a", true))
		st := FoldFocus(j.records(), j.at(u))
		open := st.Open()
		if len(open) != 1 || open[0].Epic != "tevel-a" || !open[0].Since.Equal(j.at(a)) {
			t.Fatalf("Open = %+v", open)
		}
		if len(st.ClosedAt(u)) != 0 {
			t.Fatal("update closed something")
		}
	})
	t.Run("non-bool update is a plain add", func(t *testing.T) {
		j := newTestJournal(t, config.SchedulerRunID)
		u := j.add(events.FocusSet, update("tevel-a", "true"))
		st := FoldFocus(j.records(), j.at(u))
		if got, want := openEpics(st), boardEpics(j.records()); len(got) != 1 || got[0] != "tevel-a" || len(want) != 1 || want[0] != "tevel-a" {
			t.Fatalf("Open = %v, board = %v, want [tevel-a] for both", got, want)
		}
	})
}
