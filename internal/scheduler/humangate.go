// HumanGate: the pure classifier that decides whether a blocked or exhausted run is waiting on a person, and says what the person should do.

// The blank line above keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/term"
)

// The fixed gate kinds. A gated run carries exactly one; only the kind (never the action
// text) may be typed into a pane.
const (
	GateKindNeedsSpec     = "needs-spec"
	GateKindExcludedLabel = "excluded-label"
	GateKindOutsideFocus  = "outside-focus"
	GateKindExhausted     = "exhausted"
	GateKindUnnamedBlock  = "unnamed-block"
	GateKindStrand        = "strand"
)

// ResearchAction is the needs-spec action text.
const ResearchAction = "request Research (web console or shachar-research)"

// GateSelection is the slice of the effective selection HumanGate needs.
//
// The gating rule: a named blocker is gated when it carries needs-spec (always, whatever
// the focus), or carries a label the effective selection will not dispatch, or — under a
// focus — lies outside every live drain. Under a focus every parking label is waived
// except no-auto (selection.ConsentLabels), and a no-auto blocker is additionally waived
// when it is in the Allowed set of the drain that CONTAINS it (per drain, never unioned).
//
// The caller's contract (not a call site): the focuses are the fleet's drains considered
// live this tick, and DrainOf maps a blocker id to the epic of the EARLIEST such drain whose
// membership contains it, using the membership rule resolveDrains applies — focusMemberSet,
// or the ceiling-resolved members (pulled-in blockers outside the subtree included, Above
// beads excluded) — then claimMembers earliest-wins. The caller computes it side-effect-free
// (resolveDrains journals and reports, so it is not itself callable at park time). A caller
// that cannot compute membership this tick must not classify: a nil DrainOf under a focus
// gates every named blocker as outside-focus.
type GateSelection struct {
	// ExcludeLabels are the lower-cased label tokens the effective selection will not dispatch.
	ExcludeLabels map[string]struct{}
	// Focused is true when any live drain exists.
	Focused bool
	// Allowed maps a focus epic to that drain's Focus.Allowed bead ids (per drain).
	Allowed map[string]map[string]struct{}
	// Epics are the live drains' distinct epics in journal order (first occurrence).
	Epics []string
	// DrainOf maps a blocker id to the epic of the earliest live drain containing it;
	// absent means outside every drain. Read only when Focused.
	DrainOf map[string]string
	// Labels maps a blocker id to the labels read from bd this tick.
	Labels map[string][]string
}

// EffectiveGateSelection builds the GateSelection for the live drains. With no focus the
// config's exclude labels apply (lower-cased only, as selection does); under any focus only
// selection.ConsentLabels remain excluded and Allowed is keyed per epic (two focuses on one
// epic merge, and Epics names that epic once, at its first occurrence). Inputs are never
// mutated and the result never aliases ConsentLabels or a Focus.Allowed slice. A nil
// drainOf means every named blocker is outside every drain.
func EffectiveGateSelection(cfg config.Selection, focuses []model.Focus,
	labels map[string][]string, drainOf map[string]string) GateSelection {
	sel := GateSelection{
		ExcludeLabels: map[string]struct{}{},
		Allowed:       map[string]map[string]struct{}{},
		DrainOf:       drainOf,
		Labels:        labels,
	}
	if len(focuses) == 0 {
		for _, l := range cfg.ExcludeLabels {
			sel.ExcludeLabels[strings.ToLower(l)] = struct{}{}
		}
		return sel
	}
	sel.Focused = true
	for l := range selection.ConsentLabels {
		sel.ExcludeLabels[l] = struct{}{}
	}
	for _, f := range focuses {
		set := sel.Allowed[f.Epic]
		if set == nil {
			set = map[string]struct{}{}
			sel.Allowed[f.Epic] = set
			sel.Epics = append(sel.Epics, f.Epic)
		}
		for _, id := range f.Allowed {
			set[id] = struct{}{}
		}
	}
	return sel
}

// exhaustedResume is the exhaustion remedy shared by the park comment and the human gate.
func exhaustedResume(run model.RunState) string {
	if run.Merged() && !run.BeadClosed {
		return "resolve the outstanding gate using the evidence on the goal bead; a merged run is not automatically revived"
	}
	return fmt.Sprintf("run `%s exhausted --run %s --clear`", config.Program, term.ScrubName(run.RunID))
}

// HumanGate reports whether the run is waiting on a person, the action to give them, the
// gated blocker ids (raw, sorted; nil when none) and the gate kind.
//
// Named blockers are run.BlockedBy minus molecule ids (the
// realBlockers rule), deduped, and only while run.Blocked; each is gated per GateSelection.
// An unnamed block (Blocked with no BlockedBy) and an exhausted run are gated too. Anything
// else — only drainable or molecule blockers — returns (false, "", nil, "").
//
// Kind precedence: needs-spec, excluded-label, outside-focus, strand, unnamed-block, exhausted.
//
// The action has two mutually exclusive forms, "; "-joined clauses. The BLOCKER-LEVEL form
// (used iff blockers is non-empty; run-level clauses are never included, even if exhausted)
// is the research request, one "remove the L label ..." clause per distinct gated label
// (with an allow suffix when a focus-waivable no-auto blocker sits inside a drain), and an
// outside-focus clause. It is what phg-park-path puts after "<ids> await a person: " and
// into the blocker-bead comment. The RUN-LEVEL form (blockers empty) is the exhausted remedy
// then blockedResume; it repeats parkComment's own resume clauses and MUST NOT be appended
// to parkComment. The action is never typed into a pane (only kind is). Its labels and the
// ids in its prose clauses, and the exhausted remedy's run id, pass through term.ScrubName;
// two parts do not. The allow suffix echoes each id raw inside its command, and is emitted
// only when every id matches safeAllowID (so it is dropped rather than scrubbed). The
// run-level form's blockedResume clause formats the run id raw in its strand and
// unnamed-block commands.
func HumanGate(run model.RunState, board model.Board, sel GateSelection) (gated bool, action string, blockers []string, kind string) {
	c := classifyBlockers(namedBlockers(run, board), sel)
	if len(c.gated) > 0 {
		return true, blockerAction(c, sel), c.gated, c.kind()
	}
	return runLevelGate(run)
}

// clauseSep joins the clauses of an action.
const clauseSep = "; "

// blockerClasses is what classifyBlockers found among a run's named blockers.
type blockerClasses struct {
	needsSpec []string            // gated ids carrying needs-spec
	outside   []string            // gated ids outside every live drain
	carriers  map[string][]string // gated whitespace-trimmed label -> gated ids carrying it
	gated     []string            // every gated id, raw, sorted; nil when none
}

// kind is the blocker-level gate kind, by precedence.
func (c blockerClasses) kind() string {
	switch {
	case len(c.needsSpec) > 0:
		return GateKindNeedsSpec
	case len(c.carriers) > 0:
		return GateKindExcludedLabel
	default:
		return GateKindOutsideFocus
	}
}

// namedBlockers applies the same molecule-ID filter as realBlockers, deduped
// in first-seen order, and only while run.Blocked.
func namedBlockers(run model.RunState, _ model.Board) []string {
	if !run.Blocked {
		return nil
	}
	var named []string
	for _, id := range run.BlockedBy {
		if slices.Contains(named, id) || selection.IsMoleculeID(id) {
			continue
		}
		named = append(named, id)
	}
	return named
}

// classifyBlockers classifies each named blocker per GateSelection.
func classifyBlockers(named []string, sel GateSelection) blockerClasses {
	c := blockerClasses{carriers: map[string][]string{}}
	for _, id := range named {
		if classifyBlocker(id, sel, &c) {
			c.gated = append(c.gated, id)
		}
	}
	sort.Strings(c.gated)
	return c
}

// classifyBlocker records one blocker's needs-spec, gated labels and outside-focus state in
// c, and reports whether the blocker is gated.
func classifyBlocker(id string, sel GateSelection, c *blockerClasses) bool {
	epic, inDrain := sel.DrainOf[id]
	waived := false
	if sel.Focused && inDrain {
		_, waived = sel.Allowed[epic][id]
	}
	needsSpec, gatedLabels := blockerLabels(sel.Labels[id], sel.ExcludeLabels, waived)
	if needsSpec {
		c.needsSpec = append(c.needsSpec, id)
	}
	for _, l := range gatedLabels {
		if !slices.Contains(c.carriers[l], id) {
			c.carriers[l] = append(c.carriers[l], id)
		}
	}
	outside := sel.Focused && !inDrain
	if outside {
		c.outside = append(c.outside, id)
	}
	return needsSpec || len(gatedLabels) > 0 || outside
}

// blockerLabels reports whether any label carries needs-spec, and the whitespace-trimmed
// raw labels (other than needs-spec ones) with a token in exclude; none when waived.
func blockerLabels(labels []string, exclude map[string]struct{}, waived bool) (needsSpec bool, gatedLabels []string) {
	for _, raw := range labels {
		l := strings.TrimSpace(raw)
		tokens := selection.LabelTokens(l)
		if _, ok := tokens[selection.NeedsSpecLabel]; ok {
			needsSpec = true
			continue
		}
		if !waived && anyToken(tokens, exclude) {
			gatedLabels = append(gatedLabels, l)
		}
	}
	return needsSpec, gatedLabels
}

// anyToken reports whether any of tokens is in set.
func anyToken(tokens, set map[string]struct{}) bool {
	for tok := range tokens {
		if _, ok := set[tok]; ok {
			return true
		}
	}
	return false
}

// blockerAction is the blocker-level action: the research request, one label clause per
// distinct gated label (sorted), then the outside-focus clause.
func blockerAction(c blockerClasses, sel GateSelection) string {
	var clauses []string
	if len(c.needsSpec) > 0 {
		clauses = append(clauses, ResearchAction)
	}
	labels := make([]string, 0, len(c.carriers))
	for l := range c.carriers {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	for _, l := range labels {
		clauses = append(clauses, labelClause(l, c.carriers[l], sel))
	}
	if len(c.outside) > 0 {
		clauses = append(clauses, outsideClause(c.outside, sel.Epics))
	}
	return strings.Join(clauses, clauseSep)
}

// labelClause is the "remove the L label" clause for the gated ids carrying label, with an
// allow suffix when the label needs consent under a focus and some carrier is in a drain.
func labelClause(label string, carriers []string, sel GateSelection) string {
	ids := slices.Clone(carriers)
	sort.Strings(ids)
	clause := "remove the " + term.ScrubName(label) + " label from " +
		term.ScrubName(strings.Join(ids, ", ")) + " or work it by hand"
	if !sel.Focused || !consentLabel(label) {
		return clause
	}
	var allow []string
	for _, id := range ids {
		if _, ok := sel.DrainOf[id]; ok {
			allow = append(allow, id)
		}
	}
	return clause + allowSuffix(allow)
}

// allowSuffix is the ", or allow it (...)" suffix for ids, or "" when there are none or any
// id fails beads.ValidID: such an id either holds a character that is not shell-inert or
// starts with '-', which `focus --allow` would read as an option.
func allowSuffix(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		if !beads.ValidID(id) {
			return ""
		}
		parts = append(parts, "--allow "+id)
	}
	return ", or allow it (" + config.Program + " focus " + strings.Join(parts, " ") + ")"
}

// outsideClause is the outside-focus clause naming the outside ids and the focused epics.
func outsideClause(outside, epics []string) string {
	ids := slices.Clone(outside)
	sort.Strings(ids)
	return "work " + term.ScrubName(strings.Join(ids, ", ")) +
		" by hand, or widen the focus (" + config.Program + " focus <epic-id>) or end it (" +
		config.Program + " focus --clear) — it lies outside every focused epic: " +
		term.ScrubName(strings.Join(epics, ", "))
}

// runLevelGate is the gate for a run with no gated named blocker: an exhausted run or an
// unnamed block (Blocked with no BlockedBy), whose action is the exhausted remedy then
// blockedResume; anything else is not gated.
func runLevelGate(run model.RunState) (gated bool, action string, blockers []string, kind string) {
	unnamed := run.Blocked && len(run.BlockedBy) == 0
	if !unnamed && !run.Exhausted {
		return false, "", nil, ""
	}
	var clauses []string
	if run.Exhausted {
		clauses = append(clauses, exhaustedResume(run))
	}
	if unnamed {
		clauses = append(clauses, blockedResume(run))
	}
	switch {
	case isStrand(run):
		kind = GateKindStrand
	case unnamed:
		kind = GateKindUnnamedBlock
	default:
		kind = GateKindExhausted
	}
	return true, strings.Join(clauses, clauseSep), nil, kind
}

// consentLabel reports whether any token of the label is one focus does not waive on its own.
func consentLabel(label string) bool {
	for tok := range selection.LabelTokens(label) {
		if _, ok := selection.ConsentLabels[tok]; ok {
			return true
		}
	}
	return false
}
