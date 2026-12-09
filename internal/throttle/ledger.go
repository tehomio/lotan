package throttle

import (
	"maps"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
)

// ledgerRun is the Run every ledger line carries; it is not a run id.
const ledgerRun = "_usage"

// Ledger is the throttle's journal.
type Ledger struct {
	path  string
	clock func() time.Time
	// provider scopes the ledger to one provider's view; "" is the unscoped
	// ledger. primary is the provider legacy (provider-less) records belong to.
	provider, primary string
}

// For returns a copy of the ledger scoped to provider, whose legacy records
// are primary's. The path and clock are shared.
func (l *Ledger) For(provider, primary string) *Ledger {
	c := *l
	c.provider, c.primary = provider, primary
	return &c
}

// NewLedger returns a ledger at path; a nil clock means events.Utcnow.
func NewLedger(path string, clock func() time.Time) *Ledger {
	if clock == nil {
		clock = events.Utcnow
	}
	return &Ledger{path: path, clock: clock}
}

// Load folds the ledger. A missing file is the zero State.
func (l *Ledger) Load() (State, error) {
	recs, err := journal.Read(l.path)
	if err != nil {
		return State{}, err
	}
	return FoldFor(recs, l.provider, l.primary), nil
}

// Append writes each record, in order.
func (l *Ledger) Append(recs ...Record) error {
	for _, r := range recs {
		data := r.Data
		if l.provider != "" {
			data = make(map[string]any, len(r.Data)+1)
			maps.Copy(data, r.Data)
			data["provider"] = l.provider
		}
		_, err := journal.Append(l.path, journal.Entry{Run: ledgerRun, Actor: events.ActorScheduler,
			Event: r.Event, Data: data}, l.clock)
		if err != nil {
			return err
		}
	}
	return nil
}

// HandoffRequest is one handoff request as the ledger journals it.
type HandoffRequest struct {
	RunID, BeadID, Domain string
	// At is when the pane was asked; the grace runs from it.
	At time.Time
	// Pct and Level are the usage that prompted the request.
	Pct   float64
	Level string
	// Provider is the provider whose level prompted the request; written when
	// non-empty.
	Provider string
}

// Requested journals a handoff request.
func (l *Ledger) Requested(r HandoffRequest) error {
	d := map[string]any{"run": r.RunID, "bead": r.BeadID,
		"domain": r.Domain, "at": events.FormatTS(r.At), "pct": r.Pct, "level": r.Level}
	if r.Provider != "" {
		d["provider"] = r.Provider
	}
	return l.Append(Record{Event: EvHandoffRequested, Data: d})
}

// Forced journals a completed forced handoff.
func (l *Ledger) Forced(runID, beadID string, at time.Time, resumable bool, detail string) error {
	return l.Append(Record{Event: EvHandoffForced, Data: map[string]any{"run": runID, "bead": beadID,
		"at": events.FormatTS(at), "resumable": resumable, "detail": detail}})
}

// Dropped journals a handoff that will not happen.
func (l *Ledger) Dropped(runID, beadID, reason string) error {
	return l.Append(Record{Event: EvHandoffDropped, Data: map[string]any{"run": runID, "bead": beadID, "reason": reason}})
}

// ResumeDropped journals that beadID is no longer owed a resume: it was
// closed, or claimed by something other than shachar's own spawn, after it
// was handed back. It is a handoff.dropped that names no run and carries
// resume_first=true, so the fold removes the bead from ResumeFirst rather
// than a pending handoff.
func (l *Ledger) ResumeDropped(beadID, reason string) error {
	return l.Append(Record{Event: EvHandoffDropped, Data: map[string]any{"bead": beadID, "reason": reason,
		resumeFirstKey: true}})
}

// Resumed journals that a retired bead was admitted again.
func (l *Ledger) Resumed(beadID, runID string) error {
	return l.Append(Record{Event: EvHandoffResumed, Data: map[string]any{"bead": beadID, "run": runID}})
}

// Hardened journals that the outstanding force cap has been met.
func (l *Ledger) Hardened(forceCap int) error {
	return l.Append(Record{Event: EvHardened, Data: map[string]any{"force_cap": forceCap}})
}

// RecordAccountUnreadable journals the start of an account-unreadable episode
// and reports whether it did. account is the auth-store key, never credential
// material. It writes nothing, returning (false, nil), when account is empty or
// already has an open episode (the first record's kind and since stand). A Load
// or Append failure returns (false, err). Read-then-append without a lock: only
// account's own usage poller journals its episode records, and the check reads
// only that account's episode, so concurrent appends for other accounts or by
// the controller cannot race it.
func (l *Ledger) RecordAccountUnreadable(account, kind string, since time.Time) (opened bool, err error) {
	if account == "" {
		return false, nil
	}
	st, err := l.Load()
	if err != nil {
		return false, err
	}
	if _, open := st.Unreadable[account]; open {
		return false, nil
	}
	if err := l.Append(Record{Event: EvAccountUnreadable, Data: map[string]any{
		"account": account, "kind": kind, "since": events.FormatTS(since.UTC())}}); err != nil {
		return false, err
	}
	return true, nil
}

// RecordAccountReadable journals the end of an account's unreadable episode and
// reports whether it did. account is the auth-store key, never credential
// material. It writes nothing, returning (false, nil), when account is empty or
// has no open episode. A Load or Append failure returns (false, err).
// Read-then-append without a lock: only account's own usage poller journals its
// episode records, and the check reads only that account's episode, so
// concurrent appends for other accounts or by the controller cannot race it.
func (l *Ledger) RecordAccountReadable(account string) (closed bool, err error) {
	if account == "" {
		return false, nil
	}
	st, err := l.Load()
	if err != nil {
		return false, err
	}
	if _, open := st.Unreadable[account]; !open {
		return false, nil
	}
	if err := l.Append(Record{Event: EvAccountReadable, Data: map[string]any{"account": account}}); err != nil {
		return false, err
	}
	return true, nil
}
