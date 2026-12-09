// This file defines the typed SQLite projection and its atomic rebuild and read APIs.

package baseline

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/telemetry"
	_ "modernc.org/sqlite" // Registers the pure-Go database/sql driver.
)

const schemaVersion = 2

// Fixed-width UTC RFC3339 keeps lexical ordering chronological, including at
// whole-second boundaries. Archive event timestamps may have nanoseconds.
const timestampLayout = "2006-01-02T15:04:05.000000000Z"

var errBuilderClosed = errors.New("baseline: builder is closed")

type column struct {
	name, class string
}

type table struct {
	name, names, create, insert string
	columns                     []column
}

// defineTable keeps SQL types, string allowlists, and INSERT order together.
// These declarations are static; neither SQL identifiers nor types come from
// archive data. Ordinary rowid tables let rejected key components be NULL
// rather than requiring a fabricated ID or dropping an entire row.
func defineTable(name, fields, key string) table {
	t := table{name: name}
	var names, defs, binds []string
	for _, field := range strings.Fields(fields) {
		n, class, _ := strings.Cut(field, ":")
		t.columns = append(t.columns, column{n, class})
		names, binds = append(names, n), append(binds, "?")
		typ := "TEXT"
		switch class {
		case "int":
			typ = "INTEGER"
		case "real":
			typ = "REAL"
		}
		defs = append(defs, n+" "+typ)
	}
	t.names = strings.Join(names, ", ")
	if key != "" {
		defs = append(defs, "PRIMARY KEY ("+key+")")
	}
	t.create = "CREATE TABLE " + name + " (" + strings.Join(defs, ", ") + ")"
	t.insert = "INSERT INTO " + name + " (" + t.names + ") VALUES (" + strings.Join(binds, ", ") + ")"
	return t
}

const archiveColumn = "archive_dir:path "
const classes = " human_wait:real ci_merge_wait:real scheduler_overhead:real agent_active:real unattributed:real "
const personaColumns = " persona:id provider:optid model:optpath effort:optid tier:optid "

var (
	runsTable = defineTable("runs", archiveColumn+`run:id origin:origin derived:int controlled:int
		workflow:rootworkflow lane:lane outcome:outcome goal_bead:optid molecule_root:optid
		started_at:time ended_at:time wall_seconds:real`+classes+`dependency_wait:real
		count_spawns:int count_subagent_spawns:int count_review_rounds:int count_questions:int
		count_respawns:int count_stalls:int count_lost:int count_revives:int
		fingerprint_composite:hash64 fingerprint_composite12:hash12 shachar_version:id harness_name:id harness_version:id
		ci_red_first_push:int foreign_commits:int changes_requested:int deploy_failed:int pr_number:int merge_sha:oid merged_at:time`,
		"archive_dir")
	gapsTable      = defineTable("gaps", archiveColumn+"path:id", "")
	workflowsTable = defineTable("workflows", archiveColumn+`molecule:id workflow:invocationworkflow parent_step:optid
		parent_molecule:optid started_at:time ended_at:time outcome:outcome origin:origin`, "archive_dir, molecule")
	stepsTable = defineTable("steps", archiveColumn+"molecule:optid workflow:invocationworkflow step:id arm:optid phase:phase rounds:int"+classes,
		"archive_dir, molecule, workflow, step, arm")
	phasesTable = defineTable("phases", archiveColumn+"workflow:invocationworkflow phase:phase rounds:int"+classes, "archive_dir, workflow, phase")
	tokensTable = defineTable("tokens", archiveColumn+personaColumns+`workflow:optinvocationworkflow step:optid subagent:int
		input:int output:int cache_read:int cache_write:int reasoning:int complete:int`, "")
	reviewTable       = defineTable("review_findings", archiveColumn+"source:source severity:severity count:int", "archive_dir, source, severity")
	personasTable     = defineTable("fingerprint_personas", archiveColumn+personaColumns, "")
	filesTable        = defineTable("fingerprint_files", archiveColumn+"path:path sha256:hash64", "")
	driftTable        = defineTable("fingerprint_drift", archiveColumn+"ordinal:int shachar_version:id path:path sha256:hash64", "")
	summariesTable    = defineTable("run_summaries", archiveColumn+"seq:int ts:time run:id lane:lane wall_clock_seconds:real key_shape:shape step_durations_absent:int", "archive_dir, seq")
	summaryStepsTable = defineTable("run_summary_steps", archiveColumn+"seq:int key:id seconds:real", "archive_dir, seq, key")
	lifecycleTable    = defineTable("lifecycle", archiveColumn+"run_id:id stage:id last_event_ts:time", "archive_dir")
	datasetTables     = []table{runsTable, gapsTable, workflowsTable, stepsTable, phasesTable, tokensTable, reviewTable,
		personasTable, filesTable, driftTable, summariesTable, summaryStepsTable, lifecycleTable}
)

// Invocation labels are the root workflows plus the non-root prefixes emitted
// by report_position.py in the committed formulas. The run header is root-only.
var invocationWorkflow = oneOf(append(slices.Clone(runrecord.Workflows),
	"build-direct", "planning-artifact-review", "principal-planning", "pull-request", "review-panel",
)...)

var (
	idToken     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	relative    = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)
	lowerHex    = regexp.MustCompile(`^[a-f0-9]+$`)
	stringRules = map[string]func(string) bool{
		"id":                    idToken.MatchString,
		"optid":                 func(s string) bool { return s == "" || idToken.MatchString(s) },
		"path":                  payloadRelativePath,
		"optpath":               func(s string) bool { return s == "" || payloadRelativePath(s) },
		"origin":                oneOf(runrecord.Origins...),
		"rootworkflow":          oneOf(runrecord.Workflows...),
		"invocationworkflow":    invocationWorkflow,
		"optinvocationworkflow": func(s string) bool { return s == "" || invocationWorkflow(s) },
		"lane":                  oneOf(runrecord.Lanes...),
		"outcome":               oneOf(runrecord.Outcomes...),
		"phase":                 oneOf(append(slices.Clone(runrecord.Phases), runrecord.PhaseUnknown)...),
		"shape":                 oneOf("bare", "qualified"),
		"review":                oneOf(runrecord.ReviewFindingKeys...),
		"source":                oneOf("build", "research"),
		"severity":              oneOf("must-fix", "should-fix", "nit", "critical", "material", "advisory"),
		"time": func(s string) bool {
			_, err := time.Parse(timestampLayout, s)
			return err == nil
		},
		"hash64": hexLength(64),
		"hash12": hexLength(12),
		// A merge SHA is a canonical Git object ID, not a content fingerprint.
		"oid": hexLength(40, 64),
	}
)

func payloadRelativePath(s string) bool {
	return relative.MatchString(s) && !strings.HasPrefix(s, "/") && !slices.Contains(strings.Split(s, "/"), "..")
}

func oneOf(values ...string) func(string) bool {
	return func(s string) bool { return slices.Contains(values, s) }
}

func hexLength(lengths ...int) func(string) bool {
	return func(s string) bool { return slices.Contains(lengths, len(s)) && lowerHex.MatchString(s) }
}

// checkedText is the only path from a string value into the projection. A nil
// value is already absent, not rejected. Times are validated after formatting.
func checkedText(class string, value any) (any, bool) {
	var s string
	switch v := value.(type) {
	case nil:
		return nil, true
	case string:
		s = v
	case *string:
		if v == nil {
			return nil, true
		}
		s = *v
	case time.Time:
		if v.IsZero() {
			return nil, true
		}
		s = v.UTC().Format(timestampLayout)
	case *time.Time:
		if v == nil {
			return nil, true
		}
		return checkedText(class, *v)
	default:
		panic("baseline: non-text value in text projection")
	}
	if !stringRules[class](s) {
		return nil, false
	}
	return s, true
}

func sqliteDB(path, mode string) (*sql.DB, error) {
	// Use an escaped file URI: a path containing '?' or '#' is not an option.
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=" + mode}
	db, err := sql.Open("sqlite", u.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

// Builder stages a dataset in a private file beside its destination. It is
// single-use and not safe for concurrent use. Defer Abort after NewBuilder.
type Builder struct {
	path, temp string
	db         *sql.DB
	tx         *sql.Tx
	failed     error
}

// NewBuilder creates a private sibling of path and initializes schema V2 in
// the same transaction as its data. An existing staging file is never reused.
func NewBuilder(path string) (_ *Builder, err error) {
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	temp := path + ".tmp-" + strconv.Itoa(os.Getpid())
	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	b := &Builder{path: path, temp: temp}
	defer func() {
		if err != nil {
			err = errors.Join(err, b.Abort())
		}
	}()
	if err = f.Close(); err != nil {
		return nil, err
	}
	b.db, err = sqliteDB(temp, "rw")
	if err != nil {
		return nil, err
	}
	b.tx, err = b.db.Begin()
	if err != nil {
		return nil, err
	}
	if err = b.createSchema(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Builder) createSchema() error {
	if _, err := b.tx.Exec("CREATE TABLE meta (key TEXT PRIMARY KEY, value ANY) STRICT"); err != nil {
		return err
	}
	for _, t := range datasetTables {
		if _, err := b.tx.Exec(t.create); err != nil {
			return err
		}
	}
	builtAt, _ := checkedText("time", time.Now())
	buildVersion := telemetry.BuildVersion()
	if buildVersion == "" {
		buildVersion = "dev" // Standalone callers have no CLI telemetry installation.
	}
	version, ok := checkedText("id", buildVersion)
	if !ok {
		b.addGap(nil, "dataset.meta.value.rejected")
	}
	_, err := b.tx.Exec(`INSERT INTO meta (key, value) VALUES ('schema_version', ?), ('built_at', ?), ('shachar_version', ?)`,
		schemaVersion, builtAt, version)
	return errors.Join(b.failed, err)
}

// Commit finishes the transaction, syncs the staged file and atomically
// replaces the destination. After any write error it aborts instead.
func (b *Builder) Commit() (err error) {
	if b.temp == "" {
		return errBuilderClosed
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, b.Abort())
		}
	}()
	if err = b.ready(); err != nil {
		return err
	}
	if err = b.tx.Commit(); err != nil {
		return err
	}
	b.tx = nil
	if err = b.db.Close(); err != nil {
		return err
	}
	b.db = nil
	f, err := os.OpenFile(b.temp, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Rename(b.temp, b.path); err != nil {
		return err
	}
	b.temp = ""
	return nil
}

// Abort discards an unpublished build. It is safe to call after Commit.
func (b *Builder) Abort() error {
	var err error
	if b.tx != nil {
		if rollback := b.tx.Rollback(); !errors.Is(rollback, sql.ErrTxDone) {
			err = rollback
		}
		b.tx = nil
	}
	if b.db != nil {
		err = errors.Join(err, b.db.Close())
		b.db = nil
	}
	if b.temp != "" {
		if remove := os.Remove(b.temp); remove != nil && !errors.Is(remove, os.ErrNotExist) {
			return errors.Join(err, remove)
		}
		b.temp = ""
	}
	return err
}

func (b *Builder) ready() error {
	if b.tx == nil {
		return errBuilderClosed
	}
	return b.failed
}

// addGap receives only a checked archive dir and a checked or generated path.
// The direct insert avoids recursion when a gap's own input is rejected.
func (b *Builder) addGap(dir, path any) {
	if b.failed == nil {
		_, b.failed = b.tx.Exec(gapsTable.insert, dir, path)
	}
}

func (b *Builder) project(t table, dir string, fields ...any) {
	if b.failed != nil {
		return
	}
	values := append([]any{dir}, fields...)
	if len(values) != len(t.columns) {
		panic("baseline: wrong arity for " + t.name)
	}
	for i, c := range t.columns {
		switch c.class {
		case "int":
			continue
		case "real":
			if n, ok := values[i].(*float64); ok && n != nil {
				values[i] = *n
			}
			if n, ok := values[i].(float64); ok && (math.IsNaN(n) || math.IsInf(n, 0)) {
				b.failed = fmt.Errorf("baseline: non-finite %s.%s", t.name, c.name)
				return
			}
		default:
			v, ok := checkedText(c.class, values[i])
			values[i] = v
			if !ok {
				b.addGap(values[0], "dataset."+t.name+"."+c.name+".rejected")
			}
		}
	}
	if b.failed == nil {
		_, b.failed = b.tx.Exec(t.insert, values...)
	}
}

// knownRecordGap admits only field paths emitted by the record fold. Syntax
// checks alone would let arbitrary archive text through as an apparent path.
var knownRecordGap = oneOf(
	runrecord.GapWorkflow, runrecord.GapLane, runrecord.GapOutcome, runrecord.GapStartedAt, runrecord.GapEndedAt,
	runrecord.GapTime, runrecord.GapTimeHumanWait, runrecord.GapTimeCIMergeWait, runrecord.GapTimeSchedulerOverhead, runrecord.GapTimeAgentActive, runrecord.GapTimeUnattributed, runrecord.GapTimeWorkerEnd,
	runrecord.GapStepsPhase, runrecord.GapStepsPhaseUnverified, runrecord.GapStepsMolecule, runrecord.GapWorkflowsParentMolecule, runrecord.GapWorkflowsOutcome,
	runrecord.GapCountSpawns, runrecord.GapCountSubagentSpawns, runrecord.GapCountReviewRounds, runrecord.GapCountQuestions, runrecord.GapCountRespawns, runrecord.GapCountStalls, runrecord.GapCountLost, runrecord.GapCountRevives,
	runrecord.GapTokens, runrecord.GapTokensSteps, runrecord.GapTokensSubagents, runrecord.GapTokensSpawn, runrecord.GapQualityReviewFindings, runrecord.GapQualityCIRedFirstPush, runrecord.GapQualityForeignCommits, runrecord.GapQualityChangesRequested, runrecord.GapQualityDeployFailed, runrecord.GapPRMergeSHA,
	runrecord.GapFingerprintShacharVersion, runrecord.GapFingerprintHarness, runrecord.GapFingerprintFiles, runrecord.GapFingerprintFilesDrift, runrecord.GapFingerprintFilesSkills,
)

// AddRecord stores only the typed projection of rec, without modifying it.
// archiveDir names the entry relative to the archive root, not a host path.
func (b *Builder) AddRecord(archiveDir string, rec runrecord.Record) error {
	if err := b.ready(); err != nil {
		return err
	}
	if rec.SchemaVersion != runrecord.SchemaVersion {
		b.failed = fmt.Errorf("baseline: unsupported record schema version %d", rec.SchemaVersion)
		return b.failed
	}
	b.addRun(archiveDir, rec)
	for _, path := range rec.Gaps {
		if knownRecordGap(path) {
			b.project(gapsTable, archiveDir, path)
		} else {
			dir, _ := checkedText("path", archiveDir)
			b.addGap(dir, "dataset.gaps.path.rejected")
		}
	}
	for _, w := range rec.Workflows {
		b.project(workflowsTable, archiveDir, w.Molecule, w.Workflow, w.ParentStep, w.ParentMolecule, w.StartedAt, w.EndedAt, w.Outcome, w.Origin)
	}
	for _, s := range rec.Steps {
		b.project(stepsTable, archiveDir, append([]any{s.Molecule, s.Workflow, s.Step, s.Arm, s.Phase, s.Rounds}, timeClasses(s.Time)...)...)
	}
	for _, p := range rec.Phases {
		b.project(phasesTable, archiveDir, append([]any{p.Workflow, p.Phase, p.Rounds}, timeClasses(p.Time)...)...)
	}
	for _, t := range rec.Tokens {
		b.project(tokensTable, archiveDir, t.Persona, t.Provider, t.Model, t.Effort, t.Tier, t.Workflow, t.Step, t.Subagent,
			t.Input, t.Output, t.CacheRead, t.CacheWrite, t.Reasoning, t.Complete)
	}
	for _, key := range slices.Sorted(maps.Keys(rec.Quality.ReviewFindings)) {
		v, ok := checkedText("review", key)
		if !ok {
			dir, _ := checkedText("path", archiveDir)
			b.addGap(dir, "dataset.review_findings.source.rejected")
			b.addGap(dir, "dataset.review_findings.severity.rejected")
			b.project(reviewTable, archiveDir, nil, nil, rec.Quality.ReviewFindings[key])
			continue
		}
		source, severity, _ := strings.Cut(v.(string), ":")
		b.project(reviewTable, archiveDir, source, severity, rec.Quality.ReviewFindings[key])
	}
	b.addFingerprint(archiveDir, rec.Fingerprint)
	return b.failed
}

func timeClasses(t runrecord.TimeClasses) []any {
	return []any{t.HumanWait, t.CIMergeWait, t.SchedulerOverhead, t.AgentActive, t.Unattributed}
}

func (b *Builder) addRun(dir string, r runrecord.Record) {
	var harnessName, harnessVersion, dep any
	if h := r.Fingerprint.Harness; h != nil {
		harnessName, harnessVersion = h.Name, h.Version
	}
	if r.Time.SchedulerOverhead != nil {
		dep = r.TimeDetail.DependencyWait
	}
	c, f, q, p := r.Counts, r.Fingerprint, r.Quality, r.PR
	values := []any{r.Run, r.Origin, r.Derived, r.Controlled, r.Workflow, r.Lane, r.Outcome, r.GoalBead, r.MoleculeRoot,
		r.StartedAt, r.EndedAt, r.WallSeconds}
	values = append(values, timeClasses(r.Time)...)
	b.project(runsTable, dir, append(values, dep, c.Spawns, c.SubagentSpawns, c.ReviewRounds, c.Questions, c.Respawns, c.Stalls, c.Lost, c.Revives,
		f.Composite, f.Composite12, f.ShacharVersion, harnessName, harnessVersion,
		q.CIRedFirstPush, q.ForeignCommits, q.ChangesRequested, q.DeployFailed, p.Number, p.MergeSHA, p.MergedAt)...)
}

func (b *Builder) addFingerprint(dir string, f runrecord.Fingerprint) {
	for _, p := range f.Personas {
		b.project(personasTable, dir, p.Persona, p.Provider, p.Model, p.Effort, p.Tier)
	}
	for _, file := range f.Files {
		b.project(filesTable, dir, file.Path, file.SHA256)
	}
	for _, d := range f.Drift {
		if len(d.Files) == 0 {
			b.project(driftTable, dir, d.Ordinal, d.ShacharVersion, nil, nil)
		}
		for _, file := range d.Files {
			b.project(driftTable, dir, d.Ordinal, d.ShacharVersion, file.Path, file.SHA256)
		}
	}
}

// RunSummaryRow represents one journal run.summary event, not a summary.json file.
type RunSummaryRow struct {
	Seq              int64
	TS               time.Time
	Run, Lane        string
	WallClockSeconds float64
	KeyShape         string
	Steps            []StepSeconds
	// StepDurationsAbsent is true only when step_durations was omitted; absent rows have no shape or steps.
	// Use this field, not len(Steps), to detect omission.
	StepDurationsAbsent bool
}

// StepSeconds pairs a journal run.summary step key (as written) with its duration.
type StepSeconds struct {
	Key     string
	Seconds float64
}

// AddRunSummary projects the journal event and its original step keys.
func (b *Builder) AddRunSummary(archiveDir string, s RunSummaryRow) error {
	if err := b.ready(); err != nil {
		return err
	}
	var shape any = s.KeyShape
	absent := 0
	if s.StepDurationsAbsent {
		if s.KeyShape != "" || len(s.Steps) != 0 {
			b.failed = errors.New("baseline: absent step_durations cannot have a key shape or steps")
			return b.failed
		}
		shape, absent = nil, 1
	}
	b.project(summariesTable, archiveDir, s.Seq, s.TS, s.Run, s.Lane, s.WallClockSeconds, shape, absent)
	for _, step := range s.Steps {
		b.project(summaryStepsTable, archiveDir, s.Seq, step.Key, step.Seconds)
	}
	return b.failed
}

// LifecycleRow contains the only fields read from an archived summary.json.
type LifecycleRow struct {
	RunID, Stage string
	LastEventTS  time.Time
}

// AddLifecycle projects the lifecycle snapshot for an archive entry.
func (b *Builder) AddLifecycle(archiveDir string, l LifecycleRow) error {
	if err := b.ready(); err != nil {
		return err
	}
	b.project(lifecycleTable, archiveDir, l.RunID, l.Stage, l.LastEventTS)
	return b.failed
}

// Store holds a read-only connection to an existing V2 dataset.
type Store struct{ db *sql.DB }

// Open opens path read-only and checks the schema version. It never creates a file.
func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	db, err := sqliteDB(path, "ro")
	if err != nil {
		return nil, err
	}
	var version int
	if err = db.QueryRow("SELECT value FROM meta WHERE key = 'schema_version'").Scan(&version); err == nil && version != schemaVersion {
		err = fmt.Errorf("baseline: unsupported dataset schema version %d (want %d)", version, schemaVersion)
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Store{db: db}, nil
}

// Close releases the dataset connection.
func (s *Store) Close() error { return s.db.Close() }

// RunFilter selects runs by end time in [Since, Until) and exact equality
// on run, origin, derived, controlled, workflow, lane, outcome, goal_bead,
// molecule_root, fingerprint_composite, fingerprint_composite12,
// shachar_version, harness_name, or harness_version. A zero bound is open.
type RunFilter struct {
	Since, Until time.Time
	Where        map[string]string
}

// RunRow contains the header projected into runs. The embedded record exposes
// its typed header (not the related lists, gaps, or review findings). Rejected
// or absent strings whose record fields are not pointers read as empty strings.
type RunRow struct {
	ArchiveDir     string
	DependencyWait *float64
	runrecord.Record
}

var runSelectors = oneOf("run", "origin", "derived", "controlled", "workflow", "lane", "outcome", "goal_bead", "molecule_root",
	"fingerprint_composite", "fingerprint_composite12", "shachar_version", "harness_name", "harness_version")

func timeWindow(column string, since, until time.Time) (terms []string, args []any) {
	if !since.IsZero() {
		terms, args = append(terms, column+" >= ?"), append(args, since.UTC().Format(timestampLayout))
	}
	if !until.IsZero() {
		terms, args = append(terms, column+" < ?"), append(args, until.UTC().Format(timestampLayout))
	}
	return terms, args
}

func where(terms []string) string {
	if len(terms) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(terms, " AND ")
}

// Runs reads the selected run headers in end-time order.
func (s *Store) Runs(filter RunFilter) (_ []RunRow, err error) {
	terms, args := timeWindow("ended_at", filter.Since, filter.Until)
	for _, col := range slices.Sorted(maps.Keys(filter.Where)) {
		if !runSelectors(col) {
			return nil, fmt.Errorf("baseline: unknown run selector %q", col)
		}
		value := filter.Where[col]
		if col == "controlled" || col == "derived" {
			switch value {
			case "true":
				value = "1"
			case "false":
				value = "0"
			}
		}
		terms, args = append(terms, col+" = ?"), append(args, value)
	}
	rows, err := s.db.Query("SELECT "+runsTable.names+" FROM runs"+where(terms)+" ORDER BY ended_at, archive_dir", args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	var out []RunRow
	for rows.Next() {
		r, err := readRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func readRun(rows *sql.Rows) (RunRow, error) {
	var r RunRow
	var archiveDir, run, origin, workflow, lane, outcome, goal, root, composite, composite12 sql.NullString
	var started, ended, merged *string
	var harnessName, harnessVersion *string
	c, t, f, q, p := &r.Counts, &r.Time, &r.Fingerprint, &r.Quality, &r.PR
	if err := rows.Scan(&archiveDir, &run, &origin, &r.Derived, &r.Controlled, &workflow, &lane, &outcome, &goal, &root,
		&started, &ended, &r.WallSeconds, &t.HumanWait, &t.CIMergeWait, &t.SchedulerOverhead, &t.AgentActive, &t.Unattributed, &r.DependencyWait,
		&c.Spawns, &c.SubagentSpawns, &c.ReviewRounds, &c.Questions, &c.Respawns, &c.Stalls, &c.Lost, &c.Revives,
		&composite, &composite12, &f.ShacharVersion, &harnessName, &harnessVersion,
		&q.CIRedFirstPush, &q.ForeignCommits, &q.ChangesRequested, &q.DeployFailed, &p.Number, &p.MergeSHA, &merged); err != nil {
		return RunRow{}, err
	}
	r.SchemaVersion = runrecord.SchemaVersion
	r.ArchiveDir, r.Run, r.Origin = archiveDir.String, run.String, origin.String
	r.Workflow, r.Lane, r.Outcome, r.GoalBead, r.MoleculeRoot = workflow.String, lane.String, outcome.String, goal.String, root.String
	f.Composite, f.Composite12 = composite.String, composite12.String
	if harnessName != nil || harnessVersion != nil {
		f.Harness = &runrecord.Harness{}
		if harnessName != nil {
			f.Harness.Name = *harnessName
		}
		if harnessVersion != nil {
			f.Harness.Version = *harnessVersion
		}
	}
	if r.DependencyWait != nil {
		r.TimeDetail.DependencyWait = *r.DependencyWait
	}
	var err error
	if r.StartedAt, err = readTimestamp(started); err != nil {
		return RunRow{}, err
	}
	if r.EndedAt, err = readTimestamp(ended); err != nil {
		return RunRow{}, err
	}
	if merged != nil {
		at, err := readTimestamp(merged)
		if err != nil {
			return RunRow{}, err
		}
		p.MergedAt = &at
	}
	return r, nil
}

func readTimestamp(s *string) (time.Time, error) {
	if s == nil {
		return time.Time{}, nil
	}
	return time.Parse(timestampLayout, *s)
}

// RunSummaries reads journal run.summary events in timestamp order, with their
// original step keys, in the half-open [since, until) window. Zero bounds are open.
func (s *Store) RunSummaries(since, until time.Time) (_ []RunSummaryRow, err error) {
	terms, args := timeWindow("s.ts", since, until)
	rows, err := s.db.Query(`SELECT s.rowid, s.seq, s.ts, s.run, s.lane, s.wall_clock_seconds, s.key_shape, s.step_durations_absent, d.key, d.seconds
		FROM run_summaries s LEFT JOIN run_summary_steps d ON s.archive_dir = d.archive_dir AND s.seq = d.seq`+
		where(terms)+` ORDER BY s.ts, s.archive_dir, s.seq, s.rowid, d.key`, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	var out []RunSummaryRow
	var lastID int64
	for rows.Next() {
		var r RunSummaryRow
		var id int64
		var ts *string
		var run, lane, shape, key sql.NullString
		var seconds sql.NullFloat64
		if err := rows.Scan(&id, &r.Seq, &ts, &run, &lane, &r.WallClockSeconds, &shape, &r.StepDurationsAbsent, &key, &seconds); err != nil {
			return nil, err
		}
		if len(out) == 0 || id != lastID {
			r.TS, err = readTimestamp(ts)
			if err != nil {
				return nil, err
			}
			r.Run, r.Lane, r.KeyShape = run.String, lane.String, shape.String
			out, lastID = append(out, r), id
		}
		if key.Valid && seconds.Valid {
			out[len(out)-1].Steps = append(out[len(out)-1].Steps, StepSeconds{Key: key.String, Seconds: seconds.Float64})
		}
	}
	return out, rows.Err()
}
