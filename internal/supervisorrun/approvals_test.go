package supervisorrun

import (
	"context"
	"testing"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

func TestApprovalStoreDeployPublishResolvePersists(t *testing.T) {
	home := testHome(t)
	clock := newFakeClock()
	ctx := context.Background()
	a := NewApprovalStore(NewStore(home), clock)

	card := supervisorflows.DeployCard{ID: "deploy-1", Kind: "deploy", Repo: "r", Summary: "ship", Details: `{"x":1}`}
	if _, d, err := a.Get(ctx, "deploy-1"); err != nil || d != supervisorflows.DeployNone {
		t.Fatalf("unknown card = %q, %v; want none", d, err)
	}
	if err := a.Publish(ctx, card); err != nil {
		t.Fatal(err)
	}
	got, d, err := a.Get(ctx, "deploy-1")
	if err != nil || d != supervisorflows.DeployPending || got != card {
		t.Fatalf("after publish = %+v %q %v", got, d, err)
	}

	if err := a.Resolve(ctx, "deploy-1", supervisorflows.DeployApproved, "looks fine"); err != nil {
		t.Fatal(err)
	}

	// A fresh Store sees the decision, and the card left pending_approvals.
	fresh := NewApprovalStore(NewStore(home), clock)
	got, d, err = fresh.Get(ctx, "deploy-1")
	decided := card
	decided.Note, decided.DecidedBy, decided.ResolvedAt = "looks fine", "auto", got.ResolvedAt
	if err != nil || d != supervisorflows.DeployApproved || got != decided || got.ResolvedAt.IsZero() {
		t.Fatalf("after reload = %+v %q %v", got, d, err)
	}
	s, err := NewStore(home).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.PendingApprovals) != 0 {
		t.Fatalf("resolved card still pending: %+v", s.PendingApprovals)
	}
	rec := s.ResolvedApprovals["deploy-1"]
	if rec.Note != "looks fine" || rec.DecidedBy != "auto" || rec.ResolvedAt.IsZero() || rec.CreatedAt.IsZero() {
		t.Fatalf("decision record = %+v", rec)
	}
}

func TestApprovalStoreSelfReleaseRequestStatus(t *testing.T) {
	home := testHome(t)
	ctx := context.Background()
	a := NewApprovalStore(NewStore(home), newFakeClock())

	if st, err := a.Status(ctx, "rel-1"); err != nil || st != supervisorflows.ApprovalNone {
		t.Fatalf("unknown = %q, %v", st, err)
	}
	if err := a.Request(ctx, supervisorflows.ApprovalRequest{ID: "rel-1", Kind: "self_release", Repo: "r", Summary: "v1"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := a.Status(ctx, "rel-1"); st != supervisorflows.ApprovalPending {
		t.Fatalf("after request = %q", st)
	}
	if err := a.Resolve(ctx, "rel-1", supervisorflows.DeployRejected, "no"); err != nil {
		t.Fatal(err)
	}
	if st, _ := NewApprovalStore(NewStore(home), newFakeClock()).Status(ctx, "rel-1"); st != supervisorflows.ApprovalRejected {
		t.Fatalf("after reject = %q", st)
	}
}

func TestApprovalStoreDuplicatesAreNoOps(t *testing.T) {
	home := testHome(t)
	clock := newFakeClock()
	ctx := context.Background()
	a := NewApprovalStore(NewStore(home), clock)

	first := supervisorflows.DeployCard{ID: "d", Kind: "deploy", Summary: "first"}
	if err := a.Publish(ctx, first); err != nil {
		t.Fatal(err)
	}
	// Duplicate while pending, with different content, changes nothing.
	if err := a.Publish(ctx, supervisorflows.DeployCard{ID: "d", Kind: "deploy", Summary: "second"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Request(ctx, supervisorflows.ApprovalRequest{ID: "d", Summary: "third"}); err != nil {
		t.Fatal(err)
	}
	s, _ := NewStore(home).Load()
	if len(s.PendingApprovals) != 1 || s.PendingApprovals[0].Summary != "first" {
		t.Fatalf("pending after duplicates = %+v", s.PendingApprovals)
	}

	if err := a.Resolve(ctx, "d", supervisorflows.DeployRejected, "no"); err != nil {
		t.Fatal(err)
	}
	// Duplicate after resolution neither re-pends nor flips the decision.
	if err := a.Publish(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := a.Request(ctx, supervisorflows.ApprovalRequest{ID: "d"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Resolve(ctx, "d", supervisorflows.DeployApproved, "later"); err != nil {
		t.Fatal(err)
	}
	s, _ = NewStore(home).Load()
	if len(s.PendingApprovals) != 0 || s.ResolvedApprovals["d"].Decision != "rejected" || s.ResolvedApprovals["d"].Note != "no" {
		t.Fatalf("state after resolved duplicates = %+v", s)
	}
}

func TestApprovalStoreRejectsBadInput(t *testing.T) {
	a := NewApprovalStore(NewStore(testHome(t)), newFakeClock())
	ctx := context.Background()
	if err := a.Publish(ctx, supervisorflows.DeployCard{}); err == nil {
		t.Fatal("publish without id succeeded")
	}
	if err := a.Resolve(ctx, "x", supervisorflows.DeployPending, ""); err == nil {
		t.Fatal("resolve as pending succeeded")
	}
}

func TestApprovalStoreWithdrawDropsOnlyThePendingDeployCard(t *testing.T) {
	home := testHome(t)
	ctx := context.Background()
	a := NewApprovalStore(NewStore(home), newFakeClock())
	for _, c := range []supervisorflows.DeployCard{{ID: "d1", Kind: "deploy"}, {ID: "d2", Kind: "deploy", Repo: "r"}} {
		if err := a.Publish(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Request(ctx, supervisorflows.ApprovalRequest{ID: "rel", Kind: "self_release"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Resolve(ctx, "d2", supervisorflows.DeployApproved, "ok"); err != nil {
		t.Fatal(err)
	}
	pending, err := a.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != "d1" {
		t.Fatalf("pending deploy cards = %+v, %v; want only d1", pending, err)
	}

	for _, id := range []string{"d1", "d2"} {
		if err := a.Withdraw(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := NewStore(home).Load()
	if len(s.PendingApprovals) != 1 || s.PendingApprovals[0].ID != "rel" || s.ResolvedApprovals["d2"].Decision != "approved" {
		t.Fatalf("state = %+v; want d1 withdrawn, d2's decision kept and rel untouched", s)
	}
	if _, d, _ := a.Get(ctx, "d1"); d != supervisorflows.DeployNone {
		t.Fatalf("withdrawn card = %q; want none so it can be published afresh", d)
	}
}
