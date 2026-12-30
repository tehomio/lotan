package supervisorrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Suggested operator actions of an escalation.
const (
	EscalationActionClearExhausted = "clear-exhausted"
	EscalationActionReply          = "reply"
	EscalationActionCloseBead      = "close-bead"
)

// Errors the escalation store reports.
var (
	// ErrUnknownEscalation: no open escalation has that id (it was resolved,
	// dismissed or closed automatically).
	ErrUnknownEscalation = errors.New("supervisorrun: unknown escalation")
	// ErrInvalidEscalation: the request is malformed.
	ErrInvalidEscalation = errors.New("supervisorrun: invalid escalation")
	// ErrEscalationRefused: the escalation action is refused by policy (for
	// example, answering an escalation tied to an admin-only worker question).
	ErrEscalationRefused = errors.New("supervisorrun: escalation action refused")
)

// Bounds on an escalation's strings, applied with supervisorflows.Scrub.
const (
	maxEscalationSummaryBytes        = 512
	maxEscalationDiagnosisBytes      = 1024
	maxEscalationRecommendationBytes = 512
	maxEscalationFieldBytes          = 512
	maxEscalationKindBytes           = 64
)

// EscalationID is the stable id of the escalation for dedup key: "esc-" and
// the first 12 hex digits of its SHA-256.
func EscalationID(dedupKey string) string {
	sum := sha256.Sum256([]byte(dedupKey))
	return "esc-" + hex.EncodeToString(sum[:])[:12]
}

// EscalationFields is what a caller supplies for Record and Update. Empty
// strings mean "not given".
type EscalationFields struct {
	Flow, Kind, Repo, Target                 string
	Summary, Diagnosis, Recommendation       string
	SuggestedAction, ClientID, RunID, BeadID string
	// Escalate (Update only) promotes a triaging escalation to
	// needs_decision: the supervisor verified it needs the operator.
	Escalate bool

	// Classification facts (supervisorflows.Classify): what is at risk, an
	// impact sentence, whether the condition blocks everything else, the
	// alert's severity and state, and a condition rank (higher is worse; nil
	// means not given). Non-empty values overwrite.
	AtRisk        []string
	Impact        string
	Blocking      bool
	AlertSeverity string
	AlertState    string
	AlertTitle    string
	ConditionRank *int
	// Cause overrides the derived cause ("alert:<source>|<key>", "pr:#N",
	// "bead:<id>", "workflow:<name>", "approval:<id>").
	Cause string
}

// hasClassification reports whether f carries any classification fact.
func (f EscalationFields) hasClassification() bool {
	return len(f.AtRisk) > 0 || f.Impact != "" || f.Blocking || f.AlertSeverity != "" ||
		f.AlertState != "" || f.AlertTitle != "" || f.ConditionRank != nil || f.Cause != ""
}

// applyClassification copies f's given classification facts onto r.
func (f EscalationFields) applyClassification(r *EscalationRecord) {
	if len(f.AtRisk) > 0 {
		r.AtRisk = f.AtRisk
	}
	if f.Impact != "" {
		r.Impact = f.Impact
	}
	if f.Blocking {
		r.Blocking = true
	}
	if f.AlertSeverity != "" {
		r.AlertSeverity = f.AlertSeverity
	}
	if f.AlertState != "" {
		r.AlertState = f.AlertState
	}
	if f.AlertTitle != "" {
		r.AlertTitle = f.AlertTitle
	}
	if f.ConditionRank != nil {
		r.ConditionRank = *f.ConditionRank
	}
	if f.Cause != "" {
		r.Cause = f.Cause
	}
}

// EscalationStore is the durable escalation surface, backed by
// RuntimeState.Escalations. Every write goes through Store.Update, so it is
// atomic and serialized by the runtime-state flock; a running runner sees the
// change on its next state read.
type EscalationStore struct {
	Store *Store
	Clock Clock
}

// NewEscalationStore returns the escalation store over store, stamping records
// with clock (SystemClock when nil).
func NewEscalationStore(store *Store, clock Clock) *EscalationStore {
	if clock == nil {
		clock = SystemClock{}
	}
	return &EscalationStore{Store: store, Clock: clock}
}

func (e *EscalationStore) now() time.Time {
	if e.Clock == nil {
		return time.Now().UTC()
	}
	return e.Clock.Now().UTC()
}

// update runs change under the store lock, then expires the escalation
// memory at the store's clock.
func (e *EscalationStore) update(change func(*RuntimeState)) (RuntimeState, error) {
	now := e.now()
	return e.Store.Update(func(s *RuntimeState) {
		change(s)
		pruneEscalationMemory(s, now)
	})
}

// List returns the open escalations, oldest first; never nil.
func (e *EscalationStore) List(ctx context.Context) ([]EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	return append([]EscalationRecord{}, s.Escalations...), nil
}

// Record upserts an escalation the supervisor raises. Kind and Summary are
// required. It updates the open record with the same Flow, Kind and Target
// (Repo equal or either empty) or, failing that, the open record caused by the
// same alert (sameAlertCause), or else with the same subject
// (supervisorflows.Subject), so one subject or alert appears once and a
// supervisor that records instead of updating cannot duplicate a seeded card;
// otherwise it creates an untracked record keyed Flow|Kind|Repo|Target.
// Non-empty fields overwrite, except that the record's Repo is set only while
// it is empty and a merge into another card keeps that card's cause. The
// severity is re-derived from the classification facts, but a merge never
// lowers it nor drops an at-risk class (keepWorstState). On a subject the
// operator answered, the record stays answered (quiet) unless its state got
// worse than the answered one, which reopens it needs_decision with
// WhatChanged. created reports a new record.
func (e *EscalationStore) Record(ctx context.Context, f EscalationFields) (rec EscalationRecord, created bool, err error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, false, err
	}
	f = f.scrubbed()
	if !validEscalationKind(f.Kind) || (f.Flow != "" && !validEscalationKind(f.Flow)) {
		return EscalationRecord{}, false, fmt.Errorf("%w: kind and flow are 1-%d bytes of [A-Za-z0-9._:-]", ErrInvalidEscalation, maxEscalationKindBytes)
	}
	if f.Summary == "" {
		return EscalationRecord{}, false, fmt.Errorf("%w: a summary is required", ErrInvalidEscalation)
	}
	if err := validEscalationAction(f.SuggestedAction); err != nil {
		return EscalationRecord{}, false, err
	}
	now := e.now()
	_, err = e.update(func(s *RuntimeState) {
		key := supervisorflows.Scrub(strings.Join([]string{f.Flow, f.Kind, f.Repo, f.Target}, "|"), maxEscalationFieldBytes)
		cand := EscalationRecord{
			ID: EscalationID(key), DedupKey: key, Flow: f.Flow, Kind: f.Kind, Repo: f.Repo, Target: f.Target,
			BeadID:      f.BeadID,
			Disposition: EscalationDispositionNeedsDecision,
			CreatedAt:   now, UpdatedAt: now,
		}
		f.apply(&cand)
		f.applyClassification(&cand)
		deriveRecord(&cand)
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool {
			return x.Flow == f.Flow && x.Kind == f.Kind && x.Target == f.Target &&
				(x.Repo == f.Repo || x.Repo == "" || f.Repo == "")
		})
		same := i >= 0
		if i < 0 {
			// One alert is one card: a record about the alert's bead merges
			// into the one recorded under the alert key (an MCP sev1), ahead
			// of another card about the same bead.
			i = slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return sameAlertCause(x, cand) })
		}
		if i < 0 {
			i = slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return sameSubject(x.Subject, cand.Subject) })
		}
		if i < 0 {
			if mem, ok := answerFor(s, cand.Subject); ok {
				applyAnswerMemory(&cand, mem)
				if worse, what := supervisorflows.Worse(mem.Snapshot, cand.snapshot()); worse {
					cand.WhatChanged = what
				} else {
					cand.Disposition = EscalationDispositionAnswered
				}
			}
			s.Escalations = append(s.Escalations, cand)
			rec, created = cand, true
			return
		}
		r := &s.Escalations[i]
		prev := *r
		before := r.snapshot()
		if r.Repo == "" {
			r.Repo = f.Repo
		}
		f.apply(r)
		f.applyClassification(r)
		if !same && prev.Cause != "" {
			// Another card's cause is its own.
			r.Cause = prev.Cause
		}
		classifyRecord(r)
		rederiveOwnerDecisionSubject(r, prev)
		keepWorstState(r, prev)
		reopenIfWorse(s, r, before)
		r.UpdatedAt = now
		rec = *r
	})
	if err != nil {
		return EscalationRecord{}, false, err
	}
	return rec, created, nil
}

// Update applies the non-empty Summary, Diagnosis, Recommendation,
// SuggestedAction, ClientID, RunID, BeadID and classification facts to the
// open escalation id, re-deriving its severity, and with Escalate promotes a
// triaging escalation to needs_decision (any other disposition is kept, but a
// sev1 never stays triaging and an answered one reopens when its state got
// worse). It never changes Flow, Kind, Repo or Target. With none of them set
// it is ErrInvalidEscalation; an id that is not open is ErrUnknownEscalation.
func (e *EscalationStore) Update(ctx context.Context, id string, f EscalationFields) (EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, err
	}
	f = f.scrubbed()
	if err := validEscalationAction(f.SuggestedAction); err != nil {
		return EscalationRecord{}, err
	}
	if f.Summary == "" && f.Diagnosis == "" && f.Recommendation == "" && f.SuggestedAction == "" &&
		f.ClientID == "" && f.RunID == "" && f.BeadID == "" && !f.Escalate && !f.hasClassification() {
		return EscalationRecord{}, fmt.Errorf("%w: nothing to update", ErrInvalidEscalation)
	}
	now := e.now()
	var rec EscalationRecord
	found := false
	if _, err := e.update(func(s *RuntimeState) {
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id })
		if i < 0 {
			return
		}
		found = true
		r := &s.Escalations[i]
		prev := *r
		before := r.snapshot()
		f.apply(r)
		f.applyClassification(r)
		classifyRecord(r)
		rederiveOwnerDecisionSubject(r, prev)
		reopenIfWorse(s, r, before)
		if f.Escalate && r.IsTriaging() {
			r.Disposition = EscalationDispositionNeedsDecision
		}
		r.UpdatedAt = now
		rec = *r
	}); err != nil {
		return EscalationRecord{}, err
	}
	if !found {
		return EscalationRecord{}, fmt.Errorf("%w: %s", ErrUnknownEscalation, id)
	}
	return rec, nil
}

// ParkOptions supplies optional policy metadata for parking an escalation.
// Parking a sev1 escalation requires either an explicit future ExpiresAt or a
// non-empty OperatorAck; otherwise Park / ParkWithOptions refuses it with
// ErrEscalationRefused.
type ParkOptions struct {
	// ExpiresAt is an explicit future timestamp after which the park lapses
	// and the escalation reopens as needs_decision.
	ExpiresAt time.Time
	// OperatorAck records the operator acknowledgement (actor or ack note)
	// authorizing parking a sev1 escalation.
	OperatorAck string
}

// Park moves open escalation id to the parked disposition with scrubbed,
// bounded reason and resumeCondition. ParkedAt is stamped on the first park and
// preserved if already set. Parking a sev1 escalation without an explicit
// expiry or operator acknowledgement is refused with ErrEscalationRefused; use
// ParkWithOptions to supply one. An id that is not open is ErrUnknownEscalation.
func (e *EscalationStore) Park(ctx context.Context, id, reason, resumeCondition string) (EscalationRecord, error) {
	return e.ParkWithOptions(ctx, id, reason, resumeCondition, ParkOptions{})
}

// ParkWithOptions moves open escalation id to the parked disposition with
// scrubbed, bounded reason, resumeCondition and policy options. Parking a sev1
// escalation requires either a future opts.ExpiresAt or a non-empty
// opts.OperatorAck; otherwise it is refused with ErrEscalationRefused without
// mutating the record. A non-zero opts.ExpiresAt that is not in the future is
// ErrInvalidEscalation. An id that is not open is ErrUnknownEscalation.
func (e *EscalationStore) ParkWithOptions(ctx context.Context, id, reason, resumeCondition string, opts ParkOptions) (EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, err
	}
	reason = scrubEscalationText(reason, maxEscalationFieldBytes)
	resumeCondition = scrubEscalationText(resumeCondition, maxEscalationFieldBytes)
	ack := scrubEscalationText(strings.TrimSpace(opts.OperatorAck), maxEscalationFieldBytes)
	now := e.now()
	if !opts.ExpiresAt.IsZero() && !opts.ExpiresAt.After(now) {
		return EscalationRecord{}, fmt.Errorf("%w: park expiry must be in the future", ErrInvalidEscalation)
	}
	var rec EscalationRecord
	found := false
	refused := false
	if _, err := e.update(func(s *RuntimeState) {
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id })
		if i < 0 {
			return
		}
		found = true
		r := &s.Escalations[i]
		if r.IsSev1() && opts.ExpiresAt.IsZero() && ack == "" {
			refused = true
			return
		}
		r.Disposition = EscalationDispositionParked
		r.ParkedReason = reason
		r.ResumeCondition = resumeCondition
		if !opts.ExpiresAt.IsZero() {
			r.ParkedUntil = opts.ExpiresAt.UTC()
		} else {
			r.ParkedUntil = time.Time{}
		}
		r.ParkedAckBy = ack
		if r.ParkedAt.IsZero() {
			r.ParkedAt = now
		}
		r.UpdatedAt = now
		rec = *r
	}); err != nil {
		return EscalationRecord{}, err
	}
	if !found {
		return EscalationRecord{}, fmt.Errorf("%w: %s", ErrUnknownEscalation, id)
	}
	if refused {
		return EscalationRecord{}, fmt.Errorf("%w: cannot silently park sev1 escalation %s without an explicit expiry or operator acknowledgement", ErrEscalationRefused, id)
	}
	return rec, nil
}

// ReopenExpiredParks returns any parked escalations whose explicit ParkedUntil
// expiry has elapsed to needs_decision, clearing their parked metadata.
func (e *EscalationStore) ReopenExpiredParks(ctx context.Context) ([]EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := e.now()
	var reopened []EscalationRecord
	if _, err := e.update(func(s *RuntimeState) {
		reopened = reopenExpiredParks(s, now)
	}); err != nil {
		return nil, err
	}
	return reopened, nil
}

// reopenExpiredParks reopens every parked escalation in s whose ParkedUntil
// timestamp is at or before now.
func reopenExpiredParks(s *RuntimeState, now time.Time) []EscalationRecord {
	var reopened []EscalationRecord
	for i := range s.Escalations {
		r := &s.Escalations[i]
		if !r.IsParked() || r.ParkedUntil.IsZero() || now.Before(r.ParkedUntil) {
			continue
		}
		reopenParked(r, "park expired")
		r.UpdatedAt = now.UTC()
		reopened = append(reopened, *r)
	}
	return reopened
}

// Unpark returns open escalation id to needs_decision and clears its parked
// metadata. An id that is not open is ErrUnknownEscalation.
func (e *EscalationStore) Unpark(ctx context.Context, id string) (EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, err
	}
	now := e.now()
	var rec EscalationRecord
	found := false
	if _, err := e.update(func(s *RuntimeState) {
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id })
		if i < 0 {
			return
		}
		found = true
		r := &s.Escalations[i]
		r.Disposition = EscalationDispositionNeedsDecision
		r.ParkedReason = ""
		r.ResumeCondition = ""
		r.ParkedAt = time.Time{}
		r.ParkedUntil = time.Time{}
		r.ParkedAckBy = ""
		r.UpdatedAt = now
		rec = *r
	}); err != nil {
		return EscalationRecord{}, err
	}
	if !found {
		return EscalationRecord{}, fmt.Errorf("%w: %s", ErrUnknownEscalation, id)
	}
	return rec, nil
}

// Resolve closes the open escalation id and returns it as closed: it moves to
// RecentlyClosed with ClosedAt and CloseReason (reason, "resolved" when
// empty). A causeGone close (the alert resolved, the check passed, the PR or
// bead closed) also forgets the answer memory of its subject and cause, so a
// recurrence is a new episode; a plain dismissal keeps it. An id that is not
// open is ErrUnknownEscalation.
func (e *EscalationStore) Resolve(ctx context.Context, id, reason string, causeGone bool) (EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, err
	}
	reason = scrubEscalationText(reason, maxEscalationFieldBytes)
	now := e.now()
	var rec EscalationRecord
	found := false
	if _, err := e.update(func(s *RuntimeState) {
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id })
		if i < 0 {
			return
		}
		found, rec = true, closeEscalation(s, i, reason, causeGone, now)
	}); err != nil {
		return EscalationRecord{}, err
	}
	if !found {
		return EscalationRecord{}, fmt.Errorf("%w: %s", ErrUnknownEscalation, id)
	}
	return rec, nil
}

// closeEscalation removes open escalation i, stamps it closed at now for
// reason and keeps it in RecentlyClosed; a causeGone close forgets its answer
// memory. It returns the closed record.
func closeEscalation(s *RuntimeState, i int, reason string, causeGone bool, now time.Time) EscalationRecord {
	r := s.Escalations[i]
	s.Escalations = slices.Delete(s.Escalations, i, i+1)
	if reason == "" {
		reason = "resolved"
	}
	r.ClosedAt, r.CloseReason = now.UTC(), reason
	s.RecentlyClosed = append([]EscalationRecord{r}, s.RecentlyClosed...)
	if len(s.RecentlyClosed) > maxRecentlyClosed {
		s.RecentlyClosed = s.RecentlyClosed[:maxRecentlyClosed]
	}
	if causeGone {
		forgetAnswers(s, r.Subject, r.Repo, r.Cause)
	}
	return r
}

// closeEscalationsWhere closes every open escalation match selects, with the
// reason it returns, and returns the closed ones.
func closeEscalationsWhere(s *RuntimeState, match func(EscalationRecord) (bool, string), causeGone bool, now time.Time) []EscalationRecord {
	var closed []EscalationRecord
	for i := 0; i < len(s.Escalations); {
		if ok, reason := match(s.Escalations[i]); ok {
			closed = append(closed, closeEscalation(s, i, reason, causeGone, now))
			continue
		}
		i++
	}
	return closed
}

// clearCauses closes, as cause_gone, the open escalations whose cause a run of
// flow reported cleared (supervisorflows.FlowReport.Cleared): those flow
// raised, and those the supervisor recorded (no flow). A quiet clear
// (supervisorflows.QuietCleared) closes no sev1: silence is not a fix. It
// also forgets the answer memories of those causes, except one a quiet clear
// left open, and returns the closed records.
func clearCauses(s *RuntimeState, flow string, causes []string, now time.Time) []EscalationRecord {
	if len(causes) == 0 {
		return nil
	}
	closed := closeEscalationsWhere(s, func(x EscalationRecord) (bool, string) {
		if x.Flow != flow && x.Flow != "" {
			return false, ""
		}
		closes := slices.ContainsFunc(causes, func(c string) bool { return supervisorflows.ClosesOnClear(c, x.Cause, x.Severity) })
		return closes, "cause cleared: " + x.Cause
	}, true, now)
	maps.DeleteFunc(s.Answers, func(_ string, a AnswerMemory) bool {
		return a.Cause != "" && slices.ContainsFunc(causes, func(c string) bool {
			cause, quiet := supervisorflows.ParseCleared(c)
			// A quiet clear that left a sev1 of the cause open keeps the
			// operator's answer to it.
			return cause == a.Cause && (!quiet || !slices.ContainsFunc(s.Escalations, func(x EscalationRecord) bool { return x.Cause == cause }))
		})
	})
	return closed
}

// scrubEscalationText is s with secret-shaped values redacted and terminal
// controls removed, capped at n bytes.
func scrubEscalationText(s string, n int) string {
	return supervisorflows.Scrub(redact.Secrets(s), n)
}

// scrubbed returns f with every string secret-redacted, control-scrubbed and
// bounded.
func (f EscalationFields) scrubbed() EscalationFields {
	sc := scrubEscalationText
	f.Flow, f.Kind = sc(f.Flow, maxEscalationKindBytes+1), sc(f.Kind, maxEscalationKindBytes+1)
	f.Repo, f.Target = sc(f.Repo, maxEscalationFieldBytes), sc(f.Target, maxEscalationFieldBytes)
	f.Summary = sc(f.Summary, maxEscalationSummaryBytes)
	f.Diagnosis = sc(f.Diagnosis, maxEscalationDiagnosisBytes)
	f.Recommendation = sc(f.Recommendation, maxEscalationRecommendationBytes)
	f.SuggestedAction = sc(f.SuggestedAction, maxEscalationFieldBytes)
	f.ClientID, f.RunID = sc(f.ClientID, maxEscalationFieldBytes), sc(f.RunID, maxEscalationFieldBytes)
	f.BeadID = sc(f.BeadID, maxEscalationFieldBytes)
	f.Impact = sc(f.Impact, maxEscalationSummaryBytes)
	f.AlertSeverity = sc(f.AlertSeverity, maxEscalationKindBytes)
	f.AlertState = sc(f.AlertState, maxEscalationKindBytes)
	f.AlertTitle = sc(f.AlertTitle, maxEscalationFieldBytes)
	f.Cause = sc(f.Cause, maxEscalationFieldBytes)
	f.AtRisk = scrubAtRisk(f.AtRisk)
	return f
}

// maxAtRiskClasses bounds an escalation's at-risk list.
const maxAtRiskClasses = 8

// scrubAtRisk returns the at-risk classes scrubbed, bounded and without
// empties; nil when none.
func scrubAtRisk(in []string) []string {
	var out []string
	for _, c := range in {
		if c = scrubEscalationText(strings.TrimSpace(c), maxEscalationKindBytes); c != "" && len(out) < maxAtRiskClasses {
			out = append(out, c)
		}
	}
	return out
}

// apply copies the non-empty mutable fields onto r.
func (f EscalationFields) apply(r *EscalationRecord) {
	for _, p := range []struct {
		dst *string
		src string
	}{
		{&r.Summary, f.Summary}, {&r.Diagnosis, f.Diagnosis}, {&r.Recommendation, f.Recommendation},
		{&r.SuggestedAction, f.SuggestedAction}, {&r.ClientID, f.ClientID}, {&r.RunID, f.RunID}, {&r.BeadID, f.BeadID},
	} {
		if p.src != "" {
			*p.dst = p.src
		}
	}
}

func validEscalationAction(a string) error {
	switch a {
	case "", EscalationActionClearExhausted, EscalationActionReply, EscalationActionCloseBead, supervisorflows.OwnerDecisionAction:
		return nil
	}
	return fmt.Errorf("%w: action must be %s, %s, %s or %s", ErrInvalidEscalation,
		EscalationActionClearExhausted, EscalationActionReply, EscalationActionCloseBead, supervisorflows.OwnerDecisionAction)
}

// rederiveOwnerDecisionSubject recomputes r's subject when a write changed
// whether it is an owner decision (its suggested action became or stopped
// being supervisorflows.OwnerDecisionAction), so an owner decision keys on
// its own "<repo>|owner-decision|<kind>|<id>" subject instead of sharing a
// bead or run subject. Any other write keeps the subject it had.
func rederiveOwnerDecisionSubject(r *EscalationRecord, prev EscalationRecord) {
	if supervisorflows.IsOwnerDecisionKind(r.Flow, r.Kind, r.SuggestedAction) ==
		supervisorflows.IsOwnerDecisionKind(prev.Flow, prev.Kind, prev.SuggestedAction) {
		return
	}
	r.Subject = scrubEscalationText(supervisorflows.Subject(r.Flow, r.Kind, r.Repo, r.Target, recordFacts(*r)), maxEscalationFieldBytes)
}

func validEscalationKind(k string) bool {
	if k == "" || len(k) > maxEscalationKindBytes {
		return false
	}
	for _, c := range k {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

// seedResult is what seedEscalation did with a wake.
type seedResult struct {
	// ID is the escalation the wake opened or merged into; "" when a quiet
	// remembered subject kept it from opening one.
	ID string
	// Quiet: the subject's operator answer covers this state; the wake must
	// not reach the LLM.
	Quiet bool
	// WhatChanged is set when the state got worse than the answered one and
	// the escalation reopened.
	WhatChanged string
}

// seedEscalation opens the escalation for exception e inside a runtime-state
// update. Its severity, subject and cause are derived from the wake's facts.
// An open record with the same id or subject, or else caused by the same
// alert (sameAlertCause), absorbs it instead (so the
// supervisor's diagnosis survives a restart re-wake and one subject appears
// once), taking the new state only when it is worse. On a subject the
// operator answered (an open answered record, or the answer memory) the wake
// is quiet unless the state got worse, which reopens it needs_decision with
// WhatChanged. A non-zero triageDeadline opens a non-sev1 record triaging,
// failing open at that deadline unless delivered sooner; a sev1 never
// triages.
func seedEscalation(s *RuntimeState, e supervisorflows.WakeException, tracked bool, now, triageDeadline time.Time) seedResult {
	cand := wakeRecord(e, tracked, now)
	i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool {
		return x.ID == cand.ID || sameSubject(x.Subject, cand.Subject)
	})
	if i < 0 {
		i = slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return sameAlertCause(x, cand) })
	}
	if i >= 0 {
		r := &s.Escalations[i]
		mergeKey(r, cand.DedupKey)
		if r.Cause == "" {
			r.Cause = cand.Cause
		}
		if r.AlertTitle == "" && cand.AlertTitle != "" {
			r.AlertTitle = cand.AlertTitle
		}
		if r.IsAnswered() {
			worse, what := supervisorflows.Worse(answeredSnapshot(s, *r, r.snapshot()), cand.snapshot())
			if !worse {
				return seedResult{ID: r.ID, Quiet: true}
			}
			takeState(r, cand)
			r.Disposition, r.WhatChanged, r.UpdatedAt = EscalationDispositionNeedsDecision, what, now.UTC()
			return seedResult{ID: r.ID, WhatChanged: what}
		}
		if worse, what := supervisorflows.Worse(r.snapshot(), cand.snapshot()); worse {
			takeState(r, cand)
			r.UpdatedAt = now.UTC()
			if r.IsParked() {
				reopenParked(r, what)
				return seedResult{ID: r.ID, WhatChanged: what}
			}
		}
		return seedResult{ID: r.ID}
	}
	if mem, ok := answerForWake(s, cand); ok {
		worse, what := supervisorflows.Worse(mem.Snapshot, cand.snapshot())
		if !worse {
			return seedResult{Quiet: true}
		}
		// The answered state's severity, at-risk classes and blocking carry
		// over.
		prev := cand
		prev.Severity, prev.AtRisk, prev.AlertSeverity, prev.ConditionRank, prev.Blocking, prev.Impact =
			mem.Snapshot.Severity, mem.Snapshot.AtRisk, mem.Snapshot.AlertSeverity, mem.Snapshot.ConditionRank, mem.Snapshot.Blocking, ""
		takeState(&prev, cand)
		cand = prev
		applyAnswerMemory(&cand, mem)
		cand.WhatChanged = what
		s.Escalations = append(s.Escalations, cand)
		return seedResult{ID: cand.ID, WhatChanged: what}
	}
	if !triageDeadline.IsZero() && cand.Severity != supervisorflows.Sev1 &&
		!supervisorflows.IsOwnerDecisionKind(cand.Flow, cand.Kind, cand.SuggestedAction) {
		cand.Disposition = EscalationDispositionTriaging
		cand.TriageDeadlineAt = triageDeadline.UTC()
	}
	s.Escalations = append(s.Escalations, cand)
	return seedResult{ID: cand.ID}
}

// sameAlertCause reports whether a and b are caused by the same alert in the
// same repository (either repo empty matches). The supervisor records an
// alert's escalation under its bead or its own kind and target, with the
// alert's cause; a later wake of that alert names the alert key instead, and
// must still reach that escalation so a worse alert reopens its answer.
func sameAlertCause(a, b EscalationRecord) bool {
	return strings.HasPrefix(a.Cause, "alert:") && a.Cause == b.Cause &&
		(a.Repo == b.Repo || a.Repo == "" || b.Repo == "")
}

// answerForWake returns the answer memory of wake record cand's subject, else
// that of an answer about the same alert (cause) in the same repository.
func answerForWake(s *RuntimeState, cand EscalationRecord) (AnswerMemory, bool) {
	if mem, ok := answerFor(s, cand.Subject); ok {
		return mem, true
	}
	if !strings.HasPrefix(cand.Cause, "alert:") {
		return AnswerMemory{}, false
	}
	for _, k := range slices.Sorted(maps.Keys(s.Answers)) {
		mem := s.Answers[k]
		kRepo, _, _ := strings.Cut(k, "|")
		if mem.Cause == cand.Cause && (kRepo == "" || cand.Repo == "" || kRepo == cand.Repo) {
			return mem, true
		}
	}
	return AnswerMemory{}, false
}

// wakeSuggestedAction extracts FactSuggestedAction from e.Facts.
func wakeSuggestedAction(e supervisorflows.WakeException) string {
	action, _ := e.Facts[supervisorflows.FactSuggestedAction].(string)
	return strings.TrimSpace(action)
}

// isAlertsWake reports whether flow and kind identify an alert wake whose
// Facts title is the alert's own name (rather than a source-health or non-alert
// wake).
func isAlertsWake(flow, kind string) bool {
	if kind == supervisorflows.AlertsWakeSourceDown || kind == supervisorflows.AlertsWakeMCPPoll {
		return false
	}
	return flow == supervisorflows.AlertsFlowName ||
		kind == supervisorflows.AlertsWakeNewAlert ||
		kind == supervisorflows.AlertsWakeRecurringNoise
}

// wakeAlertTitle extracts the alert's own title/name from an alert wake's
// structured facts without ever reading the generated summary.
func wakeAlertTitle(facts map[string]any) string {
	for _, k := range []string{"title", "alertname", "alert_name"} {
		if v, _ := facts[k].(string); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// wakeRecord is the needs_decision escalation exception e opens, classified
// from its facts.
func wakeRecord(e supervisorflows.WakeException, tracked bool, now time.Time) EscalationRecord {
	clientID, runID, beadID := e.Refs()
	rec := EscalationRecord{
		ID: EscalationID(e.DedupKey), DedupKey: e.DedupKey, Flow: e.Flow, Kind: e.Kind, Repo: e.Repo, Target: e.Target,
		Summary:  scrubEscalationText(e.Summary, maxEscalationSummaryBytes),
		ClientID: clientID, RunID: runID, BeadID: beadID, Tracked: tracked,
		Disposition: EscalationDispositionNeedsDecision,
		CreatedAt:   now.UTC(), UpdatedAt: now.UTC(),
	}
	if action := wakeSuggestedAction(e); action != "" {
		rec.SuggestedAction = scrubEscalationText(action, maxEscalationFieldBytes)
	} else if e.Severity == supervisorflows.WakeApproval {
		rec.SuggestedAction = EscalationActionReply
	}
	if recText, _ := e.Facts[supervisorflows.FactRecommendation].(string); strings.TrimSpace(recText) != "" {
		rec.Recommendation = scrubEscalationText(strings.TrimSpace(recText), maxEscalationRecommendationBytes)
	}
	facts := e.Facts
	sev, atRisk, impact := supervisorflows.Classify(e.Flow, e.Kind, e.Severity, facts)
	snap := supervisorflows.NewSnapshot(sev, atRisk, facts)
	rec.Severity, rec.AtRisk = sev, scrubAtRisk(atRisk)
	rec.Impact = scrubEscalationText(impact, maxEscalationSummaryBytes)
	rec.Blocking, _ = facts[supervisorflows.FactBlocking].(bool)
	rec.AlertSeverity = scrubEscalationText(snap.AlertSeverity, maxEscalationKindBytes)
	state, _ := facts[supervisorflows.FactAlertState].(string)
	rec.AlertState = scrubEscalationText(strings.ToLower(strings.TrimSpace(state)), maxEscalationKindBytes)
	if isAlertsWake(e.Flow, e.Kind) {
		if title := wakeAlertTitle(facts); title != "" {
			rec.AlertTitle = scrubEscalationText(title, maxEscalationFieldBytes)
		}
	}
	rec.ConditionRank = snap.ConditionRank
	withBead := facts
	if _, ok := facts[supervisorflows.FactBead]; !ok && beadID != "" {
		withBead = maps.Clone(facts)
		if withBead == nil {
			withBead = map[string]any{}
		}
		withBead[supervisorflows.FactBead] = beadID
	}
	rec.Subject = scrubEscalationText(supervisorflows.Subject(e.Flow, e.Kind, e.Repo, e.Target, withBead), maxEscalationFieldBytes)
	rec.Cause = scrubEscalationText(supervisorflows.Cause(e.Flow, e.Kind, e.Repo, e.Target, withBead), maxEscalationFieldBytes)
	return rec
}

// maxMergedKeys bounds EscalationRecord.MergedKeys.
const maxMergedKeys = 8

// mergeKey records that a wake with dedup key key merged into r, so a level
// prune keeps r while any of its keys is still emitted.
func mergeKey(r *EscalationRecord, key string) {
	if key == "" || key == r.DedupKey || slices.Contains(r.MergedKeys, key) {
		return
	}
	r.MergedKeys = append(r.MergedKeys, key)
	if len(r.MergedKeys) > maxMergedKeys {
		r.MergedKeys = r.MergedKeys[len(r.MergedKeys)-maxMergedKeys:]
	}
}

// takeState merges next's classification state, worse in some way, onto r;
// getting worse never makes r better on another way: it keeps the higher
// severity, alert severity and condition rank, the union of the at-risk
// classes, and blocking once either blocks. The impact follows the higher
// severity (next's on a tie, when it has one). A sev1 never stays triaging.
func takeState(r *EscalationRecord, next EscalationRecord) {
	if next.Severity.Rank() >= r.Severity.Rank() {
		r.Severity = next.Severity
		if next.Impact != "" {
			r.Impact = next.Impact
		}
	} else if r.Impact == "" {
		r.Impact = next.Impact
	}
	atRisk := slices.Clone(r.AtRisk)
	for _, c := range next.AtRisk {
		if !slices.Contains(atRisk, c) {
			atRisk = append(atRisk, c)
		}
	}
	r.AtRisk = scrubAtRisk(atRisk)
	r.Blocking = r.Blocking || next.Blocking
	if supervisorflows.AlertRank(next.AlertSeverity) >= supervisorflows.AlertRank(r.AlertSeverity) && next.AlertSeverity != "" {
		r.AlertSeverity = next.AlertSeverity
	}
	if next.AlertState != "" {
		r.AlertState = next.AlertState
	}
	if r.AlertTitle == "" && next.AlertTitle != "" {
		r.AlertTitle = next.AlertTitle
	}
	r.ConditionRank = max(r.ConditionRank, next.ConditionRank)
	promoteSev1(r)
}

// keepWorstState keeps, after a record merged into r, the state r had
// before (prev) where it was worse (takeState): a merge never lowers a
// card's severity nor drops what it put at risk; only a resolve or a cleared
// cause closes it.
func keepWorstState(r *EscalationRecord, prev EscalationRecord) {
	next := *r
	r.Severity, r.AtRisk, r.Impact, r.Blocking = prev.Severity, prev.AtRisk, prev.Impact, prev.Blocking
	r.AlertSeverity, r.AlertState, r.ConditionRank = prev.AlertSeverity, prev.AlertState, prev.ConditionRank
	takeState(r, next)
}

// resolveDecidedEscalations removes every open escalation an operator decision
// on approval card approvalID settles, and returns the removed ones: the
// escalation about the card itself (Target is the approval id), the one about
// the card's target in the same repository (targetRef, a leading "#" ignored),
// and the one about the card's bead. Empty arguments match nothing. The removed
// ones are kept in RecentlyClosed. A release run escalation is never matched by
// targetRef: its target is the run, whose contents card is not what stopped
// it, so deciding that card leaves the run's needs-human and freeze sev1s open.
func resolveDecidedEscalations(s *RuntimeState, approvalID, repo, targetRef, bead string, now time.Time) []EscalationRecord {
	norm := func(t string) string { return strings.TrimPrefix(strings.TrimSpace(t), "#") }
	targetRef = norm(targetRef)
	return closeEscalationsWhere(s, func(x EscalationRecord) (bool, string) {
		sameRepo := x.Repo == "" || repo == "" || x.Repo == repo
		match := (approvalID != "" && x.Target == approvalID) ||
			(targetRef != "" && sameRepo && x.Flow != supervisorflows.ReleaseRunFlowName && norm(x.Target) == targetRef) ||
			(bead != "" && sameRepo && x.BeadID == bead)
		return match, strings.Join(strings.Fields("approval "+approvalID+" decided"), " ")
	}, false, now)
}

// pruneEscalations removes every tracked escalation of flow whose dedup key the
// flow's latest successful run, rep, no longer emitted (neither its own nor
// any merged key), keeping them in RecentlyClosed as cause_gone, and returns
// the removed ones. One of a repository the run could not observe is kept, as
// is one holding a key merged from another flow (FlowReport.Keeps).
func pruneEscalations(s *RuntimeState, flow string, rep supervisorflows.FlowReport, now time.Time) []EscalationRecord {
	if !rep.Observed("") {
		return nil
	}
	return closeEscalationsWhere(s, func(x EscalationRecord) (bool, string) {
		return x.Tracked && x.Flow == flow && !rep.Keeps(flow, x.DedupKey, x.MergedKeys) && rep.Observed(x.Repo), "condition no longer holds"
	}, true, now)
}

const adminOnlyQuestionRecommendation = "Answer this admin-only question directly in the Hub Questions view (or locally with `lotan answer`); the supervisor cannot relay answers to admin-only questions."

// upsertQuestionEscalation opens, inside a runtime-state update, the
// needs_decision escalation a headless runner raises for pending question q
// in place of an operator prompt pane, with reason as its diagnosis, and
// returns its id. An open one with the same id or subject (the question's
// bead) absorbs it: it is promoted to needs_decision when triaging and kept
// otherwise.
func upsertQuestionEscalation(s *RuntimeState, q PendingQuestion, reason string, now time.Time) string {
	repo := scrubEscalationText(q.RepoID, maxEscalationFieldBytes)
	target := scrubEscalationText(q.QuestionID, maxEscalationFieldBytes)
	key := supervisorflows.Scrub(strings.Join([]string{QuestionWakeFlow, QuestionWakeKind, repo, target}, "|"), maxEscalationFieldBytes)
	cand := EscalationRecord{
		ID: EscalationID(key), DedupKey: key, Flow: QuestionWakeFlow, Kind: QuestionWakeKind, Repo: repo, Target: target,
		Summary:         scrubEscalationText("Worker question awaits an operator reply: "+q.Question, maxEscalationSummaryBytes),
		Diagnosis:       scrubEscalationText(reason, maxEscalationDiagnosisBytes),
		SuggestedAction: EscalationActionReply,
		ClientID:        scrubEscalationText(q.ClientID, maxEscalationFieldBytes),
		RunID:           scrubEscalationText(q.RunID, maxEscalationFieldBytes),
		BeadID:          scrubEscalationText(q.BeadID, maxEscalationFieldBytes),
		Disposition:     EscalationDispositionNeedsDecision,
		CreatedAt:       now, UpdatedAt: now,
	}
	if q.AdminOnly {
		cand.Recommendation = adminOnlyQuestionRecommendation
	}
	deriveRecord(&cand)
	if i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool {
		return x.ID == cand.ID || sameSubject(x.Subject, cand.Subject)
	}); i >= 0 {
		if s.Escalations[i].IsTriaging() {
			s.Escalations[i].Disposition = EscalationDispositionNeedsDecision
			s.Escalations[i].UpdatedAt = now
		}
		if q.AdminOnly && s.Escalations[i].Recommendation == "" {
			s.Escalations[i].Recommendation = cand.Recommendation
			s.Escalations[i].UpdatedAt = now
		}
		return s.Escalations[i].ID
	}
	s.Escalations = append(s.Escalations, cand)
	return cand.ID
}

// ReopenQuestionEscalation reopens an open answered escalation tied to
// questionID back to needs_decision with whatChanged and recommendation while
// preserving its existing answer and attribution.
func (e *EscalationStore) ReopenQuestionEscalation(ctx context.Context, questionID, whatChanged, recommendation string) (EscalationRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, false, err
	}
	questionID = strings.TrimSpace(questionID)
	if questionID == "" {
		return EscalationRecord{}, false, nil
	}
	whatChanged = scrubEscalationText(strings.TrimSpace(whatChanged), maxEscalationFieldBytes)
	recommendation = scrubEscalationText(strings.TrimSpace(recommendation), maxEscalationRecommendationBytes)
	now := e.now()
	var rec EscalationRecord
	reopened := false
	if _, err := e.update(func(s *RuntimeState) {
		idx := -1
		for _, key := range sortedKeys(s.PromptPanes) {
			p := s.PromptPanes[key]
			if p.Kind != promptKindQuestion || p.QuestionID != questionID || p.EscalationID == "" {
				continue
			}
			if i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == p.EscalationID && x.IsAnswered() }); i >= 0 {
				idx = i
				break
			}
		}
		if idx < 0 {
			idx = slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool {
				return x.Flow == QuestionWakeFlow && x.Target == questionID && x.IsAnswered()
			})
		}
		if idx < 0 {
			return
		}
		r := &s.Escalations[idx]
		r.Disposition = EscalationDispositionNeedsDecision
		if whatChanged != "" {
			r.WhatChanged = whatChanged
		}
		if recommendation != "" {
			r.Recommendation = recommendation
		}
		r.UpdatedAt = now
		rec = *r
		reopened = true
	}); err != nil {
		return EscalationRecord{}, false, err
	}
	return rec, reopened, nil
}
