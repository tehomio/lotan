package throttle

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// TestAdvancePooledIncident20261105 replays 2026-11-05: account-2 (84%, resets
// in 5h) is the pool's minimum while the base account's stale 100% reading is
// not; the pool must hold 80% to account-2's reset and never journal
// usage.undetected, then release.
func TestAdvancePooledIncident20261105(t *testing.T) {
	start := time.Date(2026, 11, 5, 6, 0, 0, 0, time.UTC)
	acct2Reset := start.Add(5 * time.Hour)
	var log []events.Event
	var st State
	mirror := func(now time.Time, recs []Record) {
		for _, r := range recs {
			log = append(log, events.Event{Run: "_usage", Actor: events.ActorScheduler, Event: r.Event,
				Data: r.Data, TS: events.FormatTS(now), Seq: int64(len(log) + 1)})
		}
	}
	step := func(now time.Time, obs PooledObservation) (Decision, []Record) {
		next, dec, recs := AdvancePooled(st, obs, 6, now)
		st = next
		mirror(now, recs)
		return dec, recs
	}

	dec, recs := step(start, PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 84, FreshReset: acct2Reset,
		AnyPct: 84, AnyReset: acct2Reset, At: start})
	if st.Level != Level80 || dec.Cap != 3 {
		t.Fatalf("tick1 %+v %+v", st, dec)
	}
	var sawLevel bool
	for _, r := range recs {
		if r.Event == EvLevel {
			sawLevel = true
			wantData(t, r, map[string]any{"reset_at": events.FormatTS(acct2Reset)})
		}
	}
	if !sawLevel {
		t.Fatal("no throttle.level on tick 1")
	}

	last := len(log)
	for now := start.Add(5 * time.Minute); now.Before(acct2Reset); now = now.Add(5 * time.Minute) {
		dec, recs := step(now, PooledObservation{Known: true, Detected: true, AnyPct: 84, AnyReset: acct2Reset, At: start})
		if st.Level != Level80 || dec.Cap != 3 || !dec.Detected {
			t.Fatalf("%v: %+v %+v", now, st, dec)
		}
		for _, r := range recs {
			if r.Event == EvUndetected || r.Event == EvLevel {
				t.Fatalf("%v: unexpected %s", now, r.Event)
			}
		}
		last = len(log)
	}
	if got := Fold(log[:last]); got.Level != Level80 {
		t.Fatalf("pre-reset fold %v", got.Level)
	}

	rel := acct2Reset.Add(time.Minute)
	_, recs = step(rel, PooledObservation{Known: true, Detected: true, AnyPct: 0, At: start})
	if st.Level != LevelFull {
		t.Fatalf("not released: %+v", st)
	}
	var released bool
	for _, r := range recs {
		if r.Event == EvLevel && r.Data["level"] == "none" {
			released = true
		}
	}
	if !released {
		t.Fatal("no release record")
	}
	for _, e := range log {
		if e.Event == EvUndetected {
			t.Fatal("usage.undetected journaled")
		}
	}
	if got := Fold(log); got.Level != LevelFull {
		t.Fatalf("full fold %v", got.Level)
	}
}
