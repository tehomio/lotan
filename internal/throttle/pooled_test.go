package throttle

import (
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
)

var pooledNow = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

// pooledPrev80 is an 80% state whose hold ends at reset.
func pooledPrev80(reset time.Time) State {
	return State{Level: Level80, Detected: true, ResetAt: reset, Pct: 82}
}

func pooledHalted(reset time.Time) State {
	return State{Level: LevelHalted, Halted: true, Detected: true, ResetAt: reset, Hardening: true}
}

type pooledRow struct {
	name       string
	prev       State
	obs        PooledObservation
	now        time.Time
	wantLevel  Level
	wantHalted bool
	wantReset  time.Time
	wantCap    int
	wantNames  []string
	// wantData is checked against the record at the same index.
	wantData []map[string]any
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Stale readings are lower bounds
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Fresh readings set the level and every reading caps a rise
func TestAdvancePooled(t *testing.T) {
	now := pooledNow
	future := now.Add(2 * time.Hour)
	afterReset := future.Add(time.Minute)
	rows := []pooledRow{
		{name: "a_fresh_halting_level_above_cur_uses_any_none", prev: State{}, now: now,
			obs:       PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 100, AnyPct: 35, At: now},
			wantLevel: LevelFull, wantCap: 6, wantNames: []string{EvDetected},
			wantData: []map[string]any{{"pct": 35.0}}},
		{name: "b_fresh_equals_any_escalates_with_any_reset", prev: State{}, now: now,
			obs: PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 84, FreshReset: now.Add(5 * time.Hour),
				AnyPct: 84, AnyReset: now.Add(5 * time.Hour), At: now},
			wantLevel: Level80, wantReset: now.Add(5 * time.Hour), wantCap: 3, wantNames: []string{EvDetected, EvLevel},
			wantData: []map[string]any{nil, {"reset_at": events.FormatTS(now.Add(5 * time.Hour)), "from": "none"}}},
		{name: "b2_fresh_reset_differs_any_reset_wins", prev: State{}, now: now,
			obs: PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 84, FreshReset: now.Add(6 * time.Hour),
				AnyPct: 84, AnyReset: now.Add(5 * time.Hour), At: now},
			wantLevel: Level80, wantReset: now.Add(5 * time.Hour), wantCap: 3, wantNames: []string{EvDetected, EvLevel},
			wantData: []map[string]any{nil, {"reset_at": events.FormatTS(now.Add(5 * time.Hour))}}},
		{name: "b1_same_level_extends_reset", prev: pooledPrev80(future), now: now,
			obs:       PooledObservation{Known: true, Detected: true, AnyPct: 84, AnyReset: now.Add(5 * time.Hour), At: now},
			wantLevel: Level80, wantReset: now.Add(5 * time.Hour), wantCap: 3, wantNames: []string{EvLevel},
			wantData: []map[string]any{{"level": "80%", "from": "80%", "reason": "reset_extended", "reset_at": events.FormatTS(now.Add(5 * time.Hour))}}},
		{name: "c_stale_same_level_same_reset_holds_quietly", prev: pooledPrev80(future), now: now,
			obs:       PooledObservation{Known: true, Detected: true, AnyPct: 84, AnyReset: future, At: now},
			wantLevel: Level80, wantReset: future, wantCap: 3, wantNames: []string{}},
		{name: "c2_stale_zero_after_recorded_reset_releases", prev: pooledPrev80(future), now: afterReset,
			obs:       PooledObservation{Known: true, Detected: true, AnyPct: 0, At: afterReset},
			wantLevel: LevelFull, wantCap: 6, wantNames: []string{EvLevel},
			wantData: []map[string]any{{"level": "none", "from": "80%"}}},
		{name: "a_fresh_equal_level_takes_fresh_reset", prev: pooledPrev80(future), now: now,
			obs: PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 84, FreshReset: now.Add(5 * time.Hour),
				AnyPct: 84, AnyReset: now.Add(3 * time.Hour), At: now},
			wantLevel: Level80, wantReset: now.Add(5 * time.Hour), wantCap: 3, wantNames: []string{EvLevel},
			wantData: []map[string]any{{"level": "80%", "from": "80%", "reason": "reset_extended", "reset_at": events.FormatTS(now.Add(5 * time.Hour))}}},
		{name: "c2_exact_reset_releases", prev: pooledPrev80(future), now: future,
			obs:       PooledObservation{Known: true, Detected: true, AnyPct: 0, At: future},
			wantLevel: LevelFull, wantCap: 6, wantNames: []string{EvLevel},
			wantData: []map[string]any{{"level": "none", "from": "80%"}}},
		{name: "c3_control_stale_zero_before_reset_holds", prev: pooledPrev80(future), now: now,
			obs:       PooledObservation{Known: true, Detected: true, AnyPct: 0, At: now},
			wantLevel: Level80, wantReset: future, wantCap: 3, wantNames: []string{}},
		{name: "d_fresh_above_cur_reset_future_holds", prev: pooledPrev80(future), now: now,
			obs:       PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 92, AnyPct: 50, At: now},
			wantLevel: Level80, wantReset: future, wantCap: 3, wantNames: []string{}},
		{name: "d2_hold_journals_first_detection", prev: State{Level: Level80, UndetectedRecorded: true, ResetAt: future, Pct: 82}, now: now,
			obs:       PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 92, AnyPct: 50, At: now},
			wantLevel: Level80, wantReset: future, wantCap: 3, wantNames: []string{EvDetected},
			wantData: []map[string]any{{"pct": 50.0, "level": "80%"}}},
		{name: "e_fresh_lower_sets_level_not_any", prev: pooledPrev80(future), now: now,
			obs:       PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 20, AnyPct: 10, At: now},
			wantLevel: LevelFull, wantCap: 6, wantNames: []string{EvLevel},
			wantData: []map[string]any{{"pct": 20.0, "level": "none"}}},
		{name: "h_halted_stale_below_holds_halt", prev: pooledHalted(future), now: now,
			obs:       PooledObservation{Known: true, Detected: true, AnyPct: 50, At: now},
			wantLevel: LevelHalted, wantHalted: true, wantReset: future, wantCap: 0, wantNames: []string{}},
		{name: "h2_halted_reset_passed_resumes", prev: pooledHalted(future), now: afterReset,
			obs:       PooledObservation{Known: true, Detected: true, AnyPct: 50, At: afterReset},
			wantLevel: LevelFull, wantCap: 6, wantNames: []string{EvResumed, EvLevel}},
		{name: "j_fresh_above_cur_reset_passed_releases", prev: pooledPrev80(future), now: afterReset,
			obs:       PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 90, AnyPct: 30, At: afterReset},
			wantLevel: LevelFull, wantCap: 6, wantNames: []string{EvLevel},
			wantData: []map[string]any{{"level": "none", "from": "80%"}}},
		{name: "k_fresh_below_cur_wins_over_lapse", prev: pooledPrev80(future), now: afterReset,
			obs: PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 78, FreshReset: afterReset.Add(time.Hour),
				AnyPct: 10, At: afterReset},
			wantLevel: Level75, wantReset: afterReset.Add(time.Hour), wantCap: 4, wantNames: []string{EvLevel},
			wantData: []map[string]any{{"level": "75%", "pct": 78.0}}},
		{name: "l_no_recorded_reset_holds", prev: pooledPrev80(time.Time{}), now: now.Add(48 * time.Hour),
			obs:       PooledObservation{Known: true, Detected: true, AnyPct: 10, At: now},
			wantLevel: Level80, wantCap: 3, wantNames: []string{}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			next, dec, recs := AdvancePooled(r.prev, r.obs, 6, r.now)
			if next.Level != r.wantLevel || next.Halted != r.wantHalted || !next.ResetAt.Equal(r.wantReset) {
				t.Fatalf("state level=%v halted=%v reset=%v; want %v %v %v", next.Level, next.Halted, next.ResetAt,
					r.wantLevel, r.wantHalted, r.wantReset)
			}
			if dec.Cap != r.wantCap {
				t.Fatalf("cap %d want %d", dec.Cap, r.wantCap)
			}
			wantNames(t, recs, r.wantNames...)
			for i, d := range r.wantData {
				if d != nil {
					wantData(t, recs[i], d)
				}
			}
		})
	}
}

func TestAdvancePooledHoldWritesOnlyDetectionFields(t *testing.T) {
	future := pooledNow.Add(2 * time.Hour)
	prev := State{Level: Level80, UndetectedRecorded: true, ResetAt: future, Pct: 82, Hardening: true}
	obs := PooledObservation{Known: true, Detected: true, AnyPct: 50, At: pooledNow.Add(-time.Hour)}
	next, _, recs := AdvancePooled(prev, obs, 6, pooledNow)
	want := prev
	want.Detected, want.UndetectedRecorded, want.Pct, want.SampleAt = true, false, 50, obs.At
	if !reflect.DeepEqual(next, want) {
		t.Fatalf("next %+v want %+v", next, want)
	}
	wantNames(t, recs, EvDetected)

	// d: reset future, detected already -> no records, Pct/SampleAt updated.
	prev = pooledPrev80(future)
	next, _, recs = AdvancePooled(prev, PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 92, AnyPct: 50, At: pooledNow}, 6, pooledNow)
	wantNames(t, recs)
	if next.Pct != 50 || !next.SampleAt.Equal(pooledNow) || !next.ResetAt.Equal(future) {
		t.Fatalf("hold state %+v", next)
	}
}

func TestAdvancePooledUndetectedMatchesAdvance(t *testing.T) {
	future := pooledNow.Add(2 * time.Hour)
	prevs := map[string]State{
		"zero":      {},
		"80_future": pooledPrev80(future),
		"80_passed": pooledPrev80(pooledNow.Add(-time.Hour)),
		"halted":    pooledHalted(future),
	}
	for name, prev := range prevs {
		t.Run("f_"+name, func(t *testing.T) {
			gs, gd, gr := AdvancePooled(prev, PooledObservation{Known: true, Detected: false, Fresh: true, FreshPct: 99, AnyPct: 99, At: pooledNow}, 6, pooledNow)
			ws, wd, wr := Advance(prev, Observation{Known: true, Detected: false, At: pooledNow}, 6, pooledNow)
			if !reflect.DeepEqual(gs, ws) || !reflect.DeepEqual(gd, wd) || !reflect.DeepEqual(gr, wr) {
				t.Fatalf("got %+v %+v %+v want %+v %+v %+v", gs, gd, gr, ws, wd, wr)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#No readable account keeps the fail-safe contract
func TestAdvancePooledUnknownKeepsState(t *testing.T) {
	prev := pooledPrev80(pooledNow.Add(time.Hour))
	prev.Pending = []PendingHandoff{{RunID: "r1", BeadID: "b1", Domain: "d", RequestedAt: pooledNow}}
	prev.ResumeFirst = []string{"b2"}
	next, dec, recs := AdvancePooled(prev, PooledObservation{Detected: true, Fresh: true, FreshPct: 99, AnyPct: 99, At: pooledNow}, 6, pooledNow)
	if len(recs) != 0 || !reflect.DeepEqual(next, prev) || len(dec.Transitions) != 0 {
		t.Fatalf("%+v %+v %v", next, dec, recs)
	}
}

func TestPooledController(t *testing.T) {
	path := ledgerPath(t.TempDir())
	clock := func() time.Time { return pooledNow }
	reset := pooledNow.Add(5 * time.Hour)
	obs := func() PooledObservation {
		return PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 84, FreshReset: reset,
			AnyPct: 84, AnyReset: reset, At: pooledNow}
	}
	var lines []string
	c := NewPooledController(NewLedger(path, clock), obs, clock, func(s string) { lines = append(lines, s) })
	dec, err := c.Advance(6)
	if err != nil || dec.Level != Level80 || dec.Cap != 3 {
		t.Fatalf("%+v %v", dec, err)
	}
	if len(lines) == 0 || !reflect.DeepEqual(lines, dec.Transitions) {
		t.Fatalf("lines %v transitions %v", lines, dec.Transitions)
	}
	st, err := NewLedger(path, clock).Load()
	if err != nil || st.Level != Level80 || !st.ResetAt.Equal(reset) {
		t.Fatalf("%+v %v", st, err)
	}
	before, _ := journal.Read(path)
	dec, err = c.Advance(6)
	after, _ := journal.Read(path)
	if err != nil || dec.Level != Level80 || len(after) != len(before) {
		t.Fatalf("%+v %v %d->%d", dec, err, len(before), len(after))
	}
	if c.Ledger() == nil {
		t.Fatal("nil ledger")
	}
	if s, err := c.State(); err != nil || s.Level != Level80 {
		t.Fatalf("%+v %v", s, err)
	}

	c2 := NewPooledController(NewLedger(ledgerPath(t.TempDir()), clock), obs, nil, nil)
	if _, err := c2.Advance(6); err != nil {
		t.Fatal(err)
	}
	if s, err := c2.State(); err != nil || s.Level != Level80 {
		t.Fatalf("%+v %v", s, err)
	}
}

func wantData(t *testing.T, r Record, kv map[string]any) {
	t.Helper()
	for k, v := range kv {
		if !reflect.DeepEqual(r.Data[k], v) {
			t.Fatalf("%s data[%q] = %#v want %#v (%v)", r.Event, k, r.Data[k], v, r.Data)
		}
	}
}
