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

	"modernc.org/sqlite" // Registers the pure-Go database/sql driver and its error type.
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
	// HarnessVersion is the harness binary's reported version, when known.
	HarnessVersion string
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
	// MedianTokens and MedianUSD are the mean over tasks of each task's
	// median valid-trial tokens and USD; MedianKnown is true when the arm has
	// at least one task with a valid trial, and MedianUSD needs USDKnown.
	MedianTokens float64
	MedianUSD    float64
	MedianKnown  bool
	// CostPerPassUSD is MedianUSD / PassRate, known only for a priced arm
	// with at least one pass.
	CostPerPassUSD   float64
	CostPerPassKnown bool
	// CacheKnown is whether any valid trial carried cache telemetry.
	CacheKnown bool
	// EfficiencyPassRate is the share of valid trials that passed the
	// efficiency pillar.
	EfficiencyPassRate float64
	EfficiencyKnown    bool
}

// TrialRecord is one graded trial. FinalText and TrajectoryJSON are the raw
// transcript; they live only in the local store and never reach a snapshot.
type TrialRecord struct {
	TrialID       string
	TaskID        string
	Surface       string
	Arm           string
	BlockIdx      int
	Status        string
	InvalidReason string
	Passed        bool
	// Error is the trial's failure text (local store only, never in a
	// snapshot); EfficiencyPassed is whether it passed the efficiency pillar.
	Error            string
	EfficiencyPassed bool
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
	// cols records which additive columns (as "table.column") the database
	// has. A read-only store may be a pre-migration database, so reads select
	// a typed default for an absent column instead of failing.
	cols map[string]bool
}

// additiveColumn is a column added after schema v1 shipped. It is added with a
// default so older rows read back unchanged and the schema version stays 1.
type additiveColumn struct{ table, name, def string }

var additiveColumns = []additiveColumn{
	{"bench_runs", "harness_version", "TEXT NOT NULL DEFAULT ''"},
	{"bench_arm_summaries", "median_tokens", "REAL NOT NULL DEFAULT 0"},
	{"bench_arm_summaries", "median_usd", "REAL NOT NULL DEFAULT 0"},
	{"bench_arm_summaries", "median_known", "INTEGER NOT NULL DEFAULT 0"},
	{"bench_arm_summaries", "cost_per_pass_usd", "REAL NOT NULL DEFAULT 0"},
	{"bench_arm_summaries", "cost_per_pass_known", "INTEGER NOT NULL DEFAULT 0"},
	{"bench_arm_summaries", "cache_known", "INTEGER NOT NULL DEFAULT 0"},
	{"bench_arm_summaries", "efficiency_pass_rate", "REAL NOT NULL DEFAULT 0"},
	{"bench_arm_summaries", "efficiency_known", "INTEGER NOT NULL DEFAULT 0"},
	{"bench_trials", "error", "TEXT NOT NULL DEFAULT ''"},
	{"bench_trials", "efficiency_passed", "INTEGER NOT NULL DEFAULT 1"},
}

// queryer is the read half of *sql.DB and *sql.Tx.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// tableColumns lists the column names of table.
func tableColumns(ctx context.Context, q queryer, table string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// loadAdditiveColumns probes which additive columns the database has.
func (s *Store) loadAdditiveColumns(ctx context.Context, q queryer) error {
	s.cols = map[string]bool{}
	have := map[string]map[string]bool{}
	for _, c := range additiveColumns {
		if have[c.table] == nil {
			cols, err := tableColumns(ctx, q, c.table)
			if err != nil {
				return err
			}
			have[c.table] = cols
		}
		s.cols[c.table+"."+c.name] = have[c.table][c.name]
	}
	return nil
}

// ensureAdditiveColumns adds each missing additive column; it is idempotent.
func ensureAdditiveColumns(ctx context.Context, tx *sql.Tx) error {
	have := map[string]map[string]bool{}
	for _, c := range additiveColumns {
		if have[c.table] == nil {
			cols, err := tableColumns(ctx, tx, c.table)
			if err != nil {
				return err
			}
			have[c.table] = cols
		}
		if have[c.table][c.name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE `+c.table+` ADD COLUMN `+c.name+` `+c.def); err != nil {
			return err
		}
	}
	return nil
}

// sel is the SELECT expression for an additive column: the column itself when
// the database has it, else the typed literal lit, aliased to the column name.
func (s *Store) sel(table, col, lit string) string {
	if s.cols[table+"."+col] {
		return col
	}
	return lit + " AS " + col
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
	return openWithBusyTimeout(stateDir, defaultBusyTimeoutMS)
}

// defaultBusyTimeoutMS is how long a connection waits for a lock held by another.
const defaultBusyTimeoutMS = 5000

// openWithBusyTimeout is Open with an explicit busy_timeout in milliseconds.
func openWithBusyTimeout(stateDir string, busyMS int) (*Store, error) {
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
	db, err := openDB(path, "rwc", "journal_mode(wal)", busyMS)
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
	db, err := openDB(path, "ro", "query_only(1)", defaultBusyTimeoutMS)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, readOnly: true}
	if err := s.checkVersion(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.loadAdditiveColumns(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("bench store: %w", err)
	}
	return s, nil
}

func openDB(path, mode, pragma string, busyMS int) (*sql.DB, error) {
	q := url.Values{}
	q.Set("mode", mode)
	q["_pragma"] = []string{fmt.Sprintf("busy_timeout(%d)", busyMS), "foreign_keys(1)", pragma}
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
	// Refuse a foreign version before any additive ALTER; the deferred Rollback
	// then leaves a future-version store untouched.
	if err := checkVersion(ctx, tx); err != nil {
		return err
	}
	if err := ensureAdditiveColumns(ctx, tx); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	if err := s.loadAdditiveColumns(ctx, s.db); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	return nil
}

func (s *Store) checkVersion(ctx context.Context) error { return checkVersion(ctx, s.db) }

// checkVersion refuses a store whose schema_version is not StoreSchemaVersion.
func checkVersion(ctx context.Context, q queryer) error {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM bench_meta WHERE key = 'schema_version'`).Scan(&v)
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
		if !finite(a.PassRate, a.WilsonLo, a.WilsonHi, a.PassAtK, a.PassPowK, a.MeanTokens, a.MeanUSD, a.MeanWallMS, a.MeanCacheHitRatio,
			a.MedianTokens, a.MedianUSD, a.CostPerPassUSD, a.EfficiencyPassRate) {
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
	if err := exec(`INSERT INTO bench_runs (run_id, dataset_id, dataset_version, matrix_name, git_sha,
			harness, model, tier, repeats, created_at, status, verdict, verdict_reason, config_json, harness_version)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.RunID, r.DatasetID, r.DatasetVersion, r.MatrixName, r.GitSHA, r.Harness, r.Model, r.Tier,
		r.Repeats, r.CreatedAt.UTC().Format(storeTimeLayout), r.Status, r.Verdict, r.VerdictReason,
		r.ConfigJSON, r.HarnessVersion); err != nil {
		return fmt.Errorf("bench store: %w", err)
	}
	for _, a := range r.Arms {
		if err := exec(`INSERT INTO bench_arm_summaries (run_id, arm, trials, valid, passed, pass_rate,
			wilson_lo, wilson_hi, pass_at_k, pass_pow_k, mean_tokens, mean_usd, usd_known, mean_wall_ms,
			mean_cache_hit_ratio, pareto_optimal, median_tokens, median_usd, median_known,
			cost_per_pass_usd, cost_per_pass_known, cache_known, efficiency_pass_rate, efficiency_known)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.RunID, a.Arm, a.Trials, a.Valid, a.Passed, a.PassRate, a.WilsonLo, a.WilsonHi,
			a.PassAtK, a.PassPowK, a.MeanTokens, a.MeanUSD, b2i(a.USDKnown), a.MeanWallMS,
			a.MeanCacheHitRatio, b2i(a.ParetoOptimal), a.MedianTokens, a.MedianUSD, b2i(a.MedianKnown),
			a.CostPerPassUSD, b2i(a.CostPerPassKnown), b2i(a.CacheKnown), a.EfficiencyPassRate,
			b2i(a.EfficiencyKnown)); err != nil {
			return fmt.Errorf("bench store: %w", err)
		}
	}
	for _, t := range r.Trials {
		if err := exec(`INSERT INTO bench_trials (run_id, trial_id, task_id, surface, arm, block_idx, status,
			invalid_reason, passed, wall_ms, turns, input_tokens, output_tokens, cache_read_tokens,
			cache_write_tokens, total_tokens, cache_hit_ratio, usd_cost, final_text, trajectory_json,
			failures_json, error, efficiency_passed)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.RunID, t.TrialID, t.TaskID, t.Surface, t.Arm, t.BlockIdx, t.Status, t.InvalidReason,
			b2i(t.Passed), t.WallMS, t.Turns, t.InputTokens, t.OutputTokens, t.CacheReadTokens,
			t.CacheWriteTokens, t.TotalTokens, t.CacheHitRatio, t.USDCost, t.FinalText,
			t.TrajectoryJSON, t.FailuresJSON, t.Error, b2i(t.EfficiencyPassed)); err != nil {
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

// runColumns is the bench_runs SELECT list, in scanRun's order.
func (s *Store) runColumns() string {
	return `run_id, dataset_id, dataset_version, matrix_name, git_sha, harness, model, tier,
	repeats, created_at, status, verdict, verdict_reason, config_json, ` +
		s.sel("bench_runs", "harness_version", "''")
}

type scanner interface{ Scan(...any) error }

func scanRun(sc scanner) (RunRecord, error) {
	var r RunRecord
	var created string
	if err := sc.Scan(&r.RunID, &r.DatasetID, &r.DatasetVersion, &r.MatrixName, &r.GitSHA, &r.Harness,
		&r.Model, &r.Tier, &r.Repeats, &created, &r.Status, &r.Verdict, &r.VerdictReason, &r.ConfigJSON,
		&r.HarnessVersion); err != nil {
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
		`SELECT `+s.runColumns()+` FROM bench_runs ORDER BY created_at DESC, run_id DESC`)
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

	head, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+s.runColumns()+` FROM bench_runs WHERE run_id = ?`, runID))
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
			mean_tokens, mean_usd, usd_known, mean_wall_ms, mean_cache_hit_ratio, pareto_optimal, ` +
			s.sel("bench_arm_summaries", "median_tokens", "0") + `, ` +
			s.sel("bench_arm_summaries", "median_usd", "0") + `, ` +
			s.sel("bench_arm_summaries", "median_known", "0") + `, ` +
			s.sel("bench_arm_summaries", "cost_per_pass_usd", "0") + `, ` +
			s.sel("bench_arm_summaries", "cost_per_pass_known", "0") + `, ` +
			s.sel("bench_arm_summaries", "cache_known", "0") + `, ` +
			s.sel("bench_arm_summaries", "efficiency_pass_rate", "0") + `, ` +
			s.sel("bench_arm_summaries", "efficiency_known", "0") + `
			FROM bench_arm_summaries WHERE run_id = ? ORDER BY arm`, func(sc scanner) error {
			var a ArmSummary
			var known, pareto, medKnown, cppKnown, cacheKnown, effKnown int
			if err := sc.Scan(&a.Arm, &a.Trials, &a.Valid, &a.Passed, &a.PassRate, &a.WilsonLo, &a.WilsonHi,
				&a.PassAtK, &a.PassPowK, &a.MeanTokens, &a.MeanUSD, &known, &a.MeanWallMS,
				&a.MeanCacheHitRatio, &pareto, &a.MedianTokens, &a.MedianUSD, &medKnown, &a.CostPerPassUSD,
				&cppKnown, &cacheKnown, &a.EfficiencyPassRate, &effKnown); err != nil {
				return err
			}
			a.USDKnown, a.ParetoOptimal = known != 0, pareto != 0
			a.MedianKnown, a.CostPerPassKnown, a.CacheKnown, a.EfficiencyKnown = medKnown != 0, cppKnown != 0, cacheKnown != 0, effKnown != 0
			run.Arms = append(run.Arms, a)
			return nil
		}},
		{`SELECT trial_id, task_id, surface, arm, block_idx, status, invalid_reason, passed, wall_ms, turns,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, total_tokens,
			cache_hit_ratio, usd_cost, final_text, trajectory_json, failures_json, ` +
			s.sel("bench_trials", "error", "''") + `, ` + s.sel("bench_trials", "efficiency_passed", "1") + `
			FROM bench_trials WHERE run_id = ? ORDER BY trial_id`, func(sc scanner) error {
			var t TrialRecord
			var passed, effPassed int
			var usd sql.NullFloat64
			if err := sc.Scan(&t.TrialID, &t.TaskID, &t.Surface, &t.Arm, &t.BlockIdx, &t.Status,
				&t.InvalidReason, &passed, &t.WallMS, &t.Turns, &t.InputTokens, &t.OutputTokens,
				&t.CacheReadTokens, &t.CacheWriteTokens, &t.TotalTokens, &t.CacheHitRatio, &usd,
				&t.FinalText, &t.TrajectoryJSON, &t.FailuresJSON, &t.Error, &effPassed); err != nil {
				return err
			}
			t.Passed, t.EfficiencyPassed = passed != 0, effPassed != 0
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

// PruneOptions bounds how much completed benchmark history a Store keeps. A
// zero limit is disabled. Runs whose status is "running" are never pruned and
// don't count toward MaxRuns, but their bytes do count toward MaxBytes.
type PruneOptions struct {
	// MaxRuns keeps the newest N completed runs; older completed runs go.
	MaxRuns int
	// MaxDays deletes completed runs created before now minus N days.
	MaxDays int
	// MaxBytes evicts the oldest completed runs until the estimated payload
	// size of the store fits. The estimate is the sum of the byte lengths
	// of every text column of every run and its children (config, trial
	// transcripts, grader output, judgment criteria and errors). It is
	// deterministic and does not track on-disk pages; VACUUM reclaims those.
	MaxBytes int64
	// DryRun reports what would be deleted and changes nothing: no delete, no
	// checkpoint, no vacuum.
	DryRun bool
	// AllowVacuum permits VACUUM after a prune that deleted runs. Callers set it
	// only when free disk space is at least 2*dbSize + hardByteFloor, since
	// VACUUM needs a full copy of the database. Without it the file is only
	// checkpointed and truncated.
	AllowVacuum bool
	// Now anchors MaxDays. Zero means the current time.
	Now time.Time
}

// PruneResult reports what a Prune did or, under DryRun, would do.
type PruneResult struct {
	// DeletedRunIDs lists the pruned run ids, oldest first. Under DryRun these
	// are the runs that would be deleted.
	DeletedRunIDs []string
	// DeletedRuns is len(DeletedRunIDs).
	DeletedRuns int
	// BytesBefore and BytesAfter are the payload estimate before and after the
	// prune (see PruneOptions.MaxBytes).
	BytesBefore int64
	BytesAfter  int64
	// Checkpointed is true when the WAL was checkpointed and truncated.
	Checkpointed bool
	// Vacuumed is true when VACUUM ran.
	Vacuumed bool
	// SkippedBusy is true when another connection held the database lock. The
	// store is unchanged or only partly maintained, and the caller may retry.
	SkippedBusy bool
}

// runSize is one run's status, age and payload estimate.
type runSize struct {
	id      string
	created time.Time
	running bool
	bytes   int64
}

// payloadSizes returns every run with its payload estimate, newest first.
func (s *Store) payloadSizes(ctx context.Context) ([]runSize, error) {
	trialErrorSize := ""
	if s.cols["bench_trials.error"] {
		trialErrorSize = ` + IFNULL(LENGTH(CAST(t.error AS BLOB)),0)`
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.run_id, r.created_at, r.status,
			IFNULL(LENGTH(CAST(r.config_json AS BLOB)), 0)
			+ (SELECT IFNULL(SUM(IFNULL(LENGTH(CAST(t.final_text AS BLOB)),0) + IFNULL(LENGTH(CAST(t.trajectory_json AS BLOB)),0)
				+ IFNULL(LENGTH(CAST(t.failures_json AS BLOB)),0) + IFNULL(LENGTH(CAST(t.invalid_reason AS BLOB)),0)`+trialErrorSize+`), 0)
				FROM bench_trials t WHERE t.run_id = r.run_id)
			+ (SELECT IFNULL(SUM(IFNULL(LENGTH(CAST(g.output AS BLOB)),0)), 0)
				FROM bench_graders g WHERE g.run_id = r.run_id)
			+ (SELECT IFNULL(SUM(IFNULL(LENGTH(CAST(j.criteria_json AS BLOB)),0) + IFNULL(LENGTH(CAST(j.error AS BLOB)),0)), 0)
				FROM bench_judgments j WHERE j.run_id = r.run_id)
		FROM bench_runs r ORDER BY r.created_at DESC, r.run_id DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []runSize
	for rows.Next() {
		var rs runSize
		var created, status string
		if err := rows.Scan(&rs.id, &created, &status, &rs.bytes); err != nil {
			return nil, err
		}
		t, err := time.Parse(storeTimeLayout, created)
		if err != nil {
			return nil, fmt.Errorf("run %q: bad created_at %q: %w", rs.id, created, err)
		}
		rs.created = t.UTC()
		rs.running = status == "running"
		out = append(out, rs)
	}
	return out, rows.Err()
}

// isBusy reports whether err is SQLITE_BUSY or SQLITE_LOCKED, primary or extended.
func isBusy(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	code := se.Code() & 0xff
	return code == 5 || code == 6 // SQLITE_BUSY, SQLITE_LOCKED
}

// Prune deletes completed runs outside the bounds in opts, oldest first, and
// lets their children go by the schema's ON DELETE CASCADE. Running runs are
// never deleted. After a real prune it checkpoints and truncates the WAL, and
// it runs VACUUM only when opts.AllowVacuum is set and something was deleted.
// A lock held by another connection yields SkippedBusy with a nil error.
func (s *Store) Prune(ctx context.Context, opts PruneOptions) (PruneResult, error) {
	if s.readOnly && !opts.DryRun {
		return PruneResult{}, ErrReadOnly
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()

	var res PruneResult
	fail := func(err error) (PruneResult, error) {
		if isBusy(err) {
			return PruneResult{SkippedBusy: true}, nil
		}
		return PruneResult{}, fmt.Errorf("bench store: %w", err)
	}

	runs, err := s.payloadSizes(ctx)
	if err != nil {
		return fail(err)
	}
	var total int64
	for _, r := range runs {
		total += r.bytes
	}
	res.BytesBefore = total

	doomed := make(map[string]bool)
	var completed []runSize // newest first
	for _, r := range runs {
		if !r.running {
			completed = append(completed, r)
		}
	}
	for i, r := range completed {
		if opts.MaxRuns > 0 && i >= opts.MaxRuns {
			doomed[r.id] = true
		}
		if opts.MaxDays > 0 && r.created.Before(now.AddDate(0, 0, -opts.MaxDays)) {
			doomed[r.id] = true
		}
	}
	remaining := total
	for _, r := range runs {
		if doomed[r.id] {
			remaining -= r.bytes
		}
	}
	if opts.MaxBytes > 0 && remaining > opts.MaxBytes {
		// Evict oldest first: walk completed runs from the end of the newest-first list.
		for i := len(completed) - 1; i >= 0 && remaining > opts.MaxBytes; i-- {
			r := completed[i]
			if doomed[r.id] {
				continue
			}
			doomed[r.id] = true
			remaining -= r.bytes
		}
	}

	for i := len(runs) - 1; i >= 0; i-- { // oldest first
		if doomed[runs[i].id] {
			res.DeletedRunIDs = append(res.DeletedRunIDs, runs[i].id)
		}
	}
	res.DeletedRuns = len(res.DeletedRunIDs)
	res.BytesAfter = remaining
	if opts.DryRun {
		return res, nil
	}
	if res.DeletedRuns == 0 {
		// Nothing to delete: still truncate the WAL, but never vacuum.
		res.Checkpointed, err = s.checkpoint(ctx)
		if err != nil {
			return fail(err)
		}
		return res, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range res.DeletedRunIDs {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM bench_runs WHERE run_id = ? AND status <> 'running'`, id); err != nil {
			return fail(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}

	// The delete is committed from here on: a maintenance error must not discard it.
	if res, err = s.afterCommit(ctx, res, opts.AllowVacuum); err != nil {
		return res, err
	}
	return res, nil
}

// afterCommit checkpoints and, when allowed, vacuums after a committed prune.
// A busy lock sets SkippedBusy and returns nil; other errors are returned with res intact.
func (s *Store) afterCommit(ctx context.Context, res PruneResult, allowVacuum bool) (PruneResult, error) {
	maintErr := func(err error) (PruneResult, error) {
		if isBusy(err) {
			res.SkippedBusy = true
			return res, nil
		}
		return res, fmt.Errorf("bench store: %w", err)
	}
	var err error
	res.Checkpointed, err = s.checkpoint(ctx)
	if err != nil {
		return maintErr(err)
	}
	if !allowVacuum {
		return res, nil
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		return maintErr(err)
	}
	res.Vacuumed = true
	// VACUUM in WAL mode writes through the WAL; truncate it again.
	res.Checkpointed, err = s.checkpoint(ctx)
	if err != nil {
		return maintErr(err)
	}
	return res, nil
}

// checkpoint truncates the WAL. A busy checkpoint is not an error; it reports false.
func (s *Store) checkpoint(ctx context.Context) (bool, error) {
	var busy, logFrames, done int
	if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &done); err != nil {
		return false, err
	}
	return busy == 0, nil
}
