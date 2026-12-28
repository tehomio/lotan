// Package watchdog judges worker health and decides whether a failed worker
// is replaced or handed to a person.
//
// It is pure: callers gather the observation (a wrapper pid probe, the ACP
// worker-heartbeat.json, other signs of life), inject the clock, and act on
// the verdict. The scheduler's worker-health phase is the one production
// caller; nothing here touches a pane, a process or the filesystem.
//
// Two failure shapes are told apart:
//
//   - Crashed: the wrapper process the run's journal recorded is gone, yet it
//     never reported an exit (a SIGKILL or OOM kill leaves no worker.finished
//     or worker.failed), and nothing has been heard from it for CrashGrace.
//   - Unresponsive: the worker's process is alive but its ACP heartbeat has
//     not advanced, and nothing else has shown a sign of life, for StaleAfter.
//
// Both are biased toward the false negative, as the scheduler's other
// worker-failure phases are: missing a dead worker for another tick costs a
// slot, while replacing a live one throws away work in flight. A worker that
// is waiting out a provider rate limit is never unresponsive.
package watchdog

import (
	"fmt"
	"time"
)

// DefaultMaxReplacements is the number of times one run's worker is replaced
// per episode before the run is handed to a person.
const DefaultMaxReplacements = 2

// State is the watchdog's verdict on one worker.
type State string

const (
	// Healthy: no evidence of failure, or no evidence at all.
	Healthy State = "healthy"
	// Crashed: the wrapper process is gone without having reported an exit.
	Crashed State = "crashed"
	// Unresponsive: the worker's heartbeat and every other sign of life are
	// stale beyond Policy.StaleAfter.
	Unresponsive State = "unresponsive"
)

// Action is what the caller does about a verdict.
type Action string

const (
	// None: nothing to do.
	None Action = "none"
	// Replace: end the worker's pane so the normal revive re-dispatches it
	// with a fresh spawn token.
	Replace Action = "replace"
	// GiveUp: the replacement budget is spent; park the run for a person.
	GiveUp Action = "give-up"
)

// Policy is the watchdog's thresholds. A zero duration switches the matching
// check off; a non-positive MaxReplacements uses DefaultMaxReplacements.
type Policy struct {
	// StaleAfter is how long a worker's heartbeat (and every other sign of
	// life) may stand still before the worker is unresponsive.
	StaleAfter time.Duration
	// CrashGrace is how long a vanished wrapper must have been silent before
	// it counts as crashed, so an exit whose own event has not been folded
	// yet is never mistaken for one.
	CrashGrace time.Duration
	// MaxReplacements bounds the replacements per episode.
	MaxReplacements int
}

// Observation is what the caller saw about one worker at Now.
type Observation struct {
	Now time.Time
	// ProcessGone: the wrapper pid on record was probed and is gone. False
	// when there is no pid on record or the probe was inconclusive.
	ProcessGone bool
	// HeartbeatSeen: a heartbeat that belongs to this worker's spawn was
	// readable. Without one the worker is not an ACP worker, or has not
	// started yet, and staleness says nothing about it.
	HeartbeatSeen bool
	// HeartbeatAt is the heartbeat's last_event_at.
	HeartbeatAt time.Time
	// RateLimited is the heartbeat's rate_limited flag: the worker is waiting
	// on its provider, which is not unresponsiveness.
	RateLimited bool
	// LastActivity is the newest other sign of life: a journal record from
	// the agent, the pane's attach time, off-screen work. Zero when unknown.
	LastActivity time.Time
}

// Verdict is Assess's answer.
type Verdict struct {
	State State
	// Quiet is how long the worker has shown no sign of life; zero for Healthy.
	Quiet time.Duration
	// Reason is one line for a journal or report.
	Reason string
}

// Assess judges one worker.
func Assess(o Observation, p Policy) Verdict {
	if o.ProcessGone && p.CrashGrace > 0 {
		quiet := since(o.Now, o.LastActivity)
		if !o.LastActivity.IsZero() && quiet >= p.CrashGrace {
			return Verdict{
				State: Crashed,
				Quiet: quiet,
				Reason: fmt.Sprintf(
					"its wrapper process is gone but never reported an exit (quiet %s)", rounded(quiet)),
			}
		}
		return Verdict{State: Healthy}
	}
	// A heartbeat with no usable stamp carries no age: fail safe to Healthy
	// rather than measuring from the zero time.
	if !o.HeartbeatSeen || o.HeartbeatAt.IsZero() || o.RateLimited || p.StaleAfter <= 0 {
		return Verdict{State: Healthy}
	}
	newest := o.HeartbeatAt
	if o.LastActivity.After(newest) {
		newest = o.LastActivity
	}
	quiet := since(o.Now, newest)
	if quiet < p.StaleAfter {
		return Verdict{State: Healthy}
	}
	return Verdict{
		State: Unresponsive,
		Quiet: quiet,
		Reason: fmt.Sprintf(
			"its worker heartbeat has not advanced for %s (limit %s)", rounded(quiet), rounded(p.StaleAfter)),
	}
}

// Decide turns a verdict into an action, bounded by the replacement budget:
// replacements is how many times this run's worker was already replaced in
// the current episode.
func Decide(v Verdict, replacements int, p Policy) Action {
	if v.State == Healthy {
		return None
	}
	limit := p.MaxReplacements
	if limit <= 0 {
		limit = DefaultMaxReplacements
	}
	if replacements >= limit {
		return GiveUp
	}
	return Replace
}

func since(now, then time.Time) time.Duration {
	if d := now.Sub(then); d > 0 {
		return d
	}
	return 0
}

func rounded(d time.Duration) time.Duration { return d.Round(time.Second) }
