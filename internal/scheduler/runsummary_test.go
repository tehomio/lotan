package scheduler

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
)

func summaryRec(ts, event string, data map[string]any) events.Event {
	return events.Event{TS: ts, Event: event, Data: data}
}

func TestBuildRunSummaryFleetLaneReadsEndReport(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)
	recs := []events.Event{
		summaryRec("2026-01-01T00:00:00Z", events.RunClaimed, nil),
		summaryRec("2026-01-01T00:01:00Z", events.WorkerPhase, map[string]any{"phase": "build.claim", "detail": "mol=m1"}),
		summaryRec("2026-01-01T00:03:00Z", events.WorkerPhase, map[string]any{"phase": "build.pr", "detail": "mol=m1"}),
		summaryRec("2026-01-01T00:04:00Z", events.RunStalled, nil),
		summaryRec("2026-01-01T00:05:00Z", events.RunLost, nil),
		summaryRec("2026-01-01T00:05:30Z", events.RunRespawned, nil),
		summaryRec("2026-01-01T00:09:00Z", events.WorkerPhase,
			map[string]any{"phase": "build.end", "detail": "mol=m1 lane=single packages=1"}),
	}
	got := buildRunSummary(model.RunState{RunID: "r1", Workflow: events.WorkflowBuild}, recs, now)
	if got["formula"] != "shachar-build" || got["lane"] != "single" || got["packages"] != 1 {
		t.Fatalf("summary = %v", got)
	}
	if got["wall_clock_seconds"] != 600.0 || got["stalls"] != 1 || got["lost"] != 1 || got["respawns"] != 1 {
		t.Fatalf("summary = %v", got)
	}
	d := got["step_durations"].(map[string]any)
	if d["build.claim"] != 120.0 || d["build.pr"] != 360.0 {
		t.Fatalf("durations = %v", d)
	}
}

func TestBuildRunSummaryDirectAndUnknownLanes(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	direct := []events.Event{
		summaryRec("2026-01-01T00:00:00Z", events.RunClaimed, nil),
		summaryRec("2026-01-01T00:00:10Z", events.WorkerPhase, map[string]any{"phase": "build-direct.claim"}),
	}
	got := buildRunSummary(model.RunState{Workflow: events.WorkflowBuild}, direct, now)
	if got["formula"] != "shachar-build-direct" || got["lane"] != "direct" {
		t.Fatalf("summary = %v", got)
	}
	none := buildRunSummary(model.RunState{Workflow: events.WorkflowBuild}, direct[:1], now)
	if none["lane"] != "unknown" || none["packages"] != 0 {
		t.Fatalf("summary = %v", none)
	}
}

// posRep is one position report of a test journal; positionRecs builds a
// Build run claimed at 00:00 from them.
type posRep struct {
	at, phase, detail string
}

func positionRecs(reps ...posRep) []events.Event {
	recs := []events.Event{summaryRec("2026-01-01T00:00:00Z", events.RunClaimed, nil)}
	for _, r := range reps {
		recs = append(recs, summaryRec(r.at, events.WorkerPhase,
			map[string]any{"phase": r.phase, "detail": r.detail}))
	}
	return recs
}

func summaryNow() time.Time { return time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC) }

func durationsOf(t *testing.T, got map[string]any) map[string]any {
	t.Helper()
	d, ok := got["step_durations"].(map[string]any)
	if !ok {
		t.Fatalf("step_durations = %#v", got["step_durations"])
	}
	return d
}

func TestBuildRunSummaryEndReportClosesItsWorkflow(t *testing.T) {
	recs := positionRecs(
		posRep{"2026-01-01T00:01:00Z", "build.verify", "mol=m1"},
		posRep{"2026-01-01T00:03:00Z", "build.end", "mol=m1 lane=single packages=1"},
	)
	// A long park after the end: nothing is billed to the end report.
	recs = append(recs, summaryRec("2026-01-01T00:04:00Z", events.RunStalled, nil))
	got := buildRunSummary(model.RunState{RunID: "r1", Workflow: events.WorkflowBuild}, recs, summaryNow())
	d := durationsOf(t, got)
	if len(d) != 1 || d["build.verify"] != 120.0 {
		t.Fatalf("durations = %v, want only build.verify=120", d)
	}
}

func TestBuildRunSummaryKeysStepsByWorkflowAndSumsInvocations(t *testing.T) {
	recs := positionRecs(
		posRep{"2026-01-01T00:01:00Z", "build.create", "mol=m1 step=s1"},
		posRep{"2026-01-01T00:02:00Z", "pull-request.create", "mol=m2 parent=s1 step=p1"},
		posRep{"2026-01-01T00:03:00Z", "pull-request.end", "mol=m2 parent=s1 outcome=merged"},
		posRep{"2026-01-01T00:05:00Z", "build.create", "mol=m1 step=s1"},
		posRep{"2026-01-01T00:06:00Z", "pull-request.create", "mol=m3 parent=s1 step=p2"},
		posRep{"2026-01-01T00:09:00Z", "pull-request.end", "mol=m3 parent=s1 outcome=merged"},
		posRep{"2026-01-01T00:10:00Z", "build.end", "mol=m1 lane=single packages=1"},
	)
	got := buildRunSummary(model.RunState{RunID: "r1", Workflow: events.WorkflowBuild}, recs, summaryNow())
	d := durationsOf(t, got)
	// build.create: 00:01-00:02, 00:03-00:06 (the PR end returns to it) and
	// 00:09-00:10; pull-request.create: 00:02-00:03 plus 00:06-00:09.
	if d["pull-request.create"] != 240.0 {
		t.Errorf("pull-request.create = %v, want 240 (two invocations summed); durations = %v", d["pull-request.create"], d)
	}
	if d["build.create"] != 300.0 {
		t.Errorf("build.create = %v, want 300; durations = %v", d["build.create"], d)
	}
}

func TestBuildRunSummaryLaneFromMergeEntryReport(t *testing.T) {
	// The goal bead closes in the merge step: no build.end exists yet.
	recs := positionRecs(
		posRep{"2026-01-01T00:01:00Z", "build.verify", "mol=m1"},
		posRep{"2026-01-01T00:02:00Z", "build.merge", "mol=m1 lane=single packages=1"},
	)
	got := buildRunSummary(model.RunState{RunID: "r1", Workflow: events.WorkflowBuild}, recs, summaryNow())
	if got["lane"] != "single" || got["packages"] != 1 {
		t.Fatalf("lane/packages = %v/%v, want single/1", got["lane"], got["packages"])
	}
	if d := durationsOf(t, got); d["build.merge"] != 3480.0 {
		t.Errorf("build.merge = %v, want 3480 (to now); durations = %v", d["build.merge"], d)
	}
}

func TestBuildRunSummaryLaneFromEarlierEndWhenLastEndIsAnArmEnd(t *testing.T) {
	recs := positionRecs(
		posRep{"2026-01-01T00:01:00Z", "build.verify", "mol=m1"},
		posRep{"2026-01-01T00:02:00Z", "build.end", "mol=m1 lane=multi packages=3"},
		posRep{"2026-01-01T00:03:00Z", "build.implement", "mol=m1 arm=a1"},
		posRep{"2026-01-01T00:04:00Z", "build.end", "mol=m1 arm=a1"},
	)
	got := buildRunSummary(model.RunState{RunID: "r1", Workflow: events.WorkflowBuild}, recs, summaryNow())
	if got["lane"] != "multi" || got["packages"] != 3 {
		t.Fatalf("lane/packages = %v/%v, want multi/3", got["lane"], got["packages"])
	}
}

func TestBuildRunSummaryDuplicateReportDoesNotSplitDuration(t *testing.T) {
	recs := positionRecs(
		posRep{"2026-01-01T00:01:00Z", "build.verify", "mol=m1 step=s1"},
		posRep{"2026-01-01T00:02:00Z", "build.verify", "mol=m1 step=s1"},
		posRep{"2026-01-01T00:04:00Z", "build.end", "mol=m1 lane=single packages=1"},
	)
	got := buildRunSummary(model.RunState{RunID: "r1", Workflow: events.WorkflowBuild}, recs, summaryNow())
	if d := durationsOf(t, got); len(d) != 1 || d["build.verify"] != 180.0 {
		t.Fatalf("durations = %v, want build.verify=180", d)
	}
}

func TestBuildRunSummaryUnknownLaneWithoutLaneReport(t *testing.T) {
	recs := positionRecs(posRep{"2026-01-01T00:01:00Z", "build.verify", "mol=m1"})
	got := buildRunSummary(model.RunState{RunID: "r1", Workflow: events.WorkflowBuild}, recs, summaryNow())
	if got["lane"] != "unknown" || got["packages"] != 0 {
		t.Fatalf("lane/packages = %v/%v, want unknown/0", got["lane"], got["packages"])
	}
}

func TestJournalRunSummaryWritesNothingForDeployRun(t *testing.T) {
	s, _, st := newTestScheduler(t)
	recordAll(t, st, "tevel-dep1", events.ActorScheduler, []fixtureRecord{
		{events.RunClaimed, map[string]any{"bead": "tevel-dep1"}},
	})
	recordAll(t, st, "tevel-dep1", events.ActorWorker, []fixtureRecord{
		{events.WorkerPhase, map[string]any{"phase": "deploy.apply", "detail": "mol=d1"}},
		{events.WorkerPhase, map[string]any{"phase": "deploy.end", "detail": "mol=d1 outcome=deployed"}},
	})
	run := model.RunState{RunID: "tevel-dep1", Workflow: events.WorkflowBuild}
	if err := s.journalRunSummary(run); err != nil {
		t.Fatalf("journalRunSummary: %v", err)
	}
	recs, err := journal.Read(st.JournalPath("tevel-dep1"))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	for _, r := range recs {
		if r.Event == events.RunSummary {
			t.Fatalf("deploy-only run journaled a run.summary: %v", r)
		}
	}
}
