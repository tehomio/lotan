// Phase 8.6: the worker-health watchdog — replacing a worker that has crashed
// or gone unresponsive, a bounded number of times.
//
// Three phases already own parts of this ground, and this one fills only the
// gaps between them:
//
//   - a worker that REPORTED its exit (worker.finished / worker.failed) is
//     phase 9's (deadworkers.go): the bead is handed back or blocked;
//   - a pane that is GONE is reconcile's and revive's: it is lost, then
//     respawned;
//   - a pane whose agent journals nothing for a whole spawn budget is phase
//     8.5's (spawnbudget.go).
//
// What none of them sees is a worker that fails without saying so, while its
// pane stays on screen:
//
//   - CRASHED: the wrapper pid its worker.started recorded no longer exists,
//     but no worker.finished or worker.failed ever came (SIGKILL, the OOM
//     killer, a suspended machine's reaped process). Nothing else notices
//     until the spawn budget, which can be an hour away.
//   - UNRESPONSIVE: an ACP worker (`lotan worker --harness agy`) whose
//     <run dir>/worker-heartbeat.json — written for this run's current spawn
//     token — has not advanced for stall.grace_seconds, with no other sign of
//     life: nothing journalled, no commit, no changed file, no growing
//     session. A worker waiting out a provider rate limit (rate_limited in
//     the heartbeat) is not unresponsive.
//
// Both are judged by internal/watchdog and answered the same way as the
// spawn-budget backstop: journal run.respawned (by "watchdog") and end the
// pane, so the next tick's reconcile loses the run and revive re-dispatches
// it with a fresh spawn token — and with it a fresh heartbeat identity, so
// the replaced worker's stale file is never read for the new one. Replacements
// are bounded (watchdog.DefaultMaxReplacements per episode, counted from the
// journal); the next failure journals run.exhausted (reason
// worker-watchdog) and park takes the run to a person. A run at a merge or
// deploy step is never replaced — a second pane picking up a half-done merge
// is worse than a person looking at it — and goes straight to park, as it
// does under the spawn budget.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"math"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/watchdog"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	// workerWatchdogBy is the run.respawned "by" this phase writes.
	workerWatchdogBy = "watchdog"
	// workerWatchdogReason is the run.exhausted "reason" this phase writes.
	workerWatchdogReason = "worker-watchdog"
	// workerReplacementGrace is how long a pane ended for replacement may
	// stay in the snapshot before the replacement is called failed: the
	// pane's close is normally seen on the very next tick, so a pane still
	// there after this long was never closed (a close-pane that exits 0 with
	// no client attached, a wrapper that ignored its SIGTERM).
	workerReplacementGrace = 5 * time.Minute
)

// workerWatchdogPolicy is the thresholds this phase judges with, from config
// the scheduler already has: the unresponsive limit is stall.grace_seconds
// (the same "how long may an agent be silent" knob, off with stall detection)
// and the crash grace is guardrails.dead_worker_grace_seconds.
func (s *Scheduler) workerWatchdogPolicy() watchdog.Policy {
	var p watchdog.Policy
	if stall := s.Config.Stall; stall.Enabled && stall.GraceSeconds > 0 {
		p.StaleAfter = seconds(stall.GraceSeconds)
	}
	if grace := UsableGrace(s.Config.Guardrails.DeadWorkerGraceSeconds); grace != nil {
		p.CrashGrace = seconds(*grace)
	}
	return p
}

// seconds is n seconds as a Duration, clamped so a huge config value cannot
// overflow it.
func seconds(n float64) time.Duration {
	if n >= math.MaxInt64/float64(time.Second) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(n * float64(time.Second))
}

// checkWorkerHealth is the phase entry point: judge every live run's worker
// and replace or park the failed ones. A journal it cannot read is a report
// error, never fatal; a journal write it cannot make is.
func (s *Scheduler) checkWorkerHealth(
	board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, report *TickReport,
) error {
	policy := s.workerWatchdogPolicy()
	if policy.StaleAfter <= 0 && policy.CrashGrace <= 0 {
		return nil
	}
	active := board.Active()
	sortRuns(active)
	for _, run := range active {
		if !s.spawnBudgetEligible(run, snapshot, tabs) {
			continue
		}
		verdict := watchdog.Assess(s.observeWorker(run, policy), policy)
		if verdict.State == watchdog.Healthy {
			continue
		}
		records, err := journal.Read(s.Store.JournalPath(run.RunID))
		if err != nil {
			report.Errors = append(report.Errors,
				fmt.Sprintf("%s: worker watchdog: could not read its journal: %v", run.RunID, err))
			continue
		}
		// The snapshot above is older than the verdict: a worker that wrote
		// worker.finished / worker.failed and exited between the two would
		// read as crashed. Judge the run as its journal reads NOW, and leave
		// a reported exit to phase 9/10.
		if !s.stillWorkerHealthEligible(run, records) {
			continue
		}
		if at, by, pending := pendingReplacement(records); pending {
			// The pane was ended for a re-dispatch — by the spawn-budget
			// backstop a moment ago, or by this phase on an earlier tick —
			// and is not gone from the snapshot yet. Judging it again would
			// count one failure twice. The spawn-budget backstop sees its own
			// unclosed pane through (it exhausts at its second budget); this
			// phase's own pane that outlives the grace was never closed, and
			// holding off forever would strand the run.
			endedAt, ok := events.ParseTS(at)
			if by != workerWatchdogBy || !ok || s.Clock().Sub(endedAt) < workerReplacementGrace {
				continue
			}
			if err := s.exhaustWorker(run, verdict, map[string]any{"run": run.RunID},
				"its pane was ended for replacement but is still open", report); err != nil {
				return err
			}
			continue
		}
		if verdict.State == watchdog.Unresponsive && s.heldByWorkerActivity(run, policy, report) {
			continue
		}
		if err := s.actOnWorkerVerdict(run, verdict, records, policy, snapshot, tabs, homePaneID, report); err != nil {
			return err
		}
	}
	return nil
}

// observeWorker gathers what this tick can see of run's worker.
func (s *Scheduler) observeWorker(run model.RunState, policy watchdog.Policy) watchdog.Observation {
	now := s.Clock()
	obs := watchdog.Observation{Now: now}
	if quiet := s.quietFor(run); quiet != nil {
		obs.LastActivity = now.Add(-seconds(*quiet))
	}
	// The pid is only this attach's wrapper's when the run names its wrapper
	// (SpawnToken) and that wrapper has spoken: an adopted pane can inherit a
	// lost predecessor's dead pid, and probing it would kill a live pane.
	if policy.CrashGrace > 0 && run.WorkerPID != nil && run.SpawnToken != "" && run.WorkerStarted {
		obs.ProcessGone = s.wrapperGone(*run.WorkerPID)
	}
	if policy.StaleAfter > 0 && run.SpawnToken != "" {
		// Only a heartbeat stamped with THIS spawn's token is this worker's: a
		// replaced worker's file lingers in the run directory until the new
		// one writes its first.
		hb, err := worker.ReadACPHeartbeat(s.Config.RunDir(run.RunID))
		if err == nil && hb.Spawn == run.SpawnToken {
			// A heartbeat without a readable last_event_at says nothing of
			// when the worker last moved: not seen, never stale.
			if at, ok := hb.LastEventTime(); ok {
				obs.HeartbeatSeen = true
				obs.RateLimited = hb.RateLimited
				obs.HeartbeatAt = at
			}
		}
	}
	return obs
}

// wrapperGone reports whether pid is probed and certainly gone: only ESRCH
// says so. An unreadable pid, a failed open or a pid that now belongs to
// another process are all "alive" — the bias is toward the false negative.
func (s *Scheduler) wrapperGone(pid int64) bool {
	if s.OpenProcess == nil || pid <= 1 || pid > math.MaxInt32 {
		return false
	}
	proc, err := s.OpenProcess(int(pid))
	if err != nil {
		return errors.Is(err, syscall.ESRCH)
	}
	defer func() { _ = proc.Close() }()
	return errors.Is(proc.Signal(0), syscall.ESRCH)
}

// heldByWorkerActivity reports whether run's worker, silent in its heartbeat,
// still shows an off-screen sign of work inside the stale limit (a commit, a
// changed file, a growing session — paneactivity.go), such as a long tool call
// that emits no ACP event. The run is not judged this tick.
func (s *Scheduler) heldByWorkerActivity(run model.RunState, policy watchdog.Policy, report *TickReport) bool {
	activity, ok := s.latestPaneActivity(run)
	if !ok {
		return false
	}
	since := math.Max(0, totalSeconds(s.Clock(), activity.at))
	if seconds(since) >= policy.StaleAfter {
		return false
	}
	report.Add("watchdog-held", run.RunID, fmt.Sprintf(
		"worker heartbeat is stale, but %s %ds ago counts as activity; worker kept",
		activity.what, roundHalfEven(since)))
	return true
}

// stillWorkerHealthEligible re-checks run against its freshly read journal:
// the board this phase judged from may predate an exit, a park or a pane loss
// the worker or another writer journalled since.
func (s *Scheduler) stillWorkerHealthEligible(run model.RunState, records []events.Event) bool {
	fresh := model.Replay(run.RunID, records)
	return spawnBudgetAttached(fresh) && !spawnBudgetSettled(fresh) && !spawnBudgetAwaited(fresh)
}

// pendingReplacement reports whether the scheduler has already ended the
// current pane for a re-dispatch — a run.respawned by the scheduler or the
// watchdog after the current attach record — and the stamp and "by" of the
// latest such record. A fresh attach (run.revived) closes it.
func pendingReplacement(records []events.Event) (at, by string, pending bool) {
	attachIdx, _ := budgetJournalMarks(records)
	for i := attachIdx + 1; i < len(records); i++ {
		if records[i].Event != events.RunRespawned {
			continue
		}
		if who, _ := records[i].Data["by"].(string); who == spawnBudgetBy || who == workerWatchdogBy {
			at, by, pending = records[i].TS, who, true
		}
	}
	return at, by, pending
}

// watchdogReplacements counts the replacements this watchdog already made in
// run's current episode (since its last run.claimed / run.resumed).
func watchdogReplacements(records []events.Event) int {
	_, episodeIdx := budgetJournalMarks(records)
	n := 0
	for i, rec := range records {
		if rec.Event != events.RunRespawned || i <= episodeIdx {
			continue
		}
		if by, _ := rec.Data["by"].(string); by == workerWatchdogBy {
			n++
		}
	}
	return n
}

// actOnWorkerVerdict journals the verdict for one failed worker: a
// replacement (run.respawned, then the pane is ended for revive to refill) or
// run.exhausted when the budget is spent or a replacement is not allowed.
func (s *Scheduler) actOnWorkerVerdict(
	run model.RunState, verdict watchdog.Verdict, records []events.Event, policy watchdog.Policy,
	snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo, homePaneID *string, report *TickReport,
) error {
	replacements := watchdogReplacements(records)
	maxReplacements := policy.MaxReplacements
	if maxReplacements <= 0 {
		maxReplacements = watchdog.DefaultMaxReplacements
	}
	phase := budgetFacts{lastReportedPhase: lastReportedPhase(records)}.currentPhase(run)
	action := watchdog.Decide(verdict, replacements, policy)
	why := ""
	switch {
	case action == watchdog.GiveUp:
		why = fmt.Sprintf("it was already replaced %d time(s)", replacements)
	case holdsMergeOrDeployGrants(phase):
		why = "it is at a merge or deploy step"
	case !s.ReviveEnabled:
		why = "revive is disabled"
	default:
		// A pane closeRunPane would refuse can never be ended, so a
		// run.respawned for it would only strand the run behind the pending
		// check: send it to a person instead.
		if _, kind := paneRefusal(run, snapshot, tabs, homePaneID); kind != "" {
			why = "its pane (" + kind + ") cannot be ended"
		}
	}
	detail := map[string]any{
		"run":              run.RunID,
		"state":            string(verdict.State),
		"quiet_seconds":    roundHalfEven(verdict.Quiet.Seconds()),
		"max_replacements": maxReplacements,
	}
	if why != "" {
		detail["detail"] = verdict.Reason
		return s.exhaustWorker(run, verdict, detail, why, report)
	}
	data := detail
	data["by"] = workerWatchdogBy
	data["reason"] = verdict.Reason
	data["replacement"] = replacements + 1
	if _, err := s.Store.Record(run.RunID, events.RunRespawned, data, events.ActorScheduler); err != nil {
		return err
	}
	report.Add("respawned", run.RunID, fmt.Sprintf(
		"worker %s (%s); ending its pane for replacement %d/%d",
		verdict.State, verdict.Reason, replacements+1, maxReplacements))
	if !s.endRunGroup(run, snapshot, tabs, homePaneID, report) {
		s.closeRunPane(run, snapshot, tabs, homePaneID, report)
	}
	return nil
}

// exhaustWorker journals run.exhausted (reason worker-watchdog) for a worker
// that cannot be replaced, for park to take to a person. Nothing is signalled
// or closed here: park culls the pane next tick.
func (s *Scheduler) exhaustWorker(
	run model.RunState, verdict watchdog.Verdict, detail map[string]any, why string, report *TickReport,
) error {
	detail["state"] = string(verdict.State)
	detail["reason"] = workerWatchdogReason
	if _, ok := detail["detail"]; !ok {
		detail["detail"] = verdict.Reason
	}
	if _, err := s.Store.Record(run.RunID, events.RunExhausted, detail, events.ActorScheduler); err != nil {
		return err
	}
	report.Add("exhausted", run.RunID, fmt.Sprintf(
		"worker %s (%s) and %s; parked for a person", verdict.State, verdict.Reason, why))
	return nil
}
