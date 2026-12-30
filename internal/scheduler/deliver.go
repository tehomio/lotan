package scheduler

import (
	"syscall"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/worker"
)

// Steer kinds name which scheduler phase sent a message to an ACP worker.
const (
	steerKindBrief   = "brief"
	steerKindRefresh = "refresh"
	steerKindReview  = "review"
	steerKindHandoff = "handoff"
)

// acpPIDAlive reports whether pid names a live process of this user (the
// worker runs as the scheduler's user, so EPERM means a reused pid). A
// variable so tests can stand in for the process table.
var acpPIDAlive = func(pid int) bool {
	if pid <= 1 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

// deliverPaneMessage sends one scheduler message to run's worker.
//
// A run whose <RunDir>/worker-acp.json marker is live (valid schema, the
// run's spawn token when it has one, a live pid) is an ACP worker: its pane
// shows a stream, not an agent's input line, so the message is written as an
// atomic 0600 steer-*.json that the worker claims and steers into the
// session. kind names the sending phase. Every other run is typed into
// paneID with Mux.WriteChars exactly as before.
//
// A steer file that cannot be written is a scheduler-family error, so every
// site treats it like a pane that went away. It never falls back to typing:
// keystrokes would land in the ACP worker's stream pane, not the agent.
func (s *Scheduler) deliverPaneMessage(run model.RunState, paneID, kind, text string) error {
	runDir := s.Config.RunDir(run.RunID)
	if !acpWorkerLive(runDir, run.SpawnToken) {
		return s.Mux.WriteChars(paneID, text)
	}
	if _, err := worker.WriteSteerFile(runDir, kind, text); err != nil {
		return errs.Wrap(errs.KindScheduler, err, "could not write a steer file for %s", run.RunID)
	}
	return nil
}

// acpWorkerLive reports whether runDir holds the marker of a live ACP worker
// session for spawnToken (any spawn when the run has no token).
func acpWorkerLive(runDir, spawnToken string) bool {
	if runDir == "" {
		return false
	}
	marker, err := worker.ReadACPMarker(runDir)
	if err != nil {
		return false
	}
	if spawnToken != "" && marker.Spawn != spawnToken {
		return false
	}
	return acpPIDAlive(marker.PID)
}
