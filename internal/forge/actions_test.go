package forge

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

const (
	ghRunsOK = "HTTP/2.0 200 OK\r\nEtag: W/\"v1\"\r\nX-Ratelimit-Remaining: 4000\r\n\r\n" +
		`{"workflow_runs":[{"id":11,"name":"ci","workflow_id":5,"head_sha":"abc1234","head_branch":"main","event":"push",` +
		`"status":"completed","conclusion":"success","run_attempt":2,"created_at":"2026-01-01T10:00:00Z",` +
		`"run_started_at":"2026-01-01T10:00:30Z","updated_at":"2026-01-01T10:05:30Z"}]}`
	ghNotModified = "HTTP/2.0 304 Not Modified\r\nX-Ratelimit-Remaining: 3999\r\n\r\n"
)

func TestForgeGitHubListWorkflowRunsIsConditionalAndSplitsQueueFromRun(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api", "--include"}, ghRunsOK, 0)
	runner.Register([]string{"gh", "api", "--include", "-H", `If-None-Match: W/"v1"`}, ghNotModified, 1)
	g := NewGitHub(config.DefaultForge(), runner, "/repo")

	first, err := g.ListWorkflowRuns(WorkflowRunsOptions{})
	if err != nil || first.NotModified || len(first.Runs) != 1 {
		t.Fatalf("first poll = %+v, %v; want one run", first, err)
	}
	run := first.Runs[0]
	if run.ID != 11 || run.Attempt != 2 || run.QueueMS != 30_000 || run.DurationMS != 300_000 {
		t.Errorf("run = %+v; want id 11 attempt 2 queue 30s duration 300s", run)
	}
	if path := runner.Calls[0][len(runner.Calls[0])-1]; !strings.HasPrefix(path, "repos/{owner}/{repo}/actions/runs?") ||
		!strings.Contains(path, "status=completed") || !strings.Contains(path, "per_page=100") {
		t.Errorf("gh path = %q; want the completed-runs endpoint", path)
	}

	second, err := g.ListWorkflowRuns(WorkflowRunsOptions{})
	if err != nil || !second.NotModified || len(second.Runs) != 0 {
		t.Fatalf("second poll = %+v, %v; want NotModified with no runs", second, err)
	}
}

func TestForgeGitHubActionsPollingStopsBelowTheRateLimitFloorUntilReset(t *testing.T) {
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	reset := now.Add(10 * time.Minute)
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api", "--include"},
		fmt.Sprintf("HTTP/2.0 200 OK\r\nX-Ratelimit-Remaining: 99\r\nX-Ratelimit-Reset: %d\r\n\r\n", reset.Unix())+
			`{"jobs":[]}`, 0)
	g := NewGitHub(config.DefaultForge(), runner, "/repo")
	g.actions.now = func() time.Time { return now }

	res, err := g.ListRunJobs(11, 1)
	if err != nil || !res.Throttled || res.RateLimitRemaining != 99 {
		t.Fatalf("ListRunJobs = %+v, %v; want throttled, remaining 99", res, err)
	}
	if _, err := g.ListWorkflowRuns(WorkflowRunsOptions{}); err == nil || !strings.Contains(err.Error(), "retry in 10m0s") {
		t.Fatalf("poll while closed err = %v, want a 10m quota refusal", err)
	}
	if n := len(runner.Calls); n != 1 {
		t.Fatalf("gh calls = %d, want the refused poll to run none", n)
	}
	now = reset.Add(time.Second)
	if _, err := g.ListWorkflowRuns(WorkflowRunsOptions{}); err != nil {
		t.Fatalf("after reset: %v", err)
	}
}

func TestForgeGitHubListRunJobsDerivesTimingsRunnerClassAndOnlyKnownCacheHits(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api", "--include"}, "HTTP/2.0 200 OK\n\n"+`{"jobs":[
		{"id":1,"run_id":11,"run_attempt":2,"name":"test","status":"completed","conclusion":"success",
		 "created_at":"2026-01-01T10:00:00Z","started_at":"2026-01-01T10:00:20Z","completed_at":"2026-01-01T10:03:20Z",
		 "labels":["macos-14"],"steps":[
		  {"number":1,"name":"Set up job","conclusion":"success","started_at":"2026-01-01T10:00:20Z","completed_at":"2026-01-01T10:00:22Z"},
		  {"number":2,"name":"Run tests","conclusion":"success","started_at":"2026-01-01T10:00:22Z","completed_at":"2026-01-01T10:03:10Z"}]},
		{"id":2,"run_id":11,"name":"build","status":"completed","labels":["self-hosted"],"steps":[
		  {"number":1,"name":"Cache miss","started_at":"2026-01-01T10:00:05Z","completed_at":"2026-01-01T10:00:06Z"}]}]}`, 0)
	g := NewGitHub(config.DefaultForge(), runner, "/repo")

	res, err := g.ListRunJobs(11, 2)
	if err != nil || len(res.Jobs) != 2 {
		t.Fatalf("ListRunJobs = %+v, %v; want 2 jobs", res, err)
	}
	if want := "repos/{owner}/{repo}/actions/runs/11/attempts/2/jobs?per_page=100&page=1"; !slices.Contains(runner.Calls[0], want) {
		t.Errorf("gh argv = %v; want path %q", runner.Calls[0], want)
	}
	test, build := res.Jobs[0], res.Jobs[1]
	if test.Attempt != 2 || test.QueueMS != 20_000 || test.RunMS != 180_000 || test.RunnerClass != RunnerMacOS ||
		test.SlowestStep != "Run tests" || test.SlowestStepMS != 168_000 || test.CacheHit != nil {
		t.Errorf("test job = %+v; want attempt 2 queue 20s run 180s macos slowest 'Run tests', nil cache_hit", test)
	}
	if build.RunnerClass != RunnerSelfHosted || build.CacheHit == nil || *build.CacheHit {
		t.Errorf("build job = %+v; want self_hosted with cache_hit false", build)
	}
}

func TestForgeGitHubActionsNeedsAGHRunner(t *testing.T) {
	if _, err := (&GitHub{}).ListWorkflowRuns(WorkflowRunsOptions{}); err != ErrNoCommandLine {
		t.Errorf("err = %v, want ErrNoCommandLine", err)
	}
}
