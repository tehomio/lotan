// The epic close engine: the scheduler closes the epics it finishes. A focus
// drain closes the finished epics beneath its epic (and the epic itself once
// nothing unfinished is left under it at any priority), and the backlog pass
// does the same for every epic this fleet admits. Epics close bottom-up, a
// failing close stops the plan so no ancestor is closed over a child that is
// still open, and an epic whose close fails three ticks in a row is parked
// with ParkLabel for a person. Plans come from the tick's one listing, so just
// before each close the epic's children are re-read fresh from bd and the
// close is deferred to a later tick when one is unfinished or the read fails.
// Each close journals epic.closed and reports an epic-closed tick action. A
// drain epic whose epic/<id> integration branch has not landed on the default
// branch is held open behind one integration pull request until it merges.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/refresh"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/worktrees"
)

// epicCloseMaxFailures is how many consecutive failed closes of one epic the
// engine tolerates before it labels that epic ParkLabel.
const epicCloseMaxFailures = 3

// epicClosedReason is passed as bd close --reason, as the epic.closed reason
// and as the epic-closed action detail.
const epicClosedReason = "nothing unfinished is left under it"

// epicCloseOutcome is what one tick's epic-close passes decided; drain
// resolution reads it.
type epicCloseOutcome struct {
	// closed is every epic closed this tick (drains and backlog).
	closed map[string]struct{}
	// failed is every epic whose close failed this tick.
	failed map[string]struct{}
	// deferred is every epic whose close the fresh re-read put off this
	// tick (an unfinished child appeared after the listing, or the re-read
	// failed), and every drain epic held open for its unmerged epic/<id>
	// integration branch; it is still open and is re-planned next tick.
	deferred map[string]struct{}
	// held is drain epic -> its plan's Held ids (plan order); the key is
	// absent when Held is empty.
	held map[string][]string
	// holds is drain epic -> its plan's Holds (plan order); the key is absent
	// when Holds is empty.
	holds map[string][]selection.Hold
	// exhausted is drain epic -> the focus.cleared reason after the third
	// consecutive failure in its plan.
	exhausted map[string]string
	// hold is the tick's OpenSpec change guard, shared by both passes so a
	// change is read at most once per tick; nil until a pass sets it.
	hold selection.HoldFunc
}

// newEpicCloseOutcome returns an outcome whose maps are all non-nil and empty
// and whose hold is nil.
func newEpicCloseOutcome() epicCloseOutcome {
	return epicCloseOutcome{
		closed:    map[string]struct{}{},
		failed:    map[string]struct{}{},
		deferred:  map[string]struct{}{},
		held:      map[string][]string{},
		holds:     map[string][]selection.Hold{},
		exhausted: map[string]string{},
	}
}

// recordIndex is id -> record over records; the first occurrence of an id
// wins and records with an empty id are skipped.
func recordIndex(records []beads.Record) map[string]beads.Record {
	index := make(map[string]beads.Record, len(records))
	for _, rec := range records {
		if rec.ID == "" {
			continue
		}
		if _, seen := index[rec.ID]; seen {
			continue
		}
		index[rec.ID] = rec
	}
	return index
}

// withoutIDs returns a new slice of records, in listing order, without the
// records whose ID is in drop. It never mutates records.
func withoutIDs(records []beads.Record, drop map[string]struct{}) []beads.Record {
	out := make([]beads.Record, 0, len(records))
	for _, rec := range records {
		if _, gone := drop[rec.ID]; gone {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// closePlan closes ids in order (a selection.EpicClosePlan's bottom-up Close
// list), recording each in out.
//
// An id already closed this tick is skipped. An id whose close already failed
// or was deferred this tick stops the plan, and so does a close that fails or
// is deferred now: an ancestor is never closed over a child still open.
//
// The plan was made from the tick's one listing, which can be stale by the
// time the close is issued (a migration may reopen a goal and only then
// reparent its capability epic under it). So each id's children are re-read
// fresh (Children) first; when one is unfinished, or the re-read fails, the
// close is deferred: recorded in out.deferred, not counted as a failure (it
// never parks), and re-planned next tick. Only a failed re-read is reported
// as an error.
//
// A failed close is never propagated; it is counted in s.epicCloseFailures
// and reported, and on the epicCloseMaxFailures-th consecutive failure the
// epic is labelled ParkLabel and its id returned as exhaustedID. A successful
// close resets the count, journals epic.closed on the scheduler's run (with
// focus_epic when focusEpic is non-empty) and reports an EpicClosedKind
// action. Only a journal write failure is returned as an error, as endFocus
// does.
func (s *Scheduler) closePlan(ids []string, focusEpic string, out *epicCloseOutcome, report *TickReport) (exhaustedID string, err error) {
	return s.closeDrainPlan(ids, focusEpic, "", out, report)
}

// closeDrainPlan is closePlan whose drain epic (focusEpic, non-empty) is
// titled focusTitle: before the drain epic itself is closed, its integration
// branch must have landed (holdForIntegration); while it has not, the close
// is deferred like a stale-listing deferral.
func (s *Scheduler) closeDrainPlan(
	ids []string, focusEpic, focusTitle string, out *epicCloseOutcome, report *TickReport,
) (exhaustedID string, err error) {
	if s.epicCloseFailures == nil {
		s.epicCloseFailures = map[string]int{}
	}
	for _, id := range ids {
		if _, done := out.closed[id]; done {
			continue
		}
		if out.stopped(id) {
			return "", nil
		}
		if !s.stillFinished(id, report) {
			out.deferred[id] = struct{}{}
			return "", nil
		}
		if focusEpic != "" && id == focusEpic && s.holdForIntegration(id, focusTitle, report) {
			out.deferred[id] = struct{}{}
			return "", nil
		}
		if cerr := s.Beads.Close(id, epicClosedReason); cerr != nil {
			return s.closeFailed(id, cerr, out, report), nil
		}
		if err := s.closeSucceeded(id, focusEpic, out, report); err != nil {
			return "", err
		}
	}
	return "", nil
}

// stopped reports whether id's close already failed or was deferred this
// tick, which stops any plan that reaches it.
func (o *epicCloseOutcome) stopped(id string) bool {
	if _, failed := o.failed[id]; failed {
		return true
	}
	_, deferred := o.deferred[id]
	return deferred
}

// settled reports whether id was closed, failed to close or was deferred
// this tick: the backlog pass plans no epic already settled.
func (o *epicCloseOutcome) settled(id string) bool {
	if _, closed := o.closed[id]; closed {
		return true
	}
	return o.stopped(id)
}

// closeFailed records a failed close of id (cerr) in out and
// s.epicCloseFailures and reports it. On the epicCloseMaxFailures-th
// consecutive failure it labels id ParkLabel (clearing the count when the
// label lands) and returns id as the exhausted id; otherwise it returns "".
func (s *Scheduler) closeFailed(id string, cerr error, out *epicCloseOutcome, report *TickReport) string {
	out.failed[id] = struct{}{}
	n := s.epicCloseFailures[id] + 1
	s.epicCloseFailures[id] = n
	report.Errors = append(report.Errors, fmt.Sprintf(
		"epic %s: bd close failed (%d/%d consecutive): %v", id, n, epicCloseMaxFailures, cerr))
	if n < epicCloseMaxFailures {
		return ""
	}
	if lerr := s.Beads.AddLabel(id, ParkLabel); lerr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"epic %s: cannot add %s after %d failed closes: %v", id, ParkLabel, n, lerr))
	} else {
		delete(s.epicCloseFailures, id)
	}
	return id
}

// closeSucceeded records a successful close of id: it resets id's failure
// count, marks it closed in out, journals epic.closed on the scheduler's run
// (with focus_epic when focusEpic is non-empty) and reports an
// EpicClosedKind action. Only a journal write failure is returned.
func (s *Scheduler) closeSucceeded(id, focusEpic string, out *epicCloseOutcome, report *TickReport) error {
	delete(s.epicCloseFailures, id)
	out.closed[id] = struct{}{}
	data := map[string]any{
		events.EpicClosedEpicKey:   id,
		events.EpicClosedReasonKey: epicClosedReason,
	}
	if focusEpic != "" {
		data[events.EpicClosedFocusEpicKey] = focusEpic
	}
	if _, err := s.Store.Record(config.SchedulerRunID, events.EpicClosed, data, events.ActorScheduler); err != nil {
		return err
	}
	report.Add(EpicClosedKind, id, epicClosedReason)
	return nil
}

// stillFinished re-reads id's children fresh from bd and reports whether
// none is unfinished, so closing id is still right. A failed re-read is
// reported and answers false: not closing is the safe answer, and the next
// tick tries again.
func (s *Scheduler) stillFinished(id string, report *TickReport) bool {
	children, err := s.Beads.Children(id)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"epic %s: cannot re-read its children from bd before closing it (%v) — not closed this tick", id, err))
		return false
	}
	return len(children) == 0
}

// closeDrainEpics is the drain pass: for each drain in full.Focuses, in
// journal order, it closes the finished epics of that drain's subtree,
// bottom-up, the drain epic last once nothing unfinished is left under it.
//
// The same rule serves whole-subtree and ceiling drains: the plan holds the
// root only when nothing unfinished at ANY priority lies beneath it, so a
// ceiling drain never closes its epic while above-ceiling work remains.
//
// A listing failure closes nothing and returns no error: drain resolution
// reports listing failures, and closing nothing is the safe answer. A drain
// epic absent from the listing, or in an unfocusable status, is skipped.
func (s *Scheduler) closeDrainEpics(full model.Board, listing *beads.Listing, report *TickReport) (epicCloseOutcome, error) {
	out := newEpicCloseOutcome()
	out.hold = s.openSpecHold(report)
	unfinished, lerr := listing.Get()
	if lerr != nil {
		return out, nil
	}
	for _, drain := range full.Focuses {
		if drain.Bead {
			continue
		}
		remaining := withoutIDs(unfinished, out.closed)
		root, found := firstRecord(remaining, drain.Epic)
		if !found {
			continue
		}
		if _, refused := selection.UnfocusableStatuses[strings.ToLower(strings.TrimSpace(root.Status))]; refused {
			continue
		}
		plan := selection.FinishedEpics(drain.Epic, remaining, recordIndex(remaining), out.hold)
		if len(plan.Held) > 0 {
			out.held[drain.Epic] = plan.Held
		}
		if len(plan.Holds) > 0 {
			out.holds[drain.Epic] = plan.Holds
		}
		exhaustedID, err := s.closeDrainPlan(plan.Close, drain.Epic, root.Title, &out, report)
		if err != nil {
			return out, err
		}
		if exhaustedID != "" {
			out.exhausted[drain.Epic] = fmt.Sprintf("closing epic %s failed %d consecutive times; labelled %s",
				exhaustedID, epicCloseMaxFailures, ParkLabel)
		}
	}
	return out, nil
}

// closeBacklogEpics is the backlog pass: it closes the finished epics this
// fleet admits (selection.EpicAdmitsChildren) outside every drain's subtree,
// bottom-up, with no focus_epic on the journal entry.
//
// A drain owns its whole subtree, so no drain epic and nothing beneath one is
// closed by this pass; closeDrainEpics closes them. An admitted epic above a
// drain does not walk through it either: its plan holds every drain-owned
// epic, so it closes nothing in the drain and is itself held (never closed
// over the drain) while the drain is on full's board. This matters when the
// drain pass skipped a drain whose epic is in an unfocusable status such as
// blocked: drain resolution ends that drain this tick, and from the next tick
// its epic is ordinary backlog beneath the admitted epic. A drain epic the
// drain pass already closed is no longer in the listing and holds nothing. A listing failure closes nothing; it is
// reported only when there are no drains, because drain resolution already
// reports it otherwise. An epic whose third consecutive close failure parked
// it is refused by the admission check on later ticks, so its exhausted id is
// not carried here.
func (s *Scheduler) closeBacklogEpics(full model.Board, fleet Fleet, listing *beads.Listing, out *epicCloseOutcome, report *TickReport) error {
	if out.hold == nil {
		out.hold = s.openSpecHold(report)
	}
	unfinished, lerr := listing.Get()
	if lerr != nil {
		if len(full.Focuses) == 0 {
			report.Errors = append(report.Errors, fmt.Sprintf(
				"epic close: cannot list unfinished beads from bd (%v) — no epic closed this tick", lerr))
		}
		return nil
	}
	remaining := withoutIDs(unfinished, out.closed)
	drained := drainedIDs(full, remaining)
	hold := backlogHold(drained, out.hold)
	index := recordIndex(remaining)
	for _, rec := range remaining {
		if _, skip := drained[rec.ID]; skip || out.settled(rec.ID) {
			continue
		}
		if !selection.EpicAdmitsChildren(selection.ParseBead(rec), s.Config.Selection, fleet.Selects) {
			continue
		}
		plan := selection.FinishedEpics(rec.ID, remaining, index, hold)
		if _, err := s.closePlan(plan.Close, "", out, report); err != nil {
			return err
		}
	}
	return nil
}

// drainHoldCause is the backlog plan's hold cause for a drain-owned epic.
const drainHoldCause = "owned by an active drain"

// backlogHold is the backlog pass's HoldFunc: it holds every drain-owned
// epic in drained, and defers every other epic to guard (the tick's shared
// OpenSpec change guard; nil holds nothing more). Holding the drain-owned
// epics, rather than dropping them from the plan's tree, keeps an admitted
// ancestor held instead of finished over an open drain.
func backlogHold(drained map[string]struct{}, guard selection.HoldFunc) selection.HoldFunc {
	return func(rec beads.Record) (string, bool) {
		if _, owned := drained[rec.ID]; owned {
			return drainHoldCause, true
		}
		if guard == nil {
			return "", false
		}
		return guard(rec)
	}
}

// drainedIDs is every drain epic in full.Focuses plus every id beneath one
// in remaining: the beads a drain owns, which the backlog pass never closes.
func drainedIDs(full model.Board, remaining []beads.Record) map[string]struct{} {
	drained := map[string]struct{}{}
	children := beads.IndexChildren(remaining)
	for _, drain := range full.Focuses {
		drained[drain.Epic] = struct{}{}
		for _, rec := range children.Subtree(drain.Epic) {
			drained[rec.ID] = struct{}{}
		}
	}
	return drained
}

// firstRecord returns the first record in records whose ID is id.
func firstRecord(records []beads.Record, id string) (beads.Record, bool) {
	for _, rec := range records {
		if rec.ID == id {
			return rec, true
		}
	}
	return beads.Record{}, false
}

// EpicIntegrationKind is the action kind the drain pass reports while a
// finished drain epic is held open for its integration branch: subject = the
// epic id, detail = the pull request opened or still awaiting its merge.
const EpicIntegrationKind = "epic-integration"

// holdForIntegration reports whether the finished drain epic id must stay open
// because its integration branch epic/<id> has not landed on the default
// branch ([worktree] base_ref's branch).
//
// No epic/<id> on the remote (never created, or deleted by its merge) holds
// nothing, and neither does a merged pull request for it. An open pull request
// holds. Otherwise the branch is fetched and, when it is ahead of base_ref, a
// `feat(<slug>): <title>` pull request into the default branch is opened and
// holds, carrying the lifecycle's ready_for_review reviewers, teams and labels
// (a refused assignment is reported; the pull request stands). A branch with
// nothing ahead holds nothing. Any step that cannot be
// answered (fetch, count, create, no forge) is reported and holds:
// closing over unmerged work is the one wrong answer.
func (s *Scheduler) holdForIntegration(id, title string, report *TickReport) bool {
	base := s.Config.Worktree.BaseRef
	remote := worktrees.RemoteOf(base)
	head, err := worktrees.EpicBranchName(&s.Config, id)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: %v — held open this tick", id, err))
		return true
	}
	defaultBranch := refresh.BranchOf(base)
	repo := s.Config.RepoRoot
	hold := func(detail string) bool {
		report.Add(EpicIntegrationKind, id, detail)
		return true
	}
	fail := func(format string, args ...any) bool {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: "+format+" — held open this tick", append([]any{id}, args...)...))
		return true
	}
	exists, err := s.remoteBranchExists(remote, head)
	if err != nil {
		return fail("cannot ask %s whether %s exists: %v", remote, head, err)
	}
	if !exists {
		return false
	}
	if s.Forge == nil {
		return fail("%s exists but no forge can tell whether it merged", head)
	}
	if pr := s.Forge.PullRequestForBranch(head); pr != nil {
		if pr.Merged() {
			return false
		}
		if pr.State == model.PrOpen {
			return hold(integrationPRDetail(pr.Number, head, defaultBranch) + " is not yet merged")
		}
	}
	if _, err := s.Runner.Run([]string{worktrees.GitBin, "-C", repo, "fetch", remote, "--quiet"}, process.Options{}); err != nil {
		return fail("cannot fetch %s to compare %s with %s: %v", remote, head, base, err)
	}
	result, err := s.Runner.Run([]string{
		worktrees.GitBin, "-C", repo, "rev-list", "--count", base + ".." + remote + "/" + head,
	}, process.Options{})
	if err != nil {
		return fail("cannot count %s's commits ahead of %s: %v", head, base, err)
	}
	ahead, perr := strconv.Atoi(strings.TrimSpace(result.Stdout))
	if perr != nil {
		return fail("cannot count %s's commits ahead of %s: unreadable count %q", head, base, result.Stdout)
	}
	if ahead == 0 {
		return false
	}
	if title == "" {
		title = id
	}
	prTitle := fmt.Sprintf("feat(%s): %s", worktrees.Slugify(id), title)
	body := fmt.Sprintf("Integration pull request for epic %s: lands %s (%d commit(s) ahead) on %s.\n\n"+
		"The scheduler holds %s open until this pull request is merged.", id, head, ahead, defaultBranch, id)
	ready := s.readyForReview(report)
	pr, err := s.Forge.CreatePullRequest(forge.CreatePROptions{
		Head: head, Base: defaultBranch, Title: prTitle, Body: body,
		Reviewers: readyStrings(ready, "reviewers"), Teams: readyStrings(ready, "teams"), Labels: readyStrings(ready, "labels"),
	})
	var metadataErr *forge.MetadataError
	if errors.As(err, &metadataErr) && pr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: %v", id, err))
	} else if err != nil {
		return fail("cannot open the integration pull request %s -> %s: %v", head, defaultBranch, err)
	}
	return hold("opened " + integrationPRDetail(pr.Number, head, defaultBranch) + "; held open until it is merged")
}

// integrationPRDetail names an epic integration pull request.
func integrationPRDetail(number int64, head, base string) string {
	return fmt.Sprintf("epic integration PR #%d (%s -> %s)", number, head, base)
}

// remoteBranchExists reports whether branch exists on remote, asking the
// remote itself: a local tracking ref can outlive a branch its merge deleted.
// `git ls-remote --exit-code` exits 2 when nothing matches; any other failure
// is an error, never "absent".
func (s *Scheduler) remoteBranchExists(remote, branch string) (bool, error) {
	argv := []string{worktrees.GitBin, "-C", s.Config.RepoRoot, "ls-remote", "--exit-code", "--heads", remote, "refs/heads/" + branch}
	result, err := s.Runner.Run(argv, process.Options{NoCheck: true})
	if err != nil {
		return false, err
	}
	if result.ReturnCode == lsRemoteNoMatch {
		return false, nil
	}
	if !result.OK() {
		return false, &process.CommandFailed{Result: result}
	}
	return strings.TrimSpace(result.Stdout) != "", nil
}

// lsRemoteNoMatch is `git ls-remote --exit-code`'s status for no matching ref.
const lsRemoteNoMatch = 2
