// Archive report tests exercise the dataset inputs used by the report.
package baseline

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
)

func TestArchiveReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dataset.sqlite")
	b := storeBuilder(t, path)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	summaries := []RunSummaryRow{
		{Seq: 1, TS: at, Run: "a", Lane: "single", WallClockSeconds: 100, KeyShape: "bare", Steps: []StepSeconds{{Key: "end", Seconds: 30}}},
		{Seq: 2, TS: at, Run: "b", Lane: "multi", WallClockSeconds: 100, KeyShape: "qualified", Steps: []StepSeconds{{Key: "build.end", Seconds: 10}, {Key: "research.end", Seconds: 30}, {Key: "build.work", Seconds: 50}, {Key: "build.other.end", Seconds: 25}}},
	}
	for _, s := range summaries {
		storeOK(t, b.AddRunSummary(s.Run, s))
	}
	zero := 0.0
	for i, wall := range []float64{20, 80} {
		u := 1.0
		r := runrecord.Record{SchemaVersion: 1, Run: summaries[i].Run, Origin: "scheduler", Workflow: "build", Lane: "single", Outcome: "completed", EndedAt: at, WallSeconds: wall, Derived: i == 1, Time: runrecord.TimeClasses{HumanWait: &zero, CIMergeWait: &zero, SchedulerOverhead: &zero, AgentActive: &zero, Unattributed: &u}, Gaps: []string{"time.agent_active"}}
		storeOK(t, b.AddRecord(r.Run, r))
	}
	storeOK(t, b.Commit())
	s := storeOpen(t, path)
	r, err := ArchiveReport(s, at, at.Add(time.Second))
	storeOK(t, err)
	if r.Summaries.Count != 2 || r.Summaries.Bare != 1 || r.Summaries.Qualified != 1 || *r.Summaries.EndShare.P50 != .3 || *r.Summaries.EndShare.P75 != .4 || *r.Summaries.EndShare.P90 != .4 || *r.Summaries.EndShare.Mean != .35 {
		t.Fatalf("summaries: %+v", r.Summaries)
	}
	if r.Records.Count != 2 || r.Records.Derived != 1 || r.Records.Emitted != 1 || len(r.Records.TopGaps) != 3 || r.Records.TopGaps[0].Path != "dataset.runs.fingerprint_composite.rejected" || r.Records.TopGaps[0].Count != 2 || r.Records.TopGaps[2].Path != "time.agent_active" || !*r.Records.Unattributed.Total.Pass || !*r.Records.Unattributed.P90.Pass {
		t.Fatalf("records: %+v", r.Records)
	}
	var text bytes.Buffer
	storeOK(t, r.Text(&text))
	sections := strings.Split(text.String(), "Records:")
	if len(sections) != 2 || !strings.Contains(sections[0], "end share") || strings.Contains(sections[1], "end share") {
		t.Fatal(text.String())
	}
	data, err := json.Marshal(r)
	storeOK(t, err)
	var decoded map[string]any
	storeOK(t, json.Unmarshal(data, &decoded))
	if _, ok := decoded["summaries"].(map[string]any)["end_share"]; !ok {
		t.Fatal(string(data))
	}
	recordJSON, err := json.Marshal(decoded["records"])
	storeOK(t, err)
	if strings.Contains(string(recordJSON), "end_share") || strings.Contains(string(recordJSON), "end share") {
		t.Fatal(string(recordJSON))
	}
}

type reportFailWriter struct{}

func (reportFailWriter) Write([]byte) (int, error) { return 0, errors.New("writer failed") }

func TestArchiveReportWriterError(t *testing.T) {
	if err := (ArchiveReportResult{}).Text(reportFailWriter{}); err == nil || err.Error() != "writer failed" {
		t.Fatalf("writer error: %v", err)
	}
}

func TestArchiveReportFixtures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	_, err := Build(copyArchiveFixtures(t), path, BuildOptions{NoWrite: true})
	storeOK(t, err)
	s := storeOpen(t, path)
	r, err := ArchiveReport(s, time.Time{}, time.Time{})
	storeOK(t, err)
	if r.Summaries.Count != 3 || r.Summaries.Bare != 2 || r.Summaries.Qualified != 1 || r.Summaries.EndShare.Count != 3 || math.Abs(*r.Summaries.EndShare.P50-.8199837017598931) > 1e-10 || len(r.Summaries.Groups) != 2 || r.Summaries.Groups[1].Count != 2 || *r.Summaries.Groups[1].P50 != 550 {
		t.Fatalf("summaries: %+v", r.Summaries)
	}
	if r.Summaries.Groups[0].Lane != "multi" || r.Summaries.Groups[0].Count != 1 || *r.Summaries.Groups[0].P90 != 82981.646512226 || r.Summaries.Groups[1].Lane != "single" || *r.Summaries.Groups[1].P90 != 58023.08255504 || math.Abs(*r.Summaries.EndShare.P90-.8238131769489724) > 1e-10 {
		t.Fatalf("summary groups: %+v", r.Summaries)
	}
	if r.Records.Count != 6 || r.Records.Derived != 3 || r.Records.Emitted != 3 || r.Records.UnknownLanes != 2 {
		t.Fatalf("records: %+v", r.Records)
	}
}

func TestArchiveReportWindowsAndOmissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	b := storeBuilder(t, path)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	until := at.Add(time.Second)
	rows := []RunSummaryRow{
		{Seq: 1, TS: at, Run: "absent", Lane: "unknown", WallClockSeconds: 100, StepDurationsAbsent: true},
		{Seq: 2, TS: at, Run: "empty", Lane: "single", WallClockSeconds: 100, KeyShape: "bare"},
		{Seq: 3, TS: at, Run: "zero", Lane: "single", KeyShape: "bare", Steps: []StepSeconds{{Key: "end", Seconds: 10}}},
		{Seq: 4, TS: until, Run: "outside", Lane: "single", WallClockSeconds: 100, KeyShape: "bare", Steps: []StepSeconds{{Key: "end", Seconds: 100}}},
	}
	for _, row := range rows {
		storeOK(t, b.AddRunSummary(row.Run, row))
	}
	for _, row := range []runrecord.Record{
		{SchemaVersion: 1, Run: "record-only", Origin: "scheduler", Workflow: "research", Outcome: "completed", EndedAt: at, WallSeconds: 23},
		{SchemaVersion: 1, Run: "absent", Origin: "scheduler", Workflow: "build", Lane: "unknown", Outcome: "completed", EndedAt: until, WallSeconds: 999},
	} {
		storeOK(t, b.AddRecord(row.Run, row))
	}
	storeOK(t, b.Commit())
	s := storeOpen(t, path)
	r, err := ArchiveReport(s, at, until)
	storeOK(t, err)
	if r.Summaries.Count != 3 || r.Summaries.UnknownLanes != 1 || r.Summaries.Bare != 2 || r.Summaries.EndShare.Excluded != 2 || r.Summaries.EndShare.Count != 1 || *r.Summaries.EndShare.Mean != 0 {
		t.Fatalf("summaries: %+v", r.Summaries)
	}
	if r.Records.Count != 1 || r.Records.Groups[0].Workflow != "research" || r.Records.Groups[0].Lane != "" || r.Records.Unattributed.Excluded != 1 || r.Records.Unattributed.Total.Value != nil || r.Records.Unattributed.P90.Value != nil {
		t.Fatalf("records: %+v", r.Records)
	}
}

func TestArchiveReportThresholds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		a, b       float64
		total, p90 bool
	}{{"inclusive", 1, 1, true, true}, {"total only", .99, 1.02, false, true}, {"p90 only", 1.01, 0, true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			b := storeBuilder(t, path)
			at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			zero := 0.0
			for i, v := range []float64{tc.a, tc.b} {
				wall := []float64{20, 80}[i]
				r := runrecord.Record{SchemaVersion: 1, Run: []string{"a", "b"}[i], Origin: "scheduler", Workflow: "build", Lane: "single", Outcome: "completed", EndedAt: at, WallSeconds: wall, Time: runrecord.TimeClasses{HumanWait: &zero, CIMergeWait: &zero, SchedulerOverhead: &zero, AgentActive: &zero, Unattributed: &v}}
				storeOK(t, b.AddRecord(r.Run, r))
			}
			missing := runrecord.Record{SchemaVersion: 1, Run: "c", Origin: "scheduler", Workflow: "build", Lane: "unknown", Outcome: "completed", EndedAt: at, WallSeconds: 500, Time: runrecord.TimeClasses{Unattributed: storePtr(200.0)}}
			storeOK(t, b.AddRecord("c", missing))
			storeOK(t, b.Commit())
			s := storeOpen(t, path)
			r, err := ArchiveReport(s, at, at.Add(time.Second))
			storeOK(t, err)
			if r.Records.Count != 3 || r.Records.UnknownLanes != 1 || r.Records.Unattributed.Excluded != 1 || *r.Records.Unattributed.Total.Pass != tc.total || *r.Records.Unattributed.P90.Pass != tc.p90 {
				t.Fatalf("records: %+v", r.Records)
			}
		})
	}
}

func TestArchiveReportMissingStepDurationsInput(t *testing.T) {
	root := copyArchiveFixtures(t)
	journal := filepath.Join(root, "post", "journal.jsonl")
	f, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0)
	storeOK(t, err)
	_, err = f.WriteString(`
{"actor":"scheduler","event":"run.summary","run":"missing-steps","seq":9999,"ts":"2026-12-03T00:00:00Z","data":{"run":"missing-steps","lane":"unknown","wall_clock_seconds":100}}
{"actor":"scheduler","event":"run.summary","run":"empty-steps","seq":10000,"ts":"2026-12-03T00:00:00Z","data":{"run":"empty-steps","lane":"unknown","wall_clock_seconds":100,"step_durations":{}}}
`)
	storeOK(t, err)
	storeOK(t, f.Close())
	path := filepath.Join(t.TempDir(), "dataset.sqlite")
	_, err = Build(root, path, BuildOptions{NoWrite: true})
	storeOK(t, err)
	store, err := Open(path)
	storeOK(t, err)
	t.Cleanup(func() { storeOK(t, store.Close()) })
	at := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	report, err := ArchiveReport(store, at, at.Add(time.Second))
	storeOK(t, err)
	share := report.Summaries.EndShare
	if report.Summaries.Count != 2 || share.Excluded != 1 || share.Count != 1 || share.Mean == nil || *share.Mean != 0 || share.P50 == nil || *share.P50 != 0 {
		t.Fatalf("omitted and empty step durations: %+v", report.Summaries)
	}
}
