package throttle

import (
	"encoding/json"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"reflect"
	"testing"
	"time"
)

func TestFoldHandoffEvents(t *testing.T) {
	ev := func(name string, d map[string]any) events.Event {
		return events.Event{Event: name, Data: d, TS: events.FormatTS(t0)}
	}
	req := func(run, bead string) events.Event {
		return ev(EvHandoffRequested, map[string]any{"run": run, "bead": bead, "domain": "d", "at": events.FormatTS(t0)})
	}
	log := []events.Event{
		req("r1", "b1"), req("r2", "b2"), req("r1", "b1"), // dup r1 ignored
		ev("nonsense.event", map[string]any{"run": "r1"}), // unknown ignored
		ev(EvSampled, map[string]any{"pct": 99}),          // informational
		ev(EvHandoffForced, map[string]any{"run": "r1", "bead": "b1", "resumable": true}),
		ev(EvHandoffForced, map[string]any{"run": "r2", "bead": "b2", "resumable": false}),
	}
	if pre := Fold(log[:3]); len(pre.Pending) != 2 || pre.Pending[0].RunID != "r1" || pre.Pending[1].RunID != "r2" {
		t.Fatalf("dedupe: pending %+v", pre.Pending)
	}
	st := Fold(log)
	if len(st.Pending) != 0 || !reflect.DeepEqual(st.ResumeFirst, []string{"b1"}) || st.Level != LevelFull {
		t.Fatalf("%+v", st)
	}
	log = append(log, req("r3", "b3"), req("r4", "b4"),
		ev(EvHandoffForced, map[string]any{"run": "r4", "bead": "b1", "resumable": true}), // dedupe b1
		ev(EvHandoffDropped, map[string]any{"run": "r3"}))
	st = Fold(log)
	if len(st.Pending) != 0 || !reflect.DeepEqual(st.ResumeFirst, []string{"b1"}) {
		t.Fatalf("dedupe/drop: %+v", st)
	}
	log = append(log, req("r5", "b5"))
	st = Fold(log)
	if len(st.Pending) != 1 || st.Pending[0].RunID != "r5" || st.Pending[0].Domain != "d" ||
		!st.Pending[0].RequestedAt.Equal(t0) {
		t.Fatalf("pending: %+v", st.Pending)
	}
	log = append(log, ev(EvHandoffResumed, map[string]any{"bead": "b1"}))
	if st = Fold(log); len(st.ResumeFirst) != 0 {
		t.Fatalf("resumed: %+v", st.ResumeFirst)
	}
}

func TestFoldRequestedAtFallbackToEventTS(t *testing.T) {
	ts := t0.Add(7 * time.Minute)
	e := events.Event{Event: EvHandoffRequested, TS: events.FormatTS(ts),
		Data: map[string]any{"run": "r1", "bead": "b1", "at": "garbage"}}
	e2 := events.Event{Event: EvHandoffRequested, TS: events.FormatTS(ts),
		Data: map[string]any{"run": "r2", "bead": "b2"}}
	st := Fold([]events.Event{e, e2})
	if len(st.Pending) != 2 || !st.Pending[0].RequestedAt.Equal(ts) || !st.Pending[1].RequestedAt.Equal(ts) {
		t.Fatalf("%+v", st.Pending)
	}
}

func TestAdvanceCarriesPendingAndResumeFirst(t *testing.T) {
	prev := State{Detected: true, Level: Level75, Pending: carriedPending(), ResumeFirst: []string{"bX"}}
	obs := map[string]Observation{
		"unknown":    {},
		"undetected": undetected,
		"detected":   detected(85, time.Time{}),
		"downward":   detected(10, time.Time{}),
	}
	for name, o := range obs {
		next, dec, _ := Advance(prev, o, 6, t0)
		assertCarried(t, name, next.Pending, next.ResumeFirst)
		assertCarried(t, name, dec.Pending, dec.ResumeFirst)
		// Writing through either copy must reach neither prev nor the other.
		mutateHandoffs(next.Pending, next.ResumeFirst)
		assertCarried(t, name+" after mutating next: prev", prev.Pending, prev.ResumeFirst)
		assertCarried(t, name+" after mutating next: dec", dec.Pending, dec.ResumeFirst)
		restoreHandoffs(next.Pending, next.ResumeFirst)
		mutateHandoffs(dec.Pending, dec.ResumeFirst)
		assertCarried(t, name+" after mutating dec: prev", prev.Pending, prev.ResumeFirst)
		assertCarried(t, name+" after mutating dec: next", next.Pending, next.ResumeFirst)
	}
}

// carriedPending builds the fixture's pending list afresh, so an aliasing
// defect cannot corrupt the expected value along with the actual one.
func carriedPending() []PendingHandoff {
	return []PendingHandoff{{RunID: "r1", BeadID: "b1", Domain: "d", RequestedAt: t0}}
}

// assertCarried checks one copy of the pending handoffs and resume-first list
// against the fixture's.
func assertCarried(t *testing.T, label string, gotPending []PendingHandoff, gotResume []string) {
	t.Helper()
	if !reflect.DeepEqual(gotPending, carriedPending()) || !reflect.DeepEqual(gotResume, []string{"bX"}) {
		t.Fatalf("%s: pending %+v resumeFirst %v", label, gotPending, gotResume)
	}
}

func mutateHandoffs(p []PendingHandoff, r []string) { p[0].RunID, r[0] = "mut", "mut" }

func restoreHandoffs(p []PendingHandoff, r []string) { p[0].RunID, r[0] = "r1", "bX" }

func TestFoldHardenedClearsHardeningAndToleratesMissingKeys(t *testing.T) {
	var log []events.Event
	s := newSim(t, 6)
	s.step(detected(85, time.Time{}))
	log = append(log, s.log...)
	if st := Fold(log); !st.Hardening {
		t.Fatalf("fixture: hardening not folded: %+v", st)
	}
	log = append(log, events.Event{Event: EvHardened, Data: map[string]any{"force_cap": 4}, TS: events.FormatTS(t0)})
	if st := Fold(log); st.Hardening || st.Level != Level80 {
		t.Fatalf("%+v", st)
	}
	// empty data everywhere: no panic, no change of meaning
	st := Fold([]events.Event{{Event: EvLevel}, {Event: EvHalted}, {Event: EvHandoffRequested}, {Event: EvHandoffForced}})
	if !st.Halted {
		t.Fatalf("halted event with no data must still halt: %+v", st)
	}
}

func TestFoldHandlesJSONNumberPct(t *testing.T) {
	e := events.Event{Event: EvLevel, Data: map[string]any{"level": "80%", "pct": jn("82.5"), "force_cap": jn("4")}}
	st := Fold([]events.Event{e})
	if st.Pct != 82.5 || !st.Hardening {
		t.Fatalf("%+v", st)
	}
}

// A level record written before the hardening flag existed carries only a
// force_cap count; its presence still reads as an outstanding hardening, and
// an explicit flag wins over the count.
func TestFoldHardeningFlagAndLegacyForceCap(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
		want bool
	}{
		{"legacy count", map[string]any{"level": "80%", "force_cap": 4}, true},
		{"legacy null", map[string]any{"level": "75%", "force_cap": nil}, false},
		{"flag true", map[string]any{"level": "80%", "hardening": true, "force_cap": 4}, true},
		{"flag false", map[string]any{"level": "none", "hardening": false, "force_cap": nil}, false},
		{"flag false wins over a count", map[string]any{"level": "80%", "hardening": false, "force_cap": 4}, false},
	}
	for _, c := range cases {
		if got := Fold([]events.Event{{Event: EvLevel, Data: c.data}}).Hardening; got != c.want {
			t.Errorf("%s: Hardening = %v, want %v", c.name, got, c.want)
		}
	}
}

func jn(s string) json.Number { return json.Number(s) }

// A resumable that is not a real JSON bool (here the string "yes") does not
// enter ResumeFirst; a real true does.
func TestFoldHandoffForcedResumableMustBeBool(t *testing.T) {
	forced := func(resumable any) []string {
		return Fold([]events.Event{{
			Event: EvHandoffForced, TS: events.FormatTS(t0),
			Data: map[string]any{"run": "r1", "bead": "b1", "resumable": resumable},
		}}).ResumeFirst
	}
	if got := forced("yes"); len(got) != 0 {
		t.Fatalf(`resumable "yes": ResumeFirst = %v, want empty`, got)
	}
	if got := forced(true); !reflect.DeepEqual(got, []string{"b1"}) {
		t.Fatalf("resumable true: ResumeFirst = %v, want [b1]", got)
	}
}

// A resume-first drop retires the bead's ResumeFirst entry and nothing else;
// an ordinary drop for a later run of the same bead leaves the owed resume
// alone. The record is what Ledger.ResumeDropped writes, read back off disk.
func TestFoldResumeDropped(t *testing.T) {
	led := NewLedger(t.TempDir()+"/journal.jsonl", func() time.Time { return t0 })
	if err := led.Forced("r1", "b1", t0, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := led.Forced("r2", "b2", t0, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := led.Requested(HandoffRequest{RunID: "r3", BeadID: "b2", Domain: "d", At: t0}); err != nil {
		t.Fatal(err)
	}
	if err := led.Dropped("r3", "b2", "run no longer active"); err != nil {
		t.Fatal(err)
	}
	st, err := led.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Pending) != 0 || !reflect.DeepEqual(st.ResumeFirst, []string{"b1", "b2"}) {
		t.Fatalf("an ordinary drop touched ResumeFirst: %+v", st)
	}
	if err := led.ResumeDropped("b1", "bead closed"); err != nil {
		t.Fatal(err)
	}
	if st, err = led.Load(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(st.ResumeFirst, []string{"b2"}) {
		t.Fatalf("ResumeFirst = %v, want [b2]", st.ResumeFirst)
	}
}

func levelEv(d map[string]any) events.Event {
	return events.Event{Event: EvLevel, Data: d, TS: events.FormatTS(t0)}
}

// A throttled level recorded without a usable reset folds to an unbounded
// hold: the earlier record's reset is not kept.
func TestFoldThrottledLevelWithoutUsableResetClearsReset(t *testing.T) {
	reset := t0.Add(time.Hour)
	with := levelEv(map[string]any{"level": Level80.String(), "pct": 82.0, "reset_at": events.FormatTS(reset)})
	if got := Fold([]events.Event{with}); !got.ResetAt.Equal(reset) {
		t.Fatalf("fixture: ResetAt %v, want %v", got.ResetAt, reset)
	}
	for name, d := range map[string]map[string]any{
		"missing": {"level": Level80.String(), "pct": 83.0},
		"garbage": {"level": Level80.String(), "pct": 83.0, "reset_at": "not a time"},
	} {
		got := Fold([]events.Event{with, levelEv(d)})
		if got.Level != Level80 || !got.ResetAt.IsZero() {
			t.Errorf("%s: Level=%v ResetAt=%v, want 80 with zero reset", name, got.Level, got.ResetAt)
		}
	}
}

// An unknown level spelling leaves both the level and the reset as they were.
func TestFoldUnknownLevelLeavesLevelAndReset(t *testing.T) {
	reset := t0.Add(time.Hour)
	base := Fold([]events.Event{levelEv(map[string]any{"level": Level80.String(), "pct": 82.0, "reset_at": events.FormatTS(reset)})})
	got := Fold([]events.Event{
		levelEv(map[string]any{"level": Level80.String(), "pct": 82.0, "reset_at": events.FormatTS(reset)}),
		levelEv(map[string]any{"level": "bogus", "pct": 50.0}),
	})
	if got.Level != base.Level || !got.ResetAt.Equal(reset) {
		t.Fatalf("Level=%v ResetAt=%v, want %v %v", got.Level, got.ResetAt, base.Level, reset)
	}
}

// Ledgers written before the rise-hold and probe-deferral records were retired
// still hold them; the fold ignores them and the state decides from the sample.
func TestFoldToleratesLegacyRecords(t *testing.T) {
	ev := func(name string, d map[string]any) events.Event {
		return events.Event{Event: name, Data: d, TS: events.FormatTS(t0)}
	}
	reset := t0.Add(2 * time.Hour)
	base := []events.Event{
		ev(EvDetected, map[string]any{"pct": 82.0, "level": "80%"}),
		levelEv(map[string]any{"level": Level80.String(), "pct": 82.0, "hardening": true,
			"reset_at": events.FormatTS(reset)}),
	}
	legacy := []events.Event{
		ev("usage.rise_held", map[string]any{"level_holds": Level80.String(), "would_be": Level90.String(),
			"pct": 92.0, "reason": "pooled account unreadable", "hold_until": events.FormatTS(reset)}),
		ev("usage.probe_deferred", map[string]any{"not_before": events.FormatTS(t0.Add(time.Hour)),
			"retry_after_seconds": 3600.0, "failures": 2}),
		ev("usage.probe_deferred", map[string]any{"not_before": events.FormatTS(t0.Add(time.Hour)),
			"retry_after_seconds": 3600.0, "failures": 1, "account": "acct"}),
		ev("usage.rise_released", map[string]any{"reason": "pooled accounts readable"}),
	}
	withLegacy := append(append([]events.Event{}, base[:1]...), legacy[:2]...)
	withLegacy = append(withLegacy, base[1])
	withLegacy = append(withLegacy, legacy[2:]...)

	want := Fold(base)
	if got := Fold(withLegacy); !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy records changed the fold:\n got %+v\nwant %+v", got, want)
	}

	path := ledgerPath(t.TempDir())
	for _, e := range withLegacy {
		if _, err := journal.Append(path, journal.Entry{Run: ledgerRun, Actor: events.ActorScheduler,
			Event: e.Event, Data: e.Data}, func() time.Time { return t0 }); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := NewLedger(path, nil).Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Level != Level80 || !loaded.Hardening || !loaded.ResetAt.Equal(reset) {
		t.Fatalf("loaded %+v", loaded)
	}

	obs := PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 92, FreshReset: reset, AnyPct: 92, AnyReset: reset, At: t0}
	_, dec, _ := AdvancePooled(want, obs, 6, t0)
	if dec.Level != Level90 {
		t.Fatalf("decision %+v: want level %v from the observation", dec, Level90)
	}
}
