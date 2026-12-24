// Layer 1 GitHub Actions run and job polling.

package hubforge

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubstore"
)

// ListWorkflowRuns polls GET /repos/{owner}/{repo}/actions/runs?status=
// completed&per_page=100 for repo's completed workflow runs, newest first.
//
// Requests are conditional: the client's ETag cache sends If-None-Match, and a
// 304 on the first page is a NotModified result with no runs and no quota
// spent. Paging stops, flagged Throttled, when X-RateLimit-Remaining falls
// below forge.ActionsRateLimitFloor (100), and further Actions polls are
// refused with a *forge.QuotaLowError until X-RateLimit-Reset. The result
// type is the one internal/forge's standalone gh adapter returns.
func (c *Client) ListWorkflowRuns(ctx context.Context, repo hubstore.Repo, opts forge.WorkflowRunsOptions) (forge.WorkflowRunsResult, error) {
	res := forge.WorkflowRunsResult{RateLimitRemaining: forge.RateLimitUnknown}
	ref, err := c.resolve(repo)
	if err != nil {
		return res, err
	}
	if err := c.actionsOpen(); err != nil {
		return res, err
	}
	q := url.Values{"status": {"completed"}, "per_page": {strconv.Itoa(forge.ActionsPerPage)}}
	if opts.Branch != "" {
		q.Set("branch", opts.Branch)
	}
	next := c.endpoint(c.repoPath(ref, "/actions/runs"), q)
	for page := 1; page <= opts.Pages() && next != ""; page++ {
		r, err := c.send(ctx, http.MethodGet, next, nil)
		if err != nil {
			return res, err
		}
		throttled := c.actionsObserve(r.header, &res.RateLimitRemaining)
		if r.notModified && page == 1 {
			res.NotModified, res.Throttled = true, throttled
			return res, nil
		}
		runs, err := forge.ParseActionsRuns(r.body)
		if err != nil {
			return res, errActionsUnreadable
		}
		res.Runs = append(res.Runs, runs...)
		if throttled {
			res.Throttled = true
			return res, nil
		}
		if next, err = c.nextLink(r.header); err != nil {
			return res, err
		}
	}
	return res, nil
}

// ListRunJobs reads the jobs and steps of one attempt of run runID
// (GET /repos/{owner}/{repo}/actions/runs/{run_id}/attempts/{attempt}/jobs?
// per_page=100, at most forge.MaxRunJobPages pages), with the queue/run split,
// slowest step, closed-set runner class and non-fabricated cache verdict of
// forge.ActionsJob, under the same rate-limit guard as ListWorkflowRuns.
func (c *Client) ListRunJobs(ctx context.Context, repo hubstore.Repo, runID int64, attempt int) (forge.RunJobsResult, error) {
	res := forge.RunJobsResult{RateLimitRemaining: forge.RateLimitUnknown}
	if runID <= 0 || attempt < 1 {
		return res, fmt.Errorf("hubforge: run %d attempt %d is not a valid run attempt", runID, attempt)
	}
	ref, err := c.resolve(repo)
	if err != nil {
		return res, err
	}
	if err := c.actionsOpen(); err != nil {
		return res, err
	}
	p := c.repoPath(ref, "/actions/runs/"+strconv.FormatInt(runID, 10)+"/attempts/"+strconv.Itoa(attempt)+"/jobs")
	next := c.endpoint(p, url.Values{"per_page": {strconv.Itoa(forge.ActionsPerPage)}})
	for page := 1; page <= forge.MaxRunJobPages && next != ""; page++ {
		r, err := c.send(ctx, http.MethodGet, next, nil)
		if err != nil {
			return res, err
		}
		throttled := c.actionsObserve(r.header, &res.RateLimitRemaining)
		jobs, err := forge.ParseActionsJobs(r.body, attempt)
		if err != nil {
			return res, errActionsUnreadable
		}
		res.Jobs = append(res.Jobs, jobs...)
		if throttled {
			res.Throttled = true
			return res, nil
		}
		if next, err = c.nextLink(r.header); err != nil {
			return res, err
		}
	}
	return res, nil
}

var errActionsUnreadable = fmt.Errorf("hubforge: %w", forge.ErrActionsUnreadable)

// actionsOpen refuses an Actions poll while the quota guard is closed.
func (c *Client) actionsOpen() error {
	if wait := c.actionsGuard.Wait(c.clock()); wait > 0 {
		return &forge.QuotaLowError{RetryAfter: wait}
	}
	return nil
}

// actionsObserve folds a response's quota headers into the guard and
// *remaining, and reports whether the quota is below the floor.
func (c *Client) actionsObserve(h http.Header, remaining *int) bool {
	rem, reset := forge.ParseRateLimit(h.Get("X-RateLimit-Remaining"), h.Get("X-RateLimit-Reset"))
	if rem != forge.RateLimitUnknown {
		*remaining = rem
	}
	return c.actionsGuard.Observe(rem, reset, c.clock())
}
