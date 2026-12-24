package devops_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/devops"
)

func validReport() devops.Report {
	hit := true
	return devops.Report{
		Schema:     devops.ReportSchemaV1,
		Repo:       "tehomio/lotan",
		RunID:      "123",
		Attempt:    1,
		Workflow:   "ci",
		Suite:      "tier1-integration",
		HeadSHA:    "abc1234",
		Conclusion: devops.ConclusionSuccess,
		DurationMS: 90_000,
		QueueMS:    30_000,
		CacheHit:   &hit,
		Source:     devops.SourceGoTestJSON,
		Tests:      []devops.TestCase{{Name: "TestA", Package: "p", Status: devops.StatusPass, DurationMS: 10}},
		Jobs:       []devops.JobTiming{{JobID: "1", Name: "go-test", RunnerClass: devops.RunnerUbuntu, RunMS: 5}},
	}
}

func TestValidateReportAcceptsWellFormedReport(t *testing.T) {
	t.Parallel()
	if err := devops.ValidateReport(validReport()); err != nil {
		t.Fatalf("ValidateReport() = %v, want nil", err)
	}
}

func TestValidateReportRejectsContractViolationsNamingTheField(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		edit  func(*devops.Report)
		field string
	}{
		{"wrong schema", func(r *devops.Report) { r.Schema = "lotan.devops.report/v2" }, "schema"},
		{"attempt zero", func(r *devops.Report) { r.Attempt = 0 }, "attempt"},
		{"short sha", func(r *devops.Report) { r.HeadSHA = "abc12" }, "head_sha"},
		{"non-hex sha", func(r *devops.Report) { r.HeadSHA = "zzzzzzz" }, "head_sha"},
		{"control char", func(r *devops.Report) { r.Workflow = "ci\nrm -rf" }, "workflow"},
		{"oversized string", func(r *devops.Report) { r.Branch = strings.Repeat("b", devops.MaxNameBytes+1) }, "branch"},
		{"unknown conclusion", func(r *devops.Report) { r.Conclusion = "green" }, "conclusion"},
		{"unknown source", func(r *devops.Report) { r.Source = "xunit" }, "source"},
		{"negative duration", func(r *devops.Report) { r.DurationMS = -1 }, "duration_ms"},
		{"negative queue", func(r *devops.Report) { r.QueueMS = -1 }, "queue_ms"},
		{"unknown test status", func(r *devops.Report) { r.Tests[0].Status = "passed" }, "tests[0].status"},
		{"missing test name", func(r *devops.Report) { r.Tests[0].Name = "" }, "tests[0].name"},
		{"negative retry", func(r *devops.Report) { r.Tests[0].RetryCount = -1 }, "tests[0].retry_count"},
		{"unknown runner", func(r *devops.Report) { r.Jobs[0].RunnerClass = "arm" }, "jobs[0].runner_class"},
		{"negative job run", func(r *devops.Report) { r.Jobs[0].RunMS = -5 }, "jobs[0].run_ms"},
		{"too many tests", func(r *devops.Report) {
			r.Tests = make([]devops.TestCase, devops.MaxTestsPerReport+1)
		}, "tests"},
		{"too many jobs", func(r *devops.Report) {
			r.Jobs = make([]devops.JobTiming, devops.MaxJobsPerReport+1)
		}, "jobs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := validReport()
			tc.edit(&r)
			err := devops.ValidateReport(r)
			if !errors.Is(err, devops.ErrInvalidReport) {
				t.Fatalf("ValidateReport() = %v, want ErrInvalidReport", err)
			}
			var ve *devops.ValidationError
			if !errors.As(err, &ve) || ve.Field != tc.field {
				t.Fatalf("ValidateReport() field = %v, want %q", err, tc.field)
			}
		})
	}
}

func TestRunMSSeparatesQueueWaitFromExecution(t *testing.T) {
	t.Parallel()
	if got := validReport().RunMS(); got != 60_000 {
		t.Fatalf("RunMS() = %d, want 60000", got)
	}
	if got := devops.RunMS(1_000, 5_000); got != 0 {
		t.Fatalf("RunMS(queue > duration) = %d, want 0", got)
	}
}
