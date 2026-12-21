// Package selection decides which beads the scheduler may admit from drains.
// Structural and consent checks protect each focused selection. Transitional
// compatibility helpers support callers not yet migrated from legacy policy.
package selection

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

// MoleculeIDRE recognises an id `bd` mints for a molecule: the root, every
// step, and — because an arm's id extends its step's
// (tevel-mol-p4aw.pkg-client.merge) — every arm bonded at runtime. The `mol`
// segment is matched without requiring what follows it, so the truncated
// form a pane title's parse recovers (`tevel-mol`, its match stopping at the
// second hyphen) is recognised too.
//
// The character classes explicitly list U+0130 (LATIN CAPITAL LETTER I
// WITH DOT ABOVE) and U+0131 (LATIN SMALL LETTER DOTLESS I) alongside
// [A-Za-z]/[A-Za-z0-9_] — named by code point rather than typed as glyphs,
// since both render close enough to ASCII 'I'/'i' to be untrustworthy in
// source. Go RE2's (?i) uses Unicode simple-fold orbits, which do not
// contain either — measured for these two code points, so listing them
// explicitly closes that gap. What is measured is those two code points
// plus the hand-picked fold-adjacent corpus in
// the selection package's fold-adjacent corpus tests, NOT a
// sweep of the code space: nothing here is claimed about code points
// outside that corpus, in either direction.
//
// FEED THIS A STRIPPED ID. The trailing (?:[-.]|$) leans on RE2's $, which is
// end-of-text, not just before a final newline, so the raw id
// "a-mol\n" does not match. Do not close that by changing the pattern: the strip is the real
// invariant, and a stripped id cannot end in a newline (strings.TrimSpace trims
// unicode.IsSpace, which includes it). IsMoleculeID below strips before
// matching; this variable is exported, so a caller that matches an unstripped
// id reopens that gap silently.
var MoleculeIDRE = regexp.MustCompile(`(?i)^[A-Za-z\x{130}\x{131}][A-Za-z0-9_\x{130}\x{131}]*-mol(?:[-.]|$)`)

// MoleculeIssueType is the issue_type of a molecule root.
const MoleculeIssueType = "molecule"

// EpicIssueType is the issue_type of an epic — a container for other beads,
// never work a pane can finish. ONLY issue_type counts: plenty of ordinary
// tasks carry a literal "epic" label (tevel-298v.8 is labelled
// auto:true,epic,infra,minecraft) and those are real work.
const EpicIssueType = "epic"

// DeployLabel marks a deploy bead — a bead Build/direct files for the
// shachar-deploy skill. The scheduler admits it under the ordinary gates and
// starts it through Build, which hands it to shachar-deploy. It is skipped
// only when its deploy_run metadata names a run in the active-run set the
// scheduler passes in (Options.ExcludeIDs); a value naming no active
// scheduler run (e.g. a goal-bead stamp from a human session) is no owner and
// the ordinary gates decide the bead. A human-filed deploy bead is therefore
// never owned, and neither is one filed by another host's scheduler run (the
// active-run set is this machine's board); Build files every deploy bead it is
// about to run itself `no-auto` until its deploy run ends, and that parking
// label is what holds it.
const DeployLabel = "deploy"

// ownedDeployFormat is the rejection for a deploy bead an active run owns.
// The id is printed with %s, not %q: it is only ever emitted when byte-equal
// to an active run id from the scheduler's own journal.
const ownedDeployFormat = "deploy bead owned by active run %s"

// ownedDeployReason returns the rejection for a deploy bead whose DeployRun is
// in taken (the active scheduler run ids), or "" — a non-deploy bead, no
// owner, or a deploy_run naming no active scheduler run (such as a goal-bead
// stamp from a human session, which matches nothing in taken).
func ownedDeployReason(c Candidate, taken map[string]struct{}) string {
	if c.DeployRun == "" || !IsDeployBead(c) {
		return ""
	}
	if _, ok := taken[c.DeployRun]; !ok {
		return ""
	}
	return fmt.Sprintf(ownedDeployFormat, c.DeployRun)
}

// proseBlockedFormat is the refusal for a bead whose prerequisites are
// recorded only in prose. The ids are tracker ids and %q-quoted like every
// bead-controlled value.
const proseBlockedFormat = "names unfinished prerequisite(s) %q in its description with no blocking dependency on them — add each with bd dep add"

// proseBlockedReason returns the refusal for c's prose-only prerequisites, or "".
func proseBlockedReason(c Candidate) string {
	if len(c.ProseBlockers) == 0 {
		return ""
	}
	return fmt.Sprintf(proseBlockedFormat, c.ProseBlockers)
}

// Every reason about an epic opens with this, so the vocabulary a tick
// reports is spelled in one place.
const epicPrefix = "is an epic"

// Reason an ordinary (non-epic-context) structural veto gives for an epic.
const epicStructuralReason = epicPrefix + " — a container, not work one pane can finish"

// Shared with epicAdmissionBlock in epic.go, so the reason
// EpicAdmitsChildren surfaces for a molecule-parented epic matches the one
// StructuralVeto gives an ordinary molecule bead.
const moleculeStructuralReason = "is part of a molecule — the pane running that workflow owns its steps"

// Candidate is a bead that survived every filter, ready to be claimed.
type Candidate struct {
	BeadID    string
	Title     string
	Priority  int
	Labels    []string
	Status    string
	IssueType string
	CreatedAt string
	Parent    string
	// DeployRun is the run that filed this deploy bead (beads.Record.DeployRun); "" for none.
	DeployRun string
	// ProseBlockers are the unfinished prerequisites this bead's description
	// names with no blocking dependency (Options.ProseBlockers); non-empty
	// means the bead is not ready. Never set by ParseBead.
	ProseBlockers []string
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
	// Promoted marks a bead queued because its parent epic was admitted, not
	// because it carries the opt-in label itself.
	Promoted bool
	// FocusEpic is the focused epic whose drain selected or withheld this bead; empty outside the focused pass.
	FocusEpic string
	// TargetDefaultBranch is true when selected from a FocusScope whose epic
	// integration has already landed (FocusScope.Integrated == true), so the
	// run branches from and targets the default branch rather than epic/<id>.
	TargetDefaultBranch bool
	// Workflow is the workflow a run started from this candidate executes:
	// empty means Build, events.WorkflowResearch a research request the
	// scheduler is dispatching. Selection never sets it; the research
	// dispatch does, and the start path carries it into the run's claim.
	Workflow string
	// ExternalRef is the bead's external tracker reference (e.g. "PROJ-123");
	// empty for none. ParseBead copies it from beads.Record.ExternalRef.
	ExternalRef string
}

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// band preserves legacy ordering for the externally referenced Promoted field.
// Focused and drain selection never marks candidates promoted.
func (c Candidate) band() int {
	if c.Priority == 0 {
		return 0
	}
	if c.Promoted {
		return 1
	}
	return 2
}

// less orders two candidates by the stack-rank tuple (band, priority,
// created_at, bead_id). String components
// compare by Go's native byte order, which equals code-point order for valid
// UTF-8.
func (c Candidate) less(other Candidate) bool {
	if cb, ob := c.band(), other.band(); cb != ob {
		return cb < ob
	}
	if c.Priority != other.Priority {
		return c.Priority < other.Priority
	}
	if c.CreatedAt != other.CreatedAt {
		return c.CreatedAt < other.CreatedAt
	}
	return c.BeadID < other.BeadID
}

// Rejection is why one bead was not queued.
type Rejection struct {
	BeadID string
	Reason string
}

// Selection is a batch split into ordered candidates and explained
// rejections.
type Selection struct {
	Candidates []Candidate
	Rejections []Rejection
	// NeedsConsent holds focused beads held back only because a person has
	// not cleared them by name.
	NeedsConsent []Candidate
}

// ParseBead normalises one decoded `bd --json` record into a Candidate. An
// absent or null priority is 99 (the lowest); absent labels are nil.
func ParseBead(raw beads.Record) Candidate {
	priority := 99
	if raw.Priority != nil {
		priority = *raw.Priority
	}
	return Candidate{
		BeadID:      raw.ID,
		Title:       raw.Title,
		Priority:    priority,
		Labels:      append([]string(nil), raw.Labels...),
		Status:      raw.Status,
		IssueType:   raw.IssueType,
		CreatedAt:   raw.CreatedAt,
		Parent:      raw.Parent,
		DeployRun:   raw.DeployRun(),
		ExternalRef: strings.TrimSpace(raw.ExternalRef),
	}
}

// IsMoleculeID reports whether this id is one `bd` minted for a molecule.
//
// Covers the root, every step, and — because an arm's id extends its
// step's (tevel-mol-p4aw.pkg-client.merge) — every arm bonded at runtime.
func IsMoleculeID(beadID string) bool {
	return MoleculeIDRE.MatchString(strings.TrimSpace(beadID))
}

// IsMolecule reports whether this bead is part of a `bd` molecule — a run
// some pane already owns.
//
// Three independent tells, any of which is enough: the "molecule"
// issue_type of a poured root, a molecule-shaped id, or a molecule-shaped
// parent (which catches anything hung off a molecule under an id `bd` did
// not mint itself).
func IsMolecule(c Candidate) bool {
	return strings.ToLower(strings.TrimSpace(c.IssueType)) == MoleculeIssueType ||
		IsMoleculeID(c.BeadID) ||
		IsMoleculeID(c.Parent)
}

// IsEpic reports whether this bead is a container `bd` calls an epic.
//
// ONLY issue_type counts. A literal "epic" *label* does not and must never
// be read as one: ordinary tasks carry it as a topic tag (see
// EpicIssueType), and treating those as containers would refuse real work
// the fleet is supposed to pick up.
func IsEpic(c Candidate) bool {
	return strings.ToLower(strings.TrimSpace(c.IssueType)) == EpicIssueType
}

// LabelTokens returns a label and, for dimension:value state labels, its
// value.
//
// `bd set-state x mode=degraded` writes "mode:degraded"; the scheduler
// should honour an excluded *value* regardless of which dimension carries
// it. A persona label (PersonaLabelPrefix) is a data label and yields no
// token at all, so it admits, parks, asks consent and trips a guardrail by
// neither its dimension nor its value.
func LabelTokens(label string) map[string]struct{} {
	if isPersonaLabel(label) {
		return map[string]struct{}{}
	}
	lowered := strings.ToLower(strings.TrimSpace(label))
	tokens := map[string]struct{}{}
	if lowered != "" {
		tokens[lowered] = struct{}{}
	}
	if strings.Contains(lowered, ":") {
		dimension, value, _ := strings.Cut(lowered, ":")
		if v := strings.TrimSpace(value); v != "" {
			tokens[v] = struct{}{}
		}
		if d := strings.TrimSpace(dimension); d != "" {
			tokens[d] = struct{}{}
		}
	}
	return tokens
}

// ControlBearingLabels returns, sorted and de-duplicated, every label that
// still carries a control character once its surrounding whitespace is
// trimmed: a Unicode Cc code point (C0, DEL, C1) or a line/paragraph
// separator (U+2028, U+2029).
//
// strings.TrimSpace removes only Unicode White_Space from the edges, so a
// label such as "security\x1c" keeps its U+001C and its LabelTokens no
// longer equal "security" — a trim that folded U+001C-1F
// away would let this label match a guardrail. The transitional epic-close
// policy fails closed on such labels (tevel-m9zu6.178).
func ControlBearingLabels(labels []string) []string {
	seen := map[string]struct{}{}
	for _, label := range labels {
		if strings.IndexFunc(strings.TrimSpace(label), isLabelControl) >= 0 {
			seen[label] = struct{}{}
		}
	}
	return sortedKeys(seen)
}

// isLabelControl is ControlBearingLabels' rune class.
func isLabelControl(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
}

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// DomainLabel renders "domain" + "rust" -> "domain:rust" — the label
// `bd set-state` writes.
func DomainLabel(dimension, domain string) string {
	return strings.ToLower(strings.TrimSpace(dimension)) + ":" + strings.ToLower(strings.TrimSpace(domain))
}

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// MatchesDomain reports whether this bead belongs to domain, however it
// happens to be tagged.
//
// Two spellings count, both case-insensitively: the dimension:value pair
// `bd set-state <id> domain=infra` writes, and the bare topic label people
// actually put on beads by hand (infra, asherah). Requiring the pair made a
// tab named "Infra" skip every bead labelled plain "infra", which is how the
// backlog is overwhelmingly tagged.
//
// Another *dimension* carrying the same value (team:rust) still does not
// count — that is somebody else's axis, not a way of naming this domain.
// A persona label never counts (PersonaLabelPrefix).
func MatchesDomain(c Candidate, dimension, domain string) bool {
	pair := DomainLabel(dimension, domain)
	bare := strings.ToLower(strings.TrimSpace(domain))
	for _, label := range c.Labels {
		if isPersonaLabel(label) {
			continue
		}
		lowered := strings.ToLower(strings.TrimSpace(label))
		if lowered == pair || lowered == bare {
			return true
		}
	}
	return false
}

// IsDeployBead reports whether this bead carries the deploy label — bare,
// or either half of a dimension:value label (LabelTokens). Exact token only.
func IsDeployBead(c Candidate) bool {
	for _, label := range c.Labels {
		if _, ok := LabelTokens(label)[DeployLabel]; ok {
			return true
		}
	}
	return false
}

// EpicNess is StructuralVeto's epic-ness mode, so a call site names the mode
// (StructuralVeto(epic, EpicNessAside)) rather than passing a bare bool whose
// meaning only the signature knows. One bool does not earn an options struct,
// so it gets a named type instead.
type EpicNess bool

const (
	// EpicNessApplies is the plain form: an epic is refused as a container.
	EpicNessApplies EpicNess = false
	// EpicNessAside drops the epic tell and nothing else.
	EpicNessAside EpicNess = true
)

// StructuralVeto returns the refusals that take no configuration and admit
// no exception, or "" if none applies.
//
// Each is a statement about what a bead *is* rather than about policy,
// which is why none has a config knob: a molecule step belongs to the run
// that poured it, an epic is a container, not work one pane can finish.
// Only molecule and epic are structural. A deploy bead is not structural; a
// deploy-labelled epic's refusal to admit children lives in
// epicAdmissionBlock (epic.go).
//
// EpicNessAside drops the epic tell and nothing else — the mode
// EpicAdmitsChildren needs, since asking "would this epic have passed but
// for being an epic?" through the plain form would refuse every epic
// tautologically. It is a *mode* rather than a second list so that a
// structural tell added later applies to both callers; two hand-kept lists
// would silently diverge.
func StructuralVeto(c Candidate, epicNess EpicNess) string {
	if IsMolecule(c) {
		return moleculeStructuralReason
	}
	if epicNess == EpicNessApplies && IsEpic(c) {
		return epicStructuralReason
	}
	return ""
}

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// Cutoff is the priority level a selection runs under, and whose it is.
// Domain is non-empty when the level was stated for that fleet by
// `attach --max-priority`, and empty for [selection] max_priority.
type Cutoff struct {
	Level  int
	Domain string
}

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// GlobalCutoff is [selection] max_priority as a Cutoff, and the way to read
// that level: every veto takes a Cutoff, and EffectiveCutoff is the one place
// a fleet's own level replaces it.
func GlobalCutoff(cfg config.Selection) Cutoff { return Cutoff{Level: cfg.MaxPriority} }

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// EffectiveCutoff is the cutoff a fleet's selection runs under: its own level
// (`attach --max-priority`) when it states one, named for domain, else global.
// Status reports still use it. An own level with no domain keeps the global
// wording, as Cutoff.reason has no fleet to name.
func EffectiveCutoff(global Cutoff, domain string, own *int) Cutoff {
	if own == nil {
		return global
	}
	return Cutoff{Level: *own, Domain: domain}
}

// Own reports whether k names a fleet (a non-empty Domain).
func (k Cutoff) Own() bool { return k.Domain != "" }

// reason is the rejection wording; the global form is unqualified, and a fleet's own names that fleet.
func (k Cutoff) reason(priority int) string {
	if k.Domain == "" {
		return fmt.Sprintf("priority %d is below the cutoff p%d", priority, k.Level)
	}
	return fmt.Sprintf("priority %d is below the %s cutoff p%d", priority, k.Domain, k.Level)
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// lowerSet builds the lower-cased set of items. The policy veto builds one
// three times (allowed statuses, excluded labels, include labels), so the
// builder gets a name instead of being written out at each site.
//
// strings.ToLower is the fold, the same one every other label and status
// comparison in this file applies to its other side, so both sides of a
// compare agree.
func lowerSet(items []string) map[string]struct{} {
	out := make(map[string]struct{}, len(items))
	for _, item := range items {
		out[strings.ToLower(item)] = struct{}{}
	}
	return out
}

// intersect returns the sorted intersection of a and b.
func intersect(a, b map[string]struct{}) []string {
	out := []string{}
	for k := range a {
		if _, ok := b[k]; ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// intersects reports whether a and b share a member — the membership question on its own,
// without materialising the intersection the caller does not look at.
func intersects(a, b map[string]struct{}) bool {
	for k := range a {
		if _, ok := b[k]; ok {
			return true
		}
	}
	return false
}

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// policyVeto preserves legacy epic-close eligibility only.
func policyVeto(c Candidate, cfg config.Selection, domain string, k Cutoff) string {
	allowed := lowerSet(cfg.AllowedStatuses)
	if _, ok := allowed[strings.ToLower(c.Status)]; !ok {
		return fmt.Sprintf("status %q is not in %q", c.Status, sortedKeys(allowed))
	}

	if reason := legacyLabelVeto(c.Labels, cfg); reason != "" {
		return reason
	}
	if cfg.RequireDomain && domain != "" && !MatchesDomain(c, cfg.DomainDimension, domain) {
		wanted := DomainLabel(cfg.DomainDimension, domain)
		return fmt.Sprintf("missing the domain label %q (or a bare %q)", wanted, strings.ToLower(strings.TrimSpace(domain)))
	}

	if c.Priority > k.Level {
		return k.reason(c.Priority)
	}

	return ""
}

// legacyLabelVeto evaluates epic-close label rules in their original order.
func legacyLabelVeto(labels []string, cfg config.Selection) string {
	tokens := map[string]struct{}{}
	for _, label := range labels {
		for t := range LabelTokens(label) {
			tokens[t] = struct{}{}
		}
	}

	excluded := lowerSet(cfg.ExcludeLabels)
	if blocking := intersect(tokens, excluded); len(blocking) > 0 {
		return fmt.Sprintf("excluded by label(s) %q", blocking)
	}

	// After the configured exclusions, so a label an operator excluded by
	// name still reports as that exclusion.
	if bad := ControlBearingLabels(labels); len(bad) > 0 {
		return fmt.Sprintf("label(s) %q carry a control character, so no label rule can be judged against them", bad)
	}

	include := lowerSet(cfg.IncludeLabels)
	if len(include) > 0 && !intersects(tokens, include) {
		return fmt.Sprintf("missing an opt-in label (one of %q)", sortedKeys(include))
	}
	return ""
}
