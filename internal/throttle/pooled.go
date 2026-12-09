package throttle

import (
	"fmt"
	"time"
)

// PooledObservation is what the usage wiring says about a pool of accounts.
// The caller computes F, A and their resets; this package only combines them
// with the current level (design D2).
type PooledObservation struct {
	// Known is false when no read happened this tick (same meaning as Observation.Known).
	Known bool
	// Detected is false only when no configured account has any reading, fresh or stale.
	Detected bool
	// Fresh is true when at least one account has a fresh reading (age <= usage.stale_after_seconds).
	Fresh bool
	// FreshPct is F: the minimum effective usage over fresh accounts; valid only when Fresh.
	FreshPct float64
	// FreshReset is the binding reset of the accounts in F's minimum (earliest-binding-reset rule, computed by the caller); zero means unknown.
	FreshReset time.Time
	// FreshNominal is true when FreshReset is a nominal fallback (same meaning as Observation.NominalReset).
	FreshNominal bool
	// AnyPct is A: the minimum over every account with a reading — a fresh one as-is, a stale one as a lower bound (a stale window whose reset passed reads 0%), with no age limit.
	AnyPct float64
	// AnyReset is the binding reset of the accounts in A's minimum.
	AnyReset time.Time
	// AnyNominal is true when AnyReset is a nominal fallback.
	AnyNominal bool
	// At is the sample time, recorded as State.SampleAt.
	At time.Time
}

// AdvancePooled is pure, like Advance: it applies a pooled observation to prev
// for the ceiling max and returns the next state, the decision and the ledger
// records to append. The level rule is D2 (see transition.pooled).
func AdvancePooled(prev State, obs PooledObservation, max int, now time.Time) (State, Decision, []Record) {
	t := &transition{prev: prev, next: prev, max: max, now: now}
	t.next.Pending = append([]PendingHandoff(nil), prev.Pending...)
	t.next.ResumeFirst = append([]string(nil), prev.ResumeFirst...)
	if !obs.Known {
		return t.next, decide(t.next, max, nil), nil
	}
	if obs.Detected {
		t.pooled(obs)
	} else {
		t.undetected()
	}
	return t.next, decide(t.next, max, t.lines), t.recs
}

// pooled applies the D2 level rule. With cur the current level (LevelHalted
// while halted), F the fresh minimum and A the any-reading minimum:
//
//	a. F is fresh and LevelOf(F) <= cur: the level becomes F (detected(freshObs)),
//	   regardless of the recorded reset — the passed-reset lapse does not apply.
//	b. otherwise (F above cur, or no fresh account), with a = LevelOf(A):
//	   b1. a >= cur: detected(anyObs) — a raise to A, or the same level with
//	       detected()'s reset-extension rule.
//	   b2. cur is throttled or halted, a reset is recorded and has passed: cur
//	       counts as none, so the level becomes A (detected(anyObs)); detected()
//	       relaxes and ends a halt exactly as today.
//	   b3. else hold the level (holdPooled): a throttled level with no recorded
//	       reset holds until a fresh F at or below it.
//
// Branch a takes the level's binding reset from FreshReset/FreshNominal (via
// detected(freshObs)); branch b (b1/b2) takes it from AnyReset/AnyNominal (via
// detected(anyObs)); the hold path (b3) keeps prev.ResetAt. The lapse applies
// to every branch-b input (including Fresh with F above cur), never to branch a.
func (t *transition) pooled(obs PooledObservation) {
	cur := t.prev.Level
	if t.prev.Halted {
		cur = LevelHalted
	}
	freshObs := Observation{Known: true, Detected: true, Pct: obs.FreshPct, ResetAt: obs.FreshReset, NominalReset: obs.FreshNominal, At: obs.At}
	anyObs := Observation{Known: true, Detected: true, Pct: obs.AnyPct, ResetAt: obs.AnyReset, NominalReset: obs.AnyNominal, At: obs.At}
	if obs.Fresh && LevelOf(obs.FreshPct) <= cur {
		t.detected(freshObs)
		return
	}
	a := LevelOf(obs.AnyPct)
	switch {
	case a >= cur:
		t.detected(anyObs)
	case cur > LevelFull && !t.prev.ResetAt.IsZero() && !t.now.Before(t.prev.ResetAt):
		t.detected(anyObs)
	default:
		t.holdPooled(obs, cur)
	}
}

// holdPooled keeps the current level: Level, Halted, Hardening, ResetAt and
// every other field stay as copied from prev. Only Detected,
// UndetectedRecorded, Pct and SampleAt change.
//
// The hold writes nothing but a first-detection usage.detected.
func (t *transition) holdPooled(obs PooledObservation, cur Level) {
	t.next.Detected = true
	t.next.UndetectedRecorded = false
	t.next.Pct = obs.AnyPct
	t.next.SampleAt = obs.At
	if !t.prev.Detected {
		t.add(fmt.Sprintf("usage throttle: usage detected (%.0f%% used)", obs.AnyPct),
			EvDetected, map[string]any{"pct": obs.AnyPct, "level": cur.String()})
	}
}

// PooledController advances the throttle once per rotation from a pooled
// observation.
type PooledController struct {
	ledger  *Ledger
	observe func() PooledObservation
	clock   func() time.Time
	notify  func(string)
}

// NewPooledController wires a pooled controller. nil clock/notify are tolerated.
func NewPooledController(ledger *Ledger, observe func() PooledObservation, clock func() time.Time, notify func(string)) *PooledController {
	if clock == nil {
		clock = ledger.clock
	}
	if notify == nil {
		notify = func(string) {}
	}
	return &PooledController{ledger: ledger, observe: observe, clock: clock, notify: notify}
}

// Advance folds the ledger (no cache), observes, runs AdvancePooled and
// appends its records.
func (c *PooledController) Advance(max int) (Decision, error) {
	st, err := c.ledger.Load()
	if err != nil {
		return Decision{}, err
	}
	_, dec, recs := AdvancePooled(st, c.observe(), max, c.clock())
	if err := c.ledger.Append(recs...); err != nil {
		return Decision{}, err
	}
	for _, line := range dec.Transitions {
		c.notify(line)
	}
	return dec, nil
}

// Ledger returns the controller's ledger.
func (c *PooledController) Ledger() *Ledger { return c.ledger }

// State folds the ledger.
func (c *PooledController) State() (State, error) { return c.ledger.Load() }
