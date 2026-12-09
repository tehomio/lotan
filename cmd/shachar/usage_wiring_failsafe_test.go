package main

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/throttle"
)

// These tests pin the fail-safe contract on the snapshot reader: losing
// fresh readings must fail SAFE — the last detected level holds — instead of
// widening the fleet to full. Usage goes undetected only when EVERY account is
// absent (no reading at all); any stale reading keeps it detected.

func wantDecision(t *testing.T, what string, dec throttle.Decision, detected bool, level throttle.Level, capacity int) {
	t.Helper()
	if dec.Detected != detected || dec.Level != level || dec.Cap != capacity {
		t.Fatalf("%s: decision Detected=%v Level=%s Cap=%d, want Detected=%v Level=%s Cap=%d",
			what, dec.Detected, dec.Level, dec.Cap, detected, level, capacity)
	}
}

// heldAt90 seeds f's account at 92% (fresh) and advances once to the 90% level.
func heldAt90(t *testing.T, f *readerFixture) {
	t.Helper()
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(92, unitT0.Add(3*time.Hour))}})
	wantDecision(t, "after the 92% reading", advanceAt(t, f, unitT0), true, throttle.Level90, 1)
}

// A reading that only aged past stale_after keeps usage detected at its level.
func TestStaleReadingKeepsFleetThrottledAndDetected(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0)
	heldAt90(t, f)
	for _, at := range []time.Time{unitT0.Add(30 * time.Minute), unitT0.Add(2 * time.Hour)} {
		wantDecision(t, "stale reading", advanceAt(t, f, at), true, throttle.Level90, 1)
	}
	if n := ledgerEvents(t, f.cfg.UsageJournalPath(), throttle.EvUndetected); n != 0 {
		t.Fatalf("usage.undetected records = %d, want none while a stale reading exists", n)
	}
}

// When every account is absent usage is undetected: the level holds (fail
// safe), usage.undetected is journaled once, and a re-advance writes nothing.
func TestEveryAccountAbsentIsUndetectedAndHoldsTheLevel(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	path := f.cfg.UsageJournalPath()
	heldAt90(t, f)
	// The base's entry is gone; account 2 never had one: both absent.
	f.write(t, map[string]stateEntry{})
	if got := f.states(); got[acctBase] != stateFresh {
		t.Fatalf("fixture: before the read the base is %v", got[acctBase])
	}
	wantDecision(t, "every account absent", advanceAt(t, f, unitT0.Add(time.Minute)), false, throttle.Level90, 1)
	if n := ledgerEvents(t, path, throttle.EvUndetected); n != 1 {
		t.Fatalf("usage.undetected records = %d, want 1", n)
	}
	before := ledgerLines(t, path)
	wantDecision(t, "second rotation, still absent", advanceAt(t, f, unitT0.Add(2*time.Minute)), false, throttle.Level90, 1)
	if after := ledgerLines(t, path); after != before {
		t.Fatalf("the hold re-journaled: ledger lines %d -> %d", before, after)
	}
	// A restarted loop: a new wiring over the same ledger keeps the held
	// level before its first read (Known false) and after it (all absent).
	w := buildUsageWiring(f.cfg, nil, func(string) {})
	pinClock(w, unitT0.Add(3*time.Minute))
	dec, err := w.controller.Advance(4)
	if err != nil {
		t.Fatal(err)
	}
	wantDecision(t, "restart before any read", dec, false, throttle.Level90, 1)
	w.read()
	if dec, err = w.controller.Advance(4); err != nil {
		t.Fatal(err)
	}
	wantDecision(t, "restart, every account absent", dec, false, throttle.Level90, 1)
	// Recovery: a fresh low reading is detected and widens the fleet.
	f.write(t, map[string]stateEntry{acct2: {fetchedAt: unitT0.Add(4 * time.Minute), five: win(10, unitT0.Add(3*time.Hour))}})
	wantDecision(t, "after a fresh 10% reading", advanceAt(t, f, unitT0.Add(4*time.Minute)), true, throttle.LevelFull, 4)
}

// One stale account among absent ones keeps usage detected.
func TestOneStaleAccountAmongAbsentKeepsUsageDetected(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	heldAt90(t, f)
	f.write(t, map[string]stateEntry{acct2: {fetchedAt: unitT0.Add(-time.Hour), five: win(91, unitT0.Add(3*time.Hour))}})
	wantDecision(t, "base absent, account 2 stale", advanceAt(t, f, unitT0.Add(time.Minute)), true, throttle.Level90, 1)
	if n := ledgerEvents(t, f.cfg.UsageJournalPath(), throttle.EvUndetected); n != 0 {
		t.Fatalf("usage.undetected records = %d, want none", n)
	}
}
