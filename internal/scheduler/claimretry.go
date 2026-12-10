// The retry set for claims a tracker transport error left without a known
// outcome, and the per-tick latch that stops claiming once the tracker
// proves unreachable.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// unresolvedClaim is a claim whose outcome a tracker transport error left
// unknown: it may have committed, now or later, for this actor.
type unresolvedClaim struct {
	candidate selection.Candidate
	domain    string                 // TickReport.Domain of the tick that claimed
	request   *model.ResearchRequest // non-nil when the claim was a research dispatch
}

// noteTracker stops claiming for the rest of the tick once err is a tracker
// transport error, reporting it once against subject.
func (s *Scheduler) noteTracker(subject string, err error, report *TickReport) {
	if s.claimsHalted || !errors.Is(err, beads.ErrTransport) {
		return
	}
	s.claimsHalted = true
	report.Errors = append(report.Errors, fmt.Sprintf("%s: tracker transport error; no further claims this tick", subject))
}

func (s *Scheduler) rememberUnresolved(candidate selection.Candidate, domain string) {
	if s.unresolvedClaims == nil {
		s.unresolvedClaims = map[string]unresolvedClaim{}
	}
	entry := s.unresolvedClaims[candidate.BeadID] // keeps an existing request
	entry.candidate, entry.domain = candidate, domain
	s.unresolvedClaims[candidate.BeadID] = entry
}

func (s *Scheduler) forgetUnresolved(beadID string) { delete(s.unresolvedClaims, beadID) }

// retryUnresolvedClaims re-attempts, before any new claim this tick, every
// claim of this domain whose outcome was left unknown. It reads each bead
// fresh: one bd shows open never landed, so its entry is forgotten and the
// research pass or selection decides on fresh data; one in_progress is the
// orphan to settle. Before it is claimed again it must still pass the policy
// that admitted it (retryVeto), re-applied to the fresh record; one that no
// longer does is forgotten and NOT released, because whose claim it holds is
// exactly what is unknown. bd's claim is idempotent for its holder, so a
// claim that landed for us starts its run and one held by someone else is
// refused and forgotten (start decides). skip is every pending entry's bead
// id, all domains, taken BEFORE the loop and minus the ones forgotten as
// open: the research pass and selection must not touch the rest on this
// tick's (stale) board.
func (s *Scheduler) retryUnresolvedClaims(
	full model.Board, p *placer, free int, fleet Fleet, scopes []selection.FocusScope,
	gate *memoryGate, report *TickReport,
) (started, freeLeft int, skip map[string]struct{}, err error) {
	skip = s.pendingSkip()
	taken, ignored := activeRunBeads(full), idSet(full.IgnoredBeads)
	for _, id := range s.unresolvedIDs(fleet.Selects) {
		if s.claimsHalted || free <= 0 || started >= s.Config.Guardrails.MaxSpawnsPerTick {
			break
		}
		entry := s.unresolvedClaims[id]
		if entry.request != nil {
			if _, err := s.Config.RequireResearchCommand(); err != nil {
				continue // already reported by reportResearchConfigHold
			}
		}
		ok, unskip, stop, rerr := s.retryEntry(entry, full, taken, ignored, p, fleet, scopes, gate, report)
		if rerr != nil {
			return started, free, skip, rerr
		}
		if unskip {
			delete(skip, id)
		}
		if ok {
			free--
			started++
		}
		if stop {
			break
		}
	}
	return started, free, skip, nil
}

// retryEntry settles one pending claim and, when it is to be retried, still
// admissible and nothing holds it back, starts it. unskip and err are
// resolveUnresolved's; stop ends the retry loop (memory pressure), not just
// this entry.
func (s *Scheduler) retryEntry(
	entry unresolvedClaim, full model.Board, taken, ignored map[string]struct{}, p *placer, fleet Fleet,
	scopes []selection.FocusScope, gate *memoryGate, report *TickReport,
) (started, unskip, stop bool, err error) {
	id := entry.candidate.BeadID
	fresh, unskip, err := s.resolveUnresolved(id, taken, ignored, report)
	if err != nil || fresh == nil {
		return false, unskip, false, err
	}
	veto, settled, err := s.retryVeto(*fresh, entry, full, taken, fleet, scopes, report)
	if err != nil || !settled {
		return false, false, false, err
	}
	if veto != "" {
		s.forgetUnresolved(id)
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: claim outcome was unknown, and the bead is no longer admissible (%s); dropped, left as bd has it", id, veto))
		return false, false, false, nil
	}
	hold, stop := s.retryHold(selection.ParseBead(*fresh), gate)
	if hold != "" {
		report.Rejections = append(report.Rejections, map[string]string{"bead": id, "reason": hold})
		return false, false, stop, nil
	}
	started, err = s.startUnresolved(entry, full.Focuses, p, fleet, report)
	return started, false, false, err
}

// pendingSkip is every pending entry's bead id, all domains.
func (s *Scheduler) pendingSkip() map[string]struct{} {
	return idSet(slices.Collect(maps.Keys(s.unresolvedClaims)))
}

func idSet(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// retryHold is why a claim to retry is held back this tick, if it is: stop
// is set when the hold (memory pressure) ends the retry loop, not just this
// entry.
func (s *Scheduler) retryHold(fresh selection.Candidate, gate *memoryGate) (hold string, stop bool) {
	if hold = gate.reason([]selection.Candidate{fresh}); hold != "" {
		return hold, true
	}
	return s.guardrailBlock(fresh), false
}

// retryVeto re-applies to a pending claim the policy that admitted it, on
// fresh: selectBatch over fresh alone (with its parent epic, re-read,
// when the claim was promoted from it) under this tick's fleet and drains or focuses,
// or for a research dispatch selection.ResearchVeto, whose refusal also
// withdraws the request. fresh is judged in the stored candidate's
// pre-claim status, since the claim being settled is what made it
// in_progress. Readiness (bd's blockers, prose prerequisites) is not
// re-judged. veto is the refusal, or ""; settled false means a read failed
// (reported) and the entry is kept for the next tick. A non-nil err is fatal
// to the tick.
func (s *Scheduler) retryVeto(
	fresh beads.Record, entry unresolvedClaim, full model.Board, taken map[string]struct{}, fleet Fleet,
	scopes []selection.FocusScope, report *TickReport,
) (veto string, settled bool, err error) {
	fresh.Status = entry.candidate.Status
	if entry.request != nil {
		reason, read := s.researchRefusal(selection.ParseBead(fresh), fleet, taken, report)
		if !read || reason == "" {
			return "", read, nil
		}
		return reason, true, s.withdrawResearch(*entry.request, reason, report)
	}
	batch := []beads.Record{fresh}
	if entry.candidate.Promoted && fresh.Parent != "" {
		parent, rerr := s.Beads.ShowBounded(fresh.Parent)
		if rerr != nil {
			s.noteTracker(fresh.Parent, rerr, report)
			if !errors.Is(rerr, errs.ErrScheduler) {
				return "", false, rerr
			}
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: could not re-read its parent epic %s for a claim whose outcome is unknown (kept for the next tick): %v",
				fresh.ID, fresh.Parent, rerr))
			return "", false, nil
		}
		batch = append(batch, parent)
	}
	sel, _, err := s.selectBatch(batch, full, report, selection.Options{
		Domain: fleet.Selects, Focuses: scopes, MaxPriority: fleet.MaxPriority,
	})
	if err != nil {
		return "", false, err
	}
	return selectionRefusal(sel, fresh.ID), true, nil
}

// selectionRefusal is why sel did not offer id as a candidate, or "" if it did.
func selectionRefusal(sel selection.Selection, id string) string {
	for _, c := range sel.Candidates {
		if c.BeadID == id {
			return ""
		}
	}
	for _, r := range sel.Rejections {
		if r.BeadID == id {
			return r.Reason
		}
	}
	for _, c := range sel.NeedsConsent {
		if c.BeadID == id {
			return "awaiting a person's consent in its focused drain"
		}
	}
	return "selection no longer offers it"
}

func (s *Scheduler) startUnresolved(
	entry unresolvedClaim, focuses []model.Focus, p *placer, fleet Fleet, report *TickReport,
) (bool, error) {
	if entry.request != nil {
		return s.startResearch(entry.candidate, *entry.request, p, fleet, report)
	}
	// Under this tick's drains: a drain cleared since the claim was taken
	// no longer puts the run on its epic's integration branch.
	return s.startIn(entry.candidate, focuses, p, fleet.Owns, report)
}

// unresolvedIDs is the pending entries of one domain, in id order.
func (s *Scheduler) unresolvedIDs(domain string) []string {
	var ids []string
	for _, id := range slices.Sorted(maps.Keys(s.unresolvedClaims)) {
		if s.unresolvedClaims[id].domain == domain {
			ids = append(ids, id)
		}
	}
	return ids
}

// resolveUnresolved re-reads one pending claim (ShowBounded). fresh is
// non-nil only for a claim to retry now (in_progress): the fresh record,
// which feeds only the policy and guardrail checks. start gets the stored
// entry.candidate instead, whose pre-claim status keeps it from mistaking the
// bead for one already held when selected. unskip reports an entry forgotten as open (or as a run that
// exists), which the research pass and selection may then see. A non-nil
// err is fatal to the tick.
func (s *Scheduler) resolveUnresolved(
	id string, taken, ignored map[string]struct{}, report *TickReport,
) (fresh *beads.Record, unskip bool, err error) {
	if _, ok := taken[id]; ok { // a run exists: resolved
		s.forgetUnresolved(id)
		return nil, true, nil
	}
	if _, ok := ignored[id]; ok {
		s.forgetUnresolved(id)
		report.Errors = append(report.Errors, fmt.Sprintf("%s: claim outcome was unknown, but the bead is now a molecule member the board ignores; dropped, left as bd has it", id))
		return nil, false, nil
	}
	record, rerr := s.Beads.ShowBounded(id)
	if rerr != nil {
		s.noteTracker(id, rerr, report)
		if !errors.Is(rerr, errs.ErrScheduler) {
			return nil, false, rerr
		}
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not re-read a claim whose outcome is unknown (kept for the next tick): %v", id, rerr))
		return nil, false, nil
	}
	switch strings.ToLower(strings.TrimSpace(record.Status)) {
	case beads.StatusInProgress:
		return &record, false, nil
	case beads.StatusOpen:
		// Never landed: nothing is orphaned, so ordinary selection (or
		// the research pass) decides on fresh data, readiness included.
		s.forgetUnresolved(id)
		return nil, true, nil
	default:
		s.forgetUnresolved(id)
		report.Errors = append(report.Errors, fmt.Sprintf("%s: claim outcome was unknown; bd now shows it %q, so it is dropped", id, record.Status))
		return nil, false, nil
	}
}
