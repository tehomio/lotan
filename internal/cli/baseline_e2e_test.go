package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/baseline"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

const (
	baselineE2ERun   = "tevel-baseline-e2e"
	baselineE2ELane  = "single"
	baselineE2ETitle = "SENTINEL-FREE-TEXT-e2e"
)

func TestBaselineEndToEnd(t *testing.T) {
	opts, state := lifecycleOptions(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("PATH", t.TempDir()) // No bd review lookup, Git history, or other external commands.
	root := filepath.Join(state, "archive")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	dataset := filepath.Join(state, "baseline", "baseline.sqlite")
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	oldClock := lifecycleClock
	lifecycleClock = func() time.Time { return now }
	t.Cleanup(func() { lifecycleClock = oldClock })

	// Use the normal argument parser and dispatch for the baseline commands.
	cli := func(t *testing.T, want int, args ...string) (string, string) {
		t.Helper()
		argv := append([]string{"--repo", opts.repo, "--state-dir", state, "baseline"}, args...)
		code, out, stderr := runCapture(t, argv...)
		if code != want || (want == exitOK && stderr != "") {
			t.Fatalf("baseline %v: exit=%d want=%d stdout=%q stderr=%q", args, code, want, out, stderr)
		}
		return out, stderr
	}
	if !t.Run("manual fold", func(t *testing.T) { baselineE2EFold(t, root, cli) }) {
		return
	}
	if !t.Run("scheduler archive", func(t *testing.T) { baselineE2EArchive(t, opts, now) }) {
		return
	}
	if !t.Run("dataset", func(t *testing.T) {
		cli(t, exitOK)
		baselineE2EDataset(t, dataset)
	}) {
		return
	}
	const since, until = "2026-11-30T00:00:00Z", "2026-12-02T00:00:00Z"
	t.Run("report", func(t *testing.T) {
		out, _ := cli(t, exitOK, "report", "--since", since, "--until", until, "--json")
		baselineE2EReport(t, dataset, out)
	})
	t.Run("compare", func(t *testing.T) {
		out, _ := cli(t, exitOK, "compare", "--a", "origin=manual", "--b", "origin=scheduler", "--since", since, "--until", until, "--json")
		baselineE2ECompare(t, out)
	})
}

func baselineE2EFold(t *testing.T, root string, cli func(*testing.T, int, ...string) (string, string)) {
	t.Helper()
	fixtures, err := filepath.Abs("../../internal/baseline/testdata/manual/accepted")
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, name := range []string{"research-bare.jsonl", "second-root.jsonl"} {
		file := filepath.Join(fixtures, name)
		out, _ := cli(t, exitOK, "fold", "--manual-journal", file)
		dir := strings.TrimSpace(out)
		if filepath.Dir(dir) != root || strings.Contains(dir, "\n") || slices.Contains(dirs, dir) {
			t.Fatalf("fold %s printed %q; want a new directory directly in %s", name, out, root)
		}
		dirs = append(dirs, dir)
		baselineE2EManualEntry(t, dir, file)
	}
	slices.Sort(dirs)
	if got := baselineE2EArchiveListing(t, root); !slices.Equal(got, dirs) {
		t.Fatalf("manual archive entries=%v, want %v", got, dirs)
	}
	baselineE2ERejectedFold(t, root, filepath.Join(fixtures, "research-bare.jsonl"), dirs, cli)
}

func baselineE2EManualEntry(t *testing.T, dir, file string) {
	t.Helper()
	name := filepath.Base(file)
	baselineE2EMode(t, dir, os.ModeDir|0o700)
	for _, archived := range []string{"journal.jsonl", "record.json"} {
		baselineE2EMode(t, filepath.Join(dir, archived), 0o600)
	}
	if !bytes.Equal(baselineE2ERead(t, filepath.Join(dir, "journal.jsonl")), baselineE2ERead(t, file)) {
		t.Fatalf("archived journal differs from %s", name)
	}
	rec := baselineE2ERecord(t, dir)
	if rec.Origin != runrecord.OriginManual {
		t.Errorf("fold %s: origin=%q, want manual", name, rec.Origin)
	}
	if name == "research-bare.jsonl" {
		baselineE2EBareResearch(t, rec)
	}
}

func baselineE2EBareResearch(t *testing.T, rec runrecord.Record) {
	t.Helper()
	if rec.Workflow != runrecord.WorkflowResearch || rec.GoalBead != "" ||
		slices.Contains(rec.Gaps, "goal_bead") || rec.Quality.ReviewFindings != nil || rec.Counts.ReviewRounds != nil ||
		!slices.Contains(rec.Gaps, runrecord.GapQualityReviewFindings) || !slices.Contains(rec.Gaps, runrecord.GapCountReviewRounds) {
		t.Errorf("bare Research: workflow=%q goal=%q review=%+v rounds=%v gaps=%v", rec.Workflow, rec.GoalBead, rec.Quality.ReviewFindings, rec.Counts.ReviewRounds, rec.Gaps)
	}
}

func baselineE2ERejectedFold(t *testing.T, root, originalPath string, dirs []string, cli func(*testing.T, int, ...string) (string, string)) {
	t.Helper()
	original := baselineE2ERead(t, originalPath)
	lines := bytes.Split(original, []byte("\n"))
	var mutated bool
	for i, line := range lines {
		if len(line) == 0 {
			continue
		}
		event := baselineE2EJSON[events.Event](t, line)
		if event.Event == events.InputRequested {
			event.Data["question"] = "free text"
			lines[i] = []byte(baselineE2EEncoded(t, event))
			mutated = true
			break
		}
	}
	if !mutated {
		t.Fatal("fixture has no input.requested line to mutate")
	}
	bad := bytes.Join(lines, []byte("\n"))
	file := filepath.Join(t.TempDir(), "rejected.jsonl")
	if err := os.WriteFile(file, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, stderr := cli(t, 1, "fold", "--manual-journal", file); !strings.Contains(stderr, "event or event data is outside the allowlist") {
		t.Errorf("rejected journal diagnostic=%q, want an allowlist refusal", stderr)
	}
	if got := baselineE2EArchiveListing(t, root); !slices.Equal(got, dirs) {
		t.Errorf("rejected fold changed archive entries: got %v, want %v", got, dirs)
	}
}

func baselineE2EArchiveListing(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, entry := range entries {
		dirs = append(dirs, filepath.Join(root, entry.Name()))
	}
	return dirs
}

func baselineE2EMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != want {
		t.Errorf("%s mode=%v, want %v", path, info.Mode(), want)
	}
}

func baselineE2ERead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func baselineE2EJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatalf("decode %T: %v", value, err)
	}
	return value
}

func baselineE2ERecord(t *testing.T, dir string) runrecord.Record {
	t.Helper()
	rec, err := runrecord.Unmarshal(baselineE2ERead(t, filepath.Join(dir, "record.json")))
	if err != nil {
		t.Fatalf("archive %s: %v", dir, err)
	}
	return rec
}

func baselineE2ESeed(t *testing.T, opts options, now time.Time) {
	t.Helper()
	cfg := config.DefaultConfig(opts.repo)
	cfg.StateDir = opts.stateDir
	at := now.Add(-time.Minute)
	st := store.New(cfg, func() time.Time { return at })
	add := func(actor, event string, data map[string]any) {
		t.Helper()
		if _, err := st.Record(baselineE2ERun, event, data, actor); err != nil {
			t.Fatalf("record %s: %v", event, err)
		}
		at = at.Add(time.Second)
	}
	const spawn = "baseline-e2e-spawn"
	add(events.ActorScheduler, events.RunClaimed, map[string]any{
		"bead": baselineE2ERun, "title": baselineE2ETitle, "workflow": "build",
	})
	add(events.ActorScheduler, events.RunSpawned, map[string]any{
		"spawn": spawn, "shachar_version": "0.1.18", "persona": "senior-engineer", "tier": "capable",
		"asset_hashes": map[string]string{".beads/formulas/shachar-build.formula.toml": strings.Repeat("ab", 32)},
	})
	add(events.ActorWorker, events.WorkerStarted, map[string]any{"spawn": spawn, "pid": 1234, "argv": []string{"pi"}})
	phase := func(step, extra string) {
		add(events.ActorWorker, events.WorkerPhase, map[string]any{
			"spawn": spawn, "phase": "build." + step,
			"detail": "step=tevel-wisp-" + step + " mol=tevel-wisp-build parent= bead=" + baselineE2ERun + extra,
		})
	}
	phase("implement", "")
	add(events.ActorScheduler, events.RunReviewFindings, map[string]any{
		"counts": map[string]int{"build:must-fix": 1, "build:nit": 2}, "rounds": 1,
	})
	add(events.ActorScheduler, events.RunPRState, map[string]any{"number": 37, "state": "open"})
	phase("merge", " lane="+baselineE2ELane+" packages=1")
	add(events.ActorScheduler, events.RunPRState, map[string]any{
		"number": 37, "state": "merged", "merge_sha": strings.Repeat("a", 40), "changes_requested": 1,
	})
	phase("end", " outcome=completed")
	usage := baselineE2EJSON[map[string]any](t, baselineE2ERead(t, "../../.lotan/harness/lotan/test/testdata/worker-usage.json"))
	usage["spawn"] = spawn // The worker wrapper stamps the spawn on the fixture's usage data.
	add(events.ActorWorker, telemetry.WorkerUsageEvent, usage)
	add(events.ActorWorker, events.WorkerFinished, map[string]any{"spawn": spawn, "exit_code": 0})
	if run, err := st.LoadRun(baselineE2ERun); err != nil || run.Title != baselineE2ETitle {
		t.Fatalf("seed must carry the private title: title=%q err=%v", run.Title, err)
	}
}

func baselineE2EArchive(t *testing.T, opts options, now time.Time) {
	t.Helper()
	baselineE2ESeed(t, opts, now)
	reader := sdkmetric.NewManualReader()
	p, err := telemetry.NewProviders(t.Context(), telemetry.Options{}, telemetry.Pipeline{MetricReader: reader})
	if err != nil {
		t.Fatal(err)
	}
	previous := telemetry.Current()
	telemetry.SetCurrent(p)
	t.Cleanup(func() {
		telemetry.SetCurrent(previous)
		if err := p.Shutdown(context.Background()); err != nil {
			t.Errorf("shut down in-process metrics: %v", err)
		}
	})
	// The registered CLI handler is the dispatch seam below run's process-wide
	// telemetry installer, which would replace the in-process reader.
	archiveSummaryCLI(t, opts, exitOK, "archive", "--run", baselineE2ERun)
	dir := archivedRunDir(t, opts.stateDir, baselineE2ERun)
	rec := baselineE2ERecord(t, dir)
	if rec.Run != baselineE2ERun || rec.Origin != runrecord.OriginScheduler || rec.Derived ||
		rec.Workflow != runrecord.WorkflowBuild || rec.Lane != baselineE2ELane {
		t.Errorf("archive record: run=%q origin=%q derived=%v workflow=%q lane=%q", rec.Run, rec.Origin, rec.Derived, rec.Workflow, rec.Lane)
	}
	baselineE2EArchiveQuality(t, rec)
	fingerprint := rec.Fingerprint.Composite12
	baselineE2EJournalFingerprint(t, dir, fingerprint)
	var metrics metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &metrics); err != nil {
		t.Fatal(err)
	}
	baselineE2EMetrics(t, metrics, fingerprint)
}

func baselineE2EArchiveQuality(t *testing.T, rec runrecord.Record) {
	t.Helper()
	if rec.Counts.Spawns == nil || *rec.Counts.Spawns != 1 || rec.Quality.ChangesRequested == nil || *rec.Quality.ChangesRequested != 1 {
		t.Errorf("archive counts=%s quality=%s, want one spawn and one change request", baselineE2EEncoded(t, rec.Counts), baselineE2EEncoded(t, rec.Quality))
	}
	if !maps.Equal(rec.Quality.ReviewFindings, map[string]int64{"build:must-fix": 1, "build:nit": 2}) || rec.PR.MergedAt == nil || rec.PR.MergedAt.IsZero() {
		t.Errorf("archive review=%v merged_at=%v, want the two closed review counts and a merge timestamp", rec.Quality.ReviewFindings, rec.PR.MergedAt)
	}
}

func baselineE2EJournalFingerprint(t *testing.T, dir, fingerprint string) {
	t.Helper()
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(fingerprint) {
		t.Fatalf("archive fingerprint=%q, want composite12", fingerprint)
	}
	entries, err := journal.Read(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var headers []events.Event
	for _, entry := range entries {
		if entry.Event == events.RunRecord {
			headers = append(headers, entry)
		}
	}
	if len(headers) != 1 || headers[0].Data[events.RunRecordFingerprintKey] != fingerprint {
		t.Errorf("journal run.record events=%+v, want one with fingerprint %q", headers, fingerprint)
	}
}

func baselineE2EMetrics(t *testing.T, metrics metricdata.ResourceMetrics, fingerprint string) {
	t.Helper()
	type metricContract struct {
		Name string   `json:"otel_name"`
		Keys []string `json:"observed_label_keys"`
	}
	labels := make(map[string][]string)
	for _, entry := range baselineE2EJSON[[]metricContract](t, baselineE2ERead(t, "../../cmd/lotan/testdata/lotan_mimir_metric_names.json")) {
		labels[entry.Name] = entry.Keys
	}
	points := 0
	for _, scope := range metrics.ScopeMetrics {
		for _, metric := range scope.Metrics {
			keys, ok := labels[metric.Name]
			if !ok {
				t.Errorf("archive emitted unobserved instrument %s", metric.Name)
			}
			points += baselineE2EMetricPoints(t, metric, keys, fingerprint)
		}
	}
	if points == 0 {
		t.Error("archive emitted no run-end metric points")
	}
}

func baselineE2EMetricPoints(t *testing.T, metric metricdata.Metrics, keys []string, fingerprint string) int {
	t.Helper()
	switch data := metric.Data.(type) {
	case metricdata.Sum[int64]:
		for _, point := range data.DataPoints {
			baselineE2EMetricAttributes(t, metric.Name, point.Attributes, keys, fingerprint)
		}
		return len(data.DataPoints)
	case metricdata.Histogram[float64]:
		for _, point := range data.DataPoints {
			baselineE2EMetricAttributes(t, metric.Name, point.Attributes, keys, fingerprint)
		}
		return len(data.DataPoints)
	default:
		t.Errorf("cannot validate %s points of type %T", metric.Name, data)
		return 0
	}
}

func baselineE2EMetricAttributes(t *testing.T, name string, attrs attribute.Set, keys []string, fingerprint string) {
	t.Helper()
	if value, ok := attrs.Value("lotan.config.fingerprint"); !ok || value.AsString() != fingerprint {
		t.Errorf("%s fingerprint=%v, want %q", name, value, fingerprint)
	}
	for _, attr := range attrs.ToSlice() {
		key := strings.ReplaceAll(string(attr.Key), ".", "_")
		if !slices.Contains(keys, key) {
			t.Errorf("%s has an unobserved attribute %s", name, attr.Key)
		}
		if baselineE2EIdentityAttr(key) {
			t.Errorf("%s leaks an identifier attribute %s", name, attr.Key)
		}
	}
}

func baselineE2EIdentityAttr(key string) bool {
	for _, suffix := range []string{"run", "run_id", "bead", "bead_id", "session", "session_id", "pr", "pr_id", "pr_number"} {
		if key == suffix || strings.HasSuffix(key, "_"+suffix) {
			return true
		}
	}
	return false
}

func baselineE2EEncoded(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func baselineE2EDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func baselineE2ERows(t *testing.T, db *sql.DB, query string, visit func(*sql.Rows)) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Error(err)
		}
	}()
	for rows.Next() {
		visit(rows)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func baselineE2EDataset(t *testing.T, path string) {
	t.Helper()
	const sentinel = "SENTINEL-FREE-TEXT"
	if bytes.Contains(baselineE2ERead(t, path), []byte(sentinel)) {
		t.Error("database bytes contain the private title sentinel")
	}
	db := baselineE2EDB(t, path)
	var origins []string
	baselineE2ERows(t, db, "SELECT origin FROM runs ORDER BY origin", func(rows *sql.Rows) {
		var origin string
		if err := rows.Scan(&origin); err != nil {
			t.Fatal(err)
		}
		origins = append(origins, origin)
	})
	if !slices.Equal(origins, []string{"manual", "manual", "scheduler"}) {
		t.Errorf("dataset origins=%v, want two manual and one scheduler run", origins)
	}
	// Scan every projected value as well as the file, without pinning the
	// dataset's inventory or assuming SQLite stores text in a specific encoding.
	var tables []string
	baselineE2ERows(t, db, "SELECT name FROM sqlite_schema WHERE type = 'table'", func(rows *sql.Rows) {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	})
	for _, name := range tables {
		query := `SELECT * FROM "` + strings.ReplaceAll(name, `"`, `""`) + `"`
		baselineE2ERows(t, db, query, func(rows *sql.Rows) {
			cols, err := rows.Columns()
			if err != nil {
				t.Fatal(err)
			}
			values, dest := make([]any, len(cols)), make([]any, len(cols))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			for i, value := range values {
				text, _ := value.(string)
				if blob, ok := value.([]byte); ok {
					text = string(blob)
				}
				if strings.Contains(text, sentinel) {
					t.Errorf("%s.%s contains the private title sentinel", name, cols[i])
				}
			}
		})
	}
}

func baselineE2EReport(t *testing.T, dataset, out string) {
	t.Helper()
	report := baselineE2EJSON[baseline.ArchiveReportResult](t, []byte(out))
	if report.Records.Count != 3 {
		t.Errorf("report record count=%d, want 3", report.Records.Count)
	}
	db := baselineE2EDB(t, dataset)
	baselineE2EUnattributed(t, db, report.Records.Unattributed)
	groups := report.Summaries.Groups
	if report.Summaries.Count != 1 || len(groups) != 1 || groups[0].Lane != baselineE2ELane || groups[0].Count != 1 {
		t.Errorf("report summaries=%+v, want exactly the archived Build summary with lane=%s", report.Summaries, baselineE2ELane)
	}
	// Tie the report's only summary to the seeded scheduler run, not a manual
	// journal or a lifecycle summary.json file.
	var runID, lane string
	if err := db.QueryRowContext(t.Context(), "SELECT run, lane FROM run_summaries").Scan(&runID, &lane); err != nil {
		t.Fatal(err)
	}
	if runID != baselineE2ERun || lane != baselineE2ELane {
		t.Errorf("projected run.summary run=%q lane=%q, want %s/%s", runID, lane, baselineE2ERun, baselineE2ELane)
	}
}

func baselineE2EUnattributed(t *testing.T, db *sql.DB, bar baseline.UnattributedBar) {
	t.Helper()
	var excluded int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM runs WHERE human_wait IS NULL OR ci_merge_wait IS NULL OR scheduler_overhead IS NULL OR agent_active IS NULL OR unattributed IS NULL`).Scan(&excluded); err != nil {
		t.Fatal(err)
	}
	if bar.Excluded != excluded || (excluded < 3 && (bar.Total.Value == nil || bar.Total.Pass == nil || bar.P90.Value == nil || bar.P90.Pass == nil)) {
		t.Errorf("report unattributed=%+v, want %d exclusions and measures for complete rows", bar, excluded)
	}
}

// RawMessage distinguishes a present JSON null from omitted coverage.
type baselineE2ECompareArm struct {
	N        int             `json:"n"`
	Coverage json.RawMessage `json:"complete_cost_coverage"`
}

type baselineE2ECompareRate struct {
	Eligible *int `json:"eligible"` // Zero is valid; nil means no denominator was provided.
}

type baselineE2ECompareCell struct {
	Insufficient bool `json:"insufficient"`
	A, B         baselineE2ECompareArm
	Quality      []struct {
		Signal  string `json:"signal"`
		Verdict string `json:"verdict"`
		A, B    baselineE2ECompareRate
	} `json:"quality"`
}

func baselineE2ECompare(t *testing.T, out string) {
	t.Helper()
	comparison := baselineE2EJSON[struct {
		Label   string                   `json:"label"`
		Version string                   `json:"price_table_version"`
		NA      int                      `json:"n_a"`
		NB      int                      `json:"n_b"`
		Cells   []baselineE2ECompareCell `json:"cells"`
	}](t, []byte(out))
	if comparison.Label != "observational (confounded)" || comparison.Version == "" || comparison.NA != 2 || comparison.NB != 1 || len(comparison.Cells) == 0 {
		t.Fatalf("compare needs two manual and one scheduler run, cells, observational label and price version: %s", out)
	}
	var totalA, totalB int
	for i, cell := range comparison.Cells {
		totalA += cell.A.N
		totalB += cell.B.N
		baselineE2ECheckCompareCell(t, i, cell)
	}
	if totalA != 2 || totalB != 1 {
		t.Errorf("compare cell totals A=%d B=%d, want 2 and 1", totalA, totalB)
	}
	if !slices.ContainsFunc(comparison.Cells, baselineE2EHasRequestedChange) {
		t.Error("compare omitted the scheduler run's eligible changes_requested observation")
	}
}

func baselineE2ECheckCompareCell(t *testing.T, i int, cell baselineE2ECompareCell) {
	t.Helper()
	if !cell.Insufficient || len(cell.Quality) == 0 || cell.A.N+cell.B.N == 0 {
		t.Errorf("compare cell %d: want a populated, insufficient cell with quality signals", i)
	}
	baselineE2ECompareCoverage(t, i, cell.A)
	baselineE2ECompareCoverage(t, i, cell.B)
	for _, q := range cell.Quality {
		if q.Verdict != "insufficient" || !q.A.eligibleWithin(cell.A.N) || !q.B.eligibleWithin(cell.B.N) {
			t.Errorf("compare cell %d signal %s: want eligible denominators and an insufficient verdict", i, q.Signal)
		}
	}
}

func baselineE2EHasRequestedChange(cell baselineE2ECompareCell) bool {
	if cell.B.N != 1 {
		return false
	}
	for _, q := range cell.Quality {
		if q.Signal == "changes_requested" {
			return q.A.Eligible != nil && *q.A.Eligible == 0 && q.B.Eligible != nil && *q.B.Eligible == 1
		}
	}
	return false
}

func (r baselineE2ECompareRate) eligibleWithin(n int) bool {
	return r.Eligible != nil && *r.Eligible >= 0 && *r.Eligible <= n
}

func baselineE2ECompareCoverage(t *testing.T, i int, a baselineE2ECompareArm) {
	t.Helper()
	if len(a.Coverage) == 0 {
		t.Errorf("compare cell %d: missing complete-cost coverage", i)
		return
	}
	v := baselineE2EJSON[*float64](t, a.Coverage)
	if a.N == 0 && v != nil || a.N > 0 && (v == nil || *v < 0 || *v > 1) {
		t.Errorf("compare cell %d: invalid coverage %s for N=%d", i, a.Coverage, a.N)
	}
}
