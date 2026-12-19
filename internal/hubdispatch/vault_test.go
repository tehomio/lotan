package hubdispatch

import (
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

// vaultHarness is a harness whose dispatcher brokers Vault tokens for testRepo.
func vaultHarness(t *testing.T) (*harness, *fakeBroker) {
	t.Helper()
	b := &fakeBroker{policies: map[string]string{testRepo: "worker-policy"}}
	h := newHarnessWith(t, DefaultReposConfig(), func(o *Options) {
		o.VaultBroker = b
	})
	b.now = h.d.now
	return h, b
}

func TestLeaseCarriesVaultTokenAndStoresOnlyItsAccessor(t *testing.T) {
	h, b := vaultHarness(t)
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	h.connect("w", 1, linux())

	h.tick()

	got := h.leases("w")
	if len(got) != 1 {
		t.Fatalf("dispatch = %v, want one lease", got)
	}
	vt := got[0].GetVaultToken()
	if vt.GetToken() != "tok-1" || vt.GetAddress() != "https://vault.test" || vt.GetNamespace() != "ns" || vt.GetExpiresAt() == "" {
		t.Fatalf("DispatchLease.vault_token = %v, want the minted token, address, namespace and expiry", vt)
	}
	v, err := h.store.GetVaultLease(h.ctx, got[0].GetLeaseId())
	if err != nil {
		t.Fatalf("GetVaultLease: %v", err)
	}
	if v.TokenAccessor != "acc-1" || v.PolicyName != "worker-policy" || v.RevokedAt != nil {
		t.Fatalf("stored vault lease = %+v, want accessor acc-1 under worker-policy, unrevoked", v)
	}
	for _, field := range []string{v.LeaseID, v.TokenAccessor, v.PolicyName} {
		if strings.Contains(field, "tok-1") {
			t.Fatalf("stored vault lease %+v carries the raw token", v)
		}
	}
	if len(b.revokedAccessors()) != 0 {
		t.Fatalf("revoked %v while the lease is live", b.revokedAccessors())
	}
}

func TestNoVaultTokenWithoutAPolicyOrBroker(t *testing.T) {
	for name, h := range map[string]*harness{
		"no broker": newHarness(t, DefaultReposConfig()),
		"no policy": newHarnessWith(t, DefaultReposConfig(), func(o *Options) { o.VaultBroker = &fakeBroker{} }),
	} {
		t.Run(name, func(t *testing.T) {
			ready(h, beads.Bead("b1", "work"))
			h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
			h.connect("w", 1, linux())
			h.tick()
			got := h.leases("w")
			if len(got) != 1 || got[0].GetVaultToken() != nil {
				t.Fatalf("dispatch = %v, want one lease without a vault token", got)
			}
			if _, err := h.store.GetVaultLease(h.ctx, got[0].GetLeaseId()); err == nil {
				t.Fatal("a vault lease was recorded without a token")
			}
		})
	}
}

func TestVaultTokenIsRevokedOnEveryLeaseTerminalPath(t *testing.T) {
	ack := func(h *harness, sess string, l *hubpb.DispatchLease, ok bool) {
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Accepted: ok, Reason: "no"})
	}
	paths := map[string]func(h *harness, sess string, l *hubpb.DispatchLease){
		"report completed": func(h *harness, sess string, l *hubpb.DispatchLease) {
			ack(h, sess, l, true)
			h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeCompleted})
		},
		"report failed": func(h *harness, sess string, l *hubpb.DispatchLease) {
			ack(h, sess, l, true)
			h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeFailed})
		},
		"report parked": func(h *harness, sess string, l *hubpb.DispatchLease) {
			ack(h, sess, l, true)
			h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeParked})
		},
		"operator abort": func(h *harness, sess string, l *hubpb.DispatchLease) {
			ack(h, sess, l, true)
			if err := h.d.AbortLease(h.ctx, l.GetLeaseId(), "stuck"); err != nil {
				h.t.Fatal(err)
			}
		},
		"ack refusal": func(h *harness, sess string, l *hubpb.DispatchLease) { ack(h, sess, l, false) },
		"ack timeout": func(h *harness, _ string, _ *hubpb.DispatchLease) {
			h.advance(time.Minute)
			h.tick()
		},
		"expiry": func(h *harness, sess string, l *hubpb.DispatchLease) {
			ack(h, sess, l, true)
			h.advance(10 * time.Minute)
			h.tick()
		},
	}
	for name, end := range paths {
		t.Run(name, func(t *testing.T) {
			h, b := vaultHarness(t)
			ready(h, beads.Bead("b1", "work"))
			h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
			sess := h.connect("w", 1, linux())
			h.tick()
			got := h.leases("w")
			if len(got) != 1 {
				t.Fatalf("dispatch = %v, want one lease", got)
			}

			end(h, sess, got[0])

			if st := h.lease(got[0].GetLeaseId()).State; st == hubstore.LeasePendingAck || st == hubstore.LeaseActive {
				t.Fatalf("lease state = %s, want a terminal state", st)
			}
			if revoked := b.revokedAccessors(); len(revoked) == 0 || revoked[0] != "acc-1" {
				t.Fatalf("revoked accessors = %v, want acc-1 first", revoked)
			}
			v, err := h.store.GetVaultLease(h.ctx, got[0].GetLeaseId())
			if err != nil || v.RevokedAt == nil {
				t.Fatalf("vault lease = %+v, %v; want revoked_at stamped", v, err)
			}
		})
	}
}

func TestVaultRevocationFailureIsRetriedByTheSweep(t *testing.T) {
	h, b := vaultHarness(t)
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	sess := h.connect("w", 1, linux())
	h.tick()
	l := h.leases("w")[0]
	h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: 1, Accepted: true})

	b.set(func(b *fakeBroker) { b.failRevoke = true })
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeCompleted})

	if v, _ := h.store.GetVaultLease(h.ctx, l.GetLeaseId()); v.RevokedAt != nil {
		t.Fatal("vault lease marked revoked although Vault refused the revocation")
	}
	b.set(func(b *fakeBroker) { b.failRevoke = false })
	h.tick()
	if got := b.revokedAccessors(); len(got) == 0 || got[0] != "acc-1" {
		t.Fatalf("revoked accessors = %v, want acc-1 revoked by the sweep", got)
	}
	if v, _ := h.store.GetVaultLease(h.ctx, l.GetLeaseId()); v.RevokedAt == nil {
		t.Fatal("sweep did not stamp revoked_at")
	}
}

func TestVaultMintFailureReleasesTheBeadWithoutDispatching(t *testing.T) {
	h, b := vaultHarness(t)
	b.set(func(b *fakeBroker) { b.failMint = true })
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	h.connect("w", 1, linux())

	h.tick()

	if got := h.leases("w"); len(got) != 0 {
		t.Fatalf("dispatched %v although no Vault token could be minted", got)
	}
	if strings.Join(h.tracker.Released, ",") != "b1" {
		t.Fatalf("Dolt releases = %v, want b1 released again", h.tracker.Released)
	}
	live, err := h.store.ListLeases(h.ctx, hubstore.LeaseFilter{States: liveStates})
	if err != nil || len(live) != 0 {
		t.Fatalf("live leases = %v, %v; want none", live, err)
	}
}

func TestVaultMintFailureStopsDispatchForTheTick(t *testing.T) {
	h, b := vaultHarness(t)
	b.set(func(b *fakeBroker) { b.failMint = true })
	ready(h, beads.Bead("b1", "one"), beads.Bead("b2", "two"), beads.Bead("b3", "three"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"}, hubstore.Drain{BeadID: "b2"}, hubstore.Drain{BeadID: "b3"})
	h.connect("w", 3, linux())

	h.tick()

	if n := b.mintAttempts(); n != 1 {
		t.Fatalf("Vault mint attempts in one tick = %d, want 1", n)
	}
}

func TestVaultRevocationDoesNotHoldTheDispatcherLock(t *testing.T) {
	h, b := vaultHarness(t)
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	sess := h.connect("w", 1, linux())
	h.tick()
	l := h.leases("w")[0]
	h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: 1, Accepted: true})

	release := make(chan struct{})
	entered := make(chan struct{})
	b.set(func(b *fakeBroker) { b.revokeGate, b.revokeEntered = release, entered })
	reported := make(chan struct{})
	go func() {
		defer close(reported)
		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeCompleted})
	}()
	<-entered // the report is now inside the (blocked) Vault revocation

	other := make(chan struct{})
	go func() {
		defer close(other)
		h.d.Capacity(h.ctx, "w", sess, &hubpb.WorkerCapacity{FreeSlots: 1})
	}()
	select {
	case <-other:
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled Vault revocation blocked the dispatcher lock")
	}
	close(release)
	<-reported
}
