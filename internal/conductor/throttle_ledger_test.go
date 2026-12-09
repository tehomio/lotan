package conductor

import (
	"fmt"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/throttle"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestThrottleHardenedIsJournaledOnceWhenThePersistedForceCapIsMet(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.useThrottle(nil)
	tw.runs(4, testFleet)
	if err := tw.ledger.Append(throttle.Record{Event: throttle.EvLevel, Data: map[string]any{
		"level": "80%", "pct": 82.0, "cap": 3, "force_cap": 4, "max": 6}}); err != nil {
		t.Fatal(err)
	}
	tw.obs = throttle.Observation{} // no observation: persisted state governs
	tw.rotate()
	if n := countOf(tw.ledgerEvents(), throttle.EvHardened); n != 1 {
		t.Fatalf("hardened records after the force cap was met = %d, want 1", n)
	}
	recs, err := journal.Read(tw.config.UsageJournalPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Event == throttle.EvHardened {
			if fmt.Sprint(r.Data["force_cap"]) != "4" {
				t.Fatalf("hardened force_cap = %v, want the persisted 4", r.Data["force_cap"])
			}
		}
	}
	tw.rotate()
	if n := countOf(tw.ledgerEvents(), throttle.EvHardened); n != 1 {
		t.Fatalf("hardened must not repeat, got %d", n)
	}
	if st, err := tw.seams.Throttle.State(); err != nil || st.Hardening {
		t.Fatalf("hardening should be cleared: %+v %v", st, err)
	}
	if len(tw.contexts[0].Throttle.RequestHandoff) != 0 {
		t.Fatal("nothing left to retire")
	}
}

func TestThrottleUndetectedHaltDoesNotGrowTheLedgerEveryRotation(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.useThrottle(nil)
	reset := events.FormatTS(harnessNow.Add(3 * time.Hour))
	for _, rec := range []throttle.Record{
		{Event: throttle.EvLevel, Data: map[string]any{"level": "halted", "pct": 97.0, "cap": 0, "force_cap": 0, "max": 6}},
		{Event: throttle.EvHalted, Data: map[string]any{"pct": 97.0, "reset_at": reset}},
		{Event: throttle.EvHardened, Data: map[string]any{"force_cap": 0}},
	} {
		if err := tw.ledger.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	// No live runs: the fleet is already drained.
	tw.obs = throttle.Observation{Known: true, Detected: false}
	tw.rotate()
	after1 := len(tw.ledgerEvents())
	for i := 0; i < 4; i++ {
		tw.rotate()
		// Fixture honesty: the halt really holds and the in-memory force cap
		// really is outstanding on every rotation.
		o := tw.contexts[0].Throttle
		if !o.Halted || tw.budgets[0] == nil || *tw.budgets[0] != 0 {
			t.Fatalf("rotation %d: halt must hold (halted=%v budget=%v)", i+2, o.Halted, tw.budgets[0])
		}
	}
	if got := len(tw.ledgerEvents()); got != after1 {
		t.Fatalf("ledger grew from %d to %d records across undetected-halt rotations: %v", after1, got, tw.ledgerEvents())
	}
	if n := countOf(tw.ledgerEvents(), throttle.EvUndetected); n != 1 {
		t.Fatalf("usage.undetected journaled %d times, want once", n)
	}
}

func TestThrottleRestartResumesPersistedLevelAndForceCap(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.useThrottle(map[string]int{"bead-1": 4, "bead-2": 3})
	tw.runs(6, testFleet)
	if err := tw.ledger.Append(throttle.Record{Event: throttle.EvLevel, Data: map[string]any{
		"level": "80%", "pct": 82.0, "cap": 3, "force_cap": 4, "max": 6}}); err != nil {
		t.Fatal(err)
	}
	tw.obs = throttle.Observation{} // the poller has not reported yet
	tw.rotate()
	if tw.budgets[0] == nil || *tw.budgets[0] != 0 {
		t.Fatalf("restart must not open to full width: budget=%v", tw.budgets[0])
	}
	o := tw.contexts[0].Throttle
	if o.Level != "80%" {
		t.Fatalf("level = %q, want the persisted 80%%", o.Level)
	}
	if got := targetRuns(o); !reflect.DeepEqual(got, []string{"run-1", "run-2"}) {
		t.Fatalf("targets from the persisted force cap = %v", got)
	}
}

func TestThrottleUnreadableLedgerRunsUnthrottled(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.useThrottle(nil)
	tw.runs(6, testFleet)
	// A directory where the ledger file should be: reads yield nothing, appends fail.
	if err := os.MkdirAll(tw.config.UsageJournalPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	tw.obs = level80()
	tw.rotate()
	if tw.contexts[0].Throttle != nil || tw.budgets[0] != nil {
		t.Fatalf("a broken ledger must not throttle: %+v budget=%v", tw.contexts[0].Throttle, tw.budgets[0])
	}
	found := false
	for _, n := range tw.rec.notes {
		found = found || strings.Contains(n, "ledger unreadable or unwritable, running unthrottled")
	}
	if !found {
		t.Fatalf("no notice about the unreadable ledger: %v", tw.rec.notes)
	}
}

// Orders must not outlive the rotation that made them: a long-lived conductor
// that loses its throttle (or its ledger) stops sending the old orders.
func TestThrottleOrdersDoNotLeakIntoLaterRotations(t *testing.T) {
	for _, mode := range []string{"throttle-removed", "ledger-broken"} {
		t.Run(mode, func(t *testing.T) {
			tw := newThrottleWorld(t, 6)
			tw.useThrottle(nil)
			tw.runs(6, testFleet)
			tw.obs = level80()
			c := New(tw.config, tw.store, tw.seams, false, false)
			if err := c.ConductStart(); err != nil {
				t.Fatal(err)
			}
			cycleRotate(t, c)
			if len(tw.contexts) == 0 || tw.contexts[0].Throttle == nil {
				t.Fatal("fixture: the first rotation must carry orders")
			}
			tw.contexts, tw.budgets = nil, nil
			if mode == "throttle-removed" {
				c.Seams.Throttle = nil
			} else {
				p := tw.config.UsageJournalPath()
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(p, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cycleRotate(t, c)
			if len(tw.contexts) == 0 {
				t.Fatal("no fleet was ticked")
			}
			if tw.contexts[0].Throttle != nil {
				t.Fatalf("stale orders leaked into the next rotation: %+v", tw.contexts[0].Throttle)
			}
		})
	}
}

// The orders carry each pending handoff's domain, so a fleet can tell a run
// another domain forced (and archived in the shared store) from its own.
func TestThrottlePendingOrdersCarryTheRequestDomain(t *testing.T) {
	tw := newThrottleWorld(t, 3)
	tw.useThrottle(nil)
	tw.run(1, testFleet)
	if err := tw.ledger.Requested(throttle.HandoffRequest{RunID: "run-1",
		BeadID: "bead-1", Domain: testFleet, At: harnessNow, Pct: 82, Level: "80%"}); err != nil {
		t.Fatal(err)
	}
	tw.obs = level80()
	tw.rotate()
	got := map[string]string{}
	for _, p := range tw.contexts[0].Throttle.Pending {
		got[p.RunID] = p.Domain
	}
	if want := map[string]string{"run-1": testFleet}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pending domains = %v, want %v", got, want)
	}
}
