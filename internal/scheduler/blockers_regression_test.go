package scheduler

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
)

type cliBlockerBeads struct {
	*beads.Fake
	cli *beads.CLI
}

func (b *cliBlockerBeads) Blockers(id string) ([]string, error) { return b.cli.Blockers(id) }
func (b *cliBlockerBeads) Show(id string) (beads.Record, error) { return b.cli.Show(id) }

func TestTickKeepsReportedResearchBlockerUntilClosed(t *testing.T) {
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil
	w.record(config.SchedulerRunID, events.MoleculePoured, map[string]any{"root": "tevel-mol-research", "beads": []string{"tevel-b1"}}, events.ActorWorker)
	w.record("tevel-a1", events.RunBlocked, map[string]any{"blocked_by": []string{"tevel-b1"}, "reason": "awaiting research"}, events.ActorWorker)
	w.Zellij.RemovePane(w.workerPanes(worldSlavesTab)[0].PaneID)
	runner := &process.RecordingRunner{}
	w.S.Beads = &cliBlockerBeads{Fake: w.Beads, cli: beads.NewCLI(runner, "")}
	argv := []string{"bd", "show", "--json", "--", "tevel-a1"}
	runner.Register(argv, `[{"id":"tevel-a1","status":"in_progress","dependencies":[{"id":"tevel-b1","status":"in_progress","dependency_type":"blocks"}]}]`, 0)
	report := w.tick()
	if hasAction(report, "revived") || !w.run("tevel-a1").Parked() {
		t.Fatalf("nonclosed blocker did not retain parking: %+v", report.Actions)
	}
	runner.Register(argv, "unreadable", 0)
	report = w.tick()
	if hasAction(report, "revived") || !w.run("tevel-a1").Parked() || len(report.Errors) == 0 {
		t.Fatalf("unreadable tracker did not fail closed: %+v errors=%v", report.Actions, report.Errors)
	}
	runner.Register(argv, `[{"id":"tevel-a1","status":"in_progress","dependencies":[{"id":"tevel-b1","status":"closed","dependency_type":"blocks"}]}]`, 0)
	report = w.tick()
	if !hasAction(report, "revived") || w.run("tevel-a1").Blocked {
		t.Fatalf("closed blocker did not permit revival: %+v errors=%v", report.Actions, report.Errors)
	}
}

func TestRefreshBlockersRetainsBlockWhenBeadStatusIsBlockedWithoutBlocksDeps(t *testing.T) {
	s, st, zf, bf, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 900
	s.Config.Stall.FirstReportGraceSeconds = 180
	s.Config.Stall.SettleSeconds = 1
	s.Sleep = func(float64) {}

	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, "tevel-a1")
	seedSpawned(t, st, "tevel-a1", "rust", paneID, tabID)
	seedWorkerStarted(t, st, "tevel-a1")
	if _, err := st.Record("tevel-a1", events.RunBlocked, map[string]any{
		"blocked_by": []string{"tevel-epic"},
		"reason":     "waiting on external rollout",
	}, events.ActorWorker); err != nil {
		t.Fatalf("record run.blocked: %v", err)
	}

	runner := &process.RecordingRunner{}
	s.Beads = &cliBlockerBeads{Fake: bf, cli: beads.NewCLI(runner, "")}
	argv := []string{"bd", "show", "--json", "--", "tevel-a1"}
	runner.Register(argv, `[{"id":"tevel-a1","status":"blocked","parent":"tevel-epic","dependencies":[{"id":"tevel-epic","status":"open","dependency_type":"parent-child"}]}]`, 0)

	report := &TickReport{}
	if err := s.refreshBlockers(loadBoard(t, st), report); err != nil {
		t.Fatalf("refreshBlockers: %v", err)
	}
	if hasAction(*report, "unblocked") {
		t.Fatalf("refreshBlockers retracted block on status=blocked bead: %+v", report.Actions)
	}
	run := loadBoard(t, st).Runs["tevel-a1"]
	if !run.Blocked {
		t.Fatalf("expected run.Blocked to remain true when bd status=blocked")
	}
	if why := StallSupersededBy(run); why == "" {
		t.Fatalf("expected StallSupersededBy to exempt blocked run")
	}

	// Advance well past stall grace with an unchanged lingering pane; stall
	// detection must still honour run.Blocked and never emit run.stalled.
	clock.advance(1000 * time.Second)
	stallReport := &TickReport{}
	if err := s.checkStalledPanes(loadBoard(t, st), multiplexer.Snapshot{}, nil, stallReport); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	if stalledAction(stallReport) || loadBoard(t, st).Runs["tevel-a1"].Stalled {
		t.Fatalf("blocked run was falsely marked stalled: %+v", stallReport.Actions)
	}

	// Once bd status is no longer blocked and there are still zero blocks deps,
	// existing auto-retraction behaviour resumes.
	runner.Register(argv, `[{"id":"tevel-a1","status":"in_progress","parent":"tevel-epic","dependencies":[{"id":"tevel-epic","status":"open","dependency_type":"parent-child"}]}]`, 0)
	retractReport := &TickReport{}
	if err := s.refreshBlockers(loadBoard(t, st), retractReport); err != nil {
		t.Fatalf("refreshBlockers after unblock: %v", err)
	}
	if !hasAction(*retractReport, "unblocked") || loadBoard(t, st).Runs["tevel-a1"].Blocked {
		t.Fatalf("expected auto-retraction once status!=blocked: %+v", retractReport.Actions)
	}
}
