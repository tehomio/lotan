// The public reconcile entrypoint: one Tick, assembling the phases this
// package's sibling files own into the one order that is correct.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"maps"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/budget"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/prompts"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/usage"
)

// Tick is one full reconciliation of one fleet.
//
// WITHOUT a context the tick is anchored to the pane it was launched from,
// exactly as it always was: it insists on being inside zellij, reads
// $ZELLIJ_PANE_ID, and derives the home tab — and therefore the domain, the
// slaves tab, and the ownership stamp — from that pane. This is the
// single-fleet, one-process-per-tab shape.
//
// WITH a context the caller has already answered all of that, and a
// conductor serving several domains from one process is the reason it can:
// the session it drives may have no client attached at all, so
// RequireInside is skipped (whether the session exists is the caller's
// problem, and it holds the answer), the domain and tab base come from the
// context, and the home pane may be nil. What follows is unchanged — the
// same phases, in the same order, over the same journals.
//
// The numbered list in scheduler.go's package doc is the authority on the
// phases a reader navigates by.
//
// spawnBudget caps how many panes THIS tick may start, below the free-slot
// count it would otherwise use. It is how a conductor keeps one hungry
// domain from taking every slot on the machine in one pass; a budget of 0
// makes the tick reconcile without spawning. nil is no cap at all.
//
// WHY THIS ORDER: the phase-by-phase reasoning lives in this package's own
// doc comment (scheduler.go), which is the single place it is written down
// — it is not repeated here.
//
// ERROR PROPAGATION: the phase methods return errors and this threads them
// straight out, discarding whatever the report had accumulated by then.
// A tick that failed mid-phase has no
// partial report to hand back, and nothing here tries to backfill one.
// Only the tick span reads the partial report (s.tickWorking), so a failed
// tick's span still names the domain it resolved, counts and links what it
// spawned or revived, and logs the errors it gathered; the caller never
// sees it. For the same reason a failed tick does not commit the
// unproven-workspace refusals it raised (commitRefusals), so the next
// successful tick reports them.
func (s *Scheduler) Tick(context *FleetContext, spawnBudget *int) (TickReport, error) {
	start := s.Clock()
	s.finishedThisTick, s.tickWorking, s.refusedThisTick, s.keptThisTick = nil, nil, nil, nil
	s.tickDrains = nil
	s.pendingAcceptance = nil
	report, err := s.tick(context, spawnBudget)
	s.traceTick(start, context, report, err)
	if err == nil {
		s.commitRefusals()
	}
	return report, err
}

// commitRefusals moves the refusals this tick reported into the set later
// ticks suppress, creating refusedAdoptions for a Scheduler built
// without New.
func (s *Scheduler) commitRefusals() {
	if len(s.refusedThisTick) == 0 {
		return
	}
	if s.refusedAdoptions == nil {
		s.refusedAdoptions = map[refusedAdoption]struct{}{}
	}
	maps.Copy(s.refusedAdoptions, s.refusedThisTick)
}

// tick is the untraced reconciliation Tick wraps.
func (s *Scheduler) tick(context *FleetContext, spawnBudget *int) (TickReport, error) {
	if context == nil {
		if err := s.Mux.RequireInside(); err != nil {
			return TickReport{}, err
		}
	}
	report := TickReport{MaxPanes: s.Config.Zellij.MaxPanes, BillingMode: billingMode(s.Config.Usage)}
	s.tickWorking = &report
	s.claimsHalted = false

	// Before any phase, because two of them read it: brief compares live
	// panes against it, and spawn stamps it on the panes it creates.
	s.Prompts = prompts.Resolve(s.Config)
	report.PromptsSupervisor = s.Prompts.Supervisor
	report.PromptsSupervisorSkill = s.Prompts.SupervisorSkill

	snapshot, instance, err := s.measuredSnapshot()
	if err != nil {
		return TickReport{}, err
	}
	// homePaneID is *string from here down: with a context it is whatever
	// the caller holds, and a detached session holds nothing.
	homePaneID, homeBase, err := s.anchor(snapshot, context)
	if err != nil {
		return TickReport{}, err
	}
	s.ReserveExtra = 0
	s.paneOrders = nil
	s.hasContext = false
	s.driftNoted = nil
	if context != nil {
		s.ReserveExtra = context.ReserveExtra
		s.paneOrders = context.Throttle
		s.hasContext = true
	}
	slavesName := naming.SlavesTabName(homeBase, s.Config.Zellij.SlavesTabSuffix)
	selector := homeBase
	if context != nil {
		selector = context.Domain
	}
	fleet := s.fleet(selector)
	if context != nil {
		fleet.MaxPriority = context.MaxPriority
	}
	report.HomeTab, report.SlavesTab = homeBase, slavesName
	report.Domain, report.Owns = fleet.Selects, fleet.Owns

	group, proven := s.findGroup(snapshot, instance, homePaneID, homeBase, &report)
	p := s.newPlacer(snapshot, group, homeBase, slavesName)

	// Every phase re-reads the board (boards), because each writes events
	// the next must see. Which of the two shapes a phase gets is decided
	// here and nowhere else: `owned` unless the method's own doc says
	// otherwise.
	full, _, err := s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if s.hubWorker != nil {
		// Before any phase that may hand a bead back, so a restarted worker
		// routes it to the hub rather than to the local tracker.
		s.restoreLeases(full, &report)
	}
	if err := s.attribute(full, snapshot, p.tabs, fleet.Owns, &report); err != nil {
		return TickReport{}, err
	}

	// Phase 0.5 (usage handoffs) — see scheduler.go for why it runs after
	// attribute and before reconcile.
	_, owned0, err := s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.applyThrottle(owned0, snapshot, p.tabs, homePaneID, context, &report); err != nil {
		return TickReport{}, err
	}

	full, _, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.reconcilePanes(full, snapshot, p.tabs, fleet.Owns, proven, &report); err != nil {
		return TickReport{}, err
	}
	if s.hubWorker != nil {
		// Phase 1.5 (hub-worker aborts): after reconcile, so the board is
		// real, and before revive, so an aborted lost run is not respawned.
		if full, _, err = s.boards(fleet); err != nil {
			return TickReport{}, err
		}
		if err := s.abortLeases(full, snapshot, p.tabs, homePaneID, &report); err != nil {
			return TickReport{}, err
		}
	}

	// Phase 1.6 (unspawned claims): after reconcile, whose adoption may give
	// a stranded claim back its pane, and after the hub aborts, which release
	// an aborted lease's run themselves. See unspawned.go.
	_, owned, err := s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.handBackUnspawnedClaims(owned, &report); err != nil {
		return TickReport{}, err
	}

	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.refreshBlockers(owned, &report); err != nil {
		return TickReport{}, err
	}

	// Phase 2.5 (API budget) — before revive and park: a run it ends is not
	// revived and is parked, its pane closed, in this same tick. See
	// budgetphase.go.
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.budgetPhase(owned, &report); err != nil {
		return TickReport{}, err
	}
	// Belt-and-braces for the agy fallback latch: a native google-ai-ultra
	// worker that exited rate limited counts as one 429, in case its Pi
	// session died before its own hook could record it.
	s.recordAgyFallback429s(owned, &report)

	if s.ReviveEnabled {
		if err := p.prepare(&report); err != nil {
			return TickReport{}, err
		}
		_, owned, err = s.boards(fleet)
		if err != nil {
			return TickReport{}, err
		}
		if context != nil && context.Throttle != nil && context.Throttle.Halted {
			// Usage-halted: admission is closed, and a respawned pane is
			// admission by another door — a lost run (a forced handoff
			// still pending, say, whose agent already exited) would come
			// back mid-halt with nothing left to retire it once the
			// force cap has hardened. The run stays lost and is revived
			// by the first tick after the halt lifts.
			reportReviveHalted(owned, &report)
		} else if hold := s.reviveHold(); hold != "" {
			// A rate-limited provider holds revives as it holds spawns.
			reportReviveHeld(owned, hold, &report)
		} else if err := s.revive(owned, p, &report); err != nil {
			return TickReport{}, err
		}
	}

	// Phase 3.5 (park) — runs whether or not revive is enabled, and while
	// usage-halted too. See scheduler.go for why it follows revive.
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	parkFresh, err := s.parkRuns(owned, snapshot, p.tabs, homePaneID, &report)
	if err != nil {
		return TickReport{}, err
	}

	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.briefStalePanes(owned, &report); err != nil {
		return TickReport{}, err
	}

	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.refreshPullRequests(owned, &report); err != nil {
		return TickReport{}, err
	}
	// Phase 5.1 (review findings), on the same owned board: see scheduler.go.
	s.sampleReviewFindings(owned, &report)

	// Phase 5.5 (off-workflow park) — straight after the refresh that first
	// records a pull request, and before completion and reap read the run, so
	// an off-workflow run is parked in the tick that first sees its pull
	// request and its block already stands when they do. parkRuns ran before
	// the refresh, so this phase takes the park path itself, with this tick's
	// snapshot as its pane context. See offWorkflowPark.
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	pane := paneCtx{snapshot: snapshot, tabs: p.tabs, homePaneID: homePaneID}
	if err := s.offWorkflowPark(owned, pane, parkFresh, &report); err != nil {
		return TickReport{}, err
	}

	// Phase 5.2 (review loop) — after the refresh that read each pull request
	// and after the off-workflow park, so a run parked this tick is not fed
	// review feedback. See reviewloop.go.
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.reviewLoop(owned, &report); err != nil {
		return TickReport{}, err
	}

	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.refreshCompletion(owned, &report); err != nil {
		return TickReport{}, err
	}

	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.checkStalledPanes(owned, snapshot, p.tabs, &report); err != nil {
		return TickReport{}, err
	}

	// Straight after the stall check, and deliberately: a wedged pane
	// journals nothing and will usually have just been marked [STALLED] by
	// it. This is the phase that says WHY, and it is the one pane failure
	// the scheduler can measure instead of infer.
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.checkMemoryWedges(owned, &report); err != nil {
		return TickReport{}, err
	}

	// Phase 8.5 (spawn budgets). After the stall and wedge checks — they say
	// WHAT is silent and WHY; this is the phase that acts on it — and BEFORE
	// the snapshot re-read below, so dead workers and reap see any pane this
	// phase released.
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.checkSpawnBudgets(owned, snapshot, p.tabs, homePaneID, &report); err != nil {
		return TickReport{}, err
	}

	// Phase 8.6 (worker health): after the spawn budgets, which it never
	// overlaps (a run either crashed or went unresponsive, or sat silent for a
	// whole budget), on a re-read board for the verdict the phase above wrote.
	// Same placement rule: before the snapshot re-read below, so dead workers
	// and reap see any pane this phase released. See workerhealth.go.
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.checkWorkerHealth(owned, snapshot, p.tabs, homePaneID, &report); err != nil {
		return TickReport{}, err
	}

	// A THIRD reading, freshening what the phases above changed. NOT
	// pinned by a test, and honestly so: phases 1-8 mostly ADD panes
	// (revive respawns a lost run, the placer creates the tab and, on
	// zellij, its console) or touch none at all (phase 8, the wedge check,
	// reads cgroup state and journals). The exceptions are phase 3.5,
	// park, which REMOVES panes (closeRunPane) of blocked and exhausted
	// runs, and phase 8.5, which ends the pane of a run it re-dispatches.
	// Neither disturbs the dead-worker check: DeadWorkerExempt (report.go)
	// exempts blocked and exhausted runs, so a pane park just culled is
	// never a candidate, and phase 8.5 only judges runs whose worker has
	// not exited (WorkerExited false), which this tick cannot change. A
	// run whose pane was just created cannot be a dead worker either —
	// its wrapper has not spoken, so WorkerExited is false. Re-reading
	// here is therefore defence in depth against a phase whose removals
	// the exemption does not cover, rather than a difference anything
	// today can observe.
	snapshot, err = s.Mux.Snapshot()
	if err != nil {
		return TickReport{}, err
	}
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.checkDeadWorkers(owned, snapshot, p.tabs, homePaneID, &report); err != nil {
		return TickReport{}, err
	}

	// reap runs AFTER the phase above, and that order IS load-bearing:
	// when the `bd` re-read at the top of checkDeadWorkers comes back
	// closed, that phase marks the bead closed instead of releasing the
	// run ("confirmed closed before release; reap will cull it"), which is
	// exactly what makes the run Reapable on the board re-read below. The
	// closure is therefore acted on in ONE tick; reversed, it would wait a
	// whole poll interval. Pinned by
	// TestTickADeadWorkerClosureIsReapedInTheSameTick.
	//
	// What is NOT observable is the narrower choice to keep the snapshot
	// above rather than take a third — that, like the reading above, no
	// fixture can pin. The two snapshots could only disagree about a pane
	// phase 9 (dead workers) removed, and that phase removes a pane only when
	// it releases a run; a run it releases is never one reap looks at,
	// because DeadWorkerExempt answers "its bead is closed" for every
	// BeadClosed run and Reapable() is exactly Active && BeadClosed. The two
	// sets are disjoint by construction, so the sharing is a saved zellij
	// round trip and nothing more. See
	// TestTickAReapableRunIsExemptFromTheDeadWorkerRelease, which pins the
	// disjointness itself, since the sharing cannot be pinned directly.
	_, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	if err := s.reap(owned, snapshot, p.tabs, homePaneID, &report); err != nil {
		return TickReport{}, err
	}
	s.sweepWorktrees(&report)
	// Phase 10.6 (disk hygiene): after the sweep, so the trees it removed are
	// out of the measurement, and before spawn and the lease phase, whose
	// admission gate reads the hold it decides. See disk.go.
	s.checkDisk(&report)

	full, owned, err = s.boards(fleet)
	if err != nil {
		return TickReport{}, err
	}
	// OUTSIDE the free-slot check below, deliberately. This is what reports
	// the mode and what retires it, and both must happen on a tick that
	// spawns nothing: a fleet with every pane busy is exactly when a reader
	// most wants the FOCUS line, and the tick that drains the last bead
	// would otherwise leave the fleet pointed at a finished epic until a
	// slot happened to free. The epic closes run here too, OUTSIDE the
	// free-slot and pause checks, like a drain's end, because closing a
	// finished epic admits no work. One shared listing serves the drain
	// close pass, drain resolution and the backlog close pass. Parking makes
	// its own listing (only when a focus is set and a fresh park has a named
	// blocker) because it runs before this shared one.
	//
	// A hub worker skips all three: lotan-server owns the drains, selection
	// and epic closeout of a hub-managed repository.
	var (
		listing *beads.Listing
		closes  epicCloseOutcome
		scopes  []selection.FocusScope
	)
	if s.hubWorker == nil {
		listing = beads.NewListing(s.Beads)
		if closes, err = s.closeDrainEpics(full, listing, &report); err != nil {
			return TickReport{}, err
		}
		// A closeout the drain pass journaled is re-read before the drains
		// resolve, so their report entries carry it on the tick it changed.
		if closes.closeoutChanged() {
			if full, owned, err = s.boards(fleet); err != nil {
				return TickReport{}, err
			}
		}
		if scopes, err = s.resolveTickScopes(full, listing, closes, &report); err != nil {
			return TickReport{}, err
		}
		drainTouched := len(closes.touched)
		if err := s.closeBacklogEpics(full, fleet, listing, &closes, &report); err != nil {
			return TickReport{}, err
		}
		// And again after the backlog pass, so the report's closeout alerts are
		// fresh even on a tick that spawns nothing (paused, or no free slot).
		if len(closes.touched) > drainTouched {
			if full, owned, err = s.boards(fleet); err != nil {
				return TickReport{}, err
			}
		}
		report.CloseoutNotice = closeoutNotice(CloseoutAlerts(full), closes.touched)
		s.reportResearchConfigHold(full, fleet.Selects, &report)
	}
	report.WorkableUnevaluated = workableSelectionSkipped
	pauses := s.pausesFor(full, fleet)
	report.Pauses = pauseReportPayloads(pauses)
	paneRoom := s.Config.Zellij.MaxPanes - len(owned.SlotHolders())
	free := paneRoom
	if spawnBudget != nil {
		// The caller's cap is a CEILING on the fleet's own free slots,
		// never a grant: a conductor handing out three may not push a
		// fleet whose MaxPanes is two past two.
		free = min(free, *spawnBudget)
	}
	switch {
	case paneRoom <= 0:
		report.WorkableUnevaluated = workableNoFreePanes
	case free <= 0:
		report.WorkableUnevaluated = s.noSpawnBudgetReason()
	}
	if s.hubWorker != nil {
		// Phase 11 of a hub worker: start or refuse the leases lotan-server
		// dispatched — never a local selection or claim — and publish the
		// worker's capacity.
		lt := leaseTick{full: full, p: p, fleet: fleet, free: free, paused: len(pauses) > 0}
		lt.prepare = func() error {
			if s.Mux.Layout().WorkersPerTab > 0 {
				fresh, err := s.Mux.Snapshot()
				if err != nil {
					return err
				}
				p = s.newPlacer(fresh, p.group, homeBase, slavesName)
				lt.p = p
			}
			return p.prepare(&report)
		}
		if err := s.startLeases(&lt, &report); err != nil {
			return TickReport{}, err
		}
		if full, owned, err = s.boards(fleet); err != nil {
			return TickReport{}, err
		}
		s.hubWorker.reconcile(full)
		report.Errors = append(report.Errors, s.hubWorker.takeErrors()...)
	} else if len(pauses) > 0 {
		// An operator pause closes admission and nothing else: no claim, no
		// resume-first, no drain pick. The placer is deliberately not
		// prepared either — preparing it can create a worker tab, and a
		// paused tick has nothing to place in one. Every phase above (revive,
		// reap, the drains' own ending) has already run, so in-flight runs
		// keep draining.
		report.WorkableUnevaluated = workablePaused
	} else if free > 0 {
		if s.Mux.Layout().WorkersPerTab > 0 {
			// Reap can have closed a pane, and with it a tab, since the
			// snapshot the placer was built from: place into what is there.
			fresh, err := s.Mux.Snapshot()
			if err != nil {
				return TickReport{}, err
			}
			p = s.newPlacer(fresh, p.group, homeBase, slavesName)
		}
		if err := p.prepare(&report); err != nil {
			return TickReport{}, err
		}
		var resume []string
		if context != nil && context.Throttle != nil {
			resume = context.Throttle.ResumeFirst
		}
		if err := s.spawn(full, p, free, fleet, scopes, resume, listing, closes.closed, &report); err != nil {
			return TickReport{}, err
		}
		full, owned, err = s.boards(fleet)
		if err != nil {
			return TickReport{}, err
		}
	}

	// The LAST reading, and the one that is pinned: spawn (and the
	// placer in front of it) has just added a tab and panes that
	// no earlier snapshot has, and retitle is what puts the attention
	// markers on that tab. See
	// TestTickRetitleSeesTheSlavesTabSpawnCreatedInTheSameTick.
	snapshot, err = s.Mux.Snapshot()
	if err != nil {
		return TickReport{}, err
	}
	if err := s.retitle(owned, snapshot, homeBase, slavesName, p.group, homePaneID, &report); err != nil {
		return TickReport{}, err
	}

	// No re-read of the board first, unlike every phase above: nothing
	// LATER IN THIS TICK reads what this one writes. It does write state —
	// the fleet's fetch clock, and a run's rebase_conflicted — but the next
	// reader of either is the next tick, which re-reads from scratch.
	// The main-sync pane is watched EVERY tick, ahead of Phase 13's own
	// interval, so a finished or timed-out merge is seen promptly; on the
	// latest snapshot, which is the one that shows its pane.
	ended, err := s.reconcileMainSync(full, snapshot, homePaneID, &report)
	if err != nil {
		return TickReport{}, err
	}
	if ended {
		// It journalled main_sync.completed or .failed: re-read, or the
		// stale MainSync.Active would hold off a new spawn for an interval.
		if full, owned, err = s.boards(fleet); err != nil {
			return TickReport{}, err
		}
	}
	if s.Mux.Layout().WorkersPerTab > 0 {
		// Reap, spawn's own bookkeeping or the main-sync close can have
		// closed a tab since p was built: place into what is there.
		if ended {
			if snapshot, err = s.Mux.Snapshot(); err != nil {
				return TickReport{}, err
			}
		}
		p = s.newPlacer(snapshot, p.group, homeBase, slavesName)
	}
	if err := s.refreshCheckouts(owned, fleet.Owns, p, &report); err != nil {
		return TickReport{}, err
	}

	s.commitTrackerInterval(&report)

	s.observeSessions(owned, context, &report)
	s.pruneSessionMaps(full)
	s.finaliseReport(&report, full, owned, fleet.Owns)
	return report, nil
}

func (s *Scheduler) throttleHold() string {
	if o := s.paneOrders; !s.Config.Usage.APIMode() && o != nil && o.AdmissionHold != "" {
		return o.AdmissionHold
	}
	return ""
}

func (s *Scheduler) noSpawnBudgetReason() string {
	if hold := s.throttleHold(); hold != "" {
		return hold
	}
	return workableNoSpawnBudget
}

// recordAgyFallback429s feeds the agy fallback latch (AgyFallbackPath) one
// 429 per (run, spawn) whose native google-ai-ultra worker exited rate
// limited (budget.ExitRateLimited), when [usage] agy_fallback is "auto" in
// subscription billing mode. Fallback panes (run.AgyFallback) run Claude and
// are not counted. An exit older than usage.FallbackWindow is ignored, so a
// restarted scheduler, whose memory of counted exits (agy429Seen) is empty,
// cannot replay old exits into a latch. A failed update is a report error and
// is retried on the next tick; it never fails the tick.
func (s *Scheduler) recordAgyFallback429s(board model.Board, report *TickReport) {
	u := s.Config.Usage
	if s.AgyFallbackPath == "" || u.APIMode() || (u.AgyFallback != "" && u.AgyFallback != config.UsageAgyFallbackAuto) {
		return
	}
	now := s.Clock()
	for key, at := range s.agy429Seen {
		if now.Sub(at) > usage.FallbackWindow {
			delete(s.agy429Seen, key)
		}
	}
	for _, run := range board.Active() {
		if run.AgyFallback || run.EffectiveProvider() != events.ProviderGoogleAIUltra {
			continue
		}
		records, err := journal.Read(s.Store.JournalPath(run.RunID))
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: could not read the journal for google-ai-ultra 429s: %v", run.RunID, err))
			continue
		}
		for _, r := range records {
			if budget.Classify(r) != budget.ExitRateLimited {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, r.TS)
			if err != nil || now.Sub(at) > usage.FallbackWindow {
				continue
			}
			spawn, _ := r.Data["spawn"].(string)
			key := run.RunID + "/" + spawn
			if _, seen := s.agy429Seen[key]; seen {
				continue
			}
			if _, _, err := usage.RecordAgyFallback429(s.AgyFallbackPath, now, false); err != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("%s: could not record a google-ai-ultra 429 on the agy fallback latch: %v", run.RunID, err))
				continue
			}
			if s.agy429Seen == nil {
				s.agy429Seen = map[string]time.Time{}
			}
			s.agy429Seen[key] = at
		}
	}
}
