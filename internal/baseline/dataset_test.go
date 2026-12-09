package baseline

import (
	"bytes"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/runrecord"
)

func TestBuildSkipsMissingJournalAndDoesNotWriteOnDryRun(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "missing"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "dataset.sqlite")
	report, err := Build(root, path, BuildOptions{NoWrite: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Dirs != 1 || report.RecordsDerived != 0 || len(report.Skipped) == 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if _, err := os.Stat(filepath.Join(root, "missing", "record.json")); !os.IsNotExist(err) {
		t.Fatalf("record written: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	storeOK(t, err)
	t.Cleanup(func() { storeOK(t, db.Close()) })
	var cutoff string
	storeOK(t, db.QueryRow(`SELECT value FROM meta WHERE key='built_at'`).Scan(&cutoff))
	if cutoff != "1970-01-01T00:00:00.000000000Z" {
		t.Fatal("empty archive cutoff is not epoch")
	}
}

func TestBuildRejectsUntrustedGapText(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "run-1")
	storeOK(t, os.Mkdir(dir, 0700))
	storeOK(t, os.WriteFile(filepath.Join(dir, "journal.jsonl"), nil, 0600))
	record := []byte(`{"schema_version":1,"gaps":["SENTINEL-FREE-TEXT-1","counts.questions"]}`)
	storeOK(t, os.WriteFile(filepath.Join(dir, "record.json"), record, 0600))
	path := filepath.Join(t.TempDir(), "db.sqlite")
	report, err := Build(root, path, BuildOptions{})
	storeOK(t, err)
	if report.GapsByField["counts.questions"] != 1 || report.GapsByField["SENTINEL-FREE-TEXT-1"] != 0 {
		t.Fatal("untrusted gap escaped into report")
	}
	body, err := os.ReadFile(path)
	storeOK(t, err)
	if bytes.Contains(body, []byte("SENTINEL-FREE-TEXT-1")) {
		t.Fatal("untrusted gap escaped into database")
	}
}

// Historical legacy/backfill inputs are sanitized archive snapshots; post,
// deploy and research were emitted by the isolated scheduler finalization rig.
// Malformed and missing-journal cases deliberately inject those faults.
func copyArchiveFixtures(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	err := filepath.WalkDir("testdata/archive", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("testdata/archive", path)
		if err != nil {
			return err
		}
		dst := filepath.Join(root, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0700)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, body, 0600)
	})
	storeOK(t, err)
	return root
}

func TestBuildArchiveFixtures(t *testing.T) {
	root := copyArchiveFixtures(t)
	dbpath := filepath.Join(t.TempDir(), "dataset.sqlite")
	dry, err := Build(root, dbpath, BuildOptions{NoWrite: true})
	storeOK(t, err)
	if dry.Dirs != 7 || dry.RecordsRead != 3 || dry.RecordsDerived != 3 || dry.RunSummaries != 3 || dry.Lifecycles != 5 || dry.Skipped["journal"] != 1 || dry.Skipped["lifecycle"] != 1 {
		t.Fatalf("unexpected counts: %+v", dry)
	}
	assertDryRunDidNotWrite(t, root)
	first, err := Build(root, dbpath, BuildOptions{})
	storeOK(t, err)
	if first.RecordsDerived != 3 {
		t.Fatalf("derived %d", first.RecordsDerived)
	}
	records := map[string][]byte{}
	for _, name := range []string{"legacy", "backfill", "malformed", "post", "deploy", "research"} {
		records[name], err = os.ReadFile(filepath.Join(root, name, "record.json"))
		storeOK(t, err)
	}
	before := datasetSnapshot(t, dbpath)
	again, err := Build(root, dbpath, BuildOptions{})
	storeOK(t, err)
	if again.RecordsDerived != 0 || again.RecordsRead != 6 {
		t.Fatalf("second build counts %+v", again)
	}
	for name, original := range records {
		now, err := os.ReadFile(filepath.Join(root, name, "record.json"))
		storeOK(t, err)
		if !bytes.Equal(original, now) {
			t.Errorf("record changed for %s", name)
		}
	}
	if err := os.Remove(dbpath); err != nil {
		t.Fatal(err)
	}
	_, err = Build(root, dbpath, BuildOptions{})
	storeOK(t, err)
	if after := datasetSnapshot(t, dbpath); !reflect.DeepEqual(before, after) {
		t.Fatal("rebuild changed dataset rows")
	}
	assertFixtureRows(t, root, dbpath)
}

func assertFixtureRows(t *testing.T, root, dbpath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbpath)
	storeOK(t, err)
	t.Cleanup(func() { storeOK(t, db.Close()) })
	var n int
	for _, c := range []struct {
		query string
		want  int
	}{
		{`SELECT count(*) FROM run_summaries WHERE key_shape='bare'`, 2},
		{`SELECT count(*) FROM run_summaries WHERE key_shape='qualified'`, 1},
		{`SELECT count(*) FROM run_summary_steps WHERE archive_dir='post' AND key='build.implement'`, 1},
		{`SELECT count(*) FROM workflows WHERE archive_dir='post' AND workflow='review-panel'`, 2},
		{`SELECT count(DISTINCT molecule) FROM steps WHERE archive_dir='post' AND workflow='review-panel'`, 2},
		{`SELECT count(*) FROM review_findings WHERE archive_dir='post' AND source='build' AND severity='nit' AND count=1`, 1},
	} {
		storeOK(t, db.QueryRow(c.query).Scan(&n))
		if n != c.want {
			t.Errorf("%s: got %d want %d", c.query, n, c.want)
		}
	}
	assertSummaryKeys(t, root, db)
	assertNestedIdentities(t, root, db)
	assertNoSentinel(t, db, dbpath)
}

func assertSummaryKeys(t *testing.T, root string, db *sql.DB) {
	t.Helper()
	for _, name := range []string{"legacy", "post"} {
		events, err := journal.Read(filepath.Join(root, name, "journal.jsonl"))
		storeOK(t, err)
		var expected []string
		for _, e := range events {
			if e.Event == "run.summary" {
				for key := range e.Data["step_durations"].(map[string]any) {
					expected = append(expected, key)
				}
			}
		}
		sort.Strings(expected)
		rows, err := db.Query(`SELECT key FROM run_summary_steps WHERE archive_dir=? ORDER BY key`, name)
		storeOK(t, err)
		var actual []string
		for rows.Next() {
			var key string
			storeOK(t, rows.Scan(&key))
			actual = append(actual, key)
		}
		storeOK(t, rows.Err())
		storeOK(t, rows.Close())
		if !reflect.DeepEqual(expected, actual) {
			t.Errorf("summary keys changed for %s", name)
		}
	}
}

func assertDryRunDidNotWrite(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{"legacy", "backfill", "malformed"} {
		if _, err := os.Stat(filepath.Join(root, name, "record.json")); !os.IsNotExist(err) {
			t.Fatalf("dry run wrote %s", name)
		}
	}
}

func assertNestedIdentities(t *testing.T, root string, db *sql.DB) {
	t.Helper()
	events, err := journal.Read(filepath.Join(root, "post", "journal.jsonl"))
	storeOK(t, err)
	for _, c := range []struct{ molecule, parent, step string }{{"R1", "s1", "r1"}, {"R2", "s2", "r2"}} {
		detail := fmt.Sprintf("mol=%s parent=%s step=%s", c.molecule, c.parent, c.step)
		found := false
		for _, event := range events {
			if event.Data["detail"] == detail {
				found = true
			}
		}
		if !found {
			t.Errorf("journal lacks nested identity %s", detail)
		}
		var n int
		err := db.QueryRow(`SELECT count(*) FROM workflows w JOIN steps child ON child.archive_dir=w.archive_dir AND child.molecule=w.molecule JOIN steps parent ON parent.archive_dir=w.archive_dir AND parent.molecule=w.parent_molecule AND parent.step=w.parent_step WHERE w.archive_dir='post' AND w.molecule=? AND w.parent_step=? AND child.step=?`, c.molecule, c.parent, c.step).Scan(&n)
		storeOK(t, err)
		if n != 1 {
			t.Errorf("nested identity %s/%s/%s: %d", c.molecule, c.parent, c.step, n)
		}
	}
}

func TestBuildUsesCompetingRecord(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "run")
	storeOK(t, os.Mkdir(dir, 0700))
	storeOK(t, os.WriteFile(filepath.Join(dir, "journal.jsonl"), nil, 0600))
	path := filepath.Join(t.TempDir(), "db")
	winner := []byte(`{"schema_version":1,"run":"winner","gaps":["counts.questions"],"started_at":"2026-02-01T00:00:00Z"}`)
	report, err := build(root, path, BuildOptions{}, func(dir string, _ runrecord.Record) (bool, error) {
		return false, os.WriteFile(filepath.Join(dir, "record.json"), winner, 0600)
	})
	storeOK(t, err)
	if report.RecordsRead != 1 || report.RecordsDerived != 0 || report.GapsByField["counts.questions"] != 1 {
		t.Fatalf("wrong winner counts: %+v", report)
	}
	before := datasetSnapshot(t, path)
	_, err = Build(root, path, BuildOptions{})
	storeOK(t, err)
	if !reflect.DeepEqual(before, datasetSnapshot(t, path)) {
		t.Fatal("competing record changed rows on rebuild")
	}
}

func datasetSnapshot(t *testing.T, path string) map[string][]string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	storeOK(t, err)
	t.Cleanup(func() { storeOK(t, db.Close()) })
	tables, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	storeOK(t, err)
	var names []string
	for tables.Next() {
		var name string
		storeOK(t, tables.Scan(&name))
		names = append(names, name)
	}
	storeOK(t, tables.Close())
	result := map[string][]string{}
	for _, name := range names {
		rows, err := db.Query(`SELECT * FROM "` + name + `"`)
		storeOK(t, err)
		cols, err := rows.Columns()
		storeOK(t, err)
		for rows.Next() {
			v := make([]any, len(cols))
			p := make([]any, len(cols))
			for i := range v {
				p[i] = &v[i]
			}
			storeOK(t, rows.Scan(p...))

			result[name] = append(result[name], fmt.Sprint(v))
		}
		storeOK(t, rows.Err())
		storeOK(t, rows.Close())
		sort.Strings(result[name])
	}
	return result
}

func assertNoSentinel(t *testing.T, db *sql.DB, path string) {
	t.Helper()
	tables, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	storeOK(t, err)
	var names []string
	for tables.Next() {
		var n string
		storeOK(t, tables.Scan(&n))
		names = append(names, n)
	}
	storeOK(t, tables.Close())
	for _, name := range names {
		rows, err := db.Query(`SELECT * FROM "` + name + `"`)
		storeOK(t, err)
		cols, err := rows.Columns()
		storeOK(t, err)
		for rows.Next() {
			v := make([]any, len(cols))
			p := make([]any, len(cols))
			for i := range v {
				p[i] = &v[i]
			}
			storeOK(t, rows.Scan(p...))
			for _, x := range v {
				if s, ok := x.(string); ok && strings.Contains(s, "SENTINEL-FREE-TEXT") {
					t.Errorf("free text reached table %s", name)
				}
			}
		}
		storeOK(t, rows.Err())
		storeOK(t, rows.Close())
	}
	body, err := os.ReadFile(path)
	storeOK(t, err)
	if bytes.Contains(body, []byte("SENTINEL-FREE-TEXT")) {
		t.Error("free text reached database bytes")
	}
}

func TestBuildSkipsInvalidSummaries(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "run")
	storeOK(t, os.Mkdir(dir, 0700))
	journal := `{"actor":"scheduler","data":{"run":"run","lane":"single","wall_clock_seconds":4,"step_durations":{"step":1,"build.other":2}},"event":"run.summary","run":"run","seq":1,"ts":"2026-01-01T00:00:00Z"}
{"actor":"scheduler","data":{"run":"run","lane":"single","wall_clock_seconds":4,"step_durations":{"step":"bad"}},"event":"run.summary","run":"run","seq":2,"ts":"2026-01-01T00:00:00Z"}
{"actor":"scheduler","data":{"run":"run","lane":"single","wall_clock_seconds":4,"step_durations":{"build.end":2}},"event":"run.summary","run":"run","seq":3,"ts":"2026-01-01T00:00:00Z"}
{"actor":"scheduler","data":{"run":"run","lane":"single","wall_clock_seconds":4,"step_durations":null},"event":"run.summary","run":"run","seq":4,"ts":"2026-01-01T00:00:00Z"}
{"actor":"scheduler","data":{"run":"run","lane":"single","wall_clock_seconds":4,"step_durations":[]},"event":"run.summary","run":"run","seq":5,"ts":"2026-01-01T00:00:00Z"}
`
	storeOK(t, os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(journal), 0600))
	report, err := Build(root, filepath.Join(t.TempDir(), "db"), BuildOptions{NoWrite: true})
	storeOK(t, err)
	if report.Skipped["run_summary"] != 4 || report.RunSummaries != 1 {
		t.Fatalf("invalid summary counts: %+v", report)
	}
}

func TestBuildIgnoresNonDirectoriesAndRefusesBadRecords(t *testing.T) {
	root := t.TempDir()
	storeOK(t, os.Mkdir(filepath.Join(root, "bad"), 0700))
	storeOK(t, os.WriteFile(filepath.Join(root, "bad", "journal.jsonl"), nil, 0600))
	storeOK(t, os.WriteFile(filepath.Join(root, "bad", "record.json"), []byte(`{"schema_version":2}`), 0600))
	storeOK(t, os.Mkdir(filepath.Join(root, ".hidden"), 0700))
	storeOK(t, os.WriteFile(filepath.Join(root, "file"), nil, 0600))
	storeOK(t, os.Symlink(filepath.Join(root, "bad"), filepath.Join(root, "link")))
	report, err := Build(root, filepath.Join(t.TempDir(), "db"), BuildOptions{})
	storeOK(t, err)
	if report.Dirs != 1 || report.Skipped["record_decode"] != 1 || report.RecordsRead != 0 {
		t.Fatalf("bad record counts: %+v", report)
	}
}

func TestBuildFatalErrorPreservesPreviousDataset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dataset")
	old := []byte("previous dataset")
	storeOK(t, os.WriteFile(path, old, 0600))
	_, err := Build(filepath.Join(t.TempDir(), "absent"), path, BuildOptions{})
	if err == nil {
		t.Fatal("missing archive root succeeded")
	}
	got, err := os.ReadFile(path)
	storeOK(t, err)
	if !bytes.Equal(got, old) {
		t.Fatal("previous dataset changed")
	}
}

func TestBuildSkipsRecordWithDuplicateRows(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "duplicate")
	storeOK(t, os.Mkdir(dir, 0700))
	storeOK(t, os.WriteFile(filepath.Join(dir, "journal.jsonl"), nil, 0600))
	rec := []byte(`{"schema_version":1,"workflows":[{"molecule":"same"},{"molecule":"same"}]}`)
	storeOK(t, os.WriteFile(filepath.Join(dir, "record.json"), rec, 0600))
	report, err := Build(root, filepath.Join(t.TempDir(), "db"), BuildOptions{})
	storeOK(t, err)
	if report.Skipped["record_rows"] != 1 || report.RecordsRead != 0 {
		t.Fatalf("duplicate record not skipped: %+v", report)
	}
}

// Archive builds use the source cutoff, not the wall clock, for reproducibility.
func TestBuildUsesLatestSourceTimestamp(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "run")
	storeOK(t, os.Mkdir(dir, 0700))
	journal := `{"actor":"scheduler","data":{},"event":"run.claimed","run":"run","seq":1,"ts":"2026-01-01T00:00:02Z"}` + "\n"
	storeOK(t, os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(journal), 0600))
	storeOK(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(`{"run_id":"run","stage":"archived","last_event_ts":"2026-01-01T00:00:05Z"}`), 0600))
	path := filepath.Join(t.TempDir(), "dataset")
	_, err := Build(root, path, BuildOptions{NoWrite: true})
	storeOK(t, err)
	db, err := sql.Open("sqlite", path)
	storeOK(t, err)
	t.Cleanup(func() { storeOK(t, db.Close()) })
	var built string
	storeOK(t, db.QueryRow(`SELECT value FROM meta WHERE key='built_at'`).Scan(&built))
	if built != "2026-01-01T00:00:05.000000000Z" {
		t.Fatalf("incorrect source cutoff: %s", built)
	}
}

func TestBuildRunSummaryDurationPresence(t *testing.T) {
	root := copyArchiveFixtures(t)
	f, err := os.OpenFile(filepath.Join(root, "post", "journal.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	storeOK(t, err)
	_, err = f.WriteString(`
{"actor":"scheduler","event":"run.summary","run":"missing-steps","seq":9999,"ts":"2026-12-03T00:00:00Z","data":{"run":"missing-steps","lane":"unknown","wall_clock_seconds":100}}
{"actor":"scheduler","event":"run.summary","run":"empty-steps","seq":10000,"ts":"2026-12-03T00:00:00Z","data":{"run":"empty-steps","lane":"unknown","wall_clock_seconds":100,"step_durations":{}}}
`)
	storeOK(t, err)
	storeOK(t, f.Close())
	path := filepath.Join(t.TempDir(), "dataset.sqlite")
	report, err := Build(root, path, BuildOptions{NoWrite: true})
	storeOK(t, err)
	if report.RunSummaries != 5 || report.Skipped["run_summary"] != 0 || report.GapsByField["dataset.run_summaries.key_shape.rejected"] != 0 {
		t.Fatalf("unexpected build report: %+v", report)
	}
	store, err := Open(path)
	storeOK(t, err)
	t.Cleanup(func() { storeOK(t, store.Close()) })
	rows, err := store.RunSummaries(time.Time{}, time.Time{})
	storeOK(t, err)
	for _, tc := range []struct {
		run, shape string
		seq        int64
		absent     bool
	}{{"missing-steps", "", 9999, true}, {"empty-steps", "bare", 10000, false}} {
		count := 0
		for _, row := range rows {
			if row.Run == tc.run {
				count++
				if row.Seq != tc.seq || !row.TS.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)) || row.Lane != "unknown" || row.WallClockSeconds != 100 || row.KeyShape != tc.shape || row.StepDurationsAbsent != tc.absent || row.Steps != nil {
					t.Errorf("unexpected row: %+v", row)
				}
			}
		}
		if count != 1 {
			t.Errorf("run.summary %s dropped or duplicated: got %d", tc.run, count)
		}
	}
}
