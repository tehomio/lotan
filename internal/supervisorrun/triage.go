package supervisorrun

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Two-phase triage. A judgeable server wake opens its escalation as
// "triaging" (hidden from the operator) and wakes the LLM to verify it. The
// record fails open to needs_decision when its deadline passes, when its wake
// cannot be delivered, or when the harness is down; the LLM settles it sooner
// by resolving or parking it, or promotes it with `escalation update
// --escalate`. Until the wake is delivered the deadline is the queue-starvation
// backstop; delivery re-anchors it to the triage SLA. ExtendTriage moves a
// deadline once. Questions (question_triage.go) follow the same clock.

// Triage SLA defaults, used when the [supervisor.runtime] key is unset.
const (
	// DefaultTriageTimeout is the delivery-anchored triage SLA.
	DefaultTriageTimeout = 240 * time.Second
	// DefaultTriageMaxQueueWait is the queue-starvation backstop of a triage
	// wake that has not been delivered.
	DefaultTriageMaxQueueWait = 600 * time.Second
	// DefaultTriageExtend is how far one ExtendTriage moves a deadline.
	DefaultTriageExtend = 180 * time.Second
)

// Flow and kind of the Hub's pushed worker-question wake.
const (
	QuestionWakeFlow = "question"
	QuestionWakeKind = "worker-question"
)

// Errors of ExtendTriage.
var (
	// ErrTriageAlreadyExtended: the triage was extended once already.
	ErrTriageAlreadyExtended = errors.New("supervisorrun: triage already extended")
	// ErrNotTriaging: the escalation or question is no longer in triage.
	ErrNotTriaging = errors.New("supervisorrun: not in triage")
)

// JudgeableWakeKinds are the server wake kinds the supervisor LLM verifies
// before the operator is paged. Closeout's non-blocking Release Please CI-wait
// variant of release-failed is handled separately in judgeableWake so actual
// release failures (such as self_release's release-failed) open untriaged.
var JudgeableWakeKinds = []string{
	supervisorflows.WakeNonTransientExhaustion,
	supervisorflows.WakeEpicWedged,
	supervisorflows.WakeBranchResetExhausted,
	"deploy-failed", // hubsupervisor.WakeDeployFailed, a heavy import
	"blocked-run",
}

func judgeableWake(e supervisorflows.WakeException) bool {
	if slices.Contains(JudgeableWakeKinds, e.Kind) {
		return true
	}
	return isCloseoutPendingReleaseWake(e)
}

// isCloseoutPendingReleaseWake reports whether e is closeout's non-blocking
// Release Please CI-wait variant of release-failed. Only this pending/unknown
// CI-wait variant is triaged; actual release failures (including self_release's
// release-failed and closeout's blocking failure/hang wakes) open untriaged.
func isCloseoutPendingReleaseWake(e supervisorflows.WakeException) bool {
	if e.Flow != supervisorflows.CloseoutFlowName || e.Kind != supervisorflows.WakeReleaseFailed {
		return false
	}
	if blocking, _ := e.Facts[supervisorflows.FactBlocking].(bool); blocking {
		return false
	}
	ci, _ := e.Facts["ci_state"].(string)
	return ci == string(model.CiPending) || ci == string(model.CiUnknown)
}

// TriageTarget names what ExtendTriage extended.
const (
	TriageTargetEscalation = "escalation"
	TriageTargetQuestion   = "question"
)

// TriageExtension is the outcome of ExtendTriage.
type TriageExtension struct {
	ID string `json:"id"`
	// Target is "escalation" or "question".
	Target     string    `json:"target"`
	DeadlineAt time.Time `json:"deadline_at"`
	Extended   bool      `json:"extended"`
}

// ExtendTriage moves the triage deadline of the triaging escalation id, or of
// the question in triage with question id id, by by (DefaultTriageExtend when
// not positive). It extends at most once: a second call is
// ErrTriageAlreadyExtended and changes nothing. An escalation or question no
// longer in triage is ErrNotTriaging; an unknown id is ErrUnknownEscalation.
func (e *EscalationStore) ExtendTriage(ctx context.Context, id string, by time.Duration) (TriageExtension, error) {
	if err := ctx.Err(); err != nil {
		return TriageExtension{}, err
	}
	if by <= 0 {
		by = DefaultTriageExtend
	}
	now := e.now()
	extend := func(deadline time.Time) time.Time {
		if deadline.IsZero() {
			deadline = now
		}
		return deadline.Add(by).UTC()
	}
	var (
		out  TriageExtension
		oerr error
	)
	_, err := e.Store.Update(func(s *RuntimeState) {
		if i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id }); i >= 0 {
			r := &s.Escalations[i]
			switch {
			case !r.IsTriaging():
				oerr = fmt.Errorf("%w: escalation %s is %s", ErrNotTriaging, id, r.EffectiveDisposition())
			case r.TriageExtended:
				oerr = fmt.Errorf("%w: escalation %s", ErrTriageAlreadyExtended, id)
			default:
				r.TriageDeadlineAt, r.TriageExtended, r.UpdatedAt = extend(r.TriageDeadlineAt), true, now
				out = TriageExtension{ID: id, Target: TriageTargetEscalation, DeadlineAt: r.TriageDeadlineAt, Extended: true}
			}
			return
		}
		for _, key := range sortedKeys(s.PromptPanes) {
			rec := s.PromptPanes[key]
			if rec.Kind != promptKindQuestion || rec.QuestionID != id {
				continue
			}
			switch {
			case !inTriage(rec) || rec.Escalated:
				oerr = fmt.Errorf("%w: question %s", ErrNotTriaging, id)
			case rec.TriageExtended:
				oerr = fmt.Errorf("%w: question %s", ErrTriageAlreadyExtended, id)
			default:
				rec.TriageDeadlineAt, rec.TriageExtended = extend(rec.triageDeadline()), true
				s.PromptPanes[key] = rec
				out = TriageExtension{ID: id, Target: TriageTargetQuestion, DeadlineAt: rec.TriageDeadlineAt, Extended: true}
			}
			return
		}
		oerr = fmt.Errorf("%w: %s", ErrUnknownEscalation, id)
	})
	if err != nil {
		return TriageExtension{}, err
	}
	if oerr != nil {
		return TriageExtension{}, oerr
	}
	return out, nil
}

// triageTimeout is the delivery-anchored SLA of a judgeable wake; 0 means
// triage is off and such a wake pages at once.
func (r *Runner) triageTimeout() time.Duration {
	return time.Duration(max(r.cfg.Runtime.TriageTimeoutSeconds, 0)) * time.Second
}

// triageQueueWait is the queue-starvation backstop of an undelivered triage
// wake.
func (r *Runner) triageQueueWait() time.Duration {
	if s := r.cfg.Runtime.TriageMaxQueueWaitSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return DefaultTriageMaxQueueWait
}

// triageExtend is how far one extension moved a deadline; a delivery that
// re-anchors an extended deadline keeps the extension.
func (r *Runner) triageExtend() time.Duration {
	if s := r.cfg.Runtime.TriageExtendSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return DefaultTriageExtend
}

// triageSeedDeadline is the initial (queue backstop) deadline of a new
// escalation for e, or zero when it must page at once: e is not judgeable,
// it is sev1, triage is off, or the LLM is down.
func (r *Runner) triageSeedDeadline(e supervisorflows.WakeException, now time.Time) time.Time {
	if !judgeableWake(e) || supervisorflows.IsOwnerDecisionKind(e.Flow, e.Kind, wakeSuggestedAction(e)) || r.triageTimeout() <= 0 || !r.driverUp {
		return time.Time{}
	}
	if sev, _, _ := supervisorflows.Classify(e.Flow, e.Kind, e.Severity, e.Facts); sev == supervisorflows.Sev1 {
		return time.Time{}
	}
	return now.Add(r.triageQueueWait())
}

// markTriageDelivered anchors the deadlines of the escalations and questions
// whose triage wakes were just delivered, on their first delivery only, so a
// re-delivery after a restart never stretches the SLA.
func (r *Runner) markTriageDelivered(escalations, questions []string) {
	if len(escalations) == 0 && len(questions) == 0 {
		return
	}
	now := r.clock.Now().UTC()
	r.update(func(s *RuntimeState) {
		for i := range s.Escalations {
			x := &s.Escalations[i]
			if !slices.Contains(escalations, x.ID) || !x.IsTriaging() || !x.TriageDeliveredAt.IsZero() {
				continue
			}
			x.TriageDeliveredAt = now
			x.TriageDeadlineAt = now.Add(r.triageTimeout())
			if x.TriageExtended {
				x.TriageDeadlineAt = x.TriageDeadlineAt.Add(r.triageExtend())
			}
		}
		for _, key := range questions {
			rec, ok := s.PromptPanes[key]
			if !ok || !inTriage(rec) || !rec.TriageDeliveredAt.IsZero() {
				continue
			}
			rec.TriageDeliveredAt = now
			rec.TriageDeadlineAt = now.Add(r.cfg.Prompts.triageTimeout())
			if rec.TriageExtended {
				rec.TriageDeadlineAt = rec.TriageDeadlineAt.Add(r.triageExtend())
			}
			s.PromptPanes[key] = rec
		}
	})
}

// reconcileTriage fails open every triaging escalation that is overdue, or
// every one when the LLM is down. It writes the state only when something
// changes.
func (r *Runner) reconcileTriage() {
	st := r.load()
	now := r.clock.Now()
	due := map[string]string{}
	expiredPark := false
	for _, e := range st.Escalations {
		if reason := r.escalationTriageOver(e, now); reason != "" {
			due[e.ID] = reason
		}
		if e.IsParked() && !e.ParkedUntil.IsZero() && !now.Before(e.ParkedUntil) {
			expiredPark = true
		}
	}
	r.failOpenTriage(due)
	if expiredPark {
		r.update(func(s *RuntimeState) {
			reopenExpiredParks(s, now)
		})
	}
}

// escalationTriageOver returns why triaging escalation e must reach the
// operator now, or "" while the LLM still owns it.
func (r *Runner) escalationTriageOver(e EscalationRecord, now time.Time) string {
	switch {
	case !e.IsTriaging():
		return ""
	case !r.driverUp:
		return "supervisor LLM unavailable"
	case e.TriageDeadlineAt.IsZero():
		return "no triage deadline"
	case now.Before(e.TriageDeadlineAt):
		return ""
	case e.TriageDeliveredAt.IsZero():
		return "triage wake not delivered within the queue backstop"
	}
	return "not triaged within the deadline"
}

// failOpenAllTriage promotes every triaging escalation, for reason.
func (r *Runner) failOpenAllTriage(reason string) {
	due := map[string]string{}
	for _, e := range r.load().Escalations {
		if e.IsTriaging() {
			due[e.ID] = reason
		}
	}
	r.failOpenTriage(due)
}

// failOpenTriage promotes the triaging escalations in due (id to reason) to
// needs_decision, recording the reason as the diagnosis when the LLM left
// none.
func (r *Runner) failOpenTriage(due map[string]string) {
	if len(due) == 0 {
		return
	}
	now := r.clock.Now().UTC()
	var promoted []string
	r.update(func(s *RuntimeState) {
		for i := range s.Escalations {
			x := &s.Escalations[i]
			reason, ok := due[x.ID]
			if !ok || !x.IsTriaging() {
				continue
			}
			x.Disposition = EscalationDispositionNeedsDecision
			if x.Diagnosis == "" {
				x.Diagnosis = "Supervisor triage did not finish (" + reason + "); verify and decide."
			}
			x.UpdatedAt = now
			promoted = append(promoted, x.ID+" ("+reason+")")
		}
	})
	for _, p := range promoted {
		r.cfg.Logf("triage: escalation %s failed open to the operator", p)
	}
}
