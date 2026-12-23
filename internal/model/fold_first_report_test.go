package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

func TestWorkerUsageEventSpellingMatchesTelemetry(t *testing.T) {
	if workerUsageEvent != telemetry.WorkerUsageEvent {
		t.Fatalf("workerUsageEvent = %q, telemetry.WorkerUsageEvent = %q", workerUsageEvent, telemetry.WorkerUsageEvent)
	}
}

func spawnedWithWrapper(extra ...events.Event) []events.Event {
	base := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_1", "tab_id": 1}),
		workerEvt(events.WorkerStarted, nil),
	}
	return append(base, extra...)
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Worker sandbox event
func TestAwaitingFirstReportOnlyWrapperEventsKeepIt(t *testing.T) {
	if !Replay("tevel-a1", spawnedWithWrapper()).AwaitingFirstReport {
		t.Fatal("spawn + worker.started should be awaiting the first report")
	}
	for _, name := range []string{events.WorkerLimits, events.WorkerSandbox, workerUsageEvent, events.WorkerFinished, events.WorkerFailed} {
		if !Replay("tevel-a1", spawnedWithWrapper(workerEvt(name, nil))).AwaitingFirstReport {
			t.Errorf("%s ended the wait; it is a wrapper-only event", name)
		}
	}
	// A scheduler-actored event is not the agent speaking.
	for _, name := range []string{events.RunPRState, events.RunBriefed} {
		if !Replay("tevel-a1", spawnedWithWrapper(evt(name, nil))).AwaitingFirstReport {
			t.Errorf("scheduler-actored %s ended the wait", name)
		}
	}
}

func TestAwaitingFirstReportEndsOnAnyAgentEvent(t *testing.T) {
	for _, name := range []string{events.WorkerPhase, events.WorkerPR, events.RunBlocked, events.InputRequested} {
		if Replay("tevel-a1", spawnedWithWrapper(workerEvt(name, nil))).AwaitingFirstReport {
			t.Errorf("%s from the agent should end the wait", name)
		}
	}
}

func TestAwaitingFirstReportRevivedAgainAndAdoptionClears(t *testing.T) {
	reported := spawnedWithWrapper(workerEvt(events.WorkerPhase, nil))
	revived := append(append([]events.Event{}, reported...), evt(events.RunRevived, d{"pane_id": "terminal_2", "tab_id": 1}))
	if !Replay("tevel-a1", revived).AwaitingFirstReport {
		t.Error("revive should await a first report again")
	}
	adopted := append(append([]events.Event{}, spawnedWithWrapper()...), evt(events.RunAdopted, d{"pane_id": "terminal_2", "tab_id": 1}))
	if Replay("tevel-a1", adopted).AwaitingFirstReport {
		t.Error("adoption should clear the wait")
	}
}

func TestAwaitingFirstReportEndsOnAWorkerEventWithNoTimestamp(t *testing.T) {
	// The TS guard protects LastWorkerEventTS only; the agent still spoke.
	untimed := tsEvt(events.WorkerPhase, events.ActorWorker, "", d{"phase": "build"})
	state := Replay("tevel-a1", spawnedWithWrapper(untimed))
	if state.AwaitingFirstReport {
		t.Error("an untimestamped agent event should still end the wait")
	}
	if state.LastWorkerEventTS != foldTS {
		t.Errorf("LastWorkerEventTS = %q, want the wrapper's %q kept", state.LastWorkerEventTS, foldTS)
	}
}

func TestAwaitingFirstReportEndsOnAnAgentEventWithNoFoldHandler(t *testing.T) {
	// A worker-actored name this scheduler has never heard of is not a
	// wrapper-only event, so it is the agent speaking: the exclusion list's
	// direction is what makes an unknown name end the wait.
	const future = "worker.future_report"
	if _, ok := foldHandlers[future]; ok {
		t.Fatalf("setup: %s has a fold handler", future)
	}
	if Replay("tevel-a1", spawnedWithWrapper(workerEvt(future, nil))).AwaitingFirstReport {
		t.Errorf("%s from the agent should end the wait", future)
	}
}

func TestAwaitingFirstReportSurvivesAStallAndResetsOnRevive(t *testing.T) {
	// A run.stalled is the scheduler's own inference, not the agent speaking.
	stalled := spawnedWithWrapper(evt(events.RunStalled, d{"reason": "quiet"}))
	if !Replay("tevel-a1", stalled).AwaitingFirstReport {
		t.Error("a scheduler-actored run.stalled ended the wait")
	}
	// spawn -> report -> run.stalled -> run.revived: the revived pane's new
	// wrapper owes a first report of its own.
	reportedThenStalled := spawnedWithWrapper(
		workerEvt(events.WorkerPhase, nil),
		evt(events.RunStalled, d{"reason": "quiet"}),
	)
	if Replay("tevel-a1", reportedThenStalled).AwaitingFirstReport {
		t.Fatal("setup: the agent's report should have ended the wait")
	}
	revived := append(append([]events.Event{}, reportedThenStalled...), evt(events.RunRevived, d{"pane_id": "terminal_2", "tab_id": 1}))
	if !Replay("tevel-a1", revived).AwaitingFirstReport {
		t.Error("revive after a stall should await a first report again")
	}
}
