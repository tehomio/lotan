package contextaudit

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/contextlint"
	"github.com/tehomio/lotan/internal/contextstd"
)

// Schema is the schema identifier of Report.JSON.
const Schema = "shachar.context.audit/v1"

// Finding is one problem at a path (slash-separated, relative to the
// repository root) and line (0 when no line applies). Rule is the finding
// code (link-missing, entrypoint-verbose, ...); Standard is the standards
// rule it falls under (links-valid, entrypoint-target-size, ...), empty for
// an operational finding such as an unreadable file.
type Finding struct {
	Severity contextlint.Severity
	Path     string
	Line     int
	Rule     string
	Standard string
	Message  string
}

// Criterion is a rubric criterion with its citations resolved.
type Criterion struct {
	ID        string              `json:"id"`
	Category  string              `json:"category"`
	Summary   string              `json:"summary"`
	Rationale string              `json:"rationale"`
	Sources   []contextstd.Source `json:"sources"`
}

// Report is the result of one audit.
type Report struct {
	// Kind is contextlint.ReportRepository or contextlint.ReportFile.
	Kind string
	// Scope is contextstd.ScopeOwned or contextstd.ScopeStandalone.
	Scope            string
	StandardsVersion string
	// Overlay is the repository overlay merged into the standards, if any.
	Overlay  string
	Findings []Finding
	// BudgetRollup is the session-start budget of a repository target; nil
	// for a single-file target.
	BudgetRollup *BudgetRollup
	// Rubrics holds the active rubric criteria when Options.Rubric is set.
	Rubrics []Criterion
}

// Counts returns the number of error and warning findings.
func (r Report) Counts() (errors, warnings int) {
	for _, f := range r.Findings {
		if f.Severity == contextlint.SeverityError {
			errors++
		} else {
			warnings++
		}
	}
	return errors, warnings
}

// HasErrors reports whether any finding is an error. Warnings never count.
func (r Report) HasErrors() bool {
	errors, _ := r.Counts()
	return errors > 0
}

func (r *Report) sort() {
	sort.SliceStable(r.Findings, func(i, j int) bool {
		a, b := r.Findings[i], r.Findings[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Rule != b.Rule {
			return a.Rule < b.Rule
		}
		return a.Message < b.Message
	})
}

// Text renders the report deterministically: findings sorted by path, line
// and rule, the standards version, the budget roll-up, the rubric criteria
// when requested, then the counts.
func (r Report) Text() string {
	var b strings.Builder
	for _, f := range r.Findings {
		loc := f.Path
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
		}
		fmt.Fprintf(&b, "%s: %s [%s] %s\n", loc, f.Severity, f.Rule, f.Message)
	}
	if len(r.Findings) > 0 {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "audited %s (%s) against standards %s\n", r.Kind, r.Scope, r.StandardsVersion)
	if br := r.BudgetRollup; br != nil {
		fmt.Fprintf(&b, "session-start budget (bytes; tokens are estimates, ceil(bytes/4)):\n")
		fmt.Fprintf(&b, "  entrypoints=%d skills=%d (%d advertised, %d hidden) personas=%d (%d advertised)\n",
			br.Entrypoints, br.Skills, br.count(SurfaceSkill), len(br.HiddenSkills), br.Personas, br.count(SurfacePersona))
		fmt.Fprintf(&b, "  total=%d est-tokens=%d limit=%d\n", br.Total, br.Tokens, br.Limit)
	}
	if len(r.Rubrics) > 0 {
		b.WriteString("rubric criteria:\n")
		for _, c := range r.Rubrics {
			ids := make([]string, len(c.Sources))
			for i, s := range c.Sources {
				ids[i] = s.ID
			}
			fmt.Fprintf(&b, "  %s (%s): %s [%s]\n", c.ID, c.Category, c.Summary, strings.Join(ids, ", "))
		}
	}
	errors, warnings := r.Counts()
	fmt.Fprintf(&b, "%d errors, %d warnings\n", errors, warnings)
	return b.String()
}

type jsonFinding struct {
	Severity contextlint.Severity `json:"severity"`
	Path     string               `json:"path"`
	Line     int                  `json:"line,omitempty"`
	Rule     string               `json:"rule"`
	Standard string               `json:"standard,omitempty"`
	Message  string               `json:"message"`
}

// JSON renders the report as indented JSON (schema Schema), deterministically:
// no timestamps and no absolute paths.
func (r Report) JSON() ([]byte, error) {
	errors, warnings := r.Counts()
	out := struct {
		Schema           string        `json:"schema"`
		StandardsVersion string        `json:"standards_version"`
		Overlay          string        `json:"overlay,omitempty"`
		Kind             string        `json:"kind"`
		Scope            string        `json:"scope"`
		Findings         []jsonFinding `json:"findings"`
		BudgetRollup     *BudgetRollup `json:"budget_rollup,omitempty"`
		Rubrics          []Criterion   `json:"rubrics,omitempty"`
		Errors           int           `json:"errors"`
		Warnings         int           `json:"warnings"`
	}{
		Schema: Schema, StandardsVersion: r.StandardsVersion, Overlay: r.Overlay, Kind: r.Kind, Scope: r.Scope,
		Findings: []jsonFinding{}, BudgetRollup: r.BudgetRollup, Rubrics: r.Rubrics, Errors: errors, Warnings: warnings,
	}
	for _, f := range r.Findings {
		out.Findings = append(out.Findings, jsonFinding(f))
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
