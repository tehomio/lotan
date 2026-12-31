package throttle

import (
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

var t0 = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

type sim struct {
	t   *testing.T
	st  State
	now time.Time
	max int
	log []events.Event
}

func newSim(t *testing.T, max int) *sim { return &sim{t: t, now: t0, max: max} }

// step applies an observation and mirrors the records into an event log.
func (s *sim) step(obs Observation) (Decision, []Record) {
	s.t.Helper()
	s.now = s.now.Add(5 * time.Minute)
	if obs.Known && obs.At.IsZero() {
		obs.At = s.now
	}
	next, dec, recs := Advance(s.st, obs, s.max, s.now)
	s.st = next
	for _, r := range recs {
		s.log = append(s.log, events.Event{Run: "_usage", Actor: events.ActorScheduler, Event: r.Event,
			Data: r.Data, TS: events.FormatTS(s.now), Seq: int64(len(s.log) + 1)})
	}
	return dec, recs
}

func detected(pct float64, reset time.Time) Observation {
	return Observation{Known: true, Detected: true, Pct: pct, ResetAt: reset}
}

var undetected = Observation{Known: true}

func names(recs []Record) []string {
	out := []string{}
	for _, r := range recs {
		out = append(out, r.Event)
	}
	return out
}

func wantNames(t *testing.T, recs []Record, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !reflect.DeepEqual(names(recs), want) {
		t.Fatalf("records %v want %v", names(recs), want)
	}
}

func fc(t *testing.T, p *int) int {
	t.Helper()
	if p == nil {
		t.Fatal("ForceCap is nil")
	}
	return *p
}

// foldEqual checks every field Fold can reproduce.
func (s *sim) foldEqual(withSample bool) {
	s.t.Helper()
	got := Fold(s.log)
	want := s.st
	if !withSample {
		got.Pct, want.Pct, got.SampleAt, want.SampleAt = 0, 0, time.Time{}, time.Time{}
	}
	if !reflect.DeepEqual(got, want) {
		s.t.Fatalf("fold mismatch\n got %+v\nwant %+v", got, want)
	}
}

func TestOwnerExampleMax6(t *testing.T) {
	s := newSim(t, 6)
	reset := t0.Add(2 * time.Hour)

	dec, recs := s.step(detected(70, reset))
	wantNames(t, recs, EvDetected)
	if dec.Cap != 6 || dec.ForceCap != nil || dec.Level != LevelFull {
		t.Fatalf("70: %+v", dec)
	}
	s.foldEqual(false)

	dec, recs = s.step(detected(75, reset))
	wantNames(t, recs, EvLevel)
	if dec.Cap != 4 || dec.ForceCap != nil || recs[0].Data["force_cap"] != nil {
		t.Fatalf("75: %+v %v", dec, recs[0].Data)
	}
	s.foldEqual(true)

	dec, recs = s.step(detected(80, reset))
	wantNames(t, recs, EvLevel)
	if dec.Cap != 3 || fc(t, dec.ForceCap) != 4 || recs[0].Data["force_cap"] != 4 {
		t.Fatalf("80: %+v %v", dec, recs[0].Data)
	}
	if len(dec.Transitions) != 1 || dec.Transitions[0] == "" {
		t.Fatalf("transitions %v", dec.Transitions)
	}
	s.foldEqual(true)

	dec, recs = s.step(detected(90, reset))
	wantNames(t, recs, EvLevel)
	if dec.Cap != 2 || fc(t, dec.ForceCap) != 3 {
		t.Fatalf("90: %+v", dec)
	}
	s.foldEqual(true)

	dec, recs = s.step(detected(95, reset))
	wantNames(t, recs, EvHalted, EvLevel)
	if dec.Cap != 0 || fc(t, dec.ForceCap) != 0 || !dec.Halted || !dec.ResetAt.Equal(reset) {
		t.Fatalf("95: %+v", dec)
	}
	s.foldEqual(true)

	// undetected before the reset: the halt holds, one EvUndetected.
	dec, recs = s.step(undetected)
	wantNames(t, recs, EvUndetected)
	if recs[0].Data["halt_holds"] != true {
		t.Fatalf("halt_holds: %v", recs[0].Data)
	}
	if dec.Cap != 0 || !dec.Halted || dec.Detected || dec.Level != LevelHalted || fc(t, dec.ForceCap) != 0 {
		t.Fatalf("undetected hold: %+v", dec)
	}
	_, recs = s.step(undetected)
	wantNames(t, recs) // once only
	if s.st.LastUndetectedReason == "" {
		t.Fatal("reason not recorded")
	}

	// undetected after the reset: opens.
	s.now = reset.Add(time.Minute)
	dec, recs = s.step(undetected)
	wantNames(t, recs, EvLevel, EvResumed) // already undetected: no second EvUndetected
	if dec.Level != LevelFull || dec.Cap != 6 || dec.Halted || dec.ForceCap != nil {
		t.Fatalf("after reset: %+v", dec)
	}
	if recs[0].Data["reason"] != "undetected" || recs[0].Data["level"] != "none" {
		t.Fatalf("level record %v", recs[0].Data)
	}
	s.foldEqual(false)

	dec, recs = s.step(detected(10, reset.Add(5*time.Hour)))
	wantNames(t, recs, EvDetected)
	if dec.Level != LevelFull || dec.Cap != 6 || !dec.Detected {
		t.Fatalf("redetected: %+v", dec)
	}
	s.foldEqual(false)
}

func TestUndetectedFromThrottledLevelHolds(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(85, t0.Add(time.Hour)))
	dec, recs := s.step(undetected)
	wantNames(t, recs, EvUndetected)
	if recs[0].Data["level_holds"] != "80%" || recs[0].Data["reason"] != "usage not detected" {
		t.Fatalf("data: %v", recs[0].Data)
	}
	if dec.Level != Level80 || dec.Cap != 3 || dec.Detected || dec.Halted || fc(t, dec.ForceCap) != 4 {
		t.Fatalf("%+v", dec)
	}
	s.foldEqual(false)
	dec, recs = s.step(undetected)
	wantNames(t, recs)
	if dec.Level != Level80 || dec.Cap != 3 {
		t.Fatalf("%+v", dec)
	}
	s.foldEqual(false)
}

func TestJump70To92HardensToSkippedPoint(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(70, time.Time{}))
	dec, recs := s.step(detected(92, time.Time{}))
	wantNames(t, recs, EvLevel)
	if dec.Level != Level90 || fc(t, dec.ForceCap) != 3 || dec.Cap != 2 {
		t.Fatalf("%+v", dec)
	}
	s.foldEqual(true)
}

func TestJump70To96Halts(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(70, time.Time{}))
	dec, recs := s.step(detected(96, time.Time{}))
	wantNames(t, recs, EvHalted, EvLevel)
	if fc(t, dec.ForceCap) != 0 || !dec.Halted || dec.Cap != 0 {
		t.Fatalf("%+v", dec)
	}
	// zero reset → now + 5h
	if want := s.now.Add(5 * time.Hour); !dec.ResetAt.Equal(want) {
		t.Fatalf("reset %v want %v", dec.ResetAt, want)
	}
	s.foldEqual(true)
}

// The bead's own example (tevel-m9zu6.136): max_panes=6, one fleet escalates
// to 80% and hardens to 4; before that is met a second fleet registers and
// the throttled width becomes 12. The outstanding hardening must target the
// new width's 75% cap (8), not the count taken at width 6 — and must still
// fold back the same way after a restart.
func TestHardeningFollowsAWidthChangeBeforeItIsMet(t *testing.T) {
	s := newSim(t, 6)
	dec, recs := s.step(detected(82, time.Time{}))
	if fc(t, dec.ForceCap) != 4 || recs[len(recs)-1].Data["hardening"] != true {
		t.Fatalf("fixture: width 6 must harden to 4: %+v %v", dec, recs)
	}
	s.max = 12
	if dec, recs = s.step(detected(83, time.Time{})); len(recs) != 0 {
		t.Fatalf("same level must journal nothing: %v", recs)
	}
	if fc(t, dec.ForceCap) != 8 || dec.Cap != 6 {
		t.Fatalf("width 12 must harden to 8 with cap 6, got force cap %v cap %d", dec.ForceCap, dec.Cap)
	}
	// After a restart the fold carries the hardening, not a count.
	_, dec, _ = Advance(Fold(s.log), Observation{}, 12, s.now)
	if fc(t, dec.ForceCap) != 8 {
		t.Fatalf("folded state at width 12: force cap %v, want 8", dec.ForceCap)
	}
	// And a width that shrinks back tightens it again.
	_, dec, _ = Advance(Fold(s.log), Observation{}, 6, s.now)
	if fc(t, dec.ForceCap) != 4 {
		t.Fatalf("folded state at width 6: force cap %v, want 4", dec.ForceCap)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#No readable account keeps the fail-safe contract
func TestKnownFalseKeepsPersistedLevel(t *testing.T) {
	prev := State{Level: Level80, Detected: true, Hardening: true}
	next, dec, recs := Advance(prev, Observation{}, 6, t0)
	if len(recs) != 0 || !reflect.DeepEqual(next, prev) {
		t.Fatalf("changed: %+v %v", next, recs)
	}
	if dec.Cap != 3 || fc(t, dec.ForceCap) != 4 || dec.Level != Level80 {
		t.Fatalf("%+v", dec)
	}
	// halted persisted state keeps cap 0 even if unobserved
	_, dec, _ = Advance(State{Level: LevelHalted, Halted: true}, Observation{}, 6, t0)
	if dec.Cap != 0 {
		t.Fatalf("halted cap %d", dec.Cap)
	}
}

func TestDownwardClearsForceCapNoHaltRecords(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(85, time.Time{}))
	if !s.st.Hardening {
		t.Fatal("fixture: 85 must harden")
	}
	dec, recs := s.step(detected(60, time.Time{}))
	wantNames(t, recs, EvLevel)
	if dec.ForceCap != nil || dec.Level != LevelFull || dec.Cap != 6 {
		t.Fatalf("%+v", dec)
	}
	s.foldEqual(true)
}

func TestHaltThenLowSampleResumes(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(97, t0.Add(time.Hour)))
	dec, recs := s.step(detected(30, time.Time{}))
	wantNames(t, recs, EvResumed, EvLevel)
	if dec.Halted || dec.Level != LevelFull || dec.Cap != 6 || !dec.ResetAt.IsZero() {
		t.Fatalf("%+v", dec)
	}
	s.foldEqual(true)
}

func TestHaltThenSevenDay80FollowsMaxRule(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(97, t0.Add(time.Hour)))
	dec, recs := s.step(detected(80, time.Time{}))
	wantNames(t, recs, EvResumed, EvLevel)
	if dec.Halted || dec.Level != Level80 || dec.Cap != 3 || dec.ForceCap != nil {
		t.Fatalf("%+v", dec)
	}
	s.foldEqual(true)
}

// Staying halted with the same (or an earlier) reset writes nothing and keeps
// the reset; a LATER one is TestHaltExtendsToALaterBindingReset.
func TestHaltedSameLevelKeepsResetAndNoRecords(t *testing.T) {
	s := newSim(t, 6)
	reset := t0.Add(time.Hour)
	s.step(detected(96, reset))
	for _, r := range []time.Time{reset, reset.Add(-time.Minute), {}} {
		dec, recs := s.step(detected(99, r))
		wantNames(t, recs)
		if !dec.ResetAt.Equal(reset) || !dec.Halted {
			t.Fatalf("reset %v: %+v", r, dec)
		}
	}
}

// A halt bound by the 5h window that is still at 95% on the 7d window when
// the 5h one resets must hold until the 7d reset: the later reset is
// journaled, so a detection lapse between the two resets keeps the halt, and
// a restart's fold reproduces it.
func TestHaltExtendsToALaterBindingReset(t *testing.T) {
	s := newSim(t, 6)
	reset5h, reset7d := t0.Add(time.Hour), t0.Add(72*time.Hour)
	s.step(detected(96, reset5h))
	if !s.st.Halted || !s.st.ResetAt.Equal(reset5h) {
		t.Fatalf("fixture: %+v", s.st)
	}

	_, recs := s.step(detected(96, reset7d))
	wantNames(t, recs, EvHalted)
	if !s.st.Halted || !s.st.ResetAt.Equal(reset7d) {
		t.Fatalf("halt not extended: %+v", s.st)
	}
	// (a same-level sample never journals Pct/SampleAt)
	s.foldEqual(false)
	_, recs = s.step(detected(97, reset7d)) // same reset: nothing new
	wantNames(t, recs)
	_, recs = s.step(detected(97, reset7d.Add(30*time.Second))) // jitter: nothing new
	wantNames(t, recs)
	if !s.st.ResetAt.Equal(reset7d) {
		t.Fatalf("jitter moved the reset: %v", s.st.ResetAt)
	}

	s.now = reset5h.Add(time.Hour) // past the old reset, before the new
	assertHaltHoldsToReset(t, s, reset7d)
}

// assertHaltHoldsToReset: a detection lapse now keeps the halt, and a
// restart's fold of the log reproduces it, reset included.
func assertHaltHoldsToReset(t *testing.T, s *sim, reset time.Time) {
	t.Helper()
	if dec, _ := s.step(undetected); !dec.Halted || dec.Cap != 0 {
		t.Fatalf("a detection lapse ended the halt early: %+v", dec)
	}
	restarted := Fold(s.log)
	if !restarted.Halted || !restarted.ResetAt.Equal(reset) {
		t.Fatalf("restart fold: halted=%v reset=%v, want %v", restarted.Halted, restarted.ResetAt, reset)
	}
	if _, dec, _ := Advance(restarted, undetected, 6, s.now); !dec.Halted {
		t.Fatalf("restarted fleet ended the halt early: %+v", dec)
	}
}
