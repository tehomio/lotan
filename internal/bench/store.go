// This file defines the local SQLite run store behind `shachar bench`.

package bench

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // Registers the pure-Go database/sql driver.
)

const (
	// StoreFile is the store's file name inside the state directory.
	StoreFile = "bench.sqlite"
	// StoreSchemaVersion is the bench_meta schema_version this code reads and writes.
	StoreSchemaVersion = 1

	// Fixed-width UTC keeps lexical ordering chronological.
	storeTimeLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrReadOnly is returned by a write on a store opened with OpenReadOnly.
	ErrReadOnly = errors.New("bench store is read-only")
	// ErrRunNotFound is returned by GetRun for an unknown run id.
	ErrRunNotFound = errors.New("benchmark run not found")
	// ErrRunExists is returned by SaveRun for a run id already stored.
	ErrRunExists = errors.New("benchmark run already stored")
	// ErrSchemaVersion is returned when a store carries another schema_version.
	ErrSchemaVersion = errors.New("unsupported bench store schema version")
)

// RunRecord is one benchmark run's header: what was run and how it was judged.
type RunRecord struct {
	RunID          string
	DatasetID      string
	DatasetVersion string
	MatrixName     string
	GitSHA         string
	Harness        string
	Model          string
	Tier           string
	Repeats        int
	CreatedAt      time.Time
	Status         string
	Verdict        string
	VerdictReason  string
	// ConfigJSON is the run's resolved configuration; it never holds secrets.
	ConfigJSON string
}

// ArmSummary aggregates one arm's trials.
type ArmSummary struct {
	Arm      string
	Trials   int
	Valid    int
	Passed   int
	PassRate float64
	WilsonLo float64
	WilsonHi float64
	PassAtK  float64
	PassPowK float64
	// MeanTokens is the mean total tokens per trial.
	MeanTokens float64
	// MeanUSD is meaningful only when USDKnown; an unpriced model has none.
	MeanUSD           float64
	USDKnown          bool
	MeanWallMS        float64
	MeanCacheHitRatio float64
	ParetoOptimal     bool
}

// TrialRecord is one graded trial. FinalText and TrajectoryJSON are the raw
// transcript; they live only in the local store and never reach a snapshot.
type TrialRecord struct {
	TrialID          string
	TaskID           string
	Surface          string
	Arm              string
	BlockIdx         int
	Status           string
	InvalidReason    string
	Passed           bool
	WallMS           int64
	Turns            int
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	TotalTokens      int64
	CacheHitRatio    float64
	USDCost          *float64 // nil when the model is unpriced
	FinalText        string
	TrajectoryJSON   string
	FailuresJSON     string
}

// GraderRecord is one deterministic or code grader's outcome for a trial.
type GraderRecord struct {
	TrialID  string
	GraderID string
	Passed   bool
	ExitCode int
	TimedOut bool
	Output   string
}

// JudgmentRecord is a trial's blinded rubric judgment.
type JudgmentRecord struct {
	TrialID      string
	RubricDigest string
	Status       string
	Score        float64
	Passed       bool
	CriteriaJSON string
	Error        string
}

// Run is a stored run with all of its children. Children are listed in
// primary-key order: arms by name, trials by id, graders and judgments by
// trial then grader.
type Run struct {
	RunRecord
	Arms      []ArmSummary
	Trials    []TrialRecord
	Graders   []GraderRecord
	Judgments []JudgmentRecord
}

// Store is a handle on the local benchmark database. It is safe for
// concurrent use.
type Store struct {
	db       *sql.DB
	readOnly bool
}

// StorePath is where the store lives inside stateDir.
func StorePath(stateDir string) string { return filepath.Join(stateDir, StoreFile) }

const storeDDL = `
CREATE TABLE IF NOT EXISTS bench_meta (key TEXT PRIMARY KEY, value TEXT);
CREATE TABLE IF NOT EXISTS bench_runs (
	run_id TEXT PRIMARY KEY, dataset_id TEXT, dataset_version TEXT, matrix_name TEXT,
	git_sha TEXT, harness TEXT, model TEXT, tier TEXT, repeats INTEGER, created_at TEXT,
	status TEXT, verdict TEXT, verdict_reason TEXT, config_json TEXT);
CREATE TABLE IF NOT EXISTS bench_arm_summaries (
	run_id TEXT REFERENCES bench_runs(run_id) ON DELETE CASCADE, arm TEXT,
	trials INTEGER, valid INTEGER, passed INTEGER, pass_rate REAL, wilson_lo REAL, wilson_hi REAL,
	pass_at_k REAL, pass_pow_k REAL, mean_tokens REAL, mean_usd REAL, usd_known INTEGER,
	mean_wall_ms REAL, mean_cache_hit_ratio REAL, pareto_optimal INTEGER,
	PRIMARY KEY (run_id, arm));
CREATE TABLE IF NOT EXISTS bench_trials (
	run_id TEXT REFERENCES bench_runs(run_id) ON DELETE CASCADE, trial_id TEXT, task_id TEXT,
	surface TEXT, arm TEXT, block_idx INTEGER, status TEXT, invalid_reason TEXT, passed INTEGER,
	wall_ms INTEGER, turns INTEGER, input_tokens INTEGER, output_tokens INTEGER,
	cache_read_tokens INTEGER, cache_write_tokens INTEGER, total_tokens INTEGER,
	cache_hit_ratio REAL, usd_cost REAL, final_text TEXT, trajectory_json TEXT, failures_json TEXT,
	PRIMARY KEY (run_id, trial_id));
CREATE TABLE IF NOT EXISTS bench_graders (
	run_id TEXT, trial_id TEXT, grader_id TEXT, passed INTEGER, exit_code INTEGER,
	timed_out INTEGER, output TEXT,
	PRIMARY KEY (run_id, trial_id, grader_id),
	FOREIGN KEY (run_id, trial_id) REFERENCES bench_trials(run_id, trial_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS bench_judgments (
	run_id TEXT, trial_id TEXT, rubric_digest TEXT, status TEXT, score REAL, passed INTEGER,
	criteria_json TEXT, error TEXT,
	PRIMARY KEY (run_id, trial_id),
	FOREIGN KEY (run_id, trial_id) REFERENCES bench_trials(run_id, trial_id) ON DELETE CASCADE);
`

// Open opens <stateDir>/bench.sqlite for reading and writing, creating the
// 0700 state directory and the 0600 database file when absent, and switching
// the database to WAL with schema_version = 1.
func Open(stateDir string) (*Store, error) {
	path := StorePath(stateDir)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("bench store: %w", err)
	}
	// Create the file ourselves so it is never wider than 0600, whatever the umask.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("bench store: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("bench store: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("bench store: %w", err)
	}
	db, err := openDB(path, "rwc", "journal_mode(wal)")
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens an existing <stateDir>/bench.sqlite without the ability
// to modify it. It never creates the file; a missing store is an error
// matching os.ErrNotExist.
func OpenReadOnly(stateDir string) (*Store, error) {
	path := StorePath(stateDir)
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("bench store: %w", err)
	}
	db, err := openDB(path, "ro", "query_only(1)")
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, readOnly: true}
	if err := s.checkVersion(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func openDB(path, mode, pragma string) (*sql.DB, error) {
	q := url.Values{}
	q.Set("mode", mode)
	q["_pragma"] = []string{"busy_timeout(5000)", "foreign_keys(1)", pragma}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("bench store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("bench store: %w", err)
	}
	return db, nil
}

func (s *Store) initSchema() error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, storeDDL); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO bench_meta (key, value) VALUES ('schema_version', ?)`,
		strconv.Itoa(StoreSchemaVersion)); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	return s.checkVersion(ctx)
}

func (s *Store) checkVersion(ctx context.Context) error {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM bench_meta WHERE key = 'schema_version'`).Scan(&v)
	if err != nil {
		return fmt.Errorf("bench store: reading schema_version: %w", err)
	}
	if v != strconv.Itoa(StoreSchemaVersion) {
		return fmt.Errorf("%w: found %q, want %d", ErrSchemaVersion, v, StoreSchemaVersion)
	}
	return nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func finite(vs ...float64) bool {
	for _, v := range vs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

// validate refuses a run that could not be stored or read back faithfully.
func (r Run) validate() error {
	if !idRE.MatchString(r.RunID) {
		return fmt.Errorf("run id %q must match %s", r.RunID, idRE)
	}
	arms := map[string]bool{}
	for _, a := range r.Arms {
		if a.Arm == "" || arms[a.Arm] {
			return fmt.Errorf("run %q: arm %q is empty or repeated", r.RunID, a.Arm)
		}
		arms[a.Arm] = true
		if !finite(a.PassRate, a.WilsonLo, a.WilsonHi, a.PassAtK, a.PassPowK, a.MeanTokens, a.MeanUSD, a.MeanWallMS, a.MeanCacheHitRatio) {
			return fmt.Errorf("run %q: arm %q has a non-finite metric", r.RunID, a.Arm)
		}
	}
	trials := map[string]bool{}
	for _, t := range r.Trials {
		if t.TrialID == "" || trials[t.TrialID] {
			return fmt.Errorf("run %q: trial id %q is empty or repeated", r.RunID, t.TrialID)
		}
		trials[t.TrialID] = true
		if !arms[t.Arm] {
			return fmt.Errorf("run %q: trial %q names unknown arm %q", r.RunID, t.TrialID, t.Arm)
		}
		if !finite(t.CacheHitRatio) || (t.USDCost != nil && !finite(*t.USDCost)) {
			return fmt.Errorf("run %q: trial %q has a non-finite metric", r.RunID, t.TrialID)
		}
	}
	seen := map[[2]string]bool{}
	for _, g := range r.Graders {
		k := [2]string{g.TrialID, g.GraderID}
		if !trials[g.TrialID] || seen[k] {
			return fmt.Errorf("run %q: grader %q on trial %q is orphaned or repeated", r.RunID, g.GraderID, g.TrialID)
		}
		seen[k] = true
	}
	judged := map[string]bool{}
	for _, j := range r.Judgments {
		if !trials[j.TrialID] || judged[j.TrialID] {
			return fmt.Errorf("run %q: judgment on trial %q is orphaned or repeated", r.RunID, j.TrialID)
		}
		judged[j.TrialID] = true
		if !finite(j.Score) {
			return fmt.Errorf("run %q: judgment on trial %q has a non-finite score", r.RunID, j.TrialID)
		}
	}
	return nil
}

// SaveRun stores a run and all its children atomically. A run id already in
// the store is refused with ErrRunExists; a read-only store with ErrReadOnly.
func (s *Store) SaveRun(ctx context.Context, r Run) error {
	if s.readOnly {
		return ErrReadOnly
	}
	if err := r.validate(); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM bench_runs WHERE run_id = ?`, r.RunID).Scan(&one); {
	case err == nil:
		return fmt.Errorf("%w: %s", ErrRunExists, r.RunID)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("bench store: %w", err)
	}

	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	}
	if err := exec(`INSERT INTO bench_runs VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.RunID, r.DatasetID, r.DatasetVersion, r.MatrixName, r.GitSHA, r.Harness, r.Model, r.Tier,
		r.Repeats, r.CreatedAt.UTC().Format(storeTimeLayout), r.Status, r.Verdict, r.VerdictReason,
		r.ConfigJSON); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	for _, a := range r.Arms {
		if err := exec(`INSERT INTO bench_arm_summaries VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.RunID, a.Arm, a.Trials, a.Valid, a.Passed, a.PassRate, a.WilsonLo, a.WilsonHi,
			a.PassAtK, a.PassPowK, a.MeanTokens, a.MeanUSD, b2i(a.USDKnown), a.MeanWallMS,
			a.MeanCacheHitRatio, b2i(a.ParetoOptimal)); err != nil {
			return fmt.Errorf("bench store: %w", err)
		}
	}
	for _, t := range r.Trials {
		if err := exec(`INSERT INTO bench_trials VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.RunID, t.TrialID, t.TaskID, t.Surface, t.Arm, t.BlockIdx, t.Status, t.InvalidReason,
			b2i(t.Passed), t.WallMS, t.Turns, t.InputTokens, t.OutputTokens, t.CacheReadTokens,
			t.CacheWriteTokens, t.TotalTokens, t.CacheHitRatio, t.USDCost, t.FinalText,
			t.TrajectoryJSON, t.FailuresJSON); err != nil {
			return fmt.Errorf("bench store: %w", err)
		}
	}
	for _, g := range r.Graders {
		if err := exec(`INSERT INTO bench_graders VALUES (?,?,?,?,?,?,?)`,
			r.RunID, g.TrialID, g.GraderID, b2i(g.Passed), g.ExitCode, b2i(g.TimedOut), g.Output); err != nil {
			return fmt.Errorf("bench store: %w", err)
		}
	}
	for _, j := range r.Judgments {
		if err := exec(`INSERT INTO bench_judgments VALUES (?,?,?,?,?,?,?,?)`,
			r.RunID, j.TrialID, j.RubricDigest, j.Status, j.Score, b2i(j.Passed), j.CriteriaJSON, j.Error); err != nil {
			return fmt.Errorf("bench store: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	return nil
}

const runColumns = `run_id, dataset_id, dataset_version, matrix_name, git_sha, harness, model, tier,
	repeats, created_at, status, verdict, verdict_reason, config_json`

type scanner interface{ Scan(...any) error }

func scanRun(sc scanner) (RunRecord, error) {
	var r RunRecord
	var created string
	if err := sc.Scan(&r.RunID, &r.DatasetID, &r.DatasetVersion, &r.MatrixName, &r.GitSHA, &r.Harness,
		&r.Model, &r.Tier, &r.Repeats, &created, &r.Status, &r.Verdict, &r.VerdictReason, &r.ConfigJSON); err != nil {
		return r, err
	}
	t, err := time.Parse(storeTimeLayout, created)
	if err != nil {
		return r, fmt.Errorf("run %q: bad created_at %q: %w", r.RunID, created, err)
	}
	r.CreatedAt = t.UTC()
	return r, nil
}

// ListRuns returns every stored run header, newest first.
func (s *Store) ListRuns(ctx context.Context) ([]RunRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runColumns+` FROM bench_runs ORDER BY created_at DESC, run_id DESC`)
	if err != nil {
		return nil, fmt.Errorf("bench store: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []RunRecord
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("bench store: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("bench store: %w", err)
	}
	return out, nil
}

// GetRun returns one run with all its arms, trials, graders and judgments, or
// an error matching ErrRunNotFound.
func (s *Store) GetRun(ctx context.Context, runID string) (Run, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Run{}, fmt.Errorf("bench store: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	head, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+runColumns+` FROM bench_runs WHERE run_id = ?`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	if err != nil {
		return Run{}, fmt.Errorf("bench store: %w", err)
	}
	run := Run{RunRecord: head}

	collect := func(query string, each func(scanner) error) error {
		rows, err := tx.QueryContext(ctx, query, runID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := each(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	steps := []struct {
		query string
		each  func(scanner) error
	}{
		{`SELECT arm, trials, valid, passed, pass_rate, wilson_lo, wilson_hi, pass_at_k, pass_pow_k,
			mean_tokens, mean_usd, usd_known, mean_wall_ms, mean_cache_hit_ratio, pareto_optimal
			FROM bench_arm_summaries WHERE run_id = ? ORDER BY arm`, func(sc scanner) error {
			var a ArmSummary
			var known, pareto int
			if err := sc.Scan(&a.Arm, &a.Trials, &a.Valid, &a.Passed, &a.PassRate, &a.WilsonLo, &a.WilsonHi,
				&a.PassAtK, &a.PassPowK, &a.MeanTokens, &a.MeanUSD, &known, &a.MeanWallMS,
				&a.MeanCacheHitRatio, &pareto); err != nil {
				return err
			}
			a.USDKnown, a.ParetoOptimal = known != 0, pareto != 0
			run.Arms = append(run.Arms, a)
			return nil
		}},
		{`SELECT trial_id, task_id, surface, arm, block_idx, status, invalid_reason, passed, wall_ms, turns,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, total_tokens,
			cache_hit_ratio, usd_cost, final_text, trajectory_json, failures_json
			FROM bench_trials WHERE run_id = ? ORDER BY trial_id`, func(sc scanner) error {
			var t TrialRecord
			var passed int
			var usd sql.NullFloat64
			if err := sc.Scan(&t.TrialID, &t.TaskID, &t.Surface, &t.Arm, &t.BlockIdx, &t.Status,
				&t.InvalidReason, &passed, &t.WallMS, &t.Turns, &t.InputTokens, &t.OutputTokens,
				&t.CacheReadTokens, &t.CacheWriteTokens, &t.TotalTokens, &t.CacheHitRatio, &usd,
				&t.FinalText, &t.TrajectoryJSON, &t.FailuresJSON); err != nil {
				return err
			}
			t.Passed = passed != 0
			if usd.Valid {
				t.USDCost = &usd.Float64
			}
			run.Trials = append(run.Trials, t)
			return nil
		}},
		{`SELECT trial_id, grader_id, passed, exit_code, timed_out, output
			FROM bench_graders WHERE run_id = ? ORDER BY trial_id, grader_id`, func(sc scanner) error {
			var g GraderRecord
			var passed, timedOut int
			if err := sc.Scan(&g.TrialID, &g.GraderID, &passed, &g.ExitCode, &timedOut, &g.Output); err != nil {
				return err
			}
			g.Passed, g.TimedOut = passed != 0, timedOut != 0
			run.Graders = append(run.Graders, g)
			return nil
		}},
		{`SELECT trial_id, rubric_digest, status, score, passed, criteria_json, error
			FROM bench_judgments WHERE run_id = ? ORDER BY trial_id`, func(sc scanner) error {
			var j JudgmentRecord
			var passed int
			if err := sc.Scan(&j.TrialID, &j.RubricDigest, &j.Status, &j.Score, &passed, &j.CriteriaJSON, &j.Error); err != nil {
				return err
			}
			j.Passed = passed != 0
			run.Judgments = append(run.Judgments, j)
			return nil
		}},
	}
	for _, st := range steps {
		if err := collect(st.query, st.each); err != nil {
			return Run{}, fmt.Errorf("bench store: %w", err)
		}
	}
	return run, nil
}
