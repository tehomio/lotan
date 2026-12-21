package scheduler

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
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
	s, st, zf, bf, _, _ := newWatchScheduler(t)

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
	if !loadBoard(t, st).Runs["tevel-a1"].Blocked {
		t.Fatalf("expected run.Blocked to remain true when bd status=blocked")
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

// statusBlockWorld spawns tevel-a1 through a real tick and then removes it from
// the ready batch, so later ticks only refresh and park it.
func statusBlockWorld(t *testing.T) *world {
	t.Helper()
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil
	if run := w.run("tevel-a1"); !run.HoldsSlot() || run.Blocked {
		t.Fatalf("fixture run not live and unblocked: %+v", run)
	}
	return w
}

func TestRefreshBlockersParksActiveRunWhenBeadStatusBecomesBlocked(t *testing.T) {
	w := statusBlockWorld(t)
	w.Beads.Statuses["tevel-a1"] = beads.StatusBlocked

	report := w.tick()
	run := w.run("tevel-a1")
	if !run.Blocked || run.BlockedReason != bdStatusBlockedReason || len(run.BlockedBy) != 0 {
		t.Fatalf("status=blocked did not journal the status-derived block: %+v actions=%+v", run, report.Actions)
	}
	if run.BlockedSource != events.ActorScheduler {
		t.Fatalf("block source = %q, want scheduler", run.BlockedSource)
	}
	if got := w.Beads.Statuses["tevel-a1"]; got != beads.StatusBlocked {
		t.Fatalf("bd status mutated to %q", got)
	}
	if len(w.workerPanes(worldSlavesTab)) != 0 {
		t.Fatalf("parkRuns did not cull the pane of the blocked run")
	}
	w.tick()
	if run := w.run("tevel-a1"); !run.Parked() || run.HoldsSlot() {
		t.Fatalf("blocked run still holds a slot: %+v", run)
	}
}

func TestRefreshBlockersRetractsOnlyStatusDerivedBlock(t *testing.T) {
	w := statusBlockWorld(t)
	w.Beads.Statuses["tevel-a1"] = beads.StatusBlocked
	w.tick()
	w.tick()

	// Still status=blocked: the status-derived block must stand.
	w.tick()
	if !w.run("tevel-a1").Blocked {
		t.Fatalf("status-derived block retracted while bd status is still blocked")
	}

	w.Beads.Statuses["tevel-a1"] = beads.StatusOpen
	report := w.tick()
	if w.run("tevel-a1").Blocked || !hasAction(report, "unblocked") {
		t.Fatalf("status-derived block not retracted once bd status is workable: %+v", report.Actions)
	}
}

func TestRefreshBlockersLeavesCustomReasonOnlyBlockAlone(t *testing.T) {
	w := statusBlockWorld(t)
	w.record("tevel-a1", events.RunBlocked, map[string]any{"reason": "waiting on a person"}, events.ActorWorker)

	// Not blocked in bd: a custom reason-only block is not ours to retract.
	w.tick()
	run := w.run("tevel-a1")
	if !run.Blocked || run.BlockedReason != "waiting on a person" {
		t.Fatalf("custom reason-only block was altered: %+v", run)
	}

	// bd status=blocked on an already-blocked run must not overwrite the reason.
	w.Beads.Statuses["tevel-a1"] = beads.StatusBlocked
	w.tick()
	if run := w.run("tevel-a1"); run.BlockedReason != "waiting on a person" {
		t.Fatalf("custom reason overwritten: %+v", run)
	}
	w.Beads.Statuses["tevel-a1"] = beads.StatusOpen
	w.tick()
	if run := w.run("tevel-a1"); !run.Blocked || run.BlockedReason != "waiting on a person" {
		t.Fatalf("custom reason-only block retracted: %+v", run)
	}
}

func TestRefreshBlockersDoesNotReviveStatusDerivedParkOnNonWorkableBead(t *testing.T) {
	for _, status := range []string{beads.StatusClosed, "deferred"} {
		t.Run(status, func(t *testing.T) {
			w := statusBlockWorld(t)
			w.Beads.Statuses["tevel-a1"] = beads.StatusBlocked
			w.tick()
			w.tick()
			if run := w.run("tevel-a1"); !run.Blocked || !run.Parked() {
				t.Fatalf("fixture: status-derived park did not stand: %+v", run)
			}

			// Neither status is workable: the block must not be retracted, or
			// Phase 3 would respawn a pane onto a bead bd no longer offers.
			w.Beads.Statuses["tevel-a1"] = status
			report := w.tick()
			if hasAction(report, "revived") || hasAction(report, "unblocked") || len(w.workerPanes(worldSlavesTab)) != 0 {
				t.Fatalf("status=%s unblocked or revived the parked run: actions=%+v", status, report.Actions)
			}
			if status != beads.StatusClosed {
				if run := w.run("tevel-a1"); !run.Blocked || !run.Parked() {
					t.Fatalf("status=%s released the parked run: %+v", status, run)
				}
			}
		})
	}
}

func TestStatusDerivedParkIsNotAStrandGate(t *testing.T) {
	w := statusBlockWorld(t)
	w.Beads.Statuses["tevel-a1"] = beads.StatusBlocked
	w.tick()
	w.tick()

	run := w.run("tevel-a1")
	if run.HumanGate == nil || run.HumanGate.Kind == GateKindStrand ||
		strings.Contains(run.HumanGate.Action, " release ") || !strings.Contains(run.HumanGate.Action, "bd update tevel-a1 --status in_progress") {
		t.Fatalf("status-derived park carries a strand/release gate: %+v", run.HumanGate)
	}
	for _, comment := range w.Beads.Comments["tevel-a1"] {
		if strings.Contains(comment, " release ") || strings.Contains(comment, "blocked --run") {
			t.Fatalf("park comment tells the person to release/clear: %q", comment)
		}
	}
	if comments := strings.Join(w.Beads.Comments["tevel-a1"], "\n"); !strings.Contains(comments, "bd update tevel-a1 --status in_progress") {
		t.Fatalf("park comment lacks the bd resume instruction: %q", comments)
	}
}

func TestRefreshBlockersRetractsStatusDerivedBlockOnOffWorkflowClearedRun(t *testing.T) {
	w := statusBlockWorld(t)
	// A person once cleared an off-workflow hold (OffWorkflowParked never clears) ...
	w.record("tevel-a1", events.RunBlocked, map[string]any{events.RunBlockedOffWorkflowKey: true, "reason": "off-workflow"}, events.ActorScheduler)
	w.record("tevel-a1", events.RunUnblocked, map[string]any{"reason": "cleared"}, events.ActorHuman)
	if run := w.run("tevel-a1"); run.Blocked || !run.OffWorkflowParked {
		t.Fatalf("fixture: want cleared off-workflow run, got Blocked=%v OffWorkflowParked=%v", run.Blocked, run.OffWorkflowParked)
	}

	// ... then bd reports blocked: the status-derived block is not an off-workflow hold.
	w.Beads.Statuses["tevel-a1"] = beads.StatusBlocked
	w.tick()
	run := w.run("tevel-a1")
	if !run.Blocked || run.BlockedReason != "bd status is blocked" || len(run.BlockedBy) != 0 {
		t.Fatalf("status block on an off-workflow-cleared run: Blocked=%v reason=%q blocked_by=%v", run.Blocked, run.BlockedReason, run.BlockedBy)
	}

	w.Beads.Statuses["tevel-a1"] = beads.StatusOpen
	report := w.tick()
	if w.run("tevel-a1").Blocked || !hasAction(report, "unblocked") {
		t.Fatalf("status-derived block not retracted once bd returned to open: %+v", report.Actions)
	}
}
