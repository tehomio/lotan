// Package scheduler is the reconcile loop.
//
// One tick is a full reconciliation, and every tick is safe to run again:
// each phase compares the world (zellij panes, `bd`, GitHub) against the
// journals and emits only the difference. Nothing is remembered between
// ticks in memory, which is why a scheduler can be killed and restarted at
// any instant.
//
// WHICH fleet a tick reconciles comes from one of two places. Given no
// FleetContext it is derived from the pane the process was launched in, as
// it always was — one scheduler, one tab, one domain. Given one, the caller
// states the domain, the tab base, and whether there is a home pane at all,
// and a single process can therefore reconcile several domains in turn
// against a zellij session no client is attached to. Every phase is
// identical either way.
//
// Phase order matters and is not arbitrary. The tick that assembles them
// carries this ordering:
//
//   - 0. attribute — name this fleet the owner of any live run whose pane
//     sits in one of our own worker tabs, so the runs journalled before ownership
//     existed — and therefore carrying none — are not stranded on the
//     board;
//   - 0.5. usage handoffs — only with throttle orders and a HandoffLedger.
//     Ask the panes the conductor chose to write a handoff and, once the
//     grace has run (or the pane is already gone), release and archive
//     them. After attribute, so the owned board it reads already holds
//     every run of this fleet, and BEFORE reconcile: a run whose agent
//     exited after writing its handoff must be archived before reconcile
//     marks it lost, before revive could respawn it, and before
//     dead-workers could count the exit as a failed attempt of the bead.
//     It also leaves out of report.StuckHandoffs any refused pane this
//     tick's reconcile marks lost (presentPaneVerdict), which holds only
//     because reconcile runs next with the same snapshot and worker tabs;
//   - 1. reconcile panes — notice panes that vanished and orphans that
//     should be adopted, so later phases act on the real world rather
//     than a stale board;
//   - 1.5. hub-worker aborts — only in hub-worker mode (UseHubWorker,
//     hub_worker.go): cull the pane of every lease lotan-server aborted and
//     journal its run released, touching no bead. Before revive, so an
//     aborted lost run is never respawned;
//   - 1.6. unspawned claims — hand back every run still claimed with no
//     pane: a process that ended between run.claimed and the spawn left
//     it, and nothing else ever acts on it (unspawned.go). In hub-worker
//     mode the handback is a failed LeaseReport, so the hub reopens the
//     bead;
//   - 2. blockers — ask `bd` whether each live run's bead is still
//     workable. This is BEFORE revive on purpose: a bead can gain a
//     blocking dependency after it was claimed, and respawning an agent
//     onto one is how a pane comes up only to announce it has nothing to
//     do;
//   - 2.5. API budget — in usage.mode = "api" with a [usage.api_budget] cap
//     set, price every active run's journaled and live token usage: warn
//     once at warn_ratio (budget.warn), and past a per-run or daily cap
//     end the run (budget.exceeded, run.exhausted api-budget-exceeded) so
//     park culls its pane in the same tick; fold rate-limited (HTTP 429)
//     worker exits into the per-provider backoff in
//     <stateDir>/budget/api-backoff.json (usage.api_backoff). A met daily
//     cap or a backed-off provider also holds spawns and revives
//     (budgetphase.go);
//   - 3. revive — put a lost-but-live run back into a pane; a blocked or
//     exhausted lost run is parked (3.5), not respawned;
//   - 3.5. park — take every blocked or exhausted run out of the pane
//     pool: flag its bead (a comment, and the needs-human label
//     unless it already carried it), and cull its pane with
//     closeRunPane (terminate-first). The bead stays in_progress with
//     branch and worktree, the run goes lost on the next tick once its
//     pane is gone (a refused cull leaves it in place), and
//     revive brings it back once the state clears; a parked run that
//     has resumed has the label it was given removed. After revive, so
//     a run revived this tick is unflagged in the same tick;
//   - 4. brief — type a notice into panes older than this scheduler's own
//     source. After revive, so a pane respawned this tick is already
//     current and is not told its supervisor changed a second before it
//     started;
//   - 5. pull requests — refresh PR and CI state for every live run, so
//     the panes and the report say what is open. The scheduler WATCHES
//     pull requests; it never merges one;
//   - 5.1. review findings — on the same owned board, journal
//     run.review_findings (counts and rounds only) for each active run whose
//     worktree's build-dispositions.json changed since it was last read and
//     whose projection differs from the last one journaled
//     (reviewfindings.go). Every tick, so the counts are on the journal
//     before a Build `report` step removes the worktree;
//   - 5.2. review loop — on a fresh board, read new human review feedback
//     on each active Build run's open pull request through the Forge,
//     write it sanitized to <runDir>/review-feedback-<round>.json and act
//     per [forge.review_loop] mode: journal it (manual), ask a person
//     (ask), or brief the live pane at the file (auto), exhausting the run
//     for park once max_rounds is spent (reviewloop.go);
//   - 6. completion — notice beads the panes have closed. A pane lands
//     its own PR once CI is green and closes its own bead; that close is
//     what finishes a run;
//   - 7. stalled panes — read the screen of any pane whose agent has gone
//     quiet past the grace, so a run frozen at a prompt is not
//     indistinguishable from one working. After completion so a run
//     whose bead just closed is not judged, and before reap so the
//     marker is stamped in the same tick;
//   - 8. memory wedges — read each active run's own cgroup scope and
//     journal the one pane failure the scheduler can MEASURE rather
//     than infer: a ceiling that has become arithmetically
//     unsatisfiable. Straight after the stall check, and deliberately:
//     a wedged pane journals nothing and will usually have just been
//     marked [STALLED] by it, and this is the phase that says WHY. Off,
//     not degraded, on a fleet with no per-pane scopes;
//   - 8.5. spawn budgets — a live run quiet for the spawn budget its pane
//     was handed has its pane's process group (or, failing that, its
//     wrapper) sent SIGTERM once (run.respawned) so revive re-dispatches
//     it once the pane is gone; quiet a whole budget again, already
//     re-spawned by its pane, at a merge or deploy step, or with revive
//     off, it is journalled run.exhausted (reason spawn-budget) and park
//     takes it to a person. A new commit or changed file in its worktree, or a
//     growing agent or subagent session file, inside the budget counts as
//     activity and holds the pane (paneactivity.go). After the stall and
//     wedge checks, BEFORE the
//     snapshot re-read so phases 9 and 10 see the pane it released;
//   - 8.6. worker health — a live run whose wrapper process is gone without
//     ever reporting an exit (crashed), or whose ACP worker heartbeat has not
//     advanced for stall.grace_seconds with no other sign of life
//     (unresponsive), has its pane ended and is journalled run.respawned (by
//     watchdog) so revive replaces it with a fresh spawn token; a bounded
//     number of times, then — or at a merge or deploy step, with revive off,
//     or when its pane cannot be ended — run.exhausted (reason
//     worker-watchdog) and park takes it to a person. Never judges a worker
//     that reported its exit (phases 9 and 10). After 8.5, before the
//     snapshot re-read (workerhealth.go);
//   - 9. dead workers — release a run whose worker exited while zellij
//     kept its pane on screen, and block its bead once that has happened
//     too often. Every side of its position is load-bearing: AFTER
//     reconcile, so a pane that vanished is already `lost` and belongs
//     to revive rather than here; AFTER revive, so a run respawned this
//     tick already carries a cleared exit code; AFTER completion, so a
//     bead close observed this tick already reads closed; BEFORE reap
//     and spawn, so the slot it frees is refillable in the same tick;
//     and BEFORE retitle, so the question a block raises marks both tab
//     names in the same tick;
//   - 10. reap — cull and archive finished runs, releasing their panes.
//     Releasing a pane is terminating its wrapper, NOT closing the pane:
//     `close-pane` acts on the requesting client's focused pane and does
//     nothing at all when no client is attached, so a pane whose
//     lifetime is tied to its wrapper (`--close-on-exit`) is released by
//     killing that wrapper and is gone by the NEXT snapshot rather than
//     by the time the call returns. The focus dance remains only as the
//     fallback for a pane with no wrapper pid on record. Deliberately
//     kept on phase 9's snapshot rather than taking a third: a run phase
//     9 released is no longer reapable, and a pane that is already gone
//     is skipped;
//   - 10.5. worktree sweep — only with a Sweeper and `[worktree]
//     sweep_enabled`, and at most once per interval (15 minutes) per
//     Scheduler, the first tick of a fresh one included. Run the sweeper
//     over every worktree, workflow directory, scratch path and hidden ref
//     shachar left behind: merged trees are removed, unmerged or dirty
//     work is saved under refs/shachar/reaped/ before its tree goes, and
//     every removal and every keep is named in the report
//     (worktree-removed, worktree-kept). A sweep that cannot run or fails
//     on an entry adds a report error and never fails the tick. After
//     reap, so a run reap just archived is visible to it, and it is what
//     removes the trees the dead-worker and throttle-handoff archive paths
//     strand (they keep the tree and archive the run) once their bead
//     closes; those paths stay unchanged;
//   - 10.6. disk hygiene — only with a DiskHygiene seam and `[disk]
//     enabled` (disk.go). Probe the monitored filesystems, reclaim first
//     (scheduled, soft, or hard-floor emergency), re-probe and evaluate the
//     two-tier hysteresis policy. A mount still below the hard floor holds
//     admission: spawn's pressure gate and hub-worker lease acceptance
//     refuse new work while every running worker is left alone. Hold
//     transitions are journalled (disk.hold_entered, disk.hold_cleared)
//     and the host disk gauges set. After the sweep, so trees it removed
//     are already gone from the measurement, and BEFORE spawn, so the hold
//     applies on the tick that found it;
//   - 11. spawn — first, outside the pause gate and the free-slot check,
//     close the finished epics beneath every drain, resolve (and end) the
//     drains, and close the finished epics this fleet admits in the
//     backlog (epicclose.go): closing a finished epic admits no work. Then
//     fill the slots steps 9 and 10 just freed, placing panes
//     through the worker-tab placer (workertabs.go): backfill a tab with
//     room before creating a new one. The pause gate closes this phase
//     alone: while an operator pause covers the fleet nothing is claimed
//     or placed, and every other phase still runs;
//     A hub worker skips the epic closes and drain resolution and never
//     selects or claims: it starts or refuses the leases lotan-server
//     dispatched (guardrails, pause and free slots decide), publishes its
//     capacity and reports every lease whose run ended;
//   - 12. retitle — the titles describe the world after all of the
//     above. The home (the zellij tab or the herdr workspace) is retitled
//     only when this fleet HAS a home pane in the session, and every
//     worker tab is renamed to match; a fleet a conductor serves
//     headlessly has no home pane, and only its worker tabs exist to be
//     named;
//   - 13. refresh — last: fetch, and rebase the live checkouts that have
//     fallen behind on agent-facing files. Nothing else in the tick
//     depends on it, a worktree `spawn` just cut is at the base ref
//     already, and fast-forwarding the primary checkout can change this
//     process's own source — which `reload` acts on after the tick
//     returns.
//
// What the scheduler deliberately cannot do: merge a pull request, or close
// a bead a pane works. Both belong to the pane that did the work, which is
// the only party holding the context to judge a red check or a review
// comment. The scheduler closes only epics, which a pane never takes, once
// nothing unfinished is left beneath them.
//
// THIS FILE is the substrate every phase is built on: the Scheduler struct
// itself, its exported collaborator seams, and New's default resolution.
// Other files in this same package add the phases (watch, lifecycle,
// spawn) and the tick that assembles them.
package scheduler

import (
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/prompts"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/terminate"
)

// Scheduler is the reconciler's collaborators and the state one tick needs
// to carry, held as EXPORTED fields rather than behind accessors, because
// every one of them is a seam this package's phases (and its test doubles)
// read or replace directly.
//
// Build one with New, never a bare struct literal outside a test that wants
// every seam fully spelled out — New is what resolves a nil seam to the
// same default.
type Scheduler struct {
	Config config.Config
	// Roots is where this repository's assets live (assetroots.Load). nil is
	// the committed checkout of Config.RepoRoot: the activated Pi settings are
	// read from the checkout and the ladder from the checkout's layers. In
	// stealth mode they come from Roots.RenderedRoot and Roots.CoreRoot.
	Roots *assetroots.Roots
	// AmbientEnv lists the KEY=VALUE environment the host release probe may
	// inherit before [worker.env_policy] scrubs it; nil is the process
	// environment. It is a seam so no whole-environment source is wired into a
	// Runner's Options.Env directly.
	AmbientEnv func() []string
	Mux        multiplexer.Client
	Beads      beads.Client
	// Forge is the code forge pull requests are read and opened through.
	Forge  forge.Forge
	Store  *store.Store
	Runner process.Runner
	// Notifier tells the operator a run's pull request is ready for review or
	// a run was parked. nil sends nothing. Delivery is the notifier's own
	// best-effort business: it never fails a tick.
	Notifier Notifier
	// Prices prices API spend for [usage.api_budget] (the embedded table
	// under the user's overrides, pricing.LoadPricesWithOverrides). nil
	// prices from the embedded table alone.
	Prices *pricing.PriceTable
	// budgetUnpriced holds the runs whose unpriced USD warning was already
	// reported this process; in memory on purpose (one warning per run).
	budgetUnpriced map[string]struct{}
	// trackerCommittedAt is when the interval tracker commit last ran (or the
	// conductor started); zero until the first tick. In memory on purpose.
	trackerCommittedAt time.Time
	// trackerCommitFailures counts consecutive non-durable interval
	// commits, clamped to trackerBackoffMaxShift; it doubles the wait
	// before the next attempt. In memory on purpose, like the stamp.
	trackerCommitFailures int
	// epicCloseFailures counts consecutive failed bd close calls per epic id;
	// reset on a successful close or once the epic is labelled ParkLabel. In
	// memory on purpose, like trackerCommitFailures. Lazily allocated by
	// closePlan.
	epicCloseFailures map[string]int
	// MuxEndpoint identifies the multiplexer server Mux drives (herdr.Endpoint).
	// It binds the created-workspace proof that gates headless orphan adoption;
	// empty proves nothing. Copied verbatim.
	MuxEndpoint string
	// MuxName is the display name of the multiplexer backend Mux drives, as
	// the grouped-path operator messages (workertabs.go) say it: "" means
	// "herdr", the wording those messages always had. It only shapes those
	// messages; no journal key, event or decision reads it. Copied verbatim.
	MuxName string
	// MuxGroupNoun is what the grouped-path operator messages call the
	// backend's group of worker tabs: "" means "workspace". Like MuxName it
	// only shapes those messages. Copied verbatim.
	MuxGroupNoun string
	// Clock is when "now" is, for the phases that stamp journal events with
	// it. Always UTC — see events.Utcnow, New's default.
	Clock func() time.Time
	// Sleep lets wall-clock time pass between two samples of a screen — the
	// stall check's own seam. Injected for the same reason Clock is: a test
	// suite must not actually spend the time.
	Sleep func(seconds float64)
	// MemoryProbe reads the machine's (or the fleet slice's) memory
	// pressure for the admission check. Injected for the same reason Clock
	// and Sleep are: a test suite must not depend on how much memory the
	// machine it runs on happens to have free. nil resolves, in New, to the
	// host-wide probe — see New's own comment.
	MemoryProbe func() *pressure.Snapshot
	// ScopeMemory reads ONE pane's cgroup memory accounting for the wedge
	// check.
	//
	// nil is LOAD-BEARING and New does not resolve it, unlike MemoryProbe
	// above: nil is the honest state of a
	// fleet with no per-pane cgroup scopes. No scope means no ceiling, and
	// no ceiling means nothing can become unsatisfiable — so the check is
	// OFF rather than degraded. A default here would point the check at a
	// scope that does not exist and read it as healthy.
	ScopeMemory ScopeMemoryFunc
	// OpenProcess opens a recorded wrapper pid for terminate.ReleasePane and
	// terminate.Group (the spawn-budget backstop's process-group SIGTERM) —
	// reaping a pane means signalling a real process, and a suite that
	// reached the real one would pin/signal whatever process holds the number
	// its fixtures made up. terminate.Group signals a group only through a
	// handle that implements terminate.GroupSignaller (production OpenPID's
	// pidfd handle, terminate.KillGroupOpener in tests); any other handle is
	// refused and nothing is signalled.
	OpenProcess terminate.Opener
	// Tied reports whether a recorded wrapper pid is tied to a run's pane —
	// terminate.ReleasePane asks it after its snapshot gate and before any
	// signal, and terminate.Group before any process-group signal. nil is NOT
	// "no check": closeRunPane resolves it, at call time, to the production
	// check (the pid's /proc environ must name the pane through the ACTIVE
	// backend's variable, s.Mux.PaneIDFromEnv), which fails closed. A test
	// that models wrappers injects its own. An injected false reaches
	// terminate as terminate.ErrNotTied, so it is always reported as not
	// tied.
	Tied func(pid int64, paneID string) bool
	// ReviveEnabled gates the revive phase outright (see
	// Options.Revive).
	ReviveEnabled bool
	// SourceFingerprint is the content hash of the code and config this
	// process is running. Stamped on every pane it spawns, so a later
	// scheduler can tell which panes predate it. Empty disables briefing
	// entirely rather than briefing everything: an unknown version is not
	// evidence of a stale one.
	SourceFingerprint string
	// ReserveExtra is extra CPU headroom this fleet's panes leave alone, on
	// top of [worker.limits] reserve_cores. Set from the tick's
	// FleetContext and reset on a tick that has none, so a conductor
	// round-robining domains cannot leak one fleet's headroom into the next
	// fleet's spawns. Always 0 immediately after New — the tick is what moves it.
	ReserveExtra int
	// paneOrders is this tick's throttle orders for pane provider choice
	// (buildPaneModel); nil = throttle off. hasContext records whether Tick
	// received a non-nil FleetContext (conductor/registered mode), so nil
	// Throttle fails closed rather than falling back to AgyCrossFamily. Both
	// reset every tick to prevent cross-fleet leakage.
	paneOrders *ThrottleOrders
	hasContext bool
	// driftNoted is the provider drift diagnostics already journalled this
	// tick (noteProviderDrift), so many spawns journal one; reset every tick.
	driftNoted map[string]bool
	// Prompts is this tick's reading of what the two audiences are being
	// told. The zero value is fine to start from: it is set at the top of
	// every tick and is NOT resolved once per process the way
	// SourceFingerprint is, because nothing re-execs for an edited
	// workflow document — the running loop is the only thing that can
	// notice, and only by looking again.
	Prompts prompts.Prompts
	// Handoffs records the usage-throttle handoff lifecycle. nil is the off
	// switch (like ScopeMemory): no throttle phase, no resume bookkeeping.
	Handoffs HandoffLedger
	// Lifecycle resolves the layered lifecycle a Build claim records its
	// terminal gate from. nil means no lifecycle policy: see LifecycleResolver.
	Lifecycle LifecycleResolver
	// Sweeper is the worktree sweep the tick runs after reap. Optional: nil
	// means the tick never sweeps (and so does `[worktree] sweep_enabled`
	// false).
	Sweeper WorktreeSweeper
	// Disk is the disk hygiene pass the tick runs after the worktree sweep
	// (phase 10.6, disk.go). Optional: nil means the tick never measures or
	// reclaims disk and never holds admission for it (and so does `[disk]
	// enabled` false).
	Disk DiskHygiene
	// diskReclaimTimeout bounds a single tick's Disk.CheckAndReclaim call;
	// zero uses defaultDiskReclaimTimeout (well below the hub's lease ack
	// timeout). Tests override it to verify deadline enforcement without
	// waiting.
	diskReclaimTimeout time.Duration
	// diskHold is the disk hold reason phase 10.6 last decided, or "" for
	// none; the admission gate (memoryGate) reads it. Kept across ticks so a
	// pass that could not probe leaves the previous verdict standing.
	diskHold string
	// AgyCrossFamily reports whether Antigravity Gemini quota allows
	// cross-family reviewers when Tick runs without a FleetContext
	// (shachar tick direct mode). Optional: nil fails closed.
	AgyCrossFamily func() bool
	// AgyFallbackPath is the user-wide google-ai-ultra -> agy fallback latch
	// (config.Layout.AgyFallbackPath), resolved once by the caller so no
	// tick resolves the layout. "" records nothing: rate-limited
	// google-ai-ultra exits are then not fed to the latch.
	AgyFallbackPath string
	// agy429Seen is "<run>/<spawn>" -> exit time of the rate-limited
	// google-ai-ultra exits already fed to the latch (recordAgyFallback429s),
	// so each spawn counts once. In memory on purpose; entries older than
	// usage.FallbackWindow are pruned.
	agy429Seen map[string]time.Time
	// lastWorktreeSweep is when the sweep phase last ran a pass; zero until
	// the first. In memory on purpose, like trackerCommittedAt.
	lastWorktreeSweep time.Time
	// Telemetry is the emission providers session spans and metrics go
	// through. New defaults it to telemetry.Current(); nil is a no-op.
	Telemetry *telemetry.Providers
	// Live holds the gauge snapshots the metrics callbacks observe. New
	// defaults it to SharedLive(Telemetry); nil is a no-op.
	Live *sessiontrace.Live
	// watermarks holds the session and highest journal seq already emitted per run id (the
	// next fold's AfterSeq). In memory only.
	watermarks map[string]sessionWatermark
	// finished maps a run id to the trace id of its session that ended
	// PARKED, so the same session is never given a second run span.
	finished map[string]trace.TraceID
	// finishedThisTick is every finishSession call since the tick last reset
	// it (the tick package resets it).
	finishedThisTick []finishedSession
	// tickWorking is the report the current tick is building, kept so the
	// tick span can still count and link the runs a FAILED tick spawned or
	// revived and log the errors it gathered: tick discards its report on
	// error. Tick resets it with finishedThisTick.
	tickWorking *TickReport
	// claimsHalted is set (only by noteTracker) once this tick's claim phase
	// saw a tracker transport error; no further claim is made until tick()
	// resets it. Scoped to ONE domain's tick: a conductor serving several
	// domains on this Scheduler resets it per domain.
	claimsHalted bool
	// tickDrains is the drain entries this tick's one resolution produced
	// (resolveTickScopes), in drains mode only; selectBatch reads it. Tick
	// resets it with tickWorking.
	tickDrains *drainSet
	// unresolvedClaims is bead id -> a claim a tracker transport error left
	// without a known outcome, retried by the same domain's next claim phase
	// (retryUnresolvedClaims). In memory on purpose, like
	// trackerCommitFailures; lazily allocated by rememberUnresolved.
	unresolvedClaims map[string]unresolvedClaim
	// refusedAdoptions is every (pane, workspace) adoptOrphans has already
	// reported as refused for an unproven workspace, so each is reported
	// once per Scheduler rather than on every tick. In memory only.
	refusedAdoptions map[refusedAdoption]struct{}
	// refusedThisTick is the refusals the current tick has reported. Tick
	// resets it with tickWorking and moves it into refusedAdoptions only
	// when the tick succeeds, because a failed tick's report never reaches
	// the caller and its refusals must be reported again.
	refusedThisTick map[refusedAdoption]struct{}
	// keptThisTick is the run ids this tick's reconcile kept (paneKept), with their pane outside
	// this fleet's worker tabs. Tick clears it; reconcilePanes rebuilds it each reconcile.
	keptThisTick map[string]struct{}
	// reviewSamples is run id -> the review-findings sampling memory (the
	// build-dispositions.json modification time last read and the projection
	// last journaled); see sampleReviewFindings. In memory on purpose: a cold
	// entry is refilled from the run's journal. Entries of released or
	// archived runs are dropped by the sampling phase.
	reviewSamples map[string]reviewSample
	// hubWorker is the lease seam of a hub-worker loop ([server] mode =
	// "worker"; UseHubWorker); nil is a standalone loop, which selects and
	// claims its own beads.
	hubWorker *HubWorker
	// hubLeasesRestored is set once restoreLeases has read the active runs'
	// leases back. In memory on purpose.
	hubLeasesRestored bool
	// pendingAcceptance holds openspec_change epics queued by holdForCloseout
	// for standalone dispatchAcceptance in this tick. Reset at the start of Tick.
	pendingAcceptance []acceptanceRequest
}

// Options is everything New can be given: the five required collaborators
// (config, multiplexer, beads, github, store) and the optional seams.
//
// Every optional field left at its zero value resolves, in New, to its
// default. The one exception readable from its zero value is Revive: it
// defaults to true, and Go's bool zero value is false, so — exactly as this
// codebase's other true-by-default optionals do (model.RunState's PaneID,
// TabID, ExitCode, WorkerPID) — it is a pointer: nil means the default
// (true), a pointed-to value is taken as given.
type Options struct {
	Config config.Config
	// Roots is copied verbatim; nil means the committed checkout.
	Roots  *assetroots.Roots
	Mux    multiplexer.Client
	Beads  beads.Client
	Github github.Client
	// Forge is the code forge. nil adapts Github (forge.FromClient), so a
	// caller holding only a github.Client gets its reads and creates.
	Forge forge.Forge
	Store *store.Store
	// Notifier is copied verbatim; nil sends nothing.
	Notifier Notifier
	// Prices is copied verbatim; nil prices from the embedded table.
	Prices *pricing.PriceTable
	// MuxEndpoint identifies the multiplexer server Mux drives (herdr.Endpoint).
	// It binds the created-workspace proof that gates headless orphan adoption;
	// empty proves nothing. Copied verbatim.
	MuxEndpoint string
	// MuxName is the display name of the multiplexer backend Mux drives, as
	// the grouped-path operator messages (workertabs.go) say it: "" means
	// "herdr". It only shapes those messages. Copied verbatim from Options.
	MuxName string
	// MuxGroupNoun is what the grouped-path operator messages call the
	// backend's group of worker tabs: "" means "workspace". It only shapes
	// those messages. Copied verbatim from Options.
	MuxGroupNoun string
	// Runner is process.Runner every external command shells out through.
	// nil resolves to process.Default.
	Runner process.Runner
	// Clock nil resolves to events.Utcnow.
	Clock func() time.Time
	// Revive nil resolves to true. See the
	// type's own doc comment for why this is a pointer and not a bool.
	Revive            *bool
	SourceFingerprint string
	// Sleep nil resolves to a real time.Sleep.
	Sleep func(seconds float64)
	// MemoryProbe nil resolves to the host-wide probe over /proc with no
	// cgroup slice.
	MemoryProbe func() *pressure.Snapshot
	// ScopeMemory nil resolves to nil: it is stored VERBATIM,
	// rather than defaulted the way MemoryProbe is. See the Scheduler field of the same name for why
	// nil is load-bearing rather than a gap to fill.
	ScopeMemory ScopeMemoryFunc
	// OpenProcess nil resolves to terminate.OpenPID.
	OpenProcess terminate.Opener
	// Tied nil means the production check; see Scheduler.Tied.
	Tied func(pid int64, paneID string) bool
	// Handoffs is copied verbatim; nil turns the usage-throttle phase off.
	Handoffs HandoffLedger
	// Lifecycle is copied verbatim; nil means no lifecycle policy (see
	// LifecycleResolver).
	Lifecycle LifecycleResolver
	// Sweeper is copied verbatim. Optional: nil means the tick never sweeps.
	Sweeper WorktreeSweeper
	// Disk is copied verbatim. Optional: nil means the tick never runs disk
	// hygiene or holds admission for it.
	Disk DiskHygiene
	// AgyCrossFamily is copied verbatim for direct (nil-context) ticks.
	AgyCrossFamily func() bool
	// AgyFallbackPath is copied verbatim; "" feeds no 429s to the latch.
	AgyFallbackPath string
	// HubWorker puts the scheduler in hub-worker mode (UseHubWorker); nil is
	// a standalone scheduler.
	HubWorker *HubWorker
}

// New builds a Scheduler, resolving every nil seam in opts to the default
// its default.
func New(opts Options) *Scheduler {
	runner := opts.Runner
	if runner == nil {
		runner = process.Default
	}
	clock := opts.Clock
	if clock == nil {
		clock = events.Utcnow
	}
	revive := true
	if opts.Revive != nil {
		revive = *opts.Revive
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = realSleep
	}
	memoryProbe := opts.MemoryProbe
	if memoryProbe == nil {
		memoryProbe = hostMemoryProbe
	}
	open := opts.OpenProcess
	if open == nil {
		open = terminate.OpenPID
	}
	fg := opts.Forge
	if fg == nil && opts.Github != nil {
		fg = forge.FromClient(opts.Github)
	}
	tel := telemetry.Current()
	s := &Scheduler{
		Config:            opts.Config,
		Roots:             opts.Roots,
		Mux:               opts.Mux,
		Beads:             opts.Beads,
		Forge:             fg,
		Notifier:          opts.Notifier,
		Prices:            opts.Prices,
		Store:             opts.Store,
		Runner:            runner,
		MuxEndpoint:       opts.MuxEndpoint,
		MuxName:           opts.MuxName,
		MuxGroupNoun:      opts.MuxGroupNoun,
		Clock:             clock,
		Sleep:             sleep,
		MemoryProbe:       memoryProbe,
		ScopeMemory:       opts.ScopeMemory,
		OpenProcess:       open,
		Tied:              opts.Tied,
		ReviveEnabled:     revive,
		SourceFingerprint: opts.SourceFingerprint,
		ReserveExtra:      0,
		Prompts:           prompts.Prompts{},
		Handoffs:          opts.Handoffs,
		Lifecycle:         opts.Lifecycle,
		Sweeper:           opts.Sweeper,
		Disk:              opts.Disk,
		AgyCrossFamily:    opts.AgyCrossFamily,
		AgyFallbackPath:   opts.AgyFallbackPath,
		Telemetry:         tel,
		Live:              SharedLive(tel),
		watermarks:        map[string]sessionWatermark{},
		finished:          map[string]trace.TraceID{},
		reviewSamples:     map[string]reviewSample{},
	}
	s.UseHubWorker(opts.HubWorker)
	return s
}

// realSleep is the default Sleep seam.
func realSleep(seconds float64) {
	time.Sleep(time.Duration(seconds * float64(time.Second)))
}

// hostMemoryProbe is the default MemoryProbe seam: the host-wide reading,
// over /proc with no cgroup slice.
func hostMemoryProbe() *pressure.Snapshot {
	return pressure.Probe("/proc", "")
}

// markers is this scheduler's four attention markers, as one value — see
// MarkersOf.
func (s *Scheduler) markers() naming.Markers {
	return MarkersOf(s.Config)
}
