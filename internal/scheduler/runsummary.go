package scheduler

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/store"
)

const (
	formulaBuild       = "shachar-build"
	formulaBuildDirect = "shachar-build-direct"

	laneUnknown              = runrecord.LaneUnknown
	beadClosedSummaryOutcome = "bead_closed"

	// buildPrefix starts every worker.phase of the fleet-lane Build workflow.
	buildPrefix = "build."
	// buildDirectPrefix starts every worker.phase the direct lane reports.
	buildDirectPrefix = "build-direct."
)

// isBuildWorkflow reports whether the run is a Build run (not research).
func isBuildWorkflow(run model.RunState) bool {
	return run.Workflow == events.WorkflowBuild
}

// buildRunSummary folds a run's journal into the data of its run.summary
// event. It reads only records already in the journal; now stands in for the
// terminal record's timestamp. The step durations and the lane come from the
// shared runrecord fold of the same records (see foldRunSummary).
func buildRunSummary(run model.RunState, records []events.Event, now time.Time) map[string]any {
	return runSummaryData(run, records, foldRunSummary(records, now), now, beadClosedSummaryOutcome)
}

// foldRunSummary folds the run's journal records with the runrecord fold. The
// run.summary needs no phase, so the phase map is empty. The run has no
// terminal event yet when its summary is written, so a run.reaped stamped now
// closes the fold's clock: the open step runs to now.
func foldRunSummary(records []events.Event, now time.Time) runrecord.Record {
	evs := slices.Clone(records)
	var last int64
	for _, e := range evs {
		last = max(last, e.Seq)
	}
	evs = append(evs, events.Event{Event: events.RunReaped, Seq: last + 1, TS: events.FormatTS(now)})
	return runrecord.Fold(evs, runrecord.Inputs{})
}

// runSummaryData builds the run.summary data from the journal records and
// their fold rec.
func runSummaryData(run model.RunState, records []events.Event, rec runrecord.Record, now time.Time, outcome string) map[string]any {
	tally := tallyJournal(records)
	wall := 0.0
	if !tally.claimed.IsZero() {
		wall = nonNegative(now.Sub(tally.claimed).Seconds())
	}

	lane, packages := recordLane(rec), 0
	if lane == runrecord.LaneSingle || lane == runrecord.LaneMulti {
		packages = laneReportPackages(records, rec)
	}

	return map[string]any{
		"run":                run.RunID,
		"formula":            tally.formula,
		"outcome":            outcome,
		"lane":               lane,
		"packages":           packages,
		"wall_clock_seconds": wall,
		"step_durations":     stepDurations(rec),
		"stalls":             tally.stalls,
		"lost":               tally.lost,
		"respawns":           tally.respawns,
	}
}

// journalTally is what runSummaryData counts straight from the journal.
type journalTally struct {
	formula                string
	claimed                time.Time // the first readable run.claimed stamp
	stalls, lost, respawns int
}

// tallyJournal counts the run's stalls, losses and respawns, finds its first
// claim time and names its formula: shachar-build-direct once any worker
// reports a build-direct phase, shachar-build otherwise.
func tallyJournal(records []events.Event) journalTally {
	t := journalTally{formula: formulaBuild}
	for _, r := range records {
		switch r.Event {
		case events.RunClaimed:
			if ts, ok := events.ParseTS(r.TS); ok && t.claimed.IsZero() {
				t.claimed = ts
			}
		case events.RunStalled:
			t.stalls++
		case events.RunLost:
			t.lost++
		case events.RunRespawned:
			t.respawns++
		case events.WorkerPhase:
			if phase, _ := r.Data["phase"].(string); strings.HasPrefix(phase, buildDirectPrefix) {
				t.formula = formulaBuildDirect
			}
		}
	}
	return t
}

// stepDurations is the record's step seconds keyed <workflow>.<step>: the sum
// over molecules (invocations), arms and time classes.
func stepDurations(rec runrecord.Record) map[string]any {
	durations := map[string]any{}
	for _, row := range rec.Steps {
		key := row.Workflow + "." + row.Step
		prev, _ := durations[key].(float64)
		durations[key] = prev + nonNegative(row.Time.Sum())
	}
	return durations
}

// recordLane is the record's lane, unknown wherever the record has none (its
// lane gap).
func recordLane(rec runrecord.Record) string {
	switch rec.Lane {
	case runrecord.LaneDirect, runrecord.LaneSingle, runrecord.LaneMulti:
		return rec.Lane
	}
	return laneUnknown
}

// laneReportPackages is the packages= token of the report the record read its
// lane from: the last report of the top-level Build invocation (the record's
// molecule root, no arm= token) carrying that lane. A missing or malformed
// token is 0.
func laneReportPackages(records []events.Event, rec runrecord.Record) int {
	packages := 0
	for _, r := range records {
		mol, lane, count, hasArm, ok := buildReportTokens(r)
		if !ok || hasArm || mol != rec.MoleculeRoot || lane != rec.Lane {
			continue
		}
		packages = 0
		if n, err := strconv.Atoi(count); err == nil && n >= 0 {
			packages = n
		}
	}
	return packages
}

// buildReportTokens reads the mol=, lane= and packages= tokens of a Build
// position report and whether it carries an arm= token, with the same
// token grammar as the runrecord fold: space-separated key=value tokens, a
// token without "=" or with another key ignored, a repeated key keeping its
// last value. ok is false for any event but a build.<step> worker.phase.
func buildReportTokens(e events.Event) (mol, lane, packages string, hasArm, ok bool) {
	if e.Event != events.WorkerPhase {
		return "", "", "", false, false
	}
	phase, _ := e.Data["phase"].(string)
	if !strings.HasPrefix(phase, buildPrefix) {
		return "", "", "", false, false
	}
	detail, _ := e.Data["detail"].(string)
	for _, field := range strings.Fields(detail) {
		key, value, found := strings.Cut(field, "=")
		if !found {
			continue
		}
		switch key {
		case "mol":
			mol = value
		case "arm":
			hasArm = true
		case "lane":
			lane = value
		case "packages":
			packages = value
		}
	}
	return mol, lane, packages, hasArm, true
}

func nonNegative(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

// JournalArchiveRunSummary writes the Build summary before an explicit archive.
// Archiving is not evidence of a bead close, and an off-workflow hold still
// suppresses the summary.
func JournalArchiveRunSummary(st *store.Store, run model.RunState, clock func() time.Time) error {
	if offWorkflowHeld(run) {
		return nil
	}
	outcome := "archived"
	if run.BeadClosed {
		outcome = beadClosedSummaryOutcome
	}
	return journalRunSummary(st, run, clock, outcome)
}

func (s *Scheduler) journalRunSummary(run model.RunState) error {
	return journalRunSummary(s.Store, run, s.Clock, beadClosedSummaryOutcome)
}

// journalRunSummary journals run.summary once for a Build run that has just
// reached its terminal state. A run that already carries one, that is not a
// Build run, or that the run record classifies as a deploy workflow, is left
// alone.
//
// The summary carries the run's orchestration adherence score under the key
// `adherence`, a map with exactly the five keys adherence.Components.Map
// writes ("Orchestration adherence score is recorded on the run summary").
// The key is added here rather than in runSummaryData, which folds the one
// journal it is given and keeps every key it has always written. A run that
// never reaches this point (parked, live or lost) has no summary; `shachar
// adherence` reads its score from the journals instead.
func journalRunSummary(st *store.Store, run model.RunState, clock func() time.Time, outcome string) error {
	if !isBuildWorkflow(run) {
		return nil
	}
	records, err := journal.Read(st.JournalPath(run.RunID))
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.Event == events.RunSummary {
			return nil
		}
	}
	now := clock()
	rec := foldRunSummary(records, now)
	if rec.Workflow == runrecord.WorkflowDeploy {
		return nil
	}
	score, err := adherenceRecords(st, run.RunID)
	if err != nil {
		return err
	}
	summary := runSummaryData(run, records, rec, now, outcome)
	summary["adherence"] = score.Map()
	_, err = st.Record(run.RunID, events.RunSummary, summary, events.ActorScheduler)
	return err
}
