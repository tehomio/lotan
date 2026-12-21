package defects

import (
	"sort"
	"strconv"
	"strings"
)

// Guardrail tiers.
const (
	// Tier1 guardrails ship inside the autonomous fix PR.
	Tier1 = 1
	// Tier2 guardrails are factory-level, in a separate human-gated PR that is
	// never auto-merged.
	Tier2 = 2
)

// Tier2MinEscapes is the same-class or same-epic escape count that makes a
// non-P0/P1 defect eligible for a Tier-2 guardrail.
const Tier2MinEscapes = 2

// EscapeRecord is one confirmed escaped defect.
type EscapeRecord struct {
	DefectID    string
	Severity    Severity
	EscapeClass string
	OriginEpic  string
}

// GuardrailInput is the defect being retro'd and the prior confirmed escapes
// (any order; the current defect, matched by DefectID, is not double-counted).
type GuardrailInput struct {
	Current EscapeRecord
	Prior   []EscapeRecord
}

// Tier2Decision is the Tier-2 eligibility verdict.
type Tier2Decision struct {
	Eligible bool
	// Reason is the stable tier2_trigger_reason: "severity:p0", "severity:p1",
	// "class:<n>" or "epic:<n>"; empty when not eligible.
	Reason         string
	SameClassCount int
	SameEpicCount  int
}

// Tier2Eligibility reports whether a Tier-2 factory guardrail may be proposed:
// the defect is P0/P1, or at least two escapes (counting this one) share its
// escape class or its originating epic.
func Tier2Eligibility(in GuardrailInput) Tier2Decision {
	cur := in.Current
	d := Tier2Decision{SameClassCount: 1, SameEpicCount: 1}
	seen := map[string]struct{}{cur.DefectID: {}}
	for _, p := range in.Prior {
		if _, dup := seen[p.DefectID]; dup && p.DefectID != "" {
			continue
		}
		seen[p.DefectID] = struct{}{}
		if cur.EscapeClass != "" && p.EscapeClass == cur.EscapeClass {
			d.SameClassCount++
		}
		if cur.OriginEpic != "" && p.OriginEpic == cur.OriginEpic {
			d.SameEpicCount++
		}
	}
	switch {
	case cur.Severity == SeverityP0 || cur.Severity == SeverityP1:
		d.Eligible, d.Reason = true, "severity:"+string(cur.Severity)
	case d.SameClassCount >= Tier2MinEscapes && cur.EscapeClass != "":
		d.Eligible, d.Reason = true, "class:"+strconv.Itoa(d.SameClassCount)
	case d.SameEpicCount >= Tier2MinEscapes && cur.OriginEpic != "":
		d.Eligible, d.Reason = true, "epic:"+strconv.Itoa(d.SameEpicCount)
	}
	return d
}

// GuardrailKind is the kind of change a guardrail proposal makes.
type GuardrailKind string

// Guardrail kinds. Test, lint, qa-probe and ci-rule are deterministic checks;
// spec is documentation of the contract; skill and persona are prompt edits.
const (
	KindTest    GuardrailKind = "test"
	KindLint    GuardrailKind = "lint"
	KindQAProbe GuardrailKind = "qa-probe"
	KindCIRule  GuardrailKind = "ci-rule"
	KindSpec    GuardrailKind = "spec"
	KindSkill   GuardrailKind = "skill"
	KindPersona GuardrailKind = "persona"
)

// Valid reports whether k is a known kind.
func (k GuardrailKind) Valid() bool { return k.rank() >= 0 }

// Deterministic reports whether k is a mechanical check rather than prose.
func (k GuardrailKind) Deterministic() bool { return k.rank() == 0 }

func (k GuardrailKind) rank() int {
	switch k {
	case KindTest, KindLint, KindQAProbe, KindCIRule:
		return 0
	case KindSpec:
		return 1
	case KindSkill, KindPersona:
		return 2
	}
	return -1
}

// GuardrailProposal is one proposed guardrail of a retro.
type GuardrailProposal struct {
	Tier       int           `json:"tier"`
	Kind       GuardrailKind `json:"kind"`
	TargetPath string        `json:"target_path"`
	Rationale  string        `json:"rationale"`
}

// SelectGuardrails returns the proposals a retro may act on, deterministic
// checks first. Tier-2 proposals are dropped unless the decision is eligible,
// and a prompt-edit (skill/persona) Tier-2 proposal is dropped whenever a
// deterministic Tier-2 proposal exists. Relative order within a rank is kept.
func SelectGuardrails(proposals []GuardrailProposal, d Tier2Decision) []GuardrailProposal {
	var tier2Deterministic bool
	for _, p := range proposals {
		if p.Tier == Tier2 && p.Kind.Deterministic() {
			tier2Deterministic = true
		}
	}
	out := make([]GuardrailProposal, 0, len(proposals))
	for _, p := range proposals {
		if p.Tier == Tier2 && (!d.Eligible || (tier2Deterministic && p.Kind.rank() == 2)) {
			continue
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Kind.rank() < out[j].Kind.rank() })
	return out
}

// RequiresSkillEval reports whether any proposal edits a skill or workflow, so
// `lotan skill eval` must pass before the Tier-2 PR is opened.
func RequiresSkillEval(proposals []GuardrailProposal) bool {
	for _, p := range proposals {
		path := strings.TrimPrefix(p.TargetPath, "./")
		if p.Kind == KindSkill || strings.HasPrefix(path, ".lotan/skills/") || strings.HasPrefix(path, ".lotan/workflows/") {
			return true
		}
	}
	return false
}
