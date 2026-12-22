package supervisorrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
// (Repo equal or either empty), so a supervisor that records instead of
// updating cannot duplicate a seeded card; otherwise it creates an untracked
// record keyed Flow|Kind|Repo|Target. Non-empty fields overwrite; the record's
// Repo is set only while it is empty. created reports a new record.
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
	_, err = e.Store.Update(func(s *RuntimeState) {
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool {
			return x.Flow == f.Flow && x.Kind == f.Kind && x.Target == f.Target &&
				(x.Repo == f.Repo || x.Repo == "" || f.Repo == "")
		})
		if i < 0 {
			key := supervisorflows.Scrub(strings.Join([]string{f.Flow, f.Kind, f.Repo, f.Target}, "|"), maxEscalationFieldBytes)
			s.Escalations = append(s.Escalations, EscalationRecord{
				ID: EscalationID(key), DedupKey: key, Flow: f.Flow, Kind: f.Kind, Repo: f.Repo, Target: f.Target,
				Summary: f.Summary, Diagnosis: f.Diagnosis, Recommendation: f.Recommendation,
				SuggestedAction: f.SuggestedAction, ClientID: f.ClientID, RunID: f.RunID, BeadID: f.BeadID,
				Disposition: EscalationDispositionNeedsDecision,
				CreatedAt:   now, UpdatedAt: now,
			})
			rec, created = s.Escalations[len(s.Escalations)-1], true
			return
		}
		r := &s.Escalations[i]
		if r.Repo == "" {
			r.Repo = f.Repo
		}
		f.apply(r)
		r.UpdatedAt = now
		rec = *r
	})
	if err != nil {
		return EscalationRecord{}, false, err
	}
	return rec, created, nil
}

// Update applies the non-empty Summary, Diagnosis, Recommendation,
// SuggestedAction, ClientID, RunID and BeadID to the open escalation id, and
// with Escalate promotes a triaging escalation to needs_decision (any other
// disposition is kept). It never changes Flow, Kind, Repo or Target. With
// none of them set it is ErrInvalidEscalation; an id that is not open is
// ErrUnknownEscalation.
func (e *EscalationStore) Update(ctx context.Context, id string, f EscalationFields) (EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, err
	}
	f = f.scrubbed()
	if err := validEscalationAction(f.SuggestedAction); err != nil {
		return EscalationRecord{}, err
	}
	if f.Summary == "" && f.Diagnosis == "" && f.Recommendation == "" && f.SuggestedAction == "" &&
		f.ClientID == "" && f.RunID == "" && f.BeadID == "" && !f.Escalate {
		return EscalationRecord{}, fmt.Errorf("%w: nothing to update", ErrInvalidEscalation)
	}
	now := e.now()
	var rec EscalationRecord
	found := false
	if _, err := e.Store.Update(func(s *RuntimeState) {
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id })
		if i < 0 {
			return
		}
		found = true
		f.apply(&s.Escalations[i])
		if f.Escalate && s.Escalations[i].IsTriaging() {
			s.Escalations[i].Disposition = EscalationDispositionNeedsDecision
		}
		s.Escalations[i].UpdatedAt = now
		rec = s.Escalations[i]
	}); err != nil {
		return EscalationRecord{}, err
	}
	if !found {
		return EscalationRecord{}, fmt.Errorf("%w: %s", ErrUnknownEscalation, id)
	}
	return rec, nil
}

// Park moves open escalation id to the parked disposition with scrubbed,
// bounded reason and resumeCondition. ParkedAt is stamped on the first park and
// preserved if already set. An id that is not open is ErrUnknownEscalation.
func (e *EscalationStore) Park(ctx context.Context, id, reason, resumeCondition string) (EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, err
	}
	reason = scrubEscalationText(reason, maxEscalationFieldBytes)
	resumeCondition = scrubEscalationText(resumeCondition, maxEscalationFieldBytes)
	now := e.now()
	var rec EscalationRecord
	found := false
	if _, err := e.Store.Update(func(s *RuntimeState) {
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id })
		if i < 0 {
			return
		}
		found = true
		r := &s.Escalations[i]
		r.Disposition = EscalationDispositionParked
		r.ParkedReason = reason
		r.ResumeCondition = resumeCondition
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
	return rec, nil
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
	if _, err := e.Store.Update(func(s *RuntimeState) {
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

// Resolve removes the open escalation id and returns it; an id that is not
// open is ErrUnknownEscalation.
func (e *EscalationStore) Resolve(ctx context.Context, id string) (EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, err
	}
	var rec EscalationRecord
	found := false
	if _, err := e.Store.Update(func(s *RuntimeState) {
		i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id })
		if i < 0 {
			return
		}
		found, rec = true, s.Escalations[i]
		s.Escalations = slices.Delete(s.Escalations, i, i+1)
	}); err != nil {
		return EscalationRecord{}, err
	}
	if !found {
		return EscalationRecord{}, fmt.Errorf("%w: %s", ErrUnknownEscalation, id)
	}
	return rec, nil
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
	return f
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
	case "", EscalationActionClearExhausted, EscalationActionReply, EscalationActionCloseBead:
		return nil
	}
	return fmt.Errorf("%w: action must be %s, %s or %s", ErrInvalidEscalation,
		EscalationActionClearExhausted, EscalationActionReply, EscalationActionCloseBead)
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

// seedEscalation opens the escalation for exception e inside a runtime-state
// update, unless one with its id is already open (so the supervisor's diagnosis
// survives a restart re-wake). A non-zero triageDeadline opens it triaging,
// failing open at that deadline unless delivered sooner. It returns the
// escalation id.
func seedEscalation(s *RuntimeState, e supervisorflows.WakeException, tracked bool, now, triageDeadline time.Time) string {
	id := EscalationID(e.DedupKey)
	if slices.ContainsFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id }) {
		return id
	}
	clientID, runID, beadID := e.Refs()
	rec := EscalationRecord{
		ID: id, DedupKey: e.DedupKey, Flow: e.Flow, Kind: e.Kind, Repo: e.Repo, Target: e.Target,
		Summary:  scrubEscalationText(e.Summary, maxEscalationSummaryBytes),
		ClientID: clientID, RunID: runID, BeadID: beadID, Tracked: tracked,
		Disposition: EscalationDispositionNeedsDecision,
		CreatedAt:   now.UTC(), UpdatedAt: now.UTC(),
	}
	if !triageDeadline.IsZero() {
		rec.Disposition = EscalationDispositionTriaging
		rec.TriageDeadlineAt = triageDeadline.UTC()
	}
	if e.Severity == supervisorflows.WakeApproval {
		rec.SuggestedAction = EscalationActionReply
	}
	s.Escalations = append(s.Escalations, rec)
	return id
}

// resolveDecidedEscalations removes every open escalation an operator decision
// on approval card approvalID settles, and returns the removed ones: the
// escalation about the card itself (Target is the approval id), the one about
// the card's target in the same repository (targetRef, a leading "#" ignored),
// and the one about the card's bead. Empty arguments match nothing.
func resolveDecidedEscalations(s *RuntimeState, approvalID, repo, targetRef, bead string) []EscalationRecord {
	norm := func(t string) string { return strings.TrimPrefix(strings.TrimSpace(t), "#") }
	targetRef = norm(targetRef)
	var closed []EscalationRecord
	s.Escalations = slices.DeleteFunc(s.Escalations, func(x EscalationRecord) bool {
		sameRepo := x.Repo == "" || repo == "" || x.Repo == repo
		match := (approvalID != "" && x.Target == approvalID) ||
			(targetRef != "" && sameRepo && norm(x.Target) == targetRef) ||
			(bead != "" && sameRepo && x.BeadID == bead)
		if match {
			closed = append(closed, x)
		}
		return match
	})
	return closed
}

// pruneEscalations removes every tracked escalation of flow whose dedup key the
// flow's latest successful run, rep, no longer emitted, and returns the
// removed ones. One of a repository the run could not observe is kept.
func pruneEscalations(s *RuntimeState, flow string, rep supervisorflows.FlowReport) []EscalationRecord {
	if !rep.Observed("") {
		return nil
	}
	var closed []EscalationRecord
	s.Escalations = slices.DeleteFunc(s.Escalations, func(x EscalationRecord) bool {
		if x.Tracked && x.Flow == flow && !rep.Emitted[x.DedupKey] && rep.Observed(x.Repo) {
			closed = append(closed, x)
			return true
		}
		return false
	})
	return closed
}

// upsertQuestionEscalation opens, inside a runtime-state update, the
// needs_decision escalation a headless runner raises for pending question q
// in place of an operator prompt pane, with reason as its diagnosis, and
// returns its id. An open one with the same id is promoted to needs_decision
// and kept otherwise.
func upsertQuestionEscalation(s *RuntimeState, q PendingQuestion, reason string, now time.Time) string {
	repo := scrubEscalationText(q.RepoID, maxEscalationFieldBytes)
	target := scrubEscalationText(q.QuestionID, maxEscalationFieldBytes)
	key := supervisorflows.Scrub(strings.Join([]string{QuestionWakeFlow, QuestionWakeKind, repo, target}, "|"), maxEscalationFieldBytes)
	id := EscalationID(key)
	if i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id }); i >= 0 {
		if s.Escalations[i].IsTriaging() {
			s.Escalations[i].Disposition = EscalationDispositionNeedsDecision
			s.Escalations[i].UpdatedAt = now
		}
		return id
	}
	s.Escalations = append(s.Escalations, EscalationRecord{
		ID: id, DedupKey: key, Flow: QuestionWakeFlow, Kind: QuestionWakeKind, Repo: repo, Target: target,
		Summary:         scrubEscalationText("Worker question awaits an operator reply: "+q.Question, maxEscalationSummaryBytes),
		Diagnosis:       scrubEscalationText(reason, maxEscalationDiagnosisBytes),
		SuggestedAction: EscalationActionReply,
		ClientID:        scrubEscalationText(q.ClientID, maxEscalationFieldBytes),
		RunID:           scrubEscalationText(q.RunID, maxEscalationFieldBytes),
		BeadID:          scrubEscalationText(q.BeadID, maxEscalationFieldBytes),
		Disposition:     EscalationDispositionNeedsDecision,
		CreatedAt:       now, UpdatedAt: now,
	})
	return id
}
