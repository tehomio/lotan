package hubserver

import (
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// EscalationCheckGrace is how long a new or worsened sev1 escalation waits for
// the hub's check of its cause before it counts as needs-you anyway: the check
// fails open, so a sev1 is never hidden because the check is slow or broken.
const EscalationCheckGrace = 15 * time.Second

// Escalation dispositions the hub counts by.
const (
	escDispNeedsDecision = "needs_decision"
	escDispParked        = "parked"
	escDispTriaging      = "triaging"
	escDispAnswered      = "answered"
	escSeveritySev1      = "sev1"
)

// needsYouCandidate reports whether e is a needs-you candidate before the
// check: needs_decision (or the legacy empty disposition), and either sev1 (or
// the empty severity of an older runner, counted fail safe) or an owner-only
// decision (supervisorflows.IsOwnerDecisionKind), and not answered.
func needsYouCandidate(e *hubpb.SupervisorEscalation) bool {
	switch e.GetDisposition() {
	case "", escDispNeedsDecision:
	default:
		return false
	}
	switch e.GetSeverity() {
	case "", escSeveritySev1:
		return true
	}
	return supervisorflows.IsOwnerDecisionKind(e.GetFlow(), e.GetKind(), e.GetSuggestedAction())
}

// SetOnNewSev1 sets the hook told of every new or worsened needs-you candidate
// a runtime push brings (normally StaleReconciler.CheckOne, which confirms or
// closes it and stamps the check). The hook runs on its own goroutine, never
// under the registry lock, since checking may relay a command back to the
// supervisor whose push is being stored. nil disables it.
func (r *Registry) SetOnNewSev1(hook func(supervisorID string, e *hubpb.SupervisorEscalation)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onNewSev1 = hook
}

// trackChecksLocked updates sv's per-escalation check state for the runtime
// state st just pushed: a check entry per open escalation (others dropped),
// with since re-armed for a new or worsened needs-you candidate. It returns
// those new or worsened candidates.
func (r *Registry) trackChecksLocked(sv *supervisor, st *hubpb.SupervisorRuntimeState, now time.Time) []*hubpb.SupervisorEscalation {
	prev := sv.checks
	sv.checks = make(map[string]*escalationCheck, len(st.GetEscalations()))
	var fresh []*hubpb.SupervisorEscalation
	for _, e := range st.GetEscalations() {
		c := prev[e.GetId()]
		if c == nil {
			c = &escalationCheck{}
		}
		sv.checks[e.GetId()] = c
		if !needsYouCandidate(e) {
			c.since, c.whatChanged = time.Time{}, e.GetWhatChanged()
			continue
		}
		if c.since.IsZero() || c.whatChanged != e.GetWhatChanged() {
			c.since, c.whatChanged, c.checkedAt = now, e.GetWhatChanged(), time.Time{}
			fresh = append(fresh, proto.CloneOf(e))
		}
	}
	return fresh
}

// MarkEscalationChecked records that the hub confirmed, at at, that the cause
// of the supervisor's open escalation escalationID still holds. It stamps
// checked_at, and a needs-you candidate waiting on its check counts as
// needs-you from then on; when the needs-you state differs from the one last
// published, the supervisor's subscribers get the stamped state and
// ChangeSupervisors is published. An
// unknown supervisor or escalation is ignored.
func (r *Registry) MarkEscalationChecked(supervisorID, escalationID string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[supervisorID]
	if sv == nil || sv.runtime == nil {
		return
	}
	c := sv.checks[escalationID]
	if c == nil {
		return
	}
	now := r.now()
	if at.After(c.checkedAt) {
		c.checkedAt = at
	}
	if r.syncNeedsYouLocked(sv, now) {
		r.publishLocked(Change{Kind: ChangeSupervisors})
		r.publishSupervisorLocked(supervisorID, SupervisorUpdate{State: r.stampedRuntimeLocked(sv, now)})
	}
}

// syncNeedsYouLocked records each of sv's escalations' needs-you state at now
// as published and reports whether any differs from what was last published:
// the caller then publishes the stamped state. A sev1 whose check grace ran
// out with no push is caught here, by MarkEscalationChecked or Sweep.
func (r *Registry) syncNeedsYouLocked(sv *supervisor, now time.Time) (changed bool) {
	for _, c := range sv.checks {
		if ny := escalationNeedsYou(c, now); ny != c.published {
			c.published, changed = ny, true
		}
	}
	return changed
}

// escalationNeedsYou reports whether a needs-you candidate with check state c
// counts as needs-you at now: its check confirmed the cause after it became a
// candidate, or the grace passed without one (fail open).
func escalationNeedsYou(c *escalationCheck, now time.Time) bool {
	if c == nil || c.since.IsZero() {
		return false
	}
	return !c.checkedAt.Before(c.since) || now.Sub(c.since) >= EscalationCheckGrace
}

// stampedRuntimeLocked is a copy of sv's runtime state with checked_at and
// needs_you set on every open escalation from the hub's check state.
func (r *Registry) stampedRuntimeLocked(sv *supervisor, now time.Time) *hubpb.SupervisorRuntimeState {
	st := proto.CloneOf(sv.runtime)
	for _, e := range st.GetEscalations() {
		c := sv.checks[e.GetId()]
		e.CheckedAt, e.NeedsYou = "", false
		if c == nil {
			// Not tracked (should not happen): fail open for a candidate.
			e.NeedsYou = needsYouCandidate(e)
			continue
		}
		e.CheckedAt = formatTime(c.checkedAt)
		e.NeedsYou = needsYouCandidate(e) && escalationNeedsYou(c, now)
	}
	return st
}

// escalationCounts are a supervisor's escalation counts as SupervisorInfo
// reports them.
type escalationCounts struct {
	open, parked, triaging, needsYou, digest int
}

// countEscalations counts a stamped runtime state: open is every
// needs_decision escalation; needsYou the stamped needs-you ones; digest every
// open escalation that is neither needs-you nor triaging (non-sev1 decisions,
// answered, parked, and a sev1 still waiting on its check) plus the recently
// closed ones.
func countEscalations(st *hubpb.SupervisorRuntimeState) escalationCounts {
	var n escalationCounts
	for _, e := range st.GetEscalations() {
		switch e.GetDisposition() {
		case escDispParked:
			n.parked++
		case escDispTriaging:
			n.triaging++
			continue
		case escDispAnswered:
		default:
			n.open++
		}
		if e.GetNeedsYou() {
			n.needsYou++
		} else {
			n.digest++
		}
	}
	n.digest += len(st.GetRecentlyClosed())
	return n
}
