package main

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/throttle"
)

// A halted fleet resumes at the first controller Advance after a read that
// sees a fresh reading below 75%; while the file still reads at the halt it
// stays halted. The snapshot is re-read every pass, so no re-timing of any
// poll is involved.
func TestWiringHaltedFleetResumesOnAFreshLowReading(t *testing.T) {
	now := events.Utcnow().Truncate(time.Millisecond)
	f := newReaderFixture(t, 900, now)
	path := f.cfg.UsageJournalPath()
	seedHaltedLedger(t, path) // halted until now+2h
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: now, five: win(97, now.Add(2*time.Hour))}})
	if dec := advanceAt(t, f, now); !dec.Halted || dec.Cap != 0 {
		t.Fatalf("fresh 97%%: halted %v cap %d, want still halted", dec.Halted, dec.Cap)
	}
	later := now.Add(10 * time.Minute)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: later, five: win(40, now.Add(2*time.Hour))}})
	dec := advanceAt(t, f, later)
	if dec.Halted || dec.Level != throttle.LevelFull || dec.Cap != 4 {
		t.Fatalf("fresh 40%%: halted %v level %v cap %d, want resumed at full width", dec.Halted, dec.Level, dec.Cap)
	}
	if n := ledgerEvents(t, path, throttle.EvResumed); n != 1 {
		t.Fatalf("usage.resumed records = %d, want 1", n)
	}
}
