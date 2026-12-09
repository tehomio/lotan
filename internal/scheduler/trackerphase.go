// Phase 13b: the interval tracker commit — the third commit point, between
// a workflow's claim and hand-off commits.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"math"
	"time"

	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/tracker"
)

// trackerCommit is the seam tests replace; production is tracker.CommitConfigured.
var trackerCommit = tracker.CommitConfigured

// trackerIntervalCallTimeout caps every bd command the interval commit
// runs (the tracker package's own are 60s and 120s). It sits above bd's own
// 10s read timeout (see .agents/docs/decisions/bd-dolt-remote.md, D9)
// so bd reports its error before we kill it. The
// interval point runs at most four commands (server: status probe,
// dirty gate, commit, re-read; local: probe, local commit), so one
// due interval blocks the tick for at most about 4 x this. A var so a
// test can shrink it.
var trackerIntervalCallTimeout = 15 * time.Second

// trackerBackoffMaxShift caps the back-off: after n consecutive
// non-durable commits the next waits interval x 2^min(n, this).
const trackerBackoffMaxShift = 3

// cappedRunner lowers every command's timeout to limit. A zero
// or negative Options.Timeout is also replaced by limit (zero would
// otherwise mean process.DefaultTimeout; a negative one would expire
// immediately).
type cappedRunner struct {
	inner process.Runner
	limit time.Duration
}

func (r cappedRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if opts.Timeout <= 0 || opts.Timeout > r.limit {
		opts.Timeout = r.limit
	}
	return r.inner.Run(argv, opts)
}

// commitTrackerInterval commits tracker state once per
// [tracker] commit_interval_seconds. The clock is in memory and the first
// interval starts at the first call, so a one-shot `tick` never commits.
// The commit runs on the tick path, but each bd command is capped at
// trackerIntervalCallTimeout, and after a non-durable result the next
// attempt waits interval x 2^n (n consecutive failures, max
// trackerBackoffMaxShift); a durable result resets n.
// Nothing later in the tick reads what this writes.
func (s *Scheduler) commitTrackerInterval(report *TickReport) {
	interval := s.Config.Tracker.CommitIntervalSeconds
	if interval <= 0 {
		return
	}
	now := s.Clock()
	if s.trackerCommittedAt.IsZero() {
		s.trackerCommittedAt = now
		return
	}
	wait := math.Ldexp(interval, s.trackerCommitFailures)
	if now.Sub(s.trackerCommittedAt).Seconds() < wait {
		return
	}
	s.trackerCommittedAt = now
	runner := s.Runner
	if runner == nil {
		runner = process.Default
	}
	result := trackerCommit(cappedRunner{inner: runner, limit: trackerIntervalCallTimeout}, tracker.Request{
		Point:   tracker.PointInterval,
		Message: "scheduled tracker commit",
		Repo:    s.Config.RepoRoot,
	})
	if result.Durable {
		s.trackerCommitFailures = 0
		return
	}
	if s.trackerCommitFailures < trackerBackoffMaxShift {
		s.trackerCommitFailures++
	}
	report.Errors = append(report.Errors, "tracker interval commit: "+result.Reason)
}
