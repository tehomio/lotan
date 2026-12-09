// Tests for the forced handoff's worker-usage fold, mirroring reap's in
// reapusage_test.go: a signalled worker's usage file is waited for (bounded)
// and folded before run.released, the session fold and the archive.
package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/worker"
)

// thuForce forces a handoff of the throttled world's live run in one tick
// (its grace long elapsed), after setup has had its say, and returns the
// world and that tick's report. usage, when non-empty, is left as the run's
// worker-usage.json before the tick.
func thuForce(t *testing.T, usage string, setup func(w *world, pane string)) (*world, TickReport) {
	t.Helper()
	w, led, pane := throttledWorld(t)
	if setup != nil {
		setup(w, pane)
	}
	if usage != "" {
		thuWriteUsage(t, w, usage)
	}
	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 60,
		Pending: []throttle.PendingHandoff{{
			RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now.Add(-time.Hour),
		}}}), nil)
	if len(led.forced) != 1 || countKind(report, HandoffForcedKind) != 1 {
		t.Fatalf("fixture: not forced: forced=%v actions=%v errors=%v", led.forced, report.Actions, report.Errors)
	}
	for _, e := range report.Errors {
		if strings.Contains(e, "usage") {
			t.Fatalf("usage error: %v", report.Errors)
		}
	}
	return w, report
}

func thuWriteUsage(t *testing.T, w *world, body string) {
	t.Helper()
	p := worker.UsageFilePath(w.Store.JournalPath(headlessBead))
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// thuSeqs returns the seq of the run's worker.usage events and its
// run.released in the archived journal.
func thuSeqs(t *testing.T, w *world) (usage []events.Event, releasedSeq int64) {
	t.Helper()
	for _, r := range archivedJournal(t, w, headlessBead) {
		switch r.Event {
		case telemetry.WorkerUsageEvent:
			usage = append(usage, r)
		case events.RunReleased:
			releasedSeq = r.Seq
		}
	}
	if releasedSeq == 0 {
		t.Fatal("no run.released in the archived journal")
	}
	return usage, releasedSeq
}

func thuArchiveDir(t *testing.T, w *world) string {
	t.Helper()
	entries, err := os.ReadDir(w.S.Config.ArchiveDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), headlessBead+"-") {
			return filepath.Join(w.S.Config.ArchiveDir(), e.Name())
		}
	}
	t.Fatal("run not archived")
	return ""
}

func TestForcedHandoffFoldsALeftoverUsageFileBeforeRunReleased(t *testing.T) {
	var spawn string
	w, _ := thuForce(t, `{"persona":"p","input_tokens":5}`, func(w *world, _ string) {
		spawn = w.run(headlessBead).SpawnToken
	})
	if spawn == "" {
		t.Fatal("fixture: run has no spawn token")
	}
	usage, released := thuSeqs(t, w)
	if len(usage) != 1 {
		t.Fatalf("worker.usage = %d, want 1", len(usage))
	}
	if usage[0].Actor != events.ActorScheduler || usage[0].Data["spawn"] != spawn ||
		usage[0].Data["persona"] != "p" {
		t.Fatalf("usage = %+v", usage[0])
	}
	if usage[0].Seq >= released {
		t.Fatalf("usage seq %d not before run.released %d", usage[0].Seq, released)
	}
	dir := thuArchiveDir(t, w)
	if _, err := os.Lstat(filepath.Join(dir, "worker-usage.folded.json")); err != nil {
		t.Fatalf("folded file not archived: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "worker-usage.json")); !os.IsNotExist(err) {
		t.Fatalf("worker-usage.json archived unclaimed (err=%v)", err)
	}
}

func TestForcedHandoffWithoutAUsageFileAppendsNoUsage(t *testing.T) {
	w, _ := thuForce(t, "", nil)
	if usage, _ := thuSeqs(t, w); len(usage) != 0 {
		t.Fatalf("unexpected worker.usage: %+v", usage)
	}
}

// A delivered SIGTERM with no usage file and no worker.finished makes the
// handoff wait the full bound.
func TestForcedHandoffWaitsTheFullBoundForASignalledWorkerThatLeavesNothing(t *testing.T) {
	var calls *[]float64
	w, _ := thuForce(t, "", func(w *world, _ string) { calls = ruCountingSleep(w.S, nil) })
	if len(w.terminated()) != 1 {
		t.Fatalf("fixture: SIGTERM not delivered: %v", w.terminated())
	}
	if len(*calls) != usageWaitPolls {
		t.Fatalf("sleeps = %d, want %d", len(*calls), usageWaitPolls)
	}
}

// The file appearing during the wait stops it early, and the fold still lands
// before run.released.
func TestForcedHandoffStopsWaitingWhenTheUsageFileAppearsAndFoldsBeforeReleased(t *testing.T) {
	var calls *[]float64
	w, _ := thuForce(t, "", func(w *world, _ string) {
		calls = ruCountingSleep(w.S, func(n int) {
			if n == 2 {
				thuWriteUsage(t, w, `{"persona":"p"}`)
			}
		})
	})
	if len(*calls) != 2 {
		t.Fatalf("sleeps = %d, want 2", len(*calls))
	}
	usage, released := thuSeqs(t, w)
	if len(usage) != 1 || usage[0].Seq >= released {
		t.Fatalf("usage = %+v, run.released seq %d: want one fold before run.released", usage, released)
	}
}

// A pane already gone takes no SIGTERM, so nothing is shutting down and the
// handoff does not wait — but a usage file the worker left is still folded.
func TestForcedHandoffOfAGonePaneDoesNotWaitButStillFolds(t *testing.T) {
	var calls *[]float64
	w, _ := thuForce(t, `{"persona":"p"}`, func(w *world, pane string) {
		w.Zellij.RemovePane(pane)
		calls = ruCountingSleep(w.S, nil)
	})
	if len(w.terminated()) != 0 {
		t.Fatalf("fixture: a gone pane was signalled: %v", w.terminated())
	}
	if len(*calls) != 0 {
		t.Fatalf("sleeps = %d, want 0 when no SIGTERM was delivered", len(*calls))
	}
	if usage, released := thuSeqs(t, w); len(usage) != 1 || usage[0].Seq >= released {
		t.Fatalf("usage = %+v, run.released seq %d", usage, released)
	}
}

func TestForcedHandoffEmitsStepSubagentsForTheFoldedUsage(t *testing.T) {
	rec := telemetrytest.Install(t) // before the world: Telemetry defaults to Current
	usage := `{"persona":"p","subagents":[{"workflow":"build","step":"verify","round":1,"arm":"","persona":"verifier","count":3}]}`
	thuForce(t, usage, func(w *world, _ string) {
		w.record(headlessBead, events.WorkerPhase,
			map[string]any{"phase": "build.verify", "detail": "step=tevel-mol-s1 mol=tevel-mol-m1"},
			events.ActorWorker)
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
			default:
				t.Fatalf("unexpected data type %T", m.Data)
			}
		}
	}
	if !found || total != 3 {
		t.Fatalf("%s found=%v total=%v, want a point of value 3", telemetry.MetricRunStepSubagents, found, total)
	}
}
