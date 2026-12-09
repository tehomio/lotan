package throttle

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// Ledger event names (a throttle-local vocabulary, not internal/events').
const (
	EvSampled    = "usage.sampled"
	EvDetected   = "usage.detected"
	EvUndetected = "usage.undetected"
	// EvAccountUnreadable: a pooled account's usage became unreadable; data {account, kind, since}.
	EvAccountUnreadable = "usage.account_unreadable"
	// EvAccountReadable: that account is readable again; data {account}.
	EvAccountReadable  = "usage.account_readable"
	EvLevel            = "throttle.level"
	EvHalted           = "throttle.halted"
	EvResumed          = "throttle.resumed"
	EvHardened         = "throttle.hardened"
	EvHandoffRequested = "handoff.requested"
	EvHandoffForced    = "handoff.forced"
	EvHandoffDropped   = "handoff.dropped"
	EvHandoffResumed   = "handoff.resumed"
)

// nominalHalt is the halt length assumed when a sample carries no reset time.
const nominalHalt = 5 * time.Hour

// resetSlack is how much later a sample's reset must be than the recorded one
// before it is re-journaled (a halt or a throttled level): a provider's stamp
// for the same window may jitter, and a new window resets hours later, not
// seconds.
const resetSlack = time.Minute

// levelReasonResetExtended is the "reason" of a throttle.level record that
// re-journals an unchanged throttled level whose binding reset moved later.
const levelReasonResetExtended = "reset_extended"

// holdReleasedReason is the "hold_released" marker of the throttle.level(none)
// record that ends a throttled-level hold whose reset passed while undetected.
const holdReleasedReason = "reset time passed while undetected"

// throttled reports whether lvl is a throttled level below the halt.
func throttled(lvl Level) bool { return lvl > LevelFull && lvl < LevelHalted }

// withReset adds reset_at to a throttle.level record's data when lvl is
// throttled and reset is set.
func withReset(d map[string]any, lvl Level, reset time.Time) map[string]any {
	if throttled(lvl) && !reset.IsZero() {
		d["reset_at"] = events.FormatTS(reset)
	}
	return d
}

// Observation is what the usage poller currently says.
type Observation struct {
	// Known=false: no poll result yet; Advance keeps the persisted state.
	Known bool
	// Detected=false: a poll failed and no sample younger than the staleness
	// window exists; Advance holds the last detected level (see
	// transition.undetected).
	Detected bool
	Pct      float64
	// ResetAt is the binding reset: the instant the observed level's hold may
	// end; see BindingThreshold. Zero means unknown.
	ResetAt time.Time
	// NominalReset is true when ResetAt is a nominal fallback (the provider
	// omitted or garbled resets_at), which lands one poll later on every
	// sample. It still bounds a new hold, but it extends a recorded hold or
	// halt only once that hold's reset has passed — never on every poll.
	NominalReset bool
	At           time.Time
}

// PendingHandoff is a handoff that was requested and not yet forced/dropped.
type PendingHandoff struct {
	RunID, BeadID, Domain string
	RequestedAt           time.Time
	// Provider is the provider whose level prompted the request; "" is read
	// as the primary provider (auth_keys[0]).
	Provider string
}

// ProviderDecision is one provider's decision inside a multi-provider
// Decision.
type ProviderDecision struct {
	Provider   string
	Discovered bool
	Level      Level
	Pct        float64
	Halted     bool
	Detected   bool
	ResetAt    time.Time
	Share      int
	Cap        int
	ForceCap   *int
	Hardening  bool
}

// State is the throttle state recovered from the ledger.
type State struct {
	Level    Level
	Detected bool
	Halted   bool
	// ResetAt is, while halted, the halt's reset; at 75%/80%/90%, the instant
	// the level's hold ends if usage goes undetected (zero: no bound, held
	// until a good poll); zero at none.
	ResetAt  time.Time
	Pct      float64
	SampleAt time.Time
	// Hardening is true while a hardening is outstanding: set by reaching a
	// level that hardens, cleared by throttle.hardened or a lower level. It
	// persists the FACT of hardening, never its count: the force cap is
	// computed per rotation from the level and the width that rotation
	// throttles (see decide), so a width that changes before the hardening is
	// met — a second fleet registering, say — hardens to the new width's cap
	// instead of a count taken at the old one.
	Hardening bool
	// Pending handoffs in request order.
	Pending []PendingHandoff
	// ResumeFirst holds beads forced and released but not yet resumed, nor
	// dropped because the bead closed or was claimed elsewhere.
	ResumeFirst          []string
	LastUndetectedReason string
	// UndetectedRecorded is true once usage.undetected has been journaled for
	// the current absence episode; it dedupes the record so a long outage (or
	// a restart during one) writes it once. Detection clears it.
	UndetectedRecorded bool
	// Unreadable holds the open account-unreadable episodes by account (auth
	// store key). Nil when none is open. Replaced, never mutated, by the
	// fold; Advance never changes it.
	Unreadable map[string]UnreadableEpisode
}

// UnreadableEpisode is one open usage.account_unreadable episode.
type UnreadableEpisode struct {
	Kind  string
	Since time.Time
}

// Decision is what one rotation acts on.
type Decision struct {
	Level    Level
	Pct      float64
	Detected bool
	Halted   bool
	ResetAt  time.Time
	Cap      int
	// ForceCap is the live pane count to harden to at this rotation's width,
	// nil when no hardening is outstanding.
	ForceCap *int
	// Hardening is the state's Hardening flag.
	Hardening bool
	// Providers is filled only by the fleet controller; nil from Advance and
	// AdvancePooled.
	Providers   []ProviderDecision
	Pending     []PendingHandoff
	ResumeFirst []string
	// Transitions holds one human line per record written this call.
	Transitions []string
}

// Record is one ledger line to append.
type Record struct {
	Event string
	Data  map[string]any
}

func intPtr(v int) *int { return &v }

// Advance is pure: it applies obs to prev for the ceiling max and returns the
// next state, the decision, and the ledger records to append.
func Advance(prev State, obs Observation, max int, now time.Time) (State, Decision, []Record) {
	t := &transition{prev: prev, next: prev, max: max, now: now}
	t.next.Pending = append([]PendingHandoff(nil), prev.Pending...)
	t.next.ResumeFirst = append([]string(nil), prev.ResumeFirst...)
	if !obs.Known {
		return t.next, decide(t.next, max, nil), nil
	}
	if obs.Detected {
		t.detected(obs)
	} else {
		t.undetected()
	}
	return t.next, decide(t.next, max, t.lines), t.recs
}

// transition is one Advance in progress: the state it moves from and to, and
// the records (with their human lines) it has written so far.
type transition struct {
	prev, next State
	max        int
	now        time.Time
	recs       []Record
	lines      []string
}

func (t *transition) add(line, ev string, data map[string]any) {
	t.recs = append(t.recs, Record{Event: ev, Data: data})
	t.lines = append(t.lines, line)
}

// undetected applies an observation with no usable sample. It fails safe: a
// halt whose reset has not passed holds, and a throttled level reached by
// detection holds until a good sample or its recorded reset (no recorded
// reset: until a good sample). A fleet at level none, or whose halt's reset
// has passed, runs unthrottled. That includes a fleet that has never had a
// good poll: full width is a recorded decision, not a gap (see "When no rate
// is detected" in docs/scheduler-usage-throttle.md).
func (t *transition) undetected() {
	const reason = "usage not detected"
	t.next.Detected = false
	t.next.UndetectedRecorded = true
	t.next.LastUndetectedReason = reason
	if t.prev.Halted && t.now.Before(t.prev.ResetAt) {
		// Every pane stays forced out. Not journaled: the fold does not see
		// it, so the conductor never marks it met (see markHardened).
		t.next.Hardening = true
		if !t.prev.UndetectedRecorded {
			t.add("usage throttle: usage not detected; halt holds until reset",
				EvUndetected, map[string]any{"reason": reason, "halt_holds": true})
		}
		return
	}
	if !t.prev.Halted && throttled(t.prev.Level) {
		t.holdLevel(reason)
		return
	}
	t.runUnthrottled(reason, dropUndetected)
}

// holdLevel applies an undetected observation to a throttled level: it holds
// until its recorded reset passes (no recorded reset: until a good sample),
// then the fleet runs unthrottled with the hold marked released.
func (t *transition) holdLevel(reason string) {
	lvl, until := t.prev.Level, t.prev.ResetAt
	if !until.IsZero() && !t.now.Before(until) {
		t.runUnthrottled(reason, dropHoldReleased)
		return
	}
	if t.prev.UndetectedRecorded {
		return
	}
	data := map[string]any{"reason": reason, "level_holds": lvl.String()}
	line := fmt.Sprintf("usage throttle: usage not detected; level %s holds until a good poll", lvl)
	if !until.IsZero() {
		data["hold_until"] = events.FormatTS(until)
		line = fmt.Sprintf("usage throttle: usage not detected; level %s holds until a good poll or %s",
			lvl, events.FormatTS(until))
	}
	t.add(line, EvUndetected, data)
}

// dropCause says why runUnthrottled drops the fleet to the full level.
type dropCause int

const (
	// dropUndetected: the fleet is at level none, or a halt's reset passed.
	dropUndetected dropCause = iota
	// dropHoldReleased: a throttled level's recorded reset passed.
	dropHoldReleased
)

// runUnthrottled drops an undetected fleet to the full level, ending any halt
// whose reset has passed. cause dropHoldReleased marks the drop as the end of
// a throttled-level hold whose reset passed.
func (t *transition) runUnthrottled(reason string, cause dropCause) {
	prev, max := t.prev, t.max
	t.next.Level = LevelFull
	t.next.Halted = false
	t.next.Hardening = false
	t.next.ResetAt = time.Time{}
	if !prev.UndetectedRecorded {
		t.add("usage throttle: usage not detected; running unthrottled",
			EvUndetected, map[string]any{"reason": reason})
	}
	if prev.Level != LevelFull || prev.Halted {
		line := fmt.Sprintf("usage throttle: level none (undetected), cap %d of %d", max, max)
		data := map[string]any{"level": LevelFull.String(), "reason": levelReasonUndetected, "cap": max, "max": max,
			"from": prev.Level.String(), "hardening": false, "force_cap": nil}
		if cause == dropHoldReleased {
			line = fmt.Sprintf("usage throttle: level none (level %s hold released: %s), cap %d of %d",
				prev.Level, holdReleasedReason, max, max)
			data["hold_released"] = holdReleasedReason
		}
		t.add(line, EvLevel, data)
	}
	if prev.Halted {
		t.add("usage throttle: admission resumed (reset time passed while undetected)",
			EvResumed, map[string]any{"reason": "reset time passed while undetected"})
	}
}

// detected applies a usable sample: the level it reaches is raised to or
// lowered to; an unchanged level writes nothing beyond detection itself —
// except a halt the sample says lasts longer.
func (t *transition) detected(obs Observation) {
	lvl := LevelOf(obs.Pct)
	t.next.Detected = true
	t.next.UndetectedRecorded = false
	t.next.Pct = obs.Pct
	t.next.SampleAt = obs.At
	if !t.prev.Detected {
		t.add(fmt.Sprintf("usage throttle: usage detected (%.0f%% used)", obs.Pct),
			EvDetected, map[string]any{"pct": obs.Pct, "level": lvl.String()})
	}
	switch {
	case lvl > t.prev.Level:
		t.escalate(lvl, obs)
	case lvl < t.prev.Level:
		t.relax(lvl, obs)
	case lvl == LevelHalted && t.prev.Halted && t.resetMovedLater(obs):
		// The halt holds while its binding reset moves later (the 5h window
		// reset but the 7d one is still at 95%, say). ResetAt is what a later
		// detection lapse and a restart's fold end the halt by, so the later
		// reset is journaled; an unchanged, earlier or merely jittered one
		// writes nothing.
		t.halt(obs)
	case throttled(lvl) && !obs.ResetAt.IsZero() &&
		(t.prev.ResetAt.IsZero() || t.resetMovedLater(obs)):
		// The same throttled level, but its binding reset is later than the
		// recorded one (or none was recorded, as in a ledger written before
		// the field existed): journal it so the hold ends at the new reset.
		t.extendHold(lvl, obs)
	}
}

// resetMovedLater reports whether obs carries a binding reset later than the
// recorded one. A provider reset counts when it is more than resetSlack later.
// A nominal reset (Observation.NominalReset) is now plus a fixed length, so it
// is later on every poll; it counts only once the recorded reset has passed,
// which keeps the hold bounded without re-journaling it every poll.
func (t *transition) resetMovedLater(obs Observation) bool {
	if obs.NominalReset {
		return !t.now.Before(t.prev.ResetAt) && obs.ResetAt.After(t.prev.ResetAt)
	}
	return obs.ResetAt.Sub(t.prev.ResetAt) > resetSlack
}

// extendHold re-journals an unchanged throttled level whose binding reset
// moved later (or that had none recorded), so a detection lapse or a restart's
// fold holds it until the new reset. Hardening is carried over, never
// recomputed: a hardening already met must not be re-armed.
func (t *transition) extendHold(lvl Level, obs Observation) {
	t.next.ResetAt = obs.ResetAt
	var fcData any
	if t.prev.Hardening {
		if fc, has := ForceCapFor(lvl, t.max); has {
			fcData = fc
		}
	}
	t.add(fmt.Sprintf("usage throttle: level %s (%.0f%% used) holds until %s", lvl, obs.Pct, events.FormatTS(obs.ResetAt)),
		EvLevel, map[string]any{"level": lvl.String(), "pct": obs.Pct, "cap": Cap(lvl, t.max),
			"hardening": t.prev.Hardening, "force_cap": fcData, "max": t.max, "from": lvl.String(),
			"reason": levelReasonResetExtended, "reset_at": events.FormatTS(obs.ResetAt)})
}

// escalate raises the level, marking it hardening when it hardens and, at
// 95%, the halt. The journaled force_cap is informational (the count at this
// width); the fold reads back only "hardening".
func (t *transition) escalate(lvl Level, obs Observation) {
	var fcData any
	fc, has := ForceCapFor(lvl, t.max)
	t.next.Hardening = has
	if has {
		fcData = fc
	}
	t.next.Level = lvl
	t.next.Halted = lvl == LevelHalted
	if t.next.Halted {
		t.halt(obs)
	} else if throttled(lvl) {
		t.next.ResetAt = obs.ResetAt
	}
	line := fmt.Sprintf("usage throttle: level %s (%.0f%% used) cap %d of %d", lvl, obs.Pct, Cap(lvl, t.max), t.max)
	if has {
		line += fmt.Sprintf(", hardening to %d", fc)
	}
	t.add(line, EvLevel, withReset(map[string]any{"level": lvl.String(), "pct": obs.Pct, "cap": Cap(lvl, t.max),
		"hardening": has, "force_cap": fcData, "max": t.max, "from": t.prev.Level.String()}, lvl, obs.ResetAt))
}

// halt records the halt until the sample's reset, or nominalHalt from now
// when the sample carries none.
func (t *transition) halt(obs Observation) {
	t.next.ResetAt = obs.ResetAt
	if t.next.ResetAt.IsZero() {
		t.next.ResetAt = t.now.Add(nominalHalt)
	}
	t.add(fmt.Sprintf("usage throttle: halted (%.0f%% used) until %s", obs.Pct, events.FormatTS(t.next.ResetAt)),
		EvHalted, map[string]any{"pct": obs.Pct, "reset_at": events.FormatTS(t.next.ResetAt)})
}

// relax lowers the level, clearing any hardening and ending any halt. When the
// new level is throttled it sets the hold's reset to obs.ResetAt.
func (t *transition) relax(lvl Level, obs Observation) {
	t.next.Level = lvl
	t.next.Hardening = false
	if t.prev.Halted {
		t.next.Halted = false
		t.next.ResetAt = time.Time{}
		t.add(fmt.Sprintf("usage throttle: admission resumed (%.0f%% used)", obs.Pct),
			EvResumed, map[string]any{"pct": obs.Pct, "reason": "usage below 95%"})
	}
	t.next.ResetAt = time.Time{}
	if throttled(lvl) {
		t.next.ResetAt = obs.ResetAt
	}
	t.add(fmt.Sprintf("usage throttle: level %s (%.0f%% used) cap %d of %d", lvl, obs.Pct, Cap(lvl, t.max), t.max),
		EvLevel, withReset(map[string]any{"level": lvl.String(), "pct": obs.Pct, "cap": Cap(lvl, t.max),
			"hardening": false, "force_cap": nil, "max": t.max, "from": t.prev.Level.String()}, lvl, obs.ResetAt))
}

// decide sizes the rotation for max, the width it throttles. The force cap is
// derived here, from that width, on every rotation — never carried over as a
// count — so an outstanding hardening follows the width it is applied to.
func decide(st State, max int, lines []string) Decision {
	c := Cap(st.Level, max)
	if st.Halted {
		c = 0
	}
	return Decision{
		Level: st.Level, Pct: st.Pct, Detected: st.Detected, Halted: st.Halted, ResetAt: st.ResetAt,
		Cap: c, ForceCap: forceCapOf(st, max), Hardening: st.Hardening,
		Pending:     append([]PendingHandoff(nil), st.Pending...),
		ResumeFirst: append([]string(nil), st.ResumeFirst...),
		Transitions: lines,
	}
}

// forceCapOf is the outstanding hardening's target at width max, nil when no
// hardening is outstanding. A halt forces every pane out whatever the level.
func forceCapOf(st State, max int) *int {
	if !st.Hardening {
		return nil
	}
	if st.Halted {
		return intPtr(0)
	}
	if fc, has := ForceCapFor(st.Level, max); has {
		return &fc
	}
	return nil
}

// levelReasonUndetected is the "reason" a throttle.level record carries when the
// level was dropped for want of a sample; the fold reads it back as "not
// detected".
const levelReasonUndetected = "undetected"

// levelByName inverts Level.String over every level, so the fold accepts
// exactly the spellings the ledger is written with.
var levelByName = func() map[string]Level {
	m := make(map[string]Level, LevelHalted-LevelFull+1)
	for l := LevelFull; l <= LevelHalted; l++ {
		m[l.String()] = l
	}
	return m
}()

// numberOf reads a ledger number whether it is still in memory (int/float) or
// came back off disk (json.Number).
func numberOf(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func removePending(p []PendingHandoff, run string) []PendingHandoff {
	out := p[:0:0]
	for _, h := range p {
		if h.RunID != run {
			out = append(out, h)
		}
	}
	return out
}

func removeString(s []string, v string) []string {
	out := s[:0:0]
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// foldHandlers applies one ledger event to the state being folded; ts is the
// record's own timestamp (zero when unparsable).
var foldHandlers = map[string]func(st *State, d map[string]any, ts time.Time){
	EvLevel:             foldLevel,
	EvHalted:            foldHalted,
	EvResumed:           func(st *State, _ map[string]any, _ time.Time) { st.Halted, st.ResetAt = false, time.Time{} },
	EvHardened:          func(st *State, _ map[string]any, _ time.Time) { st.Hardening = false },
	EvUndetected:        foldUndetected,
	EvAccountUnreadable: foldAccountUnreadable,
	EvAccountReadable:   foldAccountReadable,
	EvDetected:          func(st *State, _ map[string]any, _ time.Time) { st.Detected, st.UndetectedRecorded = true, false },
	EvHandoffRequested:  foldHandoffRequested,
	EvHandoffForced:     foldHandoffForced,
	EvHandoffDropped:    foldHandoffDropped,
	EvHandoffResumed: func(st *State, d map[string]any, _ time.Time) {
		st.ResumeFirst = removeString(st.ResumeFirst, dataStr(d, "bead"))
	},
}

// Fold replays ledger events into a State. Unknown events are ignored (this
// includes the retired usage.rise_held, usage.rise_released and
// usage.probe_deferred records old ledgers still hold) and missing keys
// tolerated.
func Fold(records []events.Event) State { return FoldFor(records, "", "") }

// levelClass is the set of events that belong to one provider's view; every
// other folded event (the handoff records) is fleet-wide.
var levelClass = map[string]bool{
	EvLevel: true, EvHalted: true, EvResumed: true, EvHardened: true, EvUndetected: true,
	EvDetected: true, EvAccountUnreadable: true, EvAccountReadable: true,
}

// FoldFor replays ledger events into the State of one provider's view. With
// provider "" it folds every record, exactly as Fold. Otherwise a level-class
// record folds only when its "provider" equals provider, or when it names none
// and provider is primary (a legacy record belongs to the primary provider).
// Handoff records fold in every view.
func FoldFor(records []events.Event, provider, primary string) State {
	var st State
	for _, e := range records {
		if provider != "" && levelClass[e.Event] {
			p := dataStr(e.Data, "provider")
			if p != provider && (p != "" || provider != primary) {
				continue
			}
		}
		if apply, ok := foldHandlers[e.Event]; ok {
			ts, _ := events.ParseTS(e.TS)
			apply(&st, e.Data, ts)
		}
	}
	return st
}

// foldLevel applies a throttle.level record. A throttled level's reset_at
// becomes the state's ResetAt; a missing or unparsable one folds to zero, an
// unbounded hold.
func foldLevel(st *State, d map[string]any, ts time.Time) {
	lv, ok := levelByName[dataStr(d, "level")]
	if ok {
		st.Level = lv
	}
	switch {
	case !ok: // unknown spelling: the reset is left as it was
	case lv == LevelFull:
		st.ResetAt = time.Time{}
	case throttled(lv):
		st.ResetAt, _ = events.ParseTS(dataStr(d, "reset_at"))
	} // halted: the reset belongs to throttle.halted
	if p, ok := numberOf(d["pct"]); ok {
		st.Pct = p
	}
	st.Detected = dataStr(d, "reason") != levelReasonUndetected
	if st.Detected {
		st.SampleAt = ts
		st.UndetectedRecorded = false
	}
	st.Hardening = foldHardening(d)
}

// foldHardening reads a throttle.level record's hardening flag. A record
// written before the flag existed carries only a force_cap count, whose
// presence meant the same thing; its value is not read back.
func foldHardening(d map[string]any) bool {
	if h, ok := d["hardening"].(bool); ok {
		return h
	}
	_, ok := numberOf(d["force_cap"])
	return ok
}

func foldHalted(st *State, d map[string]any, _ time.Time) {
	st.Halted = true
	st.ResetAt, _ = events.ParseTS(dataStr(d, "reset_at"))
}

func foldUndetected(st *State, d map[string]any, _ time.Time) {
	st.Detected = false
	st.UndetectedRecorded = true
	st.LastUndetectedReason = dataStr(d, "reason")
}

// foldAccountUnreadable opens an account's unreadable episode; a second record
// for an account already open keeps the first's kind and since. since falls
// back to the record's own timestamp when absent or unparsable.
func foldAccountUnreadable(st *State, d map[string]any, ts time.Time) {
	account := dataStr(d, "account")
	if _, open := st.Unreadable[account]; account == "" || open {
		return
	}
	since, ok := events.ParseTS(dataStr(d, "since"))
	if !ok {
		since = ts
	}
	open := make(map[string]UnreadableEpisode, len(st.Unreadable)+1)
	maps.Copy(open, st.Unreadable)
	open[account] = UnreadableEpisode{Kind: dataStr(d, "kind"), Since: since}
	st.Unreadable = open
}

// foldAccountReadable closes an account's unreadable episode; an unknown or
// empty account is ignored. The map is nil once no episode is open.
func foldAccountReadable(st *State, d map[string]any, _ time.Time) {
	account := dataStr(d, "account")
	if _, open := st.Unreadable[account]; account == "" || !open {
		return
	}
	rest := make(map[string]UnreadableEpisode, len(st.Unreadable))
	maps.Copy(rest, st.Unreadable)
	delete(rest, account)
	if len(rest) == 0 {
		rest = nil
	}
	st.Unreadable = rest
}

// foldHandoffRequested adds a pending handoff once per run; its time is the
// request's own "at", falling back to the record's.
func foldHandoffRequested(st *State, d map[string]any, ts time.Time) {
	run := dataStr(d, "run")
	if slices.ContainsFunc(st.Pending, func(h PendingHandoff) bool { return h.RunID == run }) {
		return
	}
	at, ok := events.ParseTS(dataStr(d, "at"))
	if !ok {
		at = ts
	}
	st.Pending = append(st.Pending, PendingHandoff{RunID: run, BeadID: dataStr(d, "bead"),
		Domain: dataStr(d, "domain"), RequestedAt: at, Provider: dataStr(d, "provider")})
}

// resumeFirstKey marks a handoff.dropped that retires a ResumeFirst entry
// (see Ledger.ResumeDropped) rather than a pending handoff.
const resumeFirstKey = "resume_first"

// foldHandoffDropped drops a pending handoff by run or, for a resume-first
// drop, the bead's ResumeFirst entry. The two are kept apart on purpose: a
// pending handoff dropped for a later run of a bead must not cancel a resume
// that bead is still owed.
func foldHandoffDropped(st *State, d map[string]any, _ time.Time) {
	if resumeFirst, _ := d[resumeFirstKey].(bool); resumeFirst {
		st.ResumeFirst = removeString(st.ResumeFirst, dataStr(d, "bead"))
		return
	}
	st.Pending = removePending(st.Pending, dataStr(d, "run"))
}

// foldHandoffForced clears the pending handoff and, when the bead was handed
// back, queues it (once) to resume first.
func foldHandoffForced(st *State, d map[string]any, _ time.Time) {
	st.Pending = removePending(st.Pending, dataStr(d, "run"))
	if resumable, _ := d["resumable"].(bool); !resumable {
		return
	}
	if bead := dataStr(d, "bead"); !slices.Contains(st.ResumeFirst, bead) {
		st.ResumeFirst = append(st.ResumeFirst, bead)
	}
}

// dataStr reads a string field of shachar's own event Data: absent, null or
// non-string all read as "".
func dataStr(d map[string]any, key string) string {
	s, _ := d[key].(string)
	return s
}
