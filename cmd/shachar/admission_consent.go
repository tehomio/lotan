package main

import (
	"fmt"
	"slices"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

func consentBeads(records []beads.Record) []string {
	out := []string{}
	for _, record := range records {
		if recordNeedsConsent(record) {
			out = append(out, record.ID)
		}
	}
	return out
}

func recordNeedsConsent(record beads.Record) bool {
	for _, label := range record.Labels {
		if labelNeedsConsent(label) {
			return true
		}
	}
	return false
}

func labelNeedsConsent(label string) bool {
	for token := range selection.LabelTokens(label) {
		if _, ok := selection.ConsentLabels[token]; ok {
			return true
		}
	}
	return false
}

// withoutAllowed drops from withheld every bead the drain already allowed.
func withoutAllowed(withheld, allowed []string) []string {
	out := []string{}
	for _, bead := range withheld {
		if !slices.Contains(allowed, bead) {
			out = append(out, bead)
		}
	}
	return out
}

// focusPreview is what `drain add EPIC` shows about the drain it adds or updates.
// members is the beads the drain works: the epic's unfinished subtree without
// a ceiling, the within-ceiling plus pulled-in beads with one. The consent
// listing runs over members. plan and pulledIn are meaningful only with a
// ceiling; pulledIn is never nil, so it encodes as [] rather than null.
type focusPreview struct {
	ceiling  *int
	members  []beads.Record
	plan     selection.CeilingPlan
	pulledIn []focusPulledIn
}

// previewFocus plans epic's drain from the one tracker listing unfinished.
// With a ceiling it runs selection.PlanCeiling over the epic's subtree, the
// listing's blocking edges and elsewhere — the union of every OTHER active
// drain's subtree, so the pull-in walk never claims a bead another drain owns.
func previewFocus(epic string, ceiling *int, unfinished []beads.Record, focuses []model.Focus) focusPreview {
	subtree := beads.SubtreeOf(unfinished, epic)
	preview := focusPreview{ceiling: ceiling, members: subtree, pulledIn: []focusPulledIn{}}
	if ceiling == nil {
		return preview
	}
	plan := selection.PlanCeiling(epic, *ceiling, subtree, unfinished, beads.BlockingEdges(unfinished), elsewhereOf(unfinished, focuses, epic))
	byID := make(map[string]beads.Record, len(unfinished))
	for _, record := range unfinished {
		byID[record.ID] = record
	}
	members := make([]beads.Record, 0, len(plan.Within)+len(plan.PulledIn))
	for _, id := range slices.Concat(plan.Within, plan.PulledIn) {
		members = append(members, byID[id])
	}
	for _, id := range plan.Outside {
		record := byID[id]
		preview.pulledIn = append(preview.pulledIn, focusPulledIn{ID: id, Title: record.Title, Priority: clonePriority(record.Priority), Rank: plan.Rank[id]})
	}
	preview.members = members
	preview.plan = plan
	return preview
}

// elsewhereOf is the set of beads under every drain in focuses other than
// epic: each such drain's epic id and its unfinished subtree. The epic id is
// included because beads.ChildIndex.Subtree omits its root, and a blocker
// that is another drain's epic belongs to that drain and must stop the
// pull-in walk (the scheduler's drain resolution builds its elsewhere the
// same way: every other drain's subtree, epic included).
func elsewhereOf(unfinished []beads.Record, focuses []model.Focus, epic string) map[string]struct{} {
	index := beads.IndexChildren(unfinished)
	elsewhere := map[string]struct{}{}
	for _, focus := range focuses {
		if focus.Epic == epic {
			continue
		}
		elsewhere[focus.Epic] = struct{}{}
		for _, record := range index.Subtree(focus.Epic) {
			elsewhere[record.ID] = struct{}{}
		}
	}
	return elsewhere
}

// ceilingLines is the ceiling preview: the ceiling summary and one line per
// blocker pulled in from outside the epic. It is empty without a ceiling.
func (p focusPreview) ceilingLines() []string {
	if p.ceiling == nil {
		return nil
	}
	lines := []string{fmt.Sprintf("  ceiling P%d: %d within, %d above the ceiling left untouched, %d blocker(s) pulled in", *p.ceiling, len(p.plan.Within), p.plan.AboveCeiling, len(p.plan.PulledIn))}
	for _, bead := range p.pulledIn {
		lines = append(lines, fmt.Sprintf("    pulled in from outside: %s %s %s", bead.ID, ceilingText(bead.Priority), bead.Title))
	}
	return lines
}

// payload is the --json document for a drain add (updated false) or a
// re-focus update (updated true).
func (p focusPreview) payload(epic string, withheld, focuses []string, updated bool) focusSetPayload {
	return focusSetPayload{
		Epic: epic, Unfinished: len(p.members), AwaitingConsent: withheld, Focuses: focuses,
		MaxPriority: clonePriority(p.ceiling), AboveCeiling: p.plan.AboveCeiling, PulledIn: p.pulledIn, Updated: updated,
	}
}

// ceilingText renders a priority as P<n>, or "none" when there is none.
func ceilingText(priority *int) string {
	if priority == nil {
		return "none"
	}
	return fmt.Sprintf("P%d", *priority)
}

// clonePriority copies a priority pointer so a payload never aliases state.
func clonePriority(priority *int) *int {
	if priority == nil {
		return nil
	}
	value := *priority
	return &value
}

// ceilingPulls resolves which ceiling drains pull a bead in, for `drain
// allow` on a bead that is in no drain's subtree. It plans each ceiling
// drain at most once, from the command's one listing and one BlockingEdges.
type ceilingPulls struct {
	unfinished []beads.Record
	focuses    []model.Focus
	edges      map[string][]string
	pulled     map[string]map[string]struct{}
}

// drainsPulling returns, in journal order, the epic of every active drain with
// a ceiling whose plan pulls bead in.
func (p *ceilingPulls) drainsPulling(bead string) []string {
	var epics []string
	for _, focus := range p.focuses {
		if focus.MaxPriority == nil {
			continue
		}
		if _, ok := p.pulledBy(focus)[bead]; ok {
			epics = append(epics, focus.Epic)
		}
	}
	return epics
}

func (p *ceilingPulls) pulledBy(focus model.Focus) map[string]struct{} {
	if set, ok := p.pulled[focus.Epic]; ok {
		return set
	}
	if p.pulled == nil {
		p.pulled = map[string]map[string]struct{}{}
		p.edges = beads.BlockingEdges(p.unfinished)
	}
	subtree := beads.SubtreeOf(p.unfinished, focus.Epic)
	plan := selection.PlanCeiling(focus.Epic, *focus.MaxPriority, subtree, p.unfinished, p.edges, elsewhereOf(p.unfinished, p.focuses, focus.Epic))
	set := make(map[string]struct{}, len(plan.PulledIn))
	for _, id := range plan.PulledIn {
		set[id] = struct{}{}
	}
	p.pulled[focus.Epic] = set
	return set
}
