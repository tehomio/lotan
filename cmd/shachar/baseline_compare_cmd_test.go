package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/baseline"
	"github.com/tehomio/lotan/internal/runrecord"
)

var compareArgs = []string{"--a", "origin=scheduler", "--b", "origin=manual", "--since", "2026-01-01", "--until", "2026-02-01T00:00:00Z"}

func TestBaselineCompareErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"required", nil, "the following arguments are required: --a, --b, --since, --until"},
		{"selector", []string{"--a", "bad=x", "--b", "all", "--since", "2026-01-01", "--until", "2026-02-01"}, "unknown selector"},
		{"time", []string{"--a", "all", "--b", "all", "--since", "bad", "--until", "2026-02-01"}, "invalid --since"},
		{"order", []string{"--a", "all", "--b", "all", "--since", "2026-02-01", "--until", "2026-01-01"}, "must precede"},
		{"margin zero", append(append([]string{}, compareArgs...), "--margin", "0"), "--margin"},
		{"margin nan", append(append([]string{}, compareArgs...), "--margin", "NaN"), "--margin"},
		{"margin 100", append(append([]string{}, compareArgs...), "--margin", "100"), "--margin"},
		{"extra", append(append([]string{}, compareArgs...), "extra"), "unrecognized arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, err bytes.Buffer
			code := runBaselineCompare(tc.args, options{}, &out, &err)
			if code != exitUsage || !strings.Contains(err.String(), tc.want) || out.Len() != 0 {
				t.Fatalf("code=%d out=%q err=%q", code, out.String(), err.String())
			}
		})
	}
}

func TestBaselineCompareMissingDataset(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)
	state := filepath.Join(t.TempDir(), "absent")
	var out, err bytes.Buffer
	code := runBaselineCompare(compareArgs, options{repo: repo, stateDir: state}, &out, &err)
	if code != 1 || out.Len() != 0 || !strings.Contains(err.String(), "run shachar baseline first") || strings.Count(err.String(), "\n") != 1 {
		t.Fatalf("code=%d out=%q err=%q", code, out.String(), err.String())
	}
	if _, e := os.Stat(state); !os.IsNotExist(e) {
		t.Fatalf("state created: %v", e)
	}
}

func compareOutputFixture(t *testing.T) (options, string, []byte, string) {
	t.Helper()
	isolateEnvironment(t)
	opts := options{repo: writeTempRepo(t, minimalSchedulerTOML), stateDir: t.TempDir()}
	path, err := baselineDatasetPath(opts)
	if err != nil {
		t.Fatal(err)
	}
	builder, err := baseline.NewBuilder(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = builder.Abort() }()
	ended := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	r := runrecord.Record{SchemaVersion: runrecord.SchemaVersion, Run: "run-1", Origin: runrecord.OriginScheduler, Controlled: false, Workflow: runrecord.WorkflowBuild, Lane: runrecord.LaneDirect, Outcome: runrecord.OutcomeCompleted, StartedAt: ended.Add(-time.Minute), EndedAt: ended, WallSeconds: 60}
	if err := builder.AddRecord("archive-1", r); err != nil {
		t.Fatal(err)
	}
	if err := builder.Commit(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	prices, err := baseline.LoadPrices()
	if err != nil {
		t.Fatal(err)
	}
	return opts, path, before, prices.Version
}

func TestBaselineCompareOutput(t *testing.T) {
	opts, path, before, version := compareOutputFixture(t)
	for _, tc := range []struct {
		name  string
		args  []string
		check func(*testing.T, []byte, string)
	}{
		{"text", nil, checkCompareText},
		{"json", []string{"--json"}, checkCompareJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append([]string{}, compareArgs...), tc.args...)
			var out, stderr bytes.Buffer
			if code := runBaselineCompare(args, opts, &out, &stderr); code != 0 {
				t.Fatalf("code=%d stderr=%s", code, stderr.String())
			}
			tc.check(t, out.Bytes(), version)
		})
	}

	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("dataset changed: %v", err)
	}
}

func checkCompareJSON(t *testing.T, output []byte, version string) {
	t.Helper()
	var report baseline.CompareReport
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(err)
	}
	if report.Label != "observational (confounded)" || report.PriceTableVersion != version || len(report.Cells) != 1 {
		t.Fatalf("report=%+v", report)
	}
	cell := report.Cells[0]
	if cell.A.N != 1 || cell.A.CompleteCostCoverage == nil || len(cell.Quality) == 0 {
		t.Fatalf("report=%+v", report)
	}
	if cell.Quality[0].Verdict != "insufficient" || cell.Quality[0].A.Eligible != 1 {
		t.Fatalf("report=%+v", report)
	}
}

func checkCompareText(t *testing.T, output []byte, version string) {
	t.Helper()
	for _, want := range []string{"observational (confounded)", "Price table version: " + version, "A N=1", "complete-cost coverage=", "unpriced=", "0 events / 1 eligible", "insufficient", "median", "p90"} {
		if !strings.Contains(string(output), want) {
			t.Errorf("missing %q in %s", want, output)
		}
	}
}
