// FOCUS — the paragraph selection.go's package doc hands off to. It lives
// here as a FILE comment, deliberately separated from the package clause
// below by a blank line: a package has exactly one doc comment, selection.go
// owns it, and attaching a second one here would give `go doc` two competing
// package descriptions (the regression bead tevel-m9zu6.12 records).
//
// Focus is the one deliberate exception to everything selection.go describes,
// and it is not policy either — it is a human standing at the board and
// saying *work these epics, and nothing else, until they are done*. It is off
// unless somebody turned it on for a named epic, and while it is on the
// ordinary rules are replaced rather than bent: membership of the drain —
// that epic's subtree, or under a ceiling the members described below — is
// the ONLY opt-in, and the parking vetoes, the domain gate, the
// priority cutoff and the status gate are all waived, because every one of
// them is a statement about the ordinary backlog that the human has just
// overridden by name. What survives is what is not policy at all: the
// structural vetoes (molecule step, epic), a bead another run already holds,
// a deploy bead an active run owns, a closed bead, and a bead whose
// description names an unfinished prerequisite that no blocking dependency
// records. See Select and FocusScope.
//
// A drain may carry a priority ceiling (focus_ceiling.go). A ceiling narrows
// membership to the subtree beads whose own priority is at or above it, and
// pulls their unfinished blockers in transitively from anywhere except another
// drain's subtree. A pulled-in bead ranks at the minimum of its own priority
// and the best within-ceiling priority it unblocks. Every floor above still
// stays, for a pulled-in bead exactly as for a subtree one, and a drain with
// no ceiling is unchanged.
//
// This file carries the focus half: the two floors under the waived status
// gate, the consent labels, the scope type, the focused veto, and the single-pass
// focused selection. select.go carries the entry point that chooses between
// this pass and unfocused.go's.

package selection

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// UnfocusableStatuses holds the two statuses focus may NOT wave through, and
// the reason each survives. Everything else the configured allowed-statuses
// gate refuses is a parking decision the human overrode by naming the epic;
// these two are not parking.
//
// closed is finished — handing one to a pane asks an agent to redo work that
// is already done.
//
// blocked is the circuit breaker's ENTIRE mechanism, not a preference. When a
// bead has killed the configured dead-worker attempt count, the scheduler
// sets exactly this status and then CLEARS the tally, so the block is the
// only durable trace that the bead is hopeless. Waiving it would hand that
// bead straight back, burn another N panes, block it again, clear the tally
// again, and repeat forever — the precise runaway the breaker exists to stop.
// A human who disagrees reopens the bead (`bd update <id> --status open`),
// which is a decision with the failures in front of them, exactly as focusing
// the epic was.
//
// Read-only after initialisation. Only looked up by key, never ranged, so map
// iteration order never escapes and no ordered map type is needed.
var UnfocusableStatuses = map[string]string{
	"closed": "already finished",
	"blocked": "blocked — either a human or the dead-worker circuit breaker took it out " +
		"of the queue; reopen it with `bd update <id> --status open` if it should be retried",
}

// ConsentLabels holds the one parking label focus does NOT waive on its own.
//
// Every other exclusion is a statement about the backlog — not this, for now
// — which naming an epic overrides wholesale. `no-auto` is different in kind:
// it is somebody having looked at THAT BEAD and said *not without me*. That is
// a narrower statement than "work this epic", and a later one than the `auto`
// opt-in it exists to veto, so the broader instruction does not get to
// overturn it. The escape hatch is per-bead and human (FocusScope.Allowed),
// which keeps the decision where it was made: with a person, about one bead,
// with that bead in front of them.
//
// Matched like the exclusions in policyVeto — bare label, or the value of a
// dimension:value state label.
var ConsentLabels = map[string]struct{}{"no-auto": {}}

// NeedsSpecLabel is not a parking preference focus may waive. Until Research
// publishes the planning PR and replaces it with spec-ready, Build has no
// executable contract.
const NeedsSpecLabel = "needs-spec"

// FocusScope is one drain of the focused set: one epic, and every unfinished
// bead beneath it — or, under a priority ceiling (Ceiling non-nil, built by
// CeilingScope), the beads beneath it at or above the ceiling plus the
// unfinished beads blocking them, wherever those live outside another drain's
// subtree.
//
// Members is resolved from the TRACKER (the beads client's subtree query)
// rather than from the batch being filtered, and that is load-bearing: an
// epic with unfinished children is not itself ready, so a grandchild whose
// intermediate sub-epic is absent from `bd ready` could never be recognised
// as a member from the batch alone. Resolving it out of band is also what
// makes focus recurse to any depth for free — there is no expansion pass,
// only membership.
//
// The epic itself is deliberately IN Members and still never a candidate: it
// is a container (StructuralVeto), and being focused does not make it work one
// pane can finish. It is a member so that the tick can tell "the epic I was
// pointed at" apart from "some other fleet's epic" when it explains itself.
type FocusScope struct {
	Epic    string
	Members map[string]struct{}
	// Allowed holds beads inside the epic a human has cleared BY NAME — see
	// ConsentLabels.
	Allowed map[string]struct{}
	// Ceiling is the drain's priority ceiling; nil for a drain of the whole
	// subtree, which leaves Rank and Above unread. Set by CeilingScope.
	Ceiling *int
	// Rank is the priority a pulled-in member is selected at (CeilingPlan.Rank).
	Rank map[string]int
	// Above holds the subtree beads the ceiling leaves out, so they are refused
	// with the ceiling's wording rather than as outside the epic.
	Above map[string]struct{}
	// PostMerge holds unfinished bead IDs in this drain's PostMergeSet. While
	// Integrated is false, FocusVeto withholds these beads.
	PostMerge map[string]struct{}
	// Integrated reports whether the drain's epic integration has landed
	// (strictly gated on durable model.CloseoutPostMerge). When true, PostMerge
	// beads are unlocked and every candidate selected from this scope gets
	// Candidate.TargetDefaultBranch = true.
	Integrated bool
}

// Contains reports whether this bead is a member of the drain: part of the
// focused subtree, or under a ceiling, within it or pulled in.
func (f FocusScope) Contains(c Candidate) bool {
	_, ok := f.Members[c.BeadID]
	return ok
}

// NeedsConsent reports whether this is a bead a person must clear by name
// before a pane may take it.
func (f FocusScope) NeedsConsent(c Candidate) bool {
	if _, ok := f.Allowed[c.BeadID]; ok {
		return false
	}
	for _, label := range c.Labels {
		for token := range LabelTokens(label) {
			if _, ok := ConsentLabels[token]; ok {
				return true
			}
		}
	}
	return false
}

// FocusVeto returns the reason a bead may not be worked WHILE THE FLEET IS
// FOCUSED, or "" if it may.
//
// Deliberately not a variant of Veto with a flag: nothing in policyVeto
// applies here, so expressing this as "the same function with every branch
// switched off" would be a longer way of writing a different function, and one
// that quietly re-acquires each policy rule somebody adds to it later. Focus
// replaces the policy layer; it does not thread through it.
//
// Three refusals remain, and none of them is policy:
//
//   - membership — the whole opt-in. A bead outside the drain's members is not
//     what the human pointed at; a subtree bead a ceiling left out is refused
//     with that ceiling's wording instead;
//   - the structural vetoes — a molecule step belongs to the run that poured
//     it, and an epic is a container. Focusing an epic is asking for the work
//     BENEATH it, so the epic itself passing here would defeat the request.
//   - a finished or broken-out-of-the-queue status (UnfocusableStatuses) — the
//     floor under the waived status gate.
//
// Almost everything a human might have used to park a bead — needs-human,
// waiting, paused, a missing `auto`, a foreign domain, a priority under the
// cutoff — is waived, because pointing the fleet at this epic by name IS the
// override of those, made once, deliberately, with the epic in front of them.
// ConsentLabels is the exception, and it is handled by the caller rather than
// here: a bead awaiting consent is not REFUSED, it is waiting on a person, and
// the two deserve different words (see Selection.NeedsConsent).
//
// What focus does NOT waive, and cannot, is `bd`'s own dependency ordering:
// candidates come from `bd ready`, so a child still waiting on its blocker
// waits. That is a feature of draining an epic rather than a limit on it — an
// epic's phases usually depend on each other, and a mode that handed out phase
// 5 while phase 4 was unwritten would not be draining anything.
func FocusVeto(c Candidate, focus FocusScope) string {
	if !focus.Contains(c) {
		if focus.isAbove(c) {
			return focus.ceilingReason()
		}
		return fmt.Sprintf("not in the focused epic %s", focus.Epic)
	}
	if structural := StructuralVeto(c, EpicNessApplies); structural != "" {
		if IsEpic(c) {
			return structural + "; the focus is the unfinished work beneath it"
		}
		return structural
	}
	for _, label := range c.Labels {
		if _, ok := LabelTokens(label)[NeedsSpecLabel]; ok {
			return "awaiting a published specification (`needs-spec`)"
		}
	}
	if refused, ok := UnfocusableStatuses[strings.ToLower(strings.TrimSpace(c.Status))]; ok {
		return fmt.Sprintf("status %q — %s", c.Status, refused)
	}
	if !focus.Integrated {
		if _, pm := focus.PostMerge[c.BeadID]; pm {
			return "waiting for epic integration merge before post-merge work"
		}
	}
	return ""
}

// selectFocused is one pass, one question: is this bead part of an epic we
// were pointed at, and if so which drain's?
//
// No admission pass and no promotion pass, because focus needs neither: the
// subtree behind each FocusScope already contains every descendant at every
// depth, so a sub-epic's children are members in their own right rather than
// something an expansion has to reach down and fetch.
//
// taken and ignored are checked first and unchanged, exactly as in the
// unfocused pass. Neither is a policy the human overrode by naming an epic: a
// bead another run holds is one somebody is working RIGHT NOW, and handing it
// to a second pane would put two agents in two worktrees on one branch. The
// owned-deploy skip (a deploy bead whose deploy_run names an active run) is
// applied at the same point, ahead of membership and consent, for the same
// reason.
//
// Membership picks the drain: the first scope containing the bead owns it.
// Consent is checked against that drain's Allowed only, so an allowance in one
// drain never clears a bead belonging to another. Within a drain the order is
// the plain priority/age/id rank; across drains Candidates interleave one pick
// per drain per round, in scope order. A ceiling drain ranks a pulled-in bead
// at its Rank rather than its own priority, before consent and sorting, and
// refuses a bead its ceiling left out with that ceiling's wording. Nothing here ever sets
// Candidate.Promoted, which collapses Candidate.band to that plain rank.
func selectFocused(
	parsed []Candidate, scopes []FocusScope, taken, ignored map[string]struct{},
) Selection {
	var rejections []Rejection
	picked := make([][]Candidate, len(scopes))
	withheld := make([][]Candidate, len(scopes))

	for _, c := range parsed {
		if _, ok := taken[c.BeadID]; ok {
			rejections = append(rejections, Rejection{c.BeadID, "already has a run"})
			continue
		}
		if _, ok := ignored[c.BeadID]; ok {
			rejections = append(rejections, Rejection{
				c.BeadID, "on the ignore list — an agent reported it as poured",
			})
			continue
		}
		if reason := ownedDeployReason(c, taken); reason != "" {
			rejections = append(rejections, Rejection{c.BeadID, reason})
			continue
		}
		i := slices.IndexFunc(scopes, func(s FocusScope) bool { return s.Contains(c) })
		if i < 0 {
			rejections = append(rejections, Rejection{c.BeadID, outOfScopeReason(scopes, c)})
			continue
		}
		if reason := FocusVeto(c, scopes[i]); reason != "" {
			rejections = append(rejections, Rejection{c.BeadID, reason})
			continue
		}
		// The bead's OWN prose prerequisites only. Unlike the unfocused
		// pass, an epic's prose prerequisites do not withhold its subtree
		// here: focus is a human's explicit drain order naming that epic,
		// and a member is judged on what it itself waits for.
		if reason := proseBlockedReason(c); reason != "" {
			rejections = append(rejections, Rejection{c.BeadID, reason})
			continue
		}
		c.Priority = scopes[i].selectionPriority(c)
		c.FocusEpic = scopes[i].Epic
		c.TargetDefaultBranch = scopes[i].Integrated
		// AFTER the vetoes, so a bead that could never run is never raised as
		// a question: asking somebody to clear a molecule step, or a bead
		// another fleet is already working, would be asking them to authorise
		// something that still would not happen.
		if scopes[i].NeedsConsent(c) {
			withheld[i] = append(withheld[i], c)
			continue
		}
		picked[i] = append(picked[i], c)
	}

	var needsConsent []Candidate
	for i := range scopes {
		sort.SliceStable(picked[i], func(a, b int) bool { return picked[i][a].less(picked[i][b]) })
		sort.SliceStable(withheld[i], func(a, b int) bool { return withheld[i][a].less(withheld[i][b]) })
		needsConsent = append(needsConsent, withheld[i]...)
	}

	return Selection{
		Candidates: interleave(picked), Rejections: rejections, NeedsConsent: needsConsent,
	}
}

// interleave takes one candidate from each non-empty list per round, in list
// order, until every list is exhausted.
func interleave(lists [][]Candidate) []Candidate {
	var out []Candidate
	for round := 0; ; round++ {
		appended := false
		for _, list := range lists {
			if round < len(list) {
				out = append(out, list[round])
				appended = true
			}
		}
		if !appended {
			return out
		}
	}
}

// selectionPriority is the priority this drain selects c at: its Rank under a
// ceiling, else its own.
func (f FocusScope) selectionPriority(c Candidate) int {
	if rank, ok := f.Rank[c.BeadID]; ok && f.Ceiling != nil {
		return rank
	}
	return c.Priority
}

// isAbove reports whether the scope's ceiling left this subtree bead out.
func (f FocusScope) isAbove(c Candidate) bool {
	if f.Ceiling == nil {
		return false
	}
	_, ok := f.Above[c.BeadID]
	return ok
}

// outOfScopeReason words a bead no scope contains: the first ceiling scope that
// left it out above its ceiling words it, else notFocusedReason.
func outOfScopeReason(scopes []FocusScope, c Candidate) string {
	for _, s := range scopes {
		if s.isAbove(c) {
			return s.ceilingReason()
		}
	}
	return notFocusedReason(scopes)
}

// notFocusedReason words a bead in no drain; with one scope it is
// byte-identical to FocusVeto's membership reason.
func notFocusedReason(scopes []FocusScope) string {
	if len(scopes) == 1 {
		return fmt.Sprintf("not in the focused epic %s", scopes[0].Epic)
	}
	epics := make([]string, len(scopes))
	for i, s := range scopes {
		epics[i] = s.Epic
	}
	return fmt.Sprintf("not in any focused epic (%s)", strings.Join(epics, ", "))
}
