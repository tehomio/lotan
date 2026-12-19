package hubdispatch

import (
	"context"
	"errors"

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
		if rerr := d.opts.VaultBroker.RevokeAccessor(ctx, t.Accessor); rerr != nil {
			// Not recorded, so the sweep cannot find it; the TTL bounds it.
			d.log.Warn("hub dispatch: revoking unrecorded vault token", "lease", l.LeaseID, "err", rerr)
		}
		return nil, err
	}
	return &hubpb.LeaseVaultToken{
		Token: t.Token, Address: t.Address, Namespace: t.Namespace, ExpiresAt: wireTime(t.ExpiresAt),
	}, nil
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
