// The epic close engine: the scheduler closes the epics it finishes. A focus
// drain closes the finished epics beneath its epic (and the epic itself once
// nothing unfinished is left under it at any priority), and the backlog pass
// does the same for every epic this fleet admits. Epics close bottom-up, a
// failing close stops the plan so no ancestor is closed over a child that is
// still open, and an epic whose close fails three ticks in a row is parked
// with ParkLabel for a person. Plans come from the tick's one listing, so just
// before each close the epic's children are re-read fresh from bd and the
// close is deferred to a later tick when one is unfinished or the read fails.
// Each close journals epic.closed and reports an epic-closed tick action.
// Every close, drain or backlog, first passes the closeout gate
// (holdForCloseout, epiccloseout.go): an epic whose epic/<id> integration
// branch has not landed on the default branch, or whose release is not yet
// confirmed, is held open behind its integration pull request.
// Closeout is two-phase when an epic's only unfinished work is post-merge
// (selection.PostMergeSet): the epic is integrated first (integratePreMerge,
// epiccloseout.go), its closeout moving to model.CloseoutPostMerge with the
// epic kept open, and closed through the same gate once that work finishes.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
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
	// guard is the tick's OpenSpec change guard, shared by both passes so a
	// change is read at most once per tick; nil until a pass sets it.
	guard openSpecGuardFunc
	// heldOpen is every epic the closeout gate let through but the fresh
	// post-merge OpenSpec re-check held (recheckOpenSpec): not closed, not
	// deferred, and it stops any plan that reaches it.
	heldOpen map[string]struct{}
	// gated is every epic the closeout gate was asked about this tick.
	gated map[string]struct{}
	// touched is every epic whose closeout this tick journaled
	// (epic.closeout_updated or epic.closeout_cleared).
	touched map[string]struct{}
	// facts is what a passed closeout gate hands epic.closed, by epic.
	facts map[string]closeFacts
	// integrated is every epic whose closeout this tick moved to
	// model.CloseoutPostMerge (integratePreMerge): its integration landed,
	// so its drain unlocks its post-merge work this tick.
	integrated map[string]struct{}
}

// touch marks epic's closeout written this tick.
func (o *epicCloseOutcome) touch(epic string) { o.touched[epic] = struct{}{} }

// closeoutChanged reports whether this tick journaled any closeout change,
// so the tick re-reads its board before reporting on it.
func (o *epicCloseOutcome) closeoutChanged() bool { return len(o.touched) > 0 }

// handled reports whether the closeout gate saw id this tick.
func (o *epicCloseOutcome) handled(id string) bool {
	_, gated := o.gated[id]
	_, touched := o.touched[id]
	return gated || touched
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
		heldOpen:  map[string]struct{}{},
		gated:     map[string]struct{}{},
		touched:   map[string]struct{}{},
		facts:     map[string]closeFacts{},

		integrated: map[string]struct{}{},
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
	return s.closeGatedPlan(ids, focusEpic, nil, model.Board{}, out, report)
}

// closeGatedPlan is closePlan with every id's listing record in records (an
// id absent from it is gated as a bare record) and full the tick's board:
// before each id is closed it must pass the closeout gate (holdForCloseout).
// A held id is deferred like a stale-listing deferral. When the gate engaged
// (an integration branch or closeout existed), the OpenSpec guard is read
// again, fresh, and an id whose change is still active is held open
// (recheckOpenSpec) instead of closed; either stops the plan.
func (s *Scheduler) closeGatedPlan(
	ids []string, focusEpic string, records map[string]beads.Record, full model.Board,
	out *epicCloseOutcome, report *TickReport,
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
		rec, listed := records[id]
		if !listed {
			rec = beads.Record{ID: id}
		}
		out.gated[id] = struct{}{}
		hold, engaged, gerr := s.holdForCloseout(rec, full, out, report)
		if gerr != nil {
			return "", gerr
		}
		if hold {
			out.deferred[id] = struct{}{}
			return "", nil
		}
		if engaged {
			key := focusEpic
			if key == "" {
				key = id
			}
			held, herr := s.recheckOpenSpec(rec, key, full, out, report)
			if herr != nil || held {
				return "", herr
			}
		}
		if cerr := s.Beads.Close(id, epicClosedReason); cerr != nil {
			return s.closeFailed(id, cerr, out, report), nil
		}
		if err := s.closeSucceeded(id, focusEpic, full, out, report); err != nil {
			return "", err
		}
	}
	return "", nil
}

// stopped reports whether id's close already failed, was deferred or was
// held open by the post-merge OpenSpec re-check this tick, which stops any
// plan that reaches it.
func (o *epicCloseOutcome) stopped(id string) bool {
	if _, failed := o.failed[id]; failed {
		return true
	}
	if _, held := o.heldOpen[id]; held {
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
// count, marks it closed in out, ends id's closeout on full when one is in
// flight (epic.closeout_cleared, reason closed), journals epic.closed on the
// scheduler's run (with focus_epic when focusEpic is non-empty, and the
// integration pull request, merge commit and release tag a passed closeout
// gate knew) and reports an EpicClosedKind action. Only a journal write
// failure is returned.
func (s *Scheduler) closeSucceeded(id, focusEpic string, full model.Board, out *epicCloseOutcome, report *TickReport) error {
	delete(s.epicCloseFailures, id)
	out.closed[id] = struct{}{}
	if _, active := full.EpicCloseouts[id]; active {
		if err := s.clearCloseout(id, closeoutClearedClosed, out); err != nil {
			return err
		}
	}
	data := map[string]any{
		events.EpicClosedEpicKey:   id,
		events.EpicClosedReasonKey: epicClosedReason,
	}
	if focusEpic != "" {
		data[events.EpicClosedFocusEpicKey] = focusEpic
	}
	if facts, ok := out.facts[id]; ok {
		if facts.prNumber > 0 {
			data["pr_number"] = facts.prNumber
		}
		if facts.mergeSHA != "" {
			data["merge_sha"] = facts.mergeSHA
		}
		if facts.releaseTag != "" {
			data["release_tag"] = facts.releaseTag
		}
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
//
// Every close passes the closeout gate (closeGatedPlan). A drain epic held
// only because its OpenSpec change is still active on base_ref is planned
// anyway while its closeout is in flight or epic/<id> is ahead of base_ref
// (closeoutAwareHold): the change is archived on the integration branch, so
// holding the drain epic there would deadlock its integration pull request.
// Last, closeouts this tick did not handle whose epic bd confirms is gone
// are cleared (sweepStaleCloseouts).
func (s *Scheduler) closeDrainEpics(full model.Board, listing *beads.Listing, report *TickReport) (epicCloseOutcome, error) {
	out := newEpicCloseOutcome()
	out.guard = s.openSpecGuard(report)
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
		index := recordIndex(remaining)
		hold := s.closeoutAwareHold(full, drain.Epic, &out, report)
		plan := selection.FinishedEpics(drain.Epic, remaining, index, hold)
		if len(plan.Held) > 0 {
			out.held[drain.Epic] = plan.Held
		}
		if len(plan.Holds) > 0 {
			out.holds[drain.Epic] = plan.Holds
		}
		exhaustedID, err := s.closeGatedPlan(plan.Close, drain.Epic, index, full, &out, report)
		if err != nil {
			return out, err
		}
		if exhaustedID != "" {
			out.exhausted[drain.Epic] = fmt.Sprintf("closing epic %s failed %d consecutive times; labelled %s",
				exhaustedID, epicCloseMaxFailures, ParkLabel)
			continue
		}
		if prev, active := full.EpicCloseouts[drain.Epic]; active && prev.Stage == model.CloseoutPostMerge && !out.settled(drain.Epic) {
			if err := s.closeAfterPostMerge(drain.Epic, drain.Epic, withoutIDs(unfinished, out.closed), index, hold, full, &out, report); err != nil {
				return out, err
			}
			continue
		}
		if !integrationReady(drain.Epic, plan, remaining, index, hold, &out) {
			continue
		}
		if err := s.integratePreMerge(drain.Epic, drain.Epic, index, full, &out, report); err != nil {
			return out, err
		}
	}
	return out, s.sweepStaleCloseouts(full, withoutIDs(unfinished, out.closed), &out, report)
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
// drain pass already closed is no longer in the listing and holds nothing.
// Every close passes the same closeout gate as a drain's, so removing a drain
// mid-closeout never closes its epic over unmerged or unreleased work. A
// listing failure closes nothing; it is
// reported only when there are no drains, because drain resolution already
// reports it otherwise. An epic whose third consecutive close failure parked
// it is refused by the admission check on later ticks, so its exhausted id is
// not carried here.
func (s *Scheduler) closeBacklogEpics(full model.Board, fleet Fleet, listing *beads.Listing, out *epicCloseOutcome, report *TickReport) error {
	if out.guard == nil {
		out.guard = s.openSpecGuard(report)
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
	hold := backlogHold(drained, s.closeoutAwareHold(full, "", out, report))
	index := recordIndex(remaining)
	for _, rec := range remaining {
		if _, skip := drained[rec.ID]; skip || out.settled(rec.ID) {
			continue
		}
		if !selection.EpicAdmitsChildren(selection.ParseBead(rec), s.Config.Selection, fleet.Selects) {
			continue
		}
		plan := selection.FinishedEpics(rec.ID, remaining, index, hold)
		if _, err := s.closeGatedPlan(plan.Close, "", index, full, out, report); err != nil {
			return err
		}
		if prev, active := full.EpicCloseouts[rec.ID]; active && prev.Stage == model.CloseoutPostMerge && !out.settled(rec.ID) {
			if err := s.closeAfterPostMerge(rec.ID, "", withoutIDs(unfinished, out.closed), index, hold, full, out, report); err != nil {
				return err
			}
			continue
		}
		if !integrationReady(rec.ID, plan, remaining, index, hold, out) || !s.backlogIntegrates(rec, full, out, report) {
			continue
		}
		if err := s.integratePreMerge(rec.ID, "", index, full, out, report); err != nil {
			return err
		}
	}
	return nil
}

// integrationReady reports whether root is ready for the first phase of a
// two-phase closeout (integratePreMerge): root is not finished (plan, the
// tick's FinishedEpics plan for root, does not close it) but would be with
// its post-merge beads counted finished (selection.PreMergeFinishedEpics),
// and every epic plan closes did close this tick, so no integration lands
// over a sub-epic still open.
func integrationReady(
	root string, plan selection.EpicClosePlan, remaining []beads.Record, index map[string]beads.Record,
	hold selection.HoldFunc, out *epicCloseOutcome,
) bool {
	if slices.Contains(plan.Close, root) {
		return false
	}
	for _, id := range plan.Close {
		if _, closed := out.closed[id]; !closed {
			return false
		}
	}
	return slices.Contains(selection.PreMergeFinishedEpics(root, remaining, index, hold).Close, root)
}

// backlogIntegrates reports whether the backlog pass integrates rec ahead of
// its post-merge beads: only when a closeout is already in flight (a drain
// ended mid-closeout) or epic/<rec.ID> is on the remote ahead of base_ref.
// Backlog work never branches off epic/<id>, so with nothing to land there
// is no integration to wait for and rec simply closes once all its work is
// done.
func (s *Scheduler) backlogIntegrates(rec beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport) bool {
	if _, active := full.EpicCloseouts[rec.ID]; active {
		return true
	}
	return s.integrationAhead(rec, full, out, report)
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
