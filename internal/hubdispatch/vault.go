package hubdispatch

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// vaultWorkflowDeployUnapproved is the Vault policy lookup workflow used for a
// WorkflowDeploy lease before its deploy approval gate is satisfied. It matches
// "<repo>/deploy-plan" if configured and otherwise falls back to "<repo>" then
// the default worker_policy, never "<repo>/deploy".
const vaultWorkflowDeployUnapproved = "deploy-plan"

// vaultPolicyInspector is optionally implemented by VaultBroker (including
// *hubvault.Broker) to inspect policy mappings and Vault endpoint details
// without minting a token.
type vaultPolicyInspector interface {
	PolicyFor(hubRepoID, workflow string) string
	Endpoint() (address, namespace string)
}

var _ vaultPolicyInspector = (*hubvault.Broker)(nil)

// approvalBeadID returns the bead ID recorded in a deploy approval card's
// DetailsJSON. It never falls back to TargetRef because server-opened
// adapter-only deploy cards store the adapter name in TargetRef.
func approvalBeadID(a hubstore.Approval) string {
	d, ok := supervisorflows.ParseDeployCardDetails(a.DetailsJSON)
	if !ok {
		return ""
	}
	return strings.TrimSpace(d.Bead)
}

// isDeployApprovedLocked reports whether (hubRepoID, beadID) has an active,
// unheld deploy approval at now. Any store error fails closed (false).
func (d *Dispatcher) isDeployApprovedLocked(ctx context.Context, hubRepoID, beadID string, now time.Time) bool {
	beadID = strings.TrimSpace(beadID)
	if beadID == "" {
		return false
	}
	approvals, err := d.store.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: hubRepoID,
		Kind:      supervisorflows.DeployCardKind,
	})
	if err != nil {
		d.log.Warn("hub dispatch: listing deploy approvals", "repo", hubRepoID, "bead", beadID, "err", err)
		return false
	}
	// ListApprovals returns oldest first; walk newest-to-oldest skipping
	// non-matching beads and withdrawn cards.
	for i := len(approvals) - 1; i >= 0; i-- {
		a := approvals[i]
		if approvalBeadID(a) != beadID || a.Status == hubstore.ApprovalWithdrawn {
			continue
		}
		if a.Status != hubstore.ApprovalApproved {
			return false
		}
		train, err := d.store.GetReleaseTrain(ctx, hubRepoID)
		if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
			d.log.Warn("hub dispatch: reading release train for deploy approval", "repo", hubRepoID, "bead", beadID, "err", err)
			return false
		}
		if train.DeployHold {
			return false
		}
		if supervisorflows.IsBlanketApprovalNote(a.DecisionNote) {
			if train.ReleaseHold {
				return false
			}
			auth, err := d.store.GetDeployAuth(ctx, hubRepoID)
			if err != nil {
				if !errors.Is(err, hubstore.ErrNotFound) {
					d.log.Warn("hub dispatch: reading deploy auth for blanket approval", "repo", hubRepoID, "bead", beadID, "err", err)
				}
				return false
			}
			return auth.ActiveAt(now)
		}
		return true
	}
	return false
}

// effectiveVaultWorkflowLocked resolves the Vault policy workflow for a lease:
// WorkflowDeploy uses events.WorkflowDeploy only while deploy-approved and
// vaultWorkflowDeployUnapproved otherwise; all other workflows pass through.
func (d *Dispatcher) effectiveVaultWorkflowLocked(ctx context.Context, hubRepoID, beadID, workflow string, now time.Time) string {
	if workflow != events.WorkflowDeploy {
		return workflow
	}
	if d.isDeployApprovedLocked(ctx, hubRepoID, beadID, now) {
		return events.WorkflowDeploy
	}
	return vaultWorkflowDeployUnapproved
}

// VaultBroker mints and revokes the per-lease Vault tokens the dispatcher
// hands to workers. *hubvault.Broker implements it.
type VaultBroker interface {
	// MintForLease returns a token for the lease, or (nil, nil) when its
	// repository and workflow have no worker Vault policy.
	MintForLease(ctx context.Context, leaseID, hubRepoID, workflow string) (*hubvault.LeaseToken, error)
	// RevokeAccessor revokes a minted token by accessor; revoking an unknown
	// accessor succeeds.
	RevokeAccessor(ctx context.Context, accessor string) error
}

var _ VaultBroker = (*hubvault.Broker)(nil)

// mintVaultTokenLocked mints l's Vault token when a broker and a policy are
// configured and records its accessor (never the token) in hub_vault_leases.
// It returns the wire token for the DispatchLease, or nil when the lease gets
// none. A token it cannot record is revoked before the error returns, so a
// failure never leaves a live token the hub does not track.
func (d *Dispatcher) mintVaultTokenLocked(
	ctx context.Context, l hubstore.Lease, hubRepoID, workflow string,
) (*hubpb.LeaseVaultToken, error) {
	if d.opts.VaultBroker == nil {
		return nil, nil
	}
	effectiveWF := d.effectiveVaultWorkflowLocked(ctx, hubRepoID, l.BeadID, workflow, d.now())
	t, err := d.opts.VaultBroker.MintForLease(ctx, l.LeaseID, hubRepoID, effectiveWF)
	if err != nil {
		return nil, err
	}
	if t == nil {
		// Unapproved deploy lease with no base policy: attach a tokenless
		// endpoint placeholder when an elevated deploy policy is configured so
		// the worker stages an empty 0600 token file and exports VAULT_* env
		// vars for later atomic elevation.
		if workflow == events.WorkflowDeploy && effectiveWF == vaultWorkflowDeployUnapproved {
			if insp, ok := d.opts.VaultBroker.(vaultPolicyInspector); ok && insp.PolicyFor(hubRepoID, events.WorkflowDeploy) != "" {
				if addr, ns := insp.Endpoint(); addr != "" {
					return &hubpb.LeaseVaultToken{Address: addr, Namespace: ns}, nil
				}
			}
		}
		return nil, nil
	}
	err = d.store.PutVaultLease(ctx, hubstore.VaultLease{
		LeaseID: l.LeaseID, TokenAccessor: t.Accessor, PolicyName: t.Policy, MintedAt: t.MintedAt, ExpiresAt: t.ExpiresAt,
	})
	if err != nil {
		d.revokeUnrecordedVaultAccessor(ctx, l.LeaseID, t.Accessor)
		return nil, err
	}
	return &hubpb.LeaseVaultToken{
		Token: t.Token, Address: t.Address, Namespace: t.Namespace, ExpiresAt: wireTime(t.ExpiresAt),
	}, nil
}

const unrecordedVaultRevokeTimeout = 5 * time.Second

// revokeUnrecordedVaultAccessor revokes a freshly minted token accessor that
// could not be persisted or delivered. It detaches from the caller's context
// with a bounded timeout so connection cancellation cannot strand the token,
// and never logs raw token material.
func (d *Dispatcher) revokeUnrecordedVaultAccessor(ctx context.Context, leaseID, accessor string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unrecordedVaultRevokeTimeout)
	defer cancel()
	if err := d.opts.VaultBroker.RevokeAccessor(rctx, accessor); err != nil {
		// Not recorded, so the sweep cannot find it; the TTL bounds it.
		d.log.Warn("hub dispatch: revoking unrecorded vault token", "lease", leaseID, "err", err)
	}
}

// vaultRefreshCandidate is an active lease queued for a lock-free Vault token
// refresh during LeaseRenew.
type vaultRefreshCandidate struct {
	clientID          string
	sessionID         string
	lease             hubstore.Lease
	expiresAt         time.Time
	effectiveWorkflow string
}

// needsVaultRefresh reports whether a lease's latest recorded Vault token v
// should be rotated at now. When workerExpiresAt is non-zero and earlier than
// v.ExpiresAt (e.g. a dropped LeaseRenewed or reconnect), it uses the worker's
// expiry and enforces a cooldown of min(renewInterval/2, 15s) since v.MintedAt
// to prevent reconnect mint storms.
func needsVaultRefresh(v hubstore.VaultLease, workerExpiresAt, now time.Time, renewInterval time.Duration) bool {
	life := v.ExpiresAt.Sub(v.MintedAt)
	if life <= 0 {
		return true
	}
	margin := min(max(life/3, 2*renewInterval), life/2)
	effectiveExp := v.ExpiresAt
	if !workerExpiresAt.IsZero() && workerExpiresAt.Before(effectiveExp) {
		effectiveExp = workerExpiresAt
	}
	if effectiveExp.After(now) && effectiveExp.Sub(now) > margin {
		return false
	}
	if effectiveExp.Before(v.ExpiresAt) {
		cooldown := min(renewInterval/2, 15*time.Second)
		return now.Sub(v.MintedAt) >= cooldown
	}
	return true
}

// shouldQueueVaultRefreshLocked checks whether an active lease needs a Vault
// token refresh (or policy elevation catch-up) and is not already refreshing.
func (d *Dispatcher) shouldQueueVaultRefreshLocked(
	ctx context.Context, l hubstore.Lease, workerExpiresRaw string, now time.Time,
) (string, bool) {
	if d.opts.VaultBroker == nil || d.refreshing[l.LeaseID] {
		return "", false
	}
	effectiveWF := d.effectiveVaultWorkflowLocked(ctx, l.HubRepoID, l.BeadID, l.Workflow, now)
	insp, hasInsp := d.opts.VaultBroker.(vaultPolicyInspector)
	v, err := d.store.GetVaultLease(ctx, l.LeaseID)
	if err != nil {
		if errors.Is(err, hubstore.ErrVaultLeaseNotFound) {
			if l.Workflow == events.WorkflowDeploy && effectiveWF == events.WorkflowDeploy &&
				hasInsp && insp.PolicyFor(l.HubRepoID, events.WorkflowDeploy) != "" {
				return effectiveWF, true
			}
			return "", false
		}
		d.log.Warn("hub dispatch: reading vault lease for refresh", "lease", l.LeaseID, "err", err)
		return "", false
	}
	if v.RevokedAt != nil {
		return "", false
	}
	if hasInsp {
		if wantPolicy := insp.PolicyFor(l.HubRepoID, effectiveWF); wantPolicy != "" && v.PolicyName != wantPolicy {
			return effectiveWF, true
		}
	}
	var workerExp time.Time
	if s := strings.TrimSpace(workerExpiresRaw); s != "" {
		if parsed, perr := time.Parse(time.RFC3339, s); perr == nil {
			workerExp = parsed
		}
	}
	if l.Workflow == events.WorkflowDeploy && effectiveWF == events.WorkflowDeploy {
		if workerExp.IsZero() || !workerExp.UTC().Truncate(time.Second).Equal(v.ExpiresAt.UTC().Truncate(time.Second)) {
			cooldown := min(d.opts.RenewInterval/2, 15*time.Second)
			return effectiveWF, now.Sub(v.MintedAt) >= cooldown
		}
	}
	if needsVaultRefresh(v, workerExp, now, d.opts.RenewInterval) {
		return effectiveWF, true
	}
	return "", false
}

// refreshLeaseVaultToken mints a fresh non-renewable Vault token for cand
// without holding d.mu, then re-verifies lease liveness and fencing under d.mu
// before persisting the new accessor and sending LeaseRenewed. Any token that
// cannot be persisted or whose lease left the active state is revoked outside
// d.mu. If deploy approval arrives while an unapproved deploy refresh is in
// flight, the freshly minted base token is revoked and one elevated pass runs.
func (d *Dispatcher) refreshLeaseVaultToken(ctx context.Context, cand vaultRefreshCandidate) {
	effectiveWF := cand.effectiveWorkflow
	for attempt := 0; attempt < 2; attempt++ {
		t, err := d.opts.VaultBroker.MintForLease(ctx, cand.lease.LeaseID, cand.lease.HubRepoID, effectiveWF)
		if err != nil || t == nil {
			if err != nil {
				d.log.Warn("hub dispatch: refreshing lease vault token", "lease", cand.lease.LeaseID, "err", err)
			}
			d.mu.Lock()
			pendingElev := d.pendingElevation[cand.lease.LeaseID]
			delete(d.pendingElevation, cand.lease.LeaseID)
			if attempt == 0 && cand.lease.Workflow == events.WorkflowDeploy && effectiveWF != events.WorkflowDeploy {
				if cur, cerr := d.store.GetLease(ctx, cand.lease.LeaseID); cerr == nil &&
					cur.State == hubstore.LeaseActive && cur.FencingToken == cand.lease.FencingToken &&
					(pendingElev || d.effectiveVaultWorkflowLocked(ctx, cur.HubRepoID, cur.BeadID, cur.Workflow, d.now()) == events.WorkflowDeploy) {
					effectiveWF = events.WorkflowDeploy
					d.mu.Unlock()
					continue
				}
			}
			delete(d.refreshing, cand.lease.LeaseID)
			if w := d.worker(cand.clientID, cand.sessionID); w != nil {
				d.renewedLocked(w, cand.lease, true, wireTime(cand.expiresAt), "", nil)
			}
			d.mu.Unlock()
			return
		}

		revoke := false
		retryElevated := false
		d.mu.Lock()
		pendingElev := d.pendingElevation[cand.lease.LeaseID]
		delete(d.pendingElevation, cand.lease.LeaseID)
		w := d.worker(cand.clientID, cand.sessionID)
		if w == nil {
			delete(d.refreshing, cand.lease.LeaseID)
			revoke = true
		} else {
			cur, err := d.store.GetLease(ctx, cand.lease.LeaseID)
			reason := staleReason(cur, err, cand.clientID, cand.lease.FencingToken)
			switch {
			case reason != "":
				delete(d.refreshing, cand.lease.LeaseID)
				d.renewedLocked(w, cand.lease, false, "", reason, nil)
				d.abortLocked(w, cand.lease.LeaseID, cand.lease.FencingToken, reason)
				revoke = true
			case err != nil:
				delete(d.refreshing, cand.lease.LeaseID)
				d.log.Warn("hub dispatch: re-reading lease after vault refresh", "lease", cand.lease.LeaseID, "err", err)
				d.renewedLocked(w, cand.lease, true, wireTime(cand.expiresAt), "", nil)
				revoke = true
			case cur.State != hubstore.LeaseActive:
				// Lease moved to completing (or another non-active live state) while
				// the mint was in flight: keep Valid:true without delivering a token
				// and revoke the newly minted accessor outside d.mu.
				delete(d.refreshing, cand.lease.LeaseID)
				d.renewedLocked(w, cur, true, wireTime(cur.ExpiresAt), "", nil)
				revoke = true
			case attempt == 0 && cur.Workflow == events.WorkflowDeploy && effectiveWF != events.WorkflowDeploy &&
				(pendingElev || d.effectiveVaultWorkflowLocked(ctx, cur.HubRepoID, cur.BeadID, cur.Workflow, d.now()) == events.WorkflowDeploy):
				// Approval arrived while the unapproved refresh was in flight:
				// revoke the base token outside d.mu and immediately run one
				// elevated mint pass while keeping d.refreshing[leaseID] held.
				revoke = true
				retryElevated = true
				effectiveWF = events.WorkflowDeploy
			default:
				delete(d.refreshing, cand.lease.LeaseID)
				if perr := d.store.PutVaultLease(ctx, hubstore.VaultLease{
					LeaseID: cand.lease.LeaseID, TokenAccessor: t.Accessor, PolicyName: t.Policy,
					MintedAt: t.MintedAt, ExpiresAt: t.ExpiresAt,
				}); perr != nil {
					d.log.Warn("hub dispatch: recording refreshed vault token", "lease", cand.lease.LeaseID, "err", perr)
					d.renewedLocked(w, cur, true, wireTime(cand.expiresAt), "", nil)
					revoke = true
				} else {
					vt := &hubpb.LeaseVaultToken{
						Token: t.Token, Address: t.Address, Namespace: t.Namespace, ExpiresAt: wireTime(t.ExpiresAt),
					}
					d.renewedLocked(w, cur, true, wireTime(cand.expiresAt), "", vt)
				}
			}
		}
		d.mu.Unlock()

		if revoke {
			d.revokeUnrecordedVaultAccessor(ctx, cand.lease.LeaseID, t.Accessor)
		}
		if !retryElevated {
			return
		}
	}
}

// ElevateDeployLease mints and pushes an elevated deploy-policy Vault token
// over the active worker's Connect stream as an unsolicited LeaseRenewed frame
// when (hubRepoID, beadID) has an active WorkflowDeploy lease and an approved
// deploy card. It is a safe no-op when no broker or deploy policy is configured,
// no active deploy lease exists, the approval gate is not satisfied, or the
// worker is currently disconnected (the next LeaseRenew catches up).
func (d *Dispatcher) ElevateDeployLease(ctx context.Context, hubRepoID, beadID string) error {
	d.mu.Lock()
	if d.opts.VaultBroker == nil {
		d.mu.Unlock()
		return nil
	}
	l, err := d.store.ActiveLease(ctx, hubRepoID, beadID)
	if err != nil {
		d.mu.Unlock()
		if errors.Is(err, hubstore.ErrLeaseNotFound) {
			return nil
		}
		return err
	}
	if l.Workflow != events.WorkflowDeploy || l.State != hubstore.LeaseActive {
		d.mu.Unlock()
		return nil
	}
	if !d.isDeployApprovedLocked(ctx, hubRepoID, beadID, d.now()) {
		d.mu.Unlock()
		return nil
	}
	if d.workers[l.WorkerClientID] == nil {
		d.mu.Unlock()
		return nil
	}
	if insp, ok := d.opts.VaultBroker.(vaultPolicyInspector); ok {
		wantPolicy := insp.PolicyFor(l.HubRepoID, events.WorkflowDeploy)
		if wantPolicy == "" {
			d.mu.Unlock()
			return nil
		}
		v, verr := d.store.GetVaultLease(ctx, l.LeaseID)
		if verr == nil && v.RevokedAt == nil && v.PolicyName == wantPolicy {
			d.mu.Unlock()
			return nil
		}
		if verr != nil && !errors.Is(verr, hubstore.ErrVaultLeaseNotFound) {
			d.mu.Unlock()
			return verr
		}
	}
	if d.refreshing[l.LeaseID] {
		d.pendingElevation[l.LeaseID] = true
		d.mu.Unlock()
		return nil
	}
	d.refreshing[l.LeaseID] = true
	d.mu.Unlock()

	t, mintErr := d.opts.VaultBroker.MintForLease(ctx, l.LeaseID, l.HubRepoID, events.WorkflowDeploy)
	if mintErr != nil || t == nil {
		d.mu.Lock()
		delete(d.refreshing, l.LeaseID)
		delete(d.pendingElevation, l.LeaseID)
		d.mu.Unlock()
		return mintErr
	}

	var putErr error
	revoke := false
	d.mu.Lock()
	delete(d.refreshing, l.LeaseID)
	delete(d.pendingElevation, l.LeaseID)
	cur, err := d.store.GetLease(ctx, l.LeaseID)
	w := d.workers[l.WorkerClientID]
	switch {
	case err != nil:
		revoke = true
		putErr = err
	case cur.State != hubstore.LeaseActive || cur.FencingToken != l.FencingToken || cur.WorkerClientID != l.WorkerClientID:
		revoke = true
	case w == nil:
		revoke = true
	case !d.isDeployApprovedLocked(ctx, cur.HubRepoID, cur.BeadID, d.now()):
		revoke = true
	default:
		if perr := d.store.PutVaultLease(ctx, hubstore.VaultLease{
			LeaseID: l.LeaseID, TokenAccessor: t.Accessor, PolicyName: t.Policy,
			MintedAt: t.MintedAt, ExpiresAt: t.ExpiresAt,
		}); perr != nil {
			revoke = true
			putErr = perr
		} else {
			vt := &hubpb.LeaseVaultToken{
				Token: t.Token, Address: t.Address, Namespace: t.Namespace, ExpiresAt: wireTime(t.ExpiresAt),
			}
			d.renewedLocked(w, cur, true, wireTime(cur.ExpiresAt), "", vt)
		}
	}
	d.mu.Unlock()

	if revoke {
		d.revokeUnrecordedVaultAccessor(ctx, l.LeaseID, t.Accessor)
	}
	return putErr
}

// queueVaultRevokeLocked records that leaseID's lease ended so its Vault
// accessor is revoked once d.mu is released: revocation is an HTTP call to
// Vault and must never stall the dispatcher lock. Every method that can end a
// lease defers flushVaultRevokes before taking d.mu, so the flush runs after
// the unlock.
func (d *Dispatcher) queueVaultRevokeLocked(leaseID string) {
	if d.opts.VaultBroker == nil {
		return
	}
	d.revokeQueue = append(d.revokeQueue, leaseID)
}

// flushVaultRevokes revokes the accessors of the queued ended leases without
// holding d.mu. A failure is logged and left for sweepVault: revoked_at stays
// unset. Revocation is idempotent, so a lease also revoked by a concurrent
// flush or the sweep is harmless.
func (d *Dispatcher) flushVaultRevokes(ctx context.Context) {
	d.mu.Lock()
	ids := d.revokeQueue
	d.revokeQueue = nil
	d.mu.Unlock()
	for _, id := range ids {
		if err := hubvault.RevokeLease(ctx, d.store, d.opts.VaultBroker, id, d.now()); err != nil {
			d.log.Warn("hub dispatch: revoking lease vault token; will retry", "lease", id, "err", err)
		}
	}
}

// sweepVault retries revocation of accessors whose lease already ended. It
// runs without d.mu: terminal hub_leases rows need no dispatcher state.
func (d *Dispatcher) sweepVault(ctx context.Context) error {
	if d.opts.VaultBroker == nil {
		return nil
	}
	if _, err := hubvault.SweepOrphanedAccessors(ctx, d.store, d.opts.VaultBroker, d.now()); err != nil {
		return errors.Join(errors.New("sweeping vault tokens"), err)
	}
	return nil
}
