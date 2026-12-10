package contexttest

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/contextaudit"
	"github.com/tehomio/lotan/internal/contextlint"
)

// Schema is the schema identifier of Report.JSON.
const Schema = "shachar.context.test/v1"

// EvalsResult is the validation of the repository's context evals file.
type EvalsResult struct {
	// Path is slash-separated, relative to the target root.
	Path     string
	Cases    int
	Problems []string
}

// ScriptResult is one discovered bundled test script.
type ScriptResult struct {
	// Path is slash-separated, relative to the target root.
	Path string
	// Status is one of the Status constants.
	Status string
	// ExitCode is the script's exit code; -1 when it did not exit normally.
	ExitCode int
	// Reason explains a skipped, refused, timed-out or unstartable script.
	Reason string
	// Output is the script's combined output, capped.
	Output string
}

// Report is the result of one test run.
type Report struct {
	// Kind names what was tested: contextlint.ReportRepository or
	// contextlint.ReportFile.
	Kind  string
	Audit contextaudit.Report
	// Evals is the validation of the repository's context evals file; nil
	// when it has none or the target is a single file.
	Evals   *EvalsResult
	Scripts []ScriptResult
}

// ScriptsRun counts the scripts that were executed, whatever their outcome.
func (r Report) ScriptsRun() int {
	n := 0
	for _, s := range r.Scripts {
		if s.Status == StatusPassed || s.Status == StatusFailed || s.Status == StatusTimeout {
			n++
		}
	}
	return n
}

// ScriptsSkipped counts the discovered scripts that were not executed.
func (r Report) ScriptsSkipped() int { return r.count(StatusSkipped) }

// ScriptsFailed counts the scripts that failed, timed out or were refused.
func (r Report) ScriptsFailed() int {
	return r.count(StatusFailed) + r.count(StatusTimeout) + r.count(StatusRefused)
}

func (r Report) count(status string) int {
	n := 0
	for _, s := range r.Scripts {
		if s.Status == status {
			n++
		}
	}
	return n
}

// EvalsProblems counts the evals problems.
func (r Report) EvalsProblems() int {
	if r.Evals == nil {
		return 0
	}
	return len(r.Evals.Problems)
}

// Passed reports whether the run is clean: no audit error findings (warnings
// do not count), no evals problems and no failed script.
func (r Report) Passed() bool {
	return !r.Audit.HasErrors() && r.EvalsProblems() == 0 && r.ScriptsFailed() == 0
}

// Text renders the report deterministically: audit findings, evals results,
// script results, then the counts and the verdict.
func (r Report) Text() string {
	var b strings.Builder
	for _, f := range r.Audit.Findings {
		loc := f.Path
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
		}
		fmt.Fprintf(&b, "%s: %s [%s] %s\n", loc, f.Severity, f.Rule, f.Message)
	}
	if e := r.Evals; e != nil {
		if len(e.Problems) == 0 {
			fmt.Fprintf(&b, "%s: ok, %d cases\n", e.Path, e.Cases)
		}
		for _, p := range e.Problems {
			fmt.Fprintf(&b, "%s: error [evals-invalid] %s\n", e.Path, p)
		}
	}
	for _, s := range r.Scripts {
		fmt.Fprintf(&b, "%s: %s", s.Path, s.Status)
		if s.Status == StatusFailed && s.ExitCode >= 0 {
			fmt.Fprintf(&b, " (exit %d)", s.ExitCode)
		}
		if s.Reason != "" {
			fmt.Fprintf(&b, " (%s)", s.Reason)
		}
		b.WriteString("\n")
		if s.Status != StatusPassed && s.Output != "" {
			for _, line := range strings.Split(s.Output, "\n") {
				fmt.Fprintf(&b, "    %s\n", line)
			}
		}
	}
	errors, warnings := r.Audit.Counts()
	fmt.Fprintf(&b, "\ntested %s (%s scope) against standards %s\n", r.Kind, r.Audit.Scope, r.Audit.StandardsVersion)
	fmt.Fprintf(&b, "%d audit errors, %d warnings, %d evals problems\n", errors, warnings, r.EvalsProblems())
	fmt.Fprintf(&b, "scripts_run: %d, scripts_skipped: %d, scripts_failed: %d\n", r.ScriptsRun(), r.ScriptsSkipped(), r.ScriptsFailed())
	if r.Passed() {
		b.WriteString("passed\n")
	} else {
		b.WriteString("failed\n")
	}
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

type jsonEvals struct {
	Path     string   `json:"path"`
	Cases    int      `json:"cases"`
	Problems []string `json:"problems"`
}

type jsonScript struct {
	Path     string `json:"path"`
	Status   string `json:"status"`
	ExitCode int    `json:"exit_code"`
	Reason   string `json:"reason,omitempty"`
	Output   string `json:"output,omitempty"`
}

// JSON renders the report as indented JSON (schema Schema), deterministically:
// no timestamps, durations or absolute paths.
func (r Report) JSON() ([]byte, error) {
	errors, warnings := r.Audit.Counts()
	out := struct {
		Schema           string        `json:"schema"`
		Kind             string        `json:"kind"`
		Scope            string        `json:"scope"`
		StandardsVersion string        `json:"standards_version"`
		Passed           bool          `json:"passed"`
		AuditErrors      int           `json:"audit_errors"`
		AuditWarnings    int           `json:"audit_warnings"`
		Findings         []jsonFinding `json:"findings"`
		Evals            *jsonEvals    `json:"evals"`
		Scripts          []jsonScript  `json:"scripts"`
		ScriptsRun       int           `json:"scripts_run"`
		ScriptsSkipped   int           `json:"scripts_skipped"`
		ScriptsFailed    int           `json:"scripts_failed"`
	}{
		Schema: Schema, Kind: r.Kind, Scope: r.Audit.Scope, StandardsVersion: r.Audit.StandardsVersion, Passed: r.Passed(),
		AuditErrors: errors, AuditWarnings: warnings,
		Findings: []jsonFinding{}, Scripts: []jsonScript{},
		ScriptsRun: r.ScriptsRun(), ScriptsSkipped: r.ScriptsSkipped(), ScriptsFailed: r.ScriptsFailed(),
	}
	for _, f := range r.Audit.Findings {
		out.Findings = append(out.Findings, jsonFinding(f))
	}
	if e := r.Evals; e != nil {
		p := e.Problems
		if p == nil {
			p = []string{}
		}
		out.Evals = &jsonEvals{e.Path, e.Cases, p}
	}
	for _, s := range r.Scripts {
		out.Scripts = append(out.Scripts, jsonScript(s))
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
