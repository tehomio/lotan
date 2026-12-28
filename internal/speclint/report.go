package speclint

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/mdstruct"
)

// Schema is the schema identifier of Report.JSON.
const Schema = "lotan.spec.lint/v1"

// Severity grades a Finding. Only SeverityError fails a lint.
type Severity string

// Severities.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Report kinds.
const (
	ReportRepository = "repository"
	ReportFile       = "file"
)

// Locked machine rule IDs emitted by speclint.
const (
	RuleSectionsRequired       = "sections-required"
	RuleRequirementTitleUnique = "requirement-title-unique"
	RuleScenarioRequired       = "scenario-required"
	RuleLinksValid             = "links-valid"
	RulePathLeak               = "path-leak"
	RuleSecretLeak             = "secret-leak"
	RulePathKebabCase          = "path-kebab-case"
)

// Finding is one problem at a slash-separated path relative to Report.Root
// and a 1-based line number (0 when no single line applies).
type Finding struct {
	Severity Severity
	Path     string
	Line     int
	Rule     string
	Message  string
}

// Line is a 1-based source line captured during spec parsing.
type Line struct {
	Number int
	Text   string
}

// Scenario is one #### Scenario: block inside a Requirement.
type Scenario struct {
	Title     string
	Line      int
	EndLine   int
	BodyLines []Line
}

// Requirement is one ### Requirement: section inside a spec File.
type Requirement struct {
	Title          string
	Line           int
	EndLine        int
	StatementText  string
	StatementChars int
	Scenarios      []Scenario
}

// File is one parsed canonical spec file.
type File struct {
	Path         string
	Symlink      bool
	Lines        int
	Bytes        int
	Data         []byte
	Doc          mdstruct.Document
	Links        []string
	HasPurpose   bool
	PurposeLine  int
	PurposeEmpty bool
	HasReqs      bool
	ReqsLine     int
	Requirements []Requirement
}

// Report is the result of one Lint run.
type Report struct {
	// Kind is ReportRepository or ReportFile.
	Kind string
	// Root is the absolute repository root every Path is relative to.
	Root string
	// SpecGlob is the glob used in repository mode; empty in single-file mode.
	SpecGlob string
	// Findings are sorted deterministically by path, line, rule, and message.
	Findings []Finding
	// Files are the spec files read, sorted by path.
	Files []File
}

func (r *Report) add(sev Severity, p string, line int, rule, format string, args ...any) {
	r.Findings = append(r.Findings, Finding{
		Severity: sev,
		Path:     p,
		Line:     line,
		Rule:     rule,
		Message:  fmt.Sprintf(format, args...),
	})
}

// Counts returns the number of error and warning findings.
func (r Report) Counts() (errs, warnings int) {
	for _, f := range r.Findings {
		if f.Severity == SeverityError {
			errs++
		} else {
			warnings++
		}
	}
	return errs, warnings
}

// SummaryCounts returns the total specs, requirements, and scenarios parsed.
func (r Report) SummaryCounts() (specs, requirements, scenarios int) {
	specs = len(r.Files)
	for _, f := range r.Files {
		requirements += len(f.Requirements)
		for _, req := range f.Requirements {
			scenarios += len(req.Scenarios)
		}
	}
	return specs, requirements, scenarios
}

// HasErrors reports whether any finding is an error. Warnings never fail lint.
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
	sort.SliceStable(r.Files, func(i, j int) bool { return r.Files[i].Path < r.Files[j].Path })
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

// Text renders the report deterministically: sorted findings, file summary,
// and error/warning counts.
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
	specs, reqs, scens := r.SummaryCounts()
	fmt.Fprintf(&b, "spec files (%s): specs=%d requirements=%d scenarios=%d\n", r.Kind, specs, reqs, scens)
	errs, warnings := r.Counts()
	fmt.Fprintf(&b, "%d errors, %d warnings\n", errs, warnings)
	return b.String()
}

type jsonFinding struct {
	Severity Severity `json:"severity"`
	Path     string   `json:"path"`
	Line     int      `json:"line,omitempty"`
	Rule     string   `json:"rule"`
	Message  string   `json:"message"`
}

type jsonFile struct {
	Path         string `json:"path"`
	Symlink      bool   `json:"symlink,omitempty"`
	Lines        int    `json:"lines"`
	Bytes        int    `json:"bytes"`
	Requirements int    `json:"requirements"`
	Scenarios    int    `json:"scenarios"`
}

// JSON renders the report as indented JSON (schema Schema), deterministically:
// no timestamps and no absolute paths.
func (r Report) JSON() ([]byte, error) {
	errs, warnings := r.Counts()
	specs, reqs, scens := r.SummaryCounts()
	out := struct {
		Schema            string        `json:"schema"`
		Kind              string        `json:"kind"`
		SpecGlob          string        `json:"spec_glob,omitempty"`
		Findings          []jsonFinding `json:"findings"`
		Files             []jsonFile    `json:"files"`
		SpecsTotal        int           `json:"specs_total"`
		RequirementsTotal int           `json:"requirements_total"`
		ScenariosTotal    int           `json:"scenarios_total"`
		Errors            int           `json:"errors"`
		Warnings          int           `json:"warnings"`
	}{
		Schema:            Schema,
		Kind:              r.Kind,
		SpecGlob:          r.SpecGlob,
		Findings:          []jsonFinding{},
		Files:             []jsonFile{},
		SpecsTotal:        specs,
		RequirementsTotal: reqs,
		ScenariosTotal:    scens,
		Errors:            errs,
		Warnings:          warnings,
	}
	for _, f := range r.Findings {
		out.Findings = append(out.Findings, jsonFinding(f))
	}
	for _, f := range r.Files {
		fScens := 0
		for _, req := range f.Requirements {
			fScens += len(req.Scenarios)
		}
		out.Files = append(out.Files, jsonFile{
			Path:         f.Path,
			Symlink:      f.Symlink,
			Lines:        f.Lines,
			Bytes:        f.Bytes,
			Requirements: len(f.Requirements),
			Scenarios:    fScens,
		})
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
