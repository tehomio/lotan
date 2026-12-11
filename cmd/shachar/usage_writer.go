package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/reload"
	usageclient "github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/usagewriter"
)

// The usage role and worker lifecycle of usageWiring: who may sample and
// publish, and the one cancellable worker that does each role's passes.
//
//	prepare  (PrepareConduct, before ConductStart)  resolve the private home;
//	         a Git repository tries the user-wide lease once (the holder is
//	         the writer, anyone else follows) and never refuses over it
//	start    (OnConduct, after ConductStart)  one bounded disk validation,
//	         then the worker: a writer samples at once and every poll, a
//	         follower retries the lease and, still following, re-reads every
//	         poll
//	restart  (Seams.Restart)  drain the worker, exec, resume it if the exec
//	         failed, under the same lease
//	stop     (deferred by runConduct)  drain the worker, then release the lease
//
// The election helpers and their fixed lines live in usage_election.go.
//
// Construction is I/O-free; nothing here runs for a spectator that never wins
// its local election, a one-shot tick or an API-mode fleet.

// usageSampler is the writer-only producer: usage.Sampler's Poll.
type usageSampler interface {
	Poll(ctx context.Context, rotations usageclient.Rotations, previous *usageclient.Snapshot,
		staleAfter time.Duration) (usageclient.Snapshot, error)
}

// usageSeams are the wiring's source, role and lifecycle seams; the
// production values come from productionUsageSeams.
type usageSeams struct {
	// layout resolves the home layout of a repository root.
	layout func(repoRoot string) (config.Layout, error)
	// acquire takes the user-wide usage-writer lease of a private home.
	acquire func(home string) (io.Closer, error)
	// writeRecord replaces the diagnostic usage-writer record of a private
	// home with a repository key. Only a new lease holder calls it.
	writeRecord func(home, key string) error
	// newSampler constructs the writer-only sampler over the auth store. Only
	// the lease holder ever calls it.
	newSampler func(authFile string) usageSampler
	// rotations resolves the two effective stock rotations, credential-free.
	rotations func(ctx context.Context) (usageclient.Rotations, error)
	// readSnap is the validating snapshot reader every role uses.
	readSnap func(home string, now time.Time) (usageclient.Snapshot, error)
	// writeSnap is the atomic snapshot publication.
	writeSnap func(home string, s usageclient.Snapshot, now time.Time) error
	// ticker is the poll cadence: a channel of ticks and its stop.
	ticker func(d time.Duration) (<-chan time.Time, func())
	// restart replaces the process (reload.Restart).
	restart func(argv []string) error

	// passed, when set, is called after every worker pass (a test hook).
	passed func()
	// pausing, when set, is called once a drain has cancelled the worker and
	// before it waits for it (a test hook).
	pausing func()
}

// productionUsageSeams are the real seams for the repository at repoRoot with
// the configured auth store authFile.
func productionUsageSeams(repoRoot, authFile string) usageSeams {
	return usageSeams{
		layout: config.ResolveLayout,
		acquire: func(home string) (io.Closer, error) {
			return usagewriter.Acquire(home)
		},
		writeRecord: usagewriter.WriteRecord,
		newSampler:  func(authFile string) usageSampler { return usageclient.NewSampler(authFile) },
		rotations:   stockRotations(repoRoot, authFile),
		readSnap:    usageclient.ReadSnapshot,
		writeSnap:   usageclient.WriteSnapshot,
		ticker: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		},
		restart: reload.Restart,
	}
}

// stockRotations resolves the rotations of the repository at repoRoot from
// the stock policy of Pi's agent directory: the directory of the configured
// usage.auth_file, where the stock extension keeps its global policy beside
// the auth store the writer samples with. Only the policy files are read; the
// auth store is never opened here. An agent directory that is not absolute is
// an unresolved rotation, never an empty one.
func stockRotations(repoRoot, authFile string) func(ctx context.Context) (usageclient.Rotations, error) {
	agentDir := filepath.Dir(authFile)
	return func(ctx context.Context) (usageclient.Rotations, error) {
		if authFile == "" || !filepath.IsAbs(agentDir) {
			return usageclient.Rotations{}, usageclient.ErrRotationUnresolved
		}
		return usageclient.ResolveRotations(ctx, repoRoot, usageclient.NewStockPolicy(agentDir))
	}
}

// usageLife is the role and worker state, guarded by mu (a leaf lock).
type usageLife struct {
	mu                         sync.Mutex
	prepared, started, stopped bool
	home                       string // the private ~/.shachar, set by prepare
	repoKey                    string // layout.RepoKey, the key the record names
	// contends is true only for a Git layout; a non-Git one never tries the
	// lease and follows forever.
	contends bool
	// lease is held only by the writer. Keeping it here keeps the lease value
	// reachable: an unreachable one would be finalized and its flock released.
	lease          io.Closer
	sampler        usageSampler // constructed only under the lease
	recordReported bool         // a failed record write was reported
	lastLeaseErr   string       // the last lease failure line reported
	cancel         context.CancelFunc
	done           chan struct{}
}

// prepare decides this conductor's usage role before ConductStart: it resolves
// the private home and, for a Git layout, tries the user-wide lease once. The
// holder writes the usage-writer record and prints its become line right
// here; a held lease or any other lease failure makes it a follower, reported
// once, never an error. The only refusal is a layout that cannot be resolved.
// It constructs no sampler and does no sampling, transport or publication.
// Idempotent; nil-safe.
func (w *usageWiring) prepare() error {
	if w == nil {
		return nil
	}
	w.life.mu.Lock()
	done := w.life.prepared || w.life.stopped
	w.life.mu.Unlock()
	if done {
		return nil
	}
	layout, err := w.src.layout(w.repoRoot)
	if err != nil {
		return fmt.Errorf("usage: %w", err)
	}
	home := filepath.Dir(layout.UsageSnapshotPath)
	contends := layout.GitCommonDir != ""
	w.life.mu.Lock()
	w.life.home, w.life.repoKey, w.life.contends = home, layout.RepoKey, contends
	w.life.mu.Unlock()
	if contends && w.tryLease(home, true) {
		w.becomeWriter(home)
	}
	w.life.mu.Lock()
	w.life.prepared = true
	w.life.mu.Unlock()
	return nil
}

// home is the prepared private home.
func (w *usageWiring) home() string {
	w.life.mu.Lock()
	defer w.life.mu.Unlock()
	return w.life.home
}

// writer is the sampler when this wiring is the started lease holder, else nil.
func (w *usageWiring) writer() usageSampler {
	w.life.mu.Lock()
	defer w.life.mu.Unlock()
	return w.life.sampler
}

// start activates the prepared role once ConductStart succeeded: one bounded
// disk validation (rotations and the published snapshot, no request) before
// the first rotation, then the worker. A prepare-time lease holder constructs
// the sampler here, and its worker samples at once; a follower's worker waits
// for the first tick, where it first retries the lease. Idempotent, a no-op
// unless prepared and after stop; nil-safe.
func (w *usageWiring) start() {
	if w == nil {
		return
	}
	w.life.mu.Lock()
	if !w.life.prepared || w.life.started || w.life.stopped {
		w.life.mu.Unlock()
		return
	}
	w.life.started = true
	holder := w.life.lease != nil
	w.life.mu.Unlock()

	w.followerPass(context.Background())
	if holder {
		sampler := w.src.newSampler(w.authFile)
		w.life.mu.Lock()
		w.life.sampler = sampler
		w.life.mu.Unlock()
	}
	w.launch(holder)
}

// launch starts the one worker unless one is running or the wiring stopped.
func (w *usageWiring) launch(immediate bool) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w.life.mu.Lock()
	if w.life.stopped || w.life.cancel != nil {
		w.life.mu.Unlock()
		cancel()
		return
	}
	w.life.cancel, w.life.done = cancel, done
	w.life.mu.Unlock()
	go w.worker(ctx, done, immediate)
}

// worker runs one pass per tick (and, when immediate, one first) until ctx is
// cancelled. Passes never overlap: this goroutine is the only one.
func (w *usageWiring) worker(ctx context.Context, done chan struct{}, immediate bool) {
	defer close(done)
	interval := w.poll
	if interval <= 0 {
		interval = time.Second // config refuses poll_seconds <= 0; never spin
	}
	ticks, stopTicks := w.src.ticker(interval)
	defer stopTicks()
	if immediate {
		w.workerPass(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			w.workerPass(ctx)
		}
	}
}

// workerPass is one pass of this wiring's role, skipped once cancelled. A
// follower first retries the lease once; on success it becomes the writer and
// samples in this same pass.
func (w *usageWiring) workerPass(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	sampler := w.writer()
	if sampler == nil {
		sampler = w.takeover()
	}
	if sampler != nil {
		w.writerPass(ctx, sampler)
	} else {
		w.followerPass(ctx)
	}
	if w.src.passed != nil {
		w.src.passed()
	}
}

// followerPass resolves the rotations, reads the published snapshot with the
// shared validating reader and applies them. A pass cancelled midway applies
// nothing.
func (w *usageWiring) followerPass(ctx context.Context) {
	rot, rotErr := w.src.rotations(ctx)
	if ctx.Err() != nil {
		return
	}
	p := usagePass{rotations: rot, rotErr: rotErr}
	if rotErr == nil {
		p.snapshot, p.snapErr = w.src.readSnap(w.home(), w.now())
	}
	w.apply(p)
}

// writerPass re-resolves the rotations, takes one bounded sample batch over
// them, publishes it atomically and then consumes the committed generation
// through the same reader a follower uses: the throttle never sees an
// uncommitted sample. A cancelled pass publishes nothing; a failed
// publication keeps the previous disk generation and feeds the failure in
// memory.
func (w *usageWiring) writerPass(ctx context.Context, sampler usageSampler) {
	rot, rotErr := w.src.rotations(ctx)
	if ctx.Err() != nil {
		return
	}
	if rotErr != nil {
		w.apply(usagePass{rotErr: rotErr})
		return
	}
	snap, err := sampler.Poll(ctx, rot, w.previousGeneration(rot), min(w.stale, usageclient.MaxFreshFor))
	if ctx.Err() != nil {
		return
	}
	if err == nil {
		err = w.src.writeSnap(w.home(), snap, w.now())
	}
	if err != nil {
		w.apply(usagePass{rotations: rot, snapErr: errUsagePublication})
		return
	}
	committed, readErr := w.src.readSnap(w.home(), w.now())
	w.apply(usagePass{rotations: rot, snapshot: committed, snapErr: readErr})
}

// previousGeneration is the accepted generation when it was accepted for
// exactly rot, for the sampler to carry unreadable members stale; else nil.
func (w *usageWiring) previousGeneration(rot usageclient.Rotations) *usageclient.Snapshot {
	w.snapMu.Lock()
	defer w.snapMu.Unlock()
	if w.accepted == nil || !rotationsEqual(w.accepted.rotations, rot) {
		return nil
	}
	snap := w.accepted.snapshot
	return &snap
}

// pause cancels the worker and waits for it, including an in-flight
// publication, and reports whether one was running. It is reversible: the
// role, lease, sampler and source state are kept for resume.
func (w *usageWiring) pause() bool {
	w.life.mu.Lock()
	cancel, done := w.life.cancel, w.life.done
	w.life.cancel, w.life.done = nil, nil
	w.life.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	if w.src.pausing != nil {
		w.src.pausing()
	}
	<-done
	return true
}

// resume restarts exactly one worker under the same role and lease, waiting
// for its first tick.
func (w *usageWiring) resume() {
	w.launch(false)
}

// restart is the conductor's Seams.Restart: drain the worker (and any
// in-flight publication), then exec. The lease is close-on-exec and is held
// until the exec itself, so no other writer can start in between; the new
// image re-resolves its config, must win its local election and acquires a
// fresh lease. If the exec fails, exactly one worker resumes under the same
// lease and the error is returned. nil-safe: a nil wiring execs directly.
func (w *usageWiring) restart(argv []string) error {
	if w == nil {
		return reload.Restart(argv)
	}
	running := w.pause()
	err := w.src.restart(argv)
	if err != nil && running {
		w.resume()
	}
	return err
}

// stop is the terminal shutdown: cancel the worker, wait for its source work
// and publication to finish, and only then release the lease, printing the
// release line once when a lease was held (also for a holder whose conduct
// never started). The usage-writer record is never removed. Idempotent; a
// never-started wiring only releases what prepare took; nil-safe.
func (w *usageWiring) stop() {
	if w == nil {
		return
	}
	w.life.mu.Lock()
	w.life.stopped = true
	w.life.mu.Unlock()
	w.pause()
	w.life.mu.Lock()
	lease := w.life.lease
	w.life.lease, w.life.sampler = nil, nil
	w.life.mu.Unlock()
	if lease != nil {
		_ = lease.Close()
		w.say(usageReleasedWriterLine)
	}
}

// rotationsEqual reports whether a and b are the identical ordered lists.
func rotationsEqual(a, b usageclient.Rotations) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Provider != b[i].Provider || len(a[i].Members) != len(b[i].Members) {
			return false
		}
		for j := range a[i].Members {
			if a[i].Members[j] != b[i].Members[j] {
				return false
			}
		}
	}
	return true
}
