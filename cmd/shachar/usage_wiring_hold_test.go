package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/throttle"
)

// ledgerEvents is the number of ev records in the ledger at path (0 when it
// does not exist).
func ledgerEvents(t *testing.T, path, ev string) int {
	t.Helper()
	return len(ledgerRecords(t, path, ev))
}

// ledgerRecords is every ev record in the ledger at path, in order.
func ledgerRecords(t *testing.T, path, ev string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("ledger line is not JSON: %q: %v", line, err)
		}
		if rec["event"] == ev {
			out = append(out, rec)
		}
	}
	return out
}

// seedLevel journals the level pct reaches, bound to resetAt, as decided at
// the pinned instant at, and returns the folded state.
func seedLevel(t *testing.T, path string, pct float64, resetAt, at time.Time) throttle.State {
	t.Helper()
	ledger := throttle.NewLedger(path, nil)
	_, _, recs := throttle.Advance(throttle.State{Detected: true}, throttle.Observation{
		Known: true, Detected: true, Pct: pct, ResetAt: resetAt, At: at}, 4, at)
	if err := ledger.Append(recs...); err != nil {
		t.Fatal(err)
	}
	st, err := ledger.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Level != throttle.LevelOf(pct) || !st.ResetAt.Equal(resetAt) {
		t.Fatalf("fixture: seeded level %v reset %v, want %v until %v", st.Level, st.ResetAt, throttle.LevelOf(pct), resetAt)
	}
	return st
}

// advanceAt reads the snapshot at the pinned instant at, then advances the
// wiring's controller once.
func advanceAt(t *testing.T, f *readerFixture, at time.Time) throttle.Decision {
	t.Helper()
	f.readAt(at)
	dec, err := f.w.controller.Advance(4)
	if err != nil {
		t.Fatal(err)
	}
	return dec
}

// A held 90% level with no fresh account and the lowest stale reading in the
// 75% band stays at 90% until its reset.
func TestWiringStaleReadingHoldsTheLevel(t *testing.T) {
	t0 := unitT0
	reset := t0.Add(3 * time.Hour)
	f := newReaderFixture(t, 900, t0, acctBase, acct2)
	seedLevel(t, f.cfg.UsageJournalPath(), 92, reset, t0)
	old := t0.Add(-time.Hour) // a five-hour reset at t0+4h is within its window
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: old, five: win(77, t0.Add(4*time.Hour))},
		acct2:    {fetchedAt: old, seven: win(90, t0.Add(72*time.Hour))},
	})
	for _, at := range []time.Time{t0, t0.Add(time.Hour), reset.Add(-time.Minute)} {
		if dec := advanceAt(t, f, at); dec.Level != throttle.Level90 || !dec.Detected {
			t.Fatalf("at %v: level %v detected %v, want 90%% held", at, dec.Level, dec.Detected)
		}
	}
	if n := ledgerEvents(t, f.cfg.UsageJournalPath(), throttle.EvUndetected); n != 0 {
		t.Fatalf("usage.undetected records = %d, want none while a stale reading exists", n)
	}
	// Positive control: past the recorded reset the level becomes the stale minimum's.
	if dec := advanceAt(t, f, reset.Add(time.Minute)); dec.Level != throttle.Level75 {
		t.Fatalf("past the reset: level %v, want 75%% (the stale minimum's)", dec.Level)
	}
}

// A stale reading below the level, or a fresh one above it, never lowers the
// level before its reset; only a fresh reading at or below it does.
func TestWiringStaleReadingNeverLowersTheLevel(t *testing.T) {
	t0 := unitT0
	reset := t0.Add(5 * time.Hour)
	f := newReaderFixture(t, 900, t0, acctBase, acct2)
	seedLevel(t, f.cfg.UsageJournalPath(), 85, reset, t0)
	old := t0.Add(-time.Hour)
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: old, five: win(10, t0.Add(4*time.Hour))},
		acct2:    {fetchedAt: old, five: win(20, t0.Add(4*time.Hour))},
	})
	if dec := advanceAt(t, f, t0); dec.Level != throttle.Level80 {
		t.Fatalf("stale 10%%: level %v, want 80%% held", dec.Level)
	}
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: t0.Add(time.Hour), five: win(96, t0.Add(4*time.Hour))},
		acct2:    {fetchedAt: old, five: win(20, t0.Add(4*time.Hour))},
	})
	if dec := advanceAt(t, f, t0.Add(time.Hour)); dec.Level != throttle.Level80 || dec.Halted {
		t.Fatalf("fresh 96%% above the level, stale 20%%: level %v halted %v, want 80%% held", dec.Level, dec.Halted)
	}
	// Positive control: a fresh reading below the level lowers it at once.
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: t0.Add(2 * time.Hour), five: win(30, t0.Add(4*time.Hour))},
	})
	if dec := advanceAt(t, f, t0.Add(2*time.Hour)); dec.Level != throttle.LevelFull {
		t.Fatalf("fresh 30%%: level %v, want none", dec.Level)
	}
}

// AT-clock: the controller decides the passed-reset lapse with the wiring's
// clock (w.now), not the wall clock.
func TestControllerUsesWiringClock(t *testing.T) {
	nov5 := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	nov9 := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	nov10 := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	f := newReaderFixture(t, 900, nov5)
	path := f.cfg.UsageJournalPath()
	seedLevel(t, path, 85, nov9, nov5)
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: nov5.Add(-time.Hour), seven: win(50, time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC))},
	})
	levels := ledgerEvents(t, path, throttle.EvLevel)
	if dec := advanceAt(t, f, nov5); dec.Level != throttle.Level80 {
		t.Fatalf("2026-11-05: level %v, want 80%% held", dec.Level)
	}
	if n := ledgerEvents(t, path, throttle.EvLevel); n != levels {
		t.Fatalf("2026-11-05: level records %d -> %d, want none", levels, n)
	}
	if dec := advanceAt(t, f, nov10); dec.Level != throttle.LevelOf(50) {
		t.Fatalf("2026-11-10: level %v, want released to %v", dec.Level, throttle.LevelOf(50))
	}
}
