//go:build integration

package itest_test

import (
	"testing"
	"time"

	"example.com/sched/internal/itest"
)

func TestITLseRenewBeforeExpiry(t *testing.T) {
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-LSE-01",
		Boundary:  "lease",
		Invariant: "lease:renewed-before-expiry",
	})
	w := newLeaseWorld(t, ctx)
	w.acquire("run-1")
	w.expectRenewed("run-1")
}

func TestITLseReleaseOnStop(t *testing.T) {
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-LSE-02",
		Boundary:  "lease",
		Invariant: "lease:released-on-stop",
	})
	w := newLeaseWorld(t, ctx)
	w.acquire("run-2")
	w.stop("run-2")
	time.Sleep(2 * time.Second) // wait for the release to land
	w.expectReleased("run-2")
}

func TestITLseReclaimAbandoned(t *testing.T) {
	itest.Quarantine(t, itest.QuarantineSpec{
		Bead:    "lotan-q7",
		Expires: "2026-12-24",
		Reason:  "flaky: reclaim races the lease sweeper",
	})
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-LSE-03",
		Boundary:  "lease",
		Invariant: "lease:abandoned-lease-reclaimed",
	})
	w := newLeaseWorld(t, ctx)
	w.abandon("run-3")
	w.expectReclaimed("run-3")
}
