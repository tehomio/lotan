// Filling in what a tick report says ABOUT the world after the phases have
// run, plus every pure summary and predicate helper the phases (in this
// package's sibling files) and the report itself are built from.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
)

// billingMode names the fleet's billing mode for the tick report: the API mode
// when u selects it and the subscription mode otherwise, so a zero Usage reads
// as subscription.
func billingMode(u config.Usage) string {
	if u.APIMode() {
		return config.UsageModeAPI
	}
	return config.UsageModeSubscription
}

// finaliseReport fills in everything the report says ABOUT the world after
// the phases: the foreign/unowned tallies, the summary lists, and the runs
// list sorted by runSort.
func (s *Scheduler) finaliseReport(report *TickReport, full, owned model.Board, owns string) {
	// `!run.OwnedBy(owns)` is redundant for a non-empty owns (an
	// unattributed run is owned by nobody) and deliberately zeroes both
	// counts for an empty one: an un-scoped fleet owns the whole board, so
	// it has no foreign runs and nothing is un-owned from where it stands.
	var foreign, unowned []model.RunState
	for _, run := range full.AllRuns() {
		switch {
		case run.Active() && run.Attributed() && !run.OwnedBy(owns):
			foreign = append(foreign, run)
		case run.Active() && !run.Attributed() && !run.OwnedBy(owns):
			unowned = append(unowned, run)
		}
	}
	report.Foreign = len(foreign)
	report.Unattributed = len(unowned)

	sortRuns(foreign)
	report.ForeignRuns = make([]map[string]any, 0, len(foreign))
	for _, run := range foreign {
		report.ForeignRuns = append(report.ForeignRuns, foreignRunSummary(run))
	}
	// report.UnattributedRuns is filled by the attribution phase and left
	// alone here — those are the runs it could NOT attribute, which is
	// exactly the set `unowned` re-derives at the end of the tick. The two
	// now live in different phases.

	report.Active = len(owned.SlotHolders())
	report.FreeSlots = max(0, s.Config.Zellij.MaxPanes-report.Active)

	pending := owned.PendingQuestions()
	report.Questions = make([]map[string]string, 0, len(pending))
	for _, pq := range pending {
		report.Questions = append(report.Questions, questionSummary(pq.RunID, pq.Question))
	}

	report.Blocked = summariesFor(owned.BlockedRuns(), blockedSummary)
	report.Exhausted = summariesFor(owned.ExhaustedRuns(), exhaustedSummary)
	report.HumanGated = HumanGatedParks(owned)
	report.CloseoutAlerts = CloseoutAlerts(full)
	report.Stalled = summariesFor(owned.StalledRuns(), stalledSummary)

	allRuns := owned.AllRuns()
	sortRuns(allRuns)
	report.Runs = summariesFor(allRuns, runSummary)

	report.OpenPullRequests = make([]map[string]any, 0)
	for _, run := range owned.Active() {
		if hasOpenPR(run) {
			report.OpenPullRequests = append(report.OpenPullRequests, openPRSummary(run.RunID, *run.PR))
		}
	}
}

// summariesFor maps summarize over runs, always returning a non-nil slice —
// the shared shape every list in finaliseReport is built with.
func summariesFor(runs []model.RunState, summarize func(model.RunState) map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		out = append(out, summarize(run))
	}
	return out
}

// runSort is the sort key finaliseReport orders both foreign and owned runs
// by: active runs first, then by run id.
func runSort(run model.RunState) (int, string) {
	if run.Active() {
		return 0, run.RunID
	}
	return 1, run.RunID
}

// sortRuns sorts runs in place by runSort, stably.
func sortRuns(runs []model.RunState) {
	sort.SliceStable(runs, func(i, j int) bool {
		iActive, iID := runSort(runs[i])
		jActive, jID := runSort(runs[j])
		if iActive != jActive {
			return iActive < jActive
		}
		return iID < jID
	})
}

// MarkersOf is the four attention markers cfg names, as one value.
//
// Module-level so that anything needing the set — a tick, or a hand-run
// command reading a pane's tab name — reaches for the same four keys
// instead of re-listing them. naming.Markers.Known is the "strip any of
// these" form.
func MarkersOf(cfg config.Config) naming.Markers {
	return naming.Markers{
		Exhausted:  cfg.Zellij.ExhaustedMarker,
		Blocked:    cfg.Zellij.BlockedMarker,
		NeedsInput: cfg.Zellij.NeedsInputMarker,
		Stalled:    cfg.Zellij.StalledMarker,
	}
}

// briefReason is why a pane was briefed, for the tick report's action line.
//
// The distinction is the actionable part: "the supervisor was updated" is
// routine and needs nothing from the reader, while "the instructions this
// pane was given were edited" is a thing somebody did to a run that is
// already in flight, and is worth their attention.
func briefReason(sourceStale, promptStale bool, paneID *string) string {
	facts := make([]string, 0, 2)
	if sourceStale {
		facts = append(facts, "predates this scheduler")
	}
	if promptStale {
		facts = append(facts, "its instructions were edited since it started")
	}
	pane := "-"
	if paneID != nil && *paneID != "" {
		pane = *paneID
	}
	return fmt.Sprintf("pane %s %s", pane, strings.Join(facts, " and "))
}

// prPayload is the data payload the pull-request-watching phase journals
// against run.pr_state.
//
// foreign_commits and changes_requested are always present, as integers;
// first_head_sha, first_push_ci and merge_sha only when non-empty, so a journal
// line never claims a proof the poll did not make.
func prPayload(pr model.PullRequest) map[string]any {
	payload := map[string]any{
		"number":                             pr.Number,
		"url":                                pr.URL,
		"state":                              string(pr.State),
		"ci":                                 string(pr.CI),
		"head_sha":                           pr.HeadSHA,
		"review_decision":                    pr.ReviewDecision,
		"is_draft":                           pr.IsDraft,
		events.RunPRStateForeignCommitsKey:   pr.ForeignCommits,
		events.RunPRStateChangesRequestedKey: pr.ChangesRequested,
	}
	if pr.FirstHeadSHA != "" {
		payload[events.RunPRStateFirstHeadSHAKey] = pr.FirstHeadSHA
	}
	if pr.FirstPushCI != "" {
		payload[events.RunPRStateFirstPushCIKey] = string(pr.FirstPushCI)
	}
	if pr.MergeSHA != "" {
		payload[events.RunPRStateMergeSHAKey] = pr.MergeSHA
	}
	return payload
}

// questionSummary is one question, as the tick report and `status` both
// show it.
func questionSummary(runID string, question model.Question) map[string]string {
	return map[string]string{
		"run":         runID,
		"question_id": question.ID,
		"question":    question.Text,
		"asked_by":    question.Actor,
		"options":     strings.Join(question.Options, ", "),
	}
}

// hasOpenPR reports a pull request the scheduler is watching — open, and
// actually numbered.
func hasOpenPR(run model.RunState) bool {
	return run.PR != nil && run.PR.State == model.PrOpen && run.PR.Number != 0
}

// openPRSummary is one open pull request, for TickReport.OpenPullRequests.
func openPRSummary(runID string, pr model.PullRequest) map[string]any {
	return map[string]any{
		"run":                runID,
		"number":             pr.Number,
		"url":                pr.URL,
		"ci":                 string(pr.CI),
		"waiting_on_a_human": pr.AwaitingHuman(),
	}
}

// BlockedByPhrase renders what is blocking a run: the beads it names, or
// that it names none.
//
// Half the blocks this scheduler records name no bead at all, and some
// cannot: an agent's `blocked --reason` with no `--by`, and the scheduler's
// own refusal to work an unblockable run, which names none BECAUSE `bd` is
// what failed. Rendering those as "blocked by (unnamed)" describes them as
// waiting on a blocker whose id nobody wrote down — a bead that will
// presumably close on its own — when the truth is the opposite: there is no
// blocker to wait for, and nothing resolves it but a person.
//
// One function so the tick report and `status` cannot drift apart on it.
func BlockedByPhrase(blockedBy []string) string {
	named := strings.Join(blockedBy, ", ")
	if named == "" {
		return NoNamedBlocker
	}
	return "blocked by " + named
}

// blockedSummary is one blocked run, as the tick report and `status` both
// show it.
func blockedSummary(run model.RunState) map[string]any {
	return map[string]any{
		"run":        run.RunID,
		"bead":       run.BeadID,
		"blocked_by": append([]string{}, run.BlockedBy...),
		"reason":     run.BlockedReason,
		"source":     run.BlockedSource,
		"since":      run.BlockedAt,
		"title":      run.Title,
	}
}

// exhaustedSummary is one run that gave up, as the tick report and `status`
// both show it.
func exhaustedSummary(run model.RunState) map[string]any {
	return map[string]any{
		"run":    run.RunID,
		"bead":   run.BeadID,
		"reason": run.ExhaustedReason,
		"node":   run.ExhaustedNode,
		"source": run.ExhaustedSource,
		"since":  run.ExhaustedAt,
		"title":  run.Title,
	}
}

// StallSupersededBy is why this run must not be judged by its screen — ""
// when it may be.
//
// Every one of these is a run that is quiescent BY DESIGN, and each carries
// a reason a person can act on where a stall carries none. Marking them too
// would put the marker on runs whose silence is already explained, which is
// how a marker stops being read.
//
// Clause order is OBSERVABLE — the first clause that matches decides the
// reason, as in an if/elif chain — so the order is pinned here: a run that
// matches several clauses is always reported under the first one.
func StallSupersededBy(run model.RunState) string {
	switch {
	case run.PaneID == nil || *run.PaneID == "" || run.Lost:
		return "its pane is gone"
	case !run.WorkerStarted:
		// The stall check's own evidence demand: nothing has proved an
		// agent is in there at all.
		return "no worker has reported starting in it"
	case run.BeadClosed:
		return "its bead is closed"
	case run.Exhausted:
		return "it reported itself exhausted"
	case run.Blocked:
		return "it is blocked"
	case run.NeedsInput():
		return "it is waiting on an answer"
	default:
		return ""
	}
}

// blockQuestionID is the stable id of "this bead died N times and I blocked
// it".
//
// Deterministic in the fact it describes, so raising it twice folds onto
// one Question rather than accumulating a permanent duplicate per tick on a
// journal that is never archived.
func blockQuestionID(beadID string, attempt int) string {
	return fmt.Sprintf("dead-worker:%s:%d", beadID, attempt)
}

// DeadWorkerExempt is why this run must not be judged dead — "" when it may
// be.
//
// Each entry names a policy the release would silently overturn, and the
// revive phase already honours every one of them — a run this phase hands
// back is one revive would have refused to respawn:
//
//   - a closed bead is reap's business rather than this phase's;
//   - an exhausted or blocked run keeps its claim and its worktree on
//     purpose, so a person can read the evidence;
//   - a MERGED run has landed its work. It is the odd one out, and the only
//     entry where this phase's false-negative bias inverts: the others say
//     somebody explained the silence, this one says the work is provably
//     on main and only the bead close is missing. Handing the bead back
//     sends the next tick at finished work — worktrees.Ensure is keyed on
//     the bead id, so the retry adopts the same already-merged worktree —
//     and archives the journal naming the pull request that proves it.
//
// Note what is NOT here. A run with a pending question is NOT exempt: `ask`
// blocks the agent, so if the wrapper has exited nobody will ever answer
// into that pane and the question is as dead as the worker. That is the one
// place this list deliberately differs from StallSupersededBy, where the
// agent is by definition still alive to receive an answer.
//
// Clause order is OBSERVABLE — bead_closed before merged before exhausted
// before blocked — for the same reason StallSupersededBy's is: the first
// clause that matches decides the reason string.
func DeadWorkerExempt(run model.RunState) string {
	switch {
	case run.BeadClosed:
		return "its bead is closed"
	case run.Merged():
		return "its pull request is merged"
	case run.Exhausted:
		return "it reported itself exhausted"
	case run.Blocked:
		return "it is blocked"
	default:
		return ""
	}
}

// UsableGrace is the dead-worker grace to enforce, or nil when the phase is
// off.
//
// 0 is the documented off switch and a negative reads as the same thing;
// both are answered here, because the loader deliberately does not judge
// the sign of a grace.
//
// +Inf and NaN are answered here too, as defence in depth rather than as
// the first line: the config loader's own comparable-seconds guard refuses
// both at load, so they can no longer arrive from a file — but a
// Guardrails built in code never passes the loader. The cost of missing one
// is not symmetric: against NaN every comparison is false, so a bare
// `quiet < grace` would sail past the guard and release a run the instant
// its wrapper exited, which is the one outcome this phase must never
// produce by accident. +Inf errs the other way and simply never elapses.
func UsableGrace(configured float64) *float64 {
	if math.IsNaN(configured) || math.IsInf(configured, 0) || configured <= 0 {
		return nil
	}
	grace := configured
	return &grace
}

// stalledSummary is one stalled run, as the tick report and `status` both
// show it.
func stalledSummary(run model.RunState) map[string]any {
	return map[string]any{
		"run":    run.RunID,
		"bead":   run.BeadID,
		"pane":   paneOrEmpty(run.PaneID),
		"reason": run.StalledReason,
		"since":  run.StalledAt,
		"title":  run.Title,
	}
}

// foreignPaneSummary is one pane in OUR slaves tab that plainly belongs to
// another fleet's run.
func foreignPaneSummary(pane multiplexer.PaneInfo, run model.RunState) map[string]any {
	return map[string]any{
		"pane":   pane.PaneID,
		"title":  pane.Title,
		"run":    run.RunID,
		"bead":   run.BeadID,
		"domain": run.Domain,
	}
}

// foreignRunSummary is one run behind TickReport.Foreign — by id, with its
// recovery.
func foreignRunSummary(run model.RunState) map[string]any {
	return map[string]any{
		"run":      run.RunID,
		"bead":     run.BeadID,
		"domain":   run.Domain,
		"pane":     paneOrEmpty(run.PaneID),
		"title":    run.Title,
		"recovery": config.Program + " release --run " + run.RunID,
	}
}

// unattributedRunSummary is one unattributed run and the remedy that fits
// it.
//
// Two remedies, not one, and the distinction is load-bearing: a run whose
// pane is ALIVE in another fleet's tab has an agent working in it right
// now, and `release` would take its bead away mid-run. The only correct
// advice there is to leave it alone.
func unattributedRunSummary(run model.RunState, pane *multiplexer.PaneInfo, slavesTab string) map[string]any {
	if pane != nil {
		return map[string]any{
			"run":    run.RunID,
			"pane":   pane.PaneID,
			"tab":    pane.TabName,
			"remedy": RemedyLeaveAlone,
		}
	}
	return map[string]any{
		"run":    run.RunID,
		"pane":   "",
		"tab":    slavesTab,
		"remedy": RemedyAdoptOrRelease,
	}
}

// runSummary is one run, for TickReport.Runs.
func runSummary(run model.RunState) map[string]any {
	var pr int64
	if run.PR != nil {
		pr = run.PR.Number
	}
	return map[string]any{
		"run":         run.RunID,
		"stage":       run.Stage(),
		"lifecycle":   string(run.Lifecycle),
		"pane":        paneOrEmpty(run.PaneID),
		"branch":      run.Branch,
		"domain":      run.Domain,
		"pr":          pr,
		"needs_input": run.NeedsInput(),
		"blocked":     run.Blocked,
		"exhausted":   run.Exhausted,
		"stalled":     run.Stalled,
		"title":       run.Title,
	}
}

// paneOrEmpty is the pane id if there is one, "" otherwise.
func paneOrEmpty(paneID *string) string {
	if paneID != nil {
		return *paneID
	}
	return ""
}

// titleOf recovers the best-effort task text from an orphan pane's title.
func titleOf(paneTitle string) string {
	stripped := naming.StripLeadingMarker(paneTitle)
	_, after, found := strings.Cut(stripped, naming.Separator)
	if !found {
		return ""
	}
	first, _, _ := strings.Cut(after, naming.Separator)
	return strings.TrimSpace(first)
}

// HumanGatedParks is every active run on board with a pending human alert (RunState.HumanAlertPending), sorted by runSort; never nil. The tick report and `status --json` both build human_gated from it.
func HumanGatedParks(board model.Board) []HumanGatedPark {
	runs := []model.RunState{}
	for _, run := range board.Active() {
		if run.HumanAlertPending() {
			runs = append(runs, run)
		}
	}
	sortRuns(runs)
	out := make([]HumanGatedPark, 0, len(runs))
	for _, run := range runs {
		out = append(out, HumanGatedPark{
			RunID: run.RunID, BeadID: run.BeadID, Blockers: append([]string{}, run.HumanGate.Blockers...),
			Kind: run.HumanGate.Kind, Action: run.HumanGate.Action, ParkedAt: run.ParkedAt,
		})
	}
	return out
}

// HumanGatedSummary is one human_gated JSON entry: exactly run_id, bead_id, blockers (never null), kind, action, parked_at.
func HumanGatedSummary(p HumanGatedPark) map[string]any {
	return map[string]any{
		"run_id": p.RunID, "bead_id": p.BeadID, "blockers": append([]string{}, p.Blockers...),
		"kind": p.Kind, "action": p.Action, "parked_at": p.ParkedAt,
	}
}
