package scheduler

import (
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
