package conductor

import (
	"errors"
	"fmt"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
)

// Startup reconciles the registry with this invocation, then announces.
//
// Registrations an earlier binary wrote under another name are reaped first
// (reapForeign, one warning line each), and the invocation's own fleet is then
// registered on top of whatever matching registration is there without ever
// evicting a live attachment (fleets.RegisterSelf).
//
// The announcement is before the first rotation, so a conductor that comes up
// and immediately fails to reconcile is still on record as having come up —
// and it closes the fleet's open episode, which is the only way an episode
// opened by a loop that then died ever closes.
//
// "Fails to reconcile" means a REPORTED anomaly: one torn registration file
// costs that file and the announcement still happens. The one fatal condition —
// a registry that cannot be written — aborts before it, because a conductor
// with no registry has nothing to announce itself as serving.
//
// selfRegistration may be nil: that is an invocation that brings no fleet of
// its own. reload.AnnounceStart's error is propagated rather than swallowed.
func (c *Conductor) Startup(selfRegistration *fleets.Registration) error {
	// Scanned without reporting its anomalies: the first rotation scans again
	// and says each torn file once, and registerSelf says a torn file of this
	// invocation's own fleet itself.
	scanned, _ := fleets.Scan(c.StateDir)
	c.reapForeign(scanned)
	if selfRegistration != nil {
		reg := *selfRegistration
		c.self = &reg
		if _, err := c.registerSelf(*selfRegistration); err != nil {
			return err
		}
	}
	return reload.AnnounceStart(c.Store)
}

// registerSelf adds this invocation's own fleet, and says so loudly if the
// registry refused.
//
// The decision — create, restamp, or refuse a file that exists but cannot be
// read — is fleets.RegisterSelf's, next to the readExisting that draws the
// "missing versus unreadable" distinction. What is left here is the only part
// that is the conductor's own: which failures cost one fleet and which one
// kills the process.
//
// The three branches map onto RegisterSelf's three-valued return:
//
//   - A non-empty refusal string: the file exists and cannot be read, or its
//     stored domain disagrees with its filename. Reported, and one fleet is
//     lost while the others are still served.
//   - An error that is a scheduler error: RegisterSelf normalizes the domain
//     and REFUSES one it cannot turn into a safe filename — empty, a NUL, a
//     path separator (fleets.ErrInvalidDomain), or a registration it cannot
//     shape (fleets.ErrInvalidRegistration). That is a scheduler error like
//     any other registry failure, and a conductor must report it and go on
//     serving whatever else is registered, not die on the way up.
//   - Any other error: an unwritable registry. Fatal — see below.
//
// The returned registration is the record now stored on disk, or nil when
// nothing was registered (a refusal, a reported scheduler error, or the fatal
// error).
func (c *Conductor) registerSelf(reg fleets.Registration) (*fleets.Registration, error) {
	stored, refusal, err := fleets.RegisterSelf(c.StateDir, reg)
	if err == nil {
		if refusal != "" {
			c.refuseRegistration(reg.Domain, refusal)
		}
		return stored, nil
	}
	if errors.Is(err, errs.ErrScheduler) {
		c.Seams.Notify(fmt.Sprintf("fleet registry: could not register %q: %v", reg.Domain, err))
		return nil, nil
	}
	// A REFUSED domain costs one fleet and the others are still served, which
	// is why the branch above only reports. An unwritable registry is not
	// that: nothing can be registered, so a conductor that carried on would
	// rotate over an empty registry — reconciling nothing, printing nothing,
	// forever, while its pane looks alive. Loud and fatal is the better
	// failure, and it is a deliberate change from the pane-anchored loop,
	// which had no registry to write and ticked on regardless.
	return nil, fmt.Errorf(
		"%w: cannot write the fleet registry at %s: %v. Every fleet this process would "+
			"serve is declared there, so there is nothing to reconcile until it is "+
			"writable — check the filesystem for space, permissions, and a read-only mount",
		errs.ErrScheduler, fleets.RegistryDir(c.StateDir), err,
	)
}

// refuseRegistration says, in two lines, which anomaly refused this fleet and
// what it costs.
//
// refusal is fleets.RegisterSelf's, in Scan's own format, so a registry
// anomaly reads identically whether a rotation's scan or a startup's
// self-registration found it.
//
// RegistrationPath returns an error for a domain it refuses. It cannot fail on
// any path that reaches here — a domain RegistrationPath would refuse never
// produced a refusal string in the first place, it produced the scheduler error
// registerSelf reports instead — but when it somehow does, the notice names the
// domain alone rather than being abandoned: the operator still learns which
// fleet is unserved.
func (c *Conductor) refuseRegistration(domain, refusal string) {
	where := fmt.Sprintf("%q", domain)
	if path, err := fleets.RegistrationPath(c.StateDir, domain); err == nil {
		where = path
	}
	c.Seams.Notify("fleet registry: " + refusal)
	c.Seams.Notify(fmt.Sprintf(
		"refusing to register %q: %s exists but the registry refused it — unreadable, "+
			"or its domain disagrees with its filename. Nothing was written and the file "+
			"is exactly as it was; repair or delete it, or this fleet will not be served.",
		domain, where,
	))
}

// reportRegistryErrors puts one line on the notify channel per registry
// anomaly.
func (c *Conductor) reportRegistryErrors(errors []string) {
	for _, message := range errors {
		c.Seams.Notify("fleet registry: " + message)
	}
}

// ConductStart imposes the fleet ceiling and builds the scheduler that serves
// the fleet.
//
// Once per conduct — at the first acquisition and again on promotion — rather
// than per rotation: the slice is a property of the machine this conductor
// took over, and re-imposing it every thirty seconds would journal the same
// answer forever. This method is not memoized; being called once per conduct
// is the caller's contract, not this method's.
//
// BOTH memory seams are bound off the same "slice directory resolved"
// condition: memoryProbe, the fleet-slice-aware admission probe, and
// scopeMemory, which reads ONE pane's cgroup memory accounting for the wedge
// check. The binder's read_text seam keeps its default.
func (c *Conductor) ConductStart() error {
	if err := c.ensureSlice(); err != nil {
		return err
	}
	// The fleet slice's cgroup directory, when systemd will name it: what
	// makes the admission gate ask "is the FLEET under pressure" instead of
	// "is anything on this machine under pressure". A local, because nothing
	// outside this method has ever read it.
	sliceDir, ok := c.resolveSliceDir()
	// nil when the slice could not be resolved, which scheduler.New itself
	// reads as "use the host-wide probe".
	// The proc root stays the literal "/proc", the same
	// literal internal/scheduler's own hostMemoryProbe passes.
	var probe func() *pressure.Snapshot
	// scopeMemory is bound on exactly the same condition as probe, above. The
	// read_text seam keeps its default, hence the nil third argument to
	// limits.ScopeMemory.
	var scopeMemory scheduler.ScopeMemoryFunc
	if ok {
		probe = func() *pressure.Snapshot { return pressure.Probe("/proc", sliceDir) }
		scopeMemory = func(runID, token string) *limits.MemoryState {
			return limits.ScopeMemory(runID, token, sliceDir, nil)
		}
	}
	fleet, err := c.Seams.MakeScheduler(c.Config, probe, scopeMemory)
	if err != nil {
		return err
	}
	c.fleet = fleet
	return nil
}

// ensureSlice sets the slice's ceiling and journals what actually took
//
// Skipped entirely unless cgroup limits are on AND a fleet ceiling is
// configured: without the per-pane layer there is nothing nested under the
// slice to bound, and asking systemd to set nothing would journal an empty
// answer every conduct.
//
// The journal line is the plan's own fields plus the slice NAME, which
// JournalFields does not carry (it carries the unit). The map JournalFields
// returned is copied rather than mutated: it is that call's own value, and a
// caller that writes into it is one refactor away from writing into something
// shared.
func (c *Conductor) ensureSlice() error {
	if !c.Config.Worker.Limits.Cgroup || c.Config.Fleet.MemoryHigh == "" {
		return nil
	}
	name := c.Config.Fleet.Slice
	plan := limits.EnsureSlice(
		name,
		limits.SliceOptions{
			MemoryHigh:    c.Config.Fleet.MemoryHigh,
			MemorySwapMax: c.Config.Fleet.MemorySwapMax,
		},
		c.Seams.Platform,
		c.cgroupRoot(),
	)
	fields := map[string]any{}
	for key, value := range plan.JournalFields() {
		fields[key] = value
	}
	// The slice NAME is written LAST, so a "slice" key coming out of
	// JournalFields would LOSE to the name rather than overwrite it.
	// JournalFields carries no such key today, so nothing observable turns on
	// this; it keeps the name authoritative the day a field is added.
	fields["slice"] = name
	_, err := c.Store.Record(config.SchedulerRunID, events.FleetLimits, fields, events.ActorScheduler)
	return err
}

// resolveSliceDir is the fleet slice's real cgroup directory, or false when
// there is none to resolve.
//
// False without the per-pane cgroup layer, or without a slice name: a pane
// with no scope has no ceiling, so nothing about it can become unsatisfiable,
// and "no directory" is the honest answer rather than a degraded one.
func (c *Conductor) resolveSliceDir() (string, bool) {
	if !c.Config.Worker.Limits.Cgroup || c.Config.Fleet.Slice == "" {
		return "", false
	}
	return limits.SliceCgroupDir(c.Config.Fleet.Slice, c.Seams.Platform, c.cgroupRoot())
}

// cgroupRoot is the root the cgroup tree is read under: Seams.CgroupRoot, or
// "/" when it is empty.
//
// The injection point the two calls above share: the root is threaded
// explicitly through limits.EnsureSlice and limits.SliceCgroupDir. [Seams]
// holds the field UNNORMALIZED on purpose, so an injected "" stays
// distinguishable from an injected "/"; the default is applied here, at the
// only two call sites that consume it.
func (c *Conductor) cgroupRoot() string {
	if c.Seams.CgroupRoot == "" {
		return "/"
	}
	return c.Seams.CgroupRoot
}
