//go:build linux

package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/usagewriter"
)

// Election rows over the real usagewriter lease and record on a scratch HOME
// and real scratch Git repositories.

// openFDs is the number of descriptors this process has open.
func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// A ~/.lotan at the installer's 0755 is not a private home: the conductor
// conducts as a follower, prints the not-private line once across many
// polls, and neither repairs the home nor writes a record.
func TestUsageElectionNonPrivateHomeFollowsAndReportsOnce(t *testing.T) {
	home := usageHome(t)
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	r := newRoleWiring(t, writerRepo(t), newRotationBox(acctBase), nil, nil)
	if err := r.w.prepare(); err != nil {
		t.Fatalf("prepare = %v, want a follower", err)
	}
	r.w.start()
	for range 3 {
		r.ticks.ch <- time.Now()
		r.passes.wait(t)
	}
	if got := r.notes.count(usageLeaseUnsafeLine); got != 1 {
		t.Fatalf("%d not-private lines, want 1: %q", got, r.notes.all())
	}
	if r.w.writer() != nil {
		t.Fatal("a non-private home produced a writer")
	}
	info, err := os.Stat(home)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("the home was changed: %v %v", info.Mode(), err)
	}
	if _, err := os.Lstat(filepath.Join(home, usagewriter.RecordFileName)); !os.IsNotExist(err) {
		t.Fatalf("a follower wrote the record: %v", err)
	}
	if samplers, writes := r.counts(); samplers != 0 || writes != 0 {
		t.Fatalf("a follower sampled %d / published %d", samplers, writes)
	}
}

// Two repositories on one private home: one writer, one follower. Contended
// retries leak no descriptor; once the writer stops, the follower takes the
// lease at its next pass, the record holds its key and it samples in that
// same pass.
func TestUsageElectionFollowerTakesOverWhenTheWriterStops(t *testing.T) {
	home := usageHome(t)
	repoA, repoB := writerRepo(t), writerRepo(t)
	rot := newRotationBox(acctBase)
	a := newRoleWiring(t, repoA, rot, &fakeSampler{pct: 20}, nil)
	sampledB := &fakeSampler{pct: 55}
	b := newRoleWiring(t, repoB, rot, sampledB, nil)
	if err := a.w.prepare(); err != nil {
		t.Fatal(err)
	}
	if err := b.w.prepare(); err != nil {
		t.Fatal(err)
	}
	a.w.start()
	a.passes.wait(t)
	b.w.start()
	if a.w.writer() == nil || b.w.writer() != nil {
		t.Fatal("want exactly the first conductor as the writer")
	}
	if got := recordKey(t, home); got != repoKeyOf(t, repoA) {
		t.Fatalf("record = %q, want the writer's key", got)
	}

	// Contended retries: one Acquire per pass, no descriptor left behind.
	b.ticks.ch <- time.Now()
	b.passes.wait(t)
	before := openFDs(t)
	for range 20 {
		b.ticks.ch <- time.Now()
		b.passes.wait(t)
	}
	if after := openFDs(t); after > before {
		t.Fatalf("open descriptors grew %d -> %d across 20 contended retries", before, after)
	}
	if samplers, _ := b.counts(); samplers != 0 {
		t.Fatal("a follower sampled while the writer ran")
	}

	a.w.stop()
	if got := a.notes.count(usageReleasedWriterLine); got != 1 {
		t.Fatalf("the stopped writer printed %d release lines, want 1", got)
	}
	b.ticks.ch <- time.Now()
	b.passes.wait(t)
	if b.w.writer() == nil || sampledB.pollCount() != 1 {
		t.Fatalf("the follower did not take over and sample in that pass (polls %d)", sampledB.pollCount())
	}
	if got := recordKey(t, home); got != repoKeyOf(t, repoB) {
		t.Fatalf("record after the takeover = %q, want the follower's key", got)
	}
	if got := b.notes.count(usageBecameWriterLine); got != 1 {
		t.Fatalf("%d become lines, want 1", got)
	}
	if obs := b.w.observe(); !obs.Fresh || obs.FreshPct != 55 {
		t.Fatalf("the new writer's generation: %+v, want fresh 55%%", obs)
	}
	if _, err := usagewriter.Acquire(home); !errors.Is(err, usagewriter.ErrContended) {
		t.Fatalf("the new writer does not hold the lease: %v", err)
	}
}
