// Package election is the leaderless promotion the conductor rides on:
// winner conducts, losers tail.
//
// Several scheduler invocations can exist for one domain set at once — a
// headless conductor plus any number of terminal tabs running the loop
// command against the same state directory. They must not all reconcile the
// same board, so every invocation races for one lock (Election). The winner
// *conducts* — round-robins ticks across every registered domain — and every
// loser becomes a *follower* that tails its own domain's report file
// (TailReports) instead of ticking anything itself. The conductor appends
// each tick's report with AppendReport; a follower renders what it reads, so
// the pane watching it sees byte-identical output to a scheduler that
// ticked its own domain directly — the only difference is producing versus
// consuming that stream.
//
// Promotion on death is a ZERO-HANDOFF design, and that is the point of it:
// there is no leader-election protocol, no heartbeat, and nothing to hand
// off, because all state already lives in the journals and registry files an
// independent process can pick up cold. The lease is the held file
// descriptor itself, acquired with flock(LOCK_EX|LOCK_NB) and released the
// instant the holding process exits for any reason — clean shutdown, crash,
// or `kill -9`. That is deliberately not a lease with a renewal deadline: a
// renewed lease needs a clock, a timeout, and a policy for what happens when
// renewal fails mid-tick, and none of that improves on "the kernel already
// knows when the process is gone." The trade-off this buys: a HUNG (not
// dead) conductor keeps the lock indefinitely, and no follower is promoted
// while it does. That is accepted on purpose rather than patched with a
// heartbeat — a fleet that has stopped reconciling is already visible
// through the per-domain tick-health episode, a different channel that
// exists precisely to report this, so the election does not need to
// duplicate it.
//
// The lock file also carries the holder's pid, written after acquisition.
// That pid is INFORMATIONAL ONLY — for a human looking at the file — and
// must never be read back to decide liveness: pids recycle, and the flock
// already answers the liveness question authoritatively. Treat any code
// path that reads the pid back to make a decision as a bug.
//
// Caveat: flock semantics are unreliable on NFS-mounted filesystems (some
// implementations silently no-op the lock, others only partially honor it).
// The state directory this package locks is repo-local by design, so this
// is out of support today — but if the state directory is ever pointed at
// a network mount, expect two processes to both believe they hold the
// lock, silently.
//
// This package is Unix-only, like internal/journal: locking is done with
// syscall.Flock. No
// build tags are added — a non-Unix build of this package simply does not
// compile.
package election

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// LockFilename is the fixed name of the lock file inside a scheduler state
// directory. One conductor election happens per
// state directory, so this is unqualified — callers join it onto their own
// state dir, which is exactly what New does.
const LockFilename = "loop.lock"

// Election holds one flock-backed lease on <state_dir>/loop.lock.
//
// New opens the lock file once and keeps that file descriptor for the
// object's entire lifetime — the fd IS the lease. Losing the fd (process
// exit, in any manner) is what releases the lock in production: a caller
// holds the *Election it got from New until the process ends, and nothing
// in this package calls Release outside a test.
//
// That fd is never explicitly closed by this package's own machinery, and
// there is deliberately no lifecycle beyond Release to do it with: a process
// holds exactly one Election for its whole life, and the fd going away with
// the process is the release. The reload re-exec (internal/reload, a
// different package) is covered by the same fact rather than by luck:
// os.OpenFile sets O_CLOEXEC on the descriptors it opens, so an exec of a new image drops the lease and the new image races
// for it fresh. A second Election in one process would leak an fd per
// instance; nothing does that today, and a caller that wants to is the
// caller that should add the lifecycle rather than assume one.
//
// Release exists anyway, and only for tests. flock is held per open-file-
// description, so a test cannot simulate a conductor dying without either
// forking a real process or dropping the lock in place — and the one
// behaviour most worth testing (a follower being promoted the moment the
// conductor goes, and printing the report it wrote on its way out) is
// exactly that scenario. Treat a production caller of Release as a bug:
// releasing while still conducting hands the fleet to a follower with the
// old conductor still ticking it.
type Election struct {
	path string
	fd   *os.File
	held bool
}

// New opens (creating if needed) the lock file inside stateDir and returns
// an Election holding that descriptor. It does not attempt to acquire the
// lock — call TryAcquire for that.
//
// stateDir is created (parents included) if it does not exist yet. The lock file
// itself is opened O_RDWR|O_CREATE, mode 0644, and the mode only applies at creation:
// an existing lock file keeps whatever mode it already has.
func New(stateDir string) (*Election, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("election: create state directory %s: %w", stateDir, err)
	}
	path := filepath.Join(stateDir, LockFilename)
	fd, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("election: open lock file %s: %w", path, err)
	}
	return &Election{path: path, fd: fd}, nil
}

// TryAcquire attempts the non-blocking lock and reports whether this call
// holds it.
//
// Idempotent: calling again while already held just re-confirms true
// without re-locking (flock on an already-held fd is a harmless no-op, but
// skipping it avoids relying on that — and, not incidentally, is what keeps
// a second call from re-running writePID and clobbering a sentinel a test
// wrote into the lock file to prove exactly that).
//
// NON-BLOCKING is the whole design: the winner conducts and every loser
// returns here immediately with false rather than queuing. A blocking
// acquire would make every follower a second conductor-in-waiting instead
// of a tailer, which is a different design — and the wrong one, since it is
// the flock's holder, not any queue, that decides who conducts next.
func (e *Election) TryAcquire() (bool, error) {
	if e.held {
		return true, nil
	}
	if err := syscall.Flock(int(e.fd.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, fmt.Errorf("election: try acquire %s: %w", e.path, err)
	}
	// held flips true here, before the pid is written: the flock genuinely IS held at this
	// point regardless of whether writing the informational pid below
	// succeeds, and a caller must be able to tell that from Held().
	e.held = true
	if err := e.writePID(); err != nil {
		return true, fmt.Errorf("election: write holder pid to %s: %w", e.path, err)
	}
	return true, nil
}

// Release unlocks, if held. Safe to call twice, or when never acquired. See
// the type doc comment: production code should never call this.
func (e *Election) Release() error {
	if !e.held {
		return nil
	}
	if err := syscall.Flock(int(e.fd.Fd()), syscall.LOCK_UN); err != nil {
		return fmt.Errorf("election: release %s: %w", e.path, err)
	}
	e.held = false
	return nil
}

// Held reports whether this Election currently holds the lock.
func (e *Election) Held() bool {
	return e.held
}

// writePID records the current holder's pid — informational only, see the
// package doc comment. Seek to the start,
// write the decimal pid, truncate to exactly what was just written (so a
// shorter pid than whatever was there before, e.g. a prior sentinel a test
// wrote, does not leave stale trailing bytes).
func (e *Election) writePID() error {
	if _, err := e.fd.Seek(0, io.SeekStart); err != nil {
		return err
	}
	n, err := e.fd.Write([]byte(strconv.Itoa(os.Getpid())))
	if err != nil {
		return err
	}
	return e.fd.Truncate(int64(n))
}
