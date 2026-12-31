// Package researchstd is the single compiled registry of research sources the
// Shachar skill, persona, context and spec standards cite, with provenance
// (reviewed_at, status, domains, key findings). The catalog (sources.toml) is
// embedded in the binary. Check validates domain standards against it: every
// cited ID resolves, no rule cites a superseded source, no active source is
// orphaned, and stale reviews are flagged. Domain packages import this
// package, never the reverse: they describe themselves to Check through
// value-type DomainSuite inputs. Nothing here runs a model or the network.
package researchstd

import "time"

// Schema, status, domain and threshold constants of the catalog.
const (
	// SchemaVersion is the only catalog schema_version this build reads.
	SchemaVersion = 1

	StatusActive     = "active"
	StatusSuperseded = "superseded"

	DomainSkill   = "skill"
	DomainPersona = "persona"
	DomainContext = "context"
	DomainSpec    = "spec"

	// DefaultStaleDays is the review age, in days, past which an active
	// source is reported stale.
	DefaultStaleDays = 180

	// ReviewedAtLayout is the date layout of Source.ReviewedAt.
	ReviewedAtLayout = time.DateOnly
)

// Domains lists every domain a source may declare, in report order.
var Domains = []string{DomainSkill, DomainPersona, DomainContext, DomainSpec}

// Catalog is the research registry.
type Catalog struct {
	SchemaVersion  int      `toml:"schema_version" json:"schema_version"`
	CatalogVersion string   `toml:"catalog_version" json:"catalog_version"`
	Sources        []Source `toml:"sources" json:"sources"`
}

// Source is one canonical cited reference with its provenance.
type Source struct {
	ID    string `toml:"id" json:"id"`
	Org   string `toml:"org" json:"org"`
	Title string `toml:"title" json:"title"`
	Year  int    `toml:"year" json:"year"`
	Ref   string `toml:"ref" json:"ref"`
	// ReviewedAt is the YYYY-MM-DD date the source was last reviewed.
	ReviewedAt string `toml:"reviewed_at" json:"reviewed_at"`
	// Status is StatusActive or StatusSuperseded.
	Status string `toml:"status" json:"status"`
	// SupersededBy names the active replacement of a superseded source.
	SupersededBy string   `toml:"superseded_by" json:"superseded_by,omitempty"`
	Domains      []string `toml:"domains" json:"domains"`
	KeyFindings  []string `toml:"key_findings" json:"key_findings"`
}

// Source returns the source with id.
func (c *Catalog) Source(id string) (Source, bool) {
	for _, s := range c.Sources {
		if s.ID == id {
			return s, true
		}
	}
	return Source{}, false
}

// Reviewed returns ReviewedAt as a UTC date.
func (s Source) Reviewed() (time.Time, error) {
	return time.Parse(ReviewedAtLayout, s.ReviewedAt)
}

// AgeDays returns the whole days elapsed between ReviewedAt and now; it is
// negative for a review dated after now.
func (s Source) AgeDays(now time.Time) (int, error) {
	t, err := s.Reviewed()
	if err != nil {
		return 0, err
	}
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return int(today.Sub(t).Hours() / 24), nil
}

// Stale reports whether an active source's review is older than staleDays at
// now. Superseded sources and unparseable dates are never stale here; Validate
// refuses the latter.
func (s Source) Stale(now time.Time, staleDays int) bool {
	if s.Status != StatusActive {
		return false
	}
	age, err := s.AgeDays(now)
	return err == nil && age > staleDays
}

// DomainSuite is one domain's standards manifest as Check sees it. Domain
// packages build it from their own manifest so this package never imports
// them.
type DomainSuite struct {
	// Domain is DomainSkill, DomainPersona, DomainContext or DomainSpec.
	Domain           string
	SchemaVersion    int
	StandardsVersion string
	// Rules are the domain's active rules and the source IDs each cites.
	Rules []RuleCitation
}

// RuleCitation is one rule's source citations.
type RuleCitation struct {
	ID      string
	Sources []string
}

// Finding codes reported by Check.
const (
	CodeInvalidCatalog     = "invalid-catalog"
	CodeInvalidSuite       = "invalid-suite"
	CodeUnknownSource      = "unknown-source"
	CodeSupersededCitation = "superseded-citation"
	CodeOrphanSource       = "orphan-source"
	CodeStaleSource        = "stale-source"
)

// Finding severities. Errors are integrity failures; warnings (staleness) are
// advisory.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// Finding is one problem Check found.
type Finding struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Domain   string `json:"domain,omitempty"`
	RuleID   string `json:"rule_id,omitempty"`
	SourceID string `json:"source_id,omitempty"`
	Message  string `json:"message"`
}

// HasErrors reports whether any finding is an error.
func HasErrors(findings []Finding) bool {
	for _, f := range findings {
		if f.Severity == SeverityError {
			return true
		}
	}
	return false
}
