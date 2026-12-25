package hubrotate

import (
	"context"
	"sync"

	"github.com/tehomio/lotan/internal/hubvault"
)

// FakeVault is a scripted Vault for tests. For tests only; no non-test file
// names it.
type FakeVault struct {
	// Token is the per-run lease token every MintLeaseToken returns.
	Token string
	// KVValue and SecretID are the generated secrets; the accessor of a
	// generated AppRole secret id is "new-accessor".
	KVValue, SecretID string
	// RotateErr, when set, fails every rotation primitive; MintErr fails
	// MintLeaseToken.
	RotateErr, MintErr error

	mu    sync.Mutex
	calls []string
	mints []hubvault.MintRequest
}

var _ Vault = (*FakeVault)(nil)

func (f *FakeVault) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

// Calls is every call in order, as "<method>:<argument>".
func (f *FakeVault) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// Minted is every MintLeaseToken request, in order.
func (f *FakeVault) Minted() []hubvault.MintRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hubvault.MintRequest(nil), f.mints...)
}

// MintLeaseToken records the request and returns Token under accessor
// "acc-<policy>".
func (f *FakeVault) MintLeaseToken(_ context.Context, req hubvault.MintRequest) (hubvault.LeaseToken, error) {
	if f.MintErr != nil {
		return hubvault.LeaseToken{}, f.MintErr
	}
	f.mu.Lock()
	f.mints = append(f.mints, req)
	f.mu.Unlock()
	f.record("mint:" + req.Policy)
	return hubvault.LeaseToken{Token: f.Token, Accessor: "acc-" + req.Policy, Address: "https://vault.example:8200", Namespace: "ns"}, nil
}

// RevokeAccessor records the accessor.
func (f *FakeVault) RevokeAccessor(_ context.Context, accessor string) error {
	f.record("revoke-token:" + accessor)
	return nil
}

// RevokeLeaseID records the lease id.
func (f *FakeVault) RevokeLeaseID(_ context.Context, leaseID string) error {
	f.record("revoke-lease:" + leaseID)
	return f.RotateErr
}

// RotateAppRoleSecretID records "<mount>/<role>".
func (f *FakeVault) RotateAppRoleSecretID(_ context.Context, mount, role string) (hubvault.AppRoleSecretID, error) {
	f.record("rotate-approle:" + mount + "/" + role)
	if f.RotateErr != nil {
		return hubvault.AppRoleSecretID{}, f.RotateErr
	}
	return hubvault.AppRoleSecretID{SecretID: f.SecretID, Accessor: "new-accessor"}, nil
}

// DestroyAppRoleSecretIDAccessor records the accessor.
func (f *FakeVault) DestroyAppRoleSecretIDAccessor(_ context.Context, _, _, accessor string) error {
	f.record("destroy-accessor:" + accessor)
	return f.RotateErr
}

// RotateKVv2Secret records "<mount>/<path>#<key>" and returns KVValue at
// version 7.
func (f *FakeVault) RotateKVv2Secret(_ context.Context, req hubvault.KVv2Rotation) (hubvault.RotatedKVv2Secret, error) {
	f.record("rotate-kv:" + req.Mount + "/" + req.Path + "#" + req.Key)
	if f.RotateErr != nil {
		return hubvault.RotatedKVv2Secret{}, f.RotateErr
	}
	return hubvault.RotatedKVv2Secret{Value: f.KVValue, Version: 7}, nil
}
