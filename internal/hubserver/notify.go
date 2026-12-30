package hubserver

import (
	"context"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// NotifyStore wraps a hubstore.Store and reports every drain, lease, deploy
// soak, defect, defect retro, release pipeline, release run or deploy
// authorization write that succeeds as a ChangeDrains, ChangeLeases,
// ChangeDefects, ChangeReleasePipeline, ChangeReleaseRuns, ChangeIncidents
// (an incident, its timeline, a patrol check run or a remediation action) or
// ChangeDeployAuth, so the SSE stream tells
// the dashboard without the writers (the dispatcher, the closeout runner, the
// admin API) knowing about it. Hand the same NotifyStore to the Server
// (Options.Store) and to whatever else writes: New binds it to the server's
// registry. Until then, and when the store is not bound, writes publish
// nothing. OnApprovalCreated binds an additional hook fired whenever
// PutApproval inserts a new pending hub_approvals card.
type NotifyStore struct {
	hubstore.Store

	mu              sync.RWMutex
	sink            func(kind ChangeKind, hubRepoID string)
	approvalCreated func(ctx context.Context, a hubstore.Approval)
}

// NewNotifyStore wraps st.
func NewNotifyStore(st hubstore.Store) *NotifyStore { return &NotifyStore{Store: st} }

func (n *NotifyStore) bind(sink func(ChangeKind, string)) {
	n.mu.Lock()
	n.sink = sink
	n.mu.Unlock()
}

// OnApprovalCreated binds a hook called whenever PutApproval inserts a new
// pending hub_approvals card (never on ErrApprovalExists or other errors).
// Hooks that perform outbound I/O should dispatch asynchronously with a
// detached context so PutApproval never blocks on delivery or drops
// notifications when the caller context ends.
func (n *NotifyStore) OnApprovalCreated(fn func(ctx context.Context, a hubstore.Approval)) {
	n.mu.Lock()
	n.approvalCreated = fn
	n.mu.Unlock()
}

// PutApproval implements hubstore.Store.
func (n *NotifyStore) PutApproval(ctx context.Context, a hubstore.Approval) (hubstore.Approval, error) {
	out, err := n.Store.PutApproval(ctx, a)
	if err == nil {
		n.mu.RLock()
		hook := n.approvalCreated
		n.mu.RUnlock()
		if hook != nil {
			hook(ctx, out)
		}
	}
	return out, err
}

func (n *NotifyStore) notify(kind ChangeKind, hubRepoID string) {
	n.mu.RLock()
	sink := n.sink
	n.mu.RUnlock()
	if sink != nil && hubRepoID != "" {
		sink(kind, hubRepoID)
	}
}

// CreateLease implements hubstore.Store.
func (n *NotifyStore) CreateLease(ctx context.Context, l hubstore.NewLease) (hubstore.Lease, error) {
	out, err := n.Store.CreateLease(ctx, l)
	if err == nil {
		n.notify(ChangeLeases, out.HubRepoID)
	}
	return out, err
}

// TransitionLease implements hubstore.Store.
func (n *NotifyStore) TransitionLease(ctx context.Context, t hubstore.LeaseTransition) error {
	err := n.Store.TransitionLease(ctx, t)
	if err == nil {
		if l, gerr := n.GetLease(ctx, t.LeaseID); gerr == nil {
			n.notify(ChangeLeases, l.HubRepoID)
		}
	}
	return err
}

// RenewLease implements hubstore.Store. A renewal only moves expires_at, so
// it publishes nothing.
func (n *NotifyStore) RenewLease(ctx context.Context, leaseID string, fencing uint32, expiresAt, now time.Time) error {
	return n.Store.RenewLease(ctx, leaseID, fencing, expiresAt, now)
}

// DeleteLease implements hubstore.Store.
func (n *NotifyStore) DeleteLease(ctx context.Context, leaseID string) error {
	l, gerr := n.GetLease(ctx, leaseID)
	err := n.Store.DeleteLease(ctx, leaseID)
	if err == nil && gerr == nil {
		n.notify(ChangeLeases, l.HubRepoID)
	}
	return err
}

// PutDrain implements hubstore.Store.
func (n *NotifyStore) PutDrain(ctx context.Context, d hubstore.Drain) error {
	err := n.Store.PutDrain(ctx, d)
	if err == nil {
		n.notify(ChangeDrains, d.HubRepoID)
	}
	return err
}

// RemoveDrain implements hubstore.Store.
func (n *NotifyStore) RemoveDrain(ctx context.Context, hubRepoID, beadID string) error {
	err := n.Store.RemoveDrain(ctx, hubRepoID, beadID)
	if err == nil {
		n.notify(ChangeDrains, hubRepoID)
	}
	return err
}

// SetDrainAllowed implements hubstore.Store.
func (n *NotifyStore) SetDrainAllowed(ctx context.Context, hubRepoID, beadID string, allowed []string) error {
	err := n.Store.SetDrainAllowed(ctx, hubRepoID, beadID, allowed)
	if err == nil {
		n.notify(ChangeDrains, hubRepoID)
	}
	return err
}

// UpsertDeploySoak implements hubstore.Store.
func (n *NotifyStore) UpsertDeploySoak(ctx context.Context, d hubstore.DeploySoak) error {
	err := n.Store.UpsertDeploySoak(ctx, d)
	if err == nil {
		n.notify(ChangeDefects, d.HubRepoID)
	}
	return err
}

// UpsertDefect implements hubstore.Store.
func (n *NotifyStore) UpsertDefect(ctx context.Context, d hubstore.Defect) (hubstore.Defect, error) {
	out, err := n.Store.UpsertDefect(ctx, d)
	if err == nil {
		n.notify(ChangeDefects, d.HubRepoID)
	}
	return out, err
}

// UpsertDefectRetro implements hubstore.Store.
func (n *NotifyStore) UpsertDefectRetro(ctx context.Context, r hubstore.DefectRetro) error {
	err := n.Store.UpsertDefectRetro(ctx, r)
	if err == nil {
		n.notify(ChangeDefects, r.HubRepoID)
	}
	return err
}

// PutDeployAuth implements hubstore.Store.
func (n *NotifyStore) PutDeployAuth(ctx context.Context, d hubstore.DeployAuth) (hubstore.DeployAuth, error) {
	out, err := n.Store.PutDeployAuth(ctx, d)
	if err == nil {
		n.notify(ChangeDeployAuth, out.HubRepoID)
	}
	return out, err
}

// RevokeDeployAuth implements hubstore.Store. A no-op revocation (no grant,
// or one already inactive) publishes nothing.
func (n *NotifyStore) RevokeDeployAuth(ctx context.Context, hubRepoID, by, note string, now time.Time) (hubstore.DeployAuth, bool, error) {
	out, revoked, err := n.Store.RevokeDeployAuth(ctx, hubRepoID, by, note, now)
	if err == nil && revoked {
		n.notify(ChangeDeployAuth, hubRepoID)
	}
	return out, revoked, err
}

// PutReleasePlan implements hubstore.Store.
func (n *NotifyStore) PutReleasePlan(ctx context.Context, p hubstore.ReleasePlan) (hubstore.ReleasePlan, error) {
	out, err := n.Store.PutReleasePlan(ctx, p)
	if err == nil {
		n.notify(ChangeReleasePipeline, out.HubRepoID)
	}
	return out, err
}

// UpdateReleasePlanIfState implements hubstore.Store.
func (n *NotifyStore) UpdateReleasePlanIfState(ctx context.Context, p hubstore.ReleasePlan, expectedState string) error {
	err := n.Store.UpdateReleasePlanIfState(ctx, p, expectedState)
	if err == nil {
		repoID := p.HubRepoID
		if repoID == "" {
			if row, gerr := n.GetReleasePlan(ctx, p.PlanID); gerr == nil {
				repoID = row.HubRepoID
			}
		}
		n.notify(ChangeReleasePipeline, repoID)
	}
	return err
}

// FreezeQueuedReleasePlans implements hubstore.Store.
func (n *NotifyStore) FreezeQueuedReleasePlans(ctx context.Context, hubRepoID, reason string, now time.Time) (int, error) {
	count, err := n.Store.FreezeQueuedReleasePlans(ctx, hubRepoID, reason, now)
	if err == nil && count > 0 {
		n.notify(ChangeReleasePipeline, hubRepoID)
	}
	return count, err
}

// UpsertReleaseQualification implements hubstore.Store.
func (n *NotifyStore) UpsertReleaseQualification(ctx context.Context, q hubstore.ReleaseQualification) (hubstore.ReleaseQualification, error) {
	out, err := n.Store.UpsertReleaseQualification(ctx, q)
	if err == nil {
		n.notify(ChangeReleasePipeline, out.HubRepoID)
	}
	return out, err
}

// UpsertReleaseQualificationAdmin implements hubstore.Store.
func (n *NotifyStore) UpsertReleaseQualificationAdmin(ctx context.Context, q hubstore.ReleaseQualification) (hubstore.ReleaseQualification, error) {
	out, err := n.Store.UpsertReleaseQualificationAdmin(ctx, q)
	if err == nil {
		n.notify(ChangeReleasePipeline, out.HubRepoID)
	}
	return out, err
}

// SupersedeOldQualifications implements hubstore.Store.
func (n *NotifyStore) SupersedeOldQualifications(ctx context.Context, hubRepoID, component, activeHeadSHA string, now time.Time) (int, error) {
	count, err := n.Store.SupersedeOldQualifications(ctx, hubRepoID, component, activeHeadSHA, now)
	if err == nil && count > 0 {
		n.notify(ChangeReleasePipeline, hubRepoID)
	}
	return count, err
}

// SupersedeOldQualificationsBefore implements hubstore.Store.
func (n *NotifyStore) SupersedeOldQualificationsBefore(ctx context.Context, hubRepoID, component, activeHeadSHA string, observedAt, now time.Time) (int, error) {
	count, err := n.Store.SupersedeOldQualificationsBefore(ctx, hubRepoID, component, activeHeadSHA, observedAt, now)
	if err == nil && count > 0 {
		n.notify(ChangeReleasePipeline, hubRepoID)
	}
	return count, err
}

// UpsertReleasePromotion implements hubstore.Store.
func (n *NotifyStore) UpsertReleasePromotion(ctx context.Context, p hubstore.ReleasePromotion) (hubstore.ReleasePromotion, error) {
	out, err := n.Store.UpsertReleasePromotion(ctx, p)
	if err == nil {
		n.notify(ChangeReleasePipeline, out.HubRepoID)
	}
	return out, err
}

// UpsertSecurityFinding implements hubstore.Store.
func (n *NotifyStore) UpsertSecurityFinding(ctx context.Context, f hubstore.SecurityFinding) (hubstore.SecurityFinding, error) {
	out, err := n.Store.UpsertSecurityFinding(ctx, f)
	if err == nil {
		n.notify(ChangeSecurity, out.HubRepoID)
	}
	return out, err
}

// MarkMissingSourceFindingsFixed implements hubstore.Store.
func (n *NotifyStore) MarkMissingSourceFindingsFixed(ctx context.Context, hubRepoID, kind, source string, present []string, now time.Time) (int64, error) {
	changed, err := n.Store.MarkMissingSourceFindingsFixed(ctx, hubRepoID, kind, source, present, now)
	if err == nil && changed > 0 {
		n.notify(ChangeSecurity, hubRepoID)
	}
	return changed, err
}

// UpsertSecurityRotation implements hubstore.Store.
func (n *NotifyStore) UpsertSecurityRotation(ctx context.Context, r hubstore.SecurityRotation) (hubstore.SecurityRotation, error) {
	out, err := n.Store.UpsertSecurityRotation(ctx, r)
	if err == nil {
		n.notify(ChangeSecurity, out.HubRepoID)
	}
	return out, err
}

// UpsertSecurityAudit implements hubstore.Store.
func (n *NotifyStore) UpsertSecurityAudit(ctx context.Context, a hubstore.SecurityAudit) (hubstore.SecurityAudit, error) {
	out, err := n.Store.UpsertSecurityAudit(ctx, a)
	if err == nil {
		n.notify(ChangeSecurity, out.HubRepoID)
	}
	return out, err
}

// releaseRunRepo is the hub repository of runID, "" when it cannot be read.
func (n *NotifyStore) releaseRunRepo(ctx context.Context, runID string) string {
	if run, err := n.GetReleaseRun(ctx, runID); err == nil {
		return run.HubRepoID
	}
	return ""
}

// releaseStepRepo is the hub repository of stepID's run, "" when it cannot
// be read.
func (n *NotifyStore) releaseStepRepo(ctx context.Context, stepID string) string {
	if st, err := n.GetReleaseStep(ctx, stepID); err == nil {
		return n.releaseRunRepo(ctx, st.RunID)
	}
	return ""
}

// CreateReleaseRun implements hubstore.Store.
func (n *NotifyStore) CreateReleaseRun(ctx context.Context, r hubstore.ReleaseRun) (hubstore.ReleaseRun, error) {
	out, err := n.Store.CreateReleaseRun(ctx, r)
	if err == nil {
		n.notify(ChangeReleaseRuns, out.HubRepoID)
	}
	return out, err
}

// CreateReleaseRunForPlan implements hubstore.Store.
func (n *NotifyStore) CreateReleaseRunForPlan(ctx context.Context, r hubstore.ReleaseRun, liveStates []string) (hubstore.ReleaseRun, error) {
	out, err := n.Store.CreateReleaseRunForPlan(ctx, r, liveStates)
	if err == nil {
		n.notify(ChangeReleaseRuns, out.HubRepoID)
	}
	return out, err
}

// ReplaceReleaseRunControl implements hubstore.Store.
func (n *NotifyStore) ReplaceReleaseRunControl(ctx context.Context, runID, expectedState, controlJSON string, now time.Time) error {
	err := n.Store.ReplaceReleaseRunControl(ctx, runID, expectedState, controlJSON, now)
	if err == nil {
		n.notify(ChangeReleaseRuns, n.releaseRunRepo(ctx, runID))
	}
	return err
}

// UpdateReleaseRun implements hubstore.Store.
func (n *NotifyStore) UpdateReleaseRun(ctx context.Context, r hubstore.ReleaseRun) error {
	err := n.Store.UpdateReleaseRun(ctx, r)
	if err == nil {
		n.notify(ChangeReleaseRuns, cmpOr(r.HubRepoID, func() string { return n.releaseRunRepo(ctx, r.RunID) }))
	}
	return err
}

// UpdateReleaseRunIfState implements hubstore.Store.
func (n *NotifyStore) UpdateReleaseRunIfState(ctx context.Context, r hubstore.ReleaseRun, expectedState string, expectedUpdatedAt time.Time) error {
	err := n.Store.UpdateReleaseRunIfState(ctx, r, expectedState, expectedUpdatedAt)
	if err == nil {
		n.notify(ChangeReleaseRuns, cmpOr(r.HubRepoID, func() string { return n.releaseRunRepo(ctx, r.RunID) }))
	}
	return err
}

// CreateReleaseStep implements hubstore.Store.
func (n *NotifyStore) CreateReleaseStep(ctx context.Context, st hubstore.ReleaseStep) (hubstore.ReleaseStep, error) {
	out, err := n.Store.CreateReleaseStep(ctx, st)
	if err == nil {
		n.notify(ChangeReleaseRuns, n.releaseRunRepo(ctx, out.RunID))
	}
	return out, err
}

// UpdateReleaseStepResult implements hubstore.Store.
func (n *NotifyStore) UpdateReleaseStepResult(ctx context.Context, stepID, status, externalRef, detailJSON string, now time.Time) error {
	err := n.Store.UpdateReleaseStepResult(ctx, stepID, status, externalRef, detailJSON, now)
	if err == nil {
		n.notify(ChangeReleaseRuns, n.releaseStepRepo(ctx, stepID))
	}
	return err
}

// TransitionReleaseStepStatus implements hubstore.Store.
func (n *NotifyStore) TransitionReleaseStepStatus(ctx context.Context, stepID, expectedStatus, newStatus, externalRef, detailJSON string, now time.Time) error {
	err := n.Store.TransitionReleaseStepStatus(ctx, stepID, expectedStatus, newStatus, externalRef, detailJSON, now)
	if err == nil {
		n.notify(ChangeReleaseRuns, n.releaseStepRepo(ctx, stepID))
	}
	return err
}

// incidentRepo is the hub repository of incidentID, "" when it cannot be read.
func (n *NotifyStore) incidentRepo(ctx context.Context, incidentID string) string {
	if inc, err := n.GetIncident(ctx, incidentID); err == nil {
		return inc.HubRepoID
	}
	return ""
}

// UpsertIncident implements hubstore.Store.
func (n *NotifyStore) UpsertIncident(ctx context.Context, in hubstore.Incident) (hubstore.IncidentUpsert, error) {
	out, err := n.Store.UpsertIncident(ctx, in)
	if err == nil {
		n.notify(ChangeIncidents, cmpOr(out.Incident.HubRepoID, func() string { return in.HubRepoID }))
	}
	return out, err
}

// UpdateIncident implements hubstore.Store.
func (n *NotifyStore) UpdateIncident(ctx context.Context, in hubstore.Incident) error {
	err := n.Store.UpdateIncident(ctx, in)
	if err == nil {
		n.notify(ChangeIncidents, cmpOr(in.HubRepoID, func() string { return n.incidentRepo(ctx, in.IncidentID) }))
	}
	return err
}

// UpdateActiveIncident implements hubstore.Store.
func (n *NotifyStore) UpdateActiveIncident(ctx context.Context, in hubstore.Incident) (bool, error) {
	ok, err := n.Store.UpdateActiveIncident(ctx, in)
	if err == nil && ok {
		n.notify(ChangeIncidents, cmpOr(in.HubRepoID, func() string { return n.incidentRepo(ctx, in.IncidentID) }))
	}
	return ok, err
}

// ResolveIncident implements hubstore.Store.
func (n *NotifyStore) ResolveIncident(ctx context.Context, incidentID, actor, summary string, now time.Time) (hubstore.Incident, error) {
	out, err := n.Store.ResolveIncident(ctx, incidentID, actor, summary, now)
	if err == nil {
		n.notify(ChangeIncidents, out.HubRepoID)
	}
	return out, err
}

// LinkIncidentParent implements hubstore.Store.
func (n *NotifyStore) LinkIncidentParent(ctx context.Context, childID, parentID, actor, summary string, now time.Time) error {
	err := n.Store.LinkIncidentParent(ctx, childID, parentID, actor, summary, now)
	if err == nil {
		n.notify(ChangeIncidents, n.incidentRepo(ctx, childID))
	}
	return err
}

// UnlinkIncidentParent implements hubstore.Store.
func (n *NotifyStore) UnlinkIncidentParent(ctx context.Context, childID, actor string, now time.Time) error {
	err := n.Store.UnlinkIncidentParent(ctx, childID, actor, now)
	if err == nil {
		n.notify(ChangeIncidents, n.incidentRepo(ctx, childID))
	}
	return err
}

// AppendIncidentEvent implements hubstore.Store.
func (n *NotifyStore) AppendIncidentEvent(ctx context.Context, e hubstore.IncidentEvent) error {
	err := n.Store.AppendIncidentEvent(ctx, e)
	if err == nil {
		n.notify(ChangeIncidents, cmpOr(e.HubRepoID, func() string { return n.incidentRepo(ctx, e.IncidentID) }))
	}
	return err
}

// AppendIncidentCheck implements hubstore.Store.
func (n *NotifyStore) AppendIncidentCheck(ctx context.Context, c hubstore.IncidentCheck) error {
	err := n.Store.AppendIncidentCheck(ctx, c)
	if err == nil {
		n.notify(ChangeIncidents, c.HubRepoID)
	}
	return err
}

// UpsertIncidentAction implements hubstore.Store.
func (n *NotifyStore) UpsertIncidentAction(ctx context.Context, a hubstore.IncidentAction) error {
	err := n.Store.UpsertIncidentAction(ctx, a)
	if err == nil {
		n.notify(ChangeIncidents, cmpOr(a.HubRepoID, func() string { return n.incidentRepo(ctx, a.IncidentID) }))
	}
	return err
}

// TransitionIncidentAction implements hubstore.Store.
func (n *NotifyStore) TransitionIncidentAction(ctx context.Context, expectedStatus string, a hubstore.IncidentAction) (bool, error) {
	ok, err := n.Store.TransitionIncidentAction(ctx, expectedStatus, a)
	if err == nil && ok {
		n.notify(ChangeIncidents, cmpOr(a.HubRepoID, func() string { return n.incidentRepo(ctx, a.IncidentID) }))
	}
	return ok, err
}

// TripIncidentCircuit implements hubstore.Store.
func (n *NotifyStore) TripIncidentCircuit(ctx context.Context, incidentID string, until time.Time, actor, summary string, now time.Time) error {
	err := n.Store.TripIncidentCircuit(ctx, incidentID, until, actor, summary, now)
	if err == nil {
		n.notify(ChangeIncidents, n.incidentRepo(ctx, incidentID))
	}
	return err
}

// ReconcileExpiredActions implements hubstore.Store: one event per
// repository whose expired actions were aborted.
func (n *NotifyStore) ReconcileExpiredActions(ctx context.Context, hubRepoID string, now time.Time) ([]hubstore.IncidentAction, error) {
	aborted, err := n.Store.ReconcileExpiredActions(ctx, hubRepoID, now)
	if err == nil {
		seen := map[string]bool{}
		for _, a := range aborted {
			if !seen[a.HubRepoID] {
				seen[a.HubRepoID] = true
				n.notify(ChangeIncidents, a.HubRepoID)
			}
		}
	}
	return aborted, err
}

// cmpOr returns v, or lazily fallback() when v is empty.
func cmpOr(v string, fallback func() string) string {
	if v != "" {
		return v
	}
	return fallback()
}
