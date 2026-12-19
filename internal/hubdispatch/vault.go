package hubdispatch

import (
	"context"
	"errors"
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
	ctx context.Context, l hubstore.Lease, hubRepoID, workflow string, now time.Time,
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

// revokeVaultLocked revokes the lease's Vault accessor after the lease ended.
// A failure is logged and left for sweepVaultLocked: revoked_at stays unset.
func (d *Dispatcher) revokeVaultLocked(ctx context.Context, leaseID string, now time.Time) {
	if d.opts.VaultBroker == nil {
		return
	}
	if err := hubvault.RevokeLease(ctx, d.store, d.opts.VaultBroker, leaseID, now); err != nil {
		d.log.Warn("hub dispatch: revoking lease vault token; will retry", "lease", leaseID, "err", err)
	}
}

// sweepVaultLocked retries revocation of accessors whose lease already ended.
func (d *Dispatcher) sweepVaultLocked(ctx context.Context, now time.Time) error {
	if d.opts.VaultBroker == nil {
		return nil
	}
	_, err := hubvault.SweepOrphanedAccessors(ctx, d.store, d.opts.VaultBroker, now)
	if err != nil {
		return errors.Join(errors.New("sweeping vault tokens"), err)
	}
	return nil
}
