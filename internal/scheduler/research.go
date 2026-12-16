// Phase 11's research pass — admitting a pending research request as a
// workflow=research run ahead of ordinary selection — and the two rules that
// end such a run: refreshCompletion's research-end rule and reap's research
// exemption (both call into this file).
//
// A Research run has two endings, and the scheduler treats them alike. On
// publish, Research closes its goal bead; on abandon, it releases the bead
// back to open. Either way, once the worker has exited and `bd` no longer
// shows the bead in_progress, the run ends and is reaped. Neither ending is a
// scheduler write: the scheduler only reads the status Research left.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/term"
)

// ResearchTitlePrefix leads the title of a run the research pass starts, so
// its claim, its pane title and its {title} placeholder all say what the pane
// is doing rather than repeating the bead's own title.
const ResearchTitlePrefix = "research: "

// unknownPane stands for a pane id the research-dispatched action could not
// read back.
const unknownPane = "?"

// ResearchEndedReason is the run.bead_closed reason refreshCompletion records
// when a research run's worker has exited and `bd` no longer shows its goal
// bead in_progress. That covers both Research endings: the bead is closed on
// publish or released to open on abandon. The string still says "handed back"
// for both endings; it is a journaled reason and is kept byte-identical.
const ResearchEndedReason = "research ended — bd shows the goal bead handed back"

// ResearchReapedReason is the run.reaped reason of a research run that ended
// by either ending, closed on publish or released to open on abandon (see
// reapedReason in reap.go). Like ResearchEndedReason, it keeps its wording
// byte-identical.
const ResearchReapedReason = "research ended; the pane handed its goal bead back"

// reportResearchConfigHold reports a hold even when admission is gated off.
func (s *Scheduler) reportResearchConfigHold(full model.Board, domain string, report *TickReport) {
	if len(s.fleetResearchRequests(full, domain)) > 0 {
		if _, err := s.Config.RequireResearchCommand(); err != nil {
			report.Errors = append(report.Errors, err.Error())
		}
	}
}

// dispatchResearch admits this fleet's pending research requests, in journal
// order, while free slots and the per-tick spawn ramp allow, and returns how
// many runs it started in all (started is what earlier passes this tick already
// started) and the free slots left for ordinary selection. A request whose
// bead has an unresolved claim (skip) is left to retryUnresolvedClaims.
//
// It runs inside spawn after the usage throttle and the pane budget have
// capped free, so a throttled or halted budget (spawn is never called with
// free <= 0) holds every request pending, exactly as it holds any spawn.
//
// Each request is re-checked against a FRESH tracker read: `bd show` for the
// bead and the Research roots, through selection.ResearchVeto — the same
// predicate the console applied when the request was made — with the pending
// set passed as nil, because the request being dispatched is itself pending.
// A request the predicate refuses is withdrawn with the predicate's reason. A
// guardrail block or the memory-pressure hold reports a rejection row and
// keeps the request pending; so does a start that fails. Only a successful
// start journals research.dispatched, which removes the request.
//
// An unset [worker] research_command is reported by the tick even when this
// pass is gated off; the pass keeps every request without claiming. A tracker
// read that fails with an errs-family error is reported and keeps the request (Show) or every request
// (the Research roots); any other Show failure fails the tick.
func (s *Scheduler) dispatchResearch(
	full model.Board, p *placer, free, started int, skip map[string]struct{},
	fleet Fleet, gate *memoryGate, report *TickReport,
) (int, int, error) {
	requests := s.fleetResearchRequests(full, fleet.Selects)
	if len(requests) == 0 {
		return started, free, nil
	}
	if _, err := s.Config.RequireResearchCommand(); err != nil {
		return started, free, nil
	}
	taken := activeRunBeads(full)
	for _, request := range requests {
		if s.claimsHalted {
			break
		}
		if free <= 0 || started >= s.Config.Guardrails.MaxSpawnsPerTick {
			break
		}
		if _, pending := skip[request.Bead]; pending {
			continue
		}
		candidate, keepGoing, err := s.admissibleResearch(request, fleet, taken, gate, report)
		if err != nil || !keepGoing {
			return started, free, err
		}
		if candidate == nil {
			continue
		}
		ok, err := s.startResearch(*candidate, request, p, fleet, report)
		if err != nil {
			return started, free, err
		}
		if ok {
			free--
			started++
		}
	}
	return started, free, nil
}

// admissibleResearch re-checks one request and returns the candidate to start,
// or nil when the request was withdrawn or held this tick. keepGoing false
// ends the pass with every remaining request kept (the Research roots could
// not be read); a non-nil error fails the tick.
func (s *Scheduler) admissibleResearch(
	request model.ResearchRequest, fleet Fleet, taken map[string]struct{}, gate *memoryGate,
	report *TickReport,
) (*selection.Candidate, bool, error) {
	record, err := s.Beads.Show(request.Bead)
	if err != nil {
		s.noteTracker(request.Bead, err, report)
		if !errors.Is(err, errs.ErrScheduler) {
			return nil, false, err
		}
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: could not read the bead for its research request (kept): %v", request.Bead, err))
		return nil, true, nil
	}
	candidate := selection.ParseBead(record)
	reason, read := s.researchRefusal(candidate, fleet, taken, report)
	if !read {
		return nil, false, nil
	}
	if reason != "" {
		return nil, true, s.withdrawResearch(request, reason, report)
	}
	if reason := s.guardrailBlock(candidate); reason != "" {
		report.Rejections = append(report.Rejections, map[string]string{"bead": request.Bead, "reason": reason})
		return nil, true, nil
	}
	if reason := gate.reason([]selection.Candidate{candidate}); reason != "" {
		report.Rejections = append(report.Rejections, map[string]string{"bead": request.Bead, "reason": reason})
		return nil, true, nil
	}
	candidate.Workflow = events.WorkflowResearch
	candidate.Title = ResearchTitlePrefix + candidate.Title
	return &candidate, true, nil
}

// researchRefusal is selection.ResearchVeto (selection.ResearchVetoSingleFleet
// in drains mode) for candidate against a fresh
// read of the Research roots (pending passed as nil: the request being judged
// is itself pending), or "" when it may be dispatched. read is false when the
// roots could not be read; that is reported, and the request is kept.
func (s *Scheduler) researchRefusal(
	candidate selection.Candidate, fleet Fleet, taken map[string]struct{}, report *TickReport,
) (reason string, read bool) {
	goals, err := s.Beads.ResearchGoals()
	if err != nil {
		s.noteTracker("the Research roots", err, report)
		report.Errors = append(report.Errors,
			fmt.Sprintf("could not read the Research roots; every research request is kept: %v", err))
		return "", false
	}
	roots := make(map[string]struct{}, len(goals))
	for goal := range goals {
		roots[goal] = struct{}{}
	}
	if s.Config.DrainsMode() {
		// One fleet per repository: a running scheduler is the registered
		// fleet, and no domain label is needed to be eligible.
		return selection.ResearchVetoSingleFleet(candidate, s.Config.Selection, true, taken, nil, roots), true
	}
	return selection.ResearchVeto(candidate, s.Config.Selection, []string{fleet.Selects}, taken, nil, roots), true
}

// withdrawResearch journals research.withdrawn for request, which removes it,
// and reports it with reason.
func (s *Scheduler) withdrawResearch(request model.ResearchRequest, reason string, report *TickReport) error {
	if _, err := s.Store.Record(config.SchedulerRunID, events.ResearchWithdrawn, map[string]any{
		events.ResearchBeadKey:   request.Bead,
		events.ResearchDomainKey: request.Domain,
		events.ResearchReasonKey: reason,
	}, events.ActorScheduler); err != nil {
		return err
	}
	report.Add(ResearchWithdrawnKind, request.Bead, reason)
	return nil
}

// startResearch starts one admitted request through the ordinary start path
// and, only when it succeeded, journals research.dispatched and reports it.
// A failed start was already reported by start, and the request stays
// pending.
func (s *Scheduler) startResearch(
	candidate selection.Candidate, request model.ResearchRequest, p *placer, fleet Fleet, report *TickReport,
) (bool, error) {
	runID := runIDFor(candidate)
	ok, err := s.start(candidate, p, fleet.Owns, report)
	if err == nil && !ok {
		if entry, pending := s.unresolvedClaims[runID]; pending {
			r := request
			entry.request = &r
			s.unresolvedClaims[runID] = entry
		}
	}
	if err != nil || !ok {
		return false, err
	}
	if _, err := s.Store.Record(config.SchedulerRunID, events.ResearchDispatched, map[string]any{
		events.ResearchBeadKey:   request.Bead,
		events.ResearchRunKey:    runID,
		events.ResearchDomainKey: request.Domain,
	}, events.ActorScheduler); err != nil {
		return false, err
	}
	// The pane id is a label in the report and nothing reads it back, so a
	// run that cannot be re-read is reported with an unknown pane rather than
	// failing a tick whose spawn already succeeded.
	pane := unknownPane
	if run, err := s.Store.LoadRun(runID); err == nil && run.PaneID != nil {
		pane = *run.PaneID
	}
	report.Add(ResearchDispatchedKind, runID, fmt.Sprintf("pane %s (research)", pane))
	return true, nil
}

// researchDrainSetBy is the focus.set set_by of a drain enrollResearchEpic adds.
const researchDrainSetBy = "research"

// enrollResearchEpic adds the epic a published, dispatched Research run asked
// to have drained (its research.end signal: outcome=published, drain=yes, an
// epic id) to the drain list through drains.EnsureEpic, which serialises on
// the focus lock and never disturbs an existing drain.
//
// It is best-effort by design: it returns nothing, and every refusal or
// failure becomes a report.Errors warning naming the exact `lotan drain add`
// command for a person to run, so enrolment can neither fail the run's
// completion nor hold up its reap. A run without a published, drain=yes
// signal naming an epic (abandoned, drain=no, a legacy journal) is a silent
// no-op. The epic id comes from the pane's own report, so it is checked
// against the bead-id shape before it reaches `bd` or an error line.
func (s *Scheduler) enrollResearchEpic(run model.RunState, report *TickReport) {
	end := run.ResearchEnd
	if !run.IsResearch() || end == nil || end.Outcome != "published" || !end.Drain || end.Epic == "" {
		return
	}
	if !beads.ValidID(end.Epic) {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: skipped auto-drain: research.end named an epic id that is not a bead id (%q)",
			run.RunID, term.ScrubTerminalText(end.Epic)))
		return
	}
	note := "research"
	if end.Change != "" {
		note += ":" + end.Change
	}
	res, err := drains.EnsureEpic(s.Store, s.Beads, drains.EnsureEpicRequest{
		ID: end.Epic, Note: note, SetBy: researchDrainSetBy,
	})
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: could not auto-drain epic %s (%v); run `%s drain add %s` manually",
			run.RunID, end.Epic, err, config.Program, end.Epic))
		return
	}
	switch res.Outcome {
	case drains.EnsureAdded:
		report.Add(ResearchDrainAddedKind, run.RunID, fmt.Sprintf("added epic drain %s (%s)", res.Entry.ID, note))
	case drains.EnsureAlreadyDrained:
		report.Add(ResearchDrainSkippedKind, run.RunID,
			fmt.Sprintf("epic %s is already an active drain; existing drain kept", res.Entry.ID))
	case drains.EnsureBeneathActiveDrain:
		report.Add(ResearchDrainSkippedKind, run.RunID,
			fmt.Sprintf("epic %s is already covered by active parent drain %s", res.Record.ID, res.ConflictingID))
	case drains.EnsureContainsActiveDrain:
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: skipped auto-drain of %s (contains active drain %s); run `%s drain add %s` manually if needed",
			run.RunID, res.Record.ID, res.ConflictingID, config.Program, res.Record.ID))
	case drains.EnsureNoUnfinishedChildren:
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: skipped auto-drain of %s (no unfinished child beads); run `%s drain add %s` manually once it has some",
			run.RunID, res.Record.ID, config.Program, res.Record.ID))
	}
}

// activeRunBeads is the beads of every active run on the WHOLE board, every
// fleet's: a bead another fleet is already running has a run, whichever
// fleet's request names it.
func activeRunBeads(full model.Board) map[string]struct{} {
	taken := map[string]struct{}{}
	for _, run := range full.Runs {
		if run.Active() {
			taken[run.BeadID] = struct{}{}
		}
	}
	return taken
}

// fleetResearchRequests is the pending requests addressed to domain, in
// journal order. In drains mode there is one fleet, so every pending request
// is its own, whatever domain it was journaled with.
func (s *Scheduler) fleetResearchRequests(full model.Board, domain string) []model.ResearchRequest {
	var out []model.ResearchRequest
	for _, request := range full.ResearchRequests {
		if s.Config.DrainsMode() || request.Domain == domain {
			out = append(out, request)
		}
	}
	return out
}

// researchReviveSkipped is the revive-skipped detail for a lost research run
// that has already ended, whether its bead was closed on publish or released
// to open on abandon.
const researchReviveSkipped = "research ended — its worker exited and bd shows the goal bead handed back"

// researchEnded reports whether revive must leave a lost run alone because it
// is a research run that has already ended: its worker exited and `bd` no
// longer shows the goal bead in_progress, because the bead was closed on
// publish or released to open on abandon. revive runs before
// refreshCompletion, and a research run opens no pull request, so the Merged
// skip that keeps a finished build run out of revive never fires for one.
// Without this, a pane closed between the publish or abandon and the next
// tick would relaunch Research on a bead nobody holds. refreshCompletion ends
// the run and reap removes it in the same tick instead. A lost research run whose bead is still in_progress
// is revived like any run. A status that cannot be read skips the revive
// this tick, with the error reported, rather than relaunching on a guess.
func (s *Scheduler) researchEnded(run model.RunState, report *TickReport) bool {
	if !run.IsResearch() || !run.WorkerExited() {
		return false
	}
	status, err := s.Beads.StatusOf(run.BeadID)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: could not read the bead's status before reviving its research run (not revived): %v",
			run.RunID, err))
		return true
	}
	if strings.ToLower(strings.TrimSpace(status)) == beads.StatusInProgress {
		return false
	}
	report.Add("revive-skipped", run.RunID, researchReviveSkipped)
	return true
}
