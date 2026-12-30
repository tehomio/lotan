package hubdispatch

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
)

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
	t, err := d.opts.VaultBroker.MintForLease(ctx, l.LeaseID, hubRepoID, workflow)
	if err != nil || t == nil {
		return nil, err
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
	clientID  string
	sessionID string
	lease     hubstore.Lease
	expiresAt time.Time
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
// token refresh and is not already refreshing.
func (d *Dispatcher) shouldQueueVaultRefreshLocked(ctx context.Context, leaseID, workerExpiresRaw string, now time.Time) bool {
	if d.opts.VaultBroker == nil || d.refreshing[leaseID] {
		return false
	}
	v, err := d.store.GetVaultLease(ctx, leaseID)
	if err != nil {
		if !errors.Is(err, hubstore.ErrVaultLeaseNotFound) {
			d.log.Warn("hub dispatch: reading vault lease for refresh", "lease", leaseID, "err", err)
		}
		return false
	}
	if v.RevokedAt != nil {
		return false
	}
	var workerExp time.Time
	if s := strings.TrimSpace(workerExpiresRaw); s != "" {
		if parsed, err := time.Parse(time.RFC3339, s); err == nil {
			workerExp = parsed
		}
	}
	return needsVaultRefresh(v, workerExp, now, d.opts.RenewInterval)
}

// refreshLeaseVaultToken mints a fresh non-renewable Vault token for cand
// without holding d.mu, then re-verifies lease liveness and fencing under d.mu
// before persisting the new accessor and sending LeaseRenewed. Any token that
// cannot be persisted or whose lease left the active state is revoked outside
// d.mu.
func (d *Dispatcher) refreshLeaseVaultToken(ctx context.Context, cand vaultRefreshCandidate) {
	t, err := d.opts.VaultBroker.MintForLease(ctx, cand.lease.LeaseID, cand.lease.HubRepoID, cand.lease.Workflow)
	if err != nil || t == nil {
		if err != nil {
			d.log.Warn("hub dispatch: refreshing lease vault token", "lease", cand.lease.LeaseID, "err", err)
		}
		d.mu.Lock()
		delete(d.refreshing, cand.lease.LeaseID)
		if w := d.worker(cand.clientID, cand.sessionID); w != nil {
			d.renewedLocked(w, cand.lease, true, wireTime(cand.expiresAt), "", nil)
		}
		d.mu.Unlock()
		return
	}

	revoke := false
	d.mu.Lock()
	delete(d.refreshing, cand.lease.LeaseID)
	w := d.worker(cand.clientID, cand.sessionID)
	if w == nil {
		revoke = true
	} else {
		cur, err := d.store.GetLease(ctx, cand.lease.LeaseID)
		reason := staleReason(cur, err, cand.clientID, cand.lease.FencingToken)
		switch {
		case reason != "":
			d.renewedLocked(w, cand.lease, false, "", reason, nil)
			d.abortLocked(w, cand.lease.LeaseID, cand.lease.FencingToken, reason)
			revoke = true
		case err != nil:
			d.log.Warn("hub dispatch: re-reading lease after vault refresh", "lease", cand.lease.LeaseID, "err", err)
			d.renewedLocked(w, cand.lease, true, wireTime(cand.expiresAt), "", nil)
			revoke = true
		case cur.State != hubstore.LeaseActive:
			// Lease moved to completing (or another non-active live state) while
			// the mint was in flight: keep Valid:true without delivering a token
			// and revoke the newly minted accessor outside d.mu.
			d.renewedLocked(w, cur, true, wireTime(cur.ExpiresAt), "", nil)
			revoke = true
		default:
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
