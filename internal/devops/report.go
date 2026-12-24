package devops

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Ingest contract limits for lotan.devops.report/v1.
const (
	// ReportSchemaV1 is the only accepted Report.Schema value.
	ReportSchemaV1 = "lotan.devops.report/v1"
	// MaxIngestBytes caps an encoded report (4 MiB).
	MaxIngestBytes = 4 << 20
	// MaxTestsPerReport caps Report.Tests.
	MaxTestsPerReport = 5000
	// MaxJobsPerReport caps Report.Jobs.
	MaxJobsPerReport = 200
	// MaxNameBytes caps every string field of a report.
	MaxNameBytes = 256
	// MaxClockSkew is how far past the receiver's clock a report's
	// started_at or completed_at may lie.
	MaxClockSkew = 5 * time.Minute
)

// Report conclusions (Report.Conclusion and JobTiming.Conclusion). An empty
// conclusion means "not reported".
const (
	ConclusionSuccess   = "success"
	ConclusionFailure   = "failure"
	ConclusionCancelled = "cancelled"
	ConclusionTimedOut  = "timed_out"
	ConclusionSkipped   = "skipped"
	ConclusionUnknown   = "unknown"
)

// Report sources (Report.Source). An empty source means "not reported".
const (
	SourceJUnit         = "junit"
	SourceGoTestJSON    = "go-test-json"
	SourceGeneric       = "generic"
	SourceGitHubActions = "github-actions"
)

// Test statuses (TestCase.Status, required).
const (
	StatusPass  = "pass"
	StatusFail  = "fail"
	StatusSkip  = "skip"
	StatusFlaky = "flaky"
)

// Runner classes (JobTiming.RunnerClass). An empty class means "not reported".
const (
	RunnerUbuntu     = "ubuntu"
	RunnerMacOS      = "macos"
	RunnerWindows    = "windows"
	RunnerSelfHosted = "self_hosted"
	RunnerOther      = "other"
)

// Report is one lotan.devops.report/v1 document: a single CI run attempt (or
// local test run) with optional per-test and per-job timings. DurationMS is the
// total wall-clock of the run including QueueMS; RunMS derives execution time.
type Report struct {
	Schema      string      `json:"schema"`
	Repo        string      `json:"repo,omitempty"`
	RunID       string      `json:"run_id,omitempty"`
	Attempt     int         `json:"attempt"`
	Workflow    string      `json:"workflow,omitempty"`
	Suite       string      `json:"suite,omitempty"`
	Branch      string      `json:"branch,omitempty"`
	HeadSHA     string      `json:"head_sha,omitempty"`
	Event       string      `json:"event,omitempty"`
	Conclusion  string      `json:"conclusion,omitempty"`
	StartedAt   time.Time   `json:"started_at,omitzero"`
	CompletedAt time.Time   `json:"completed_at,omitzero"`
	DurationMS  int64       `json:"duration_ms"`
	QueueMS     int64       `json:"queue_ms"`
	CacheHit    *bool       `json:"cache_hit,omitempty"`
	Source      string      `json:"source,omitempty"`
	Tests       []TestCase  `json:"tests,omitempty"`
	Jobs        []JobTiming `json:"jobs,omitempty"`
}

// RunMS is the run's execution time: total duration minus runner queue wait.
func (r Report) RunMS() int64 { return RunMS(r.DurationMS, r.QueueMS) }

// TestCase is one test's outcome within a report. Name is unique only within
// (Suite, Package); QualifiedName gives a suite-unique identity.
type TestCase struct {
	Suite      string `json:"suite,omitempty"`
	Name       string `json:"name"`
	Package    string `json:"package,omitempty"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	RetryCount int    `json:"retry_count,omitempty"`
}

// QualifiedName is "Package/Name", or Name when Package is empty or Name is
// already qualified with Package. Persist it as the test identity: bare names
// collide across packages (two TestParse funcs).
func (t TestCase) QualifiedName() string {
	if t.Package == "" || strings.HasPrefix(t.Name, t.Package+"/") {
		return t.Name
	}
	return t.Package + "/" + t.Name
}

// JobTiming is one CI job within a run attempt.
type JobTiming struct {
	JobID         string `json:"job_id,omitempty"`
	Name          string `json:"name"`
	RunnerClass   string `json:"runner_class,omitempty"`
	Conclusion    string `json:"conclusion,omitempty"`
	QueueMS       int64  `json:"queue_ms"`
	RunMS         int64  `json:"run_ms"`
	CacheHit      *bool  `json:"cache_hit,omitempty"`
	SlowestStep   string `json:"slowest_step,omitempty"`
	SlowestStepMS int64  `json:"slowest_step_ms,omitempty"`
}

// RunMS returns max(0, durationMS-queueMS): execution time with runner queue
// wait removed, so congestion is scored as ci_queue rather than ci_latency.
func RunMS(durationMS, queueMS int64) int64 {
	if queueMS < 0 {
		queueMS = 0
	}
	return max(0, durationMS-queueMS)
}

// ErrInvalidReport is matched (errors.Is) by every ValidateReport failure.
var ErrInvalidReport = errors.New("devops: invalid report")

// ValidationError names the offending report field.
type ValidationError struct {
	Field  string
	Reason string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("devops: invalid report: %s: %s", e.Field, e.Reason)
}

// Is reports ErrInvalidReport as the error's category.
func (e *ValidationError) Is(target error) bool { return target == ErrInvalidReport }

var (
	conclusions  = enum(ConclusionSuccess, ConclusionFailure, ConclusionCancelled, ConclusionTimedOut, ConclusionSkipped, ConclusionUnknown)
	sources      = enum(SourceJUnit, SourceGoTestJSON, SourceGeneric, SourceGitHubActions)
	statuses     = enum(StatusPass, StatusFail, StatusSkip, StatusFlaky)
	runnerClass  = enum(RunnerUbuntu, RunnerMacOS, RunnerWindows, RunnerSelfHosted, RunnerOther)
	errNotInEnum = "unknown value"
)

func enum(vals ...string) map[string]bool {
	m := make(map[string]bool, len(vals))
	for _, v := range vals {
		m[v] = true
	}
	return m
}

// ValidateReport checks r against lotan.devops.report/v1: the schema tag,
// Attempt >= 1, HeadSHA empty or 7..64 hex characters, closed enums, no
// negative durations or retry counts, at most MaxTestsPerReport tests and
// MaxJobsPerReport jobs, non-empty test and job names, and every string at
// most MaxNameBytes of valid UTF-8 without control characters. It returns the
// first violation as a *ValidationError.
func ValidateReport(r Report) error {
	v := validator{}
	if r.Schema != ReportSchemaV1 {
		return invalid("schema", fmt.Sprintf("must be %q", ReportSchemaV1))
	}
	if r.Attempt < 1 {
		return invalid("attempt", "must be >= 1")
	}
	v.str("repo", r.Repo)
	v.str("run_id", r.RunID)
	v.str("workflow", r.Workflow)
	v.str("suite", r.Suite)
	v.str("branch", r.Branch)
	v.str("event", r.Event)
	v.sha("head_sha", r.HeadSHA)
	v.oneOf("conclusion", r.Conclusion, conclusions, true)
	v.oneOf("source", r.Source, sources, true)
	v.nonNeg("duration_ms", r.DurationMS)
	v.nonNeg("queue_ms", r.QueueMS)
	if v.err != nil {
		return v.err
	}
	if len(r.Tests) > MaxTestsPerReport {
		return invalid("tests", fmt.Sprintf("has %d entries, max %d", len(r.Tests), MaxTestsPerReport))
	}
	if len(r.Jobs) > MaxJobsPerReport {
		return invalid("jobs", fmt.Sprintf("has %d entries, max %d", len(r.Jobs), MaxJobsPerReport))
	}
	for i, t := range r.Tests {
		p := fmt.Sprintf("tests[%d].", i)
		v.required(p+"name", t.Name)
		v.str(p+"suite", t.Suite)
		v.str(p+"package", t.Package)
		v.oneOf(p+"status", t.Status, statuses, false)
		v.nonNeg(p+"duration_ms", t.DurationMS)
		v.nonNeg(p+"retry_count", int64(t.RetryCount))
		if v.err != nil {
			return v.err
		}
	}
	for i, j := range r.Jobs {
		p := fmt.Sprintf("jobs[%d].", i)
		v.str(p+"job_id", j.JobID)
		v.required(p+"name", j.Name)
		v.oneOf(p+"runner_class", j.RunnerClass, runnerClass, true)
		v.oneOf(p+"conclusion", j.Conclusion, conclusions, true)
		v.nonNeg(p+"queue_ms", j.QueueMS)
		v.nonNeg(p+"run_ms", j.RunMS)
		v.str(p+"slowest_step", j.SlowestStep)
		v.nonNeg(p+"slowest_step_ms", j.SlowestStepMS)
		if v.err != nil {
			return v.err
		}
	}
	return nil
}

// ValidateReportTimes rejects a report whose started_at or completed_at lies
// more than MaxClockSkew after now: a far-future completed_at would count in
// every window, stay last in every series and never age out of retention.
// A zero time is not reported and passes.
func ValidateReportTimes(r Report, now time.Time) error {
	limit := now.Add(MaxClockSkew)
	for _, f := range []struct {
		name string
		at   time.Time
	}{{"started_at", r.StartedAt}, {"completed_at", r.CompletedAt}} {
		if f.at.After(limit) {
			return invalid(f.name, fmt.Sprintf("is more than %s in the future", MaxClockSkew))
		}
	}
	return nil
}

func invalid(field, reason string) error { return &ValidationError{Field: field, Reason: reason} }

// validator records the first violation; later checks become no-ops.
type validator struct{ err error }

func (v *validator) fail(field, reason string) {
	if v.err == nil {
		v.err = invalid(field, reason)
	}
}

func (v *validator) str(field, s string) {
	if len(s) > MaxNameBytes {
		v.fail(field, fmt.Sprintf("is %d bytes, max %d", len(s), MaxNameBytes))
		return
	}
	if !utf8.ValidString(s) {
		v.fail(field, "is not valid UTF-8")
		return
	}
	if strings.ContainsFunc(s, unicode.IsControl) {
		v.fail(field, "contains a control character")
	}
}

func (v *validator) required(field, s string) {
	if s == "" {
		v.fail(field, "is required")
		return
	}
	v.str(field, s)
}

func (v *validator) oneOf(field, s string, allowed map[string]bool, optional bool) {
	if s == "" && optional {
		return
	}
	if !allowed[s] {
		v.fail(field, fmt.Sprintf("%s %q", errNotInEnum, s))
	}
}

func (v *validator) nonNeg(field string, n int64) {
	if n < 0 {
		v.fail(field, "must be >= 0")
	}
}

func (v *validator) sha(field, s string) {
	if s == "" {
		return
	}
	if len(s) < 7 || len(s) > 64 {
		v.fail(field, "must be 7..64 hex characters")
		return
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			v.fail(field, "must be 7..64 hex characters")
			return
		}
	}
}

// sanitizeName makes parser-derived names valid report strings: control
// characters become spaces and the result is truncated to MaxNameBytes on a
// rune boundary.
func sanitizeName(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) <= MaxNameBytes {
		return s
	}
	cut := MaxNameBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
