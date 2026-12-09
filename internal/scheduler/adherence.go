package scheduler

import (
	"github.com/tehomio/lotan/internal/adherence"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
)

// ReadAdherence scores runID from the journals alone and returns the score
// with the run's own journal records (the records are what the read surface
// prints persona, model and effort attribution from).
//
// It is the one place the score's two inputs are gathered, for both
// requirements: "Orchestration adherence score is recorded on the run
// summary" (journalRunSummary) and "Orchestration adherence is readable for a
// run with no summary" (`shachar adherence`). The run's own journal supplies
// its position reports, worker.usage and verbs; the scheduler run's journal
// (config.SchedulerRunID) supplies the molecule.poured declarations, which are
// keyed by poured_by and never written to the pouring run's journal.
//
// It only reads: journal.Read of a missing journal yields nothing and
// creates nothing, so a run id with no journal scores as the empty run and
// the returned records are empty.
func ReadAdherence(st *store.Store, runID string) (adherence.Components, []events.Event, error) {
	runRecords, err := journal.Read(st.JournalPath(runID))
	if err != nil {
		return adherence.Components{}, nil, err
	}
	schedulerRecords, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		return adherence.Components{}, nil, err
	}
	return adherence.Score(runRecords, schedulerRecords, runID), runRecords, nil
}

// adherenceRecords reads the run's journal and the scheduler run's journal and
// returns adherence.Score of them, the value journalRunSummary records under
// run.summary's `adherence` key.
func adherenceRecords(st *store.Store, runID string) (adherence.Components, error) {
	score, _, err := ReadAdherence(st, runID)
	return score, err
}
