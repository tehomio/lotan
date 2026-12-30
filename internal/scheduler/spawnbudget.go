// Phase 8.5: the spawn-budget backstop — ending a pane that has stayed
// silent for the whole spawn budget it was handed.
//
// Every pane the scheduler spawns or revives is handed a spawn budget on its
// wrapper argv (the agent sees it as LOTAN_SPAWN_BUDGET_SECONDS) and the
// same value is journalled on its run.spawned / run.revived. The pane-side
// rule times each persona spawn against it; this phase is the backstop for a
// pane that never gets as far as applying that rule — the canonical case is a
// pane wedged at starting that journals nothing at all after its spawn.
//
// The policy is one re-dispatch, then a person:
//
//   - quiet for a whole budget, with no re-dispatch yet this episode: journal
//     run.respawned (by scheduler), then end the pane — SIGTERM to the wrapper's
//     process group when the wrapper is tied to the pane and leads its group,
//     else closeRunPane's wrapper SIGTERM or ClosePane fallback. Nothing is
//     spawned here: the next tick's reconcile marks the run lost only once the
//     pane is gone from the snapshot, and revive re-dispatches it with a fresh
//     spawn token, so two panes never hold one run's grants;
//   - quiet for a whole budget again after that (measured from the
//     run.respawned, so a pane nothing could end still parks), already
//     re-spawned by its own pane, at a merge or deploy step, or with revive
//     off: journal run.exhausted (reason spawn-budget). Park takes the run to
//     a person on the next tick and culls its pane.
//
// A quiet journal is not enough on its own: before either verdict the run's
// off-screen signs of work are read (paneactivity.go) — a new commit or a
// changed file in its worktree, a growing agent or subagent session file —
// and one inside the budget holds the pane for this tick (heldByPaneActivity).
//
// A pane is only ever judged against the budget it was handed: a run whose
// current attach record carries no spawn_budget_seconds (a pane spawned by an
// older scheduler, an adopted pane) is not judged at all.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/terminate"
)

const (
	// spawnBudgetBy is the run.respawned "by" this backstop writes; any other
	// value is a re-spawn the pane journalled itself.
	spawnBudgetBy = "scheduler"
	// spawnBudgetReason is the run.exhausted "reason" this backstop writes.
	spawnBudgetReason = "spawn-budget"
	// deployPhasePrefix marks every step of the deploy workflow.
	deployPhasePrefix = "deploy."
)

// grantHoldingPhases are the worker phases that hold merge or deploy grants:
// a run silent at one of them is never re-dispatched — a second pane picking
// up a half-done merge or deploy is worse than a person looking at it.
var grantHoldingPhases = map[string]struct{}{
	"build.merge":         {},
	"build.deploy":        {},
	"build-direct.finish": {},
	"build-direct.merge":  {},
}

// holdsMergeOrDeployGrants reports whether phase is a merge or deploy step:
// one of grantHoldingPhases exactly, or any deploy-workflow step.
func holdsMergeOrDeployGrants(phase string) bool {
	if _, ok := grantHoldingPhases[phase]; ok {
		return true
	}
	return strings.HasPrefix(phase, deployPhasePrefix)
}

// stepOf is the step half of a "workflow.step" phase, "" when the phase
// carries no step (unknown).
func stepOf(phase string) string {
	_, step, ok := strings.Cut(phase, ".")
	if !ok {
		return ""
	}
	return step
}

// journalInt64 reads an integer journal value back: json.Number as the
// journal decodes it, or the Go integer a fresh record still holds. A float is
// accepted only when it is finite and whole; anything else is not an integer.
func journalInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		if math.IsInf(n, 0) || math.IsNaN(n) || n != math.Trunc(n) {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

// budgetFacts is what the run's journal says about its spawn budget — the
// facts RunState does not fold (run.respawned is a no-op fold).
type budgetFacts struct {
	// known: the current attach record carries a positive spawn_budget_seconds.
	known   bool
	budget  int64
	persona string
	// schedulerRespawned: this backstop already re-dispatched the run in the
	// current episode (since the last run.claimed / run.resumed); respawnAt is
	// when, respawnAtOK whether that stamp parsed.
	schedulerRespawned bool
	respawnAt          time.Time
	respawnAtOK        bool
	// paneRespawned: the pane re-spawned its persona itself since the current
	// attach record.
	paneRespawned bool
	// lastReportedPhase: the phase of the journal's last worker.phase record,
	// "" when it has none. Unlike the folded RunState.Phase, a fresh wrapper's
	// worker.started does not reset it to "starting", so a revived or resumed
	// run silent at its merge or deploy step is still known to be there.
	lastReportedPhase string
}

// spawnBudgetFactsFrom reads budgetFacts out of one run's journal: it finds
// the current attach and episode marks, then reads the attach, respawn and
// last-reported-phase facts from the records.
func spawnBudgetFactsFrom(records []events.Event) budgetFacts {
	attachIdx, episodeIdx := budgetJournalMarks(records)
	var facts budgetFacts
	readAttachFacts(records, attachIdx, &facts)
	readRespawnFacts(records, attachIdx, episodeIdx, &facts)
	facts.lastReportedPhase = lastReportedPhase(records)
	return facts
}

// lastReportedPhase is the phase of the last worker.phase record that names
// one, "" when no record does.
func lastReportedPhase(records []events.Event) string {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event != events.WorkerPhase {
			continue
		}
		if phase, ok := records[i].Data["phase"].(string); ok && phase != "" {
			return phase
		}
	}
	return ""
}

// currentPhase is the phase run is judged at: the last phase its journal
// reports, else the folded run.Phase.
func (f budgetFacts) currentPhase(run model.RunState) string {
	if f.lastReportedPhase != "" {
		return f.lastReportedPhase
	}
	return run.Phase
}

// budgetJournalMarks returns the index of the current attach record
// (run.spawned / run.revived / run.adopted) and of the current episode start
// (run.claimed / run.resumed), each -1 when the journal has none.
func budgetJournalMarks(records []events.Event) (attachIdx, episodeIdx int) {
	attachIdx, episodeIdx = -1, -1
	for i, rec := range records {
		switch rec.Event {
		case events.RunSpawned, events.RunRevived, events.RunAdopted:
			attachIdx = i
		case events.RunClaimed, events.RunResumed:
			episodeIdx = i
		}
	}
	return attachIdx, episodeIdx
}

// readAttachFacts fills the budget facts the current attach record carries.
// An adopted pane was never handed a budget by this fleet.
func readAttachFacts(records []events.Event, attachIdx int, facts *budgetFacts) {
	if attachIdx < 0 || records[attachIdx].Event == events.RunAdopted {
		return
	}
	attach := records[attachIdx]
	n, ok := journalInt64(attach.Data[spawnBudgetSecondsKey])
	if !ok || n <= 0 {
		return
	}
	facts.known = true
	facts.budget = n
	facts.persona, _ = attach.Data[spawnBudgetPersonaKey].(string)
}

// readRespawnFacts fills the respawn facts: this backstop's re-dispatch in
// the current episode, and the pane's own re-spawn since the current attach.
func readRespawnFacts(records []events.Event, attachIdx, episodeIdx int, facts *budgetFacts) {
	for i, rec := range records {
		if rec.Event != events.RunRespawned {
			continue
		}
		by, _ := rec.Data["by"].(string)
		switch {
		case by == spawnBudgetBy && i > episodeIdx:
			facts.schedulerRespawned = true
			facts.respawnAt, facts.respawnAtOK = events.ParseTS(rec.TS)
		case by == workerWatchdogBy:
			// The worker-health watchdog keeps its own replacement tally
			// (workerhealth.go); its respawn is neither this backstop's nor
			// the pane re-spawning itself.
		case by != spawnBudgetBy && i > attachIdx:
			facts.paneRespawned = true
		}
	}
}

// minSpawnBudgetSeconds is the smallest budget any pane can have been handed
// under the current config — the floor below which no run's journal is worth
// reading.
func (s *Scheduler) minSpawnBudgetSeconds() int64 {
	budgets := s.Config.SpawnBudget
	least := math.Min(budgets.DefaultSeconds, budgets.FrontierSeconds)
	for _, seconds := range budgets.Personas {
		least = math.Min(least, seconds)
	}
	for _, seconds := range budgets.Tiers {
		least = math.Min(least, seconds)
	}
	return wholeBudgetSeconds(least)
}

// spawnBudgetEligible reports whether this phase may judge run at all. Every
// run whose silence another phase explains or owns is out: lost or paneless
// (reconcile/revive), closed or merged (completion/reap), blocked or exhausted
// (park), waiting on a person, a stuck handoff, a worker that already exited
// (dead workers), and a pane outside this fleet's worker tabs. A run whose
// agent has not reported yet — the wedged-at-starting pane — IS eligible.
func (s *Scheduler) spawnBudgetEligible(
	run model.RunState, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
) bool {
	switch {
	case !spawnBudgetAttached(run):
		return false
	case spawnBudgetSettled(run):
		return false
	case spawnBudgetAwaited(run):
		return false
	case s.keptOutsideWorkerTabs(run.RunID) || outsideWorkerTabs(run, snapshot, tabs):
		return false
	}
	return true
}

// spawnBudgetAttached reports whether run still has a known live pane:
// a lost or paneless run belongs to reconcile/revive.
func spawnBudgetAttached(run model.RunState) bool {
	if run.Lost || run.PaneID == nil {
		return false
	}
	return *run.PaneID != ""
}

// spawnBudgetSettled reports whether run is already done or parked: closed or
// merged (completion/reap), blocked or exhausted (park).
func spawnBudgetSettled(run model.RunState) bool {
	switch {
	case run.BeadClosed || run.Merged():
		return true
	case run.Blocked || run.Exhausted:
		return true
	}
	return false
}

// spawnBudgetAwaited reports whether run's silence is explained elsewhere:
// waiting on a person, a stuck handoff, or a worker that already exited.
func spawnBudgetAwaited(run model.RunState) bool {
	switch {
	case run.NeedsInput():
		return true
	case run.HandoffStuck:
		return true
	case run.WorkerExited():
		return true
	}
	return false
}

// checkSpawnBudgets is phase 8.5: every eligible live run quiet for at least
// the spawn budget its pane was handed is re-dispatched once, then exhausted
// (see this file's header). A journal it cannot read is a report error, never
// fatal; a journal write it cannot make is.
func (s *Scheduler) checkSpawnBudgets(
	board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, report *TickReport,
) error {
	active := board.Active()
	sortRuns(active)
	floor := float64(s.minSpawnBudgetSeconds())
	for _, run := range active {
		if !s.spawnBudgetEligible(run, snapshot, tabs) {
			continue
		}
		quiet := s.quietFor(run)
		if quiet == nil || *quiet < floor {
			continue
		}
		records, err := journal.Read(s.Store.JournalPath(run.RunID))
		if err != nil {
			report.Errors = append(report.Errors,
				fmt.Sprintf("%s: spawn budget: could not read its journal: %v", run.RunID, err))
			continue
		}
		facts := spawnBudgetFactsFrom(records)
		if !facts.known {
			continue
		}
		elapsed := s.spawnBudgetElapsed(*quiet, facts)
		if elapsed < float64(facts.budget) {
			continue
		}
		if s.heldByPaneActivity(run, facts, report) {
			continue
		}
		if err := s.actOnSpawnBudget(run, facts, elapsed, snapshot, tabs, homePaneID, report); err != nil {
			return err
		}
	}
	return nil
}

// heldByPaneActivity reports whether run, quiet in its journal for a whole
// budget, still shows a sign of work inside that budget that the journal does
// not carry (paneactivity.go): a new commit or changed file in its worktree,
// or a growing agent or subagent session file. Such a run is not judged this
// tick; a "budget-held" report action names the sign.
func (s *Scheduler) heldByPaneActivity(run model.RunState, facts budgetFacts, report *TickReport) bool {
	activity, ok := s.latestPaneActivity(run)
	if !ok {
		return false
	}
	since := math.Max(0, totalSeconds(s.Clock(), activity.at))
	if since >= float64(facts.budget) {
		return false
	}
	report.Add("budget-held", run.RunID, fmt.Sprintf(
		"journal quiet past its %ds spawn budget, but %s %ds ago counts as activity; pane kept",
		facts.budget, activity.what, roundHalfEven(since)))
	return true
}

// spawnBudgetElapsed is how long run has spent against its budget: its quiet
// time, cut back to the time since this backstop's re-dispatch when there was
// one with a readable stamp.
func (s *Scheduler) spawnBudgetElapsed(quiet float64, facts budgetFacts) float64 {
	if !facts.schedulerRespawned || !facts.respawnAtOK {
		return quiet
	}
	return math.Min(quiet, math.Max(0, totalSeconds(s.Clock(), facts.respawnAt)))
}

// actOnSpawnBudget journals the verdict for one run past its budget: the one
// re-dispatch (run.respawned, then the pane is ended), or run.exhausted when
// the re-dispatch is spent or not allowed. It never spawns: revive does, once
// the old pane is gone.
func (s *Scheduler) actOnSpawnBudget(
	run model.RunState, facts budgetFacts, elapsed float64, snapshot multiplexer.Snapshot,
	tabs []multiplexer.TabInfo, homePaneID *string, report *TickReport,
) error {
	phase := facts.currentPhase(run)
	data := map[string]any{
		"run":             run.RunID,
		"step":            stepOf(phase),
		"persona":         facts.persona,
		"budget_seconds":  facts.budget,
		"elapsed_seconds": roundHalfEven(elapsed),
	}
	why := ""
	switch {
	case facts.schedulerRespawned:
		why = "it was already re-dispatched once"
	case facts.paneRespawned:
		why = "its pane already re-spawned the persona once"
	case holdsMergeOrDeployGrants(phase):
		why = "it is at a merge or deploy step"
	case !s.ReviveEnabled:
		why = "revive is disabled"
	}
	if why != "" {
		data["reason"] = spawnBudgetReason
		if _, err := s.Store.Record(run.RunID, events.RunExhausted, data, events.ActorScheduler); err != nil {
			return err
		}
		// Nothing is signalled or closed here: park culls the pane next tick.
		report.Add("exhausted", run.RunID, fmt.Sprintf(
			"quiet %ds past its %ds spawn budget and %s; parked for a person",
			roundHalfEven(elapsed), facts.budget, why))
		return nil
	}
	data["by"] = spawnBudgetBy
	if _, err := s.Store.Record(run.RunID, events.RunRespawned, data, events.ActorScheduler); err != nil {
		return err
	}
	report.Add("respawned", run.RunID, fmt.Sprintf(
		"quiet %ds past its %ds spawn budget; ending its pane for one re-dispatch",
		roundHalfEven(elapsed), facts.budget))
	if !s.endRunGroup(run, snapshot, tabs, homePaneID, report) {
		s.closeRunPane(run, snapshot, tabs, homePaneID, report)
	}
	return nil
}

// endRunGroup sends SIGTERM to the process group of run's wrapper, and
// reports whether it did. The group is signalled only when the pane passes
// closeRunPane's refusal rule and is in the snapshot, and the pinned wrapper
// is tied to the pane and leads its own process group (getpgid(pid)==pid) —
// terminate.Group's checks. A false return signalled NOTHING, so the caller's
// closeRunPane is the sole fallback and no process is signalled twice; a
// refused pane is left for closeRunPane to report.
func (s *Scheduler) endRunGroup(
	run model.RunState, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, report *TickReport,
) bool {
	paneID := paneOrEmpty(run.PaneID)
	if paneID == "" {
		return false
	}
	if _, kind := paneRefusal(run, snapshot, tabs, homePaneID); kind != "" {
		return false
	}
	if _, found := snapshot.Pane(paneID); !found {
		return false
	}
	out := terminate.Group(run.WorkerPID, paneID, s.OpenProcess, s.tied)
	if out.OK {
		report.Add("pane-released", run.RunID, fmt.Sprintf(
			"%s; pane %s goes with it if it was spawned --close-on-exit", out.Reason, paneID))
		return true
	}
	report.Add("group-kept", run.RunID, fmt.Sprintf("%s; signalling the wrapper alone", out.Reason))
	return false
}
