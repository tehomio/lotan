package scheduler

import (
	"encoding/json"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
)

// The fixture below is written out by hand, with its expected score beside
// it. The expected values are never computed by calling adherence.Score: they
// are what a reader counts off the records.
const (
	fixtureFleetRun  = "tevel-fleet1"
	fixtureParkedRun = "tevel-parked1"

	// wantFleetAdherence: a molecule poured by the run; build.claim,
	// build.implement, build.review-gate and build.end are four Build
	// positions ("starting" is not one); usage 3 + 4 = 7 spawns; the review
	// gate ran; the last verb is worker.completed.
	wantFleetAdherence = `{"final_verb":"completed","personas_spawned":7,"position_reports":4,"poured":true,"review_gate_ran":true}`
	// wantParkedAdherence: the run reported only a non-Build phase and no
	// molecule names it, so nothing is poured and no verb was written.
	wantParkedAdherence = `{"final_verb":"none","personas_spawned":0,"position_reports":0,"poured":false,"review_gate_ran":false}`
)

func recordAll(t *testing.T, st *store.Store, run, actor string, recs []fixtureRecord) {
	t.Helper()
	for _, r := range recs {
		if _, err := st.Record(run, r.event, r.data, actor); err != nil {
			t.Fatalf("record %s on %s: %v", r.event, run, err)
		}
	}
}

type fixtureRecord struct {
	event string
	data  map[string]any
}

func phaseRec(p string) fixtureRecord {
	return fixtureRecord{events.WorkerPhase, map[string]any{"phase": p, "detail": "step=x"}}
}

func usageRec(calls int) fixtureRecord {
	return fixtureRecord{telemetry.WorkerUsageEvent, map[string]any{"persona": "mid-engineer", "subagent_calls": calls}}
}

// seedAdherenceFixture writes the two runs' journals and the scheduler
// journal's molecule declarations.
func seedAdherenceFixture(t *testing.T, st *store.Store) {
	t.Helper()
	recordAll(t, st, fixtureFleetRun, events.ActorScheduler, []fixtureRecord{
		{events.RunClaimed, map[string]any{"bead": fixtureFleetRun}},
		{events.RunSpawned, map[string]any{"pane_id": "p1", "persona": "mid-engineer", "model": "m1", "persona_source": "orchestrator"}},
	})
	recordAll(t, st, fixtureFleetRun, events.ActorWorker, []fixtureRecord{
		phaseRec("build.claim"),
		phaseRec("starting"),
		phaseRec("build.implement"),
		usageRec(3),
		phaseRec("build.review-gate"),
		usageRec(4),
		phaseRec("build.end"),
		{events.WorkerCompleted, map[string]any{"reason": "done"}},
	})
	recordAll(t, st, fixtureParkedRun, events.ActorScheduler, []fixtureRecord{
		{events.RunClaimed, map[string]any{"bead": fixtureParkedRun}},
	})
	recordAll(t, st, fixtureParkedRun, events.ActorWorker, []fixtureRecord{phaseRec("starting")})
	recordAll(t, st, config.SchedulerRunID, events.ActorWorker, []fixtureRecord{
		{events.MoleculePoured, map[string]any{"root": "tevel-mol-1", "beads": []any{"tevel-mol-1.a"}, "poured_by": fixtureFleetRun}},
		// A declaration naming another run must not count for either run.
		{events.MoleculePoured, map[string]any{"root": "tevel-mol-2", "beads": []any{"tevel-mol-2.a"}, "poured_by": "tevel-someone-else"}},
	})
}

func summaryOf(t *testing.T, st *store.Store, run string) events.Event {
	t.Helper()
	recs, err := journal.Read(st.JournalPath(run))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var found []events.Event
	for _, r := range recs {
		if r.Event == events.RunSummary {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("run.summary records on %s = %d, want exactly 1", run, len(found))
	}
	return found[0]
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// TestAdherenceFromJournalsRunSummary is "Orchestration adherence score is
// recorded on the run summary": the run.summary a closed Build run journals
// carries `adherence`, exactly five keys, with the hand-counted values.
// @spec-ref: openspec/specs/lotan/journal/spec.md#Orchestration adherence score is recorded on the run summary
func TestAdherenceFromJournalsRunSummary(t *testing.T) {
	cases := []struct{ run, want string }{
		{fixtureFleetRun, wantFleetAdherence},
		{fixtureParkedRun, wantParkedAdherence},
	}
	for _, tc := range cases {
		t.Run(tc.run, func(t *testing.T) {
			s, _, st := newTestScheduler(t)
			seedAdherenceFixture(t, st)
			run := model.RunState{RunID: tc.run, Workflow: events.WorkflowBuild}
			if err := s.journalRunSummary(run); err != nil {
				t.Fatalf("journalRunSummary: %v", err)
			}
			got, ok := summaryOf(t, st, tc.run).Data["adherence"]
			if !ok {
				t.Fatalf("run.summary has no adherence key")
			}
			if g := asJSON(t, got); g != tc.want {
				t.Errorf("adherence = %s, want %s", g, tc.want)
			}
		})
	}
}

// TestAdherenceFromJournalsRunSummaryKeepsExistingKeys: the new key is
// additive; every key buildRunSummary already wrote is still there.
func TestAdherenceFromJournalsRunSummaryKeepsExistingKeys(t *testing.T) {
	s, _, st := newTestScheduler(t)
	seedAdherenceFixture(t, st)
	run := model.RunState{RunID: fixtureFleetRun, Workflow: events.WorkflowBuild}
	if err := s.journalRunSummary(run); err != nil {
		t.Fatalf("journalRunSummary: %v", err)
	}
	data := summaryOf(t, st, fixtureFleetRun).Data
	requireKeySet(t, data, []string{
		"run", "formula", "outcome", "lane", "packages", "wall_clock_seconds",
		"step_durations", "stalls", "lost", "respawns", "adherence",
	})
}

// TestAdherenceFromJournalsReadsBothJournals: adherenceRecords needs the
// scheduler run's journal for the molecule declaration; the pouring run's own
// journal never carries one.
func TestAdherenceFromJournalsReadsBothJournals(t *testing.T) {
	_, _, st := newTestScheduler(t)
	seedAdherenceFixture(t, st)
	score, err := adherenceRecords(st, fixtureFleetRun)
	if err != nil {
		t.Fatalf("adherenceRecords: %v", err)
	}
	if !score.Poured {
		t.Errorf("Poured = false, want true: the declaration is in the scheduler journal")
	}
	other, err := adherenceRecords(st, "tevel-nobody")
	if err != nil {
		t.Fatalf("adherenceRecords(unknown): %v", err)
	}
	if other.Poured || other.PositionReports != 0 || other.FinalVerb != "none" {
		t.Errorf("score of a run with no journal = %+v, want the empty score", other)
	}
}
