package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	usageclient "github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/usagewriter"
)

// Lifecycle rows for the usage role: who samples and publishes, the drain
// around a reload exec, and the terminal stop. Every row uses a private
// scratch HOME, real scratch Git repositories, the real user-wide lease and
// usage-writer record, the real snapshot codec, injected rotations, a fake
// sampler in place of any transport, and an injected tick.

// writerRepo is a fresh scratch Git repository, created with no inherited
// repository-selection variable able to redirect it.
func writerRepo(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", dir)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return dir
}

// recordKey is the key the usage-writer record of home holds, failing the
// test when the record is invalid.
func recordKey(t *testing.T, home string) string {
	t.Helper()
	key, err := usagewriter.ReadRecord(home)
	if err != nil {
		t.Fatalf("usage-writer record: %v", err)
	}
	return key
}

// repoKeyOf is repo's layout.RepoKey.
func repoKeyOf(t *testing.T, repo string) string {
	t.Helper()
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return layout.RepoKey
}

// fakeSampler stands in for usage.Sampler: no credential, no transport. Each
// Poll records its rotations and answers a fresh reading of pct for every
// member, sampled now. With block set it waits for block to close (or its
// context to end); with entered set it signals each entry.
type fakeSampler struct {
	mu      sync.Mutex
	pct     float64
	polls   []usageclient.Rotations
	entered chan struct{}
	block   chan struct{}
}

func (s *fakeSampler) Poll(ctx context.Context, rot usageclient.Rotations, _ *usageclient.Snapshot,
	staleAfter time.Duration,
) (usageclient.Snapshot, error) {
	s.mu.Lock()
	s.polls = append(s.polls, rot)
	pct, entered, block := s.pct, s.entered, s.block
	s.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return usageclient.Snapshot{}, ctx.Err()
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	entries := map[string]stateEntry{}
	for _, r := range rot {
		for _, m := range r.Members {
			entries[m.AccountID] = stateEntry{fetchedAt: now, five: win(pct, now.Add(time.Hour))}
		}
	}
	return snapshotOf(rot, entries, staleAfter, now), nil
}

func (s *fakeSampler) setPct(p float64) {
	s.mu.Lock()
	s.pct = p
	s.mu.Unlock()
}

func (s *fakeSampler) pollCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.polls)
}

// roleWiring is one conductor's wiring over the shared scratch home, with the
// real layout, lease, record, reader and writer, and counters on the
// writer-only seams.
type roleWiring struct {
	w        *usageWiring
	notes    *noteLog
	ticks    *fakeTicker
	passes   *passCounter
	sampler  *fakeSampler
	mu       sync.Mutex
	samplers int // newSampler calls
	writes   int // publication attempts
}

func (r *roleWiring) counts() (samplers, writes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.samplers, r.writes
}

// newRoleWiring builds repo's wiring (auth_keys anthropic and openai-codex,
// its own explicit state dir) over rotations. sampler answers the writer's
// polls; restart is the injected exec (nil: a failed exec that the row did
// not expect).
func newRoleWiring(t *testing.T, repo string, rotations *rotationBox, sampler *fakeSampler,
	tweak func(*config.Config),
) *roleWiring {
	t.Helper()
	cfg := wiringConfig(t, 900)
	cfg.RepoRoot = repo
	cfg.StateDir = filepath.Join(t.TempDir(), "state")
	cfg.Usage.AuthKeys = []string{acctBase, provCodex}
	if tweak != nil {
		tweak(&cfg)
	}
	r := &roleWiring{notes: &noteLog{}, ticks: newFakeTicker(), sampler: sampler}
	r.w = buildUsageWiring(cfg, nil, r.notes.add)
	t.Cleanup(r.w.stop)
	r.w.src.rotations = rotations.resolve
	r.w.src.ticker = r.ticks.ticker
	r.passes = newPassCounter(r.w)
	r.w.src.newSampler = func(string) usageSampler {
		r.mu.Lock()
		r.samplers++
		r.mu.Unlock()
		if sampler == nil {
			t.Error("a non-holder constructed the sampler")
			return &fakeSampler{}
		}
		return sampler
	}
	write := r.w.src.writeSnap
	r.w.src.writeSnap = func(home string, s usageclient.Snapshot, now time.Time) error {
		r.mu.Lock()
		r.writes++
		r.mu.Unlock()
		return write(home, s, now)
	}
	r.w.src.restart = func([]string) error {
		t.Error("an unexpected exec")
		return errors.New("unexpected exec")
	}
	return r
}

// TestUsageWriterOnlyTheLeaseHolderSamples is the two-loop lease row: two
// repositories with their own state dirs share one home. The first to prepare
// takes the lease, records its key and samples both providers and publishes;
// the other reads the same validated generation and never constructs or calls
// the writer, retrying the held lease each poll; a third conductor of the
// holder's own repository conducts as a follower too.
func TestUsageWriterOnlyTheLeaseHolderSamples(t *testing.T) {
	home := usageHome(t)
	repoA, repoB := writerRepo(t), writerRepo(t)
	rot := newRotationBox(acctBase, provCodex)

	sampler := &fakeSampler{pct: 40}
	a := newRoleWiring(t, repoA, rot, sampler, nil)
	if err := a.w.prepare(); err != nil {
		t.Fatalf("writer prepare: %v", err)
	}
	if _, err := usagewriter.Acquire(home); !errors.Is(err, usagewriter.ErrContended) {
		t.Fatalf("the first conductor does not hold the lease: %v", err)
	}
	if got := recordKey(t, home); got != repoKeyOf(t, repoA) {
		t.Fatalf("record = %q, want the holder's key", got)
	}
	if n, _ := a.counts(); n != 0 {
		t.Fatal("prepare constructed the sampler before ConductStart")
	}
	b := newRoleWiring(t, repoB, rot, nil, nil)
	if err := b.w.prepare(); err != nil {
		t.Fatalf("follower prepare: %v", err)
	}
	c := newRoleWiring(t, repoA, rot, nil, nil)
	if err := c.w.prepare(); err != nil {
		t.Fatalf("a second conductor of the holder's repository: %v, want a follower", err)
	}
	for name, r := range map[string]*roleWiring{"follower": b, "same-repository follower": c} {
		if r.w.life.lease != nil {
			t.Fatalf("%s took a held lease", name)
		}
		if got := r.notes.count(usageLeaseContendedLine); got != 1 {
			t.Fatalf("%s: %d contended lines, want 1: %q", name, got, r.notes.all())
		}
	}

	a.w.start()
	a.passes.wait(t) // the writer samples at once, before any tick
	if got := sampler.polls; len(got) != 1 || !reflect.DeepEqual(got[0], rot.get()) {
		t.Fatalf("sampler polls %v, want one over both rotations", got)
	}
	b.w.start()
	for i, want := range []float64{40, 40} {
		ao, bo := a.w.observeProvider(i), b.w.observeProvider(i)
		if !ao.Fresh || !bo.Fresh || ao.FreshPct != want || bo.FreshPct != want {
			t.Fatalf("provider %d: writer %+v follower %+v, want both fresh at %v from the one generation", i, ao, bo, want)
		}
	}
	// The follower re-reads on its own cadence, retries the held lease and
	// still never samples.
	sampler.setPct(60)
	a.ticks.ch <- time.Now()
	a.passes.wait(t)
	b.ticks.ch <- time.Now()
	b.passes.wait(t)
	if obs := b.w.observeProvider(1); obs.FreshPct != 60 {
		t.Fatalf("follower after the writer's next generation: %+v, want 60", obs)
	}
	if got := b.notes.count(usageLeaseContendedLine); got != 1 {
		t.Fatalf("follower retries reported the contention again: %q", b.notes.all())
	}
	for name, r := range map[string]*roleWiring{"follower": b, "same-repository follower": c} {
		if samplers, writes := r.counts(); samplers != 0 || writes != 0 {
			t.Fatalf("%s: %d sampler constructions, %d publications, want none", name, samplers, writes)
		}
	}
	if samplers, writes := a.counts(); samplers != 1 || writes != 2 {
		t.Fatalf("writer: %d sampler constructions, %d publications, want 1 and 2", samplers, writes)
	}
	if got := a.notes.count(usageBecameWriterLine); got != 1 {
		t.Fatalf("writer: %d become lines, want 1", got)
	}
}

// A one-shot tick and an election spectator never prepare or start: they keep
// a pure controller over the persisted ledger and touch no usage seam.
func TestUsageWriterTickAndSpectatorDoNoUsageIO(t *testing.T) {
	cfg := wiringConfig(t, 900)
	w := buildUsageWiring(cfg, nil, func(string) {})
	touched := []string{}
	touch := func(name string) { touched = append(touched, name) }
	w.src = usageSeams{
		layout:      func(string) (config.Layout, error) { touch("layout"); return config.Layout{}, errors.New("x") },
		acquire:     func(string) (io.Closer, error) { touch("lease"); return nil, errors.New("x") },
		writeRecord: func(string, string) error { touch("record"); return nil },
		newSampler:  func(string) usageSampler { touch("sampler"); return nil },
		rotations: func(context.Context) (usageclient.Rotations, error) {
			touch("rotations")
			return usageclient.Rotations{}, errors.New("x")
		},
		readSnap: func(string, time.Time) (usageclient.Snapshot, error) {
			touch("read")
			return usageclient.Snapshot{}, errors.New("x")
		},
		writeSnap: func(string, usageclient.Snapshot, time.Time) error { touch("publish"); return nil },
		ticker:    func(time.Duration) (<-chan time.Time, func()) { touch("ticker"); return nil, func() {} },
		restart:   func([]string) error { touch("restart"); return nil },
	}
	var seams conductor.Seams
	applyUsageWiring(&seams, cfg, w)
	if _, err := seams.Throttle.Advance(4); err != nil {
		t.Fatal(err)
	}
	w.start() // never prepared: a no-op
	w.stop()
	if len(touched) != 0 {
		t.Fatalf("usage seams touched without a conducting role: %v", touched)
	}
}

// startWriter is a prepared, started lease holder of a fresh repository over
// home, its first (immediate) pass complete unless the sampler blocks.
func startWriter(t *testing.T, sampler *fakeSampler, tweak func(*config.Config), rotations *rotationBox) *roleWiring {
	t.Helper()
	repo := writerRepo(t)
	r := newRoleWiring(t, repo, rotations, sampler, tweak)
	if err := r.w.prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	r.w.start()
	return r
}

// TestUsageWriterRestartDrainsPublicationAndResumesOnFailedExec: a reload's
// exec waits for the in-flight publication to finish; the lease stays held
// throughout, so a third contender cannot lock; a failed exec resumes exactly
// one worker under the same lease.
func TestUsageWriterRestartDrainsPublicationAndResumesOnFailedExec(t *testing.T) {
	home := usageHome(t)
	sampler := &fakeSampler{pct: 30}
	rot := newRotationBox(acctBase)
	repo := writerRepo(t)
	r := newRoleWiring(t, repo, rot, sampler, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	write := r.w.src.writeSnap
	var mu sync.Mutex
	published, first := 0, true
	r.w.src.writeSnap = func(h string, s usageclient.Snapshot, now time.Time) error {
		mu.Lock()
		block := first
		first = false
		mu.Unlock()
		if block {
			entered <- struct{}{}
			<-release
		}
		err := write(h, s, now)
		mu.Lock()
		published++
		mu.Unlock()
		return err
	}
	pausing := make(chan struct{}, 1)
	r.w.src.pausing = func() { pausing <- struct{}{} }
	var atExec struct {
		published int
		peer      error
	}
	r.w.src.restart = func(argv []string) error {
		mu.Lock()
		atExec.published = published
		mu.Unlock()
		_, atExec.peer = usagewriter.Acquire(home)
		return errors.New("exec failed")
	}
	if err := r.w.prepare(); err != nil {
		t.Fatal(err)
	}
	r.w.start()
	<-entered // the immediate pass is mid-publication

	done := make(chan error, 1)
	go func() { done <- r.w.restart(nil) }()
	<-pausing // the drain has cancelled the worker and waits for it
	if _, err := usagewriter.Acquire(home); !errors.Is(err, usagewriter.ErrContended) {
		t.Fatalf("a contender during the drain = %v, want ErrContended", err)
	}
	select {
	case err := <-done:
		t.Fatalf("restart returned (%v) while the publication was in flight", err)
	default:
	}
	close(release)
	if err := <-done; err == nil || err.Error() != "exec failed" {
		t.Fatalf("restart = %v, want the exec failure", err)
	}
	r.passes.wait(t) // the drained pass
	if atExec.published != 1 {
		t.Fatalf("publications finished at the exec = %d, want the in-flight one drained first", atExec.published)
	}
	if !errors.Is(atExec.peer, usagewriter.ErrContended) {
		t.Fatalf("a peer at the exec = %v, want the lease still held", atExec.peer)
	}
	// Exactly one worker resumed, under the same lease and sampler.
	r.ticks.ch <- time.Now()
	r.passes.wait(t)
	r.ticks.mu.Lock()
	tickers, stopped := len(r.ticks.every), r.ticks.stopped
	r.ticks.mu.Unlock()
	if tickers != 2 || stopped != 1 {
		t.Fatalf("tickers started %d stopped %d, want the drained worker and one resumed worker", tickers, stopped)
	}
	if samplers, _ := r.counts(); samplers != 1 || sampler.pollCount() != 2 {
		t.Fatalf("sampler constructions %d polls %d, want the same sampler polled again", samplers, sampler.pollCount())
	}
	if _, err := usagewriter.Acquire(home); !errors.Is(err, usagewriter.ErrContended) {
		t.Fatalf("after the failed exec a peer = %v, want the same lease held", err)
	}
}

// A successful exec never returns to this image; the stand-in returns nil and
// the worker must stay drained, the lease held until the process (here: stop)
// ends, and the exec prints nothing. Only then can a fresh image take a new
// lease; an image that tries earlier follows with no I/O beyond the attempt.
func TestUsageWriterSuccessfulExecLeavesNoWorkAndTheNextImageReacquires(t *testing.T) {
	home := usageHome(t)
	rot := newRotationBox(acctBase)
	repo := writerRepo(t)
	old := newRoleWiring(t, repo, rot, &fakeSampler{pct: 20}, nil)
	execs := 0
	old.w.src.restart = func([]string) error { execs++; return nil }
	if err := old.w.prepare(); err != nil {
		t.Fatal(err)
	}
	old.w.start()
	old.passes.wait(t)
	before := len(old.notes.all())
	if err := old.w.restart(nil); err != nil || execs != 1 {
		t.Fatalf("restart = %v after %d execs", err, execs)
	}
	if got := old.notes.all()[before:]; len(got) != 0 {
		t.Fatalf("a successful exec printed %q, want nothing", got)
	}
	select {
	case old.ticks.ch <- time.Now():
		t.Fatal("a worker is still live after the exec")
	default:
	}
	early := newRoleWiring(t, repo, rot, nil, nil)
	if err := early.w.prepare(); err != nil || early.w.life.lease != nil {
		t.Fatalf("a new image before the old one ended: %v (lease %v), want a follower", err, early.w.life.lease)
	}
	old.w.stop() // the old image ends; the kernel closes its lease
	fresh := newRoleWiring(t, repo, rot, &fakeSampler{pct: 25}, nil)
	if err := fresh.w.prepare(); err != nil {
		t.Fatalf("the next image's prepare: %v", err)
	}
	fresh.w.start()
	fresh.passes.wait(t)
	if obs := fresh.w.observe(); !obs.Fresh || obs.FreshPct != 25 {
		t.Fatalf("the next image's generation: %+v", obs)
	}
	if samplers, writes := early.counts(); samplers != 0 || writes != 0 {
		t.Fatalf("the following image sampled %d / published %d", samplers, writes)
	}
	if _, err := usagewriter.Acquire(home); !errors.Is(err, usagewriter.ErrContended) {
		t.Fatalf("the next image does not hold the lease: %v", err)
	}
}

// A failed publication keeps the previous disk generation, feeds a stale-only
// view and one categorical notice; the next good publication recovers.
func TestUsageWriterPublicationFailureKeepsTheDiskGeneration(t *testing.T) {
	home := usageHome(t)
	sampler := &fakeSampler{pct: 40}
	r := startWriter(t, sampler, nil, newRotationBox(acctBase))
	r.passes.wait(t)
	path := filepath.Join(home, usageclient.SnapshotFileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write := r.w.src.writeSnap
	failing := true
	r.w.src.writeSnap = func(h string, s usageclient.Snapshot, now time.Time) error {
		if failing {
			return usageclient.ErrSnapshotIO
		}
		return write(h, s, now)
	}
	sampler.setPct(70)
	r.ticks.ch <- time.Now()
	r.passes.wait(t)
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the failed publication changed the disk generation (%v)", err)
	}
	if obs := r.w.observe(); obs.Fresh || !obs.Detected || obs.AnyPct != 40 {
		t.Fatalf("after a failed publication: %+v, want the previous 40%% as a stale lower bound only", obs)
	}
	// The first notice is the activation read before the first publication.
	want := []string{usageReadPrefix + "it is missing", usageReadPrefix + "the designated writer could not publish it"}
	if got := filterPrefix(r.notes.all(), usageReadPrefix); !reflect.DeepEqual(got, want) {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	failing = false
	r.ticks.ch <- time.Now()
	r.passes.wait(t)
	if obs := r.w.observe(); !obs.Fresh || obs.FreshPct != 70 {
		t.Fatalf("after recovery: %+v, want fresh 70%%", obs)
	}
}

// With discover_accounts off the throttle pools only each provider's base
// member, while the writer still samples and publishes both full rotations.
func TestUsageWriterDiscoverFalsePublishesTheFullRotations(t *testing.T) {
	home := usageHome(t)
	rot := newRotationBox(acctBase, acct2, provCodex, provCodex+"-2")
	sampler := &fakeSampler{pct: 10}
	r := startWriter(t, sampler, func(c *config.Config) { c.Usage.DiscoverAccounts = false }, rot)
	r.passes.wait(t)
	if !reflect.DeepEqual(sampler.polls[0], rot.get()) {
		t.Fatalf("sampled %v, want both full rotations", sampler.polls[0])
	}
	snap, err := usageclient.ReadSnapshot(home, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.Match(rot.get()); err != nil {
		t.Fatalf("published generation does not hold the full rotations: %v", err)
	}
	var keys []string
	for _, v := range r.w.accountViews(time.Now()) {
		keys = append(keys, v.provider+"/"+v.key)
	}
	if want := []string{"anthropic/anthropic", "openai-codex/openai-codex"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("pooled %v, want only the base members %v", keys, want)
	}
}

// A sample cancelled by the terminal stop is never published, and the lease
// is released only after the worker has finished.
func TestUsageWriterStopCancelsTheSampleBeforePublishing(t *testing.T) {
	home := usageHome(t)
	sampler := &fakeSampler{pct: 50, entered: make(chan struct{}, 1), block: make(chan struct{})}
	r := startWriter(t, sampler, nil, newRotationBox(acctBase))
	<-sampler.entered
	r.w.stop()
	if _, writes := r.counts(); writes != 0 {
		t.Fatalf("%d publications of a cancelled sample", writes)
	}
	if _, err := os.Stat(filepath.Join(home, usageclient.SnapshotFileName)); !os.IsNotExist(err) {
		t.Fatalf("a snapshot exists after a cancelled sample: %v", err)
	}
	l, err := usagewriter.Acquire(home)
	if err != nil {
		t.Fatalf("the lease was not released by stop: %v", err)
	}
	_ = l.Close()
}

// The production rotation source reads only the stock policy beside the
// configured auth store: an explicit enabled pool there is the resolved
// rotation; an agent directory that is not absolute is unresolved.
func TestUsageWriterStockRotationsComeFromTheAuthStoreDirectory(t *testing.T) {
	repo := t.TempDir()
	agent := t.TempDir()
	auth := filepath.Join(agent, "auth.json")
	policy := `{"subscriptions":[{"provider":"anthropic","index":2}],` +
		`"pools":[{"name":"c","baseProvider":"anthropic","enabled":true,"members":["anthropic","anthropic-2"]}]}`
	if err := os.WriteFile(filepath.Join(agent, usageclient.PolicyFileName), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	rot, err := stockRotations(repo, auth)(context.Background())
	if err != nil {
		t.Fatalf("enabled pool: %v", err)
	}
	var names []string
	for _, m := range rot[0].Members {
		names = append(names, m.PiProvider)
	}
	if rot[0].Provider != usageclient.Anthropic || rot[1].Provider != usageclient.Codex ||
		!reflect.DeepEqual(names, []string{"anthropic", "anthropic-2"}) {
		t.Fatalf("enabled pool: rotations %+v, want the pool's members for anthropic", rot)
	}
	for _, relative := range []string{"", "auth.json", "~/.pi/agent/auth.json"} {
		if _, err := stockRotations(repo, relative)(context.Background()); !errors.Is(err, usageclient.ErrRotationUnresolved) {
			t.Fatalf("auth_file %q: %v, want ErrRotationUnresolved", relative, err)
		}
	}
}

// A malformed hand-written usage-writer file is never read: the lease holder
// replaces it with its own key and samples.
func TestUsageWriterMalformedRecordIsReplacedByTheHolder(t *testing.T) {
	home := usageHome(t)
	repo := writerRepo(t)
	if err := os.WriteFile(filepath.Join(home, usagewriter.RecordFileName), []byte("not-a-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sampler := &fakeSampler{pct: 35}
	r := newRoleWiring(t, repo, newRotationBox(acctBase), sampler, nil)
	if err := r.w.prepare(); err != nil {
		t.Fatalf("prepare = %v, want the lease holder", err)
	}
	if got := recordKey(t, home); got != repoKeyOf(t, repo) {
		t.Fatalf("record = %q, want the holder's key", got)
	}
	r.w.start()
	r.passes.wait(t)
	if obs := r.w.observe(); !obs.Fresh || obs.FreshPct != 35 {
		t.Fatalf("the holder's generation: %+v, want fresh 35%%", obs)
	}
	if got := r.notes.count(usageRecordFailedPrefix); got != 0 {
		t.Fatalf("a replaceable record reported a write failure: %q", r.notes.all())
	}
}

// A directory planted at the usage-writer name makes the record write fail:
// the failure is reported once, and the holder keeps sampling and publishing.
func TestUsageWriterRecordWriteFailureIsReportedOnceAndSamplingContinues(t *testing.T) {
	home := usageHome(t)
	repo := writerRepo(t)
	planted := filepath.Join(home, usagewriter.RecordFileName)
	if err := os.Mkdir(planted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(planted, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sampler := &fakeSampler{pct: 45}
	r := newRoleWiring(t, repo, newRotationBox(acctBase), sampler, nil)
	if err := r.w.prepare(); err != nil {
		t.Fatalf("prepare = %v, want the lease holder", err)
	}
	r.w.start()
	r.passes.wait(t)
	for range 2 {
		r.ticks.ch <- time.Now()
		r.passes.wait(t)
	}
	if got := r.notes.count(usageRecordFailedPrefix); got != 1 {
		t.Fatalf("%d record failure reports, want 1: %q", got, r.notes.all())
	}
	if _, writes := r.counts(); writes != 3 || sampler.pollCount() != 3 {
		t.Fatalf("publications %d polls %d, want sampling to continue (3 each)", writes, sampler.pollCount())
	}
	if obs := r.w.observe(); !obs.Fresh || obs.FreshPct != 45 {
		t.Fatalf("the holder's generation: %+v, want fresh 45%%", obs)
	}
	for _, line := range r.notes.all() {
		if strings.Contains(line, home) {
			t.Fatalf("a usage line names the resolved home: %q", line)
		}
	}
}

// Through the real serve path, a conductor whose lease another process holds
// conducts as a follower: it reports the held lease once and dispatches.
func TestUsageWriterContendedServeConductsAsAFollower(t *testing.T) {
	home := usageHome(t)
	repo := writerRepo(t)
	holder, err := usagewriter.Acquire(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	useCountingUsageWiring(t)
	fleet := &recordingFleet{}
	stubConductSeams(t, fleet)
	var diag lockedBuffer
	old := emitErr
	t.Cleanup(func() { emitErr = old })
	emitErr = &diag
	cfgPath := writeUsageConfig(t, "[usage]\npoll_seconds = 30\n")
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", repo, "--state-dir", filepath.Join(t.TempDir(), "state"), "--config", cfgPath,
		"--session", "probe-not-real", "serve", "--max-ticks", "1", "--no-reload"}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("serve exit %d stderr=%s, want a conducting follower", code, stderr.String())
	}
	if n := len(fleet.seen()); n == 0 {
		t.Fatal("the contended conductor never dispatched")
	}
	if got := strings.Count(diag.String(), usageLeaseContendedLine); got != 1 {
		t.Fatalf("%d contended lines on stderr, want 1: %q", got, diag.String())
	}
	if strings.Contains(diag.String(), usageReleasedWriterLine) {
		t.Fatalf("a follower printed the release line: %q", diag.String())
	}
	if _, err := os.Stat(filepath.Join(home, usageclient.SnapshotFileName)); !os.IsNotExist(err) {
		t.Fatalf("the follower published: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, usagewriter.RecordFileName)); !os.IsNotExist(err) {
		t.Fatalf("the follower wrote the usage-writer record: %v", err)
	}
}
