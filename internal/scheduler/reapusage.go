package scheduler

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/worker"
)

// Bounds of the wait reap and a forced handoff make for a signalled worker's
// usage file: pi writes it early in its shutdown, before a flush that can
// take seconds, so the file usually appears within tens of milliseconds of
// the SIGTERM, though that is not guaranteed. The wait is bounded per
// signalled run: usageWaitPolls polls of usageWaitPollSeconds each.
const (
	usageWaitPollSeconds = 0.1
	usageWaitPolls       = 30
)

// awaitWorkerUsage waits, at most usageWaitPolls polls of usageWaitPollSeconds,
// for a just-signalled run's worker to either leave its usage file or finish
// (worker.finished / worker.failed stamped with run.SpawnToken — the wrapper
// has then folded the file itself). A run with no spawn token is not waited
// for. Never fails; the fold that follows copes with whatever it finds.
func (s *Scheduler) awaitWorkerUsage(run model.RunState) {
	if run.SpawnToken == "" {
		return
	}
	journalPath := s.Store.JournalPath(run.RunID)
	usagePath := worker.UsageFilePath(journalPath)
	sleep := s.Sleep
	if sleep == nil {
		sleep = realSleep
	}
	for range usageWaitPolls {
		if _, err := os.Lstat(usagePath); err == nil {
			return
		}
		if workerFinished(journalPath, run.SpawnToken) {
			return
		}
		sleep(usageWaitPollSeconds)
	}
}

// workerFinished reports whether the journal holds a worker.finished or
// worker.failed for spawn. An unreadable journal reports true: waiting on
// it cannot succeed.
func workerFinished(journalPath, spawn string) bool {
	records, err := journal.Read(journalPath)
	if err != nil {
		return true
	}
	for _, r := range records {
		if (r.Event == events.WorkerFinished || r.Event == events.WorkerFailed) && recordSpawn(r) == spawn {
			return true
		}
	}
	return false
}

// recordSpawn is a record's data["spawn"] when it is a string, else "".
func recordSpawn(r events.Event) string {
	v, _ := r.Data["spawn"].(string)
	return v
}

// foldLeftoverUsage turns a usage file the run's worker left unfolded into
// the one worker.usage event the wrapper would have written (data = the
// file's object, spawn = run.SpawnToken, actor scheduler). It is skipped
// when the journal already holds a worker.usage for that spawn (a wrapper
// that predates the claim folded it), and the file is claimed with
// worker.ClaimUsageFile, so it and a wrapper still exiting cannot both fold
// it. Telemetry is never fatal: every failure is one report.Errors entry.
func (s *Scheduler) foldLeftoverUsage(run model.RunState, report *TickReport) {
	journalPath := s.Store.JournalPath(run.RunID)
	records, err := journal.Read(journalPath)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: could not read the journal to fold its usage file: %v", run.RunID, err))
		return
	}
	for _, r := range records {
		if r.Event == telemetry.WorkerUsageEvent && recordSpawn(r) == run.SpawnToken {
			return
		}
	}
	data, err := worker.ClaimUsageFile(journalPath)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: ignored usage file: %v", run.RunID, err))
		return
	}
	data["spawn"] = run.SpawnToken
	if _, err := s.Store.Record(run.RunID, telemetry.WorkerUsageEvent, data, events.ActorScheduler); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not record its usage file: %v", run.RunID, err))
	}
}
