package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

// firstReportPass runs one checkStalledPanes pass against the board as stored.
func firstReportPass(t *testing.T, s *Scheduler, st *store.Store) *TickReport {
	t.Helper()
	report := &TickReport{}
	if err := s.checkStalledPanes(loadBoard(t, st), multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	return report
}

func stalledAction(report *TickReport) bool {
	for _, a := range report.Actions {
		if a.Kind == "stalled" {
			return true
		}
	}
	return false
}

// firstReportWorld is a spawned run whose wrapper has started, under the
// grace 900 / first-report 180 / settle 1 configuration.
func firstReportWorld(t *testing.T) (*Scheduler, *store.Store, *zellij.Fake, *watchClock, string) {
	t.Helper()
	s, st, zf, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 900
	s.Config.Stall.FirstReportGraceSeconds = 180
	s.Config.Stall.SettleSeconds = 1
	s.Sleep = func(float64) {}
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	return s, st, zf, clock, paneID
}

func TestFirstReportGraceStallsAtTheShorterGraceAndPinsTheReason(t *testing.T) {
	s, st, zf, clock, _ := firstReportWorld(t)
	clock.advance(180 * time.Second)
	report := firstReportPass(t, s, st)

	if !stalledAction(report) {
		t.Fatalf("no stalled action: %+v", report.Actions)
	}
	want := fmt.Sprintf(firstReportStallReason, 180, "1")
	if got := loadBoard(t, st).Runs["tevel-a1"].StalledReason; got != want {
		t.Errorf("StalledReason = %q, want %q", got, want)
	}
	const pinned = "its agent has reported nothing since the pane started (quiet 180s) and the screen " +
		"did not change over 1s — it may be waiting at a harness prompt, such as project trust"
	if want != pinned {
		t.Errorf("reason spelling drifted: %q", want)
	}
	if len(zf.Dumped) == 0 {
		t.Error("expected the pane to be dumped")
	}
}

func TestFirstReportGraceJustUnderDoesNothing(t *testing.T) {
	s, st, zf, clock, _ := firstReportWorld(t)
	clock.advance(179*time.Second + 999*time.Millisecond)
	report := firstReportPass(t, s, st)
	if len(zf.Dumped) != 0 || stalledAction(report) {
		t.Errorf("dumped=%v actions=%+v, want nothing", zf.Dumped, report.Actions)
	}
}

func TestFirstReportGraceEndsWithTheAgentsFirstReport(t *testing.T) {
	s, st, zf, clock, _ := firstReportWorld(t)
	mustRecord(t, st, "tevel-a1", events.WorkerPhase, map[string]any{"phase": "build"}, events.ActorWorker)
	clock.advance(180 * time.Second)
	report := firstReportPass(t, s, st)
	if len(zf.Dumped) != 0 || stalledAction(report) {
		t.Fatalf("a reported agent was a candidate at 180s: dumped=%v", zf.Dumped)
	}
	clock.advance(720 * time.Second)
	report = firstReportPass(t, s, st)
	if !stalledAction(report) {
		t.Fatal("expected a stall at the normal grace")
	}
	want := "nothing journalled for 900s and the screen did not change over 1s"
	if got := loadBoard(t, st).Runs["tevel-a1"].StalledReason; got != want {
		t.Errorf("StalledReason = %q, want %q", got, want)
	}
}

func TestFirstReportGraceIgnoresARepaintingScreen(t *testing.T) {
	s, st, zf, clock, paneID := firstReportWorld(t)
	zf.Screens[paneID] = []string{"frame one", "frame two"}
	clock.advance(300 * time.Second)
	report := firstReportPass(t, s, st)
	if stalledAction(report) || loadBoard(t, st).Runs["tevel-a1"].Stalled {
		t.Errorf("a repainting pane was stalled: %+v", report.Actions)
	}
}

func TestFirstReportGraceNeverLengthensOrDisablesTheCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first float64
	}{{"zero", 0}, {"negative", -1}, {"above grace", 1000}} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, zf, clock, _ := firstReportWorld(t)
			s.Config.Stall.FirstReportGraceSeconds = tc.first
			clock.advance(180 * time.Second)
			if report := firstReportPass(t, s, st); len(zf.Dumped) != 0 || stalledAction(report) {
				t.Fatalf("judged before the normal grace: dumped=%v", zf.Dumped)
			}
			clock.advance(720 * time.Second)
			if report := firstReportPass(t, s, st); !stalledAction(report) {
				t.Fatal("expected a stall at 900s")
			}
		})
	}
}

func TestFirstReportGraceOffWhenTheCheckIsOff(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(s *Scheduler)
	}{
		{"disabled", func(s *Scheduler) { s.Config.Stall.Enabled = false }},
		{"grace zero", func(s *Scheduler) { s.Config.Stall.GraceSeconds = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, zf, clock, _ := firstReportWorld(t)
			tc.edit(s)
			clock.advance(2000 * time.Second)
			if report := firstReportPass(t, s, st); len(zf.Dumped) != 0 || stalledAction(report) {
				t.Fatalf("check is off but dumped=%v", zf.Dumped)
			}
		})
	}
}

func TestFirstReportGraceNeverAppliesToAnAdoptedPane(t *testing.T) {
	s, st, zf, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 900
	s.Config.Stall.FirstReportGraceSeconds = 180
	s.Config.Stall.SettleSeconds = 1
	s.Sleep = func(float64) {}
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	mustRecord(t, st, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1", "domain": "rust"}, events.ActorScheduler)
	mustRecord(t, st, "tevel-a1", events.RunAdopted, map[string]any{"pane_id": paneID, "tab_id": tabID}, events.ActorScheduler)
	seedWorkerStarted(t, st, "tevel-a1")
	clock.advance(300 * time.Second)
	if report := firstReportPass(t, s, st); len(zf.Dumped) != 0 || stalledAction(report) {
		t.Fatalf("adopted pane judged on the first-report grace: dumped=%v", zf.Dumped)
	}
}

func TestFirstReportGraceNeverAppliesOnceTheWrapperExited(t *testing.T) {
	// worker.finished sets ExitCode and worker.failed sets Failure: each is one
	// half of WorkerExited, so each must keep the run off the shorter grace.
	for _, tc := range []struct {
		event string
		data  map[string]any
	}{
		{events.WorkerFinished, map[string]any{"exit_code": 0}},
		{events.WorkerFailed, map[string]any{"error": "agent died"}},
	} {
		t.Run(tc.event, func(t *testing.T) {
			s, st, zf, clock, _ := firstReportWorld(t)
			mustRecord(t, st, "tevel-a1", tc.event, tc.data, events.ActorWorker)
			if !loadBoard(t, st).Runs["tevel-a1"].WorkerExited() {
				t.Fatalf("setup: %s did not mark the wrapper exited", tc.event)
			}
			clock.advance(300 * time.Second)
			if report := firstReportPass(t, s, st); len(zf.Dumped) != 0 || stalledAction(report) {
				t.Fatalf("exited wrapper judged early: dumped=%v", zf.Dumped)
			}
		})
	}
}

func TestFirstReportStallRetractsOnTheFirstReport(t *testing.T) {
	s, st, _, clock, _ := firstReportWorld(t)
	clock.advance(180 * time.Second)
	firstReportPass(t, s, st)
	if !loadBoard(t, st).Runs["tevel-a1"].Stalled {
		t.Fatal("setup: expected a stall")
	}
	mustRecord(t, st, "tevel-a1", events.WorkerPhase, map[string]any{"phase": "build"}, events.ActorWorker)
	report := firstReportPass(t, s, st)
	var reason string
	for _, a := range report.Actions {
		if a.Kind == "unstalled" {
			reason = a.Detail
		}
	}
	if reason != "its agent journalled an event" {
		t.Errorf("unstalled reason = %q (actions %+v)", reason, report.Actions)
	}
}
