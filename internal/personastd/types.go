// Package personastd holds the versioned standards every Shachar persona is
// audited against and the shared evals/evals.json schema of a persona. The
// built-in manifest (standards.toml) is embedded in the binary; a repository
// may tighten it with .agents/persona-standards.toml. Nothing here runs a
// model or the network: the package parses, validates and merges data.
package personastd

// Schema and version constants of the manifest.
const (
	// SchemaVersion is the only manifest schema_version this build reads.
	SchemaVersion = 1
	// OverlayRel is the repo-relative path of the optional overlay.
	OverlayRel = ".agents/persona-standards.toml"
	// HardMaxDescriptionChars and HardMaxBodyLines are the built-in maxima;
	// an overlay may tighten them but never relax them.
	HardMaxDescriptionChars = 500
	HardMaxBodyLines        = 200
)

// Rule modes, severities and categories.
const (
	ModeMachine = "machine"
	ModeRubric  = "rubric"

	SeverityError   = "error"
	SeverityWarning = "warning"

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
	SchemaVersion    int        `toml:"schema_version" json:"schema_version"`
	StandardsVersion string     `toml:"standards_version" json:"standards_version"`
	Limits           Limits     `toml:"limits" json:"limits"`
	Structure        Structure  `toml:"structure" json:"structure"`
	Escalation       Escalation `toml:"escalation" json:"escalation"`
	Sources          []Source   `toml:"sources" json:"sources"`
	Rules            []Rule     `toml:"rules" json:"rules"`
	// Overrides are the overlay overrides that were applied, for the report.
	Overrides []Override `toml:"-" json:"overrides,omitempty"`
	// Overlay names the overlay file that was merged; empty for the built-in.
	Overlay string `toml:"-" json:"overlay,omitempty"`
}

// Limits are the numeric limits. The max_* values are hard; target_* are
// advisory and only ever produce warnings. MaxPersonaFiles is the roster cap;
// zero means unlimited.
type Limits struct {
	MaxDescriptionChars       int     `toml:"max_description_chars" json:"max_description_chars"`
	TargetDescriptionCharsMax int     `toml:"target_description_chars_max" json:"target_description_chars_max"`
	MaxBodyLines              int     `toml:"max_body_lines" json:"max_body_lines"`
	TargetBodyLinesMax        int     `toml:"target_body_lines_max" json:"target_body_lines_max"`
	MaxPersonaFiles           int     `toml:"max_persona_files" json:"max_persona_files"`
	MaxSiblingJaccard         float64 `toml:"max_sibling_jaccard" json:"max_sibling_jaccard"`
	MaxFileBytes              int     `toml:"max_file_bytes" json:"max_file_bytes"`
}

// Structure declares the canonical XML section-tag layout of a persona body.
type Structure struct {
	RequiredSections            []string `toml:"required_sections" json:"required_sections"`
	OptionalSections            []string `toml:"optional_sections" json:"optional_sections"`
	CanonicalOrder              []string `toml:"canonical_order" json:"canonical_order"`
	AllowUndeclaredTopLevelTags bool     `toml:"allow_undeclared_top_level_tags" json:"allow_undeclared_top_level_tags"`
	RequireNonEmpty             bool     `toml:"require_non_empty" json:"require_non_empty"`
	// StandaloneSeverity grades structure findings on standalone personas;
	// owned personas always use the canonical-structure rule's severity.
	StandaloneSeverity string `toml:"standalone_severity" json:"standalone_severity"`
}

// Declared reports whether name is a required or optional section.
func (s Structure) Declared(name string) bool {
	for _, n := range s.CanonicalOrder {
		if n == name {
			return true
		}
	}
	return false
}

// Escalation lists the hand-off targets that are not personas.
type Escalation struct {
	NonPersonaTargets []string `toml:"non_persona_targets" json:"non_persona_targets"`
}

// NonPersona reports whether name is a configured non-persona target.
func (e Escalation) NonPersona(name string) bool {
	for _, n := range e.NonPersonaTargets {
		if n == name {
			return true
		}
	}
	return false
}

// Source is one cited reference.
type Source struct {
	ID    string `toml:"id" json:"id"`
	Org   string `toml:"org" json:"org"`
	Title string `toml:"title" json:"title"`
	Year  int    `toml:"year" json:"year"`
	Ref   string `toml:"ref" json:"ref"`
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
	for _, s := range r.AppliesTo {
		if s == scope {
			return true
		}
	}
	return false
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
