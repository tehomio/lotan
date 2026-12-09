// The stale-loop arm of the rotation: dropping registrations whose loop is gone,
// healing this process's own domain, and the once-per-episode notices.

package conductor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/tehomio/lotan/internal/fleets"
)

// removeRegistration deletes a registration file. A package var so a test can
// make the removal fail.
var removeRegistration = os.Remove

// reapForeign returns regs without every registration whose name is not the one
// fleet's (fleetName), removing each one's file: a registration an earlier
// binary wrote under another name (a tab or domain name) belongs to no fleet
// this conductor serves, and left in place it would be rescanned, and warned
// about, forever. The matching registration is honoured untouched.
//
// One warning line per reaped registration — it is gone on the next scan, so it
// is said once by construction. A file that cannot be removed is still not
// served and says so once per episode (reapNoted, keyed by its name, ended when
// it leaves the registry), so a read-only registry costs one line, not one per
// rotation.
func (c *Conductor) reapForeign(regs []fleets.Registration) []fleets.Registration {
	name := fleetName(c.Config)
	matching := regs[:0:0]
	foreign := map[string]bool{}
	for _, reg := range regs {
		if reg.Domain == name {
			matching = append(matching, reg)
			continue
		}
		foreign[reg.Domain] = true
		c.reapOne(reg, name)
	}
	for domain := range c.reapNoted {
		if !foreign[domain] {
			delete(c.reapNoted, domain)
		}
	}
	return matching
}

// reapOne removes one foreign registration's file and warns.
func (c *Conductor) reapOne(reg fleets.Registration, name string) {
	delete(c.compactors, reg.Domain)
	path, err := fleets.RegistrationPath(c.StateDir, reg.Domain)
	if err != nil {
		path = reg.Domain
	} else if err = removeRegistration(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		c.Seams.Notify(fmt.Sprintf(
			"fleet registry: reaped %q as stale: it was registered by an earlier binary under a name other than this repository's one fleet %q (removed %s).",
			reg.Domain, name, path,
		))
		delete(c.reapNoted, reg.Domain)
		return
	}
	if c.reapNoted[reg.Domain] {
		return
	}
	c.reapNoted[reg.Domain] = true
	c.Seams.Notify(fmt.Sprintf(
		"fleet registry: not serving %q: it is registered under a name other than this repository's one fleet %q and %s could not be removed: %v. Delete it by hand.",
		reg.Domain, name, path, err,
	))
}

// dropStale returns regs without every registration fleets.StaleLoop(reg, c.Seams.Signal)
// reports stale — a loop registration whose loop process is gone — so a dead loop's
// fleet is neither served nor pane-cleared; its file is left exactly as found (a
// dead loop of the fleet's own name is never deregistered: delete it by hand).
// Each stale domain is noted once per episode on the notify channel and its compactor
// (if any) forgotten; the episode ends when the domain is live again or leaves the
// registry. The conductor's own self-registered domain is never dropped: a stale stamp
// there means a sibling loop in the same tab re-stamped the pid and exited, so it is
// re-registered through registerSelf (which writes this process's pid and pane back)
// and the re-registered record — not the scanned stale one — is served (healSelf).
func (c *Conductor) dropStale(regs []fleets.Registration) []fleets.Registration {
	live := regs[:0:0]
	for _, reg := range regs {
		switch {
		case !fleets.StaleLoop(reg, c.Seams.Signal):
			delete(c.staleNoted, reg.Domain)
			live = append(live, reg)
		case c.self != nil && reg.Domain == c.self.Domain:
			live = append(live, c.healSelf(reg))
		default:
			delete(c.compactors, reg.Domain)
			c.noteStale(reg)
		}
	}
	c.forgetStaleNotes(regs)
	return live
}

// healSelf re-registers this process's own domain over a stale stamp and
// returns the registration to serve: the record registerSelf stored, so the
// rotation serves (and checks liveness against) this process's own pane rather
// than the dead sibling's. When nothing was re-registered the scanned stamp is
// served as before.
//
// registerSelf's error is fatal at Startup (an unwritable registry), but here it
// is downgraded to a notice: the conductor is already running and serving every
// other fleet, so one failed heal must not kill the rotation. It is said once
// per episode; the episode ends on a successful heal.
func (c *Conductor) healSelf(stale fleets.Registration) fleets.Registration {
	stored, err := c.registerSelf(*c.self)
	if err != nil {
		if !c.staleNoted[stale.Domain] {
			c.Seams.Notify(fmt.Sprintf("fleet registry: could not re-register %q: %v", stale.Domain, err))
			c.staleNoted[stale.Domain] = true
		}
		return stale
	}
	delete(c.staleNoted, stale.Domain)
	if stored == nil {
		return stale
	}
	return *stored
}

// healOwnStaleStamp is the follower's half of healSelf: a follower never
// rotates, so dropStale cannot heal its domain, and a sibling loop in the same
// tab that re-stamped the pid and exited would leave it to the conductor as a
// stale registration it drops. Called once per follow poll, it reads this
// process's own registration and, only when fleets.StaleLoop holds for it,
// re-registers it through healSelf — so a live stamp costs a read, never a
// write, and ends any heal-failure episode as dropStale's live arm does.
// Everything else fails open (nothing is written): no self, a nil Signal, a
// missing or unreadable file, or a read error.
func (c *Conductor) healOwnStaleStamp() {
	if c.self == nil || c.Seams.Signal == nil {
		return
	}
	reg, err := fleets.ReadRegistration(c.StateDir, c.self.Domain)
	if err != nil || reg == nil {
		return
	}
	if !fleets.StaleLoop(*reg, c.Seams.Signal) {
		delete(c.staleNoted, reg.Domain)
		return
	}
	c.healSelf(*reg)
}

// noteStale says, once per episode, that reg's loop is gone and how to retire
// or revive the fleet.
func (c *Conductor) noteStale(reg fleets.Registration) {
	if c.staleNoted[reg.Domain] {
		return
	}
	path := reg.Domain
	if p, err := fleets.RegistrationPath(c.StateDir, reg.Domain); err == nil {
		path = p
	}
	c.Seams.Notify(fmt.Sprintf(
		"fleet registry: not serving %q: the loop that registered it (pid %d) is no longer running. "+
			"Delete %s to retire the fleet, or start a loop in its tab to re-register it.",
		reg.Domain, *reg.LoopPID, path,
	))
	c.staleNoted[reg.Domain] = true
}

// forgetStaleNotes ends the stale episode of every domain that left the
// registry, so a domain that comes back stale is noted afresh.
func (c *Conductor) forgetStaleNotes(regs []fleets.Registration) {
	present := make(map[string]bool, len(regs))
	for _, reg := range regs {
		present[reg.Domain] = true
	}
	for domain := range c.staleNoted {
		if !present[domain] {
			delete(c.staleNoted, domain)
		}
	}
}
