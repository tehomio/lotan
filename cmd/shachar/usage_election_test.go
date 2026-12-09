package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	usageclient "github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/usagewriter"
)

// Election rows over fake lease and record seams: prepare never refuses over
// the lease, a follower retries once per pass, the acquisition is the role
// boundary (record, then the become line, then sampling), and every report is
// printed once. The snapshot codec is the real one on a scratch home.

// electionKey is the fake layout's repository key.
var electionKey = strings.Repeat("ab", 32)

// fakeLease is a lease handle that counts its closes.
type fakeLease struct {
	mu     sync.Mutex
	closes int
}

func (l *fakeLease) Close() error {
	l.mu.Lock()
	l.closes++
	l.mu.Unlock()
	return nil
}

// electionFake scripts the lease and record seams and logs, in order, every
// acquire, record write and sampler poll.
type electionFake struct {
	mu        sync.Mutex
	acquire   []error // one result per attempt; the last repeats
	acquires  int
	recordErr error
	records   []string // the keys written
	events    []string
	lease     *fakeLease
	samplers  int
}

func (f *electionFake) log(ev string) {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
}

func (f *electionFake) snapshot() (acquires int, records []string, events []string, samplers int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acquires, append([]string(nil), f.records...), append([]string(nil), f.events...), f.samplers
}

// recordingSampler logs each Poll before delegating.
type recordingSampler struct {
	inner *fakeSampler
	log   func(string)
}

func (s recordingSampler) Poll(ctx context.Context, rot usageclient.Rotations, prev *usageclient.Snapshot,
	staleAfter time.Duration,
) (usageclient.Snapshot, error) {
	s.log("poll")
	return s.inner.Poll(ctx, rot, prev, staleAfter)
}

// electionRig is one wiring over the fake seams.
type electionRig struct {
	w       *usageWiring
	fake    *electionFake
	notes   *noteLog
	ticks   *fakeTicker
	passes  *passCounter
	sampler *fakeSampler
	home    string
}

// newElectionRig builds a wiring whose layout is a Git layout (git false: the
// non-Git fallback) over a scratch private home, with the scripted acquire
// results.
func newElectionRig(t *testing.T, git bool, acquire ...error) *electionRig {
	t.Helper()
	home := usageHome(t)
	fake := &electionFake{acquire: acquire, lease: &fakeLease{}}
	r := &electionRig{fake: fake, notes: &noteLog{}, ticks: newFakeTicker(), sampler: &fakeSampler{pct: 30}, home: home}
	r.w = buildUsageWiring(wiringConfig(t, 900), nil, r.notes.add)
	t.Cleanup(r.w.stop)
	layout := config.Layout{UsageSnapshotPath: filepath.Join(home, usageclient.SnapshotFileName), RepoKey: electionKey}
	if git {
		layout.GitCommonDir = "/scratch/repo/.git"
	}
	r.w.src.layout = func(string) (config.Layout, error) { return layout, nil }
	r.w.src.acquire = func(string) (io.Closer, error) {
		fake.mu.Lock()
		fake.acquires++
		err := fake.acquire[0]
		if len(fake.acquire) > 1 {
			fake.acquire = fake.acquire[1:]
		}
		fake.events = append(fake.events, "acquire")
		fake.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return fake.lease, nil
	}
	r.w.src.writeRecord = func(_, key string) error {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.records = append(fake.records, key)
		fake.events = append(fake.events, "record")
		return fake.recordErr
	}
	r.w.src.newSampler = func(string) usageSampler {
		fake.mu.Lock()
		fake.samplers++
		fake.mu.Unlock()
		return recordingSampler{inner: r.sampler, log: fake.log}
	}
	r.w.src.rotations = newRotationBox(acctBase).resolve
	r.w.src.ticker = r.ticks.ticker
	r.w.src.restart = func([]string) error { return nil }
	r.passes = newPassCounter(r.w)
	return r
}

// tick runs n worker passes.
func (r *electionRig) tick(t *testing.T, n int) {
	t.Helper()
	for range n {
		r.ticks.ch <- time.Now()
		r.passes.wait(t)
	}
}

// requireNoHomePath fails when any line names the resolved home.
func (r *electionRig) requireNoHomePath(t *testing.T) {
	t.Helper()
	for _, line := range r.notes.all() {
		if strings.Contains(line, r.home) {
			t.Fatalf("a usage line names the resolved home: %q", line)
		}
	}
}

// A held lease in prepare is no refusal: the conductor follows, reports the
// held lease once, and retries exactly once per pass without reporting again.
func TestUsageElectionContendedPrepareFollowsAndReportsOnce(t *testing.T) {
	r := newElectionRig(t, true, usagewriter.ErrContended)
	if err := r.w.prepare(); err != nil {
		t.Fatalf("prepare = %v, want nil", err)
	}
	if r.w.life.lease != nil {
		t.Fatal("a contended prepare stored a lease")
	}
	r.w.start() // the start pass is the bounded disk validation only
	if n, _, _, _ := r.fake.snapshot(); n != 1 {
		t.Fatalf("acquires after start = %d, want prepare's one", n)
	}
	for pass := 1; pass <= 3; pass++ {
		r.tick(t, 1)
		if n, _, _, _ := r.fake.snapshot(); n != 1+pass {
			t.Fatalf("acquires after pass %d = %d, want exactly one per pass", pass, n)
		}
	}
	if got := r.notes.count(usageLeaseContendedLine); got != 1 {
		t.Fatalf("%d contended lines, want 1: %q", got, r.notes.all())
	}
	if _, records, _, samplers := r.fake.snapshot(); len(records) != 0 || samplers != 0 {
		t.Fatalf("a follower wrote %d records and built %d samplers", len(records), samplers)
	}
	r.w.stop()
	if got := r.notes.count(usageReleasedWriterLine); got != 0 {
		t.Fatalf("a follower printed the release line: %q", r.notes.all())
	}
}

// Every other lease failure is no refusal either: the conductor follows and
// prints the failure's category line once across many polls, naming only the
// literal ~/.shachar.
func TestUsageElectionLeaseErrorsFollowAndReportTheirCategoryOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		line string
	}{
		"missing home":     {usagewriter.ErrMissing, usageLeaseMissingLine},
		"non-private home": {usagewriter.ErrUnsafe, usageLeaseUnsafeLine},
		"unavailable":      {usagewriter.ErrUnavailable, usageLeaseUnavailableLine},
		"anything else":    {errors.New("boom"), usageLeaseUnavailableLine},
	} {
		t.Run(name, func(t *testing.T) {
			r := newElectionRig(t, true, tc.err)
			if err := r.w.prepare(); err != nil {
				t.Fatalf("prepare = %v, want nil", err)
			}
			r.w.start()
			r.tick(t, 4)
			if n, _, _, _ := r.fake.snapshot(); n != 5 {
				t.Fatalf("acquires = %d, want prepare's and one per pass", n)
			}
			if got := r.notes.count(tc.line); got != 1 {
				t.Fatalf("%d %q lines, want 1: %q", got, tc.line, r.notes.all())
			}
			if strings.Contains(tc.line, "~/.shachar") == (tc.line == usageLeaseUnavailableLine) {
				t.Fatalf("line %q: only the home categories name ~/.shachar", tc.line)
			}
			r.requireNoHomePath(t)
			if r.w.writer() != nil {
				t.Fatal("a failed lease became the writer")
			}
		})
	}
}

// A category change is reported once more; going back to a category reported
// just before is not reported again.
func TestUsageElectionLeaseErrorReportedAgainOnlyWhenItsCategoryChanges(t *testing.T) {
	r := newElectionRig(t, true, usagewriter.ErrMissing, usagewriter.ErrMissing, usagewriter.ErrUnsafe,
		usagewriter.ErrUnsafe, usagewriter.ErrContended)
	if err := r.w.prepare(); err != nil {
		t.Fatal(err)
	}
	r.w.start()
	r.tick(t, 5)
	want := []string{usageLeaseMissingLine, usageLeaseUnsafeLine}
	var got []string
	for _, l := range r.notes.all() {
		if strings.HasPrefix(l, "usage: ") && !strings.HasPrefix(l, usageReadPrefix) {
			got = append(got, l)
		}
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lease lines %q, want %q", got, want)
	}
}

// A follower that gets the lease at a pass writes the record with the
// layout's RepoKey before the first poll, samples in that same pass, prints
// the become line once and contends no more.
func TestUsageElectionTakeoverRecordsBeforeTheFirstPollAndSamplesInThatPass(t *testing.T) {
	r := newElectionRig(t, true, usagewriter.ErrContended, usagewriter.ErrContended, nil)
	if err := r.w.prepare(); err != nil {
		t.Fatal(err)
	}
	r.w.start()
	r.tick(t, 1) // still contended
	if r.sampler.pollCount() != 0 {
		t.Fatal("a follower sampled")
	}
	r.tick(t, 1) // the takeover pass
	acquires, records, events, samplers := r.fake.snapshot()
	if acquires != 3 || samplers != 1 || r.sampler.pollCount() != 1 {
		t.Fatalf("takeover: acquires %d samplers %d polls %d, want 3, 1, 1", acquires, samplers, r.sampler.pollCount())
	}
	if len(records) != 1 || records[0] != electionKey {
		t.Fatalf("records %q, want the layout's RepoKey once", records)
	}
	if want := "acquire,acquire,acquire,record,poll"; strings.Join(events, ",") != want {
		t.Fatalf("events %v, want %s", events, want)
	}
	if obs := r.w.observe(); !obs.Fresh || obs.FreshPct != 30 {
		t.Fatalf("the takeover pass published nothing usable: %+v", obs)
	}
	r.tick(t, 2)
	if acquires, _, _, _ := r.fake.snapshot(); acquires != 3 || r.sampler.pollCount() != 3 {
		t.Fatalf("after the takeover: acquires %d polls %d, want no more attempts and one poll per pass",
			acquires, r.sampler.pollCount())
	}
	if got := r.notes.count(usageBecameWriterLine); got != 1 {
		t.Fatalf("%d become lines, want 1", got)
	}
	r.w.stop()
	r.w.stop()
	if got := r.notes.count(usageReleasedWriterLine); got != 1 || r.fake.lease.closes != 1 {
		t.Fatalf("release lines %d closes %d, want 1 and 1", got, r.fake.lease.closes)
	}
}

// A record write that fails at a takeover is reported once and the writer
// keeps sampling and publishing.
func TestUsageElectionRecordFailureIsReportedOnceAndSamplingContinues(t *testing.T) {
	r := newElectionRig(t, true, usagewriter.ErrContended, nil)
	r.fake.recordErr = errors.New("usagewriter: cannot write the usage writer record: no room")
	if err := r.w.prepare(); err != nil {
		t.Fatal(err)
	}
	r.w.start()
	r.tick(t, 3)
	if got := r.notes.count(usageRecordFailedPrefix); got != 1 {
		t.Fatalf("%d record failure lines, want 1: %q", got, r.notes.all())
	}
	if r.sampler.pollCount() != 3 {
		t.Fatalf("polls %d, want sampling to continue every pass", r.sampler.pollCount())
	}
	if got := r.notes.count(usageBecameWriterLine); got != 1 {
		t.Fatalf("%d become lines, want 1", got)
	}
}

// A prepare-time holder samples at start, and a successful restart exec
// prints nothing; its stop prints the release line once.
func TestUsageElectionHolderRestartPrintsNothingAndStopReleasesOnce(t *testing.T) {
	r := newElectionRig(t, true, nil)
	if err := r.w.prepare(); err != nil {
		t.Fatal(err)
	}
	r.w.start()
	r.passes.wait(t) // the immediate writer pass
	if r.sampler.pollCount() != 1 {
		t.Fatalf("polls %d, want the immediate pass", r.sampler.pollCount())
	}
	before := len(r.notes.all())
	if err := r.w.restart(nil); err != nil {
		t.Fatal(err)
	}
	if got := r.notes.all()[before:]; len(got) != 0 {
		t.Fatalf("a successful exec printed %q", got)
	}
	r.w.stop()
	if got := r.notes.count(usageReleasedWriterLine); got != 1 {
		t.Fatalf("%d release lines, want 1", got)
	}
}

// A non-Git layout never contends: no acquire, no record, no lease line,
// across many passes.
func TestUsageElectionNonGitLayoutNeverContends(t *testing.T) {
	r := newElectionRig(t, false, nil)
	if err := r.w.prepare(); err != nil {
		t.Fatal(err)
	}
	r.w.start()
	r.tick(t, 3)
	acquires, records, _, samplers := r.fake.snapshot()
	if acquires != 0 || len(records) != 0 || samplers != 0 {
		t.Fatalf("a non-Git layout: acquires %d records %d samplers %d, want none", acquires, len(records), samplers)
	}
	for _, line := range []string{usageLeaseContendedLine, usageBecameWriterLine, usageLeaseUnavailableLine} {
		if r.notes.count(line) != 0 {
			t.Fatalf("a non-Git layout printed %q", line)
		}
	}
}

// The acquisition in prepare is the role boundary: when conduct start then
// fails (start never runs), the record was written and the become line
// printed already, no sampler was built, and stop prints the release line
// once.
func TestUsageElectionHolderWhoseConductNeverStartedReleasesOnce(t *testing.T) {
	r := newElectionRig(t, true, nil)
	if err := r.w.prepare(); err != nil {
		t.Fatal(err)
	}
	_, records, events, samplers := r.fake.snapshot()
	if len(records) != 1 || records[0] != electionKey || samplers != 0 {
		t.Fatalf("after prepare: records %q samplers %d, want the key once and no sampler", records, samplers)
	}
	if strings.Join(events, ",") != "acquire,record" {
		t.Fatalf("events %v, want the acquire then the record", events)
	}
	if got := r.notes.count(usageBecameWriterLine); got != 1 {
		t.Fatalf("%d become lines after prepare, want 1", got)
	}
	r.w.stop()
	r.w.stop()
	if got := r.notes.count(usageReleasedWriterLine); got != 1 || r.fake.lease.closes != 1 {
		t.Fatalf("release lines %d closes %d, want 1 and 1", got, r.fake.lease.closes)
	}
	if r.sampler.pollCount() != 0 {
		t.Fatal("a holder whose conduct never started sampled")
	}
}

// The only refusal is an unresolvable layout.
func TestUsageElectionOnlyAnUnresolvableLayoutRefuses(t *testing.T) {
	r := newElectionRig(t, true, nil)
	r.w.src.layout = func(string) (config.Layout, error) { return config.Layout{}, errors.New("no home") }
	if err := r.w.prepare(); err == nil || !strings.HasPrefix(err.Error(), "usage: ") {
		t.Fatalf("prepare = %v, want the usage: layout refusal", err)
	}
	if n, _, _, _ := r.fake.snapshot(); n != 0 {
		t.Fatalf("an unresolvable layout tried the lease %d times", n)
	}
}
