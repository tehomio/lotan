package baseline

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/runrecord"
	"modernc.org/sqlite"
)

// BuildOptions controls archive backfill writes.
type BuildOptions struct{ NoWrite bool }

// BuildReport summarizes the archive walk without exposing archive content.
type BuildReport struct {
	Dirs, RecordsRead, RecordsDerived, RunSummaries, Lifecycles int
	Skipped                                                     map[string]int
	GapsByField                                                 map[string]int
}

// Build atomically rebuilds a dataset from archived runs.
func Build(archiveRoot, datasetPath string, opts BuildOptions) (_ BuildReport, err error) {
	return build(archiveRoot, datasetPath, opts, WriteRecordIfAbsent)
}

func build(archiveRoot, datasetPath string, opts BuildOptions, writeRecord func(string, runrecord.Record) (bool, error)) (_ BuildReport, err error) {
	r := BuildReport{Skipped: map[string]int{}, GapsByField: map[string]int{}}
	entries, err := os.ReadDir(archiveRoot)
	if err != nil {
		return r, err
	}
	phases, err := PhaseMap()
	if err != nil {
		return r, err
	}
	b, err := NewBuilder(datasetPath)
	if err != nil {
		return r, err
	}
	defer func() { err = errors.Join(err, b.Abort()) }()
	var cutoff time.Time
	include := func(ts time.Time) {
		if !ts.IsZero() && (cutoff.IsZero() || ts.After(cutoff)) {
			cutoff = ts
		}
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || !entry.IsDir() {
			continue
		}
		if err := buildArchiveDir(b, archiveRoot, entry.Name(), opts, phases, &r, include, writeRecord); err != nil {
			return r, err
		}
	}
	// Archive builds use the source cutoff in meta.built_at, so rebuilding
	// identical archives produces identical rows. Direct builders retain their
	// wall-clock build timestamp. An archive with no timestamps uses the epoch.
	if cutoff.IsZero() {
		cutoff = time.Unix(0, 0)
	}
	if _, err := b.tx.Exec(`UPDATE meta SET value = ? WHERE key = 'built_at'`, cutoff.UTC().Format(timestampLayout)); err != nil {
		return r, err
	}
	if err := b.Commit(); err != nil {
		return r, err
	}
	return r, nil
}

func buildArchiveDir(b *Builder, archiveRoot, name string, opts BuildOptions, phases runrecord.PhaseMap, r *BuildReport, include func(time.Time), writeRecord func(string, runrecord.Record) (bool, error)) error {
	r.Dirs++
	dir := filepath.Join(archiveRoot, name)
	journalPath := filepath.Join(dir, "journal.jsonl")
	info, err := os.Lstat(journalPath)
	if err != nil || !info.Mode().IsRegular() {
		r.Skipped["journal"]++
		return nil
	}
	ev, err := journal.Read(journalPath)
	if err != nil {
		r.Skipped["journal"]++
		return nil
	}
	for _, e := range ev {
		if ts, ok := events.ParseTS(e.TS); ok {
			include(ts)
		}
	}
	rec, derived, ok := loadArchiveRecord(dir, opts, phases, r, writeRecord)
	if !ok {
		return nil
	}
	skipped, err := addArchiveItem(b, func() error { return b.AddRecord(name, rec) })
	if err != nil {
		return err
	}
	if skipped {
		r.Skipped["record_rows"]++
		return nil
	}
	include(rec.StartedAt)
	include(rec.EndedAt)
	for _, w := range rec.Workflows {
		include(w.StartedAt)
		include(w.EndedAt)
	}
	if rec.PR.MergedAt != nil {
		include(*rec.PR.MergedAt)
	}
	if derived {
		r.RecordsDerived++
	} else {
		r.RecordsRead++
	}
	for _, gap := range rec.Gaps {
		if knownRecordGap(gap) {
			r.GapsByField[gap]++
		} else {
			r.GapsByField["rejected"]++
		}
	}
	for _, e := range ev {
		if e.Event != events.RunSummary {
			continue
		}
		row, ok := summaryRow(e)
		if !ok {
			r.Skipped["run_summary"]++
			continue
		}
		skipped, err := addArchiveItem(b, func() error { return b.AddRunSummary(name, row) })
		if err != nil {
			return err
		}
		if skipped {
			r.Skipped["run_summary"]++
			continue
		}
		r.RunSummaries++
	}
	body, err := readRegular(filepath.Join(dir, "summary.json"), maxArchiveInput)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			r.Skipped["lifecycle"]++
		}
		return nil
	}
	var snapshot struct {
		RunID       string    `json:"run_id"`
		Stage       string    `json:"stage"`
		LastEventTS time.Time `json:"last_event_ts"`
	}
	if err := json.Unmarshal(body, &snapshot); err != nil {
		r.Skipped["lifecycle"]++
		return nil
	}
	skipped, err = addArchiveItem(b, func() error {
		return b.AddLifecycle(name, LifecycleRow{RunID: snapshot.RunID, Stage: snapshot.Stage, LastEventTS: snapshot.LastEventTS})
	})
	if err != nil {
		return err
	}
	if skipped {
		r.Skipped["lifecycle"]++
		return nil
	}
	r.Lifecycles++
	include(snapshot.LastEventTS)
	return nil
}

func loadArchiveRecord(dir string, opts BuildOptions, phases runrecord.PhaseMap, r *BuildReport, writeRecord func(string, runrecord.Record) (bool, error)) (runrecord.Record, bool, bool) {
	body, err := readRegular(filepath.Join(dir, "record.json"), maxArchiveInput)
	var rec runrecord.Record
	derived := false
	if errors.Is(err, fs.ErrNotExist) {
		rec, err = FoldArchiveDir(dir, phases)
		if err != nil {
			r.Skipped["fold"]++
			return runrecord.Record{}, false, false
		}
		if !opts.NoWrite {
			var written bool
			if written, err = writeRecord(dir, rec); err != nil {
				r.Skipped["record_write"]++
				return runrecord.Record{}, false, false
			}
			if !written {
				body, err = readRegular(filepath.Join(dir, "record.json"), maxArchiveInput)
				if err != nil {
					r.Skipped["record_read"]++
					return runrecord.Record{}, false, false
				}
				rec, err = runrecord.Unmarshal(body)
				if err != nil {
					r.Skipped["record_decode"]++
					return runrecord.Record{}, false, false
				}
			}
			derived = written
		} else {
			derived = true
		}
	} else if err != nil {
		r.Skipped["record_read"]++
		return runrecord.Record{}, false, false
	} else {
		rec, err = runrecord.Unmarshal(body)
		if err != nil {
			r.Skipped["record_decode"]++
			return runrecord.Record{}, false, false
		}
	}
	return rec, derived, true
}

// Constraint violations are malformed archive items, not a failed dataset
// build. A savepoint prevents a rejected item from leaving partial rows.
func addArchiveItem(b *Builder, add func() error) (bool, error) {
	if _, err := b.tx.Exec("SAVEPOINT archive_item"); err != nil {
		return false, err
	}
	err := add()
	if err != nil {
		var sqliteErr *sqlite.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != 19 {
			return false, err
		}
		if _, rollbackErr := b.tx.Exec("ROLLBACK TO archive_item"); rollbackErr != nil {
			return false, rollbackErr
		}
		b.failed = nil
	}
	if _, releaseErr := b.tx.Exec("RELEASE archive_item"); releaseErr != nil {
		return false, releaseErr
	}
	return err != nil, nil
}

func summaryRow(e events.Event) (RunSummaryRow, bool) {
	run, runOK := e.Data["run"].(string)
	lane, laneOK := e.Data["lane"].(string)
	wall, wallOK := number(e.Data["wall_clock_seconds"])
	ts, tsOK := events.ParseTS(e.TS)
	if !runOK || !laneOK || !wallOK || !tsOK {
		return RunSummaryRow{}, false
	}
	row := RunSummaryRow{Seq: e.Seq, TS: ts, Run: run, Lane: lane, WallClockSeconds: wall}
	value, present := e.Data["step_durations"]
	if !present {
		row.StepDurationsAbsent = true
		return row, true
	}
	steps, stepsOK := value.(map[string]any)
	if !stepsOK {
		return RunSummaryRow{}, false
	}
	row.Steps, row.KeyShape, stepsOK = parseSummarySteps(steps)
	if !stepsOK {
		return RunSummaryRow{}, false
	}
	return row, true
}

func parseSummarySteps(steps map[string]any) ([]StepSeconds, string, bool) {
	bare, qualified := false, false
	var result []StepSeconds
	shape := "bare"
	for key, value := range steps {
		seconds, ok := number(value)
		if !ok {
			return nil, "", false
		}
		parts := strings.Split(key, ".")
		if len(parts) == 1 && parts[0] != "" {
			bare = true
		} else if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			qualified = true
		} else {
			return nil, "", false
		}
		result = append(result, StepSeconds{Key: key, Seconds: seconds})
	}
	if bare && qualified {
		return nil, "", false
	}
	if qualified {
		shape = "qualified"
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Key < result[j].Key })
	return result, shape, true
}

func number(v any) (float64, bool) {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case json.Number:
		var err error
		n, err = x.Float64()
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}
