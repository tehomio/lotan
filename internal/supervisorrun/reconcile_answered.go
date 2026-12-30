package supervisorrun

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// BackingStateChecker reports whether an answered escalation's referenced
// approval card, deploy/release run, or bead has closed. A nil checker relies
// only on local RuntimeState (such as ResolvedApprovals). Each method returns
// (closed, reason, err); a non-nil error leaves the escalation open to retry.
type BackingStateChecker interface {
	ApprovalClosed(ctx context.Context, repo, approvalID string) (closed bool, reason string, err error)
	DeployRunClosed(ctx context.Context, repo, runID string) (closed bool, reason string, err error)
	BeadClosed(ctx context.Context, repo, beadID string) (closed bool, reason string, err error)
}

type backingRef struct {
	repo       string
	approvalID string
	runID      string
	beadID     string
}

func subjectIDForKind(subject, kind string) string {
	parts := strings.Split(subject, "|")
	if len(parts) == 3 && parts[1] == kind {
		return strings.TrimSpace(parts[2])
	}
	return ""
}

func escalationBackingRef(e EscalationRecord, resolvedApprovals map[string]ApprovalDecisionRecord) backingRef {
	ref := backingRef{repo: strings.TrimSpace(e.Repo)}

	// Approval card reference: Cause "approval:<id>", Subject "...|approval|<id>",
	// an approval-kind target, or a target already present in ResolvedApprovals.
	switch {
	case strings.HasPrefix(e.Cause, "approval:"):
		ref.approvalID = strings.TrimSpace(strings.TrimPrefix(e.Cause, "approval:"))
	case subjectIDForKind(e.Subject, "approval") != "":
		ref.approvalID = subjectIDForKind(e.Subject, "approval")
	case e.Kind == supervisorflows.DeployCardKind || strings.Contains(strings.ToLower(e.Kind), "approval"):
		ref.approvalID = strings.TrimSpace(e.Target)
	case strings.TrimSpace(e.Target) != "":
		if _, ok := resolvedApprovals[strings.TrimSpace(e.Target)]; ok {
			ref.approvalID = strings.TrimSpace(e.Target)
		}
	}

	// Deploy or release run reference: RunID, Cause "run:<id>" / "deploy:<id>",
	// or a release-run target (excluding PR targets like "#42").
	switch {
	case strings.TrimSpace(e.RunID) != "":
		ref.runID = strings.TrimSpace(e.RunID)
	case strings.HasPrefix(e.Cause, "run:"):
		ref.runID = strings.TrimSpace(strings.TrimPrefix(e.Cause, "run:"))
	case strings.HasPrefix(e.Cause, "deploy:"):
		ref.runID = strings.TrimSpace(strings.TrimPrefix(e.Cause, "deploy:"))
	case e.Flow == supervisorflows.ReleaseRunFlowName && strings.TrimSpace(e.Target) != "" && !strings.HasPrefix(strings.TrimSpace(e.Target), "#"):
		ref.runID = strings.TrimSpace(e.Target)
	}

	// Bead reference: BeadID, Cause "bead:<id>", or Subject "...|bead|<id>".
	switch {
	case strings.TrimSpace(e.BeadID) != "":
		ref.beadID = strings.TrimSpace(e.BeadID)
	case strings.HasPrefix(e.Cause, "bead:"):
		ref.beadID = strings.TrimSpace(strings.TrimPrefix(e.Cause, "bead:"))
	case subjectIDForKind(e.Subject, "bead") != "":
		ref.beadID = subjectIDForKind(e.Subject, "bead")
	}

	return ref
}

// closeAnsweredForApproval closes every open DispositionAnswered escalation
// referencing approvalID (in repo or with empty repo) as cause_gone.
func closeAnsweredForApproval(s *RuntimeState, approvalID, repo, reason string, now time.Time) []EscalationRecord {
	approvalID = strings.TrimSpace(approvalID)
	if approvalID == "" {
		return nil
	}
	reason = scrubEscalationText(cmp.Or(strings.TrimSpace(reason), "approval "+approvalID+" closed"), maxEscalationFieldBytes)
	return closeEscalationsWhere(s, func(x EscalationRecord) (bool, string) {
		if !x.IsAnswered() {
			return false, ""
		}
		sameRepo := x.Repo == "" || repo == "" || x.Repo == repo
		if !sameRepo {
			return false, ""
		}
		match := strings.TrimSpace(x.Target) == approvalID ||
			x.Cause == "approval:"+approvalID ||
			subjectIDForKind(x.Subject, "approval") == approvalID
		return match, reason
	}, true, now)
}

// closeAnsweredForRun closes every open DispositionAnswered escalation
// referencing deploy/release runID (in repo or with empty repo) as cause_gone.
func closeAnsweredForRun(s *RuntimeState, runID, repo, reason string, now time.Time) []EscalationRecord {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	reason = scrubEscalationText(cmp.Or(strings.TrimSpace(reason), "deploy run "+runID+" closed"), maxEscalationFieldBytes)
	return closeEscalationsWhere(s, func(x EscalationRecord) (bool, string) {
		if !x.IsAnswered() {
			return false, ""
		}
		sameRepo := x.Repo == "" || repo == "" || x.Repo == repo
		if !sameRepo {
			return false, ""
		}
		match := strings.TrimSpace(x.RunID) == runID ||
			x.Cause == "run:"+runID ||
			x.Cause == "deploy:"+runID ||
			((x.Flow == supervisorflows.ReleaseRunFlowName || x.Flow == supervisorflows.DeployFlowName) && strings.TrimSpace(x.Target) == runID)
		return match, reason
	}, true, now)
}

// ReconcileAnswered closes open DispositionAnswered escalations whose
// referenced approval card, deploy/release run, or bead has closed, preventing
// answered escalations from lingering open indefinitely. Only answered records
// are eligible; needs_decision, parked and triaging records are untouched.
func (e *EscalationStore) ReconcileAnswered(ctx context.Context, checker BackingStateChecker) ([]EscalationRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	var answered []EscalationRecord
	for _, x := range s.Escalations {
		if x.IsAnswered() {
			answered = append(answered, x)
		}
	}
	if len(answered) == 0 {
		return nil, nil
	}

	toClose := map[string]string{}
	var errs []error
	for _, x := range answered {
		ref := escalationBackingRef(x, s.ResolvedApprovals)
		if ref.approvalID != "" {
			if dec, ok := s.ResolvedApprovals[ref.approvalID]; ok {
				toClose[x.ID] = scrubEscalationText("approval "+ref.approvalID+" "+cmp.Or(strings.TrimSpace(dec.Decision), "resolved"), maxEscalationFieldBytes)
				continue
			}
		}
		if checker == nil {
			continue
		}
		if ref.approvalID != "" {
			closed, why, err := checker.ApprovalClosed(ctx, ref.repo, ref.approvalID)
			if err != nil {
				errs = append(errs, err)
			} else if closed {
				toClose[x.ID] = scrubEscalationText(cmp.Or(strings.TrimSpace(why), "approval "+ref.approvalID+" closed"), maxEscalationFieldBytes)
				continue
			}
		}
		if ref.runID != "" {
			closed, why, err := checker.DeployRunClosed(ctx, ref.repo, ref.runID)
			if err != nil {
				errs = append(errs, err)
			} else if closed {
				toClose[x.ID] = scrubEscalationText(cmp.Or(strings.TrimSpace(why), "deploy run "+ref.runID+" closed"), maxEscalationFieldBytes)
				continue
			}
		}
		if ref.beadID != "" {
			closed, why, err := checker.BeadClosed(ctx, ref.repo, ref.beadID)
			if err != nil {
				errs = append(errs, err)
			} else if closed {
				toClose[x.ID] = scrubEscalationText(cmp.Or(strings.TrimSpace(why), "bead "+ref.beadID+" closed"), maxEscalationFieldBytes)
				continue
			}
		}
	}
	if len(toClose) == 0 {
		return nil, errors.Join(errs...)
	}

	now := e.now()
	var closed []EscalationRecord
	if _, err := e.update(func(st *RuntimeState) {
		closed = closeEscalationsWhere(st, func(x EscalationRecord) (bool, string) {
			if !x.IsAnswered() {
				return false, ""
			}
			why, ok := toClose[x.ID]
			return ok, why
		}, true, now)
	}); err != nil {
		errs = append(errs, err)
	}
	return closed, errors.Join(errs...)
}
