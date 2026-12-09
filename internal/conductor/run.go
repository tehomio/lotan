// The run loop and its two entry points: the elected, paced conduct-or-follow
// loop, and the lockless one-shot rotation — plus the follower half of the
// election.
//
// Everything above this file is per-rotation or per-domain. This is where a
// process decides WHICH side of the election it is on, and what that costs it.
//
// The blank line below keeps this header out of package-doc position:
// conductor.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package conductor

import (
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

// Run conducts, or follows, until maxTicks services have happened.
//
// selfRegistration is the fleet THIS invocation brought with it — the one a
// `loop` inside zellij registers, the pane-stamped one an `attach` stamps, the
// paneless one a `serve` declares, all under the repository's one fleet name —
// or nil for a conductor that brings none. It is registered without ever
// evicting a live attachment: a paneless self-registration for a fleet somebody
// is already watching leaves that watcher's pane alone. Registrations an
// earlier binary wrote under any other name are reaped at startup.
//
// maxTicks counts services in BOTH modes, a follower counting the reports it
// prints, so --max-ticks 1 means "one unit of work" whichever side of the
// election this process ends up on. A follower with no registration of its own
// (a headless conductor that lost the race and has no stream to tail) has
// nothing it can count and simply waits for promotion.
//
// Returns 1 if the LAST service failed, else 0 — which is exactly the exit code
// a `loop` has always given.
//
// Startup, election construction and the fail-fast each surface as an error
// return. It is returned alongside a zero exit code because a caller
// that gets an error has not been handed an exit code at all — the process is
// dying on the error, and reporting c.ExitCode() beside it would invite a
// caller to use the more specific-looking of the two.
func Run(
	cfg config.Config,
	st *store.Store,
	seams Seams,
	interval float64,
	maxTicks int,
	asJSON, verbose bool,
	selfRegistration *fleets.Registration,
) (int, error) {
	c := New(cfg, st, seams, asJSON, verbose)
	if err := c.Startup(selfRegistration); err != nil {
		return 0, err
	}
	// NOT validated here or by Startup: registerSelf's invalid-name path
	// only reports a bad name and returns nil, so ownDomain stays whatever the
	// caller passed even when the registry rejected it. A binder names the
	// registration after the resolved single-fleet identity, which is valid.
	ownDomain := ""
	if selfRegistration != nil {
		ownDomain = selfRegistration.Domain
	}

	el, err := election.New(cfg.StateDir)
	if err != nil {
		return 0, err
	}
	holding := false
	promoted := false
	for !c.Reached(maxTicks) {
		acquired, err := el.TryAcquire()
		if err != nil {
			// TryAcquire errors on anything that is not
			// EWOULDBLOCK, and nothing catches it. A conductor that cannot
			// tell whether it holds the lock can neither conduct (it may be a
			// second supervisor) nor follow (it may be tailing a stream
			// nobody is producing), so there is no degraded mode to fall back
			// to.
			return 0, err
		}
		if acquired {
			holding, err = beginConducting(c, holding, promoted)
			if err != nil {
				return 0, err
			}
			if err := c.Rotate(&interval, maxTicks); err != nil {
				return 0, err
			}
			continue
		}
		holding = false
		promoted = true
		if err := c.Follow(el, ownDomain, interval, maxTicks); err != nil {
			return 0, err
		}
	}
	return c.ExitCode(), nil
}

// beginConducting takes over the fleet if this cycle is the first one holding
// the lock. It runs Seams.PrepareConduct first — a refusal there ends the run
// before anything is announced or started — and fires Seams.OnConduct once
// ConductStart succeeded.
//
// Returns the new holding. A no-op on every cycle after the first, which is why
// ConductStart runs once per conduct rather than once per rotation — that
// method is not memoized, and this is the caller's contract that keeps it to
// one call.
//
// A package-level function rather than a method: holding and promoted belong to
// the LOOP, not to the conductor, and a conductor that carried them would make
// a second Run over the same instance inherit the first one's election history.
func beginConducting(c *Conductor, holding, promoted bool) (bool, error) {
	if holding {
		return true, nil
	}
	if c.Seams.PrepareConduct != nil {
		if err := c.Seams.PrepareConduct(); err != nil {
			return holding, err
		}
	}
	// A promotion is a new supervisor taking over, and says so the same way a
	// fresh loop does. Not on the FIRST acquisition: startup already announced
	// this process once, and two scheduler.started records for one process
	// would misreport a handover that never happened.
	if promoted {
		if err := reload.AnnounceStart(c.Store); err != nil {
			return holding, err
		}
	}
	if err := c.ConductStart(); err != nil {
		return holding, err
	}
	if c.Seams.OnConduct != nil {
		c.Seams.OnConduct()
	}
	return true, nil
}

// RotateOnce is one lockless rotation serving the one fleet — the `tick` path.
//
// Deliberately outside the election: a one-shot `tick` has always been able to
// race a running loop (both reconcile the same board, and the phases are
// written to survive it), and taking the lock here would either block behind a
// healthy conductor forever or, worse, silently make a hand-run `tick` a no-op
// on exactly the fleet an operator is trying to recover.
//
// No scheduler.started either — this process is not a supervisor and must not
// close anybody's failure episode by claiming to be one. The `tick` command
// closes a stale episode itself, deliberately — which is why
// this hands back a [RotationOutcome] rather than a bare exit code.
//
// asJSON / verbose are the caller's flags, taken here for the same reason [Run]
// takes them: they decide how each service's one document is printed, and the
// only alternative is for the binder to fold them into the render/emit seams —
// which can only ever OR them ON, so neither side can turn one off.
//
// The registry is only read here (and a registration under another name
// reaped, with its warning): a `tick` against a registry it cannot read serves
// nothing and says so, as any rotation does.
func RotateOnce(
	cfg config.Config, st *store.Store, seams Seams, asJSON, verbose bool,
) (RotationOutcome, error) {
	c := New(cfg, st, seams, asJSON, verbose)
	if err := c.ConductStart(); err != nil {
		return RotationOutcome{}, err
	}
	if err := c.Rotate(nil, 0); err != nil {
		return RotationOutcome{}, err
	}
	return RotationOutcome{Code: c.ExitCode(), HealthyOwners: c.HealthyOwners()}, nil
}

// Follow prints this fleet's reports until the lock comes free.
//
// The stop condition polls the election, so acquiring the lock IS what ends the
// follow — a promotion takes effect at the next poll, with no report lost and
// none printed twice: the tail only ever yields lines appended after it
// subscribed, and it drains whatever is already written before it honours the
// stop, so the dying conductor's last report is printed by the follower that
// replaces it.
//
// A follower with no domain of its own has nothing to tail and only waits: it
// cannot count services, so --max-ticks will not end it. That is honest rather
// than convenient — the alternative is picking somebody else's stream to print.
//
// An election error inside stop is read as "not acquired" rather than
// propagated: [election.TailReports] takes a `func() bool`, and the alternative
// — ending the follow on a transient lock failure — would promote nobody and
// silently stop printing a stream that is still being written. [Run]'s own
// TryAcquire is where an election failure is fatal, and this returns to it
// every time maxTicks is reached; the signature keeps an error return because
// the emit path may grow one and because Run already handles it.
//
// One sub-case that reading does NOT describe: TryAcquire can answer (true,
// err) when the flock succeeded and only the informational pid write failed, so
// this follower holds the loop lock while still tailing. It costs one poll and
// heals itself — Election.held short-circuits the next call to (true, nil), and
// the follow stops there — which is why the clause stays as it is rather than
// growing a second reading of err.
//
// Each poll also heals this process's own registration if a sibling loop
// re-stamped it and exited (healOwnStaleStamp), so the conductor does not drop
// the fleet a live follower belongs to.
//
// Seams.Emit returns nothing, so a failing emit cannot be suppressed here: a
// follower that survived every reconcile failure only to die because its
// stdout closed would be the worse outcome, so a binder that can fail owes its
// own handling, exactly as [fanOut] states for the same seam.
func (c *Conductor) Follow(el *election.Election, domain string, interval float64, maxTicks int) error {
	if domain == "" {
		c.Seams.Sleep(interval)
		return nil
	}

	stop := func() bool {
		c.healOwnStaleStamp()
		ok, err := el.TryAcquire()
		return (err == nil && ok) || c.Reached(maxTicks)
	}

	for payload := range election.TailReports(
		ReportsStreamPath(c.StateDir, domain), c.Seams.Sleep, interval, stop,
	) {
		// Scrubbed on the way OUT as well as on the way in: the render that
		// wrote this line is not necessarily the one this build ships, and
		// reports.jsonl is a file anything running as this user can append to.
		//
		// A missing or non-string text reads as "" (the stream is
		// world-appendable by this user, so neither shape is hypothetical).
		text, _ := payload["text"].(string)
		c.Seams.Emit(
			payload["report"],
			term.ScrubTerminalText(text),
			c.AsJSON,
		)
		c.services++
		if c.Reached(maxTicks) {
			// TailReports is an iter.Seq, so breaking ends the underlying
			// read/sleep loop cleanly rather than leaving it polling.
			break
		}
	}
	return nil
}
