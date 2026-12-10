package contextlint

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/mdstruct"
)

// Schema is the schema identifier of Report.JSON.
const Schema = "shachar.context.lint/v1"

// Severity grades a finding. Only SeverityError fails a lint.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Finding codes this package reports besides those of mdstruct.
const (
	CodeEntrypointTooLong  = "entrypoint-too-long"
	CodeEntrypointTooLarge = "entrypoint-too-large"
)

// Finding is one problem at a path (slash-separated, relative to the
// repository root) and line (0 when no line applies).
type Finding struct {
	Severity Severity
	Path     string
	Line     int
	Rule     string
	Message  string
}

// File is one context file that was read.
type File struct {
	// Path is relative to Report.Root, slash-separated.
	Path string
	// Kind is KindEntrypoint, KindHarness, KindAgentDoc or KindOther.
	Kind string
	// Symlink is true when Path itself is a symbolic link.
	Symlink bool
	Lines   int
	Bytes   int
	Data    []byte
	// Doc is the Markdown parse of Data (empty for a non-Markdown file) and
	// Links the repo-relative targets of its relative links that resolve.
	Doc   mdstruct.Document
	Links []string
}

// Report is the result of one lint.
type Report struct {
	// Kind is ReportRepository or ReportFile.
	Kind string
	// Scope is contextstd.ScopeOwned or contextstd.ScopeStandalone.
	Scope    string
	Findings []Finding
	// Root is the absolute repository root every Path is relative to.
	Root string
	// Files are the context files read, sorted by path.
	Files []File
}

func (r *Report) add(sev Severity, path string, line int, rule, format string, args ...any) {
	r.Findings = append(r.Findings, Finding{sev, path, line, rule, fmt.Sprintf(format, args...)})
}

// File returns the file read at the repo-relative path rel.
func (r Report) File(rel string) (File, bool) {
	for _, f := range r.Files {
		if f.Path == rel {
			return f, true
		}
	}
	return File{}, false
}

// Counts returns the number of error and warning findings.
func (r Report) Counts() (errors, warnings int) {
	for _, f := range r.Findings {
		if f.Severity == SeverityError {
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

// Text renders the report deterministically: findings sorted by path, line
// and rule, then the files read with their size, then the counts.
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
	fmt.Fprintf(&b, "context files (%s, %s):\n", r.Kind, r.Scope)
	for _, f := range r.Files {
		fmt.Fprintf(&b, "  %s (%s): lines=%d bytes=%d\n", f.Path, f.Kind, f.Lines, f.Bytes)
	}
	errors, warnings := r.Counts()
	fmt.Fprintf(&b, "%d errors, %d warnings\n", errors, warnings)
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
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	Symlink bool   `json:"symlink,omitempty"`
	Lines   int    `json:"lines"`
	Bytes   int    `json:"bytes"`
}

// JSON renders the report as indented JSON (schema Schema), deterministically:
// no timestamps and no absolute paths.
func (r Report) JSON() ([]byte, error) {
	errors, warnings := r.Counts()
	out := struct {
		Schema   string        `json:"schema"`
		Kind     string        `json:"kind"`
		Scope    string        `json:"scope"`
		Findings []jsonFinding `json:"findings"`
		Files    []jsonFile    `json:"files"`
		Errors   int           `json:"errors"`
		Warnings int           `json:"warnings"`
	}{Schema, r.Kind, r.Scope, []jsonFinding{}, []jsonFile{}, errors, warnings}
	for _, f := range r.Findings {
		out.Findings = append(out.Findings, jsonFinding(f))
	}
	for _, f := range r.Files {
		out.Files = append(out.Files, jsonFile{f.Path, f.Kind, f.Symlink, f.Lines, f.Bytes})
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
