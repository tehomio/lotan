package supervisorrun

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Answer memory (design decision 6). An operator's answer to an escalation
// ("I reboot it myself") marks it answered and is remembered by subject in
// RuntimeState.Answers with the state it answered. A later wake or record on
// that subject stays quiet unless supervisorflows.Worse says the state got
// worse, which reopens it needs_decision with WhatChanged. The memory outlives
// a dismissal and is forgotten by a cause_gone close or after answerTTL.

// maxAnswerBytes bounds an operator answer.
const maxAnswerBytes = 1024

// Answer records the operator's answer text to open escalation id: the
// record turns "answered" (quiet, in the digest) with Answer and AnsweredAt,
// and its subject's answer memory is replaced by this answer and the
// record's current state. choreBead, when set, is kept with the memory as
// metadata. actor and role name who answered, as the Hub authenticated them
// (both empty for a local, trusted answer); they are kept, scrubbed and
// bounded, on the record and the memory, and a role that is neither empty nor
// admin marks the answer information only. An empty text, or one over maxAnswerBytes (1 KiB) once trimmed, is
// ErrInvalidEscalation; an id that is not open is ErrUnknownEscalation.
func (e *EscalationStore) Answer(ctx context.Context, id, text, choreBead, actor, role string) (EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return EscalationRecord{}, err
	}
	text = strings.TrimSpace(text)
	if len(text) > maxAnswerBytes {
		// Refused, never cut: the hub refuses the same text with 413.
		return EscalationRecord{}, fmt.Errorf("%w: an answer text is at most %d bytes (got %d)", ErrInvalidEscalation, maxAnswerBytes, len(text))
	}
	text = scrubEscalationText(text, maxAnswerBytes)
	if text == "" {
		return EscalationRecord{}, fmt.Errorf("%w: an answer text is required", ErrInvalidEscalation)
	}
	choreBead = scrubEscalationText(strings.TrimSpace(choreBead), maxEscalationFieldBytes)
	actor = scrubEscalationText(strings.TrimSpace(actor), maxEscalationFieldBytes)
	role = scrubEscalationText(strings.TrimSpace(role), maxEscalationFieldBytes)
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
		subject := r.Subject
		if subject == "" {
			subject = r.ID
		}
		effActor, effRole := actor, role
		if effActor == "" && effRole == "" {
			effActor, effRole = r.AnsweredBy, r.AnswerRole
			if effActor == "" && effRole == "" {
				if mem, ok := answerFor(s, subject); ok {
					effActor, effRole = mem.Actor, mem.Role
				}
			}
		}
		r.Disposition, r.Answer, r.AnsweredAt, r.WhatChanged, r.UpdatedAt = EscalationDispositionAnswered, text, now, "", now
		r.AnsweredBy, r.AnswerRole, r.AnswerInformationOnly = effActor, effRole, answerInformationOnly(effRole)
		if s.Answers == nil {
			s.Answers = map[string]AnswerMemory{}
		}
		s.Answers[subject] = AnswerMemory{
			EscalationID: r.ID, Text: text, AnsweredAt: now, Actor: effActor, Role: effRole, Snapshot: r.snapshot(),
			Cause: r.Cause, ChoreBead: choreBead, ExpiresAt: now.Add(answerTTL),
		}
		rec = *r
	}); err != nil {
		return EscalationRecord{}, err
	}
	if !found {
		return EscalationRecord{}, fmt.Errorf("%w: %s", ErrUnknownEscalation, id)
	}
	return rec, nil
}

// answererAdmin is the role whose escalation answers may steer the supervisor
// like an admin message; it matches the Hub's admin role.
const answererAdmin = "admin"

// isAdminAnswerer reports whether role answers as an admin: admin in any case
// and spacing, or empty (an older Hub, no Hub, or legacy state).
func isAdminAnswerer(role string) bool {
	role = strings.TrimSpace(role)
	return role == "" || strings.EqualFold(role, answererAdmin)
}

// answerInformationOnly reports whether an answer from role is information
// only: any role but admin (or none) authorizes no privileged action.
func answerInformationOnly(role string) bool { return !isAdminAnswerer(role) }

// applyAnswerMemory copies mem's answer, answerer and role onto r, as when the
// memory reattaches to a new or reopened record.
func applyAnswerMemory(r *EscalationRecord, mem AnswerMemory) {
	r.Answer, r.AnsweredAt = mem.Text, mem.AnsweredAt
	r.AnsweredBy, r.AnswerRole, r.AnswerInformationOnly = mem.Actor, mem.Role, answerInformationOnly(mem.Role)
}

// recordFacts returns r's classification facts in supervisorflows fact form.
func recordFacts(r EscalationRecord) map[string]any {
	f := map[string]any{}
	if len(r.AtRisk) > 0 {
		f[supervisorflows.FactAtRisk] = r.AtRisk
	}
	if r.Blocking {
		f[supervisorflows.FactBlocking] = true
	}
	if r.AlertSeverity != "" {
		f[supervisorflows.FactAlertSeverity] = r.AlertSeverity
	}
	if r.AlertState != "" {
		f[supervisorflows.FactAlertState] = r.AlertState
	}
	if r.ConditionRank != 0 {
		f[supervisorflows.FactConditionRank] = r.ConditionRank
	}
	if r.Impact != "" {
		f[supervisorflows.FactImpact] = r.Impact
	}
	if r.BeadID != "" {
		f[supervisorflows.FactBead] = r.BeadID
	}
	if r.SuggestedAction != "" {
		f[supervisorflows.FactSuggestedAction] = r.SuggestedAction
	}
	if r.Cause != "" {
		f[supervisorflows.FactCause] = r.Cause
	}
	if r.StorageFault {
		f[supervisorflows.FactStorageFault] = true
	}
	return f
}

// snapshot is r's state as supervisorflows.Worse compares it.
func (e EscalationRecord) snapshot() supervisorflows.Snapshot {
	return supervisorflows.NewSnapshot(e.Severity, e.AtRisk, recordFacts(e))
}

// classifyRecord re-derives r's Severity, AtRisk and Impact from its facts;
// a sev1 never stays triaging. A sev1 with no classification fact (a legacy
// record held sev1 on load, see deriveLegacy) stays sev1 until a write gives
// it facts: with nothing to judge by, the hub keeps showing it.
func classifyRecord(r *EscalationRecord) {
	facts := recordFacts(*r)
	if supervisorflows.IsStorageBackupFaultWake(r.Flow, r.Kind, facts) {
		r.StorageFault = true
		facts[supervisorflows.FactStorageFault] = true
	}
	sev, atRisk, impact := supervisorflows.Classify(r.Flow, r.Kind, "", facts)
	if r.Severity == supervisorflows.Sev1 && !hasClassificationFacts(*r) {
		sev = supervisorflows.Sev1
	}
	r.Severity, r.AtRisk = sev, scrubAtRisk(atRisk)
	r.AlertSeverity = strings.ToLower(strings.TrimSpace(r.AlertSeverity))
	r.AlertState = strings.ToLower(strings.TrimSpace(r.AlertState))
	if impact != "" {
		r.Impact = impact
	}
	promoteSev1(r)
}

// deriveRecord classifies r and fills its subject and, when unset, its cause.
func deriveRecord(r *EscalationRecord) {
	classifyRecord(r)
	facts := recordFacts(*r)
	r.Subject = scrubEscalationText(supervisorflows.Subject(r.Flow, r.Kind, r.Repo, r.Target, facts), maxEscalationFieldBytes)
	if r.Cause == "" {
		r.Cause = scrubEscalationText(supervisorflows.Cause(r.Flow, r.Kind, r.Repo, r.Target, facts), maxEscalationFieldBytes)
	}
}

// hasClassificationFacts reports whether r carries any fact Classify judges
// by: at risk, blocking, storage fault, alert severity or state, or a
// condition rank.
func hasClassificationFacts(r EscalationRecord) bool {
	return len(r.AtRisk) > 0 || r.Blocking || r.StorageFault || r.AlertSeverity != "" || r.AlertState != "" || r.ConditionRank != 0
}

// deriveLegacy fills the severity and subject of a record an older binary
// wrote, leaving its disposition alone (a legacy triaging sev1 is promoted).
// An older binary stored no facts, so deriving would make every record sev2
// or sev3 and hide it from the operator: a legacy needs_decision record that
// is not a Renovate one stays sev1 until a write classifies it again.
func deriveLegacy(r *EscalationRecord) {
	if r.Severity == "" {
		classifyRecord(r)
		renovate := r.Flow == supervisorflows.RenovateFlowName || strings.HasPrefix(r.Kind, "renovate-")
		if r.NeedsDecision() && !renovate && !hasClassificationFacts(*r) {
			r.Severity = supervisorflows.Sev1
		}
	}
	if r.Subject == "" {
		r.Subject = scrubEscalationText(supervisorflows.Subject(r.Flow, r.Kind, r.Repo, r.Target, recordFacts(*r)), maxEscalationFieldBytes)
	}
}

// promoteSev1 moves a triaging sev1 to needs_decision: a sev1 is raised at
// once.
func promoteSev1(r *EscalationRecord) {
	if r.Severity == supervisorflows.Sev1 && r.IsTriaging() {
		r.Disposition = EscalationDispositionNeedsDecision
	}
}

// reopenIfWorse reopens answered or parked record r as needs_decision, with
// WhatChanged, when its state is worse than the answered (or parked) one.
// before is r's state ahead of the change being applied: the baseline of a
// parked record, and of an answered one whose subject's answer memory is gone
// (expired or evicted), so a worse change still reopens it instead of
// comparing the new state with itself. A parked condition that gets worse is
// shown again at once: the park covered the state it was parked in.
func reopenIfWorse(s *RuntimeState, r *EscalationRecord, before supervisorflows.Snapshot) {
	switch {
	case r.IsAnswered():
		if worse, what := supervisorflows.Worse(answeredSnapshot(s, *r, before), r.snapshot()); worse {
			r.Disposition, r.WhatChanged = EscalationDispositionNeedsDecision, what
		}
	case r.IsParked():
		if worse, what := supervisorflows.Worse(before, r.snapshot()); worse {
			reopenParked(r, what)
		}
	}
}

// reopenParked returns parked record r to needs_decision with WhatChanged,
// clearing its parked metadata as Unpark does.
func reopenParked(r *EscalationRecord, what string) {
	r.Disposition, r.WhatChanged = EscalationDispositionNeedsDecision, what
	r.ParkedReason, r.ResumeCondition, r.ParkedAt = "", "", time.Time{}
	r.ParkedUntil, r.ParkedAckBy = time.Time{}, ""
}

// answeredSnapshot is the state the operator answered answered record r in:
// its subject's memory, else (memory expired or evicted) fallback, the
// record's state before the change being judged.
func answeredSnapshot(s *RuntimeState, r EscalationRecord, fallback supervisorflows.Snapshot) supervisorflows.Snapshot {
	if mem, ok := answerFor(s, r.Subject); ok {
		return mem.Snapshot
	}
	if mem, ok := s.Answers[r.ID]; ok {
		return mem.Snapshot
	}
	return fallback
}

// answerFor returns the answer memory of subject, matched as sameSubject.
func answerFor(s *RuntimeState, subject string) (AnswerMemory, bool) {
	if subject == "" {
		return AnswerMemory{}, false
	}
	if mem, ok := s.Answers[subject]; ok {
		return mem, true
	}
	for _, k := range slices.Sorted(maps.Keys(s.Answers)) {
		if sameSubject(k, subject) {
			return s.Answers[k], true
		}
	}
	return AnswerMemory{}, false
}

// forgetAnswers drops the answer memory of subject and of cause within repo.
// A cause carries no repository, so a cause match is limited to memories of
// the same repo (or where either side has none): one repo's cleared cause
// never forgets another repo's answer.
func forgetAnswers(s *RuntimeState, subject, repo, cause string) {
	maps.DeleteFunc(s.Answers, func(k string, a AnswerMemory) bool {
		if sameSubject(k, subject) {
			return true
		}
		if cause == "" || a.Cause != cause {
			return false
		}
		kRepo, _, _ := strings.Cut(k, "|")
		return repo == "" || kRepo == "" || kRepo == repo
	})
}

// sameSubject reports whether subjects a and b name the same thing: equal, or
// equal past the repository when one of them has none.
func sameSubject(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if !strings.HasPrefix(a, "|") && !strings.HasPrefix(b, "|") {
		return false
	}
	_, ra, okA := strings.Cut(a, "|")
	_, rb, okB := strings.Cut(b, "|")
	return okA && okB && ra == rb
}
