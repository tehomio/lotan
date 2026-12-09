package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/baseline"
	"github.com/tehomio/lotan/internal/runrecord"
)

func TestBaselineBuildFoldReport(t *testing.T) {
	isolateEnvironment(t)
	opts := options{repo: writeTempRepo(t, minimalSchedulerTOML), stateDir: t.TempDir()}
	archive := filepath.Join(opts.stateDir, "archive")
	if err := os.CopyFS(archive, os.DirFS("../../internal/baseline/testdata/archive")); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		c := runBaselineSubcommand(args, opts, &out, &stderr)
		return c, out.String(), stderr.String()
	}
	path := filepath.Join(opts.stateDir, "baseline", "baseline.sqlite")
	missingRecord := filepath.Join(archive, "backfill", "record.json")
	existingRecord := filepath.Join(archive, "post", "record.json")
	originalRecord, err := os.ReadFile(existingRecord)
	if err != nil {
		t.Fatal(err)
	}
	var first []byte
	for _, args := range [][]string{{"--no-write", "--json"}, {"build", "--no-write", "--json"}} {
		code, out, stderr := run(args...)
		if code != 0 || !json.Valid([]byte(out)) {
			t.Fatalf("build: %d %s %s", code, out, stderr)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if first != nil && !bytes.Equal(first, data) {
			t.Fatal("rebuild changed dataset")
		}
		first = data
	}
	if _, err := os.Stat(missingRecord); !os.IsNotExist(err) {
		t.Fatalf("no-write materialized record: %v", err)
	}
	code, out, stderr := run("build")
	if code != 0 {
		t.Fatalf("default build: %d %s %s", code, out, stderr)
	}
	backfilled, err := os.ReadFile(missingRecord)
	if err != nil {
		t.Fatalf("default build did not backfill: %v", err)
	}
	var backfillRecord runrecord.Record
	if err := json.Unmarshal(backfilled, &backfillRecord); err != nil || !backfillRecord.Derived {
		t.Fatalf("backfilled record is not derived: %v", err)
	}
	currentRecord, err := os.ReadFile(existingRecord)
	if err != nil || !bytes.Equal(originalRecord, currentRecord) {
		t.Fatalf("default build changed existing record: %v", err)
	}
	first, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	code, out, stderr = run("build")
	if code != 0 {
		t.Fatalf("repeat build: %d %s %s", code, out, stderr)
	}
	rebuilt, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(first, rebuilt) {
		t.Fatalf("repeat build changed dataset: %v", err)
	}
	backfilledAgain, err := os.ReadFile(missingRecord)
	if err != nil || !bytes.Equal(backfilled, backfilledAgain) {
		t.Fatalf("repeat build changed backfill: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("dataset mode: %v %v", info, err)
	}
	// The three fixture journals contain two bare summaries and one qualified
	// summary; the qualified single-lane run has a wall time of 550 seconds.
	code, out, stderr = run("report", "--since", "2000-01-01", "--until", "2100-01-01")
	if code != 0 || !strings.Contains(out, "Summaries: count=3 unknown_lanes=0 bare=2 qualified=1") || !strings.Contains(out, `lane="single" count=2 wall p50=550.0000`) {
		t.Fatalf("text report: %d %s %s", code, out, stderr)
	}
	code, out, stderr = run("report", "--since", "2000-01-01", "--until", "2100-01-01", "--json")
	var report baseline.ArchiveReportResult
	if err := json.Unmarshal([]byte(out), &report); code != 0 || err != nil || report.Summaries.Count != 3 || report.Summaries.Bare != 2 || report.Summaries.Qualified != 1 {
		t.Fatalf("JSON report: %d %s %s: %v", code, out, stderr, err)
	}
	if len(report.Summaries.Groups) != 2 || report.Summaries.Groups[1].Lane != "single" || report.Summaries.Groups[1].Count != 2 || report.Summaries.Groups[1].P50 == nil || *report.Summaries.Groups[1].P50 != 550 {
		t.Fatalf("JSON report single-lane fixture: %+v", report.Summaries.Groups)
	}
	afterReport, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(first, afterReport) {
		t.Fatalf("report changed dataset: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	code, out, stderr = run("fold", "--manual-journal", "../../internal/baseline/testdata/manual/accepted/research-bare.jsonl")
	if code != 0 || strings.TrimSpace(out) == "" || stderr != "" {
		t.Fatalf("fold: %d %q %q", code, out, stderr)
	}
	recordBytes, err := os.ReadFile(filepath.Join(strings.TrimSpace(out), "record.json"))
	if err != nil {
		t.Fatalf("fold record: %v", err)
	}
	var record runrecord.Record
	if err := json.Unmarshal(recordBytes, &record); err != nil || record.Origin != runrecord.OriginManual || !slices.Contains(record.Gaps, runrecord.GapQualityReviewFindings) {
		t.Fatalf("manual research record missing gap: %v", err)
	}
	before, err := os.ReadDir(archive)
	if err != nil {
		t.Fatal(err)
	}
	code, out, stderr = run("fold", "--manual-journal", "../../internal/baseline/testdata/manual/rejected/unknown-data-key.jsonl")
	if code != 1 || out != "" || strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, "\n") || !strings.Contains(stderr, "allowlist") || strings.Contains(stderr, "SENTINEL_QUESTION_TEXT") {
		t.Fatalf("reject: %d %q %q", code, out, stderr)
	}
	after, err := os.ReadDir(archive)
	if err != nil {
		t.Fatal(err)
	}
	names := func(entries []os.DirEntry) []string {
		result := make([]string, len(entries))
		for i, entry := range entries {
			result[i] = entry.Name()
		}
		return result
	}
	if !slices.Equal(names(before), names(after)) {
		t.Fatalf("reject changed archive entries: %v -> %v", names(before), names(after))
	}
}
func TestBaselineBuildFatalArchiveError(t *testing.T) {
	isolateEnvironment(t)
	opts := options{repo: writeTempRepo(t, minimalSchedulerTOML), stateDir: t.TempDir()}
	archive := filepath.Join(opts.stateDir, "archive")
	if err := os.WriteFile(archive, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := runBaselineSubcommand([]string{"build", "--json"}, opts, &out, &stderr)
	if code != 1 || out.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("fatal build: exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
	}
}

func TestBaselineBuildSetupErrorsAndUsage(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)
	for _, tc := range []struct {
		name string
		opts options
		args []string
		want int
	}{
		{"missing config", options{repo: repo, config: filepath.Join(t.TempDir(), "missing")}, []string{"build", "--json"}, 1},
		{"invalid state path", options{repo: repo, stateDir: "~invalid-user/path"}, []string{"build"}, 1},
		{"invalid argument", options{repo: repo}, []string{"build", "--invalid"}, exitUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := runBaselineSubcommand(tc.args, tc.opts, &out, &stderr)
			if code != tc.want || out.Len() != 0 || stderr.Len() == 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
			}
		})
	}
}

func TestBaselineFoldOversizeAndIOErrors(t *testing.T) {
	isolateEnvironment(t)
	state := filepath.Join(t.TempDir(), "state")
	opts := options{repo: writeTempRepo(t, minimalSchedulerTOML), stateDir: state}
	journal := filepath.Join(t.TempDir(), "secret-input-path")
	f, err := os.Create(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate((8 << 20) + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, want string }{
		{journal, "shachar: manual journal file exceeds 8388608 bytes\n"},
		{journal + "-missing", "shachar: manual journal import failed\n"},
	} {
		var out, stderr bytes.Buffer
		code := runBaselineSubcommand([]string{"fold", "--manual-journal", tc.path}, opts, &out, &stderr)
		if code != 1 || out.Len() != 0 || stderr.String() != tc.want {
			t.Fatalf("exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
		}
		if _, err := os.Stat(state); !os.IsNotExist(err) {
			t.Fatalf("failed fold created state: %v", err)
		}
	}
}

func TestBaselineHelpAndUnknown(t *testing.T) {
	isolateEnvironment(t)
	state := filepath.Join(t.TempDir(), "absent")
	opts := options{repo: writeTempRepo(t, minimalSchedulerTOML), stateDir: state}
	for _, args := range [][]string{{"-h"}, {"build", "-h"}, {"fold", "-h"}, {"report", "-h"}, {"compare", "-h"}, {"unknown"}} {
		var out, stderr bytes.Buffer
		code := runBaselineSubcommand(args, opts, &out, &stderr)
		if args[0] == "unknown" {
			if code != exitUsage {
				t.Fatalf("unknown code %d", code)
			}
		} else if code != 0 || out.Len() == 0 {
			t.Fatalf("help %v: %d %s", args, code, stderr.String())
		}
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("help created state: %v", err)
	}
}
