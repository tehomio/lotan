// Resolving each focused epic into the set of beads that count as it, and
// the place a drain ENDS — the half of "drain it until completion" that
// nothing else could do: a focus is durable state in a journal, so without
// a tick willing to retire it the fleet would sit pointed at a finished
// epic, refusing the whole backlog, until somebody noticed.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// focusScopes resolves every drain in full.Focuses into its scope. It first
// closes the finished epics beneath every drain (closeDrainEpics) and then
// resolves the drains (resolveDrains), both through one shared tracker
// listing.
func (s *Scheduler) focusScopes(full model.Board, report *TickReport) ([]selection.FocusScope, error) {
	listing := beads.NewListing(s.Beads)
	closes, err := s.closeDrainEpics(full, listing, report)
	if err != nil {
		return nil, err
	}
	return s.resolveDrains(full, listing, closes, report)
}

// drainScopes resolves drains in journal order for priority-based admission.
func (s *Scheduler) drainScopes(full model.Board, report *TickReport) ([]selection.DrainScope, error) {
	listing := beads.NewListing(s.Beads)
	closes, err := s.closeDrainEpics(full, listing, report)
	if err != nil {
		return nil, err
	}
	return s.resolveDrainEntries(full, listing, closes, report)
}

// resolveDrains resolves every drain in full.Focuses into its epic's whole
// unfinished subtree, in fair-share pick order. No scopes means the ordinary
// backlog. A drain with a priority ceiling resolves instead to its epic, the
// subtree work at or above the ceiling, and every unfinished blocker of that
// work outside every other drain's natural subtree (selection.PlanCeiling),
// and ends when nothing at or above the ceiling is left under the epic.
//
// Membership for every drain comes from ONE tracker listing per call (see
// beads.Listing), not one query per drain. The caller passes that listing,
// shared with the epic-close passes, and closes, what those passes decided
// this tick: an epic they closed is never a member, above-ceiling work or a
// blocker, a drain whose epic they closed or whose close bound they exhausted
// ends, and a drain left with only held epics beneath it ends naming them.
//
// Each drain resolves and ends independently: a drain whose epic is closed or
// has nothing unfinished left is retired (endFocus) and skipped while the
// others carry on. A `bd` failure is deliberately NOT one of the ways a drain
// ends. An epic that cannot be read right now is not an epic that is done, and
// clearing on a transient tracker error would silently turn a drain into an
// ordinary backlog run — the one failure mode this mode must not have. So a
// "scheduler error" (see errs.ErrScheduler) from `bd show` or from the listing
// reports itself and selects NOTHING for the drain(s) concerned (a scope whose
// only member is the epic, which nothing in the ready batch can ever be — see
// selection.StructuralVeto) rather than falling back to the backlog. A failed
// show leaves the other drains resolving normally, apart from the beads the
// unreadable drain keeps; a failed listing is shared, so every
// drain resolving through it selects nothing that call. Any OTHER error
// propagates entirely.
//
// A drain whose epic cannot be read still CLAIMS the members the listing shows
// beneath it, without ever selecting them, so a later drain never takes them.
//
// Members are disjoint: a bead beneath more than one drain belongs to the
// earliest-set one (journal order) — the rule `focus --allow` resolves an
// allowance's drain by — so an allowance applies whatever order fair share
// picks in. The scopes then come back stable-sorted by how many runs each
// already holds, fewest first (ties keep journal order), so selection's
// interleave starts with the drain that has the least in flight.
// report.Focuses stays in journal order; the scopes, not the report, decide
// which drain owns a bead.
func (s *Scheduler) resolveDrains(
	full model.Board, listing *beads.Listing, closes epicCloseOutcome, report *TickReport,
) ([]selection.FocusScope, error) {
	entries, err := s.resolveDrainEntries(full, listing, closes, report)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(entries, func(a, b selection.DrainScope) int { return cmp.Compare(a.Active, b.Active) })
	var scopes []selection.FocusScope
	for _, entry := range entries {
		scopes = append(scopes, entry.Scope)
	}
	return scopes, nil
}

func (s *Scheduler) resolveDrainEntries(
	full model.Board, listing *beads.Listing, closes epicCloseOutcome, report *TickReport,
) ([]selection.DrainScope, error) {
	var kept []selection.DrainScope
	claimed := map[string]struct{}{}
	var ended []endedDrain
	resolver := &drainResolver{
		s: s, full: full, listing: listing, closes: closes,
		ceilings: &ceilingContext{drains: full.Focuses}, report: report, ended: &ended,
	}
	for _, drain := range full.Focuses {
		resolver.priority = 99
		scope, shadow, keep, err := resolver.drainScope(drain)
		if err != nil {
			return nil, err
		}
		if keep {
			scope.Members = claimMembers(scope.Members, claimed)
			// An unreadable drain's would-be members are claimed but never
			// enter its scope; the result is deliberately discarded.
			claimMembers(shadow, claimed)
			kept = append(kept, selection.DrainScope{Scope: scope, Priority: resolver.priority, Active: activeRuns(full, scope.Members)})
		}
	}
	// A drain's end is announced only once every drain has resolved, because
	// what it means for the fleet depends on what is still live: the backlog
	// stays suppressed while any drain remains, so "back on the backlog" is
	// true only when none does.
	for _, e := range ended {
		report.Add("focus-cleared", e.epic, e.reason+"; "+afterDrainEnded(len(kept), s.Config.DrainsMode()))
	}
	return kept, nil
}

// claimMembers returns the members no earlier drain has claimed, and claims
// them. Called in journal order, it leaves every bead in exactly one scope —
// the earliest-set drain containing it.
func claimMembers(members, claimed map[string]struct{}) map[string]struct{} {
	own := make(map[string]struct{}, len(members))
	for id := range members {
		if _, taken := claimed[id]; taken {
			continue
		}
		own[id] = struct{}{}
		claimed[id] = struct{}{}
	}
	return own
}

// endedDrain is a drain this tick retired, awaiting its focus-cleared action.
type endedDrain struct {
	epic   string
	reason string
}

// afterDrainEnded says where the fleet stands once a drain has ended, given
// how many drains are still live this tick (a drain whose epic bd could not
// read counts: it is still focused, so it still suppresses the backlog).
func afterDrainEnded(remaining int, drainsMode bool) string {
	switch remaining {
	case 0:
		if drainsMode {
			return "the drain list is empty; nothing will be admitted"
		}
		return "the fleet is back on the ordinary backlog"
	case 1:
		return "1 other drain is still active, so the ordinary backlog stays suppressed"
	default:
		return fmt.Sprintf("%d other drains are still active, so the ordinary backlog stays suppressed", remaining)
	}
}

// ceilingContext is what every ceiling drain of one resolveDrains call shares,
// computed once from the shared listing: each active drain's natural subtree
// (its epic plus every unfinished descendant), from which a ceiling drain's
// `elsewhere` is built, and the listing's blocking edges.
//
// It is filled lazily, by the first ceiling drain whose epic and listing both
// read, so a fleet with no ceiling drain does exactly the tracker reads it did
// before, and a failed `bd show` still propagates before anything is listed.
type ceilingContext struct {
	drains   []model.Focus
	resolved bool
	subtrees map[string]map[string]struct{}
	edges    map[string][]string
}

// resolve fills c from unfinished the first time it is called.
func (c *ceilingContext) resolve(unfinished []beads.Record) {
	if c.resolved {
		return
	}
	c.resolved = true
	c.subtrees = make(map[string]map[string]struct{}, len(c.drains))
	for _, drain := range c.drains {
		c.subtrees[drain.Epic] = focusMemberSet(drain.Epic, beads.SubtreeOf(unfinished, drain.Epic))
	}
	c.edges = beads.BlockingEdges(unfinished)
}

// elsewhere is the union of every OTHER drain's natural subtree, epic
// included: the beads a ceiling drain on epic never claims, works or walks
// through, whatever order the drains were set in (design D5).
func (c *ceilingContext) elsewhere(epic string) map[string]struct{} {
	out := map[string]struct{}{}
	for other, subtree := range c.subtrees {
		if other == epic {
			continue
		}
		for id := range subtree {
			out[id] = struct{}{}
		}
	}
	return out
}

// drainResolver is what resolving every drain of one resolveDrains call
// shares: the board, the one tracker listing, what this tick's epic-close
// passes decided, the ceiling inputs built from the listing, the report the
// drains are added to, and the drains this call ended.
type drainResolver struct {
	s        *Scheduler
	full     model.Board
	listing  *beads.Listing
	closes   epicCloseOutcome
	ceilings *ceilingContext
	report   *TickReport
	ended    *[]endedDrain
	priority int
}

// drainScope resolves one drain; keep is false when the drain ended, and the
// ended drain is appended to ended. For a drain whose epic could not be read,
// shadow holds the members the listing shows beneath it (nil when the listing
// failed too): the caller claims them but they are not in scope. A ceiling
// drain's shadow is its natural subtree too.
func (r *drainResolver) drainScope(
	drain model.Focus,
) (scope selection.FocusScope, shadow map[string]struct{}, keep bool, err error) {
	s, listing, report, ended := r.s, r.listing, r.report, r.ended
	if drain.Bead {
		return r.beadDrainScope(drain)
	}
	// The close passes ran first: a drain whose plan exhausted its close
	// bound, or whose epic they closed, ends here without reading bd again
	// (the epic.closed event already journalled the close).
	if reason, ok := r.closes.exhausted[drain.Epic]; ok {
		return scope, nil, false, s.endFocus(drain, reason, nil, ended)
	}
	if _, ok := r.closes.closed[drain.Epic]; ok {
		return scope, nil, false, s.endFocus(drain, epicClosedReason, nil, ended)
	}
	record, err := s.Beads.Show(drain.Epic)
	if err == nil {
		if record.Priority != nil {
			r.priority = *record.Priority
		}
		status := strings.ToLower(strings.TrimSpace(record.Status))
		if _, unfocusable := selection.UnfocusableStatuses[status]; unfocusable {
			return scope, nil, false, s.endFocus(drain, "the epic is "+status, nil, ended)
		}

		var unfinished []beads.Record
		unfinished, err = listing.Get()
		if err == nil {
			return r.listedDrainScope(drain, record, unfinished)
		}
	}

	if !errors.Is(err, errs.ErrScheduler) {
		return scope, nil, false, err
	}
	report.Errors = append(report.Errors, fmt.Sprintf(
		"focus %s: cannot read the epic from bd (%v) — selecting nothing for it this tick rather than falling back to the backlog",
		drain.Epic, err))
	if unfinished, lerr := listing.Get(); lerr == nil {
		shadow = focusMemberSet(drain.Epic, beads.SubtreeOf(unfinished, drain.Epic))
	}
	return selection.FocusScope{Epic: drain.Epic, Members: map[string]struct{}{drain.Epic: {}}}, shadow, true, nil
}

// beadDrainScope resolves a single-bead drain without consulting the epic listing.
func (r *drainResolver) beadDrainScope(
	drain model.Focus,
) (scope selection.FocusScope, shadow map[string]struct{}, keep bool, err error) {
	s, report, ended := r.s, r.report, r.ended
	record, showErr := s.Beads.Show(drain.Epic)
	if errors.Is(showErr, beads.ErrNotFound) {
		return scope, nil, false, s.endFocus(drain, "bead not found", nil, ended)
	}
	if showErr == nil {
		if strings.EqualFold(strings.TrimSpace(record.Status), beads.StatusClosed) {
			return scope, nil, false, s.endFocus(drain, "bead closed", nil, ended)
		}
		if record.Priority != nil {
			r.priority = *record.Priority
		}
		scope = selection.BeadScope(drain.Epic)
		payload := focusReportPayload(drain, record, 1)
		payload["active"] = activeRuns(r.full, scope.Members)
		report.Focuses = append(report.Focuses, payload)
		return scope, nil, true, nil
	}
	if !errors.Is(showErr, errs.ErrScheduler) {
		return scope, nil, false, showErr
	}
	report.Errors = append(report.Errors, fmt.Sprintf("focus %s: cannot read the bead from bd (%v) — selecting nothing for it this tick rather than falling back to the backlog", drain.Epic, showErr))
	return selection.FocusScope{Epic: drain.Epic, Members: map[string]struct{}{}}, map[string]struct{}{drain.Epic: {}}, true, nil
}

// listedDrainScope resolves a drain whose epic and listing both read: it ends
// the drain when only held epics, or nothing unfinished, is left under it,
// keeps a drain whose epic's own close failed this tick so the close is
// retried, and otherwise scopes it (a ceiling drain through
// ceilingDrainScope).
func (r *drainResolver) listedDrainScope(
	drain model.Focus, record beads.Record, unfinished []beads.Record,
) (selection.FocusScope, map[string]struct{}, bool, error) {
	// An epic closed this tick is never a member, above-ceiling work
	// or a blocker.
	unfinished = withoutIDs(unfinished, r.closes.closed)
	members := beads.SubtreeOf(unfinished, drain.Epic)
	held := r.closes.held[drain.Epic]
	if len(members) > 0 && allHeld(members, held) {
		return selection.FocusScope{}, nil, false, r.s.endFocus(drain,
			"only held epics are left under it: "+heldDetail(held, r.closes.holds[drain.Epic]), nil, r.ended)
	}
	if _, failed := r.closes.failed[drain.Epic]; failed {
		// The epic's own close failed short of the bound: the drain
		// stays (selecting nothing, since nothing is left under the
		// epic) so the close is retried next tick, rather than ending
		// over an epic still open.
		return r.keepDrain(drain, record, members), nil, true, nil
	}
	if _, deferred := r.closes.deferred[drain.Epic]; deferred {
		// The fresh re-read before the close found a child the listing
		// did not have (or could not be made), or the epic is held open by
		// its closeout gate until its epic/<id> integration pull request
		// merges and its release is confirmed (holdForCloseout): the epic is
		// still open, so the drain stays and next tick's listing re-plans it.
		return r.keepDrain(drain, record, members), nil, true, nil
	}
	if drain.MaxPriority != nil {
		r.ceilings.resolve(unfinished)
		return r.ceilingDrainScope(drain, record, members, unfinished)
	}
	if len(members) == 0 {
		return selection.FocusScope{}, nil, false, r.s.endFocus(drain,
			"nothing unfinished is left under it"+heldSuffix(held, r.closes.holds[drain.Epic]), nil, r.ended)
	}
	return r.keepDrain(drain, record, members), nil, true, nil
}

// keepDrain is a whole-subtree drain that stays this tick: its scope is the
// epic and members, and its report.Focuses entry is added.
func (r *drainResolver) keepDrain(drain model.Focus, record beads.Record, members []beads.Record) selection.FocusScope {
	scope := selection.FocusScope{
		Epic:    drain.Epic,
		Members: focusMemberSet(drain.Epic, members),
		Allowed: stringSet(drain.Allowed),
	}
	r.addPostMerge(&scope, members)
	payload := focusReportPayload(drain, record, len(members))
	payload["active"] = activeRuns(r.full, scope.Members)
	r.addCloseout(payload, drain.Epic)
	r.report.Focuses = append(r.report.Focuses, payload)
	return scope
}

// addPostMerge sets scope's two-phase closeout fields from the drain epic's
// subtree: PostMerge is its post-merge set (withheld until integration), and
// Integrated is true once its closeout is durably in model.CloseoutPostMerge
// (on the board, or moved there by this tick's close pass), so every bead the
// drain admits from then on branches from and targets [worktree] base_ref.
func (r *drainResolver) addPostMerge(scope *selection.FocusScope, subtree []beads.Record) {
	scope.PostMerge = selection.PostMergeSet(scope.Epic, subtree)
	if c, ok := r.full.EpicCloseouts[scope.Epic]; ok && c.Stage == model.CloseoutPostMerge {
		scope.Integrated = true
	}
	if _, ok := r.closes.integrated[scope.Epic]; ok {
		scope.Integrated = true
	}
}

// addCloseout adds "closeout" to a drain's report entry while the drain
// epic's closeout is in flight on the board.
func (r *drainResolver) addCloseout(payload map[string]any, epic string) {
	if c, ok := r.full.EpicCloseouts[epic]; ok {
		payload["closeout"] = closeoutPayload(c)
	}
}

// allHeld reports whether every member's id is in held.
func allHeld(members []beads.Record, held []string) bool {
	for _, m := range members {
		if !slices.Contains(held, m.ID) {
			return false
		}
	}
	return true
}

// heldDetail names a drain's held epics: the ids in held, then each epic held
// in its own right with its cause, in order.
func heldDetail(held []string, holds []selection.Hold) string {
	var b strings.Builder
	b.WriteString(strings.Join(held, ", "))
	for _, h := range holds {
		b.WriteString("; " + h.Epic + ": " + h.Cause)
	}
	return b.String()
}

// heldSuffix is the empty-subtree end reason's tail naming the held epics:
// "" when none is held.
func heldSuffix(held []string, holds []selection.Hold) string {
	if len(held) == 0 {
		return ""
	}
	return "; held open: " + heldDetail(held, holds)
}

// ceilingDrainScope resolves a drain with a priority ceiling through
// selection.PlanCeiling: it ends the drain when nothing at or above the
// ceiling is left under the epic, and otherwise scopes it to the epic, its
// within-ceiling work and every blocker pulled in (selection.CeilingScope).
func (r *drainResolver) ceilingDrainScope(
	drain model.Focus, record beads.Record, subtree, unfinished []beads.Record,
) (selection.FocusScope, map[string]struct{}, bool, error) {
	ceiling := *drain.MaxPriority
	plan := selection.PlanCeiling(drain.Epic, ceiling, subtree, unfinished,
		r.ceilings.edges, r.ceilings.elsewhere(drain.Epic))
	if len(plan.Within) == 0 {
		reason := fmt.Sprintf("nothing unfinished at or above P%d is left under it; %d bead(s) above the ceiling left untouched",
			ceiling, plan.AboveCeiling)
		extra := map[string]any{events.FocusClearedAboveCeilingKey: plan.AboveCeiling}
		return selection.FocusScope{}, nil, false, r.s.endFocus(drain, reason, extra, r.ended)
	}
	scope := selection.CeilingScope(drain.Epic, ceiling, plan, subtree, stringSet(drain.Allowed))
	r.addPostMerge(&scope, subtree)
	payload := focusReportPayload(drain, record, len(plan.Within)+len(plan.PulledIn))
	payload["above_ceiling"] = plan.AboveCeiling
	payload["pulled_in"] = pulledInPayload(plan, unfinished)
	payload["active"] = activeRuns(r.full, scope.Members)
	r.addCloseout(payload, drain.Epic)
	r.report.Focuses = append(r.report.Focuses, payload)
	return scope, nil, true, nil
}

// pulledInPayload lists a ceiling plan's Outside beads, in plan order, as the
// tick report's pulled_in entries: id, title and own priority from the
// listing record (nil when it has none), and the rank the drain works it at.
func pulledInPayload(plan selection.CeilingPlan, unfinished []beads.Record) []map[string]any {
	byID := make(map[string]beads.Record, len(unfinished))
	for _, r := range unfinished {
		byID[r.ID] = r
	}
	out := make([]map[string]any, 0, len(plan.Outside))
	for _, id := range plan.Outside {
		r := byID[id]
		var priority any
		if r.Priority != nil {
			priority = *r.Priority
		}
		out = append(out, map[string]any{"id": id, "title": r.Title, "priority": priority, "rank": plan.Rank[id]})
	}
	return out
}

// activeRuns counts the runs on full that are active and on a member bead.
func activeRuns(full model.Board, members map[string]struct{}) int {
	n := 0
	for _, run := range full.Runs {
		if _, in := members[run.BeadID]; in && run.Active() {
			n++
		}
	}
	return n
}

// focusReportPayload is what a tick under focus tells its reader about one
// drain — the epic (or, with "kind" "bead", the one bead) it names, who aimed the fleet at it, how much unfinished work is
// left, and how much of that is workable right now. "max_priority" is the
// drain's ceiling (nil without one); "above_ceiling" and "pulled_in" start at
// 0 and [] and a ceiling drain's resolution fills them in, its "unfinished"
// counting the within-ceiling work plus every blocker pulled in. "ready" and
// "awaiting_consent" are placeholders the spawn phase fills per drain once
// selection has run, and drainScope adds "active". On a tick that never
// reaches selection the placeholders stay as they are, and
// TickReport.WorkableUnevaluated carries why (one of the workable* reasons
// below), so no reader takes the placeholder 0 for a count.
func focusReportPayload(focus model.Focus, record beads.Record, unfinished int) map[string]any {
	var maxPriority any
	if focus.MaxPriority != nil {
		maxPriority = *focus.MaxPriority
	}
	kind := string(drains.KindEpic)
	if focus.Bead {
		kind = string(drains.KindBead)
	}
	return map[string]any{
		"epic":             focus.Epic,
		"kind":             kind,
		"title":            record.Title,
		"set_by":           focus.SetBy,
		"set_at":           focus.SetAt,
		"note":             focus.Note,
		"unfinished":       unfinished,
		"allowed":          append([]string{}, focus.Allowed...),
		"max_priority":     maxPriority,
		"above_ceiling":    0,
		"pulled_in":        []map[string]any{},
		"ready":            0,
		"awaiting_consent": []map[string]string{},
	}
}

// The reasons TickReport.WorkableUnevaluated gives for a tick that never
// ran selection. tick sets workableSelectionSkipped the moment the drains
// resolve, so an early return nobody named still never reads as a count;
// each named early return overrides it, and spawn clears it once selection
// has filled the drains in.
const (
	workableSelectionSkipped         = "selection did not run this tick"
	workableNoFreePanes              = "no free panes"
	workableNoSpawnBudget            = "no spawn slot granted this tick"
	workableWorkerCommandUnavailable = "worker command unavailable, see errors"
	workableGuardrailRefused         = "a guardrail refused to spawn, see errors"
	workablePaused                   = "paused — no new work is admitted"
)

// focusMemberSet is the epic plus every descendant's id, from `bd`'s
// subtree listing.
func focusMemberSet(epic string, members []beads.Record) map[string]struct{} {
	set := make(map[string]struct{}, len(members)+1)
	set[epic] = struct{}{}
	for _, member := range members {
		set[member.ID] = struct{}{}
	}
	return set
}

// stringSet is the set of items.
func stringSet(items []string) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		set[item] = struct{}{}
	}
	return set
}

// endFocus retires a focus the work has outlived, loudly: it journals the end
// now and queues the drain on ended, whose focus-cleared action resolveDrains
// adds once every drain has resolved and it knows how many remain.
//
// extra holds further focus.cleared data keys (a ceiling drain's
// events.FocusClearedAboveCeilingKey); nil adds none.
//
// store.Record's failure is NOT caught here — it propagates.
func (s *Scheduler) endFocus(focus model.Focus, reason string, extra map[string]any, ended *[]endedDrain) error {
	data := map[string]any{"epic": focus.Epic, "reason": reason, "kind": "drained"}
	maps.Copy(data, extra)
	rec, err := s.Store.Record(config.SchedulerRunID, events.FocusCleared, data, events.ActorScheduler)
	if err != nil {
		return err
	}
	EmitFocusClosed(s.Telemetry, s.Store, rec.Seq, s.Clock())
	*ended = append(*ended, endedDrain{epic: focus.Epic, reason: reason})
	return nil
}
