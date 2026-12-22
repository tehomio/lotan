package hubforge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/forge"
)

const runsPath = "GET /repos/tehomio/lotan/actions/runs"

func runsBody() map[string]any {
	return map[string]any{"workflow_runs": []map[string]any{{
		"id": 11, "name": "ci", "workflow_id": 5, "head_sha": sha40, "head_branch": "main", "event": "push",
		"status": "completed", "conclusion": "success", "html_url": "https://github.com/tehomio/lotan/actions/runs/11",
		"run_attempt": 2, "created_at": "2026-01-01T10:00:00Z", "run_started_at": "2026-01-01T10:00:30Z",
		"updated_at": "2026-01-01T10:05:30Z",
	}}}
}

func TestListWorkflowRunsSplitsQueueFromRunAndSendsIfNoneMatch(t *testing.T) {
	g := newFakeGitHub(t)
	g.handle("/repos/tehomio/lotan/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		writeJSON(w, http.StatusOK, runsBody())
	})
	c := newTestClient(t, g)

	first, err := c.ListWorkflowRuns(context.Background(), repoLotan, forge.WorkflowRunsOptions{})
	if err != nil || first.NotModified || len(first.Runs) != 1 {
		t.Fatalf("first poll = %+v, %v; want one run, modified", first, err)
	}
	run := first.Runs[0]
	if run.ID != 11 || run.Attempt != 2 || run.Workflow != "ci" || run.QueueMS != 30_000 || run.DurationMS != 300_000 {
		t.Errorf("run = %+v; want id 11 attempt 2 ci queue 30s duration 300s", run)
	}
	q := g.find(runsPath)[0].query
	if q.Get("status") != "completed" || q.Get("per_page") != "100" {
		t.Errorf("query = %v; want status=completed&per_page=100", q)
	}

	second, err := c.ListWorkflowRuns(context.Background(), repoLotan, forge.WorkflowRunsOptions{})
	if err != nil || !second.NotModified || len(second.Runs) != 0 {
		t.Fatalf("second poll = %+v, %v; want NotModified with no runs", second, err)
	}
}

func TestActionsPollingStopsBelowTheRateLimitFloorUntilReset(t *testing.T) {
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	reset := now.Add(10 * time.Minute)
	g := newFakeGitHub(t)
	g.handle("/repos/tehomio/lotan/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "99")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
		w.Header().Set("Link", `<`+g.srv.URL+`/repos/tehomio/lotan/actions/runs?page=2>; rel="next"`)
		writeJSON(w, http.StatusOK, runsBody())
	})
	g.json("/repos/tehomio/lotan/actions/runs/11/attempts/1/jobs", http.StatusOK, map[string]any{"jobs": []any{}})
	c := newTestClient(t, g)
	c.now = func() time.Time { return now }

	res, err := c.ListWorkflowRuns(context.Background(), repoLotan, forge.WorkflowRunsOptions{MaxPages: 3})
	if err != nil || !res.Throttled || res.RateLimitRemaining != 99 || len(res.Runs) != 1 {
		t.Fatalf("poll = %+v, %v; want throttled after page 1 with remaining 99", res, err)
	}
	if n := g.count(); n != 1 {
		t.Fatalf("requests = %d, want 1 (no paging below the floor)", n)
	}

	var quota *forge.QuotaLowError
	if _, err := c.ListRunJobs(context.Background(), repoLotan, 11, 1); !errors.As(err, &quota) || quota.RetryAfter != 10*time.Minute {
		t.Fatalf("ListRunJobs err = %v, want 10m QuotaLowError", err)
	}
	if n := g.count(); n != 1 {
		t.Fatalf("requests = %d, want the refused poll to make none", n)
	}

	now = reset.Add(time.Second)
	if _, err := c.ListRunJobs(context.Background(), repoLotan, 11, 1); err != nil {
		t.Fatalf("after reset: %v", err)
	}
}

func TestListRunJobsDerivesTimingsRunnerClassAndOnlyKnownCacheHits(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("/repos/tehomio/lotan/actions/runs/11/attempts/2/jobs", http.StatusOK, map[string]any{"jobs": []map[string]any{
		{
			"id": 1, "run_id": 11, "run_attempt": 2, "name": "test", "status": "completed", "conclusion": "success",
			"created_at": "2026-01-01T10:00:00Z", "started_at": "2026-01-01T10:00:20Z", "completed_at": "2026-01-01T10:03:20Z",
			"labels": []string{"ubuntu-latest"},
			"steps": []map[string]any{
				{"number": 1, "name": "Set up job", "conclusion": "success", "started_at": "2026-01-01T10:00:20Z", "completed_at": "2026-01-01T10:00:22Z"},
				{"number": 2, "name": "Run tests", "conclusion": "success", "started_at": "2026-01-01T10:00:22Z", "completed_at": "2026-01-01T10:03:10Z"},
			},
		},
		{
			"id": 2, "run_id": 11, "name": "build", "status": "completed", "conclusion": "success",
			"created_at": "2026-01-01T10:00:00Z", "started_at": "2026-01-01T10:00:05Z", "completed_at": "2026-01-01T10:01:05Z",
			"labels": []string{"self-hosted", "linux"},
			"steps": []map[string]any{
				{"number": 1, "name": "Restore (cache hit)", "conclusion": "success", "started_at": "2026-01-01T10:00:05Z", "completed_at": "2026-01-01T10:00:06Z"},
			},
		},
		{"id": 3, "run_id": 11, "name": "lint", "status": "queued", "created_at": "2026-01-01T10:00:00Z", "labels": []string{"gpu"}},
	}})
	c := newTestClient(t, g)

	res, err := c.ListRunJobs(context.Background(), repoLotan, 11, 2)
	if err != nil || res.Throttled || len(res.Jobs) != 3 {
		t.Fatalf("ListRunJobs = %+v, %v; want 3 jobs", res, err)
	}
	test, build, lint := res.Jobs[0], res.Jobs[1], res.Jobs[2]
	if test.Attempt != 2 || test.QueueMS != 20_000 || test.RunMS != 180_000 || test.RunnerClass != forge.RunnerUbuntu ||
		test.SlowestStep != "Run tests" || test.SlowestStepMS != 168_000 || test.CacheHit != nil {
		t.Errorf("test job = %+v; want attempt 2 queue 20s run 180s ubuntu slowest 'Run tests' 168s, nil cache_hit", test)
	}
	if build.Attempt != 2 || build.RunnerClass != forge.RunnerSelfHosted || build.CacheHit == nil || !*build.CacheHit {
		t.Errorf("build job = %+v; want self_hosted with cache_hit true", build)
	}
	if lint.RunnerClass != forge.RunnerOther || lint.QueueMS != 0 || lint.RunMS != 0 || lint.CacheHit != nil {
		t.Errorf("lint job = %+v; want other runner, no timings, nil cache_hit", lint)
	}
	if got := g.requests()[0]; got.path != "/repos/tehomio/lotan/actions/runs/11/attempts/2/jobs" || got.query.Get("per_page") != "100" {
		t.Errorf("request = %s %v", got.path, got.query)
	}
}

func TestListRunJobsReadsAtMostTwoPages(t *testing.T) {
	g := newFakeGitHub(t)
	g.handle("/repos/tehomio/lotan/actions/runs/11/attempts/1/jobs", func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if r.URL.Query().Get("page") == "2" {
			page = 2
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/tehomio/lotan/actions/runs/11/attempts/1/jobs?page=%d>; rel="next"`, g.srv.URL, page+1))
		writeJSON(w, http.StatusOK, map[string]any{"jobs": []map[string]any{{"id": page, "name": "j"}}})
	})
	c := newTestClient(t, g)

	res, err := c.ListRunJobs(context.Background(), repoLotan, 11, 1)
	ids := []int64{}
	for _, j := range res.Jobs {
		ids = append(ids, j.ID)
	}
	if err != nil || !slices.Equal(ids, []int64{1, 2}) || g.count() != 2 {
		t.Fatalf("jobs %v in %d requests, err %v; want jobs [1 2] in 2 requests", ids, g.count(), err)
	}
}
