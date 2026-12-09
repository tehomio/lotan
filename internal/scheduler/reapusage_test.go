package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/worker"
)

const ruRun = "tevel-ru-1"

func ruWriteUsage(t *testing.T, s *Scheduler, body string) string {
	t.Helper()
	p := worker.UsageFilePath(s.Store.JournalPath(ruRun))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func ruRecord(t *testing.T, s *Scheduler, event string, data map[string]any, actor string) {
	t.Helper()
	if _, err := s.Store.Record(ruRun, event, data, actor); err != nil {
		t.Fatal(err)
	}
}

func ruUsage(t *testing.T, path string) []events.Event {
	t.Helper()
	recs, err := journal.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []events.Event
	for _, r := range recs {
		if r.Event == telemetry.WorkerUsageEvent {
			out = append(out, r)
		}
	}
	return out
}

func ruRun1(tok string) model.RunState { return model.RunState{RunID: ruRun, SpawnToken: tok} }

func TestFoldLeftoverUsageFoldsOnceWithSchedulerActorAndRunSpawn(t *testing.T) {
	s, _, st := newTestScheduler(t)
	ruWriteUsage(t, s, `{"persona":"p","spawn":"forged"}`)
	report := &TickReport{}
	s.foldLeftoverUsage(ruRun1("tok1"), report)
	got := ruUsage(t, st.JournalPath(ruRun))
	if len(got) != 1 {
		t.Fatalf("worker.usage = %d, want 1", len(got))
	}
	if got[0].Actor != events.ActorScheduler || got[0].Data["spawn"] != "tok1" || got[0].Data["persona"] != "p" {
		t.Fatalf("event = %+v", got[0])
	}
	if len(report.Errors) != 0 {
		t.Fatalf("errors = %v", report.Errors)
	}
	s.foldLeftoverUsage(ruRun1("tok1"), report)
	if n := len(ruUsage(t, st.JournalPath(ruRun))); n != 1 {
		t.Fatalf("second fold appended: %d events", n)
	}
}

func TestFoldLeftoverUsageSkipsWhenSpawnAlreadyFolded(t *testing.T) {
	s, _, st := newTestScheduler(t)
	ruRecord(t, s, telemetry.WorkerUsageEvent, map[string]any{"spawn": "tok1"}, events.ActorWorker)
	p := ruWriteUsage(t, s, `{"persona":"p"}`)
	s.foldLeftoverUsage(ruRun1("tok1"), &TickReport{})
	if n := len(ruUsage(t, st.JournalPath(ruRun))); n != 1 {
		t.Fatalf("worker.usage = %d, want still 1", n)
	}
	if _, err := os.Lstat(p); err != nil {
		t.Fatalf("file was claimed despite the skip: %v", err)
	}
}

func TestFoldLeftoverUsageFoldsWhenOnlyAnOtherSpawnFolded(t *testing.T) {
	s, _, st := newTestScheduler(t)
	ruRecord(t, s, telemetry.WorkerUsageEvent, map[string]any{"spawn": "old"}, events.ActorWorker)
	ruWriteUsage(t, s, `{"persona":"p"}`)
	s.foldLeftoverUsage(ruRun1("tok1"), &TickReport{})
	got := ruUsage(t, st.JournalPath(ruRun))
	if len(got) != 2 || got[1].Data["spawn"] != "tok1" {
		t.Fatalf("usage = %+v", got)
	}
}

func TestFoldLeftoverUsageMalformedAndMissing(t *testing.T) {
	s, _, st := newTestScheduler(t)
	report := &TickReport{}
	s.foldLeftoverUsage(ruRun1("tok1"), report) // no file
	if len(report.Errors) != 0 || len(ruUsage(t, st.JournalPath(ruRun))) != 0 {
		t.Fatalf("missing file: errors=%v", report.Errors)
	}
	ruWriteUsage(t, s, `not json`)
	s.foldLeftoverUsage(ruRun1("tok1"), report)
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "ignored usage file") {
		t.Fatalf("errors = %v", report.Errors)
	}
	if len(ruUsage(t, st.JournalPath(ruRun))) != 0 {
		t.Fatal("worker.usage appended for a malformed file")
	}
}

func ruCountingSleep(s *Scheduler, onCall func(n int)) *[]float64 {
	var calls []float64
	s.Sleep = func(sec float64) {
		calls = append(calls, sec)
		if onCall != nil {
			onCall(len(calls))
		}
	}
	return &calls
}

func TestAwaitWorkerUsageNoSpawnTokenNeverSleeps(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	calls := ruCountingSleep(s, nil)
	s.awaitWorkerUsage(ruRun1(""))
	if len(*calls) != 0 {
		t.Fatalf("sleeps = %v", *calls)
	}
}

func TestAwaitWorkerUsageEndsWhenTheFileAppears(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	calls := ruCountingSleep(s, func(n int) {
		if n == 3 {
			ruWriteUsage(t, s, `{}`)
		}
	})
	s.awaitWorkerUsage(ruRun1("tok1"))
	if len(*calls) != 3 {
		t.Fatalf("sleeps = %d, want 3", len(*calls))
	}
	for _, c := range *calls {
		if c != 0.1 {
			t.Fatalf("sleep arg = %v", c)
		}
	}
}

func TestAwaitWorkerUsageEndsWhenTheWorkerFinishedThisSpawn(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	calls := ruCountingSleep(s, func(n int) {
		switch n {
		case 1:
			ruRecord(t, s, events.WorkerFinished, map[string]any{"spawn": "other"}, events.ActorWorker)
		case 2:
			ruRecord(t, s, events.WorkerFinished, map[string]any{"spawn": "tok1"}, events.ActorWorker)
		}
	})
	s.awaitWorkerUsage(ruRun1("tok1"))
	if len(*calls) != 2 {
		t.Fatalf("sleeps = %d, want 2", len(*calls))
	}
}

func TestAwaitWorkerUsageGivesUpAfterTheBound(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	calls := ruCountingSleep(s, nil)
	s.awaitWorkerUsage(ruRun1("tok1"))
	if len(*calls) != usageWaitPolls || usageWaitPolls != 30 {
		t.Fatalf("sleeps = %d, want 30", len(*calls))
	}
}

// -- reap, end to end ---------------------------------------------------

const ruPID = 4242

// ruReap seeds a reapable, signalled run (bead closed, pane present, wrapper
// pid tied, spawn token tok1), lets seed add to its run dir, reaps it and
// returns the archived journal's records and archive dir.
func ruReap(t *testing.T, usage string, extra func(s *Scheduler)) ([]events.Event, string) {
	t.Helper()
	s, cfg, st, _ := newLifecycleScheduler(t, beads.NewFake())
	s.Sleep = func(float64) {}
	s.OpenProcess = terminate.KillOpener(func(int, syscall.Signal) error { return nil })
	if _, err := st.Record(lcRunID, events.RunClaimed,
		map[string]any{"bead": lcBeadID, "domain": "rust", "trace_id": lcTraceHex}, events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Record(lcRunID, events.RunSpawned,
		map[string]any{"pane_id": lcPaneID, "spawn": "tok1"}, events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Record(lcRunID, events.WorkerStarted,
		map[string]any{"spawn": "tok1", "pid": ruPID}, events.ActorWorker); err != nil {
		t.Fatal(err)
	}
	if extra != nil {
		extra(s)
	}
	if _, err := st.Record(lcRunID, events.RunBeadClosed, nil, events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
	if usage != "" {
		if err := os.WriteFile(worker.UsageFilePath(st.JournalPath(lcRunID)), []byte(usage), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Reapable()) != 1 || board.Reapable()[0].SpawnToken != "tok1" || board.Reapable()[0].WorkerPID == nil {
		t.Fatalf("fixture: reapable = %+v", board.Reapable())
	}
	report := &TickReport{}
	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("report.Errors = %v", report.Errors)
	}
	entries, err := os.ReadDir(cfg.ArchiveDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if archive.IsArchiveOf(e.Name(), lcRunID) {
			dir := filepath.Join(cfg.ArchiveDir(), e.Name())
			recs, err := journal.Read(filepath.Join(dir, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			return recs, dir
		}
	}
	t.Fatal("run not archived")
	return nil, ""
}

func TestReapFoldsALeftoverUsageFileBeforeRunReaped(t *testing.T) {
	recs, dir := ruReap(t, `{"persona":"p","input_tokens":5}`, nil)
	var usage, reaped []events.Event
	for _, r := range recs {
		switch r.Event {
		case telemetry.WorkerUsageEvent:
			usage = append(usage, r)
		case events.RunReaped:
			reaped = append(reaped, r)
		}
	}
	if len(usage) != 1 || len(reaped) != 1 {
		t.Fatalf("usage=%d reaped=%d", len(usage), len(reaped))
	}
	if usage[0].Actor != events.ActorScheduler || usage[0].Data["spawn"] != "tok1" {
		t.Fatalf("usage = %+v", usage[0])
	}
	if usage[0].Seq >= reaped[0].Seq {
		t.Fatalf("usage seq %d not before run.reaped %d", usage[0].Seq, reaped[0].Seq)
	}
	if _, err := os.Lstat(filepath.Join(dir, "worker-usage.folded.json")); err != nil {
		t.Fatalf("folded file not archived: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "worker-usage.json")); !os.IsNotExist(err) {
		t.Fatalf("worker-usage.json archived unclaimed (err=%v)", err)
	}
}

func TestReapWithoutAUsageFileAppendsNoUsage(t *testing.T) {
	recs, _ := ruReap(t, "", nil)
	var reaped, archived bool
	for _, r := range recs {
		switch r.Event {
		case telemetry.WorkerUsageEvent:
			t.Fatalf("unexpected worker.usage: %+v", r)
		case events.RunReaped:
			reaped = true
		case events.RunArchived:
			archived = true
		}
	}
	if !reaped || !archived {
		t.Fatalf("run.reaped=%v run.archived=%v, want both in the archived journal", reaped, archived)
	}
}

// A delivered SIGTERM with no usage file and no worker.finished makes reap
// wait the full bound; it is the closeRunPane gate that lets it wait at all.
func TestReapWaitsTheFullBoundForASignalledWorkerThatLeavesNothing(t *testing.T) {
	var calls *[]float64
	recs, _ := ruReap(t, "", func(s *Scheduler) { calls = ruCountingSleep(s, nil) })
	if len(*calls) != usageWaitPolls {
		t.Fatalf("sleeps = %d, want %d", len(*calls), usageWaitPolls)
	}
	for _, r := range recs {
		if r.Event == telemetry.WorkerUsageEvent {
			t.Fatalf("unexpected worker.usage: %+v", r)
		}
	}
}

// The file appearing during the wait stops it early, and the fold still lands
// before run.reaped.
func TestReapStopsWaitingWhenTheUsageFileAppearsAndFoldsBeforeReaped(t *testing.T) {
	var calls *[]float64
	recs, _ := ruReap(t, "", func(s *Scheduler) {
		calls = ruCountingSleep(s, func(n int) {
			if n == 2 {
				p := worker.UsageFilePath(s.Store.JournalPath(lcRunID))
				if err := os.WriteFile(p, []byte(`{"persona":"p"}`), 0o600); err != nil {
					t.Error(err)
				}
			}
		})
	})
	if len(*calls) != 2 {
		t.Fatalf("sleeps = %d, want 2", len(*calls))
	}
	var usageSeq, reapedSeq int64
	for _, r := range recs {
		switch r.Event {
		case telemetry.WorkerUsageEvent:
			usageSeq = r.Seq
		case events.RunReaped:
			reapedSeq = r.Seq
		}
	}
	if usageSeq == 0 || usageSeq >= reapedSeq {
		t.Fatalf("usage seq %d, run.reaped seq %d: want the fold before run.reaped", usageSeq, reapedSeq)
	}
}

// When closeRunPane delivers no SIGTERM nothing is shutting down, so reap
// must not wait at all.
func TestReapDoesNotWaitWhenNoSigtermWasDelivered(t *testing.T) {
	var calls *[]float64
	ruReap(t, "", func(s *Scheduler) {
		s.Tied = func(int64, string) bool { return false }
		calls = ruCountingSleep(s, nil)
	})
	if len(*calls) != 0 {
		t.Fatalf("sleeps = %d, want 0 when closeRunPane returned false", len(*calls))
	}
}

func TestReapEmitsStepSubagentsForTheFoldedUsage(t *testing.T) {
	rec := telemetrytest.Install(t) // before the scheduler: Telemetry defaults to Current
	usage := `{"persona":"p","subagents":[{"workflow":"build","step":"verify","round":1,"arm":"","persona":"verifier","count":3}]}`
	ruReap(t, usage, func(s *Scheduler) {
		if _, err := s.Store.Record(lcRunID, events.WorkerPhase,
			map[string]any{"phase": "build.verify", "detail": "step=tevel-mol-s1 mol=tevel-mol-m1"},
			events.ActorWorker); err != nil {
			t.Fatal(err)
		}
	})
	// The observable counter reports a series' 0 baseline at its first
	// collection and its running total from the second on.
	rec.Collect(t)
	var total float64
	var found bool
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricRunStepSubagents {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					found, total = true, total+float64(p.Value)
				}
			case metricdata.Sum[float64]:
				for _, p := range d.DataPoints {
					found, total = true, total+p.Value
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					found, total = true, total+p.Sum
				}
			case metricdata.Histogram[int64]:
				for _, p := range d.DataPoints {
					found, total = true, total+float64(p.Sum)
				}
			default:
				t.Fatalf("unexpected data type %T", m.Data)
			}
		}
	}
	if !found || total != 3 {
		t.Fatalf("%s found=%v total=%v, want a point of value 3", telemetry.MetricRunStepSubagents, found, total)
	}
}
