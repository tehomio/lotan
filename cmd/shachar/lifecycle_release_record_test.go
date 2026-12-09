package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/worker"
)

// archiveRoutes are the lifecycle commands that archive a run; each finalizes
// the run's record before filing the run, as the scheduler's own archive does.
var archiveRoutes = []struct {
	name string
	run  func(opts options, out, errb *bytes.Buffer) int
}{
	{"shachar release", func(opts options, out, errb *bytes.Buffer) int {
		return runReleaseSubcommand([]string{"--keep-bead"}, opts, out, errb)
	}},
	{"shachar archive", func(opts options, out, errb *bytes.Buffer) int {
		return runArchiveSubcommand(nil, opts, out, errb)
	}},
}

// seedRecordRun journals a run that spawned with provenance, so its record
// has a fingerprint to carry.
func seedRecordRun(t *testing.T) (options, string, string) {
	t.Helper()
	opts, state := lifecycleOptions(t)
	const runID = "tevel-worker"
	t.Setenv(worker.EnvRun, runID)
	lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{
		"pane_id":                          "",
		events.RunSpawnedShacharVersionKey: "v-spawned-0.1",
		events.RunSpawnedAssetHashesKey:    map[string]any{".beads/formulas/x.toml": strings.Repeat("ab", 32)},
	})
	return opts, state, runID
}

func archivedRunDir(t *testing.T, state, runID string) string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(state, "archive", runID+"-*"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("archive dirs = %v, %v; want exactly one", dirs, err)
	}
	return dirs[0]
}

func TestExplicitArchiveRoutesFinalizeTheRunRecord(t *testing.T) {
	for _, route := range archiveRoutes {
		t.Run(route.name, func(t *testing.T) {
			opts, state, runID := seedRecordRun(t)
			var out, errb bytes.Buffer
			if got := route.run(opts, &out, &errb); got != exitOK {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), errb.String())
			}
			if errb.Len() != 0 {
				t.Errorf("stderr = %q, want nothing", errb.String())
			}
			dir := archivedRunDir(t, state, runID)
			body, err := os.ReadFile(filepath.Join(dir, "record.json"))
			if err != nil {
				t.Fatalf("archive holds no record.json: %v", err)
			}
			rec, err := runrecord.Unmarshal(body)
			if err != nil {
				t.Fatalf("record.json: %v", err)
			}
			if rec.Origin != runrecord.OriginScheduler || rec.Derived ||
				rec.Fingerprint.ShacharVersion == nil || *rec.Fingerprint.ShacharVersion != "v-spawned-0.1" {
				t.Errorf("record origin=%s derived=%v version=%v, want scheduler, false and the spawn-time version",
					rec.Origin, rec.Derived, rec.Fingerprint.ShacharVersion)
			}
			records, err := journal.Read(filepath.Join(dir, journal.JournalFilename))
			if err != nil {
				t.Fatalf("read archived journal: %v", err)
			}
			var headers []events.Event
			for _, r := range records {
				if r.Event == events.RunRecord {
					headers = append(headers, r)
				}
			}
			if len(headers) != 1 || headers[0].Data[events.RunRecordFileKey] != events.RunRecordFileName ||
				headers[0].Data[events.RunRecordFingerprintKey] != rec.Fingerprint.Composite12 {
				t.Errorf("archived journal run.record = %+v, want exactly one naming record.json and the record's fingerprint", headers)
			}
		})
	}
}

// A record that cannot be written is a warning line on stderr; the run is
// archived all the same and the existing file is untouched.
func TestExplicitArchiveRoutesWarnWhenTheRecordCannotBeWritten(t *testing.T) {
	for _, route := range archiveRoutes {
		t.Run(route.name, func(t *testing.T) {
			opts, state, runID := seedRecordRun(t)
			runDir := filepath.Join(state, "runs", runID)
			if err := os.WriteFile(filepath.Join(runDir, "record.json"), []byte("keep me"), 0o644); err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			if got := route.run(opts, &out, &errb); got != exitOK {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), errb.String())
			}
			if !strings.HasPrefix(errb.String(), "shachar: run record: ") || strings.Count(errb.String(), "\n") != 1 {
				t.Errorf("stderr = %q, want one shachar: run record: line", errb.String())
			}
			dir := archivedRunDir(t, state, runID)
			if got, _ := os.ReadFile(filepath.Join(dir, "record.json")); string(got) != "keep me" {
				t.Errorf("archived record.json = %q, want it unchanged", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "summary.json")); err != nil {
				t.Errorf("the run was not archived with its summary: %v", err)
			}
		})
	}
}
