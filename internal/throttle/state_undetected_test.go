package throttle

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
)

func countEv(recs []events.Event, ev string) int {
	n := 0
	for _, r := range recs {
		if r.Event == ev {
			n++
		}
	}
	return n
}

// 1: a never-detected fleet journals usage.undetected on first observation.
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#No readable account keeps the fail-safe contract
func TestFreshUndetectedJournalsOnce(t *testing.T) {
	s := newSim(t, 6)
	dec, recs := s.step(undetected)
	wantNames(t, recs, EvUndetected)
	if recs[0].Data["reason"] != "usage not detected" {
		t.Fatalf("reason: %v", recs[0].Data)
	}
	if _, has := recs[0].Data["halt_holds"]; has {
		t.Fatalf("unexpected halt_holds: %v", recs[0].Data)
	}
	if dec.Level != LevelFull || dec.Cap != 6 || dec.Halted || dec.ForceCap != nil || dec.Detected {
		t.Fatalf("%+v", dec)
	}
	s.foldEqual(false)
}

// 2: a long outage does not grow the ledger per rotation (through the
// Controller and a real ledger file).
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#No readable account keeps the fail-safe contract
func TestUndetectedNotRepeatedAcrossRotations(t *testing.T) {
	path := ledgerPath(t.TempDir())
	clock := func() time.Time { return t0 }
	c := NewController(NewLedger(path, clock), func() Observation { return Observation{Known: true, At: t0} }, clock, nil)
	for i := 0; i < 6; i++ {
		d, err := c.Advance(6)
		if err != nil || d.Cap != 6 || d.Detected {
			t.Fatalf("rotation %d: %+v %v", i, d, err)
		}
	}
	recs, _ := journal.Read(path)
	if n := countEv(recs, EvUndetected); n != 1 {
		t.Fatalf("undetected records = %d, want 1 (ledger %v)", n, recs)
	}
}

// 3: the dedupe survives a restart because Fold restores the marker.
func TestUndetectedDedupeSurvivesRestart(t *testing.T) {
	s := newSim(t, 6)
	s.step(undetected)
	if countEv(s.log, EvUndetected) != 1 {
		t.Fatal("fixture: first record missing")
	}
	restored := Fold(s.log)
	if !restored.UndetectedRecorded {
		t.Fatalf("fold lost the marker: %+v", restored)
	}
	_, _, recs := Advance(restored, undetected, 6, s.now.Add(time.Minute))
	wantNames(t, recs)
}

// 4: detection ends the episode; a later loss journals again.
func TestUndetectedEpisodeResetsOnDetection(t *testing.T) {
	s := newSim(t, 6)
	s.step(undetected)
	s.step(undetected)
	s.step(detected(50, time.Time{}))
	s.step(undetected)
	s.step(undetected)
	if n := countEv(s.log, EvUndetected); n != 2 {
		t.Fatalf("undetected records = %d, want 2", n)
	}
	s.foldEqual(false)
}

// 5: the halt-hold branch journals once per episode with halt_holds.
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#No readable account keeps the fail-safe contract
func TestHaltHoldUndetectedJournalsOncePerEpisode(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(97, t0.Add(4*time.Hour)))
	if !s.st.Halted {
		t.Fatal("fixture: not halted")
	}
	dec, recs := s.step(undetected)
	wantNames(t, recs, EvUndetected)
	if recs[0].Data["halt_holds"] != true {
		t.Fatalf("data %v", recs[0].Data)
	}
	if !dec.Halted || dec.Cap != 0 || dec.ForceCap == nil || *dec.ForceCap != 0 {
		t.Fatalf("halt not held: %+v", dec)
	}
	for i := 0; i < 4; i++ {
		d, r := s.step(undetected)
		wantNames(t, r)
		if !d.Halted || d.Cap != 0 {
			t.Fatalf("%+v", d)
		}
	}
	if n := countEv(s.log, EvUndetected); n != 1 {
		t.Fatalf("records = %d, want 1", n)
	}
}

// 5b: a halted state that never recorded undetected (prev.Detected=false,
// e.g. restored mid-halt) still journals once with halt_holds.
func TestHaltHoldFromUnrecordedStateJournalsOnce(t *testing.T) {
	s := newSim(t, 6)
	s.st = State{Level: LevelHalted, Halted: true, ResetAt: t0.Add(4 * time.Hour)}
	_, recs := s.step(undetected)
	wantNames(t, recs, EvUndetected)
	if recs[0].Data["halt_holds"] != true {
		t.Fatalf("data %v", recs[0].Data)
	}
	_, recs = s.step(undetected)
	wantNames(t, recs)
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#No readable account keeps the fail-safe contract
func TestUndetectedHoldsEveryThrottledLevel(t *testing.T) {
	for _, c := range []struct {
		pct   float64
		level Level
		cap   int
	}{{75, Level75, 4}, {85, Level80, 3}, {92, Level90, 2}} {
		s := newSim(t, 6)
		s.step(detected(c.pct, t0.Add(time.Hour)))
		dec, recs := s.step(undetected)
		wantNames(t, recs, EvUndetected)
		if recs[0].Data["level_holds"] != c.level.String() {
			t.Fatalf("%v: %v", c.pct, recs[0].Data)
		}
		if dec.Level != c.level || dec.Cap != c.cap {
			t.Fatalf("%v: %+v", c.pct, dec)
		}
	}
}

func TestLevelHoldSurvivesRestart(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(92, t0.Add(10*time.Hour)))
	s.step(undetected)
	st := Fold(s.log)
	later := s.now.Add(time.Hour)
	_, dec, recs := Advance(st, undetected, 6, later)
	wantNames(t, recs)
	if dec.Level != Level90 || dec.Cap != 2 {
		t.Fatalf("%+v", dec)
	}
	_, dec, _ = Advance(st, Observation{}, 6, later)
	if dec.Level != Level90 || dec.Cap != 2 {
		t.Fatalf("%+v", dec)
	}
}

func TestRedetectionAfterLevelHold(t *testing.T) {
	hold := func() *sim {
		s := newSim(t, 6)
		s.step(detected(92, t0.Add(10*time.Hour)))
		s.step(undetected)
		return s
	}
	s := hold()
	dec, recs := s.step(detected(91, t0.Add(10*time.Hour)))
	wantNames(t, recs, EvDetected)
	if dec.Level != Level90 {
		t.Fatalf("%+v", dec)
	}
	s = hold()
	dec, recs = s.step(detected(10, time.Time{}))
	wantNames(t, recs, EvDetected, EvLevel)
	if dec.Level != LevelFull || dec.Cap != 6 {
		t.Fatalf("%+v", dec)
	}
	s = hold()
	dec, recs = s.step(detected(96, s.now.Add(2*time.Hour)))
	wantNames(t, recs, EvDetected, EvHalted, EvLevel)
	if !dec.Halted || dec.Cap != 0 {
		t.Fatalf("%+v", dec)
	}
}

func TestExpiredHaltWhileUndetectedRunsUnthrottled(t *testing.T) {
	s := newSim(t, 6)
	reset := t0.Add(time.Hour)
	s.step(detected(97, reset))
	if !s.st.Halted {
		t.Fatal("fixture: not halted")
	}
	s.now = reset.Add(time.Minute)
	dec, recs := s.step(undetected)
	for _, r := range recs {
		if _, has := r.Data["level_holds"]; has {
			t.Fatalf("expired halt held a level: %v", r.Data)
		}
		if _, has := r.Data["halt_holds"]; has {
			t.Fatalf("expired halt held: %v", r.Data)
		}
	}
	if dec.Halted || dec.Level != LevelFull || dec.Cap != 6 {
		t.Fatalf("%+v", dec)
	}
}

func TestInconsistentHaltedLevelWithoutHaltRunsUnthrottled(t *testing.T) {
	prev := State{Detected: true, Level: LevelHalted}
	_, dec, _ := Advance(prev, undetected, 6, t0)
	if dec.Level != LevelFull || dec.Cap != 6 {
		t.Fatalf("%+v", dec)
	}
}

// a held level is bounded by the reset recorded with it.
func TestUndetectedHoldReleasesAtRecordedReset(t *testing.T) {
	s := newSim(t, 6)
	reset := t0.Add(2 * time.Hour)
	s.step(detected(85, reset))
	dec, recs := s.step(undetected)
	wantNames(t, recs, EvUndetected)
	if recs[0].Data["level_holds"] != "80%" || recs[0].Data["hold_until"] != events.FormatTS(reset) {
		t.Fatalf("data: %v", recs[0].Data)
	}
	if dec.Level != Level80 || dec.Cap != 3 {
		t.Fatalf("%+v", dec)
	}
	s.foldEqual(false)

	s.now = reset.Add(-5 * time.Minute) // step adds 5m: lands exactly on reset
	dec, recs = s.step(undetected)
	if !s.now.Equal(reset) {
		t.Fatalf("fixture: now %v", s.now)
	}
	wantNames(t, recs, EvLevel)
	d := recs[0].Data
	if d["level"] != "none" || d["reason"] != levelReasonUndetected || d["hold_released"] != holdReleasedReason {
		t.Fatalf("data: %v", d)
	}
	if dec.Level != LevelFull || dec.Cap != 6 || dec.ForceCap != nil || dec.Detected {
		t.Fatalf("%+v", dec)
	}
	if !s.st.ResetAt.IsZero() {
		t.Fatalf("ResetAt not cleared: %+v", s.st)
	}
	s.foldEqual(false)
	for i := 0; i < 2; i++ {
		_, recs = s.step(undetected)
		wantNames(t, recs)
	}
	s.foldEqual(false)
}

// the release also fires for an episode whose usage.undetected was not yet
// journaled.
func TestUndetectedHoldReleaseFromUnrecordedEpisode(t *testing.T) {
	prev := State{Detected: true, Level: Level90, ResetAt: t0}
	_, dec, recs := Advance(prev, undetected, 6, t0.Add(time.Minute))
	wantNames(t, recs, EvUndetected, EvLevel)
	if _, has := recs[0].Data["level_holds"]; has {
		t.Fatalf("unexpected level_holds: %v", recs[0].Data)
	}
	if recs[1].Data["hold_released"] != holdReleasedReason || dec.Level != LevelFull {
		t.Fatalf("%v %+v", recs[1].Data, dec)
	}
}

// a restart's fold and the in-memory state agree on when the hold ends.
func TestRestartAgreesOnHoldRelease(t *testing.T) {
	s := newSim(t, 6)
	reset := t0.Add(time.Hour)
	s.step(detected(92, reset))
	s.step(undetected)
	folded := Fold(s.log)
	if !folded.ResetAt.Equal(reset) {
		t.Fatalf("fold ResetAt = %v, want %v", folded.ResetAt, reset)
	}
	_, dec, recs := Advance(folded, undetected, 6, reset.Add(-time.Second))
	wantNames(t, recs)
	if dec.Level != Level90 {
		t.Fatalf("%+v", dec)
	}
	for _, at := range []time.Time{reset, reset.Add(time.Hour)} {
		memory, _, memRecs := Advance(s.st, undetected, 6, at)
		restarted, dec, recs := Advance(folded, undetected, 6, at)
		wantNames(t, recs, EvLevel)
		wantNames(t, memRecs, EvLevel)
		if dec.Level != LevelFull || dec.Cap != 6 || restarted.Level != memory.Level || restarted.ResetAt != memory.ResetAt {
			t.Fatalf("restarted %+v memory %+v", restarted, memory)
		}
	}
}

// a level recorded without reset_at (an older shachar) holds without
// bound until a good poll, which records the reset.
func TestLegacyLevelRecordHoldsUnbounded(t *testing.T) {
	log := []events.Event{{Event: EvLevel, TS: events.FormatTS(t0),
		Data: map[string]any{"level": "80%", "hardening": false}}}
	st := Fold(log)
	if st.Level != Level80 || !st.ResetAt.IsZero() {
		t.Fatalf("%+v", st)
	}
	far := t0.Add(1000 * time.Hour)
	next, dec, _ := Advance(st, undetected, 6, far)
	if dec.Level != Level80 || dec.Cap != 3 {
		t.Fatalf("legacy hold released: %+v", dec)
	}
	_, _, recs := Advance(next, undetected, 6, far)
	wantNames(t, recs)

	s := &sim{t: t, now: t0, max: 6, st: next, log: log}
	s.log = append(s.log, events.Event{Event: EvUndetected, Data: map[string]any{"reason": "usage not detected"}, TS: events.FormatTS(t0)})
	reset := t0.Add(3 * time.Hour)
	_, recs = s.step(detected(84, reset))
	wantNames(t, recs, EvDetected, EvLevel)
	d := recs[1].Data
	if d["reason"] != levelReasonResetExtended || d["reset_at"] != events.FormatTS(reset) || d["from"] != "80%" {
		t.Fatalf("data: %v", d)
	}
	if !s.st.ResetAt.Equal(reset) {
		t.Fatalf("%+v", s.st)
	}
}

// an unchanged throttled level re-journals only when its reset moves
// materially later.
func TestSameLevelResetReJournal(t *testing.T) {
	s := newSim(t, 6)
	r := t0.Add(2 * time.Hour)
	s.step(detected(85, r))
	for _, c := range []struct {
		name  string
		reset time.Time
	}{{"same", r}, {"jitter", r.Add(30 * time.Second)}, {"earlier", r.Add(-time.Hour)}} {
		_, recs := s.step(detected(85, c.reset))
		if len(recs) != 0 {
			t.Fatalf("%s wrote %v", c.name, names(recs))
		}
		if !s.st.ResetAt.Equal(r) {
			t.Fatalf("%s: ResetAt %v", c.name, s.st.ResetAt)
		}
	}
	s.foldEqual(false)
	r2 := r.Add(2 * time.Hour)
	dec, recs := s.step(detected(85, r2))
	wantNames(t, recs, EvLevel)
	if recs[0].Data["reason"] != levelReasonResetExtended || recs[0].Data["reset_at"] != events.FormatTS(r2) {
		t.Fatalf("data: %v", recs[0].Data)
	}
	if len(dec.Transitions) != 1 || !contains(dec.Transitions[0], "holds until") {
		t.Fatalf("transitions: %v", dec.Transitions)
	}
	s.foldEqual(false)
	s.step(undetected)
	s.now = r.Add(time.Hour)
	if d, recs := s.step(undetected); d.Level != Level80 || len(recs) != 0 {
		t.Fatalf("held past the old reset: %+v %v", d, names(recs))
	}
	s.now = r2.Add(-5 * time.Minute)
	d, recs := s.step(undetected)
	wantNames(t, recs, EvLevel)
	if d.Level != LevelFull {
		t.Fatalf("%+v", d)
	}
	s.foldEqual(false)
}

// The re-journal threshold is exclusive: a reset exactly resetSlack later is
// jitter, one second beyond it is material.
func TestSameLevelResetReJournalSlackBoundary(t *testing.T) {
	s := newSim(t, 6)
	r := t0.Add(2 * time.Hour)
	s.step(detected(85, r))
	if _, recs := s.step(detected(85, r.Add(resetSlack))); len(recs) != 0 {
		t.Fatalf("exactly resetSlack later wrote %v", names(recs))
	}
	if !s.st.ResetAt.Equal(r) {
		t.Fatalf("ResetAt %v", s.st.ResetAt)
	}
	_, recs := s.step(detected(85, r.Add(resetSlack+time.Second)))
	wantNames(t, recs, EvLevel)
	s.foldEqual(false)
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// re-journaling never re-arms a hardening that was already met.
func TestReJournalNeverRearmsHardening(t *testing.T) {
	s := newSim(t, 6)
	r := t0.Add(2 * time.Hour)
	s.step(detected(75, r))
	s.step(detected(85, r))
	if !s.st.Hardening {
		t.Fatal("fixture: not hardening")
	}
	// hardening outstanding: the record carries it and the informational cap
	_, recs := s.step(detected(85, r.Add(2*time.Hour)))
	wantNames(t, recs, EvLevel)
	if recs[0].Data["hardening"] != true || recs[0].Data["force_cap"] == nil || !s.st.Hardening {
		t.Fatalf("outstanding: %v", recs[0].Data)
	}
	s.foldEqual(true)

	// met: markHardened appends throttle.hardened
	s.log = append(s.log, events.Event{Event: EvHardened, Data: map[string]any{}, TS: events.FormatTS(s.now)})
	s.st = Fold(s.log)
	if s.st.Hardening {
		t.Fatal("fixture: hardening not cleared")
	}
	_, recs = s.step(detected(85, r.Add(5*time.Hour)))
	wantNames(t, recs, EvLevel)
	if recs[0].Data["hardening"] != false || recs[0].Data["force_cap"] != nil || s.st.Hardening {
		t.Fatalf("re-armed: %v %+v", recs[0].Data, s.st)
	}
	s.foldEqual(true)
}

// a throttled sample without a reset records none and holds unbounded.
func TestZeroResetSampleHoldsUnbounded(t *testing.T) {
	s := newSim(t, 6)
	_, recs := s.step(detected(85, time.Time{}))
	if _, has := recs[len(recs)-1].Data["reset_at"]; has || !s.st.ResetAt.IsZero() {
		t.Fatalf("%v %+v", recs[len(recs)-1].Data, s.st)
	}
	s.step(undetected)
	s.now = t0.Add(1000 * time.Hour)
	d, recs := s.step(undetected)
	if d.Level != Level80 || len(recs) != 0 {
		t.Fatalf("%+v %v", d, names(recs))
	}
	s.foldEqual(false)
}

// escalation records the reset beside the level, and the fold restores it.
func TestEscalateWritesResetAt(t *testing.T) {
	for _, pct := range []float64{75, 85, 92} {
		s := newSim(t, 6)
		r := t0.Add(3 * time.Hour)
		_, recs := s.step(detected(pct, r))
		lvl := recs[len(recs)-1]
		if lvl.Event != EvLevel || lvl.Data["reset_at"] != events.FormatTS(r) || !s.st.ResetAt.Equal(r) {
			t.Fatalf("%v: %v %+v", pct, lvl.Data, s.st)
		}
		s.foldEqual(true)
	}
}

// 2, 3: relaxing records the new level's reset; none and halted records carry
// none, and a halt's reset still comes from throttle.halted.
func TestRelaxResetAt(t *testing.T) {
	s := newSim(t, 6)
	r1, r2 := t0.Add(time.Hour), t0.Add(6*time.Hour)
	s.step(detected(92, r1))
	_, recs := s.step(detected(78, r2))
	if recs[len(recs)-1].Data["reset_at"] != events.FormatTS(r2) || !s.st.ResetAt.Equal(r2) {
		t.Fatalf("%v %+v", recs[len(recs)-1].Data, s.st)
	}
	s.foldEqual(true)
	_, recs = s.step(detected(10, r2))
	if _, has := recs[len(recs)-1].Data["reset_at"]; has || !s.st.ResetAt.IsZero() {
		t.Fatalf("%v %+v", recs[len(recs)-1].Data, s.st)
	}
	s.foldEqual(true)

	s = newSim(t, 6)
	hr := t0.Add(2 * time.Hour)
	_, recs = s.step(detected(97, hr))
	for _, r := range recs {
		if r.Event == EvLevel {
			if _, has := r.Data["reset_at"]; has {
				t.Fatalf("halted level record carries reset_at: %v", r.Data)
			}
		}
	}
	if !s.st.ResetAt.Equal(hr) {
		t.Fatalf("%+v", s.st)
	}
	s.foldEqual(true)
	r3 := t0.Add(5 * time.Hour)
	_, recs = s.step(detected(80, r3))
	wantNames(t, recs, EvResumed, EvLevel)
	if recs[1].Data["reset_at"] != events.FormatTS(r3) || !s.st.ResetAt.Equal(r3) {
		t.Fatalf("%v %+v", recs[1].Data, s.st)
	}
	s.foldEqual(true)
}

// an expired halt still resumes at full width, without hold_released.
func TestExpiredHaltCarriesNoHoldReleased(t *testing.T) {
	s := newSim(t, 6)
	reset := t0.Add(time.Hour)
	s.step(detected(97, reset))
	s.now = reset.Add(time.Minute)
	_, recs := s.step(undetected)
	wantNames(t, recs, EvUndetected, EvLevel, EvResumed)
	for _, r := range recs {
		if _, has := r.Data["hold_released"]; has {
			t.Fatalf("hold_released on a halt: %v", r.Data)
		}
	}
	if recs[2].Data["reason"] != "reset time passed while undetected" {
		t.Fatalf("%v", recs[2].Data)
	}
}

func nominal(pct float64, reset time.Time) Observation {
	obs := detected(pct, reset)
	obs.NominalReset = true
	return obs
}

// A nominal reset (the provider omitted resets_at) is "now plus a window" and
// so lands one poll later on every sample. It must not re-journal an
// unchanged throttled level per poll; it renews the hold's bound only once
// the recorded reset has passed.
func TestNominalResetDriftDoesNotReJournalLevel(t *testing.T) {
	s := newSim(t, 6)
	const window = 5 * time.Hour
	_, recs := s.step(nominal(85, s.now.Add(5*time.Minute+window)))
	wantNames(t, recs, EvDetected, EvLevel)
	first := s.st.ResetAt
	for i := 0; i < 5; i++ {
		_, recs = s.step(nominal(85, s.now.Add(5*time.Minute+window)))
		wantNames(t, recs)
	}
	if !s.st.ResetAt.Equal(first) {
		t.Fatalf("nominal drift moved the hold: %v want %v", s.st.ResetAt, first)
	}
	s.foldEqual(false)

	s.now = first // the recorded bound has passed: renew it once
	_, recs = s.step(nominal(85, s.now.Add(5*time.Minute+window)))
	wantNames(t, recs, EvLevel)
	if recs[0].Data["reason"] != levelReasonResetExtended || !s.st.ResetAt.After(first) {
		t.Fatalf("bound not renewed: %v %+v", recs[0].Data, s.st)
	}
	_, recs = s.step(nominal(85, s.now.Add(5*time.Minute+window)))
	wantNames(t, recs)
	s.foldEqual(false)
}

// A legacy hold with no recorded reset still takes a nominal one as its bound.
func TestNominalResetBoundsAnUnboundedHold(t *testing.T) {
	s := newSim(t, 6)
	s.step(detected(85, time.Time{}))
	if !s.st.ResetAt.IsZero() {
		t.Fatalf("fixture: %+v", s.st)
	}
	reset := s.now.Add(5*time.Minute + 5*time.Hour)
	_, recs := s.step(nominal(85, reset))
	wantNames(t, recs, EvLevel)
	if !s.st.ResetAt.Equal(reset) {
		t.Fatalf("%+v", s.st)
	}
}

// The halt branch: a nominal reset never re-journals throttle.halted per
// poll, and renews the halt only once its reset has passed.
func TestNominalResetDriftDoesNotReJournalHalt(t *testing.T) {
	s := newSim(t, 6)
	const window = 5 * time.Hour
	_, recs := s.step(nominal(97, s.now.Add(5*time.Minute+window)))
	wantNames(t, recs, EvDetected, EvHalted, EvLevel)
	first := s.st.ResetAt
	for i := 0; i < 5; i++ {
		_, recs = s.step(nominal(97, s.now.Add(5*time.Minute+window)))
		wantNames(t, recs)
	}
	if !s.st.Halted || !s.st.ResetAt.Equal(first) {
		t.Fatalf("nominal drift moved the halt: %+v", s.st)
	}
	s.now = first
	_, recs = s.step(nominal(97, s.now.Add(5*time.Minute+window)))
	wantNames(t, recs, EvHalted)
	if !s.st.ResetAt.After(first) {
		t.Fatalf("halt not renewed: %+v", s.st)
	}
	s.foldEqual(false)
}

// The never-detected width is a recorded decision (tevel-m9zu6.219): a fleet
// that has never had a good poll runs at full width for as long as the outage
// lasts, across a restart, and never journals a throttle level. An unanswered
// or rate-limited probe says nothing about the usage rate, and with nothing
// detected there is no level or reset to bound a conservative width by.
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#No readable account keeps the fail-safe contract
func TestNeverDetectedRunsAtFullWidth(t *testing.T) {
	s := newSim(t, 6)
	// 5-minute steps: 120 of them span ten hours, past any nominal halt.
	for i := 0; i < 120; i++ {
		dec, _ := s.step(undetected)
		wantFullWidth(t, dec, 6, fmt.Sprintf("rotation %d", i))
	}
	if n := countEv(s.log, EvLevel); n != 0 {
		t.Fatalf("throttle.level records = %d, want 0 (ledger %v)", n, s.log)
	}
	if n := countEv(s.log, EvUndetected); n != 1 {
		t.Fatalf("usage.undetected records = %d, want 1", n)
	}
	_, dec, recs := Advance(Fold(s.log), undetected, 6, s.now.Add(time.Minute))
	wantNames(t, recs)
	wantFullWidth(t, dec, 6, "after restart")
}

// wantFullWidth fails unless dec is the unthrottled, undetected full width.
func wantFullWidth(t *testing.T, dec Decision, max int, at string) {
	t.Helper()
	if dec.Level != LevelFull || dec.Cap != max || dec.Halted || dec.ForceCap != nil || dec.Detected {
		t.Fatalf("%s: %+v", at, dec)
	}
}
