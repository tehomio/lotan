// Package contextstd holds the versioned standards every repository context
// file (AGENTS.md and harness entrypoints, .agents/docs/**) is audited
// against, the repository instruction budget (.agents/instruction-budget.toml)
// and the schema of a context evals file. The built-in manifest
// (standards.toml) is embedded in the binary and cites source IDs that are
// hydrated from internal/researchstd; a repository may tighten it with
// .agents/context-standards.toml but never relax a locked rule. Nothing here
// runs a model or the network: the package parses, validates and merges data.
package contextstd

import (
	"slices"

	"github.com/tehomio/lotan/internal/researchstd"
)

// Schema and version constants of the manifest.
const (
	// SchemaVersion is the only manifest schema_version this build reads.
	SchemaVersion = 1
	// OverlayRel is the repo-relative path of the optional overlay.
	OverlayRel = ".agents/context-standards.toml"
	// BudgetRel is the repo-relative path of the optional instruction budget.
	BudgetRel = ".agents/instruction-budget.toml"
	// HardMaxEntrypointLines and HardMaxEntrypointBytes are the built-in
	// maxima; an overlay may tighten them but never relax them.
	HardMaxEntrypointLines = 150
	HardMaxEntrypointBytes = 8192
)

// Rule modes, severities, scopes, overlay checks and override actions.
const (
	ModeMachine = "machine"
	ModeRubric  = "rubric"

	SeverityError   = "error"
	SeverityWarning = "warning"

	// ScopeOwned is a Shachar-owned repository (.shachar/ or .agents/docs/
	// present); ScopeStandalone is any other repository.
	ScopeOwned      = "owned"
	ScopeStandalone = "standalone"

	CheckRegexForbid  = "regex-forbid"
	CheckRegexRequire = "regex-require"

	ActionSuppress = "suppress"
	ActionWarn     = "warn"
	ActionError    = "error"
)

// Standards is the merged manifest: the built-in one, or the built-in one
// with a repository overlay applied.
type Standards struct {
	SchemaVersion    int    `toml:"schema_version" json:"schema_version"`
	StandardsVersion string `toml:"standards_version" json:"standards_version"`
	Limits           Limits `toml:"limits" json:"limits"`
	// Sources are the researchstd sources the rules cite, in catalog order,
	// followed by any sources an overlay added.
	Sources []Source `toml:"-" json:"sources"`
	Rules   []Rule   `toml:"rules" json:"rules"`
	// Overrides are the overlay overrides that were applied, for the report.
	Overrides []Override `toml:"-" json:"overrides,omitempty"`
	// Overlay names the overlay file that was merged; empty for the built-in.
	Overlay string `toml:"-" json:"overlay,omitempty"`
}

// Limits are the numeric limits. The max_* values are hard (only ever
// tightened by an overlay); target_* are advisory and only produce warnings.
type Limits struct {
	MaxEntrypointLines       int     `toml:"max_entrypoint_lines" json:"max_entrypoint_lines"`
	TargetEntrypointLinesMax int     `toml:"target_entrypoint_lines_max" json:"target_entrypoint_lines_max"`
	MaxEntrypointBytes       int     `toml:"max_entrypoint_bytes" json:"max_entrypoint_bytes"`
	MaxAgentDocLines         int     `toml:"max_agent_doc_lines" json:"max_agent_doc_lines"`
	MaxAlwaysLoadedBytes     int     `toml:"max_always_loaded_bytes" json:"max_always_loaded_bytes"`
	MaxReferenceHops         int     `toml:"max_reference_hops" json:"max_reference_hops"`
	MaxDocJaccard            float64 `toml:"max_doc_jaccard" json:"max_doc_jaccard"`
	MaxFileBytes             int     `toml:"max_file_bytes" json:"max_file_bytes"`
}

// Source is one cited reference. Built-in citations are hydrated from
// researchstd and carry its provenance; overlay-added sources carry only
// their own fields.
type Source struct {
	ID         string `toml:"id" json:"id"`
	Org        string `toml:"org" json:"org"`
	Title      string `toml:"title" json:"title"`
	Year       int    `toml:"year" json:"year"`
	Ref        string `toml:"ref" json:"ref"`
	ReviewedAt string `toml:"-" json:"reviewed_at,omitempty"`
	Status     string `toml:"-" json:"status,omitempty"`
}

// Rule is one standard. Machine rules are checked deterministically;
// rubric rules are criteria exported for a model-assisted audit.
type Rule struct {
	ID        string            `toml:"id" json:"id"`
	Category  string            `toml:"category" json:"category"`
	Mode      string            `toml:"mode" json:"mode"`
	Severity  string            `toml:"severity" json:"severity"`
	Locked    bool              `toml:"locked" json:"locked"`
	AppliesTo []string          `toml:"applies_to" json:"applies_to"`
	Summary   string            `toml:"summary" json:"summary"`
	Rationale string            `toml:"rationale" json:"rationale"`
	Sources   []string          `toml:"sources" json:"sources"`
	Check     string            `toml:"check" json:"check,omitempty"`
	Params    map[string]string `toml:"params" json:"params,omitempty"`
	// Suppressed is set by an overlay override; the rule stays listed so the
	// manifest shows what was switched off.
	Suppressed bool `toml:"-" json:"suppressed,omitempty"`
}

// AppliesToScope reports whether the rule covers scope (ScopeOwned or
// ScopeStandalone).
func (r Rule) AppliesToScope(scope string) bool {
	return slices.Contains(r.AppliesTo, scope)
}

// Override is an overlay's change to one existing rule.
type Override struct {
	ID     string `toml:"id" json:"id"`
	Action string `toml:"action" json:"action"`
	Reason string `toml:"reason" json:"reason"`
}

// Rule returns the rule with id.
func (s *Standards) Rule(id string) (Rule, bool) {
	for _, r := range s.Rules {
		if r.ID == id {
			return r, true
		}
	}
	return Rule{}, false
}

// Rubrics returns the active (not suppressed) rubric criteria.
func (s *Standards) Rubrics() []Rule {
	var out []Rule
	for _, r := range s.Rules {
		if r.Mode == ModeRubric && !r.Suppressed {
			out = append(out, r)
		}
	}
	return out
}

// Suite describes the manifest's active rules and their citations to
// researchstd.Check.
func (s *Standards) Suite() researchstd.DomainSuite {
	suite := researchstd.DomainSuite{
		Domain:           researchstd.DomainContext,
		SchemaVersion:    s.SchemaVersion,
		StandardsVersion: s.StandardsVersion,
	}
	for _, r := range s.Rules {
		if r.Suppressed {
			continue
		}
		suite.Rules = append(suite.Rules, researchstd.RuleCitation{ID: r.ID, Sources: slices.Clone(r.Sources)})
	}
	return suite
}

// InstructionBudget is the parsed .agents/instruction-budget.toml: per-file
// byte ceilings keyed by repo-relative slash path.
type InstructionBudget struct {
	Files map[string]int `toml:"files" json:"files"`
}

// Ceiling returns the byte ceiling of the repo-relative path rel.
func (b *InstructionBudget) Ceiling(rel string) (int, bool) {
	if b == nil {
		return 0, false
	}
	c, ok := b.Files[rel]
	return c, ok
}
