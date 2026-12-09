package throttle

import (
	"os"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/journal"
)

func TestControllerIdempotentAndRestart(t *testing.T) {
	path := ledgerPath(t.TempDir())
	now := t0
	clock := func() time.Time { return now }
	obs := Observation{Known: true, Detected: true, Pct: 82, At: t0}
	var lines []string
	c := NewController(NewLedger(path, clock), func() Observation { return obs }, clock, func(s string) { lines = append(lines, s) })

	d1, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	if d1.Level != Level80 || d1.Cap != 3 || d1.ForceCap == nil || *d1.ForceCap != 4 {
		t.Fatalf("%+v", d1)
	}
	count := func(ev string) int {
		recs, _ := journal.Read(path)
		n := 0
		for _, r := range recs {
			if r.Event == ev {
				n++
			}
		}
		return n
	}
	if count(EvLevel) != 1 || len(lines) != len(d1.Transitions) || len(lines) == 0 {
		t.Fatalf("levels=%d lines=%v", count(EvLevel), lines)
	}
	n := len(lines)
	d2, _ := c.Advance(6)
	if count(EvLevel) != 1 || len(lines) != n || len(d2.Transitions) != 0 {
		t.Fatalf("second advance wrote: levels=%d", count(EvLevel))
	}
	if d2.Level != Level80 || d2.ForceCap == nil || *d2.ForceCap != 4 {
		t.Fatalf("%+v", d2)
	}

	// restart: a fresh controller sees the persisted state and, with no
	// observation yet, keeps it.
	c2 := NewController(NewLedger(path, clock), func() Observation { return Observation{} }, clock, nil)
	st, err := c2.State()
	if err != nil || st.Level != Level80 || c2.Ledger() == nil {
		t.Fatalf("%+v %v", st, err)
	}
	d3, _ := c2.Advance(6)
	if d3.Level != Level80 || d3.Cap != 3 || d3.ForceCap == nil || count(EvLevel) != 1 {
		t.Fatalf("%+v", d3)
	}
}

func TestControllerUsesInjectedClock(t *testing.T) {
	path := ledgerPath(t.TempDir())
	now := t0
	clock := func() time.Time { return now }
	led := NewLedger(path, clock)
	_, _, recs := Advance(State{}, Observation{Known: true, Detected: true, Pct: 96, At: t0, ResetAt: t0.Add(time.Hour)}, 6, t0)
	if err := led.Append(recs...); err != nil {
		t.Fatal(err)
	}
	c := NewController(led, func() Observation { return Observation{Known: true} }, clock, nil)

	now = t0.Add(30 * time.Minute) // before ResetAt: halt holds
	d, err := c.Advance(6)
	if err != nil || !d.Halted || d.Cap != 0 || d.ForceCap == nil || *d.ForceCap != 0 {
		t.Fatalf("before reset: %+v %v", d, err)
	}
	now = t0.Add(2 * time.Hour) // after ResetAt: resumes
	d, err = c.Advance(6)
	if err != nil || d.Halted || d.Level != LevelFull || d.Cap != 6 {
		t.Fatalf("after reset: %+v %v", d, err)
	}
}

func TestControllerAppendErrorReturned(t *testing.T) {
	dir := t.TempDir()
	path := ledgerPath(dir)
	// a directory where the journal file belongs: reads yield nothing, appends fail.
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	var lines []string
	c := NewController(NewLedger(path, fixedClock()),
		func() Observation { return Observation{Known: true, Detected: true, Pct: 82, At: t0} }, fixedClock(),
		func(s string) { lines = append(lines, s) })
	if _, err := c.Advance(6); err == nil {
		t.Fatal("append failure must surface")
	}
	if len(lines) != 0 {
		t.Fatalf("no notifications after failed append: %v", lines)
	}
}

// Through a real ledger and Controller, a restart releases a held level at the
// reset recorded with it, exactly as the in-memory loop does.
func TestControllerReleasesHeldLevelAtRecordedResetAfterRestart(t *testing.T) {
	path := ledgerPath(t.TempDir())
	now := t0
	clock := func() time.Time { return now }
	reset := t0.Add(2 * time.Hour)
	obs := Observation{Known: true, Detected: true, Pct: 92, ResetAt: reset, At: t0}
	c := NewController(NewLedger(path, clock), func() Observation { return obs }, clock, nil)
	if d, err := c.Advance(6); err != nil || d.Level != Level90 {
		t.Fatalf("%+v %v", d, err)
	}
	obs = Observation{Known: true}
	now = t0.Add(time.Hour)
	if d, err := c.Advance(6); err != nil || d.Level != Level90 || d.Cap != 2 {
		t.Fatalf("%+v %v", d, err)
	}

	restarted := NewController(NewLedger(path, clock), func() Observation { return Observation{Known: true} }, clock, nil)
	now = reset.Add(-time.Second)
	if d, err := restarted.Advance(6); err != nil || d.Level != Level90 {
		t.Fatalf("held level lost on restart: %+v %v", d, err)
	}
	now = reset
	d, err := restarted.Advance(6)
	if err != nil || d.Level != LevelFull || d.Cap != 6 || d.ForceCap != nil {
		t.Fatalf("%+v %v", d, err)
	}
	recs, _ := journal.Read(path)
	last := recs[len(recs)-1]
	if last.Event != EvLevel || last.Data["hold_released"] != holdReleasedReason {
		t.Fatalf("last record %+v", last)
	}
}
