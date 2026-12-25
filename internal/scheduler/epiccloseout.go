// The epic closeout gate: before the scheduler closes a finished epic whose
// epic/<id> integration branch exists (or whose closeout is already in
// flight), the branch must have landed on the default branch through one
// integration pull request and the resolved lifecycle [release] mode must
// have confirmed the release. The scheduler never merges anything: it opens
// the integration pull request, watches it and the release workflows, and
// journals each stage change as epic.closeout_updated on its own run, so the
// supervisor (and the Hub) can see what the closeout is waiting for.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/refresh"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worker"
	"github.com/tehomio/lotan/internal/worktrees"
)

// EpicIntegrationKind is the action kind the close passes report while a
// finished epic is held open for its integration branch: subject = the epic
// id, detail = the pull request opened or still awaiting its merge.
const EpicIntegrationKind = closeout.IntegrationKind

// EpicCloseoutKind is the action kind the close passes report while a
// finished epic is held open in a release stage (or a failed closeout):
// subject = the epic id, detail = the stage and what it waits for.
const EpicCloseoutKind = closeout.CloseoutKind

// The epic.closeout_cleared reasons the scheduler writes.
const (
	closeoutClearedClosed         = closeout.ClearedClosed
	closeoutClearedOpenSpecActive = closeout.ClearedOpenSpecActive
	closeoutClearedNotFound       = closeout.ClearedNotFound
)

// closeFacts is what a passed closeout gate knows that epic.closed carries.
type closeFacts struct {
	prNumber    int
	prURL       string
	mergeSHA    string
	releaseMode string
	releaseTag  string
}

// holdForCloseout is the closeout gate every epic close passes through, in
// the drain and backlog passes alike. hold is true while rec must stay open;
// engaged is true when the gate went past its fast path (an epic/<id> branch
// or an active closeout exists), so the caller re-checks the OpenSpec guard
// fresh before closing. Only a journal write failure is returned. The gate
// itself is internal/closeout, shared with the Hub's server-side closeout;
// the Scheduler contributes the journal (schedulerSink) and its config.
func (s *Scheduler) holdForCloseout(
	rec beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport,
) (hold, engaged bool, err error) {
	if handled, accHold, accErr := s.checkStandaloneAcceptance(rec, full, out, report); handled {
		return accHold, true, accErr
	}
	g, herr := s.newGate(rec, full, out, report)
	if herr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: %v — held open this tick", rec.ID, herr))
		return true, true, nil
	}
	return g.Run()
}

func (s *Scheduler) newGate(rec beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport) (*closeout.Gate, error) {
	prev, active := full.EpicCloseouts[rec.ID]
	base := s.Config.Worktree.BaseRef
	head, err := worktrees.EpicBranchName(&s.Config, rec.ID)
	if err != nil {
		return nil, err
	}
	return &closeout.Gate{
		Rec: rec, Prev: prev, Active: active,
		Forge: s.Forge, Runner: s.Runner, Repo: s.Config.RepoRoot,
		Base: base, Remote: worktrees.RemoteOf(base), Head: head, DefaultBranch: refresh.BranchOf(base),
		Now:            s.Clock,
		ResolveRelease: func(labels []string) (lifecycleconfig.Release, error) { return s.resolveRelease(labels) },
		ProbeEnv: func() map[string]string {
			ambient := s.AmbientEnv
			if ambient == nil {
				ambient = os.Environ
			}
			return worker.ScrubEnv(ambient(), s.Config.Worker.EnvPolicy)
		},
		ReadyForReview: func() (reviewers, teams, labels []string) {
			ready := s.readyForReview(report)
			return readyStrings(ready, "reviewers"), readyStrings(ready, "teams"), readyStrings(ready, "labels")
		},
		Sink: &schedulerSink{s: s, epic: rec.ID, out: out, report: report},
	}, nil
}

// integratePreMerge is the first phase of a two-phase epic closeout: id is
// finished but for its post-merge beads (selection.PreMergeFinishedEpics), so
// its epic/<id> integration branch must land on base_ref before that work can
// run. The subtree is re-read fresh (preMergeState) and the closeout gate run
// exactly as for a close; once it passes (including its fast path with no
// epic/<id> on the remote) and the post-merge OpenSpec re-check finds nothing
// active:
//   - when blocking post-merge beads remain, the closeout moves to
//     model.CloseoutPostMerge carrying the gate's facts and id stays open;
//   - when only non-blocking post-merge-chore beads remain, those chores are
//     detached as discovered-from follow-ups with a merge-SHA handoff note and
//     id closes immediately with the integration facts.
//
// An epic already in CloseoutPostMerge, or already settled or gated this tick,
// is left alone. key is the drain epic holds are reported under ("" for the
// backlog pass). Only a journal write failure is returned.
func (s *Scheduler) integratePreMerge(
	id, key string, records map[string]beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport,
) error {
	if prev, active := full.EpicCloseouts[id]; active && prev.Stage == model.CloseoutPostMerge {
		return nil
	}
	if _, gated := out.gated[id]; gated || out.settled(id) {
		return nil
	}
	subtree, blockingCount, chores, ready := s.preMergeState(id, report)
	if !ready {
		out.deferred[id] = struct{}{}
		return nil
	}
	rec, listed := records[id]
	if !listed {
		rec = beads.Record{ID: id}
	}
	out.gated[id] = struct{}{}
	hold, engaged, err := s.holdForCloseout(rec, full, out, report)
	if err != nil {
		return err
	}
	if hold {
		out.deferred[id] = struct{}{}
		return nil
	}
	if engaged {
		checkKey := key
		if checkKey == "" {
			checkKey = id
		}
		if held, herr := s.recheckOpenSpec(rec, checkKey, full, out, report); herr != nil || held {
			return herr
		}
	}
	if blockingCount == 0 {
		return s.detachChoresAndClose(id, key, subtree, chores, full, out, report)
	}
	facts := out.facts[id]
	next := model.EpicCloseout{
		Epic: id, Stage: model.CloseoutPostMerge,
		PRNumber: facts.prNumber, PRURL: facts.prURL, MergeSHA: facts.mergeSHA,
		ReleaseMode: facts.releaseMode, ReleaseTag: facts.releaseTag,
		Detail: fmt.Sprintf("integration landed; %d post-merge bead(s) remaining", blockingCount),
	}
	if prev, active := full.EpicCloseouts[id]; active {
		next.Head = prev.Head
	}
	sink := &schedulerSink{s: s, epic: id, out: out, report: report}
	if err := sink.Upsert(next); err != nil {
		return err
	}
	out.integrated[id] = struct{}{}
	report.Add(EpicCloseoutKind, id, string(next.Stage)+": "+next.Detail)
	return nil
}

// closeAfterPostMerge closes an epic already in model.CloseoutPostMerge once
// all blocking post-merge children have closed and only non-blocking
// post-merge-chore children remain, detaching those chores first.
func (s *Scheduler) closeAfterPostMerge(
	id, key string, remaining []beads.Record, records map[string]beads.Record,
	hold selection.HoldFunc, full model.Board, out *epicCloseOutcome, report *TickReport,
) error {
	postPlan := selection.PostMergeFinishedEpics(id, remaining, records, hold)
	if !slices.Contains(postPlan.Close, id) {
		return nil
	}
	subtree, err := s.Beads.Subtree(id)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"epic %s: cannot re-read its subtree from bd before closing it (%v) — not closed this tick", id, err))
		out.deferred[id] = struct{}{}
		return nil
	}
	rec, listed := records[id]
	if !listed {
		rec = beads.Record{ID: id}
	}
	if !selection.PostMergeFinishedEpics(id, subtree, map[string]beads.Record{id: rec}, nil).RootFinished {
		out.deferred[id] = struct{}{}
		return nil
	}
	if len(selection.PostMergeBlockingSet(id, subtree)) > 0 {
		return nil
	}
	if prev, active := full.EpicCloseouts[id]; active {
		if _, has := out.facts[id]; !has {
			out.facts[id] = closeFacts{
				prNumber: prev.PRNumber, prURL: prev.PRURL, mergeSHA: prev.MergeSHA,
				releaseMode: prev.ReleaseMode, releaseTag: prev.ReleaseTag,
			}
		}
	}
	return s.detachChoresAndClose(id, key, subtree, selection.PostMergeChoreSet(id, subtree), full, out, report)
}

// detachChoresAndClose detaches every remaining post-merge-chore child of id
// (and closes any non-chore sub-epics left empty by detachment), then closes
// id with its integration facts.
func (s *Scheduler) detachChoresAndClose(
	id, key string, subtree []beads.Record, chores map[string]struct{},
	full model.Board, out *epicCloseOutcome, report *TickReport,
) error {
	if err := s.detachPostMergeChores(id, key, subtree, chores, full, out, report, map[string]struct{}{}); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: %v — not closed this tick", id, err))
		out.deferred[id] = struct{}{}
		return nil
	}
	if cerr := s.Beads.Close(id, epicClosedReason); cerr != nil {
		if exhaustedID := s.closeFailed(id, cerr, out, report); exhaustedID != "" && key != "" {
			out.exhausted[key] = fmt.Sprintf("closing epic %s failed %d consecutive times; labelled %s",
				exhaustedID, epicCloseMaxFailures, ParkLabel)
		}
		return nil
	}
	return s.closeSucceeded(id, key, full, out, report)
}

func (s *Scheduler) detachPostMergeChores(
	parentID, key string, subtree []beads.Record, chores map[string]struct{},
	full model.Board, out *epicCloseOutcome, report *TickReport, visited map[string]struct{},
) error {
	if _, seen := visited[parentID]; seen {
		return nil
	}
	visited[parentID] = struct{}{}
	children := beads.IndexChildren(subtree)
	facts := out.facts[parentID]
	branch := refresh.BranchOf(s.Config.Worktree.BaseRef)
	note := choreDetachNote(parentID, branch, facts.mergeSHA, facts.prNumber)
	for _, ch := range children[parentID] {
		if _, isChore := chores[ch.ID]; isChore {
			if err := s.Beads.DetachChildToDiscoveredFrom(ch.ID, parentID); err != nil {
				return fmt.Errorf("detaching post-merge-chore %s from %s: %w", ch.ID, parentID, err)
			}
			if nerr := s.Beads.Note(ch.ID, note); nerr != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("chore %s: noting detachment from %s: %v", ch.ID, parentID, nerr))
			}
			continue
		}
		if selection.IsEpic(selection.ParseBead(ch)) {
			if err := s.detachPostMergeChores(ch.ID, key, subtree, chores, full, out, report, visited); err != nil {
				return err
			}
			if cerr := s.Beads.Close(ch.ID, epicClosedReason); cerr != nil {
				return fmt.Errorf("closing sub-epic %s after chore detach: %w", ch.ID, cerr)
			}
			if err := s.closeSucceeded(ch.ID, key, full, out, report); err != nil {
				return err
			}
		}
	}
	return nil
}

func choreDetachNote(parentID, branch, mergeSHA string, prNumber int) string {
	parts := []string{fmt.Sprintf("detached from epic %s as post-merge-chore after integration", parentID)}
	if prNumber > 0 {
		parts = append(parts, fmt.Sprintf("PR #%d", prNumber))
	}
	if mergeSHA != "" {
		parts = append(parts, "merge_sha "+mergeSHA)
	}
	if branch != "" {
		parts = append(parts, "target "+branch)
	}
	return "[post-merge-chore] " + strings.Join(parts, "; ")
}

// preMergeState re-reads id's whole unfinished subtree fresh from bd
// (Beads.Subtree) and reports the fresh subtree, the count of remaining
// blocking post-merge non-epic beads, and the non-blocking post-merge chore
// set, ready when at least one post-merge bead remains and every unfinished
// non-epic in the subtree is in selection.PostMergeSet. A failed re-read is
// reported and answers not ready.
func (s *Scheduler) preMergeState(id string, report *TickReport) (subtree []beads.Record, blockingCount int, chores map[string]struct{}, ready bool) {
	subtree, err := s.Beads.Subtree(id)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"epic %s: cannot re-read its subtree from bd before integrating it (%v) — not integrated this tick", id, err))
		return nil, 0, nil, false
	}
	postMerge := selection.PostMergeSet(id, subtree)
	blocking := selection.PostMergeBlockingSet(id, subtree)
	chores = selection.PostMergeChoreSet(id, subtree)
	total := 0
	for _, rec := range subtree {
		if rec.ID == id || selection.IsEpic(selection.ParseBead(rec)) {
			continue
		}
		if _, pm := postMerge[rec.ID]; !pm {
			return nil, 0, nil, false
		}
		total++
		if _, b := blocking[rec.ID]; b {
			blockingCount++
		}
	}
	if blockingCount == 0 && len(blocking) > 0 {
		blockingCount = len(blocking)
	}
	return subtree, blockingCount, chores, total > 0 || len(blocking) > 0 || len(chores) > 0
}

// schedulerSink reports one epic's closeout gate to the tick report and the
// scheduler's journal.
type schedulerSink struct {
	s      *Scheduler
	epic   string
	out    *epicCloseOutcome
	report *TickReport
}

func (k *schedulerSink) Hold(kind, detail string) { k.report.Add(kind, k.epic, detail) }

func (k *schedulerSink) Error(msg string) { k.report.Errors = append(k.report.Errors, msg) }

func (k *schedulerSink) Passed(f closeout.Facts) {
	k.out.facts[k.epic] = closeFacts{
		prNumber: f.PRNumber, prURL: f.PRURL, mergeSHA: f.MergeSHA, releaseMode: f.ReleaseMode, releaseTag: f.ReleaseTag,
	}
}

// Upsert journals next as the epic's closeout.
func (k *schedulerSink) Upsert(next model.EpicCloseout) error {
	if _, err := k.s.Store.Record(config.SchedulerRunID, events.EpicCloseoutUpdated, closeout.Data(next), events.ActorScheduler); err != nil {
		return err
	}
	k.out.touch(k.epic)
	return nil
}

// Clear journals the end of the epic's closeout.
func (k *schedulerSink) Clear(reason string) error { return k.s.clearCloseout(k.epic, reason, k.out) }

// clearCloseout journals epic.closeout_cleared for epic.
func (s *Scheduler) clearCloseout(epic, reason string, out *epicCloseOutcome) error {
	data := map[string]any{"epic": epic, "reason": reason}
	if _, err := s.Store.Record(config.SchedulerRunID, events.EpicCloseoutCleared, data, events.ActorScheduler); err != nil {
		return err
	}
	out.touch(epic)
	return nil
}

// resolveRelease is the [release] policy for labels over the repository's
// lifecycle layers (config.LifecycleOptions): the core, the user layers and,
// and the checkout.
func (s *Scheduler) resolveRelease(labels []string) (lifecycleconfig.Release, error) {
	opts, err := config.LifecycleOptions(s.Config.RepoRoot)
	if err != nil {
		return lifecycleconfig.Release{}, err
	}
	opts.Labels = labels
	return lifecycleconfig.ResolveReleaseLayered(opts)
}

// closeoutAwareHold wraps the tick's OpenSpec guard for one close plan: an
// epic held only because its change is still active on base_ref is not held
// while its closeout is in flight (or, for root, while epic/<root> is ahead
// of base_ref), because the change is archived on the integration branch and
// lands with it. The gate holds such an epic behind its integration pull
// request instead, and re-checks the guard fresh after the merge.
func (s *Scheduler) closeoutAwareHold(full model.Board, root string, out *epicCloseOutcome, report *TickReport) selection.HoldFunc {
	return closeout.AwareHold(out.guard, root,
		func(id string) bool { _, active := full.EpicCloseouts[id]; return active },
		func(rec beads.Record) bool { return s.integrationAhead(rec, full, out, report) })
}

// integrationAhead reports whether epic/<rec.ID> is on the remote with
// commits ahead of base_ref. A question that cannot be answered answers
// false (the OpenSpec hold stands) and is reported.
func (s *Scheduler) integrationAhead(rec beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport) bool {
	g, err := s.newGate(rec, full, out, report)
	if err != nil {
		return false
	}
	return g.IntegrationAhead()
}

// recheckOpenSpec is the fresh, uncached OpenSpec guard read after a gate
// that engaged let rec through (the remote was fetched, so base_ref now
// holds the merge). When the change is still active the epic is held: its
// closeout is cleared (reason openspec-active) and it joins out.held and
// out.holds under key, never out.deferred, so it is not re-polled on GitHub.
func (s *Scheduler) recheckOpenSpec(rec beads.Record, key string, full model.Board, out *epicCloseOutcome, report *TickReport) (held bool, err error) {
	cause, held := s.openSpecHold(report)(rec)
	if !held {
		return false, nil
	}
	_, active := full.EpicCloseouts[rec.ID]
	if _, touched := out.touched[rec.ID]; active || touched {
		if err := s.clearCloseout(rec.ID, closeoutClearedOpenSpecActive, out); err != nil {
			return true, err
		}
	}
	out.heldOpen[rec.ID] = struct{}{}
	out.held[key] = append(out.held[key], rec.ID)
	out.holds[key] = append(out.holds[key], selection.Hold{Epic: rec.ID, Cause: cause})
	return true, nil
}

// sweepStaleCloseouts clears every closeout on full that this tick did not
// handle whose epic is no longer open: absent from the listing (unfinished)
// or in an unfocusable status. bd decides: a closeout is cleared only when
// `bd show` says the epic is closed or unfocusable, or that it does not
// exist; a transient read failure leaves it for the next tick.
func (s *Scheduler) sweepStaleCloseouts(full model.Board, unfinished []beads.Record, out *epicCloseOutcome, report *TickReport) error {
	listed := recordIndex(unfinished)
	for _, id := range slices.Sorted(maps.Keys(full.EpicCloseouts)) {
		if out.settled(id) || out.handled(id) {
			continue
		}
		if rec, ok := listed[id]; ok && !unfocusable(rec.Status) {
			continue
		}
		rec, err := s.Beads.Show(id)
		reason := ""
		switch {
		case errors.Is(err, beads.ErrNotFound):
			reason = closeoutClearedNotFound
		case err != nil:
			if !errors.Is(err, errs.ErrScheduler) {
				report.Errors = append(report.Errors, fmt.Sprintf("epic %s: cannot re-read it to end its closeout: %v", id, err))
			}
			continue
		case unfocusable(rec.Status):
			reason = strings.ToLower(strings.TrimSpace(rec.Status))
		default:
			continue
		}
		if err := s.clearCloseout(id, reason, out); err != nil {
			return err
		}
	}
	return nil
}

// unfocusable reports whether status is one of selection.UnfocusableStatuses.
func unfocusable(status string) bool {
	_, refused := selection.UnfocusableStatuses[strings.ToLower(strings.TrimSpace(status))]
	return refused
}

// EpicCloseoutAlert is one closeout waiting on a person whose current
// episode has not been alerted (model.EpicCloseout.CloseoutAlertPending).
type EpicCloseoutAlert struct {
	Epic      string
	Stage     model.CloseoutStage
	UpdatedAt string
	// Phrase is the fixed wording naming what the person is needed for.
	Phrase string
}

// The fixed phrases of a closeout alert. Never tracker or workflow text.
const (
	closeoutPhraseFailed              = "epic release failed"
	closeoutPhraseApproval            = "epic release PR awaiting approval"
	closeoutPhraseAcceptanceEscalated = "epic acceptance escalated"
)

// CloseoutAlerts is every closeout on board waiting on a person and not yet
// alerted, ordered by epic id.
func CloseoutAlerts(board model.Board) []EpicCloseoutAlert {
	out := []EpicCloseoutAlert{}
	for _, id := range slices.Sorted(maps.Keys(board.EpicCloseouts)) {
		c := board.EpicCloseouts[id]
		if !c.CloseoutAlertPending() {
			continue
		}
		var phrase string
		switch c.Stage {
		case model.CloseoutReleaseFailed:
			phrase = closeoutPhraseFailed
		case model.CloseoutAcceptanceEscalated:
			phrase = closeoutPhraseAcceptanceEscalated
		default:
			phrase = closeoutPhraseApproval
		}
		out = append(out, EpicCloseoutAlert{Epic: id, Stage: c.Stage, UpdatedAt: c.UpdatedAt, Phrase: phrase})
	}
	return out
}

// closeoutNotice is ONE scrubbed line batching the alerts whose closeout
// this tick wrote (touched); "" when none.
func closeoutNotice(alerts []EpicCloseoutAlert, touched map[string]struct{}) string {
	var parts []string
	for _, a := range alerts {
		if _, ok := touched[a.Epic]; ok {
			parts = append(parts, a.Epic+": "+a.Phrase)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	line := fmt.Sprintf("%s: %d epic closeout(s) need a person: %s", config.Program, len(parts), strings.Join(parts, "; "))
	return strings.Join(strings.Fields(term.ScrubName(line)), " ")
}

// closeoutPayload is a tick report focus entry's "closeout": the drain
// epic's closeout in flight.
func closeoutPayload(c model.EpicCloseout) map[string]any {
	payload := closeout.Data(c)
	delete(payload, "epic")
	for key, value := range map[string]string{
		"started_at": c.StartedAt, "updated_at": c.UpdatedAt, "alerted_at": c.AlertedAt,
	} {
		if value != "" {
			payload[key] = value
		}
	}
	return payload
}
