package hubdispatch

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// vaultHarness is a harness whose dispatcher brokers Vault tokens for testRepo.
func vaultHarness(t *testing.T, tweaks ...func(*Options)) (*harness, *fakeBroker) {
	t.Helper()
	b := &fakeBroker{policies: map[string]string{testRepo: "worker-policy"}}
	h := newHarnessWith(t, DefaultReposConfig(), func(o *Options) {
		o.VaultBroker = b
		for _, tw := range tweaks {
			tw(o)
		}
	})
	b.now = h.d.now
	return h, b
}

// dispatchAndAckVaultLease dispatches one bead with a brokered Vault token and
// activates its lease, returning the DispatchLease and worker session.
func dispatchAndAckVaultLease(t *testing.T, h *harness) (*hubpb.DispatchLease, string) {
	t.Helper()
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	sess := h.connect("w", 1, linux())
	h.tick()
	got := h.leases("w")
	if len(got) != 1 {
		t.Fatalf("dispatch = %v, want one lease", got)
	}
	h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{
		LeaseId: got[0].GetLeaseId(), FencingToken: got[0].GetFencingToken(), Accepted: true,
	})
	return got[0], sess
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

func TestVaultRefreshBeforeExpiryAndSkipsOutsideMargin(t *testing.T) {
	h, b := vaultHarness(t, func(o *Options) {
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	l, sess := dispatchAndAckVaultLease(t, h)
	origExp := l.GetVaultToken().GetExpiresAt()

	// 30m remaining on a 1h token is outside the 20m refresh margin: no mint.
	h.advance(30 * time.Minute)
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{
		LeaseIds:            []string{l.GetLeaseId()},
		VaultTokenExpiresAt: map[string]string{l.GetLeaseId(): origExp},
	})
	msgs := h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("renew outside margin = %v, want valid LeaseRenewed without vault_token", msgs)
	}
	if n := b.mintAttempts(); n != 1 {
		t.Fatalf("mint attempts outside margin = %d, want 1", n)
	}

	// 19m remaining is inside the 20m refresh margin: rotates to tok-2 / acc-2.
	h.advance(11 * time.Minute)
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{
		LeaseIds:            []string{l.GetLeaseId()},
		VaultTokenExpiresAt: map[string]string{l.GetLeaseId(): origExp},
	})
	msgs = h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() {
		t.Fatalf("renew inside margin = %v, want valid LeaseRenewed", msgs)
	}
	vt := msgs[0].GetLeaseRenewed().GetVaultToken()
	if vt.GetToken() != "tok-2" || vt.GetAddress() != "https://vault.test" || vt.GetNamespace() != "ns" || vt.GetExpiresAt() == "" {
		t.Fatalf("refreshed vault_token = %v, want tok-2 with address, namespace and expiry", vt)
	}

	// Both accessors are persisted (never raw token bytes).
	rows, err := h.store.ListVaultLeases(h.ctx, l.GetLeaseId())
	if err != nil {
		t.Fatalf("ListVaultLeases: %v", err)
	}
	if len(rows) != 2 || rows[0].TokenAccessor != "acc-1" || rows[1].TokenAccessor != "acc-2" {
		t.Fatalf("stored vault leases = %+v, want acc-1 and acc-2", rows)
	}
	for _, row := range rows {
		for _, field := range []string{row.LeaseID, row.TokenAccessor, row.PolicyName} {
			if strings.Contains(field, "tok-1") || strings.Contains(field, "tok-2") {
				t.Fatalf("stored vault lease %+v carries raw token bytes", row)
			}
		}
	}

	// Renewing again with the refreshed expiry skips Vault outside the new margin.
	h.advance(time.Minute)
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{
		LeaseIds:            []string{l.GetLeaseId()},
		VaultTokenExpiresAt: map[string]string{l.GetLeaseId(): vt.GetExpiresAt()},
	})
	msgs = h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("renew after refresh = %v, want valid LeaseRenewed without vault_token", msgs)
	}
	if n := b.mintAttempts(); n != 2 {
		t.Fatalf("mint attempts after refresh = %d, want 2", n)
	}
}

func TestVaultRefreshDoesNotHoldTheDispatcherLockAndDeduplicates(t *testing.T) {
	h, b := vaultHarness(t, func(o *Options) {
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	l, sess := dispatchAndAckVaultLease(t, h)
	h.advance(45 * time.Minute)

	release := make(chan struct{})
	entered := make(chan struct{})
	b.set(func(b *fakeBroker) { b.mintGate, b.mintEntered = release, entered })

	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	}()
	<-entered // inside MintForLease outside d.mu

	// Concurrent Capacity must not be blocked by the in-flight mint.
	capDone := make(chan struct{})
	go func() {
		defer close(capDone)
		h.d.Capacity(h.ctx, "w", sess, &hubpb.WorkerCapacity{FreeSlots: 0})
	}()
	select {
	case <-capDone:
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled Vault refresh mint blocked the dispatcher lock")
	}

	// A concurrent LeaseRenew for the same lease does not start a duplicate mint.
	dupDone := make(chan struct{})
	go func() {
		defer close(dupDone)
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	}()
	select {
	case <-dupDone:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent LeaseRenew blocked while another refresh was in flight")
	}
	dupMsgs := h.take("w")
	if len(dupMsgs) != 1 || !dupMsgs[0].GetLeaseRenewed().GetValid() || dupMsgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("concurrent LeaseRenew = %v, want valid LeaseRenewed without vault_token", dupMsgs)
	}

	close(release)
	<-renewDone
	msgs := h.take("w")
	if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-2" {
		t.Fatalf("first LeaseRenew = %v, want tok-2", msgs)
	}
	if n := b.mintAttempts(); n != 2 {
		t.Fatalf("mint attempts = %d, want 2 (initial + single refresh)", n)
	}
}

func TestAbortDuringInFlightVaultMintRevokesNewAccessor(t *testing.T) {
	h, b := vaultHarness(t, func(o *Options) {
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	l, sess := dispatchAndAckVaultLease(t, h)
	h.advance(45 * time.Minute)

	release := make(chan struct{})
	entered := make(chan struct{})
	b.set(func(b *fakeBroker) { b.mintGate, b.mintEntered = release, entered })

	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	}()
	<-entered

	if err := h.d.AbortLease(h.ctx, l.GetLeaseId(), "operator stop"); err != nil {
		t.Fatalf("AbortLease during mint: %v", err)
	}
	h.take("w") // drain abort sent by AbortLease

	close(release)
	<-renewDone

	var gotInvalid, gotAbort, gotToken bool
	for _, m := range h.take("w") {
		if r := m.GetLeaseRenewed(); r != nil {
			gotInvalid = gotInvalid || !r.GetValid()
			gotToken = gotToken || r.GetVaultToken() != nil
		}
		gotAbort = gotAbort || m.GetAbortLease() != nil
	}
	if !gotInvalid || !gotAbort || gotToken {
		t.Fatalf("post-abort renew sent invalid=%v abort=%v token=%v, want invalid=true abort=true token=false",
			gotInvalid, gotAbort, gotToken)
	}
	revoked := b.revokedAccessors()
	if !slices.Contains(revoked, "acc-1") || !slices.Contains(revoked, "acc-2") {
		t.Fatalf("revoked accessors = %v, want both acc-1 and newly minted acc-2", revoked)
	}
	rows, err := h.store.ListVaultLeases(h.ctx, l.GetLeaseId())
	if err != nil || len(rows) != 1 || rows[0].TokenAccessor != "acc-1" {
		t.Fatalf("stored vault leases = %+v, %v; want only acc-1 (unrecorded acc-2 must not be persisted)", rows, err)
	}
}

func TestCompletingRaceDuringInFlightVaultMintRevokesAccessorAndAnswersValid(t *testing.T) {
	fails := map[string]error{}
	h, b := vaultHarness(t, withOutage(fails), func(o *Options) {
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	l, sess := dispatchAndAckVaultLease(t, h)
	h.advance(45 * time.Minute)

	release := make(chan struct{})
	entered := make(chan struct{})
	b.set(func(b *fakeBroker) { b.mintGate, b.mintEntered = release, entered })

	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	}()
	<-entered

	// Lease moves to completing (tracker outage keeps it in completing) while mint is in flight.
	fails["StatusOf"], fails["Close"] = errUnreachable, errUnreachable
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
		LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Outcome: OutcomeCompleted,
	})
	if st := h.lease(l.GetLeaseId()).State; st != hubstore.LeaseCompleting {
		t.Fatalf("lease state = %s, want completing", st)
	}

	close(release)
	<-renewDone

	msgs := h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("completing-race renew = %v, want single Valid:true LeaseRenewed without vault_token or AbortLease", msgs)
	}
	revoked := b.revokedAccessors()
	if !slices.Contains(revoked, "acc-1") || !slices.Contains(revoked, "acc-2") {
		t.Fatalf("revoked accessors = %v, want both acc-1 and newly minted acc-2", revoked)
	}

	// A subsequent LeaseRenew while already completing never triggers a mint.
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs = h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("renew of completing lease = %v, want valid LeaseRenewed without vault_token", msgs)
	}
	if n := b.mintAttempts(); n != 2 {
		t.Fatalf("mint attempts = %d, want 2 (no mint for completing lease)", n)
	}
}

func TestVaultRefreshTransientMintFailureKeepsLeaseValidAndRetries(t *testing.T) {
	h, b := vaultHarness(t, func(o *Options) {
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	l, sess := dispatchAndAckVaultLease(t, h)
	h.advance(45 * time.Minute)

	b.set(func(b *fakeBroker) { b.failMint = true })
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs := h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("renew on mint failure = %v, want valid LeaseRenewed without vault_token", msgs)
	}

	b.set(func(b *fakeBroker) { b.failMint = false })
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs = h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-2" {
		t.Fatalf("retry after transient failure = %v, want valid LeaseRenewed with tok-2", msgs)
	}
}

func TestVaultRefreshDroppedDeliveryRemintsAfterCooldownAndThrottles(t *testing.T) {
	h, b := vaultHarness(t, func(o *Options) {
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	l, sess := dispatchAndAckVaultLease(t, h)
	origExp := l.GetVaultToken().GetExpiresAt()

	// Enter refresh margin; hub mints tok-2, but assume LeaseRenewed is dropped.
	h.advance(45 * time.Minute)
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{
		LeaseIds:            []string{l.GetLeaseId()},
		VaultTokenExpiresAt: map[string]string{l.GetLeaseId(): origExp},
	})
	msgs := h.take("w")
	if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-2" {
		t.Fatalf("first refresh = %v, want tok-2", msgs)
	}

	// Rapid retry within cooldown (min(1m/2, 15s) = 15s) is throttled.
	h.advance(5 * time.Second)
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{
		LeaseIds:            []string{l.GetLeaseId()},
		VaultTokenExpiresAt: map[string]string{l.GetLeaseId(): origExp},
	})
	msgs = h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("renew within cooldown = %v, want valid LeaseRenewed without vault_token", msgs)
	}
	if n := b.mintAttempts(); n != 2 {
		t.Fatalf("mint attempts within cooldown = %d, want 2", n)
	}

	// Once cooldown elapses, worker still reporting origExp triggers a re-mint.
	h.advance(10 * time.Second)
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{
		LeaseIds:            []string{l.GetLeaseId()},
		VaultTokenExpiresAt: map[string]string{l.GetLeaseId(): origExp},
	})
	msgs = h.take("w")
	if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-3" {
		t.Fatalf("renew after cooldown = %v, want tok-3", msgs)
	}
}

func TestVaultRefreshSkippedWithoutPolicy(t *testing.T) {
	b := &fakeBroker{policies: map[string]string{}}
	h := newHarnessWith(t, DefaultReposConfig(), func(o *Options) {
		o.VaultBroker = b
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	b.now = h.d.now
	l, sess := dispatchAndAckVaultLease(t, h)
	if l.GetVaultToken() != nil {
		t.Fatalf("initial dispatch vault_token = %v, want nil", l.GetVaultToken())
	}

	// Enable a broker policy for the repo after dispatch: a lease dispatched
	// without a token must never gain one on renew.
	b.set(func(b *fakeBroker) { b.policies[testRepo] = "worker-policy" })
	h.advance(50 * time.Minute)
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs := h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("renew without initial token = %v, want valid LeaseRenewed without vault_token", msgs)
	}
	rows, err := h.store.ListVaultLeases(h.ctx, l.GetLeaseId())
	if err != nil || len(rows) != 0 {
		t.Fatalf("ListVaultLeases = %+v, %v; want empty", rows, err)
	}
}

func TestVaultRefreshStoreErrorRevokesNewAccessorAndAllowsRetry(t *testing.T) {
	h, b := vaultHarness(t, func(o *Options) {
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	l, sess := dispatchAndAckVaultLease(t, h)
	v1, err := h.store.GetVaultLease(h.ctx, l.GetLeaseId())
	if err != nil {
		t.Fatalf("GetVaultLease: %v", err)
	}
	// Pre-insert the accessor the fake broker will mint next (acc-2) with the
	// same expiry so PutVaultLease returns ErrVaultLeaseExists during refresh.
	if err := h.store.PutVaultLease(h.ctx, hubstore.VaultLease{
		LeaseID: l.GetLeaseId(), TokenAccessor: "acc-2", PolicyName: v1.PolicyName,
		MintedAt: v1.MintedAt, ExpiresAt: v1.ExpiresAt,
	}); err != nil {
		t.Fatalf("pre-insert acc-2: %v", err)
	}

	h.advance(45 * time.Minute)
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs := h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("renew on PutVaultLease error = %v, want valid LeaseRenewed without vault_token", msgs)
	}
	if revoked := b.revokedAccessors(); !slices.Contains(revoked, "acc-2") {
		t.Fatalf("revoked accessors = %v, want acc-2 revoked", revoked)
	}

	// Refreshing state was cleared, so a later renew mints and delivers tok-3.
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs = h.take("w")
	if len(msgs) != 1 || !msgs[0].GetLeaseRenewed().GetValid() || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-3" {
		t.Fatalf("subsequent renew after PutVaultLease error = %v, want valid LeaseRenewed with tok-3", msgs)
	}
}

func TestVaultRefreshWorkerDetachDuringMintRevokesAccessorWithCanceledContext(t *testing.T) {
	h, b := vaultHarness(t, func(o *Options) {
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
	})
	l, sess := dispatchAndAckVaultLease(t, h)
	h.advance(45 * time.Minute)

	release := make(chan struct{})
	entered := make(chan struct{})
	b.set(func(b *fakeBroker) { b.mintGate, b.mintEntered = release, entered })

	connCtx, cancelConn := context.WithCancel(h.ctx)
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		h.d.LeaseRenew(connCtx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	}()
	<-entered

	// Detach the worker and cancel the connection context while the mint is in flight.
	h.disconnect("w")
	cancelConn()

	close(release)
	<-renewDone

	if revoked := b.revokedAccessors(); !slices.Contains(revoked, "acc-2") {
		t.Fatalf("revoked accessors = %v, want acc-2 revoked despite canceled connection ctx", revoked)
	}
	rows, err := h.store.ListVaultLeases(h.ctx, l.GetLeaseId())
	if err != nil || len(rows) != 1 || rows[0].TokenAccessor != "acc-1" {
		t.Fatalf("stored vault leases = %+v, %v; want only acc-1 (detached acc-2 must not be persisted)", rows, err)
	}
	if msgs := h.take("w"); len(msgs) != 0 {
		t.Fatalf("messages sent after detach = %v, want none", msgs)
	}
}

// deployVaultHarness builds a harness with base ("worker-policy") and elevated
// ("deploy-policy") Vault policies for testRepo.
func deployVaultHarness(t *testing.T, basePolicy string, tweaks ...func(*Options)) (*harness, *fakeBroker) {
	t.Helper()
	b := &fakeBroker{
		policies:         map[string]string{},
		workflowPolicies: map[string]string{testRepo + "/" + events.WorkflowDeploy: "deploy-policy"},
	}
	if basePolicy != "" {
		b.policies[testRepo] = basePolicy
	}
	h := newHarnessWith(t, DefaultReposConfig(), func(o *Options) {
		o.VaultBroker = b
		o.LeaseTTL = 2 * time.Hour
		o.RenewInterval = time.Minute
		for _, tw := range tweaks {
			tw(o)
		}
	})
	b.now = h.d.now
	return h, b
}

func putDeployApproval(t *testing.T, h *harness, id, beadID, status, decidedBy, note string) {
	t.Helper()
	details := `{"bead":"` + beadID + `","commit":"abc1234"}`
	if beadID == "" {
		details = `{"adapter":"prod","commit":"abc1234"}`
	}
	if _, err := h.store.PutApproval(h.ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: testRepo, Kind: supervisorflows.DeployCardKind,
		TargetRef: "b-deploy", Summary: "Deploy", DetailsJSON: details, CreatedAt: h.d.now(),
	}); err != nil {
		t.Fatalf("PutApproval(%s): %v", id, err)
	}
	if status != hubstore.ApprovalPending {
		if err := h.store.ResolveApproval(h.ctx, hubstore.ApprovalDecision{
			ApprovalID: id, Status: status, DecidedBy: decidedBy, Note: note, Now: h.d.now(),
		}); err != nil {
			t.Fatalf("ResolveApproval(%s): %v", id, err)
		}
	}
}

func dispatchDeployBead(t *testing.T, h *harness, beadID string, ack bool) (*hubpb.DispatchLease, string) {
	t.Helper()
	ready(h, beads.Bead(beadID, "deploy work", beads.WithLabels([]string{"deploy"})))
	h.repoWithDrains(hubstore.Drain{BeadID: beadID})
	sess := h.connect("w", 1, linux())
	h.tick()
	got := h.leases("w")
	if len(got) != 1 {
		t.Fatalf("dispatch = %v, want one deploy lease", got)
	}
	if got[0].GetWorkflow() != events.WorkflowDeploy {
		t.Fatalf("workflow = %q, want %q", got[0].GetWorkflow(), events.WorkflowDeploy)
	}
	if ack {
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{
			LeaseId: got[0].GetLeaseId(), FencingToken: got[0].GetFencingToken(), Accepted: true,
		})
	}
	return got[0], sess
}

func TestDeployLeaseStartsUnapprovedAndElevatesOnApproval(t *testing.T) {
	h, b := deployVaultHarness(t, "worker-policy")
	l, _ := dispatchDeployBead(t, h, "b-deploy", true)

	// Unapproved deploy lease starts with least-privilege base policy.
	if got := l.GetVaultToken().GetToken(); got != "tok-1" {
		t.Fatalf("initial token = %q, want tok-1", got)
	}
	v1, err := h.store.GetVaultLease(h.ctx, l.GetLeaseId())
	if err != nil || v1.PolicyName != "worker-policy" {
		t.Fatalf("initial vault lease = %+v, %v; want worker-policy", v1, err)
	}

	// Periodic LeaseRenew before approval refreshes under base policy, never elevating.
	h.advance(45 * time.Minute)
	// Simulate worker reconnect with a new SessionID to also prove elevation
	// targets d.workers[WorkerClientID] across session changes.
	sess2 := h.connect("w", 1, linux())
	h.d.LeaseRenew(h.ctx, "w", sess2, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs := h.take("w")
	if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-2" {
		t.Fatalf("unapproved refresh = %v, want tok-2", msgs)
	}
	if v2, err := h.store.GetVaultLease(h.ctx, l.GetLeaseId()); err != nil || v2.PolicyName != "worker-policy" {
		t.Fatalf("vault lease after unapproved refresh = %+v, %v; want worker-policy", v2, err)
	}

	// Approve deploy card and push elevation over the reconnected worker stream.
	putDeployApproval(t, h, "appr-1", "b-deploy", hubstore.ApprovalApproved, "alice", "ship it")
	if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
		t.Fatalf("ElevateDeployLease: %v", err)
	}
	msgs = h.take("w")
	if len(msgs) != 1 {
		t.Fatalf("elevation push messages = %v, want 1 unsolicited LeaseRenewed", msgs)
	}
	ren := msgs[0].GetLeaseRenewed()
	if !ren.GetValid() || ren.GetVaultToken().GetToken() != "tok-3" {
		t.Fatalf("elevation push = %v, want valid LeaseRenewed with tok-3", ren)
	}
	if v3, err := h.store.GetVaultLease(h.ctx, l.GetLeaseId()); err != nil || v3.PolicyName != "deploy-policy" {
		t.Fatalf("vault lease after elevation = %+v, %v; want deploy-policy", v3, err)
	}

	// Completing the lease revokes all three accessors (base, refreshed, elevated).
	h.d.LeaseReport(h.ctx, "w", sess2, &hubpb.LeaseReport{
		LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Outcome: OutcomeCompleted,
	})
	rev := b.revokedAccessors()
	slices.Sort(rev)
	if !slices.Equal(rev, []string{"acc-1", "acc-2", "acc-3"}) {
		t.Fatalf("revoked accessors = %v, want [acc-1 acc-2 acc-3]", rev)
	}
}

func TestDeployLeasePlaceholderStartWithoutBasePolicy(t *testing.T) {
	h, b := deployVaultHarness(t, "")
	l, sess := dispatchDeployBead(t, h, "b-deploy", true)

	vt := l.GetVaultToken()
	if vt == nil || vt.GetToken() != "" || vt.GetAddress() != "https://vault.test" || vt.GetNamespace() != "ns" {
		t.Fatalf("placeholder vault_token = %v, want tokenless endpoint placeholder", vt)
	}
	if _, err := h.store.GetVaultLease(h.ctx, l.GetLeaseId()); err == nil {
		t.Fatal("placeholder start unexpectedly wrote a hub_vault_leases row")
	}

	// LeaseRenew before approval must not mint anything.
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs := h.take("w")
	if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
		t.Fatalf("unapproved placeholder renew = %v, want no vault_token", msgs)
	}

	// After approval, LeaseRenew catches up from ErrVaultLeaseNotFound and mints deploy-policy.
	putDeployApproval(t, h, "appr-ph", "b-deploy", hubstore.ApprovalApproved, "alice", "go")
	h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
	msgs = h.take("w")
	if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-1" {
		t.Fatalf("approved placeholder renew = %v, want tok-1", msgs)
	}
	if v, err := h.store.GetVaultLease(h.ctx, l.GetLeaseId()); err != nil || v.PolicyName != "deploy-policy" {
		t.Fatalf("vault lease after placeholder elevation = %+v, %v; want deploy-policy", v, err)
	}
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
		LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Outcome: OutcomeCompleted,
	})
	if rev := b.revokedAccessors(); !slices.Equal(rev, []string{"acc-1"}) {
		t.Fatalf("revoked = %v, want [acc-1]", rev)
	}
}

func TestDeployLeaseApprovalGating(t *testing.T) {
	t.Run("rejected card never elevates", func(t *testing.T) {
		h, _ := deployVaultHarness(t, "worker-policy")
		dispatchDeployBead(t, h, "b-deploy", true)
		putDeployApproval(t, h, "appr-rej", "b-deploy", hubstore.ApprovalRejected, "alice", "no")
		if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
			t.Fatal(err)
		}
		if msgs := h.take("w"); len(msgs) != 0 {
			t.Fatalf("rejected card unexpectedly pushed %v", msgs)
		}
	})

	t.Run("adapter card without DetailsJSON bead never matches TargetRef", func(t *testing.T) {
		h, _ := deployVaultHarness(t, "worker-policy")
		dispatchDeployBead(t, h, "b-deploy", true)
		// TargetRef is "b-deploy", but DetailsJSON has no "bead" field.
		putDeployApproval(t, h, "appr-adapter", "", hubstore.ApprovalApproved, "alice", "ok")
		if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
			t.Fatal(err)
		}
		if msgs := h.take("w"); len(msgs) != 0 {
			t.Fatalf("adapter-only card unexpectedly pushed %v", msgs)
		}
	})

	t.Run("DeployHold blocks human approval until cleared", func(t *testing.T) {
		h, _ := deployVaultHarness(t, "worker-policy")
		dispatchDeployBead(t, h, "b-deploy", true)
		putDeployApproval(t, h, "appr-human", "b-deploy", hubstore.ApprovalApproved, "alice", "ship")
		if err := h.store.UpsertReleaseTrain(h.ctx, hubstore.ReleaseTrain{
			HubRepoID: testRepo, DeployHold: true, UpdatedAt: h.d.now(), UpdatedBy: "ops",
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
			t.Fatal(err)
		}
		if msgs := h.take("w"); len(msgs) != 0 {
			t.Fatalf("DeployHold unexpectedly allowed elevation: %v", msgs)
		}
		// Clearing DeployHold allows elevation.
		if err := h.store.UpsertReleaseTrain(h.ctx, hubstore.ReleaseTrain{
			HubRepoID: testRepo, DeployHold: false, UpdatedAt: h.d.now(), UpdatedBy: "ops",
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
			t.Fatal(err)
		}
		if msgs := h.take("w"); len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-2" {
			t.Fatalf("after clearing DeployHold = %v, want tok-2", msgs)
		}
	})

	t.Run("blanket-settled elevates via LeaseRenew while active and fails closed when revoked or held", func(t *testing.T) {
		h, _ := deployVaultHarness(t, "worker-policy")
		l, sess := dispatchDeployBead(t, h, "b-deploy", true)
		exp := h.d.now().Add(time.Hour)
		if _, err := h.store.PutDeployAuth(h.ctx, hubstore.DeployAuth{
			HubRepoID: testRepo, GrantID: "grant-1", GrantedBy: "alice",
			GrantedAt: h.d.now(), ExpiresAt: &exp,
		}); err != nil {
			t.Fatal(err)
		}
		blanketNote := "approved under blanket deploy authorization (grant grant-1 by alice)"
		putDeployApproval(t, h, "appr-blanket", "b-deploy", hubstore.ApprovalApproved, "hubsupervisor", blanketNote)

		// ReleaseHold blocks blanket-settled elevation.
		if err := h.store.UpsertReleaseTrain(h.ctx, hubstore.ReleaseTrain{
			HubRepoID: testRepo, ReleaseHold: true, UpdatedAt: h.d.now(), UpdatedBy: "ops",
		}); err != nil {
			t.Fatal(err)
		}
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
		if msgs := h.take("w"); len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
			t.Fatalf("ReleaseHold unexpectedly allowed blanket elevation: %v", msgs)
		}

		// Clear ReleaseHold, then revoke grant after settlement: must NOT elevate.
		if err := h.store.UpsertReleaseTrain(h.ctx, hubstore.ReleaseTrain{
			HubRepoID: testRepo, ReleaseHold: false, UpdatedAt: h.d.now(), UpdatedBy: "ops",
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.store.RevokeDeployAuth(h.ctx, testRepo, "ops", "revoked", h.d.now()); err != nil {
			t.Fatal(err)
		}
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
		if msgs := h.take("w"); len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
			t.Fatalf("revoked blanket grant unexpectedly elevated: %v", msgs)
		}

		// Re-grant active blanket auth: LeaseRenew catches up immediately via policy mismatch.
		if _, err := h.store.PutDeployAuth(h.ctx, hubstore.DeployAuth{
			HubRepoID: testRepo, GrantID: "grant-2", GrantedBy: "alice",
			GrantedAt: h.d.now(), ExpiresAt: &exp,
		}); err != nil {
			t.Fatal(err)
		}
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
		msgs := h.take("w")
		if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-2" {
			t.Fatalf("active blanket LeaseRenew catch-up = %v, want tok-2", msgs)
		}
		if v, err := h.store.GetVaultLease(h.ctx, l.GetLeaseId()); err != nil || v.PolicyName != "deploy-policy" {
			t.Fatalf("vault lease after blanket catch-up = %+v, %v; want deploy-policy", v, err)
		}
	})

	t.Run("pre-approved bead receives elevated policy at initial dispatch", func(t *testing.T) {
		h, _ := deployVaultHarness(t, "worker-policy")
		h.repoWithDrains(hubstore.Drain{BeadID: "b-deploy"})
		putDeployApproval(t, h, "appr-pre", "b-deploy", hubstore.ApprovalApproved, "alice", "pre-approved")
		ready(h, beads.Bead("b-deploy", "deploy work", beads.WithLabels([]string{"deploy"})))
		h.connect("w", 1, linux())
		h.tick()
		got := h.leases("w")
		if len(got) != 1 || got[0].GetVaultToken().GetToken() != "tok-1" {
			t.Fatalf("pre-approved dispatch = %v, want tok-1", got)
		}
		if v, err := h.store.GetVaultLease(h.ctx, got[0].GetLeaseId()); err != nil || v.PolicyName != "deploy-policy" {
			t.Fatalf("pre-approved vault lease = %+v, %v; want deploy-policy", v, err)
		}
	})
}

func TestDeployLeaseElevationEdgeCases(t *testing.T) {
	t.Run("approval during LeasePendingAck elevates upon LeaseAck", func(t *testing.T) {
		h, _ := deployVaultHarness(t, "worker-policy")
		l, sess := dispatchDeployBead(t, h, "b-deploy", false)
		putDeployApproval(t, h, "appr-pend", "b-deploy", hubstore.ApprovalApproved, "alice", "ok")
		// ElevateDeployLease while PendingAck is a no-op; LeaseAck triggers elevation.
		if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
			t.Fatal(err)
		}
		if msgs := h.take("w"); len(msgs) != 0 {
			t.Fatalf("PendingAck unexpectedly pushed %v", msgs)
		}
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{
			LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Accepted: true,
		})
		msgs := h.take("w")
		if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-2" {
			t.Fatalf("LeaseAck elevation = %v, want tok-2", msgs)
		}
	})

	t.Run("approval after lease end is a safe no-op", func(t *testing.T) {
		h, b := deployVaultHarness(t, "worker-policy")
		l, sess := dispatchDeployBead(t, h, "b-deploy", true)
		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
			LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Outcome: OutcomeCompleted,
		})
		putDeployApproval(t, h, "appr-late", "b-deploy", hubstore.ApprovalApproved, "alice", "late")
		if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
			t.Fatal(err)
		}
		if b.mintAttempts() != 1 || len(h.take("w")) != 0 {
			t.Fatalf("late elevation minted (%d) or sent messages", b.mintAttempts())
		}
	})

	t.Run("lease ending while elevation mint is in flight revokes unrecorded accessor", func(t *testing.T) {
		h, b := deployVaultHarness(t, "worker-policy")
		l, sess := dispatchDeployBead(t, h, "b-deploy", true)
		putDeployApproval(t, h, "appr-race", "b-deploy", hubstore.ApprovalApproved, "alice", "go")

		release := make(chan struct{})
		entered := make(chan struct{})
		b.set(func(b *fakeBroker) { b.mintGate, b.mintEntered = release, entered })

		done := make(chan error, 1)
		go func() { done <- h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy") }()
		<-entered

		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
			LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Outcome: OutcomeCompleted,
		})
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("ElevateDeployLease: %v", err)
		}
		rev := b.revokedAccessors()
		if !slices.Contains(rev, "acc-2") {
			t.Fatalf("revoked = %v, want unrecorded acc-2 revoked", rev)
		}
		rows, err := h.store.ListVaultLeases(h.ctx, l.GetLeaseId())
		if err != nil || len(rows) != 1 || rows[0].TokenAccessor != "acc-1" {
			t.Fatalf("stored vault leases = %+v, %v; want only acc-1", rows, err)
		}
		if msgs := h.take("w"); len(msgs) != 0 {
			t.Fatalf("ended lease unexpectedly received %v", msgs)
		}
	})

	t.Run("approval during in-flight unapproved refresh revokes base token and mints elevated", func(t *testing.T) {
		h, b := deployVaultHarness(t, "worker-policy")
		l, sess := dispatchDeployBead(t, h, "b-deploy", true)
		h.advance(45 * time.Minute)

		release := make(chan struct{})
		entered := make(chan struct{})
		b.set(func(b *fakeBroker) { b.mintGate, b.mintEntered = release, entered })

		renewDone := make(chan struct{})
		go func() {
			defer close(renewDone)
			h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{LeaseIds: []string{l.GetLeaseId()}})
		}()
		<-entered

		// Approve and invoke ElevateDeployLease while LeaseRenew's base mint is in flight.
		putDeployApproval(t, h, "appr-inflight", "b-deploy", hubstore.ApprovalApproved, "alice", "go")
		if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
			t.Fatalf("ElevateDeployLease while refreshing: %v", err)
		}
		b.set(func(b *fakeBroker) { b.mintGate = nil })
		close(release)
		<-renewDone

		msgs := h.take("w")
		if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-3" {
			t.Fatalf("in-flight refresh upgrade = %v, want tok-3 (elevated)", msgs)
		}
		if rev := b.revokedAccessors(); !slices.Contains(rev, "acc-2") {
			t.Fatalf("revoked = %v, want superseded base acc-2 revoked", rev)
		}
		if v, err := h.store.GetVaultLease(h.ctx, l.GetLeaseId()); err != nil || v.PolicyName != "deploy-policy" {
			t.Fatalf("stored vault lease = %+v, %v; want deploy-policy", v, err)
		}
	})

	t.Run("dropped unsolicited elevation push recovers on LeaseRenew after cooldown", func(t *testing.T) {
		h, _ := deployVaultHarness(t, "worker-policy")
		l, sess := dispatchDeployBead(t, h, "b-deploy", true)
		origExp := l.GetVaultToken().GetExpiresAt()

		h.advance(5 * time.Second)
		putDeployApproval(t, h, "appr-drop", "b-deploy", hubstore.ApprovalApproved, "alice", "go")
		if err := h.d.ElevateDeployLease(h.ctx, testRepo, "b-deploy"); err != nil {
			t.Fatal(err)
		}
		// Drop the unsolicited push (worker still reports origExp).
		_ = h.take("w")

		// Immediately (within cooldown): no storm mint.
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{
			LeaseIds: []string{l.GetLeaseId()}, VaultTokenExpiresAt: map[string]string{l.GetLeaseId(): origExp},
		})
		if msgs := h.take("w"); len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken() != nil {
			t.Fatalf("within cooldown = %v, want no re-mint", msgs)
		}

		// After cooldown (>= min(RenewInterval/2, 15s) = 15s): recovers with fresh elevated token.
		h.advance(20 * time.Second)
		h.d.LeaseRenew(h.ctx, "w", sess, &hubpb.LeaseRenew{
			LeaseIds: []string{l.GetLeaseId()}, VaultTokenExpiresAt: map[string]string{l.GetLeaseId(): origExp},
		})
		msgs := h.take("w")
		if len(msgs) != 1 || msgs[0].GetLeaseRenewed().GetVaultToken().GetToken() != "tok-3" {
			t.Fatalf("after cooldown recovery = %v, want tok-3", msgs)
		}
	})
}
