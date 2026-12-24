package hubserver

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/hubstore"
)

const (
	// actionDevOpsIngest is the hub_action_audit action name for DevOps
	// report ingestion.
	actionDevOpsIngest = "devops.ingest"

	// RoleDevOpsIngest is a per-repository DevOps ingest credential, valid
	// only on POST /api/v1/repos/{repoId}/devops/ingest for its own repo.
	RoleDevOpsIngest = "devops-ingest"

	// Bounds on one query's row reads.
	maxDevOpsRuns        = 5000
	maxDevOpsTests       = 20000
	maxDevOpsPoints      = 1000
	defaultDevOpsListMax = 100
	maxDevOpsListMax     = 500

	maxDevOpsAuditReason = 256
)

// devOpsWindows are the accepted ?window= values and their lengths.
var devOpsWindows = map[string]time.Duration{
	"7d":  7 * 24 * time.Hour,
	"14d": 14 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
}

// DevOpsIngestResult is what a DevOpsIngester reports for one stored report.
type DevOpsIngestResult struct {
	RunID               string `json:"runId"`
	Attempt             int    `json:"attempt"`
	JobsStored          int    `json:"jobsStored"`
	TestsStored         int    `json:"testsStored"`
	RegressionsDetected int    `json:"regressionsDetected"`
	Wakes               int    `json:"wakes"`
}

// DevOpsIngester authenticates per-repo ingest credentials and persists and
// evaluates reports delivered to POST /api/v1/repos/{repoId}/devops/ingest.
// With none configured the ingest route answers 503 and no ingest credential
// is accepted.
type DevOpsIngester interface {
	// AuthenticateIngest reports whether token is the ingest secret
	// configured for repoName ("owner/repo"), comparing the secret in
	// constant time and the name case-insensitively. An unknown or disabled
	// repository returns (false, nil).
	AuthenticateIngest(ctx context.Context, repoName, token string) (bool, error)
	// IngestDevOpsReport stores rep for hubRepoID (idempotently), runs the
	// incremental check and routes any confirmed wake. A report that fails
	// validation returns an error satisfying errors.Is(err,
	// devops.ErrInvalidReport).
	IngestDevOpsReport(ctx context.Context, hubRepoID string, rep devops.Report) (DevOpsIngestResult, error)
}

// DevOpsSLOSource optionally extends a DevOpsIngester: it supplies the SLO
// targets the summary route evaluates (ci_wall, ci_queue and cache_hit
// indicators). Without it the summary carries no SLO verdicts.
type DevOpsSLOSource interface {
	DevOpsSLOTargets(ctx context.Context, hubRepoID string) ([]devops.SLOTarget, error)
}

// PublishDevOps publishes a `devops` event for hubRepoID: what the server
// DevOps flow reports through after a tick.
func (s *Server) PublishDevOps(hubRepoID string) { s.reg.PublishHubChange(ChangeDevOps, hubRepoID) }

// devOpsIngestRepo reports whether r is POST /api/v1/repos/{repoId}/devops/ingest
// with a canonical path and returns the unescaped {repoId}.
func devOpsIngestRepo(r *http.Request) (string, bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	seg, ok := apiSegments(r)
	if !ok || len(seg) != 6 || seg[0] != "api" || seg[1] != "v1" || seg[2] != "repos" || seg[4] != "devops" || seg[5] != "ingest" {
		return "", false
	}
	return seg[3], true
}

// authenticateDevOpsIngest admits a request that no hub credential
// authenticated, when it carries the ingest Bearer secret of exactly this
// repository. It is reached only for the ingest route, so the secret is
// useless everywhere else. An unknown repository, a missing or wrong secret
// and a repository without an ingest secret are the same 401, so the route
// is no existence oracle; so is a configured secret that cannot be read (a
// missing secret_file), which is logged and fails closed. It writes the
// response and returns false when the request must not proceed.
func (s *Server) authenticateDevOpsIngest(w http.ResponseWriter, r *http.Request, hubRepoID string) (*http.Request, bool) {
	deny := func() (*http.Request, bool) {
		writeError(w, http.StatusUnauthorized, "unauthenticated", ErrUnauthenticated.Error())
		return r, false
	}
	tok, ok := bearer(r.Header.Get("Authorization"))
	if !ok || tok == "" || s.opts.DevOps == nil || s.opts.Store == nil {
		return deny()
	}
	repo, err := s.opts.Store.GetRepo(r.Context(), hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return deny()
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "unavailable", errStore.Error())
		return r, false
	}
	matched, err := s.opts.DevOps.AuthenticateIngest(r.Context(), repo.RepoName, tok)
	switch {
	case err != nil:
		s.log.Warn("devops ingest secret unreadable; refusing the request", "repo", repo.RepoName, "err", err)
		return deny()
	case !matched:
		return deny()
	}
	p := Principal{Role: RoleDevOpsIngest, Repos: []string{repo.RepoName}, Name: RoleDevOpsIngest + ":" + repo.RepoName}
	return r.WithContext(context.WithValue(r.Context(), principalKey{}, p)), true
}

// auditDevOpsIngest records a devops.ingest row. Best effort: the report is
// already stored (or refused), so a failed write is logged, never turned into
// a different response.
func (s *Server) auditDevOpsIngest(r *http.Request, hubRepoID, runID, outcome, reason string, detail any) {
	if s.opts.Store == nil {
		return
	}
	if len(reason) > maxDevOpsAuditReason {
		cut := maxDevOpsAuditReason
		for cut > 0 && !utf8.RuneStart(reason[cut]) {
			cut--
		}
		reason = reason[:cut]
	}
	err := s.audit(r.Context(), AuditEvent{
		Repo: hubRepoID, Action: actionDevOpsIngest, Target: runID,
		Outcome: outcome, Reason: reason, Detail: detail,
	})
	if err != nil {
		s.log.Warn("audit of devops ingest failed", "repo", hubRepoID, "outcome", outcome, "err", err)
	}
}

// handleDevOpsIngest handles POST /api/v1/repos/{repoId}/devops/ingest.
func (s *Server) handleDevOpsIngest(w http.ResponseWriter, r *http.Request) {
	if s.opts.DevOps == nil || s.opts.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "devops ingest is not configured")
		return
	}
	hubRepoID := r.PathValue("repoId")
	_, err := s.opts.Store.GetRepo(r.Context(), hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "not-found", "repository not found")
		return
	case err != nil:
		s.devOpsStoreError(w, "get repo", err)
		return
	}
	switch allowed, aerr := principalAllowsHubRepo(r, s.opts.Store, hubRepoID); {
	case aerr != nil:
		s.devOpsStoreError(w, "get repo", aerr)
		return
	case !allowed:
		writeError(w, http.StatusForbidden, "forbidden", errDevOpsRepoScope)
		return
	}

	body := new(bytes.Buffer)
	if _, err := body.ReadFrom(http.MaxBytesReader(w, r.Body, devops.MaxIngestBytes)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.auditDevOpsIngest(r, hubRepoID, "", AuditFailed, "request body over 4 MiB", nil)
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", "request body over 4 MiB")
			return
		}
		s.auditDevOpsIngest(r, hubRepoID, "", AuditFailed, "request body read error", nil)
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	rep, err := devops.ParseGenericJSON(body)
	if err != nil {
		s.auditDevOpsIngest(r, hubRepoID, "", AuditFailed, err.Error(), nil)
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}

	res, err := s.opts.DevOps.IngestDevOpsReport(r.Context(), hubRepoID, rep)
	switch {
	case errors.Is(err, devops.ErrInvalidReport):
		s.auditDevOpsIngest(r, hubRepoID, rep.RunID, AuditFailed, err.Error(), nil)
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	case err != nil:
		s.log.Warn("devops ingest failed", "repo", hubRepoID, "run", rep.RunID, "err", err)
		s.auditDevOpsIngest(r, hubRepoID, rep.RunID, AuditFailed, "ingest failed", nil)
		writeError(w, http.StatusInternalServerError, "internal", "devops ingest failed")
		return
	}
	s.auditDevOpsIngest(r, hubRepoID, res.RunID, AuditOK, "", res)
	s.publish(ChangeDevOps, hubRepoID)
	writeJSON(w, http.StatusOK, struct {
		HubRepoID string `json:"hubRepoId"`
		DevOpsIngestResult
	}{hubRepoID, res})
}

// devOpsRepo resolves the {repoId} of a DevOps read and checks the caller's
// repository scope (a repo-scoped admin or supervisor token reads only its
// own repositories). It writes the response and returns false when the store
// is unwired (501), the repo is unknown (404) or out of scope (403).
func (s *Server) devOpsRepo(w http.ResponseWriter, r *http.Request) (hubstore.Repo, bool) {
	if s.opts.Store == nil {
		writeError(w, http.StatusNotImplemented, "unsupported", "no DevOps store is configured")
		return hubstore.Repo{}, false
	}
	repo, err := s.opts.Store.GetRepo(r.Context(), r.PathValue("repoId"))
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "not-found", "repository not found")
		return repo, false
	case err != nil:
		s.devOpsStoreError(w, "get repo", err)
		return repo, false
	}
	switch allowed, aerr := principalAllowsHubRepo(r, s.opts.Store, repo.HubRepoID); {
	case aerr != nil:
		s.devOpsStoreError(w, "get repo", aerr)
		return repo, false
	case !allowed:
		writeError(w, http.StatusForbidden, "forbidden", errDevOpsRepoScope)
		return repo, false
	}
	return repo, true
}

// devOpsWindow parses ?window= (7d by default).
func devOpsWindow(w http.ResponseWriter, r *http.Request) (string, time.Duration, bool) {
	name := r.URL.Query().Get("window")
	if name == "" {
		name = "7d"
	}
	d, ok := devOpsWindows[name]
	if !ok {
		writeError(w, http.StatusBadRequest, "bad-request", "window must be 7d, 14d or 30d")
		return "", 0, false
	}
	return name, d, true
}

func runRecords(runs []hubstore.DevOpsRun) []devops.RunRecord {
	out := make([]devops.RunRecord, 0, len(runs))
	for _, run := range runs {
		out = append(out, devops.RunRecord{
			RunID: run.RunID, Attempt: run.Attempt, Workflow: run.Workflow, Branch: run.Branch,
			HeadSHA: run.HeadSHA, Conclusion: run.Conclusion, CompletedAt: run.CompletedAt,
			DurationMS: run.DurationMS, QueueMS: run.QueueMS, CacheHit: run.CacheHit,
		})
	}
	return out
}

func values(obs []devops.SLOObservation) []float64 {
	out := make([]float64, 0, len(obs))
	for _, o := range obs {
		out = append(out, o.Value)
	}
	return out
}

// pctl is the nearest-rank percentile of xs, 0 when xs is empty.
func pctl(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	return devops.Percentile(xs, p)
}

type devOpsLatencyView struct {
	P50MS float64 `json:"p50Ms"`
	P90MS float64 `json:"p90Ms"`
}

func latencyView(xs []float64) devOpsLatencyView {
	return devOpsLatencyView{P50MS: pctl(xs, 0.5), P90MS: pctl(xs, 0.9)}
}

type devOpsSLOView struct {
	Indicator            string   `json:"indicator"`
	Subject              string   `json:"subject"`
	Samples              int      `json:"samples"`
	Insufficient         bool     `json:"insufficient"`
	P50MS                float64  `json:"p50Ms"`
	P90MS                float64  `json:"p90Ms"`
	CacheHitRatio        float64  `json:"cacheHitRatio"`
	ComplianceRatio      float64  `json:"complianceRatio"`
	TargetCompliance     float64  `json:"targetCompliance"`
	ErrorBudgetRemaining float64  `json:"errorBudgetRemaining"`
	Breached             bool     `json:"breached"`
	Reasons              []string `json:"reasons"`
}

type devOpsOffenderView struct {
	Suite           string  `json:"suite"`
	Package         string  `json:"package"`
	Name            string  `json:"name"`
	Executions      int     `json:"executions"`
	FlakyExecutions int     `json:"flakyExecutions"`
	FlakeRate       float64 `json:"flakeRate"`
	WastedMinutes   float64 `json:"wastedMinutes"`
}

const topFlakes = 10

// handleDevOpsSummary handles GET /api/v1/repos/{repoId}/devops/summary.
func (s *Server) handleDevOpsSummary(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.devOpsRepo(w, r)
	if !ok {
		return
	}
	windowName, window, ok := devOpsWindow(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	now := s.auth.now().UTC()
	since := now.Add(-window)
	store := s.opts.Store

	runs, err := store.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: repo.HubRepoID, Since: since, Limit: maxDevOpsRuns})
	if err != nil {
		s.devOpsStoreError(w, "list runs", err)
		return
	}
	tests, err := store.ListDevOpsTests(ctx, hubstore.DevOpsTestFilter{HubRepoID: repo.HubRepoID, Since: since, Limit: maxDevOpsTests})
	if err != nil {
		s.devOpsStoreError(w, "list tests", err)
		return
	}
	open, err := store.ListDevOpsRegressions(ctx, hubstore.DevOpsRegressionFilter{HubRepoID: repo.HubRepoID, Status: "open", Limit: maxDevOpsListMax})
	if err != nil {
		s.devOpsStoreError(w, "list regressions", err)
		return
	}

	records := runRecords(runs)
	total := make([]float64, 0, len(records))
	runDur := map[string]int64{}
	for _, rec := range records {
		total = append(total, float64(rec.DurationMS))
		runDur[rec.RunID+"#"+strconv.Itoa(rec.Attempt)] = rec.DurationMS
	}
	testRecs := make([]devops.TestRecord, 0, len(tests))
	for _, t := range tests {
		testRecs = append(testRecs, devops.TestRecord{
			RunID: t.RunID, Attempt: t.Attempt, HeadSHA: t.HeadSHA,
			RunDurationMS: runDur[t.RunID+"#"+strconv.Itoa(t.Attempt)],
			Test: devops.TestCase{
				Suite: t.Suite, Name: t.TestName, Package: t.PackageName, Status: t.Status,
				DurationMS: t.DurationMS, RetryCount: t.RetryCount,
			},
		})
	}
	flakes := devops.ScoreFlakes(records, testRecs, devops.FlakeOptions{MaxOffenders: topFlakes})
	offenders := make([]devOpsOffenderView, 0, len(flakes.Offenders))
	for _, o := range flakes.Offenders {
		offenders = append(offenders, devOpsOffenderView(o))
	}

	runObs, queueObs := devops.SplitQueue(records)
	cacheObs := devops.CacheObservations(records)
	var cacheRatio *float64
	if len(cacheObs) > 0 {
		sum := 0.0
		for _, o := range cacheObs {
			sum += o.Value
		}
		v := sum / float64(len(cacheObs))
		cacheRatio = &v
	}

	slos := s.devOpsSLOs(ctx, repo.HubRepoID, now, window, records)

	writeJSON(w, http.StatusOK, struct {
		HubRepoID       string               `json:"hubRepoId"`
		Window          string               `json:"window"`
		GeneratedAt     time.Time            `json:"generatedAt"`
		HasData         bool                 `json:"hasData"`
		Runs            int                  `json:"runs"`
		Wall            devOpsLatencyView    `json:"wall"`
		Run             devOpsLatencyView    `json:"run"`
		Queue           devOpsLatencyView    `json:"queue"`
		CacheHitRatio   *float64             `json:"cacheHitRatio"`
		RerunRate       float64              `json:"rerunRate"`
		FlakeRate       float64              `json:"flakeRate"`
		FlakeWasteMins  float64              `json:"flakeWasteMinutes"`
		TopFlakes       []devOpsOffenderView `json:"topFlakes"`
		OpenRegressions int                  `json:"openRegressions"`
		SLOs            []devOpsSLOView      `json:"slos"`
		TestExecutions  int                  `json:"testExecutions"`
		FlakyExecutions int                  `json:"flakyExecutions"`
		RerunWasteMins  float64              `json:"rerunWasteMinutes"`
	}{
		HubRepoID: repo.HubRepoID, Window: windowName, GeneratedAt: now,
		HasData: len(runs) > 0 || len(tests) > 0,
		Runs:    len(runs), Wall: latencyView(total), Run: latencyView(values(runObs)), Queue: latencyView(values(queueObs)),
		CacheHitRatio: cacheRatio, RerunRate: flakes.RerunRate, FlakeRate: flakes.FlakeRate,
		FlakeWasteMins: flakes.TotalWastedMinutes(), TopFlakes: offenders, OpenRegressions: len(open), SLOs: slos,
		TestExecutions: flakes.TestExecutions, FlakyExecutions: flakes.FlakyExecutions, RerunWasteMins: flakes.RerunWastedMinutes,
	})
}

// devOpsSLOs evaluates the configured SLO targets; with no source, or on a
// source error, it returns an empty (non-nil) list. A target with a Subject
// is a per-workflow objective and is evaluated only on that workflow's runs.
func (s *Server) devOpsSLOs(ctx context.Context, hubRepoID string, now time.Time, window time.Duration, records []devops.RunRecord) []devOpsSLOView {
	out := []devOpsSLOView{}
	src, ok := s.opts.DevOps.(DevOpsSLOSource)
	if !ok {
		return out
	}
	targets, err := src.DevOpsSLOTargets(ctx, hubRepoID)
	if err != nil {
		s.log.Warn("devops slo targets unavailable", "repo", hubRepoID, "err", err)
		return out
	}
	for _, t := range targets {
		scoped := records
		if t.Subject != "" {
			scoped = slices.DeleteFunc(slices.Clone(records), func(r devops.RunRecord) bool { return r.Workflow != t.Subject })
		}
		var obs []devops.SLOObservation
		switch t.Indicator {
		case devops.IndicatorCIWall:
			obs, _ = devops.SplitQueue(scoped)
		case devops.IndicatorCIQueue:
			_, obs = devops.SplitQueue(scoped)
		case devops.IndicatorCacheHit:
			obs = devops.CacheObservations(scoped)
		default:
			continue
		}
		res, err := devops.EvaluateSLO(t, obs, now, window)
		if err != nil {
			s.log.Warn("devops slo target invalid", "repo", hubRepoID, "indicator", t.Indicator, "err", err)
			continue
		}
		out = append(out, devOpsSLOView{
			Indicator: res.Indicator, Subject: res.Subject, Samples: res.Samples, Insufficient: res.Insufficient,
			P50MS: res.P50, P90MS: res.P90, CacheHitRatio: res.Ratio, ComplianceRatio: res.ComplianceRatio,
			TargetCompliance: res.TargetCompliance, ErrorBudgetRemaining: res.ErrorBudgetRemaining,
			Breached: res.Breached, Reasons: orEmpty(res.Reasons),
		})
	}
	return out
}

// errDevOpsStoreUnavailable is the 503 message for a failed DevOps store
// read; the store error itself is only logged.
const errDevOpsStoreUnavailable = "devops store unavailable"

// errDevOpsRepoScope is the 403 message when the token's repository scope
// does not cover the {repoId} of a DevOps route.
const errDevOpsRepoScope = "token is not authorized for this repository"

// devOpsStoreError logs a failed DevOps store read and answers 503 with a
// neutral message (no store error text).
func (s *Server) devOpsStoreError(w http.ResponseWriter, what string, err error) {
	s.log.Warn("devops store read failed", "op", what, "err", err)
	writeError(w, http.StatusServiceUnavailable, "unavailable", errDevOpsStoreUnavailable)
}

type devOpsPointView struct {
	At      time.Time `json:"at"`
	RunID   string    `json:"runId"`
	HeadSHA string    `json:"headSha"`
	Value   float64   `json:"value"`
}

type devOpsChangePointView struct {
	Index         int       `json:"index"`
	Regression    bool      `json:"regression"`
	FirstBadSHA   string    `json:"firstBadSha"`
	LastGoodSHA   string    `json:"lastGoodSha"`
	FirstBadRunID string    `json:"firstBadRunId"`
	FirstBadAt    time.Time `json:"firstBadAt"`
	BeforeMean    float64   `json:"beforeMean"`
	AfterMean     float64   `json:"afterMean"`
	DeltaPct      float64   `json:"deltaPct"`
	PValue        float64   `json:"pValue"`
	Severity      string    `json:"severity"`
	Fingerprint   string    `json:"fingerprint"`
}

// devOpsSeriesKinds are the ?kind= values of the series route.
var devOpsSeriesKinds = []string{devops.KindCILatency, devops.KindCIQueue, devops.KindCacheHit, devops.KindSuiteLatency}

// handleDevOpsSeries handles GET /api/v1/repos/{repoId}/devops/series: one
// commit-ordered series (oldest first) with its detected change points.
// ?kind= is ci_latency (default; execution time without queue wait),
// ci_queue, cache_hit or suite_latency (requires ?subject=<suite>);
// ?subject= otherwise narrows to one workflow.
func (s *Server) handleDevOpsSeries(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.devOpsRepo(w, r)
	if !ok {
		return
	}
	windowName, window, ok := devOpsWindow(w, r)
	if !ok {
		return
	}
	kind := r.URL.Query().Get("kind")
	if kind == "" {
		kind = devops.KindCILatency
	}
	subject := r.URL.Query().Get("subject")
	if !slices.Contains(devOpsSeriesKinds, kind) {
		writeError(w, http.StatusBadRequest, "bad-request", "kind must be one of "+strings.Join(devOpsSeriesKinds, ", "))
		return
	}
	if kind == devops.KindSuiteLatency && subject == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "subject (the suite) is required for suite_latency")
		return
	}
	ctx := r.Context()
	since := s.auth.now().UTC().Add(-window)

	var samples []devops.Sample
	if kind == devops.KindSuiteLatency {
		tests, err := s.opts.Store.ListDevOpsTests(ctx, hubstore.DevOpsTestFilter{HubRepoID: repo.HubRepoID, Suite: subject, Since: since, Limit: maxDevOpsTests})
		if err != nil {
			s.devOpsStoreError(w, "list tests", err)
			return
		}
		samples = suiteSamples(tests)
	} else {
		runs, err := s.opts.Store.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: repo.HubRepoID, Workflow: subject, Since: since, Limit: maxDevOpsPoints})
		if err != nil {
			s.devOpsStoreError(w, "list runs", err)
			return
		}
		samples = runSamples(kind, runs)
	}

	points := make([]devOpsPointView, 0, len(samples))
	for _, sm := range samples {
		points = append(points, devOpsPointView{At: sm.Timestamp, RunID: sm.RunID, HeadSHA: sm.CommitSHA, Value: sm.Value})
	}
	changes := []devOpsChangePointView{}
	cps, err := devops.DetectChangePoints(devops.Series{Repo: repo.RepoName, Kind: kind, Subject: subject, Samples: samples}, devops.DefaultCPDOptions(kind))
	if err != nil {
		s.log.Warn("devops change-point detection failed", "repo", repo.HubRepoID, "kind", kind, "err", err)
	}
	for _, cp := range cps {
		changes = append(changes, devOpsChangePointView{
			Index: cp.Index, Regression: cp.Regression, FirstBadSHA: cp.FirstBadSHA, LastGoodSHA: cp.LastGoodSHA,
			FirstBadRunID: cp.FirstBadRunID, FirstBadAt: cp.FirstBadAt, BeforeMean: cp.BeforeMean, AfterMean: cp.AfterMean,
			DeltaPct: cp.DeltaPct, PValue: cp.PValue, Severity: cp.Severity, Fingerprint: cp.Fingerprint,
		})
	}
	writeJSON(w, http.StatusOK, struct {
		HubRepoID    string                  `json:"hubRepoId"`
		Kind         string                  `json:"kind"`
		Subject      string                  `json:"subject"`
		Window       string                  `json:"window"`
		HasData      bool                    `json:"hasData"`
		Points       []devOpsPointView       `json:"points"`
		ChangePoints []devOpsChangePointView `json:"changePoints"`
	}{repo.HubRepoID, kind, subject, windowName, len(points) > 0, points, changes})
}

// runSamples maps runs (newest first, as listed) to an oldest-first series of
// kind. Execution time excludes queue wait so runner congestion never reads
// as a code regression; cache_hit skips runs that reported no cache result.
func runSamples(kind string, runs []hubstore.DevOpsRun) []devops.Sample {
	out := make([]devops.Sample, 0, len(runs))
	for _, run := range slices.Backward(runs) {
		var v float64
		switch kind {
		case devops.KindCIQueue:
			v = float64(max(0, run.QueueMS))
		case devops.KindCacheHit:
			if run.CacheHit == nil {
				continue
			}
			if *run.CacheHit {
				v = 1
			}
		default:
			v = float64(devops.RunMS(run.DurationMS, run.QueueMS))
		}
		out = append(out, devops.Sample{CommitSHA: run.HeadSHA, RunID: run.RunID, Timestamp: run.CompletedAt, Value: v})
	}
	return out
}

// suiteSamples sums each run attempt's test durations into one oldest-first
// sample.
func suiteSamples(tests []hubstore.DevOpsTest) []devops.Sample {
	type key struct {
		run     string
		attempt int
	}
	idx := map[key]int{}
	var out []devops.Sample
	for _, t := range slices.Backward(tests) {
		k := key{t.RunID, t.Attempt}
		i, ok := idx[k]
		if !ok {
			i = len(out)
			idx[k] = i
			out = append(out, devops.Sample{CommitSHA: t.HeadSHA, RunID: t.RunID, Timestamp: t.RecordedAt})
		}
		out[i].Value += float64(t.DurationMS)
	}
	slices.SortStableFunc(out, func(a, b devops.Sample) int { return a.Timestamp.Compare(b.Timestamp) })
	return out
}

type devOpsRegressionView struct {
	RegressionID  string     `json:"regressionId"`
	Fingerprint   string     `json:"fingerprint"`
	Kind          string     `json:"kind"`
	Subject       string     `json:"subject"`
	Status        string     `json:"status"`
	Severity      string     `json:"severity"`
	FirstBadSHA   string     `json:"firstBadSha"`
	LastGoodSHA   string     `json:"lastGoodSha"`
	FirstBadRunID string     `json:"firstBadRunId"`
	BeforeValue   float64    `json:"beforeValue"`
	AfterValue    float64    `json:"afterValue"`
	DeltaPct      float64    `json:"deltaPct"`
	PValue        float64    `json:"pValue"`
	WastedMinutes float64    `json:"wastedMinutes"`
	BeadID        string     `json:"beadId"`
	DetectedAt    time.Time  `json:"detectedAt"`
	LastSeenAt    time.Time  `json:"lastSeenAt"`
	ResolvedAt    *time.Time `json:"resolvedAt"`
}

// handleDevOpsRegressions handles GET /api/v1/repos/{repoId}/devops/regressions
// (?status=open|resolved|suppressed, ?kind=, ?limit=1..500).
func (s *Server) handleDevOpsRegressions(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.devOpsRepo(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	status := q.Get("status")
	switch status {
	case "", "open", "resolved", "suppressed":
	default:
		writeError(w, http.StatusBadRequest, "bad-request", "status must be open, resolved or suppressed")
		return
	}
	limit := defaultDevOpsListMax
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxDevOpsListMax {
			writeError(w, http.StatusBadRequest, "bad-request", "limit must be an integer in 1..500")
			return
		}
		limit = n
	}
	rows, err := s.opts.Store.ListDevOpsRegressions(r.Context(), hubstore.DevOpsRegressionFilter{
		HubRepoID: repo.HubRepoID, Status: status, Kind: q.Get("kind"), Limit: limit,
	})
	if err != nil {
		s.devOpsStoreError(w, "list regressions", err)
		return
	}
	views := make([]devOpsRegressionView, 0, len(rows))
	for _, g := range rows {
		views = append(views, devOpsRegressionView{
			RegressionID: g.RegressionID, Fingerprint: g.Fingerprint, Kind: g.Kind, Subject: g.Subject,
			Status: g.Status, Severity: g.Severity, FirstBadSHA: g.FirstBadSHA, LastGoodSHA: g.LastGoodSHA,
			FirstBadRunID: g.FirstBadRunID, BeforeValue: g.BeforeValue, AfterValue: g.AfterValue,
			DeltaPct: g.DeltaPct, PValue: g.PValue, WastedMinutes: g.WastedMinutes, BeadID: g.BeadID,
			DetectedAt: g.DetectedAt, LastSeenAt: g.LastSeenAt, ResolvedAt: g.ResolvedAt,
		})
	}
	writeJSON(w, http.StatusOK, struct {
		HubRepoID   string                 `json:"hubRepoId"`
		HasData     bool                   `json:"hasData"`
		Regressions []devOpsRegressionView `json:"regressions"`
	}{repo.HubRepoID, len(views) > 0, views})
}
