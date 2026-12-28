// Package specstd holds the versioned standards every OpenSpec behavioral
// specification (openspec/specs/**/spec.md) and domain README is audited
// against. The built-in manifest (standards.toml) is embedded in the binary
// and cites source IDs hydrated from internal/researchstd; a repository may
// tighten it with .agents/spec-standards.toml (tightening limits, promoting or
// suppressing unlocked warnings, and customizing waiver_categories) but never
// relax a locked rule. Nothing here runs a model or the network: the package
// parses, validates and merges data.
package specstd

import (
	"slices"

	"github.com/tehomio/lotan/internal/researchstd"
)

// Schema and version constants of the manifest.
const (
	// SchemaVersion is the only manifest schema_version this build reads.
	SchemaVersion = 1
	// OverlayRel is the repo-relative path of the optional overlay.
	OverlayRel = ".agents/spec-standards.toml"
)

// Rule modes, severities, overlay checks and override actions.
const (
	ModeMachine = "machine"
	ModeRubric  = "rubric"

	SeverityError   = "error"
	SeverityWarning = "warning"

	CheckRegexForbid  = "regex-forbid"
	CheckRegexRequire = "regex-require"

	ActionSuppress = "suppress"
	ActionWarn     = "warn"
	ActionError    = "error"
)

// Standards is the merged manifest: the built-in one, or the built-in one
// with a repository overlay applied.
type Standards struct {
	SchemaVersion    int      `toml:"schema_version" json:"schema_version"`
	StandardsVersion string   `toml:"standards_version" json:"standards_version"`
	WaiverCategories []string `toml:"waiver_categories" json:"waiver_categories"`
	Limits           Limits   `toml:"limits" json:"limits"`
	// Sources are the researchstd sources the rules cite, in catalog order,
	// followed by any sources an overlay added.
	Sources []Source `toml:"-" json:"sources"`
	Rules   []Rule   `toml:"rules" json:"rules"`
	// Overrides are the overlay overrides that were applied, for the report.
	Overrides []Override `toml:"-" json:"overrides,omitempty"`
	// Overlay names the overlay file that was merged; empty for the built-in.
	Overlay string `toml:"-" json:"overlay,omitempty"`
}

// Limits are the numeric limits enforced on OpenSpec files. Overlays may
// tighten upper bounds downward and min_path_depth upward, but never loosen
// them or set non-positive values.
type Limits struct {
	MinPathDepth           int `toml:"min_path_depth" json:"min_path_depth"`
	MaxPathDepth           int `toml:"max_path_depth" json:"max_path_depth"`
	MaxSpecLines           int `toml:"max_spec_lines" json:"max_spec_lines"`
	MaxRequirementsPerSpec int `toml:"max_requirements_per_spec" json:"max_requirements_per_spec"`
	MaxRequirementChars    int `toml:"max_requirement_chars" json:"max_requirement_chars"`
	MaxReadmeBytes         int `toml:"max_readme_bytes" json:"max_readme_bytes"`
	MaxFileBytes           int `toml:"max_file_bytes" json:"max_file_bytes"`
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
	Summary   string            `toml:"summary" json:"summary"`
	Rationale string            `toml:"rationale" json:"rationale"`
	Sources   []string          `toml:"sources" json:"sources"`
	Check     string            `toml:"check" json:"check,omitempty"`
	Params    map[string]string `toml:"params" json:"params,omitempty"`
	// Suppressed is set by an overlay override; the rule stays listed so the
	// manifest shows what was switched off.
	Suppressed bool `toml:"-" json:"suppressed,omitempty"`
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
		Domain:           researchstd.DomainSpec,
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
