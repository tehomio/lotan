// Package conductor is one process serving one fleet: election, rotation,
// cadence, ceiling.
//
// A scheduler used to *be* a fleet. It was launched in a tab, $ZELLIJ_PANE_ID
// named its home pane, the pane named the tab, and the tab named the domain it
// worked. This package is the other shape: ONE process, anchored to a zellij
// *session* rather than to a pane, serving the repository's one fleet — the
// registration named for the resolved single-fleet identity. Nothing about the
// reconcile itself changed — scheduler.Scheduler.Tick still runs the same
// phases over the same journals — the conductor only decides *how many* panes
// a service may start and *where* the report goes.
//
// # Election
//
// Every invocation registers its fleet and then races for one flock on
// .scheduler/loop.lock (election.Election). The winner conducts; the losers
// become *followers* that tail the fleet's report stream and print it —
// re-rendered from a JSON round trip, not the original bytes; see Seams.Emit
// for the --json key-order asymmetry. The lease is the held file descriptor, so
// a conductor that dies — cleanly, crashed, or kill -9ed — releases it
// instantly and a follower is promoted within one poll with nothing to hand
// over: all durable state is journals and registry files. A promoted follower
// announces itself (scheduler.started) exactly as a fresh loop does, which is
// also what closes the fleet's open failure episode.
//
// # Rotation
//
// The registry is rescanned every rotation, so attaching and detaching need no
// restart and no watcher. Each rotation takes a single zellij snapshot and
// reconciles it against the registration: one whose home_pane_id is no longer a
// live pane is cleared and its compactor dropped. Then the fleet is served
// once. A registration an earlier binary wrote under any other name is reaped
// with one warning line (Startup and every rotation); the one named for the
// fleet is honoured.
//
// # Cadence
//
// A rotation takes one interval: the service, then the sleep. Reload checks
// happen after the service and never inside one — a re-exec mid-reconcile
// would leave the world half-acted-on.
//
// # Ceiling
//
// The fleet's pane cap is derived from the slice's own numbers where it can be:
// floor(fleet.memory_high / worker.memory_high) is how many panes fit the fleet
// slice at their configured per-pane ceiling, and it wins whenever cgroup
// limits are on and both numbers are set. Otherwise the cap falls back to
// zellij.max_panes. Note what does and does not enforce that number: the ONLY
// hard cap on pane count is zellij.max_panes, applied by the tick itself.
// fleet.memory_high is MemoryHigh=, a soft reclaim threshold — panes over the
// derived ceiling are throttled into reclaim, not refused — so the derived
// ceiling is an admission policy this conductor keeps, never something the
// kernel keeps for it. The slice itself is imposed at conduct-start and the
// result journalled as fleet.limits with the applied/dropped/unknown
// trichotomy worker.limits established: on a host with no cgroup delegation
// every key reports dropped and the fleet runs on, unconfined, exactly as
// before.
//
// # Known hazard, mid-upgrade
//
// A pane-anchored loop from an earlier version running against the same state
// directory during an upgrade can race this conductor for the same board. Stop
// the old loops before starting a conductor.
//
// # Both memory seams are bound
//
// Seams binds two probes onto the same condition: memoryProbe, the
// fleet-slice-aware admission probe, and scopeMemory, which reads ONE pane's
// cgroup memory accounting for the wedge check. Both are PARAMETERS
// [Seams.MakeScheduler] takes, not fields of [Seams] itself, and ConductStart
// binds both off the same resolved slice directory.
//
// scopeMemory arrived LATER than the rest of this package, and deliberately
// so: threading a parameter through a struct, a maker seam and a constructor
// to arrive at NO reader would have shipped a capability that reads as wired,
// type checks, and does not exist. It landed with its reader (bead
// tevel-k9w1j).
package conductor

import (
	"path/filepath"
	"sort"
	"time"

	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/health"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/throttle"
)

// ReportsFilename is the fleet's fan-out stream: <registry>/<name>/reports.jsonl,
// inside the registration's own directory under the registry.
const ReportsFilename = "reports.jsonl"

// ReportsStreamPath is where the conductor fans the named fleet's tick reports
// out for its followers.
//
// Joined with filepath.Join, so the result is cleaned.
func ReportsStreamPath(stateDir, domain string) string {
	return filepath.Join(fleets.RegistryDir(stateDir), domain, ReportsFilename)
}

// Fleet is the two capabilities the conductor actually uses out of the
// scheduler the fleet is ticked through.
//
// The snapshot is reached through a FIELD on *scheduler.Scheduler (its Mux),
// and a field cannot be part of an interface — so the snapshot is named here
// as a method instead, and
// SchedulerFleet is the one-line adapter that supplies it for the production
// type. Naming the two capabilities rather than the concrete scheduler is also
// what lets a test hand the conductor a stub without owning a terminal.
type Fleet interface {
	// Tick reconciles the fleet, as named by context, spawning at most
	// spawnBudget panes (nil meaning no conductor-imposed budget).
	Tick(context *scheduler.FleetContext, spawnBudget *int) (scheduler.TickReport, error)
	// Snapshot is one reading of the whole multiplexer session — the panes and
	// tabs a rotation reconciles the registration against.
	Snapshot() (multiplexer.Snapshot, error)
}

// SchedulerFleet adapts the production *scheduler.Scheduler to [Fleet]: Tick
// is promoted from the embedded pointer, and Snapshot is the one method that
// has to be written because the production type exposes a field where the
// interface needs a call.
//
// NOTHING in this module constructs one yet — there is no loop subcommand to
// bind a real scheduler to real clients. It exists so that the binder arriving
// with the CLI is a single line, and so this package's production shape is
// STATED rather than left to be inferred from a test stub, which is the only
// [Fleet] implementation that exists today.
type SchedulerFleet struct{ *scheduler.Scheduler }

// Snapshot reads the session through the scheduler's own Mux.
func (f SchedulerFleet) Snapshot() (multiplexer.Snapshot, error) { return f.Mux.Snapshot() }

// Compactor is the supervisor-pane reset and human-gate alert for ONE attached
// fleet, narrowed to the two methods a service calls. *compact.Compactor
// satisfies it as-is.
type Compactor interface {
	// AfterTick resets the supervisor pane if this tick earned it, returning
	// what it did, or nil when it did nothing.
	AfterTick(report *scheduler.TickReport) *compact.Outcome
	// AlertHumanGated types one line into the fleet's home pane naming every
	// park in report.HumanGated that needs a person, returning what it did,
	// or nil when it did nothing. A service calls it only after an AfterTick
	// that returned nil, so it is never typed on a reset tick.
	AlertHumanGated(report *scheduler.TickReport) *compact.AlertOutcome
}

// Throttle is the usage-throttle seam; *throttle.Controller (single
// observation) and *throttle.PooledController (pooled F/A observation)
// both satisfy it. Leave it nil to disable throttling; never assign a
// typed-nil pointer.
type Throttle interface {
	Advance(width int) (throttle.Decision, error)
	State() (throttle.State, error)
	Ledger() *throttle.Ledger
}

var (
	_ Throttle = (*throttle.Controller)(nil)
	_ Throttle = (*throttle.PooledController)(nil)
)

// Seams is everything the conductor needs from the world, injected by its
// caller.
//
// The conductor is the engine and the CLI is what binds it to reality, never
// the other way round: rendering a report, printing one, building a Scheduler
// out of real clients — all of that lives in the CLI, and a conductor that
// imported it would close a cycle and make the engine untestable without a
// terminal.
type Seams struct {
	// MakeScheduler builds the one scheduler the fleet is ticked through (the
	// tick takes a scheduler.FleetContext). memoryProbe is the fleet-slice-aware admission probe when the
	// slice cgroup could be resolved, and nil when it could not, which
	// scheduler.New itself reads as "use the host-wide probe" — so a binder
	// forwards it as-is rather than owing this seam a conditional.
	//
	// scopeMemory reads ONE pane's cgroup memory accounting for the wedge
	// check, and is nil when the slice cgroup could not be resolved — which
	// scheduler.New itself reads as "the fleet has no per-pane scopes, so the
	// check is off", never as a default to fill in. A binder forwards it as-is
	// rather than owing this seam a conditional, exactly the shape memoryProbe
	// already has.
	//
	// The error propagates out of conduct-start,
	// because a conductor that cannot build its scheduler has nothing to
	// serve the fleet with.
	MakeScheduler func(
		cfg config.Config,
		memoryProbe func() *pressure.Snapshot,
		scopeMemory scheduler.ScopeMemoryFunc,
	) (Fleet, error)
	// MakeCompactor builds the supervisor-pane reset for the attached fleet,
	// and is always given a pane id the rotation has just seen in the
	// snapshot. Called lazily, during a service, and only for a registration
	// with a live pane — a headless fleet has no pane to reset, and asking
	// the builder to find one itself is what would go looking for
	// $ZELLIJ_PANE_ID and fail.
	//
	// It may fail anyway (the pane can go between the snapshot and the
	// build); the compaction path catches that, notifies, and serves the
	// fleet without a compactor rather than failing the rotation.
	MakeCompactor func(cfg config.Config, st *store.Store, homePaneID, domain string) (Compactor, error)
	// Render is the text a tick prints.
	Render func(report scheduler.TickReport, verbose bool) string
	// Emit prints it. Render and Emit are both the CLI's own. A follower
	// re-renders from a JSON round trip and scrubs terminal control
	// sequences before calling Emit, so its text is not the conductor's
	// live bytes; --json's key-order asymmetry is documented below.
	//
	// payload is `any` because the two call sites genuinely hand it
	// different shapes: a SERVICE passes a typed document
	// ([scheduler.TickReportDocument] for a report, [FailureDocument] for a
	// failed tick), while [Conductor.Follow] passes whatever JSON value the
	// tailed line's "report" key decoded to — which the stream being
	// world-appendable by this user means is not necessarily a map, or present
	// at all.
	//
	// A binder rendering --json uses stdlib encoding/json: two-space indent,
	// HTML escaping off. A value encoding/json refuses — a chan, or a
	// non-finite json.Number re-emitted by Follow — is a stderr diagnostic, not
	// output.
	//
	// A typed document's key order is its struct declaration order, which is
	// the --json order. The conductor's OWN tick
	// output must reach Emit as the typed document (TickReportDocument /
	// FailureDocument), never as a plain map, whose top-level keys would
	// print sorted instead of in --json order; nested Go maps print sorted
	// (tevel-m9zu6.109). fanOut's reportDocument constraint refuses a map
	// at compile time, and the stream record nests the same typed document.
	//
	// A Go map is the other half of the boundary. It has no order to keep, so
	// its keys come out SORTED wherever it appears — which is the whole of a
	// follower's decoded payload (the key-order asymmetry against the
	// conductor's own typed document) — and that is also what a service's
	// report payload hits in its nested shapes: the report's `focus`, and the maps inside its list fields,
	// are Go maps, so an `actions` entry prints as {detail, kind, run_id}
	// rather than in declaration order. Closing THAT means giving
	// those nested shapes an ordered type; follow-up bead tevel-m9zu6.109
	// owns it, and a local fix in the binder would be a second answer to
	// reconcile when that one lands.
	Emit func(payload any, text string, asJSON bool)
	// Sleep is the cadence.
	Sleep func(seconds float64)
	// Clock was the in-memory turn-order clock. The conductor serves one fleet
	// and orders no turns, so it is never read; a binder may still set it.
	//
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
	Clock func() float64
	// Notify is the stderr channel: registry anomalies, refusals, and
	// compactor failures go here, never onto stdout, which owes its reader
	// exactly one document per service.
	Notify func(message string)
	// Session is the zellij session this conductor's multiplexer is bound to: the
	// resolved --session / [zellij] session, else $ZELLIJ_SESSION_NAME. "" means
	// unknown (herdr, or no session), which turns the foreign-session check in
	// reconcileLiveness off. A registration whose home pane was stamped in another
	// session is served without that pane: zellij pane ids repeat across sessions,
	// so this conductor's snapshot cannot vouch for it.
	Session string
	// Signal is kill(pid, 0) for the registration-liveness check (fleets.StaleLoop): a
	// source=loop registration whose recorded loop pid is gone is not served. nil turns the
	// check off and every readable registration is served, exactly as before the field existed.
	Signal fleets.ProcessSignal
	// Watch is the reload watcher the rotation polls between services. nil
	// disables reloading, matching reload.WatchFor's own contract; a binder
	// forwards reload.WatchFor's *reload.SourceWatch here, or wraps it (a
	// release build with reloading on gets an *update.ReleaseWatch). A nil
	// source is still forwarded as the typed nil *reload.SourceWatch, and
	// ReloadIfChanged treats that as "disabled" too.
	//
	// Typed as the [reload.Poller] CAPABILITY rather than the concrete
	// *reload.SourceWatch so this package's own tests can prove the rotation
	// actually polls it. A live *reload.SourceWatch is the one thing a test
	// here must never hold: its Poll runs the real preflight, which execs the
	// candidate binary — under `go test` that is the test binary — and a
	// passing preflight really re-execs. A fake injected here must therefore
	// only ever answer a refusal or the zero Decision; see [reload.Poller].
	Watch reload.Poller
	// Platform is the seam internal/limits uses to impose and read back the
	// fleet slice. The zero value resolves, in [New], to
	// limits.DefaultPlatform().
	Platform limits.Platform
	// CgroupRoot is the root the cgroup tree is read under, threaded
	// explicitly. Empty means "/", applied by its readers at the call site
	// rather than here, so an injected root of "" stays distinguishable
	// from an injected "/".
	CgroupRoot string
	// Throttle is the usage-throttle seam, advanced once per rotation.
	// nil means no throttle at all: every path is byte-identical to a build
	// without the feature, except that reconcile still refuses to adopt a pane
	// an earlier forced handoff retired (see scheduler.paneRetiredByHandoff).
	Throttle Throttle
	// BeadPriority reads a bead's live priority (lower number = more
	// important); nil, or ok=false, means unknown, which retires as bd's
	// default priority 2.
	BeadPriority func(beadID string) (int, bool)
	// HandoffGraceSeconds is how long an asked-for handoff may take before the
	// pane is closed regardless ([usage] handoff_grace_seconds).
	HandoffGraceSeconds float64
	// OnConduct is called once each time this process BECOMES the
	// conductor — the first cycle of [Run] that holds the loop lock,
	// including a follower's promotion — after ConductStart succeeded and
	// before that cycle's first rotation. A follower never calls it, and
	// neither does [RotateOnce] (the lockless one-shot `tick`). nil is a
	// no-op. The binder starts the usage worker here, so only the
	// conductor samples or reads subscription usage.
	OnConduct func()
	// PrepareConduct is called once each time this process BECOMES the
	// conductor — the first cycle of [Run] that holds the loop lock — before
	// that cycle's ConductStart and before OnConduct. A non-nil error ends
	// [Run] with that error: no rotation, no fallback to following and no
	// retry. A follower never calls it, and neither does [RotateOnce]. nil is
	// a no-op. The binder tries the user-wide usage-writer lease here and
	// never refuses over it: a conductor that cannot take the lease conducts
	// as a follower, and the binder's only error is an unresolvable home.
	PrepareConduct func() error
	// Restart replaces this process with a fresh image when the rotation's
	// reload check asks for it (reload.ReloadIfChangedWithRestart's restart).
	// nil is reload.Restart itself. The binder wraps it so background work
	// is drained before the exec and resumed if the exec fails.
	Restart func([]string) error
	// AgyCrossFamily reports whether Antigravity Gemini quota allows
	// cross-family reviewers for this rotation. nil disables (fail-closed).
	AgyCrossFamily func() bool
	// AgyFallbackPath is the user-wide google-ai-ultra -> agy fallback latch
	// (config.Layout.AgyFallbackPath). "" means no latch file: only
	// [usage] agy_fallback = "force" can make the fallback effective.
	AgyFallbackPath string
	// AgyAvailable reports whether the agy CLI is runnable (on PATH). nil reads
	// as unavailable, which keeps the fallback off (fail-closed).
	AgyAvailable func() bool
	// Now is the wall clock the fallback latch is evaluated against; nil is
	// time.Now.
	Now func() time.Time
	// NotifySupervisorSkill briefs the live same-host supervisors that the
	// supervisor skill surface changed to digest, and reports whether any pane
	// received the notice (false with a nil error: nobody was live, or every
	// supervisor already had it). Called only when the digest moved from the
	// baseline kept in the state dir, never on a first sighting. A non-nil error
	// is one non-fatal note and keeps the old baseline so the next tick retries;
	// a nil error advances it. nil records and advances the baseline silently.
	NotifySupervisorSkill func(digest string) (delivered bool, err error)
}

// compactorEntry is the fleet's compactor and the home pane it was built for.
type compactorEntry struct {
	paneID    string
	compactor Compactor
}

// Conductor is the rotation engine's state: it is what a run carries between
// cycles.
//
// Per-process scratch, all of it, exactly like health.TickHealth: the durable
// facts are in the journals and the registry, and a conductor that dies loses
// only its turn order and its in-flight counters, which the next one rebuilds
// by rescanning.
type Conductor struct {
	Config config.Config
	Store  *store.Store
	Seams  Seams
	AsJSON bool
	// Verbose is the caller's --verbose, passed to Seams.Render.
	Verbose bool
	// StateDir is Config.StateDir, held directly.
	StateDir string

	// fleet is the one scheduler the fleet is ticked through. nil until
	// conduct-start builds it.
	fleet Fleet
	// services is how many services this process has performed or printed.
	services int
	// The maps below are keyed by the registration's name. Only the one fleet's
	// registration is ever served, so each holds at most one live entry; the key
	// is what lets an entry be forgotten when the registration leaves the
	// registry and re-attaches.
	//
	// healths is the failure-episode tracker.
	healths map[string]*health.TickHealth
	// compactors maps the name to the home pane its compactor was built for
	// and that compactor. Rebuilt when the fleet is re-attached to a different
	// pane, dropped when its pane goes; never built at all for a headless
	// fleet.
	compactors map[string]compactorEntry
	// foreignNoted holds the names whose current foreign-session episode was
	// already notified, so the note is said once per episode.
	foreignNoted map[string]bool
	// staleNoted holds the names whose current stale-loop episode was already notified,
	// once per episode (the same shape as foreignNoted). It also rate-limits healSelf's
	// "could not re-register" notice for the conductor's own fleet.
	staleNoted map[string]bool
	// reapNoted holds the foreign names whose registration could not be removed
	// and whose current episode was already notified (reapForeign).
	reapNoted map[string]bool
	// self is the registration Startup registered for this invocation, or nil. The rotation
	// never drops it as stale: it re-registers it instead (dropStale).
	self *fleets.Registration
	// unverifiedNoted holds the names whose current unverified-session
	// episode (a home pane stamped with no zellij session, seen by a
	// session-bound conductor) was already notified, once per episode.
	unverifiedNoted map[string]bool
	// lastFailed is whether the LAST service failed. The exit code reads this.
	lastFailed map[string]bool
	// owners is the OWNERSHIP domain the last service ran under, i.e. the key
	// its failure episode is journalled against. Kept alongside lastFailed
	// rather than derived on demand so HealthyOwners reports the domain a
	// service actually used, not the one ownership resolution would give now.
	owners map[string]string
	// kept is the run ids the last successful tick reported kept
	// (scheduler.TickReport.KeptRunIDs); retireTargets passes those runs over.
	kept map[string][]string
	// anySuccess is whether ANY service has ever completed in this process.
	// The fail-fast is process-level on purpose: a conductor that has
	// reconciled the fleet and then fails a tick is a supervisor with a broken
	// fleet, not an unstartable supervisor.
	anySuccess bool
	// orders is this rotation's usage-throttle orders, handed to the tick; nil
	// when the throttle is off. Reset at the top of every rotation.
	orders *scheduler.ThrottleOrders
	// skillWarned is the last supervisor-skill note said, so a delivery that
	// keeps failing is noted once (syncSupervisorSkill).
	skillWarned string
	// agyFallback is whether the agy fallback was effective on the last
	// rotation that evaluated it; agyFallbackSeen is false until the first
	// one, which sets the baseline without journaling a transition.
	agyFallback, agyFallbackSeen bool
	// agyForceWarned is set once the "force without agy" notice was said.
	agyForceWarned bool
}

// New builds a Conductor with every map allocated, so no arm has to check for
// a nil one before writing.
//
// A zero Seams.Platform resolves to limits.DefaultPlatform() — detected on Run,
// the field every real platform sets and no honest zero value has.
// Seams.CgroupRoot is left exactly as given; its readers apply the
// empty-means-root default at their own call sites.
func New(cfg config.Config, st *store.Store, seams Seams, asJSON, verbose bool) *Conductor {
	if seams.Platform.Run == nil {
		seams.Platform = limits.DefaultPlatform()
	}
	return &Conductor{
		Config:          cfg,
		Store:           st,
		Seams:           seams,
		AsJSON:          asJSON,
		Verbose:         verbose,
		StateDir:        cfg.StateDir,
		healths:         map[string]*health.TickHealth{},
		compactors:      map[string]compactorEntry{},
		foreignNoted:    map[string]bool{},
		staleNoted:      map[string]bool{},
		reapNoted:       map[string]bool{},
		unverifiedNoted: map[string]bool{},
		lastFailed:      map[string]bool{},
		owners:          map[string]string{},
		kept:            map[string][]string{},
	}
}

// Reached reports whether this process has performed or printed as many
// services as it was asked for. A maxTicks of 0 means "no limit"
// and is never reached.
func (c *Conductor) Reached(maxTicks int) bool {
	return maxTicks != 0 && c.services >= maxTicks
}

// ExitCode is 1 if the last service failed, else 0.
func (c *Conductor) ExitCode() int {
	for _, failed := range c.lastFailed {
		if failed {
			return 1
		}
	}
	return 0
}

// HealthyOwners are the ownership domains whose LAST service returned — see
// [RotationOutcome].
//
// A fleet this conductor never served (no registration of its name) is absent
// rather than assumed healthy: the whole point is that only a tick that
// RETURNED is evidence the phase machinery works.
//
// De-duplicated and SORTED, so the result is compared and printed without
// depending on Go's map order.
func (c *Conductor) HealthyOwners() []string {
	seen := map[string]struct{}{}
	for domain, failed := range c.lastFailed {
		if failed {
			continue
		}
		owner, ok := c.owners[domain]
		if !ok {
			continue
		}
		seen[owner] = struct{}{}
	}
	owners := make([]string, 0, len(seen))
	for owner := range seen {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	return owners
}

// Services is how many services this process has performed or printed.
//
// A getter because services is unexported and this file is frozen once its
// package lands: the arms that come later assert the count from their own
// files, and a getter is what lets them do that without reopening this one.
func (c *Conductor) Services() int { return c.services }
