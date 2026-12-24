// Layer 1 GitHub Actions run and job polling, shared by the standalone gh
// adapter (this file) and the pure-Go internal/hubforge client, which reuses
// the types, the wire parsers and the rate-limit guard below so both return
// identical structs.
//
// The blank line below keeps this header out of package-doc position:
// forge.go owns this package's doc comment.

package forge

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/process"
)

const (
	// ActionsRateLimitFloor is the X-RateLimit-Remaining below which Actions
	// polling stops for the tick and is refused until the quota resets.
	ActionsRateLimitFloor = 100
	// ActionsPerPage is the page size of the run and job lists.
	ActionsPerPage = 100
	// MaxRunJobPages bounds how many pages of one attempt's jobs are read.
	MaxRunJobPages = 2
	// DefaultRunPages is how many pages of runs are read when
	// WorkflowRunsOptions.MaxPages is zero.
	DefaultRunPages = 1
	// MaxRunPages bounds WorkflowRunsOptions.MaxPages.
	MaxRunPages = 10
	// RateLimitUnknown is RateLimitRemaining when GitHub sent no
	// X-RateLimit-Remaining header.
	RateLimitUnknown = -1

	minGuardWait = 5 * time.Second
	maxGuardWait = 15 * time.Minute
)

// ErrActionsQuotaLow is the cause of a refused Actions poll: the last answer
// reported fewer than ActionsRateLimitFloor requests remaining.
var ErrActionsQuotaLow = errors.New("forge: GitHub API quota is below the Actions polling floor")

// QuotaLowError is the error of an Actions poll refused while the rate-limit
// guard is closed; no request was made. RetryAfter is the wait until the
// quota resets (clamped to 5s..15m).
type QuotaLowError struct{ RetryAfter time.Duration }

func (e *QuotaLowError) Error() string {
	return fmt.Sprintf("%v: retry in %s", ErrActionsQuotaLow, e.RetryAfter.Round(time.Second))
}

func (e *QuotaLowError) Unwrap() error { return ErrActionsQuotaLow }

// Runner classes: the closed set of ActionsJob.RunnerClass values.
const (
	RunnerUbuntu     = "ubuntu"
	RunnerMacOS      = "macos"
	RunnerWindows    = "windows"
	RunnerSelfHosted = "self_hosted"
	RunnerOther      = "other"
)

// ActionsRun is one completed GitHub Actions workflow run (one attempt).
//
// QueueMS is max(0, StartedAt-CreatedAt) and DurationMS is
// max(0, CompletedAt-StartedAt), where StartedAt is run_started_at and
// CompletedAt is updated_at; a run without run_started_at reads StartedAt =
// CreatedAt. Status and Conclusion are GitHub's own values, unmapped.
type ActionsRun struct {
	ID          int64
	Attempt     int
	WorkflowID  int64
	Workflow    string
	Branch      string
	HeadSHA     string
	Event       string
	Status      string
	Conclusion  string
	URL         string
	CreatedAt   time.Time
	StartedAt   time.Time
	CompletedAt time.Time
	QueueMS     int64
	DurationMS  int64
}

// ActionsStep is one step of a job. DurationMS is 0 when GitHub reported no
// usable start and end.
type ActionsStep struct {
	Number      int
	Name        string
	Conclusion  string
	StartedAt   time.Time
	CompletedAt time.Time
	DurationMS  int64
}

// ActionsJob is one job of one run attempt. QueueMS is
// max(0, StartedAt-CreatedAt) and RunMS is max(0, CompletedAt-StartedAt); both
// are 0 when the timestamps they need are missing. RunnerClass is one of the
// Runner* constants. CacheHit is nil unless the step names say outright
// whether the cache hit (see deriveCacheHit); it is never guessed.
type ActionsJob struct {
	ID            int64
	RunID         int64
	Attempt       int
	Name          string
	Status        string
	Conclusion    string
	RunnerClass   string
	CreatedAt     time.Time
	StartedAt     time.Time
	CompletedAt   time.Time
	QueueMS       int64
	RunMS         int64
	CacheHit      *bool
	SlowestStep   string
	SlowestStepMS int64
	Steps         []ActionsStep
}

// WorkflowRunsOptions narrows one ListWorkflowRuns poll.
type WorkflowRunsOptions struct {
	// Branch, when non-empty, lists only runs of that head branch.
	Branch string
	// MaxPages caps the pages read (100 runs each, newest first); zero means
	// DefaultRunPages and values above MaxRunPages are lowered to it.
	MaxPages int
}

// Pages is the effective page cap.
func (o WorkflowRunsOptions) Pages() int {
	switch {
	case o.MaxPages <= 0:
		return DefaultRunPages
	case o.MaxPages > MaxRunPages:
		return MaxRunPages
	}
	return o.MaxPages
}

// WorkflowRunsResult is one ListWorkflowRuns poll.
type WorkflowRunsResult struct {
	// Runs are the completed runs read, newest first; empty when NotModified.
	Runs []ActionsRun
	// NotModified is true when GitHub answered 304 to the conditional request
	// for the first page: nothing changed since the last poll, no quota spent.
	NotModified bool
	// Throttled is true when paging stopped early because
	// X-RateLimit-Remaining fell below ActionsRateLimitFloor; Runs are what
	// was read so far and further polls are refused until the quota resets.
	Throttled bool
	// RateLimitRemaining is the last X-RateLimit-Remaining seen, or
	// RateLimitUnknown.
	RateLimitRemaining int
}

// RunJobsResult is one ListRunJobs read.
type RunJobsResult struct {
	Jobs []ActionsJob
	// Throttled is true when paging stopped early on the rate-limit floor;
	// Jobs may be incomplete.
	Throttled          bool
	RateLimitRemaining int
}

// ---- wire ----

type actionsRunWire struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	WorkflowID   int64  `json:"workflow_id"`
	HeadSHA      string `json:"head_sha"`
	HeadBranch   string `json:"head_branch"`
	Event        string `json:"event"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	HTMLURL      string `json:"html_url"`
	RunAttempt   int    `json:"run_attempt"`
	CreatedAt    string `json:"created_at"`
	RunStartedAt string `json:"run_started_at"`
	UpdatedAt    string `json:"updated_at"`
}

type actionsJobWire struct {
	ID          int64    `json:"id"`
	RunID       int64    `json:"run_id"`
	RunAttempt  int      `json:"run_attempt"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	Conclusion  string   `json:"conclusion"`
	CreatedAt   string   `json:"created_at"`
	StartedAt   string   `json:"started_at"`
	CompletedAt string   `json:"completed_at"`
	Labels      []string `json:"labels"`
	Steps       []struct {
		Number      int    `json:"number"`
		Name        string `json:"name"`
		Conclusion  string `json:"conclusion"`
		StartedAt   string `json:"started_at"`
		CompletedAt string `json:"completed_at"`
	} `json:"steps"`
}

// ErrActionsUnreadable is returned by the parsers for a body that is not the
// expected JSON.
var ErrActionsUnreadable = errors.New("forge: a GitHub Actions response is unreadable")

// ParseActionsRuns decodes one GET /actions/runs page body.
func ParseActionsRuns(body []byte) ([]ActionsRun, error) {
	var page struct {
		Runs []actionsRunWire `json:"workflow_runs"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, ErrActionsUnreadable
	}
	out := make([]ActionsRun, 0, len(page.Runs))
	for _, w := range page.Runs {
		r := ActionsRun{
			ID: w.ID, Attempt: max(w.RunAttempt, 1), WorkflowID: w.WorkflowID, Workflow: w.Name,
			Branch: w.HeadBranch, HeadSHA: w.HeadSHA, Event: w.Event, Status: w.Status,
			Conclusion: w.Conclusion, URL: w.HTMLURL,
			CreatedAt: parseTime(w.CreatedAt), StartedAt: parseTime(w.RunStartedAt), CompletedAt: parseTime(w.UpdatedAt),
		}
		if r.StartedAt.IsZero() {
			r.StartedAt = r.CreatedAt
		}
		r.QueueMS = spanMS(r.CreatedAt, r.StartedAt)
		r.DurationMS = spanMS(r.StartedAt, r.CompletedAt)
		out = append(out, r)
	}
	return out, nil
}

// ParseActionsJobs decodes one GET /actions/runs/{id}/attempts/{n}/jobs page
// body. attempt is the attempt the page was requested for, used when a job
// carries none.
func ParseActionsJobs(body []byte, attempt int) ([]ActionsJob, error) {
	var page struct {
		Jobs []actionsJobWire `json:"jobs"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, ErrActionsUnreadable
	}
	out := make([]ActionsJob, 0, len(page.Jobs))
	for _, w := range page.Jobs {
		j := ActionsJob{
			ID: w.ID, RunID: w.RunID, Attempt: attempt, Name: w.Name, Status: w.Status, Conclusion: w.Conclusion,
			RunnerClass: runnerClass(w.Labels),
			CreatedAt:   parseTime(w.CreatedAt), StartedAt: parseTime(w.StartedAt), CompletedAt: parseTime(w.CompletedAt),
		}
		if w.RunAttempt > 0 {
			j.Attempt = w.RunAttempt
		}
		j.QueueMS = spanMS(j.CreatedAt, j.StartedAt)
		j.RunMS = spanMS(j.StartedAt, j.CompletedAt)
		for _, s := range w.Steps {
			st := ActionsStep{
				Number: s.Number, Name: s.Name, Conclusion: s.Conclusion,
				StartedAt: parseTime(s.StartedAt), CompletedAt: parseTime(s.CompletedAt),
			}
			st.DurationMS = spanMS(st.StartedAt, st.CompletedAt)
			j.Steps = append(j.Steps, st)
			if st.DurationMS > j.SlowestStepMS {
				j.SlowestStep, j.SlowestStepMS = st.Name, st.DurationMS
			}
		}
		j.CacheHit = deriveCacheHit(j.Steps)
		out = append(out, j)
	}
	return out, nil
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// spanMS is max(0, to-from) in milliseconds, 0 when either end is unset.
func spanMS(from, to time.Time) int64 {
	if from.IsZero() || to.IsZero() || !to.After(from) {
		return 0
	}
	return to.Sub(from).Milliseconds()
}

// runnerClass maps a job's runner labels onto the closed set: self-hosted
// wins, then the first GitHub-hosted ubuntu/macos/windows label, else other.
func runnerClass(labels []string) string {
	class := RunnerOther
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		switch {
		case l == "self-hosted" || l == "self_hosted":
			return RunnerSelfHosted
		case class != RunnerOther:
		case strings.HasPrefix(l, "ubuntu"):
			class = RunnerUbuntu
		case strings.HasPrefix(l, "macos"):
			class = RunnerMacOS
		case strings.HasPrefix(l, "windows"):
			class = RunnerWindows
		}
	}
	return class
}

// deriveCacheHit reads a cache verdict only from step names that state one
// ("cache hit" or "cache miss"). The jobs API exposes no cache outcome, so
// anything else, and any contradiction, is nil: unknown, never a guess.
func deriveCacheHit(steps []ActionsStep) *bool {
	var hit, miss bool
	for _, s := range steps {
		n := strings.ToLower(s.Name)
		hit = hit || strings.Contains(n, "cache hit")
		miss = miss || strings.Contains(n, "cache miss")
	}
	if hit == miss {
		return nil
	}
	return &hit
}

// ---- rate-limit guard ----

// RateGuard is the Actions polling quota guard: once a response reports
// X-RateLimit-Remaining below ActionsRateLimitFloor it stays closed until the
// quota resets. The zero value is open and ready; it is safe for concurrent
// use.
type RateGuard struct {
	mu    sync.Mutex
	until time.Time
}

// Wait is the time left until the guard reopens at now, 0 when open.
func (g *RateGuard) Wait(now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !now.Before(g.until) {
		return 0
	}
	return g.until.Sub(now)
}

// Observe records one response's quota headers and reports whether the quota
// is below the floor (closing the guard until resetEpoch, clamped to
// 5s..15m from now). remaining is RateLimitUnknown for a missing header, and
// resetEpoch 0 for a missing X-RateLimit-Reset.
func (g *RateGuard) Observe(remaining int, resetEpoch int64, now time.Time) bool {
	if remaining < 0 || remaining >= ActionsRateLimitFloor {
		return false
	}
	wait := minGuardWait
	if resetEpoch > 0 {
		wait = time.Unix(resetEpoch, 0).Sub(now)
	}
	wait = min(max(wait, minGuardWait), maxGuardWait)
	g.mu.Lock()
	defer g.mu.Unlock()
	if until := now.Add(wait); until.After(g.until) {
		g.until = until
	}
	return true
}

// ParseRateLimit reads the X-RateLimit-Remaining and X-RateLimit-Reset header
// values ("" when absent); rem is RateLimitUnknown and resetEpoch 0 when a
// value is absent or malformed.
func ParseRateLimit(remaining, reset string) (rem int, resetEpoch int64) {
	rem = RateLimitUnknown
	if n, err := strconv.Atoi(strings.TrimSpace(remaining)); err == nil && n >= 0 {
		rem = n
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(reset), 10, 64); err == nil && n > 0 {
		resetEpoch = n
	}
	return rem, resetEpoch
}

// ---- gh api ----

// actionsPoll is the GitHub adapter's Actions polling state: the rate-limit
// guard and the last ETag of each first-page runs query.
type actionsPoll struct {
	guard RateGuard
	now   func() time.Time // nil means time.Now; overridable in tests

	mu    sync.Mutex
	etags map[string]string
}

func (s *actionsPoll) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *actionsPoll) etag(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.etags[key]
}

func (s *actionsPoll) setETag(key, etag string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if etag == "" {
		delete(s.etags, key)
		return
	}
	if s.etags == nil {
		s.etags = map[string]string{}
	}
	s.etags[key] = etag
}

// ghResponse is one `gh api --include` answer.
type ghResponse struct {
	status  int
	headers map[string]string // lower-cased names
	body    string
}

// ListWorkflowRuns polls GET /repos/{owner}/{repo}/actions/runs?status=
// completed&per_page=100 through gh api. The first page is a conditional
// request (If-None-Match with the ETag of the last poll of the same query): a
// 304 is a NotModified result with no runs. Paging stops, flagged Throttled,
// when X-RateLimit-Remaining falls below ActionsRateLimitFloor, and further
// polls are refused with a *QuotaLowError until the quota resets.
func (g *GitHub) ListWorkflowRuns(opts WorkflowRunsOptions) (WorkflowRunsResult, error) {
	res := WorkflowRunsResult{RateLimitRemaining: RateLimitUnknown}
	if g.runner == nil {
		return res, ErrNoCommandLine
	}
	if err := g.actionsOpen(); err != nil {
		return res, err
	}
	q := url.Values{"status": {"completed"}, "per_page": {strconv.Itoa(ActionsPerPage)}}
	if opts.Branch != "" {
		q.Set("branch", opts.Branch)
	}
	base := "repos/{owner}/{repo}/actions/runs?" + q.Encode()
	for page := 1; page <= opts.Pages(); page++ {
		path := base + "&page=" + strconv.Itoa(page)
		etagKey := ""
		var extra []string
		if page == 1 {
			etagKey = base
			if etag := g.actions.etag(etagKey); etag != "" {
				extra = []string{"-H", "If-None-Match: " + etag}
			}
		}
		resp, err := g.ghInclude(path, extra)
		if err != nil {
			return res, err
		}
		throttled := g.actionsObserve(resp, &res.RateLimitRemaining)
		if resp.status == 304 {
			res.NotModified = page == 1
			res.Throttled = throttled
			return res, nil
		}
		if resp.status < 200 || resp.status > 299 {
			return res, fmt.Errorf("gh api %s: HTTP %d", path, resp.status)
		}
		runs, err := ParseActionsRuns([]byte(resp.body))
		if err != nil {
			return res, err
		}
		if page == 1 {
			g.actions.setETag(etagKey, resp.headers["etag"])
		}
		res.Runs = append(res.Runs, runs...)
		if throttled {
			res.Throttled = true
			return res, nil
		}
		if len(runs) < ActionsPerPage {
			break
		}
	}
	return res, nil
}

// ListRunJobs reads one run attempt's jobs and steps through gh api
// (GET /repos/{owner}/{repo}/actions/runs/{runID}/attempts/{attempt}/jobs,
// at most MaxRunJobPages pages), with the same rate-limit guard as
// ListWorkflowRuns.
func (g *GitHub) ListRunJobs(runID int64, attempt int) (RunJobsResult, error) {
	res := RunJobsResult{RateLimitRemaining: RateLimitUnknown}
	if g.runner == nil {
		return res, ErrNoCommandLine
	}
	if runID <= 0 || attempt < 1 {
		return res, fmt.Errorf("forge: run %d attempt %d is not a valid run attempt", runID, attempt)
	}
	if err := g.actionsOpen(); err != nil {
		return res, err
	}
	base := fmt.Sprintf("repos/{owner}/{repo}/actions/runs/%d/attempts/%d/jobs?per_page=%d", runID, attempt, ActionsPerPage)
	for page := 1; page <= MaxRunJobPages; page++ {
		path := base + "&page=" + strconv.Itoa(page)
		resp, err := g.ghInclude(path, nil)
		if err != nil {
			return res, err
		}
		throttled := g.actionsObserve(resp, &res.RateLimitRemaining)
		if resp.status < 200 || resp.status > 299 {
			return res, fmt.Errorf("gh api %s: HTTP %d", path, resp.status)
		}
		jobs, err := ParseActionsJobs([]byte(resp.body), attempt)
		if err != nil {
			return res, err
		}
		res.Jobs = append(res.Jobs, jobs...)
		if throttled {
			res.Throttled = true
			return res, nil
		}
		if len(jobs) < ActionsPerPage {
			break
		}
	}
	return res, nil
}

func (g *GitHub) actionsOpen() error {
	if wait := g.actions.guard.Wait(g.actions.clock()); wait > 0 {
		return &QuotaLowError{RetryAfter: wait}
	}
	return nil
}

// actionsObserve folds resp's quota headers into the guard and *remaining,
// and reports whether the quota is below the floor.
func (g *GitHub) actionsObserve(resp ghResponse, remaining *int) bool {
	rem, reset := ParseRateLimit(resp.headers["x-ratelimit-remaining"], resp.headers["x-ratelimit-reset"])
	if rem != RateLimitUnknown {
		*remaining = rem
	}
	return g.actions.guard.Observe(rem, reset, g.actions.clock())
}

// ghInclude runs `gh api --include [extra...] path` and parses the status
// line, headers and body. A non-zero exit is tolerated when gh still printed a
// status line (gh exits 1 on a 304 and on other non-2xx answers); with no
// status line it is an error.
func (g *GitHub) ghInclude(path string, extra []string) (ghResponse, error) {
	argv := append([]string{github.Bin, "api", "--include"}, extra...)
	argv = append(argv, path)
	result, err := g.runner.Run(argv, process.Options{Cwd: g.cwd, NoCheck: true})
	if err != nil {
		return ghResponse{}, err
	}
	resp, ok := parseGHInclude(result.Stdout)
	if !ok {
		return ghResponse{}, fmt.Errorf("gh api %s: exit %d: %s", path, result.ReturnCode, truncate(strings.TrimSpace(result.Stderr), 200))
	}
	return resp, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// parseGHInclude splits `gh api --include` output: "HTTP/x.y NNN Reason",
// header lines, a blank line, the body.
func parseGHInclude(out string) (ghResponse, bool) {
	out = strings.ReplaceAll(out, "\r\n", "\n")
	head, body, _ := strings.Cut(out, "\n\n")
	lines := strings.Split(strings.TrimSpace(head), "\n")
	fields := strings.Fields(lines[0])
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return ghResponse{}, false
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		return ghResponse{}, false
	}
	resp := ghResponse{status: status, headers: map[string]string{}, body: body}
	for _, l := range lines[1:] {
		if name, val, ok := strings.Cut(l, ":"); ok {
			resp.headers[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(val)
		}
	}
	return resp, true
}
