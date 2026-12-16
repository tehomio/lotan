package scheduler

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// The run-end finalization (FinalizeRun) through the scheduler's own archive:
// what an archived run directory holds, what its journal carries, and what the
// run-end instruments record.

// Spawn-time provenance the seeded runs carry. Neither value may equal what
// the test binary itself would report: the record must show these.
const (
	rrVersion   = "v-spawned-0.1"
	rrAssetPath = ".beads/formulas/shachar-build.toml"
	rrAssetSHA  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// removingRunner is a git runner whose `worktree remove` really deletes the
// directory, as git does.
type removingRunner struct{ process.RecordingRunner }

func (r *removingRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) >= 2 && argv[len(argv)-2] == "remove" && slices.Contains(argv, "worktree") {
		_ = os.RemoveAll(argv[len(argv)-1])
	}
	return r.RecordingRunner.Run(argv, opts)
}

type recordRig struct {
	s        *Scheduler
	cfg      config.Config
	st       *store.Store
	clk      *lifecycleClock
	fake     *beads.Fake
	worktree string
}

// newRecordRig is a scheduler with remove_on_archive set and one run (lcRunID)
// claimed for workflow, spawned with provenance, holding a pane and a worktree
// directory, its bead not yet closed. extra is journaled after the spawn.
func newRecordRig(t *testing.T, workflow string, extra ...events.Event) *recordRig {
	t.Helper()
	fake := beads.NewFake()
	s, cfg, st, clk := newLifecycleScheduler(t, fake)
	cfg.Worktree.RemoveOnArchive = true
	s.Config = cfg
	s.Runner = &removingRunner{}
	rig := &recordRig{s: s, cfg: cfg, st: st, clk: clk, fake: fake, worktree: t.TempDir()}

	claimed := map[string]any{"bead": lcBeadID, "domain": "rust", "trace_id": lcTraceHex}
	if workflow == events.WorkflowResearch {
		claimed[events.RunClaimedWorkflowKey] = workflow
	}
	rig.record(t, lcRunID, events.RunClaimed, claimed)
	clk.now = clk.now.Add(10 * time.Second)
	rig.record(t, lcRunID, events.RunSpawned, map[string]any{
		"pane_id":                          lcPaneID,
		events.RunSpawnedShacharVersionKey: rrVersion,
		events.RunSpawnedAssetHashesKey:    map[string]any{rrAssetPath: rrAssetSHA},
	})
	rig.record(t, lcRunID, events.RunWorktreeReady, map[string]any{"path": rig.worktree, "branch": lcRunID})
	_ = lifecycleAttachPane(t, s, lcPaneID, "worker")
	for _, e := range extra {
		clk.now = clk.now.Add(time.Minute)
		rig.record(t, lcRunID, e.Event, e.Data)
	}
	return rig
}

func (r *recordRig) record(t *testing.T, runID, event string, data map[string]any) {
	t.Helper()
	if _, err := r.st.Record(runID, event, data, events.ActorScheduler); err != nil {
		t.Fatalf("seed %s: %v", event, err)
	}
}

// closeBead journals the bead close that makes the run reapable.
func (r *recordRig) closeBead(t *testing.T) {
	t.Helper()
	r.clk.now = r.clk.now.Add(time.Minute)
	r.record(t, lcRunID, events.RunBeadClosed, nil)
}

// reap runs one reap pass over a freshly loaded board.
func (r *recordRig) reap(t *testing.T) *TickReport {
	t.Helper()
	board, err := r.st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	snap, err := r.s.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	report := &TickReport{Domain: "rust"}
	if err := r.s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}
	return report
}

// archiveDir is the run's archive directory; the test fails when it is absent.
func (r *recordRig) archiveDir(t *testing.T) string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(r.cfg.ArchiveDir(), lcRunID+"-*"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("archive dirs for %s = %v, %v; want exactly one", lcRunID, dirs, err)
	}
	return dirs[0]
}

// archivedRecord reads and decodes the archived run's record.json.
func (r *recordRig) archivedRecord(t *testing.T) runrecord.Record {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(r.archiveDir(t), "record.json"))
	if err != nil {
		t.Fatalf("archived record.json: %v", err)
	}
	rec, err := runrecord.Unmarshal(body)
	if err != nil {
		t.Fatalf("decode record.json: %v", err)
	}
	return rec
}

// archivedRunRecords is every run.record the archived journal holds.
func (r *recordRig) archivedRunRecords(t *testing.T) []events.Event {
	t.Helper()
	recs, err := journal.Read(filepath.Join(r.archiveDir(t), journal.JournalFilename))
	if err != nil {
		t.Fatalf("read archived journal: %v", err)
	}
	var out []events.Event
	for _, rec := range recs {
		if rec.Event == events.RunRecord {
			out = append(out, rec)
		}
	}
	return out
}

// requireHeaderOnly fails unless e carries the contract header keys and no other.
func requireHeaderOnly(t *testing.T, e events.Event, workflow string) {
	t.Helper()
	required := []string{
		events.RunRecordSchemaVersionKey, events.RunRecordWorkflowKey, events.RunRecordLaneKey,
		events.RunRecordOutcomeKey, events.RunRecordWallSecondsKey, events.RunRecordFingerprintKey,
		events.RunRecordFileKey,
	}
	optional := []string{
		events.RunRecordHumanWaitSecondsKey, events.RunRecordCIMergeWaitSecondsKey,
		events.RunRecordSchedulerOverheadSecondsKey, events.RunRecordAgentActiveSecondsKey,
		events.RunRecordUnattributedSecondsKey,
	}
	for _, key := range required {
		if _, ok := e.Data[key]; !ok {
			t.Errorf("run.record lacks %s: %v", key, e.Data)
		}
	}
	for key := range e.Data {
		if !slices.Contains(required, key) && !slices.Contains(optional, key) {
			t.Errorf("run.record carries %s beyond the header keys: %v", key, e.Data)
		}
	}
	if e.Data[events.RunRecordWorkflowKey] != workflow || e.Data[events.RunRecordFileKey] != events.RunRecordFileName ||
		e.Actor != events.ActorScheduler {
		t.Errorf("run.record = %+v (actor %s), want workflow %s, file %s by the scheduler",
			e.Data, e.Actor, workflow, events.RunRecordFileName)
	}
}

// runEndPoint is one exported data point of a run-end instrument.
type runEndPoint struct {
	attrs map[string]string
	value float64
}

// runEndPoints collects the run-end instruments the recorder holds, by name.
func runEndPoints(t *testing.T, rec *telemetrytest.Recorder) map[string][]runEndPoint {
	t.Helper()
	out := map[string][]runEndPoint{}
	point := func(set attribute.Set, value float64) runEndPoint {
		attrs := map[string]string{}
		for _, kv := range set.ToSlice() {
			attrs[string(kv.Key)] = kv.Value.String()
		}
		return runEndPoint{attrs: attrs, value: value}
	}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					out[m.Name] = append(out[m.Name], point(dp.Attributes, float64(dp.Value)))
				}
			case metricdata.Histogram[float64]:
				for _, dp := range d.DataPoints {
					out[m.Name] = append(out[m.Name], point(dp.Attributes, dp.Sum))
				}
			}
		}
	}
	return out
}

func TestReapedBuildRunArchivesItsRecordAfterTheWorktreeIsGone(t *testing.T) {
	metrics := telemetrytest.Install(t)
	rig := newRecordRig(t, events.WorkflowBuild)

	// A tick samples the real-shape ledger, then the formula's cleanup removes
	// it with the worktree before the run is reaped.
	ledger := filepath.Join(rig.worktree, buildDispositionsFile)
	if err := os.WriteFile(ledger, []byte(twoRoundLedger), 0o644); err != nil {
		t.Fatalf("write ledger: %v", err)
	}
	run, err := rig.st.LoadRun(lcRunID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	sampled := &TickReport{}
	rig.s.sampleRun(run, sampled)
	if len(sampled.Errors) != 0 {
		t.Fatalf("sampling the ledger: %v", sampled.Errors)
	}
	if err := os.Remove(ledger); err != nil {
		t.Fatalf("remove ledger: %v", err)
	}
	rig.closeBead(t)

	report := rig.reap(t)
	if len(report.Errors) != 0 {
		t.Fatalf("reap errors: %v", report.Errors)
	}

	rec := rig.archivedRecord(t)
	if rec.Origin != runrecord.OriginScheduler || rec.Derived || rec.Workflow != runrecord.WorkflowBuild {
		t.Errorf("record origin=%s derived=%v workflow=%s, want scheduler, false, build", rec.Origin, rec.Derived, rec.Workflow)
	}
	want := map[string]int64{"build:must-fix": 2, "build:should-fix": 1, "build:nit": 2}
	for key, n := range want {
		if rec.Quality.ReviewFindings[key] != n {
			t.Errorf("review_findings[%s] = %d, want %d (%v)", key, rec.Quality.ReviewFindings[key], n, rec.Quality.ReviewFindings)
		}
	}
	if rec.Counts.ReviewRounds == nil || *rec.Counts.ReviewRounds != 2 {
		t.Errorf("review_rounds = %v, want 2", rec.Counts.ReviewRounds)
	}
	body, _ := os.ReadFile(filepath.Join(rig.archiveDir(t), "record.json"))
	for _, secret := range reviewFixtureSecrets {
		if strings.Contains(string(body), secret) {
			t.Errorf("record.json carries finding text %q", secret)
		}
	}

	headers := rig.archivedRunRecords(t)
	if len(headers) != 1 {
		t.Fatalf("archived journal holds %d run.record, want 1", len(headers))
	}
	requireHeaderOnly(t, headers[0], runrecord.WorkflowBuild)

	// The fingerprint is the spawn-time provenance, not this binary's.
	fp := rec.Fingerprint
	if fp.ShacharVersion == nil || *fp.ShacharVersion != rrVersion ||
		len(fp.Files) != 1 || fp.Files[0] != (runrecord.FileHash{Path: rrAssetPath, SHA256: rrAssetSHA}) {
		t.Errorf("fingerprint = %+v, want version %s and the one spawn-time asset", fp, rrVersion)
	}
	if headers[0].Data[events.RunRecordFingerprintKey] != fp.Composite12 {
		t.Errorf("run.record fingerprint = %v, want %s", headers[0].Data[events.RunRecordFingerprintKey], fp.Composite12)
	}
	points := runEndPoints(t, metrics)
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(fp.Composite12) {
		t.Fatalf("composite12 = %q", fp.Composite12)
	}
	records := points[telemetry.MetricRunRecords]
	if len(records) != 1 || records[0].attrs[string(telemetry.AttrConfigFingerprint)] != fp.Composite12 ||
		records[0].attrs["lotan.workflow"] != "build" {
		t.Errorf("lotan.run.records points = %v, want one carrying composite12 %s", records, fp.Composite12)
	}
	gotFindings := map[string]float64{}
	for _, p := range points[telemetry.MetricRunReviewFindings] {
		gotFindings[p.attrs["lotan.review.severity"]] = p.value
	}
	if !maps.Equal(gotFindings, map[string]float64{"must-fix": 2, "should-fix": 1, "nit": 2}) {
		t.Errorf("review findings points = %v, want the record's counts by severity", gotFindings)
	}
}

func TestReapedResearchRunArchivesCountsCapturedBeforeTheWorktreeIsRemoved(t *testing.T) {
	rig := newRecordRig(t, events.WorkflowResearch)
	change := filepath.Join(rig.worktree, "openspec", "changes", "demo-change")
	if err := os.MkdirAll(change, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(change, researchDispositionsFile), []byte(researchLedger), 0o644); err != nil {
		t.Fatal(err)
	}
	rig.fake.Records[lcBeadID] = beads.Bead(lcBeadID, "goal", withChange("demo-change"))
	rig.closeBead(t)

	report := rig.reap(t)
	if len(report.Errors) != 0 {
		t.Fatalf("reap errors: %v", report.Errors)
	}
	if _, err := os.Lstat(rig.worktree); !os.IsNotExist(err) {
		t.Fatalf("the worktree still stands (%v): the capture must have run before its removal", err)
	}

	rec := rig.archivedRecord(t)
	want := map[string]int64{"research:critical": 1, "research:material": 1, "research:advisory": 1}
	for key, n := range want {
		if rec.Quality.ReviewFindings[key] != n {
			t.Errorf("review_findings[%s] = %d, want %d (%v)", key, rec.Quality.ReviewFindings[key], n, rec.Quality.ReviewFindings)
		}
	}
	if rec.Workflow != runrecord.WorkflowResearch || rec.Counts.ReviewRounds == nil || *rec.Counts.ReviewRounds != 2 {
		t.Errorf("workflow=%s review_rounds=%v, want research and 2 rounds", rec.Workflow, rec.Counts.ReviewRounds)
	}
	headers := rig.archivedRunRecords(t)
	if len(headers) != 1 {
		t.Fatalf("archived journal holds %d run.record, want 1", len(headers))
	}
	requireHeaderOnly(t, headers[0], runrecord.WorkflowResearch)
}

// archiveRun alone captures a Research run's counts when its worktree still
// stands, as an archive that does not pass through reap does.
func TestArchiveRunCapturesResearchCountsFromAStandingWorktree(t *testing.T) {
	rig := newRecordRig(t, events.WorkflowResearch)
	change := filepath.Join(rig.worktree, "openspec", "changes", "demo-change")
	if err := os.MkdirAll(change, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(change, researchDispositionsFile), []byte(researchLedger), 0o644); err != nil {
		t.Fatal(err)
	}
	rig.fake.Records[lcBeadID] = beads.Bead(lcBeadID, "goal", withChange("demo-change"))

	report := &TickReport{}
	if _, err := rig.s.archiveRun(lcRunID, report, nil); err != nil {
		t.Fatalf("archiveRun: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("archiveRun errors: %v", report.Errors)
	}
	if rec := rig.archivedRecord(t); rec.Quality.ReviewFindings["research:critical"] != 1 {
		t.Errorf("review_findings = %v, want the captured research counts", rec.Quality.ReviewFindings)
	}
}

func TestDeployRunGetsOneHeaderOnlyRunRecord(t *testing.T) {
	rig := newRecordRig(t, events.WorkflowBuild, events.Event{Event: events.WorkerPhase, Data: map[string]any{
		"phase": "deploy.intake", "detail": "mol=tevel-mol-d1",
	}})
	report := &TickReport{}
	if _, err := rig.s.archiveRun(lcRunID, report, nil); err != nil {
		t.Fatalf("archiveRun: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("archiveRun errors: %v", report.Errors)
	}
	if rec := rig.archivedRecord(t); rec.Workflow != runrecord.WorkflowDeploy || rec.Lane != runrecord.LaneNone {
		t.Errorf("record workflow=%s lane=%q, want deploy with no lane", rec.Workflow, rec.Lane)
	}
	headers := rig.archivedRunRecords(t)
	if len(headers) != 1 {
		t.Fatalf("archived journal holds %d run.record, want 1", len(headers))
	}
	requireHeaderOnly(t, headers[0], runrecord.WorkflowDeploy)
}

func TestARetriedArchiveJournalsNoSecondRunRecord(t *testing.T) {
	metrics := telemetrytest.Install(t)
	rig := newRecordRig(t, events.WorkflowBuild)
	deps := FinalizeDeps{
		Store: rig.st, RunDir: rig.cfg.RunDir(lcRunID), Meter: telemetry.Current().Meter(), Now: rig.clk.at,
	}
	// A first archive attempt finalized, then failed later.
	if errs := FinalizeRun(deps, lcRunID); len(errs) != 0 {
		t.Fatalf("FinalizeRun: %v", errs)
	}
	before, err := os.ReadFile(filepath.Join(deps.RunDir, "record.json"))
	if err != nil {
		t.Fatalf("record.json after the first finalization: %v", err)
	}

	report := &TickReport{}
	if _, err := rig.s.archiveRun(lcRunID, report, nil); err != nil {
		t.Fatalf("archiveRun: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("the retried archive reported: %v", report.Errors)
	}
	if n := len(rig.archivedRunRecords(t)); n != 1 {
		t.Errorf("archived journal holds %d run.record, want 1", n)
	}
	after, _ := os.ReadFile(filepath.Join(rig.archiveDir(t), "record.json"))
	if string(after) != string(before) {
		t.Error("record.json changed on the retried archive")
	}
	if got := runEndPoints(t, metrics)[telemetry.MetricRunRecords]; len(got) != 1 {
		t.Errorf("lotan.run.records points = %v, want the run counted once", got)
	}
}

func TestAnExistingRecordJSONIsReportedAndTheRunStillArchives(t *testing.T) {
	rig := newRecordRig(t, events.WorkflowBuild)
	existing := filepath.Join(rig.cfg.RunDir(lcRunID), "record.json")
	if err := os.WriteFile(existing, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	report := &TickReport{}
	path, err := rig.s.archiveRun(lcRunID, report, nil)
	if err != nil {
		t.Fatalf("archiveRun: %v", err)
	}
	if len(report.Errors) != 1 || !strings.HasPrefix(report.Errors[0], lcRunID+": run record: ") ||
		!strings.Contains(report.Errors[0], "record.json") {
		t.Errorf("report.Errors = %v, want one %q line naming record.json", report.Errors, lcRunID+": run record")
	}
	if got, _ := os.ReadFile(filepath.Join(path, "record.json")); string(got) != "keep me" {
		t.Errorf("archived record.json = %q, want it left as it was", got)
	}
	if _, err := os.Stat(filepath.Join(path, "summary.json")); err != nil {
		t.Errorf("the run was not archived with its summary: %v", err)
	}
}

func TestRunEndOfMapsTheRecordOntoTheMetricInput(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	n := func(v int64) *int64 { return &v }
	rec := runrecord.Record{
		Workflow: "build", Lane: "single", Outcome: "completed",
		Time: runrecord.TimeClasses{HumanWait: f(5), SchedulerOverhead: f(7), AgentActive: f(100), Unattributed: f(1)},
		Steps: []runrecord.StepRow{
			{Workflow: "build", Step: "write", Phase: "implement", Time: runrecord.TimeClasses{AgentActive: f(60)}},
			{Workflow: "build", Step: "fix", Phase: "implement", Time: runrecord.TimeClasses{AgentActive: f(15)}},
			{Workflow: "build", Step: "review", Phase: "review", Time: runrecord.TimeClasses{AgentActive: f(25)}},
			{Workflow: "build", Step: "wait", Time: runrecord.TimeClasses{}},
		},
		Tokens: []runrecord.TokenRow{
			{Workflow: "build", Step: "write", Input: n(10), Output: n(4)},
			{Workflow: "build", Step: "fix", Input: n(1), CacheRead: n(3), Reasoning: n(2)},
			{Workflow: "build", Step: "review", CacheWrite: n(8)},
			{Workflow: "build", Step: "nowhere", Output: n(9)},
		},
		Quality: runrecord.Quality{ReviewFindings: map[string]int64{"build:must-fix": 2, "research:critical": 1}},
	}
	rec.Fingerprint.Composite12 = "0123456789ab"

	got := runEndOf(rec)

	if got.Workflow != "build" || got.Lane != "single" || got.Outcome != "completed" || got.Fingerprint != "0123456789ab" {
		t.Errorf("RunEnd identity = %+v", got)
	}
	if want := map[string]float64{"human_wait": 5, "scheduler_overhead": 7, "agent_active": 100, "unattributed": 1}; !maps.Equal(got.TimeSeconds, want) {
		t.Errorf("TimeSeconds = %v, want %v (a null class is absent)", got.TimeSeconds, want)
	}
	if want := map[string]float64{"implement": 75, "review": 25}; !maps.Equal(got.PhaseActiveSeconds, want) {
		t.Errorf("PhaseActiveSeconds = %v, want %v", got.PhaseActiveSeconds, want)
	}
	wantTokens := map[string]map[string]int64{
		"implement": {"input": 11, "output": 4, "cache_read": 3, "reasoning": 2},
		"review":    {"cache_write": 8},
		"unknown":   {"output": 9},
	}
	if !reflect.DeepEqual(got.TokensByPhase, wantTokens) {
		t.Errorf("TokensByPhase = %v, want %v", got.TokensByPhase, wantTokens)
	}
	if want := map[string]int64{"must-fix": 2, "critical": 1}; !maps.Equal(got.Findings, want) {
		t.Errorf("Findings = %v, want %v", got.Findings, want)
	}
}

// A caller that cannot even name a store gets an error, not a panic.
func TestFinalizeRunReturnsAnErrorInsteadOfPanicking(t *testing.T) {
	dir := t.TempDir()
	if errs := FinalizeRun(FinalizeDeps{RunDir: dir}, lcRunID); len(errs) == 0 {
		t.Fatal("FinalizeRun without a store returned no error")
	}
	if _, err := os.Stat(filepath.Join(dir, "record.json")); !os.IsNotExist(err) {
		t.Errorf("record.json written without a journal (%v)", err)
	}
}
