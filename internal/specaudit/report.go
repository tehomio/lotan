package specaudit

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/speclint"
	"github.com/tehomio/lotan/internal/specstd"
)

// Schema is the schema identifier of Report.JSON.
const Schema = "lotan.spec.audit/v1"

// Advisory machine rule IDs emitted by specaudit.
const (
	RuleRFC2119Keyword      = "rfc2119-keyword"
	RuleScenarioMarkersBold = "scenario-markers-bold"
	RuleRequirementLength   = "requirement-length"
	RuleSpecMonolithSize    = "spec-monolith-size"
	RuleTaxonomyDepth       = "taxonomy-depth"
	RuleTaxonomyLeafOnly    = "taxonomy-leaf-only"
	RuleReadmeBloat         = "readme-bloat"
	RuleWaiverCategory      = "waiver-category"
)

// Finding is one problem at a slash-separated path relative to the repository
// root and a 1-based line number (0 when no single line applies).
type Finding struct {
	Severity speclint.Severity
	Path     string
	Line     int
	Rule     string
	Standard string
	Message  string
}

// Criterion is a rubric criterion with its hydrated citations.
type Criterion struct {
	ID        string           `json:"id"`
	Category  string           `json:"category"`
	Summary   string           `json:"summary"`
	Rationale string           `json:"rationale"`
	Sources   []specstd.Source `json:"sources"`
}

// Report is the result of one Audit run.
type Report struct {
	// Kind is speclint.ReportRepository or speclint.ReportFile.
	Kind             string
	StandardsVersion string
	// Overlay is the repository overlay merged into the standards, if any.
	Overlay string
	// SpecGlob is the glob used in repository mode; empty in single-file mode.
	SpecGlob string
	// WaiverFile is the resolved waiver file audited, if any.
	WaiverFile string
	// Findings are sorted deterministically by path, line, rule, and message.
	Findings []Finding
	// Rubrics holds the active rubric criteria when Options.IncludeRubric is true.
	Rubrics []Criterion
	// Summary counters.
	SpecsTotal        int
	RequirementsTotal int
	ScenariosTotal    int
}

// Counts returns the number of error and warning findings.
func (r Report) Counts() (errs, warnings int) {
	for _, f := range r.Findings {
		if f.Severity == speclint.SeverityError {
			errs++
		} else {
			warnings++
		}
	}
	return errs, warnings
}

// HasErrors reports whether any finding is an error. Warnings never fail audit.
func (r Report) HasErrors() bool {
	errs, _ := r.Counts()
	return errs > 0
}

// ExitCode returns 1 when HasErrors is true and 0 otherwise.
func (r Report) ExitCode() int {
	if r.HasErrors() {
		return 1
	}
	return 0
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

// Text renders the report deterministically: sorted findings, standards
// summary, rubric criteria when requested, and error/warning counts.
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
	fmt.Fprintf(&b, "audited %s against spec standards %s (specs=%d requirements=%d scenarios=%d)\n",
		r.Kind, r.StandardsVersion, r.SpecsTotal, r.RequirementsTotal, r.ScenariosTotal)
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
	errs, warnings := r.Counts()
	fmt.Fprintf(&b, "%d errors, %d warnings\n", errs, warnings)
	return b.String()
}

type jsonFinding struct {
	Severity speclint.Severity `json:"severity"`
	Path     string            `json:"path"`
	Line     int               `json:"line,omitempty"`
	Rule     string            `json:"rule"`
	Standard string            `json:"standard,omitempty"`
	Message  string            `json:"message"`
}

// JSON renders the report as indented JSON (schema Schema), deterministically:
// no timestamps and no absolute paths.
func (r Report) JSON() ([]byte, error) {
	errs, warnings := r.Counts()
	out := struct {
		Schema            string        `json:"schema"`
		StandardsVersion  string        `json:"standards_version"`
		Overlay           string        `json:"overlay,omitempty"`
		Kind              string        `json:"kind"`
		SpecGlob          string        `json:"spec_glob,omitempty"`
		WaiverFile        string        `json:"waiver_file,omitempty"`
		Findings          []jsonFinding `json:"findings"`
		Rubrics           []Criterion   `json:"rubrics,omitempty"`
		SpecsTotal        int           `json:"specs_total"`
		RequirementsTotal int           `json:"requirements_total"`
		ScenariosTotal    int           `json:"scenarios_total"`
		Errors            int           `json:"errors"`
		Warnings          int           `json:"warnings"`
	}{
		Schema:            Schema,
		StandardsVersion:  r.StandardsVersion,
		Overlay:           r.Overlay,
		Kind:              r.Kind,
		SpecGlob:          r.SpecGlob,
		WaiverFile:        r.WaiverFile,
		Findings:          []jsonFinding{},
		Rubrics:           r.Rubrics,
		SpecsTotal:        r.SpecsTotal,
		RequirementsTotal: r.RequirementsTotal,
		ScenariosTotal:    r.ScenariosTotal,
		Errors:            errs,
		Warnings:          warnings,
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
