package hubstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// DevOpsStore persists CI/CD run, job, test, and regression telemetry.
// Implementations are safe for concurrent use.
type DevOpsStore interface {
	UpsertDevOpsRun(ctx context.Context, r DevOpsRun) error
	ListDevOpsRuns(ctx context.Context, f DevOpsRunFilter) ([]DevOpsRun, error)
	UpsertDevOpsJobs(ctx context.Context, jobs []DevOpsJob) error
	ListDevOpsJobs(ctx context.Context, f DevOpsJobFilter) ([]DevOpsJob, error)
	UpsertDevOpsTests(ctx context.Context, tests []DevOpsTest) error
	ListDevOpsTests(ctx context.Context, f DevOpsTestFilter) ([]DevOpsTest, error)
	UpsertDevOpsRegression(ctx context.Context, r DevOpsRegression) error
	ListDevOpsRegressions(ctx context.Context, f DevOpsRegressionFilter) ([]DevOpsRegression, error)
	ResolveDevOpsRegression(ctx context.Context, regressionID string, resolvedAt time.Time) error
	PruneDevOps(ctx context.Context, olderThan time.Time) (DevOpsPruneStats, error)
	Close() error
}

// DevOpsRun is a hub_devops_runs row.
type DevOpsRun struct {
	HubRepoID   string
	RunID       string
	Attempt     int
	Workflow    string
	Branch      string
	HeadSHA     string
	Event       string
	Conclusion  string
	Source      string
	StartedAt   time.Time
	CompletedAt time.Time
	DurationMS  int64
	QueueMS     int64
	CacheHit    *bool
	HTMLURL     string
	IngestedAt  time.Time
}

// DevOpsRunFilter narrows ListDevOpsRuns.
type DevOpsRunFilter struct {
	HubRepoID string
	// RunID and Attempt, when set, select one stored run attempt by its key.
	RunID    string
	Attempt  int
	Workflow string
	Branch   string
	HeadSHA  string
	Since    time.Time
	Limit    int
}

// DevOpsJob is a hub_devops_jobs row.
type DevOpsJob struct {
	HubRepoID     string
	RunID         string
	Attempt       int
	JobID         string
	JobName       string
	RunnerClass   string
	Conclusion    string
	StartedAt     time.Time
	CompletedAt   time.Time
	QueueMS       int64
	RunMS         int64
	CacheHit      *bool
	SlowestStep   string
	SlowestStepMS int64
}

// DevOpsJobFilter narrows ListDevOpsJobs.
type DevOpsJobFilter struct {
	HubRepoID string
	RunID     string
	Attempt   int
	JobName   string
	Since     time.Time
	Limit     int
}

// DevOpsTest is a hub_devops_tests row.
type DevOpsTest struct {
	HubRepoID   string
	RunID       string
	Attempt     int
	Suite       string
	TestName    string
	PackageName string
	Status      string
	DurationMS  int64
	RetryCount  int
	HeadSHA     string
	RecordedAt  time.Time
}

// DevOpsTestFilter narrows ListDevOpsTests.
type DevOpsTestFilter struct {
	HubRepoID string
	RunID     string
	Attempt   int
	Suite     string
	TestName  string
	Status    string
	Since     time.Time
	Limit     int
}

// DevOpsRegression is a hub_devops_regressions row.
type DevOpsRegression struct {
	RegressionID  string
	HubRepoID     string
	Fingerprint   string
	Kind          string
	Subject       string
	Status        string
	Severity      string
	FirstBadSHA   string
	LastGoodSHA   string
	FirstBadRunID string
	BeforeValue   float64
	AfterValue    float64
	DeltaPct      float64
	PValue        float64
	WastedMinutes float64
	BeadID        string
	DetectedAt    time.Time
	LastSeenAt    time.Time
	ResolvedAt    *time.Time
	DetailJSON    string
}

// DevOpsRegressionFilter narrows ListDevOpsRegressions.
type DevOpsRegressionFilter struct {
	HubRepoID string
	Status    string
	Kind      string
	Limit     int
}

// DevOpsPruneStats reports how many rows PruneDevOps deleted per table.
type DevOpsPruneStats struct {
	RunsDeleted        int64
	JobsDeleted        int64
	TestsDeleted       int64
	RegressionsDeleted int64
}

// devopsMigrationVersion is the hubstore migration that creates the
// hub_devops_* tables. It was v5 before main took v5..v9 for other tables;
// legacyDevOpsMigrationVersion is that old number, which a standalone
// devops.sqlite written by a pre-renumber build still records.
const (
	devopsMigrationVersion       = 10
	legacyDevOpsMigrationVersion = 5
)

// OpenDevOpsSQLite opens (or creates) a standalone local SQLite database at
// path and applies only the DevOps migration (v10, the hub_devops_* schema).
// A file that already holds the same schema under the legacy v5 number is
// re-recorded as v10 instead of re-running the DDL.
func OpenDevOpsSQLite(ctx context.Context, path string) (DevOpsStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("hubstore: open devops sqlite %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		`PRAGMA journal_mode = WAL`,
		`PRAGMA busy_timeout = 5000`,
	} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("hubstore: %s: %w", pragma, err)
		}
	}
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("hubstore: create schema_migrations: %w", err)
	}
	now := formatTime(time.Now().UTC())
	if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at)
SELECT ?, ? WHERE EXISTS (SELECT 1 FROM schema_migrations WHERE version = ?)
  AND EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'hub_devops_runs')
  AND NOT EXISTS (SELECT 1 FROM schema_migrations WHERE version = ?)`,
		devopsMigrationVersion, now, legacyDevOpsMigrationVersion, devopsMigrationVersion); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("hubstore: adopt legacy devops migration: %w", err)
	}
	d := dialect{postgres: false}
	for _, m := range migrations {
		if m.version == devopsMigrationVersion {
			if err := applyMigration(ctx, db, d, m, time.Now().UTC()); err != nil {
				_ = db.Close()
				return nil, fmt.Errorf("hubstore: migration v%d: %w", devopsMigrationVersion, err)
			}
			break
		}
	}
	return &sqlStore{db: db, d: d}, nil
}

func boolPtrToNullInt(b *bool) sql.NullInt64 {
	if b == nil {
		return sql.NullInt64{}
	}
	if *b {
		return sql.NullInt64{Int64: 1, Valid: true}
	}
	return sql.NullInt64{Int64: 0, Valid: true}
}

func nullIntToBoolPtr(n sql.NullInt64) *bool {
	if !n.Valid {
		return nil
	}
	v := n.Int64 != 0
	return &v
}

const devOpsRunCols = `hub_repo_id, run_id, attempt, workflow, branch, head_sha, event, conclusion, source, started_at, completed_at, duration_ms, queue_ms, cache_hit, html_url, ingested_at`

func (s *sqlStore) UpsertDevOpsRun(ctx context.Context, r DevOpsRun) error {
	if r.Attempt <= 0 {
		r.Attempt = 1
	}
	if r.Source == "" {
		r.Source = "github-actions"
	}
	_, err := s.exec(ctx, `INSERT INTO hub_devops_runs (`+devOpsRunCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (hub_repo_id, run_id, attempt) DO UPDATE SET
  workflow = excluded.workflow,
  branch = excluded.branch,
  head_sha = excluded.head_sha,
  event = excluded.event,
  conclusion = excluded.conclusion,
  source = excluded.source,
  started_at = excluded.started_at,
  completed_at = excluded.completed_at,
  duration_ms = excluded.duration_ms,
  queue_ms = excluded.queue_ms,
  cache_hit = excluded.cache_hit,
  html_url = excluded.html_url,
  ingested_at = excluded.ingested_at`,
		r.HubRepoID, r.RunID, r.Attempt, r.Workflow, r.Branch, r.HeadSHA, r.Event, r.Conclusion, r.Source,
		formatTime(r.StartedAt), formatTime(r.CompletedAt), r.DurationMS, r.QueueMS, boolPtrToNullInt(r.CacheHit), r.HTMLURL, formatTime(r.IngestedAt))
	return err
}

func (s *sqlStore) ListDevOpsRuns(ctx context.Context, f DevOpsRunFilter) ([]DevOpsRun, error) {
	var conds []string
	var args []any
	if f.HubRepoID != "" {
		conds = append(conds, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if f.RunID != "" {
		conds = append(conds, "run_id = ?")
		args = append(args, f.RunID)
	}
	if f.Attempt > 0 {
		conds = append(conds, "attempt = ?")
		args = append(args, f.Attempt)
	}
	if f.Workflow != "" {
		conds = append(conds, "workflow = ?")
		args = append(args, f.Workflow)
	}
	if f.Branch != "" {
		conds = append(conds, "branch = ?")
		args = append(args, f.Branch)
	}
	if f.HeadSHA != "" {
		conds = append(conds, "head_sha = ?")
		args = append(args, f.HeadSHA)
	}
	if !f.Since.IsZero() {
		conds = append(conds, "completed_at >= ?")
		args = append(args, formatTime(f.Since))
	}
	q := `SELECT ` + devOpsRunCols + ` FROM hub_devops_runs`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	q += ` ORDER BY completed_at DESC, run_id DESC, attempt DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DevOpsRun
	for rows.Next() {
		var (
			r         DevOpsRun
			started   string
			completed string
			ingested  string
			cacheHit  sql.NullInt64
		)
		if err := rows.Scan(&r.HubRepoID, &r.RunID, &r.Attempt, &r.Workflow, &r.Branch, &r.HeadSHA, &r.Event, &r.Conclusion, &r.Source,
			&started, &completed, &r.DurationMS, &r.QueueMS, &cacheHit, &r.HTMLURL, &ingested); err != nil {
			return nil, err
		}
		if r.StartedAt, err = parseTime(started); err != nil {
			return nil, err
		}
		if r.CompletedAt, err = parseTime(completed); err != nil {
			return nil, err
		}
		if r.IngestedAt, err = parseTime(ingested); err != nil {
			return nil, err
		}
		r.CacheHit = nullIntToBoolPtr(cacheHit)
		out = append(out, r)
	}
	return out, rows.Err()
}

const devOpsJobCols = `hub_repo_id, run_id, attempt, job_id, job_name, runner_class, conclusion, started_at, completed_at, queue_ms, run_ms, cache_hit, slowest_step, slowest_step_ms`

func (s *sqlStore) UpsertDevOpsJobs(ctx context.Context, jobs []DevOpsJob) error {
	for _, j := range jobs {
		if j.Attempt <= 0 {
			j.Attempt = 1
		}
		if _, err := s.exec(ctx, `INSERT INTO hub_devops_jobs (`+devOpsJobCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (hub_repo_id, run_id, attempt, job_id) DO UPDATE SET
  job_name = excluded.job_name,
  runner_class = excluded.runner_class,
  conclusion = excluded.conclusion,
  started_at = excluded.started_at,
  completed_at = excluded.completed_at,
  queue_ms = excluded.queue_ms,
  run_ms = excluded.run_ms,
  cache_hit = excluded.cache_hit,
  slowest_step = excluded.slowest_step,
  slowest_step_ms = excluded.slowest_step_ms`,
			j.HubRepoID, j.RunID, j.Attempt, j.JobID, j.JobName, j.RunnerClass, j.Conclusion,
			formatTime(j.StartedAt), formatTime(j.CompletedAt), j.QueueMS, j.RunMS, boolPtrToNullInt(j.CacheHit), j.SlowestStep, j.SlowestStepMS); err != nil {
			return err
		}
	}
	return nil
}

func (s *sqlStore) ListDevOpsJobs(ctx context.Context, f DevOpsJobFilter) ([]DevOpsJob, error) {
	var conds []string
	var args []any
	if f.HubRepoID != "" {
		conds = append(conds, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if f.RunID != "" {
		conds = append(conds, "run_id = ?")
		args = append(args, f.RunID)
	}
	if f.Attempt > 0 {
		conds = append(conds, "attempt = ?")
		args = append(args, f.Attempt)
	}
	if f.JobName != "" {
		conds = append(conds, "job_name = ?")
		args = append(args, f.JobName)
	}
	if !f.Since.IsZero() {
		conds = append(conds, "completed_at >= ?")
		args = append(args, formatTime(f.Since))
	}
	q := `SELECT ` + devOpsJobCols + ` FROM hub_devops_jobs`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	q += ` ORDER BY completed_at DESC, job_id ASC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DevOpsJob
	for rows.Next() {
		var (
			j         DevOpsJob
			started   string
			completed string
			cacheHit  sql.NullInt64
		)
		if err := rows.Scan(&j.HubRepoID, &j.RunID, &j.Attempt, &j.JobID, &j.JobName, &j.RunnerClass, &j.Conclusion,
			&started, &completed, &j.QueueMS, &j.RunMS, &cacheHit, &j.SlowestStep, &j.SlowestStepMS); err != nil {
			return nil, err
		}
		if j.StartedAt, err = parseTime(started); err != nil {
			return nil, err
		}
		if j.CompletedAt, err = parseTime(completed); err != nil {
			return nil, err
		}
		j.CacheHit = nullIntToBoolPtr(cacheHit)
		out = append(out, j)
	}
	return out, rows.Err()
}

const devOpsTestCols = `hub_repo_id, run_id, attempt, suite, test_name, package_name, status, duration_ms, retry_count, head_sha, recorded_at`

func (s *sqlStore) UpsertDevOpsTests(ctx context.Context, tests []DevOpsTest) error {
	for _, t := range tests {
		if t.Attempt <= 0 {
			t.Attempt = 1
		}
		if _, err := s.exec(ctx, `INSERT INTO hub_devops_tests (`+devOpsTestCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (hub_repo_id, run_id, attempt, suite, test_name) DO UPDATE SET
  package_name = excluded.package_name,
  status = excluded.status,
  duration_ms = excluded.duration_ms,
  retry_count = excluded.retry_count,
  head_sha = excluded.head_sha,
  recorded_at = excluded.recorded_at`,
			t.HubRepoID, t.RunID, t.Attempt, t.Suite, t.TestName, t.PackageName, t.Status, t.DurationMS, t.RetryCount, t.HeadSHA, formatTime(t.RecordedAt)); err != nil {
			return err
		}
	}
	return nil
}

func (s *sqlStore) ListDevOpsTests(ctx context.Context, f DevOpsTestFilter) ([]DevOpsTest, error) {
	var conds []string
	var args []any
	if f.HubRepoID != "" {
		conds = append(conds, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if f.RunID != "" {
		conds = append(conds, "run_id = ?")
		args = append(args, f.RunID)
	}
	if f.Attempt > 0 {
		conds = append(conds, "attempt = ?")
		args = append(args, f.Attempt)
	}
	if f.Suite != "" {
		conds = append(conds, "suite = ?")
		args = append(args, f.Suite)
	}
	if f.TestName != "" {
		conds = append(conds, "test_name = ?")
		args = append(args, f.TestName)
	}
	if f.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, f.Status)
	}
	if !f.Since.IsZero() {
		conds = append(conds, "recorded_at >= ?")
		args = append(args, formatTime(f.Since))
	}
	q := `SELECT ` + devOpsTestCols + ` FROM hub_devops_tests`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	q += ` ORDER BY recorded_at DESC, suite ASC, test_name ASC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DevOpsTest
	for rows.Next() {
		var (
			t        DevOpsTest
			recorded string
		)
		if err := rows.Scan(&t.HubRepoID, &t.RunID, &t.Attempt, &t.Suite, &t.TestName, &t.PackageName, &t.Status, &t.DurationMS, &t.RetryCount, &t.HeadSHA, &recorded); err != nil {
			return nil, err
		}
		if t.RecordedAt, err = parseTime(recorded); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

const devOpsRegressionCols = `regression_id, hub_repo_id, fingerprint, kind, subject, status, severity, first_bad_sha, last_good_sha, first_bad_run_id, before_value, after_value, delta_pct, p_value, wasted_minutes, bead_id, detected_at, last_seen_at, resolved_at, detail_json`

func (s *sqlStore) UpsertDevOpsRegression(ctx context.Context, r DevOpsRegression) error {
	if r.DetailJSON == "" {
		r.DetailJSON = "{}"
	}
	var resolvedAt sql.NullString
	if r.ResolvedAt != nil {
		resolvedAt = sql.NullString{String: formatTime(*r.ResolvedAt), Valid: true}
	}
	_, err := s.exec(ctx, `INSERT INTO hub_devops_regressions (`+devOpsRegressionCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (hub_repo_id, fingerprint) DO UPDATE SET
  kind = excluded.kind,
  subject = excluded.subject,
  status = excluded.status,
  severity = excluded.severity,
  first_bad_sha = excluded.first_bad_sha,
  last_good_sha = excluded.last_good_sha,
  first_bad_run_id = excluded.first_bad_run_id,
  before_value = excluded.before_value,
  after_value = excluded.after_value,
  delta_pct = excluded.delta_pct,
  p_value = excluded.p_value,
  wasted_minutes = excluded.wasted_minutes,
  bead_id = excluded.bead_id,
  last_seen_at = excluded.last_seen_at,
  resolved_at = excluded.resolved_at,
  detail_json = excluded.detail_json`,
		r.RegressionID, r.HubRepoID, r.Fingerprint, r.Kind, r.Subject, r.Status, r.Severity,
		r.FirstBadSHA, r.LastGoodSHA, r.FirstBadRunID, r.BeforeValue, r.AfterValue, r.DeltaPct, r.PValue, r.WastedMinutes,
		r.BeadID, formatTime(r.DetectedAt), formatTime(r.LastSeenAt), resolvedAt, r.DetailJSON)
	return err
}

func (s *sqlStore) ListDevOpsRegressions(ctx context.Context, f DevOpsRegressionFilter) ([]DevOpsRegression, error) {
	var conds []string
	var args []any
	if f.HubRepoID != "" {
		conds = append(conds, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if f.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, f.Status)
	}
	if f.Kind != "" {
		conds = append(conds, "kind = ?")
		args = append(args, f.Kind)
	}
	q := `SELECT ` + devOpsRegressionCols + ` FROM hub_devops_regressions`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	q += ` ORDER BY detected_at DESC, regression_id ASC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DevOpsRegression
	for rows.Next() {
		var (
			r          DevOpsRegression
			detected   string
			lastSeen   string
			resolvedAt sql.NullString
		)
		if err := rows.Scan(&r.RegressionID, &r.HubRepoID, &r.Fingerprint, &r.Kind, &r.Subject, &r.Status, &r.Severity,
			&r.FirstBadSHA, &r.LastGoodSHA, &r.FirstBadRunID, &r.BeforeValue, &r.AfterValue, &r.DeltaPct, &r.PValue, &r.WastedMinutes,
			&r.BeadID, &detected, &lastSeen, &resolvedAt, &r.DetailJSON); err != nil {
			return nil, err
		}
		if r.DetectedAt, err = parseTime(detected); err != nil {
			return nil, err
		}
		if r.LastSeenAt, err = parseTime(lastSeen); err != nil {
			return nil, err
		}
		if resolvedAt.Valid {
			t, err := parseTime(resolvedAt.String)
			if err != nil {
				return nil, err
			}
			r.ResolvedAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqlStore) ResolveDevOpsRegression(ctx context.Context, regressionID string, resolvedAt time.Time) error {
	res, err := s.exec(ctx,
		`UPDATE hub_devops_regressions SET status = 'resolved', resolved_at = ? WHERE regression_id = ?`,
		formatTime(resolvedAt), regressionID)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) PruneDevOps(ctx context.Context, olderThan time.Time) (DevOpsPruneStats, error) {
	cutoff := formatTime(olderThan)
	var stats DevOpsPruneStats
	queries := []struct {
		sql string
		dst *int64
	}{
		{`DELETE FROM hub_devops_runs WHERE completed_at < ?`, &stats.RunsDeleted},
		{`DELETE FROM hub_devops_jobs WHERE completed_at < ?`, &stats.JobsDeleted},
		{`DELETE FROM hub_devops_tests WHERE recorded_at < ?`, &stats.TestsDeleted},
		{`DELETE FROM hub_devops_regressions WHERE status = 'resolved' AND resolved_at IS NOT NULL AND resolved_at < ?`, &stats.RegressionsDeleted},
	}
	for _, q := range queries {
		res, err := s.exec(ctx, q.sql, cutoff)
		if err != nil {
			return stats, err
		}
		*q.dst = affected(res)
	}
	return stats, nil
}
