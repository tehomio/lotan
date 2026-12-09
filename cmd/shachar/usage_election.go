package main

import (
	"errors"

	"github.com/tehomio/lotan/internal/usagewriter"
)

// The lease-first usage-writer election. Every subscription-mode conductor of
// a Git repository tries the user-wide lease (usagewriter.Acquire, one
// non-blocking flock) once in prepare and, while it follows, once at the start
// of every worker pass. The holder is the writer; nobody refuses to conduct
// over the lease. The moment Acquire succeeds is the role boundary: the
// holder writes its repository key to the diagnostic usage-writer record and
// prints the become line right there, before any sampling. Every line here is
// a fixed text that names at most the literal ~/.shachar, never a resolved
// path.

const (
	// usageLeaseContendedLine is prepare's one report of a held lease.
	usageLeaseContendedLine = "usage: another conductor holds the usage writer lease; following its snapshot"
	// usageLeaseMissingLine reports a missing private home (ErrMissing).
	usageLeaseMissingLine = "usage: the private shachar home ~/.shachar does not exist; following"
	// usageLeaseUnsafeLine reports a home or lock file that is not private
	// (ErrUnsafe).
	usageLeaseUnsafeLine = "usage: ~/.shachar is not private (it must be a 0700 directory owned by you; " +
		"run chmod 700 ~/.shachar); following"
	// usageLeaseUnavailableLine reports any other lease failure.
	usageLeaseUnavailableLine = "usage: cannot take the usage writer lease; following"
	// usageRecordFailedPrefix starts the once-per-process report of a failed
	// record write; the error follows, then usageRecordFailedSuffix.
	usageRecordFailedPrefix = "usage: could not write the usage writer record: "
	usageRecordFailedSuffix = "; sampling continues"
	// usageBecameWriterLine is printed once when this conductor takes the
	// lease, in prepare or at a takeover.
	usageBecameWriterLine = "usage: this conductor now holds the usage writer lease and samples subscription usage"
	// usageReleasedWriterLine is printed once when stop releases a held lease.
	usageReleasedWriterLine = "usage: this conductor released the usage writer lease and no longer samples subscription usage"
)

// usageLeaseFailureLine is the fixed report line of a lease error other than
// contention, by category.
func usageLeaseFailureLine(err error) string {
	switch {
	case errors.Is(err, usagewriter.ErrMissing):
		return usageLeaseMissingLine
	case errors.Is(err, usagewriter.ErrUnsafe):
		return usageLeaseUnsafeLine
	default:
		return usageLeaseUnavailableLine
	}
}

// tryLease makes one non-blocking attempt at the user-wide lease of home and
// reports whether this call took it; a taken lease is stored (stop releases
// it). Contention is silent unless announce is set (prepare's one attempt);
// any other failure is reported only when its category line differs from the
// last lease line reported, so a persistent failure prints once. Acquire and
// notify run outside life.mu.
func (w *usageWiring) tryLease(home string, announce bool) bool {
	lease, err := w.src.acquire(home)
	if err == nil {
		w.life.mu.Lock()
		w.life.lease = lease
		w.life.mu.Unlock()
		return true
	}
	line := usageLeaseContendedLine
	if !errors.Is(err, usagewriter.ErrContended) {
		line = usageLeaseFailureLine(err)
	} else if !announce {
		return false
	}
	w.life.mu.Lock()
	report := w.life.lastLeaseErr != line
	w.life.lastLeaseErr = line
	w.life.mu.Unlock()
	if report {
		w.say(line)
	}
	return false
}

// becomeWriter is the role boundary, called right after tryLease took the
// lease: it writes this repository's key to the usage-writer record (a
// failure is reported once per process and never stops sampling) and prints
// the become line. It constructs no sampler and samples nothing.
func (w *usageWiring) becomeWriter(home string) {
	w.life.mu.Lock()
	key := w.life.repoKey
	w.life.mu.Unlock()
	if err := w.src.writeRecord(home, key); err != nil {
		w.life.mu.Lock()
		report := !w.life.recordReported
		w.life.recordReported = true
		w.life.mu.Unlock()
		if report {
			w.say(usageRecordFailedPrefix + err.Error() + usageRecordFailedSuffix)
		}
	}
	w.say(usageBecameWriterLine)
}

// takeover is a follower pass's election step: when this wiring contends, is
// not stopped and holds no lease, one tryLease; on success the role boundary
// and the sampler, which the same pass then uses. nil keeps it a follower.
func (w *usageWiring) takeover() usageSampler {
	w.life.mu.Lock()
	contend := w.life.contends && !w.life.stopped && w.life.lease == nil
	home := w.life.home
	w.life.mu.Unlock()
	if !contend || !w.tryLease(home, false) {
		return nil
	}
	w.becomeWriter(home)
	sampler := w.src.newSampler(w.authFile)
	w.life.mu.Lock()
	w.life.sampler = sampler
	w.life.mu.Unlock()
	return sampler
}
