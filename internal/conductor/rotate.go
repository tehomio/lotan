// The rotation itself: one service of the one fleet, and the mechanics it is
// built out of — the registry scan, the foreign-registration reap, and the
// liveness reconcile.
//
// This file is where the other arms of the package are WIRED. It reads the
// registry through internal/fleets, reaps what an earlier binary registered
// under another name, sizes the service through the ceiling, and hands the
// registration of the resolved single fleet to the service. Nothing here
// decides policy: every number it passes on is computed by the function that
// owns it.
//
// The blank line below keeps this header out of package-doc position:
// conductor.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package conductor

import (
	"fmt"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/telemetry"
)

// fleetHostProbe is the host-wide memory reading behind the fleet-wide gauges. It is a
// package var so tests can pin it.
var fleetHostProbe = func() *pressure.Snapshot { return pressure.Probe("/proc", "") }

// fleetName is the name the repository's one fleet is registered under: the
// configuration's resolved single-fleet identity (config.SingleFleet) when it
// carries a name, else config.FleetRegistryName — the name cmd/shachar registers
// it under, and the one a loop of an earlier binary registered under for this
// repository. A tab, workspace or terminal name never names the fleet.
//
// Normalized the way the registry normalizes a stored name, so the comparison
// against a scanned registration is exact.
func fleetName(cfg config.Config) string {
	name := config.FleetRegistryName
	if fleet, _ := cfg.SingleFleet(); fleet.Domain != "" {
		name = fleet.Domain
	}
	if normalized, err := fleets.NormalizeDomain(name); err == nil {
		return normalized
	}
	return name
}

// Rotate serves the one fleet once: the registration named for the resolved
// single-fleet identity.
//
// interval is the rotation's budget, slept after the service; nil means "do not
// pace this at all", which is what the one-shot tick path wants. A POINTER
// rather than a float64 because "no pacing" and zero are genuinely different
// instructions — a zero interval still SLEEPS (the harness's sleep hook is how
// a test moves the world between services), where nil does not sleep at all.
//
// Registrations written by an earlier binary under another name are reaped
// first (reapForeign), and a registration of a loop that is gone is dropped
// next (dropStale).
//
// A rotation that serves NOTHING — no registration of the fleet's name — still
// consumes one of the caller's ticks. Otherwise a bounded run against a fleet
// that has not registered would spin forever without ever completing a unit of
// work, which is the one outcome worse than the absence itself.
//
// The error is [Conductor.serve]'s process-level fail-fast and nothing else: a
// tick that merely threw costs its own episode and is swallowed. Whether the
// service threw is c.lastFailed[name], never this return value.
func (c *Conductor) Rotate(interval *float64, maxTicks int) error {
	// A torn registration file costs itself a rotation, never the rotation: the
	// anomalies are reported and the readable registration served.
	regs := c.dropStale(c.reapForeign(c.scanReportingErrors()))
	// Before the empty-registry early return: the fleet leaving is the case
	// that most needs its foreign note forgotten.
	c.forgetDeregisteredNotes(regs)
	if len(regs) == 0 {
		c.services++
		if interval != nil {
			c.Seams.Sleep(*interval)
		}
		return nil
	}
	reg := regs[0]

	live := c.reconcileLiveness(reg)
	budget := c.budget(reg, c.Ceiling(), c.Config.Guardrails.MaxSpawnsPerTick)
	scheduler.SetFleetWideGauges(scheduler.SharedLive(telemetry.Current()), c.Store,
		fleetHostProbe(), events.Utcnow())
	if err := c.serve(reg, live, budget); err != nil {
		return err
	}
	c.services++
	if c.Reached(maxTicks) {
		return nil
	}
	// After the service, never during one: a restart mid-reconcile would leave
	// the world half-acted-on.
	reload.ReloadIfChangedWithRestart(c.Seams.Watch, c.Store, c.Seams.Notify, c.Seams.Restart)
	if interval != nil {
		c.Seams.Sleep(*interval)
	}
	return nil
}

// scanReportingErrors is the registry scan with its anomalies put on the notify
// channel.
func (c *Conductor) scanReportingErrors() []fleets.Registration {
	regs, errors := fleets.Scan(c.StateDir)
	c.reportRegistryErrors(errors)
	return regs
}

// reconcileLiveness takes ONE snapshot per rotation and answers whether the
// fleet still has a pane watching it: the pane to serve it with, or nil.
//
// A stamp is only ever a claim about the past — the tab it named may have been
// closed since. The snapshot is the authority, so a registration pointing at a
// pane that is gone is cleared (and its compactor dropped) rather than left to
// have its home tab retitled forever.
//
// # The snapshot that fails
//
// The snapshot call can return an error. Clearing the pane on a transient
// snapshot failure would detach the tab on evidence that says nothing about the
// pane, so an unreadable session leaves the registration's own stamp exactly as
// it is and says so on the notify channel. The rotation then proceeds against
// that stamp, which is the same reading it had a moment ago.
//
// # A foreign session
//
// A registration whose home pane was stamped in another zellij session than
// Seams.Session is served without a pane (nil, compactor dropped), in both the
// snapshot-error and the normal branch: this conductor's snapshot cannot vouch
// for another session's pane ids. The stamp is left as written — never
// dropPane — and one note is sent per episode.
func (c *Conductor) reconcileLiveness(reg fleets.Registration) *string {
	snapshot, err := c.fleet.Snapshot()
	if err != nil {
		c.Seams.Notify(fmt.Sprintf("fleet registry: could not read the session: %v", err))
		if c.skipForeign(reg) {
			return nil
		}
		return reg.HomePaneID
	}
	if c.skipForeign(reg) {
		return nil
	}
	if reg.HomePaneID == nil {
		return nil
	}
	if _, found := snapshot.Pane(*reg.HomePaneID); found {
		return reg.HomePaneID
	}
	c.dropPane(reg.Domain)
	return nil
}

// forgetDeregisteredNotes drops foreignNoted, unverifiedNoted and kept entries for
// names no longer in regs, so a fleet that deregisters and re-attaches is
// noted afresh and no map can grow without bound.
func (c *Conductor) forgetDeregisteredNotes(regs []fleets.Registration) {
	present := make(map[string]bool, len(regs))
	for _, reg := range regs {
		present[reg.Domain] = true
	}
	for domain := range c.foreignNoted {
		if !present[domain] {
			delete(c.foreignNoted, domain)
		}
	}
	for domain := range c.unverifiedNoted {
		if !present[domain] {
			delete(c.unverifiedNoted, domain)
		}
	}
	for domain := range c.kept {
		if !present[domain] {
			delete(c.kept, domain)
		}
	}
}

// foreignSession reports whether reg's home pane was stamped in a zellij session
// other than the one this conductor is bound to. An unknown session on either
// side (Seams.Session "" or a nil HomePaneSession — herdr, or a record written
// before the field existed) is not foreign: membership alone decides, as before.
func (c *Conductor) foreignSession(reg fleets.Registration) bool {
	return c.Seams.Session != "" && reg.HomePaneID != nil &&
		reg.HomePaneSession != nil && *reg.HomePaneSession != c.Seams.Session
}

// skipForeign applies the foreign-session rule to the registration: when foreign
// it drops the compactor, notes once per episode and returns true (the caller
// serves without a pane); otherwise it ends any episode, notes an unverified
// session (noteUnverified) and returns false.
func (c *Conductor) skipForeign(reg fleets.Registration) bool {
	if !c.foreignSession(reg) {
		delete(c.foreignNoted, reg.Domain)
		c.noteUnverified(reg)
		return false
	}
	delete(c.unverifiedNoted, reg.Domain)
	delete(c.compactors, reg.Domain)
	if !c.foreignNoted[reg.Domain] {
		c.Seams.Notify(fmt.Sprintf(
			"fleet registry: %q is supervised from zellij session %q, not this conductor's session %q; serving it without its home pane",
			reg.Domain, *reg.HomePaneSession, c.Seams.Session))
		c.foreignNoted[reg.Domain] = true
	}
	return true
}

// unverifiedSession reports whether reg's home pane carries no session stamp
// while this conductor is bound to a zellij session: a record written before
// the field existed, by an older binary, or from a process whose
// $ZELLIJ_SESSION_NAME was unset. Such a pane is still served (fail-open,
// membership alone decides, exactly as foreignSession says), but this
// conductor's snapshot cannot tell it from a same-numbered pane in another
// session, so it is surfaced rather than trusted silently.
func (c *Conductor) unverifiedSession(reg fleets.Registration) bool {
	return c.Seams.Session != "" && reg.HomePaneID != nil && reg.HomePaneSession == nil
}

// noteUnverified notes an unverified-session registration once per episode and
// ends the episode when the registration is no longer unverified. It never
// changes what is served.
func (c *Conductor) noteUnverified(reg fleets.Registration) {
	if !c.unverifiedSession(reg) {
		delete(c.unverifiedNoted, reg.Domain)
		return
	}
	if c.unverifiedNoted[reg.Domain] {
		return
	}
	c.Seams.Notify(fmt.Sprintf(
		"fleet registry: %q has a home pane stamped with no zellij session; this conductor (session %q) verifies it by pane-id membership only — re-attach it from its own session to stamp one",
		reg.Domain, c.Seams.Session))
	c.unverifiedNoted[reg.Domain] = true
}

// dropPane un-stamps a registration whose pane the snapshot no longer sees,
// and forgets the compactor that was resetting it.
//
// The compactor is dropped as well as the stamp because it holds the pane id
// it was built for: leaving it would keep a reset pointed at a pane that is
// gone, and serve's own lazy build is what gives the fleet a new one if it
// re-attaches.
//
// A failing ClearPane is a note and nothing more. The registry file is not the
// authority here — the snapshot is — so a fleet whose stamp could not be
// erased is still served WITHOUT a pane this rotation, and the next rotation
// takes the same reading and tries again.
func (c *Conductor) dropPane(domain string) {
	if _, clearErr := fleets.ClearPane(c.StateDir, domain); clearErr != nil {
		c.Seams.Notify(fmt.Sprintf(
			"fleet registry: could not clear %q: %v", domain, clearErr,
		))
	}
	delete(c.compactors, domain)
}
