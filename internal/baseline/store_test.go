// These tests exercise the typed projection, read boundaries, and atomic publication on disk.

package baseline

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
)

func storeOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func storeBuilder(t *testing.T, path string) *Builder {
	t.Helper()
	b, err := NewBuilder(path)
	storeOK(t, err)
	t.Cleanup(func() { storeOK(t, b.Abort()) })
	return b
}

func storeOpen(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	storeOK(t, err)
	t.Cleanup(func() { storeOK(t, s.Close()) })
	return s
}

func storePtr[T any](v T) *T { return &v }

func TestStoreRecordProjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "with ? and #", "baseline.sqlite")
	b := storeBuilder(t, path)
	start := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	end := start.Add(10 * time.Second)
	classes := runrecord.TimeClasses{SchedulerOverhead: storePtr(3.0), AgentActive: storePtr(7.0)}
	persona := runrecord.PersonaRow{Persona: "engineer", Provider: "anthropic", Model: "anthropic/claude-opus-5-5", Effort: "high", Tier: "capable"}
	file := runrecord.FileHash{Path: ".beads/formulas/build.toml", SHA256: strings.Repeat("a", 64)}
	rec := runrecord.Record{
		SchemaVersion: 1, Run: "run-1", Origin: "scheduler", Workflow: "build", Lane: "multi", Outcome: "completed", Controlled: true,
		MoleculeRoot: "root", StartedAt: start, EndedAt: end, WallSeconds: 10,
		Time: classes, TimeDetail: runrecord.TimeDetail{DependencyWait: 2},
		Counts: runrecord.Counts{Spawns: storePtr(int64(2)), Respawns: storePtr(int64(0))}, Gaps: []string{runrecord.GapCountQuestions},
		PR: runrecord.PR{Number: storePtr(int64(2754)), MergeSHA: storePtr(strings.Repeat("b", 40)), MergedAt: &end},
		Quality: runrecord.Quality{ReviewFindings: map[string]int64{"build:must-fix": 2, "research:advisory": 1},
			CIRedFirstPush: storePtr(false), ForeignCommits: storePtr(int64(3)), ChangesRequested: storePtr(int64(4))},
		Fingerprint: runrecord.ComputeFingerprint(runrecord.Components{
			ShacharVersion: storePtr("v1.2.3"), Harness: &runrecord.Harness{Name: "pi", Version: "1.2"},
			Personas: []runrecord.PersonaRow{persona, {Persona: "unknown-model"}}, Files: []runrecord.FileHash{file},
		}),
	}
	rec.Fingerprint.Drift = []runrecord.DriftRow{
		{Ordinal: 2, ShacharVersion: storePtr("v1.2.4"), Files: []runrecord.FileHash{file}},
		{Ordinal: 3, ShacharVersion: storePtr("v1.2.5")},
	}
	nested := []struct {
		workflow, step, phase string
		molecules             []string
	}{
		{"review-panel", "review", "review", []string{"review-1", "review-2"}},
		{"pull-request", "create", "ship", []string{"pr-1"}},
		{"principal-planning", "decompose", "plan", []string{"planning-1"}},
		{"planning-artifact-review", "prepare", "review", []string{"artifact-review-1"}},
		{"build-direct", "implement", "implement", []string{"direct-1"}},
	}
	for _, wf := range nested {
		for _, molecule := range wf.molecules {
			rec.Workflows = append(rec.Workflows, runrecord.WorkflowRow{
				Molecule: molecule, Workflow: wf.workflow, ParentStep: "ship", ParentMolecule: &rec.MoleculeRoot,
				StartedAt: start, EndedAt: end, Outcome: "completed", Origin: "scheduler",
			})
			rec.Steps = append(rec.Steps, runrecord.StepRow{Molecule: molecule, Workflow: wf.workflow, Step: wf.step, Phase: wf.phase, Rounds: 1, Time: classes})
		}
		rec.Phases = append(rec.Phases, runrecord.PhaseRow{Workflow: wf.workflow, Phase: wf.phase, Rounds: int64(len(wf.molecules)), Time: classes})
		rec.Tokens = append(rec.Tokens, runrecord.TokenRow{Persona: persona.Persona, Provider: persona.Provider, Model: persona.Model,
			Effort: persona.Effort, Tier: persona.Tier, Workflow: wf.workflow, Step: wf.step, Subagent: true,
			Input: storePtr(int64(60)), Output: storePtr(int64(20)), CacheRead: storePtr(int64(3)), Reasoning: storePtr(int64(5))})
	}
	// Unattributed token rows have an empty workflow, not an invalid label.
	rec.Tokens = append(rec.Tokens, runrecord.TokenRow{Persona: persona.Persona})
	storeOK(t, b.AddRecord("archive-1", rec))
	storeOK(t, b.AddLifecycle("archive-1", LifecycleRow{RunID: "run-1", Stage: "archived", LastEventTS: end}))
	storeOK(t, b.Commit())

	s := storeOpen(t, path)
	runs, err := s.Runs(RunFilter{Since: end, Until: end.Add(time.Nanosecond), Where: map[string]string{"controlled": "true", "workflow": "build"}})
	storeOK(t, err)
	if len(runs) != 1 {
		t.Fatalf("selected %d runs, want 1", len(runs))
	}
	want := rec
	want.Workflows, want.Steps, want.Phases, want.Tokens, want.Gaps = nil, nil, nil, nil, nil
	want.Fingerprint.Personas, want.Fingerprint.Files, want.Fingerprint.Drift = nil, nil, nil
	want.Quality.ReviewFindings = nil
	if expected := (RunRow{ArchiveDir: "archive-1", DependencyWait: storePtr(2.0), Record: want}); !reflect.DeepEqual(runs[0], expected) {
		t.Errorf("run header = %#v, want %#v", runs[0], expected)
	}
	for _, filter := range []RunFilter{
		{Until: end},
		{Where: map[string]string{"run": "run-1' OR 1=1 --"}},
	} {
		got, err := s.Runs(filter)
		storeOK(t, err)
		if len(got) != 0 {
			t.Errorf("Runs(%+v) = %d rows, want none", filter, len(got))
		}
	}
	if _, err := s.Runs(RunFilter{Where: map[string]string{"run OR 1=1": "run-1"}}); err == nil {
		t.Fatal("RunFilter accepted an unknown selector")
	}

	// These persisted projections are SQL surfaces used by report/compare.
	for _, wf := range nested {
		for _, molecule := range wf.molecules {
			storeCount(t, s, 1, `SELECT count(*) FROM workflows WHERE workflow=? AND molecule=? AND parent_molecule='root' AND outcome='completed'`, wf.workflow, molecule)
			storeCount(t, s, 1, `SELECT count(*) FROM steps WHERE workflow=? AND molecule=? AND step=? AND phase=? AND agent_active=7`, wf.workflow, molecule, wf.step, wf.phase)
		}
		storeCount(t, s, 1, `SELECT count(*) FROM phases WHERE workflow=? AND phase=? AND rounds=? AND human_wait IS NULL`, wf.workflow, wf.phase, len(wf.molecules))
		storeCount(t, s, 1, `SELECT count(*) FROM tokens WHERE workflow=? AND step=? AND complete=0 AND cache_write IS NULL AND cache_read=3 AND reasoning=5 AND subagent=1`, wf.workflow, wf.step)
	}
	storeCount(t, s, len(nested), `SELECT count(*) FROM tokens WHERE provider=? AND model=?`, persona.Provider, persona.Model)
	checks := []struct {
		query string
		want  int
	}{
		{`SELECT count(*) FROM runs WHERE count_questions IS NULL AND count_respawns = 0`, 1},
		{`SELECT count(*) FROM gaps WHERE archive_dir='archive-1' AND path='counts.questions'`, 1},
		{`SELECT count(*) FROM gaps WHERE path LIKE 'dataset.%.workflow.rejected'`, 0},
		{`SELECT count(*) FROM gaps WHERE path IN ('dataset.tokens.model.rejected', 'dataset.fingerprint_personas.model.rejected')`, 0},
		{`SELECT count(*) FROM tokens WHERE workflow='' AND model=''`, 1},
		{`SELECT count(*) FROM fingerprint_personas WHERE persona='unknown-model' AND model=''`, 1},
		{`SELECT count(*) FROM review_findings WHERE (source='build' AND severity='must-fix' AND count=2) OR (source='research' AND severity='advisory' AND count=1)`, 2},
		{`SELECT count(*) FROM fingerprint_personas WHERE persona='engineer' AND provider='anthropic' AND model='anthropic/claude-opus-5-5' AND effort='high' AND tier='capable'`, 1},
		{`SELECT count(*) FROM fingerprint_files WHERE path='.beads/formulas/build.toml' AND sha256='aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'`, 1},
		{`SELECT count(*) FROM fingerprint_drift WHERE (ordinal=2 AND path='.beads/formulas/build.toml' AND shachar_version='v1.2.4') OR (ordinal=3 AND path IS NULL AND shachar_version='v1.2.5')`, 2},
		{`SELECT count(*) FROM lifecycle JOIN runs USING(archive_dir) WHERE run_id='run-1' AND stage='archived' AND last_event_ts=ended_at`, 1},
	}
	for _, c := range checks {
		storeCount(t, s, c.want, c.query)
	}
}

func storeCount(t *testing.T, s *Store, want int, query string, args ...any) {
	t.Helper()
	var n int
	storeOK(t, s.db.QueryRow(query, args...).Scan(&n))
	if n != want {
		t.Errorf("%s with %v returned %d, want %d", query, args, n, want)
	}
}

func TestStoreRunSummaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.sqlite")
	b := storeBuilder(t, path)
	at := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	bare := RunSummaryRow{Seq: 5, TS: at, Run: "run-1", Lane: "single", WallClockSeconds: 13.5, KeyShape: "bare", Steps: []StepSeconds{{Key: "end", Seconds: 2}}}
	qualified := RunSummaryRow{Seq: 5, TS: at.Add(time.Nanosecond), Run: "run-2", Lane: "multi", WallClockSeconds: 21, KeyShape: "qualified", Steps: []StepSeconds{{Key: "build.end", Seconds: 3}}}
	storeOK(t, b.AddRunSummary("archive-1", bare))
	storeOK(t, b.AddRunSummary("archive-2", qualified))
	storeOK(t, b.Commit())
	s := storeOpen(t, path)
	for _, tc := range []struct {
		until time.Time
		want  []RunSummaryRow
	}{
		{qualified.TS, []RunSummaryRow{bare}},
		{time.Time{}, []RunSummaryRow{bare, qualified}},
	} {
		got, err := s.RunSummaries(at, tc.until)
		storeOK(t, err)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("RunSummaries until %v = %+v, want %+v", tc.until, got, tc.want)
		}
	}
}

func TestStoreRejectsDisallowedValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.sqlite")
	b := storeBuilder(t, path)
	const sentinel = "private question sentinel"
	const unknown = "review-panel-preview"
	const unsafeModel = "provider/../model"
	rec := runrecord.Record{
		SchemaVersion: 1, Run: sentinel, Origin: "scheduler", Workflow: "review-panel", Lane: "unsupported", Outcome: "completed",
		Workflows: []runrecord.WorkflowRow{{Molecule: "preview-1", Workflow: unknown, Origin: "scheduler", Outcome: "completed"}},
		Steps:     []runrecord.StepRow{{Molecule: "preview-1", Workflow: unknown, Step: "review", Phase: "review"}},
		Phases:    []runrecord.PhaseRow{{Workflow: unknown, Phase: "review"}},
		Tokens:    []runrecord.TokenRow{{Persona: "engineer", Model: unsafeModel, Workflow: unknown, Step: "review"}},
		Fingerprint: runrecord.Fingerprint{Composite: strings.Repeat("A", 64), Composite12: strings.Repeat("b", 12),
			Personas: []runrecord.PersonaRow{{Persona: "engineer", Model: unsafeModel}},
			Files:    []runrecord.FileHash{{Path: "safe/../secret", SHA256: strings.Repeat("c", 64)}}},
		Quality: runrecord.Quality{ReviewFindings: map[string]int64{"build:critical": 1}},
	}
	storeOK(t, b.AddRecord("archive-1", rec))
	storeOK(t, b.Commit())
	s := storeOpen(t, path)
	queries := []string{
		`SELECT run, lane, fingerprint_composite, workflow FROM runs`,
		`SELECT workflow FROM workflows`,
		`SELECT workflow FROM steps`,
		`SELECT workflow FROM phases`,
		`SELECT workflow, model FROM tokens`,
		`SELECT model FROM fingerprint_personas`,
		`SELECT path FROM fingerprint_files`,
		`SELECT source, severity FROM review_findings`,
	}
	for _, query := range queries {
		rows, err := s.db.Query(query)
		storeOK(t, err)
		if !rows.Next() {
			t.Fatalf("%s: row missing: %v", query, rows.Err())
		}
		names, err := rows.Columns()
		storeOK(t, err)
		values, dest := make([]sql.NullString, len(names)), make([]any, len(names))
		for i := range values {
			dest[i] = &values[i]
		}
		storeOK(t, rows.Scan(dest...))
		storeOK(t, rows.Close())
		for i, value := range values {
			if value.Valid {
				t.Errorf("%s: rejected %s value stored as %q", query, names[i], value.String)
			}
		}
	}
	rows, err := s.db.Query(`SELECT path FROM gaps WHERE archive_dir='archive-1' ORDER BY path`)
	storeOK(t, err)
	defer func() { storeOK(t, rows.Close()) }()
	var got []string
	for rows.Next() {
		var path string
		storeOK(t, rows.Scan(&path))
		got = append(got, path)
	}
	storeOK(t, rows.Err())
	want := []string{"dataset.fingerprint_files.path.rejected", "dataset.fingerprint_personas.model.rejected", "dataset.phases.workflow.rejected",
		"dataset.review_findings.severity.rejected", "dataset.review_findings.source.rejected",
		"dataset.runs.fingerprint_composite.rejected", "dataset.runs.lane.rejected", "dataset.runs.run.rejected", "dataset.runs.workflow.rejected",
		"dataset.steps.workflow.rejected", "dataset.tokens.model.rejected", "dataset.tokens.workflow.rejected", "dataset.workflows.workflow.rejected"}
	if !slices.Equal(got, want) {
		t.Errorf("rejection gaps = %v, want %v", got, want)
	}
	data, err := os.ReadFile(path)
	storeOK(t, err)
	if bytes.Contains(data, []byte(sentinel)) {
		t.Fatal("rejected free text reached the dataset file")
	}
}

func TestStoreDatasetHasNoContentColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.sqlite")
	b := storeBuilder(t, path)
	storeOK(t, b.Commit())
	s := storeOpen(t, path)
	rows, err := s.db.Query(`SELECT m.name, c.name, c.type FROM sqlite_schema m, pragma_table_info(m.name) c WHERE m.type='table'`)
	storeOK(t, err)
	defer func() { storeOK(t, rows.Close()) }()
	for rows.Next() {
		var table, column, kind string
		storeOK(t, rows.Scan(&table, &column, &kind))
		switch column {
		case "question", "answer", "title", "reason", "summary", "raw", "text", "record_json", "dollars":
			t.Errorf("unexpected content column %s.%s", table, column)
		}
		if strings.EqualFold(kind, "BLOB") {
			t.Errorf("unexpected BLOB %s.%s", table, column)
		}
	}
	storeOK(t, rows.Err())
}

func TestStoreFailedRebuildPreservesDataset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline", "baseline.sqlite")
	b := storeBuilder(t, path)
	original := LifecycleRow{RunID: "original", Stage: "archived"}
	storeOK(t, b.AddLifecycle("entry", original))
	storeOK(t, b.Commit())
	for name, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		info, err := os.Stat(name)
		storeOK(t, err)
		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %o, want %o", name, info.Mode().Perm(), want)
		}
	}
	before, err := os.ReadFile(path)
	storeOK(t, err)
	for _, test := range []string{"abort", "write-failure"} {
		t.Run(test, func(t *testing.T) {
			b := storeBuilder(t, path)
			replacement := LifecycleRow{RunID: "replacement", Stage: "archived"}
			storeOK(t, b.AddLifecycle("entry", replacement))
			if test == "abort" {
				storeOK(t, b.Abort())
			} else {
				// A duplicate primary key fails deterministically, even as root.
				if err := b.AddLifecycle("entry", replacement); err == nil {
					t.Fatal("duplicate lifecycle entry did not fail")
				}
				if err := b.Commit(); err == nil {
					t.Fatal("committed a failed builder")
				}
			}
			after, err := os.ReadFile(path)
			storeOK(t, err)
			if !bytes.Equal(before, after) {
				t.Fatal("rebuild changed the published dataset")
			}
			entries, err := os.ReadDir(filepath.Dir(path))
			storeOK(t, err)
			if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
				t.Fatalf("unpublished build left staging files: %v", entries)
			}
		})
	}
	b = storeBuilder(t, path)
	storeOK(t, b.AddLifecycle("entry", LifecycleRow{RunID: "replacement", Stage: "archived"}))
	storeOK(t, b.Commit())
	s := storeOpen(t, path)
	var run string
	storeOK(t, s.db.QueryRow(`SELECT run_id FROM lifecycle`).Scan(&run))
	if run != "replacement" {
		t.Errorf("published run = %q, want replacement", run)
	}
}

func TestStoreOpenIsReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sqlite")
	if s, err := Open(path); err == nil {
		_ = s.Close()
		t.Fatal("opened a missing dataset")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("open changed the missing dataset path: %v", err)
	}
	b := storeBuilder(t, path)
	storeOK(t, b.Commit())
	s := storeOpen(t, path)
	if _, err := s.db.Exec(`DELETE FROM meta`); err == nil {
		t.Fatal("opened dataset accepted a write")
	}
}

func TestStoreSummaryPresenceValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dataset")
	b := storeBuilder(t, path)
	at := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	const secret = "private step sentinel"
	storeOK(t, b.AddRunSummary("archive", RunSummaryRow{Seq: 1, TS: at, Run: "run", Lane: "unknown", KeyShape: "bare", Steps: []StepSeconds{{Key: secret, Seconds: 1}}}))
	storeOK(t, b.Commit())
	s := storeOpen(t, path)
	rows, err := s.RunSummaries(time.Time{}, time.Time{})
	storeOK(t, err)
	if len(rows) != 1 || rows[0].StepDurationsAbsent || len(rows[0].Steps) != 0 {
		t.Fatalf("filtered summary: %+v", rows)
	}
	storeCount(t, s, 1, `SELECT count(*) FROM run_summary_steps WHERE key IS NULL`)
	storeCount(t, s, 1, `SELECT count(*) FROM gaps WHERE path='dataset.run_summary_steps.key.rejected'`)
	storeOK(t, s.Close())
	before, err := os.ReadFile(path)
	storeOK(t, err)
	if bytes.Contains(before, []byte(secret)) {
		t.Fatal("rejected key present in database")
	}
	for _, tc := range []struct {
		name, shape string
		steps       []StepSeconds
	}{{"steps-only", "", []StepSeconds{{Key: "end", Seconds: 1}}}, {"shape-only", "bare", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			b := storeBuilder(t, path)
			err := b.AddRunSummary("archive", RunSummaryRow{Seq: 2, TS: at, Run: "run", Lane: "unknown", StepDurationsAbsent: true, KeyShape: tc.shape, Steps: tc.steps})
			if err == nil || err.Error() != "baseline: absent step_durations cannot have a key shape or steps" {
				t.Fatalf("unexpected error: %v", err)
			}
			if err := b.Commit(); err == nil {
				t.Fatal("failed builder committed")
			}
			after, err := os.ReadFile(path)
			storeOK(t, err)
			if !bytes.Equal(before, after) {
				t.Fatal("failed builder replaced dataset")
			}
		})
	}
}

func TestStoreV1RequiresArchiveRebuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dataset")
	db, err := sql.Open("sqlite", path)
	storeOK(t, err)
	_, err = db.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT); INSERT INTO meta VALUES ('schema_version', '1')`)
	storeOK(t, err)
	storeOK(t, db.Close())
	before, err := os.ReadFile(path)
	storeOK(t, err)
	_, err = Open(path)
	if err == nil || err.Error() != "baseline: unsupported dataset schema version 1 (want 2)" {
		t.Fatalf("Open v1: %v", err)
	}
	after, err := os.ReadFile(path)
	storeOK(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("Open modified v1")
	}
	_, err = Build(copyArchiveFixtures(t), path, BuildOptions{NoWrite: true})
	storeOK(t, err)
	s := storeOpen(t, path)
	rows, err := s.RunSummaries(time.Time{}, time.Time{})
	storeOK(t, err)
	if len(rows) != 3 {
		t.Fatalf("rebuilt summaries: %d", len(rows))
	}
}
