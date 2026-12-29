// Phase 3 — put a lost-but-live run back into a pane, unless it is blocked
// or exhausted (in which case respawning would only burn a slot to announce
// nothing has changed).
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"maps"

	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/worker"
)

// ReviveHaltedDetail is the revive-skipped detail for a lost run held back
// because usage has halted admission.
const ReviveHaltedDetail = "usage halted"

// reportReviveHalted reports each lost run revive would have considered as
// revive-skipped while usage has halted admission. A merged run is left
// unreported, as revive itself leaves it (reap handles it).
func reportReviveHalted(board model.Board, report *TickReport) {
	for _, run := range board.Lost() {
		if !run.Merged() {
			report.Add("revive-skipped", run.RunID, ReviveHaltedDetail)
		}
	}
}

// reportReviveHeld reports every lost run's revive held for hold, the API
// rate-limit backoff.
func reportReviveHeld(board model.Board, hold string, report *TickReport) {
	for _, run := range board.Lost() {
		if !run.Merged() {
			report.Add("revive-skipped", run.RunID, hold)
		}
	}
}

// revive respawns every run whose pane is gone but whose claim is still
// live, skipping one that cannot legally do anything next.
//
// A nil placer means this fleet has nowhere to place a pane at all and
// revive does nothing. Each revived pane goes
// where the placer puts it, and its run.revived journals that tab.
//
// A run's worktree lookup and its pane spawn are ONE failure unit: either failing hands the run back to the next tick
// rather than reviving it half-built. Only a "scheduler error" (the
// errs-family adapter failures — see errs.ErrScheduler's own doc comment) is absorbed into report.Errors
// here; a config-template failure from spawnPane's own WorkerArgv call is
// NOT one of those (see WorkerArgv's doc comment) and propagates out of
// revive entirely, past the one scheduler-error net this loop has.
//
// Each revive re-decides the pane's provider and cross_family from this
// tick's orders before the spawn (reviveOnePane), Build and Research alike; run.revived journals
// provider and cross_family exactly as run.spawned does, so
// cross_family=true returns once another provider recovers.
func (s *Scheduler) revive(board model.Board, p *placer, report *TickReport) error {
	if p == nil {
		return nil
	}
	for _, run := range board.Lost() {
		if run.Merged() {
			// Nothing left to do in a pane; reap will handle it.
			continue
		}
		if run.Blocked {
			report.Add("revive-skipped", run.RunID, BlockedByPhrase(run.BlockedBy))
			continue
		}
		if s.researchEnded(run, report) || acceptanceEnded(run, report) {
			continue
		}
		if run.Exhausted {
			reason := run.ExhaustedReason
			if reason == "" {
				reason = UnnamedReason
			}
			report.Add("revive-skipped", run.RunID, "exhausted: "+reason)
			continue
		}

		// Minted before the pane exists, because it goes on the wrapper's
		// own argv. Nothing kills the process behind the pane this run
		// just lost — a dragged pane keeps working — so the replacement
		// needs an identity the old one cannot claim.
		spawnToken := worker.NewSpawnToken()
		revivedPane, err := s.reviveOnePane(run, p, spawnToken, report)
		var deferral *paneDeferral
		if errors.As(err, &deferral) {
			// Left lost (not parked) for a later tick: see paneDeferral.
			s.noteProviderDrift(run.RunID, &deferral.drift, report)
			report.Add("revive-skipped", run.RunID, err.Error())
			continue
		}
		if err != nil {
			harnessName := s.effectiveHarness(run.WorkerHarness)
			s.recordFleetOp("revive", harnessName, run.Provider, "failed", "revive_failed")
			s.auditFleet(audit.Event{
				Category: audit.CategoryFleet,
				Action:   "fleet.revive",
				Outcome:  audit.OutcomeFailed,
				RunID:    run.RunID,
				BeadID:   run.BeadID,
				Harness:  harnessName,
				Provider: run.Provider,
				Reason:   "revive_failed",
				Detail:   err.Error(),
			})
			if !errors.Is(err, errs.ErrScheduler) {
				return err
			}
			report.Errors = append(report.Errors, fmt.Sprintf("%s: revive failed: %v", run.RunID, err))
			continue
		}

		// The fold scopes a journal to its last traced opening, so the lost
		// session can be folded only until run.revived lands; finishing after a
		// successful respawn (not before) leaves a run whose spawn failed with an
		// open session for the next tick.
		s.finishSession(run.RunID, sessiontrace.OutcomeLost, "", report)

		revived := map[string]any{
			"pane_id": revivedPane.paneID,
			"tab_id":  multiplexer.TabIDJournalValue(revivedPane.tabID),
			// A revive issues the prompt AGAIN, from the text on disk now
			// — so the replacement pane is current by construction and
			// must not inherit the notice its predecessor was owed.
			"source_fingerprint": s.SourceFingerprint,
			"prompt_fingerprint": s.Prompts.Worker,
			"spawn":              spawnToken,
			// spawn_env: the wrapper exports this token to the agent as
			// worker.EnvSpawn, so the own-run guard may require it; journals
			// and panes from before this marker keep the env-only rule. A
			// guardrail, not authentication.
			"spawn_env": spawnToken != "",
		}
		revivedPane.budget.journalInto(revived)
		// The revive re-decided provider and cross_family from this tick's
		// orders, so cross_family=true returns once another provider recovers.
		revivedPane.pm.journalAttachmentInto(revived, false)
		revivedPane.pm.journalHarnessInto(revived, s.Config.Worker)
		// Hashed now, from the directory the revived pane was given, never
		// copied from the earlier spawn.
		journalProvenanceInto(revived, revivedPane.cwd)
		maps.Copy(revived, s.reviveTelemetry(run.RunID))
		if _, err := s.Store.Record(run.RunID, events.RunRevived, revived, events.ActorScheduler); err != nil {
			return err
		}
		harnessName := s.effectiveHarness(run.WorkerHarness)
		if h, ok := revived[events.WorkerHarnessKey].(string); ok && h != "" {
			harnessName = h
		}
		provider := revivedPane.pm.Provider
		if provider == "" {
			provider = run.Provider
		}
		s.recordFleetOp("revive", harnessName, provider, "ok", "")
		s.auditFleet(audit.Event{
			Category: audit.CategoryFleet,
			Action:   "fleet.revive",
			Outcome:  audit.OutcomeOK,
			RunID:    run.RunID,
			BeadID:   run.BeadID,
			Harness:  harnessName,
			Provider: provider,
			Fields: map[string]any{
				"pane_id": revivedPane.paneID,
			},
		})
		report.Add("revived", run.RunID, "respawned in pane "+revivedPane.paneID)
	}
	return nil
}

// revivedPane is what reviveOnePane hands revive to journal: the new pane and
// its tab, the spawn budget it was handed, and the pane model and route it was
// resolved to.
type revivedPane struct {
	paneID string
	tabID  multiplexer.TabID
	cwd    string
	budget paneBudget
	pm     paneModel
}

// reviveOnePane is the worktree-lookup-then-spawn unit revive treats as one
// failure, so its caller can wrap both steps in a single check.
//
// A revive re-resolves the pane persona, model and effort from [worker]
// orchestrator_persona (Build) or research_persona (Research) and the
// CURRENT binding (current by construction, like the prompt), applying the
// orchestrator floor to a Build pane as a spawn does; the
// bead is not read for it. A refusal (see buildPaneModel) is KindConfig, so
// it matches errs.ErrScheduler and revive reports it and moves on rather
// than failing the tick.
//
// It re-decides the provider and cross_family from this tick's orders too.
// It returns the spawn budget the replacement pane was handed (see
// resolvePaneBudget) and its pane model for revive to journal on run.revived;
// error returns carry the zero revivedPane.
func (s *Scheduler) reviveOnePane(
	run model.RunState, p *placer, spawnToken string, report *TickReport,
) (revivedPane, error) {
	if _, _, err := s.agentCommand(run.Workflow, run.TerminalGate, ""); err != nil {
		return revivedPane{}, err
	}
	worktree, err := s.worktreeFor(run)
	if err != nil {
		return revivedPane{}, err
	}
	pm, err := s.buildPaneModel(run.Workflow, run.RunID)
	if err != nil {
		return revivedPane{}, err
	}
	s.noteProviderDrift(run.RunID, pm.drift, report)
	budget := s.resolvePaneBudget(run.RunID, run.Workflow, pm.Persona, report)
	paneID, tabID, err := s.spawnPane(
		run.BeadID, run.Title, worktree, p, &run, spawnToken, run.Workflow, pm, budget.Seconds, report)
	if err != nil {
		return revivedPane{}, err
	}
	return revivedPane{paneID: paneID, tabID: tabID, cwd: worktree, budget: budget, pm: pm}, nil
}
