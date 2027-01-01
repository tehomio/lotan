package runrecord

import (
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// t0 is the instant every synthetic journal starts at.
var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// at is the journal stamp sec seconds after t0.
func at(sec int) string { return events.FormatTS(t0.Add(time.Duration(sec) * time.Second)) }

// journal numbers the events' seq in order.
func journal(evs ...events.Event) []events.Event {
	for i := range evs {
		evs[i].Seq = int64(i + 1)
	}
	return evs
}

// pos is a worker.phase position report.
func pos(sec int, phase, detail string) events.Event {
	return events.Event{TS: at(sec), Event: events.WorkerPhase, Actor: events.ActorWorker,
		Data: map[string]any{"phase": phase, "detail": detail}}
}

// ev is any other journal event.
func ev(sec int, name string, data map[string]any) events.Event {
	return events.Event{TS: at(sec), Event: name, Data: data}
}

func strPtr(s string) *string { return &s }

func TestInvocations(t *testing.T) {
	evs := journal(
		ev(0, events.RunClaimed, nil),
		pos(1, "build.implement", "mol=T parent= step=s1 lane=single"),
		pos(2, "review.check", "mol=R1 parent=s1 step=r1"),
		pos(3, "review.end", "mol=R1 parent=s1 outcome=approved"),
		pos(4, "build.verify", "mol=T step=s2"),
		pos(5, "review.check", "mol=R2 parent=s2 step=r2"),
		pos(6, "review.end", "mol=R2 parent=s2 outcome=approved"),
		pos(7, "pull-request.open", "mol=P parent=s9 step=p1"),
		pos(8, "build.implement", "step=s3"),
		pos(9, "build.end", "mol=T outcome=completed"),
		pos(10, "build.verify", "mol=T step=s4"),
	)
	rows, top, gaps := invocations(evs, OriginScheduler)
	if top != "T" {
		t.Errorf("top = %q, want T", top)
	}
	want := []WorkflowRow{
		{Molecule: "T", Workflow: "build", ParentMolecule: strPtr(""), StartedAt: t0.Add(1 * time.Second), EndedAt: t0.Add(9 * time.Second), Outcome: "completed", Origin: OriginScheduler},
		{Molecule: "R1", Workflow: "review", ParentStep: "s1", ParentMolecule: strPtr("T"), StartedAt: t0.Add(2 * time.Second), EndedAt: t0.Add(3 * time.Second), Outcome: "approved", Origin: OriginScheduler},
		{Molecule: "R2", Workflow: "review", ParentStep: "s2", ParentMolecule: strPtr("T"), StartedAt: t0.Add(5 * time.Second), EndedAt: t0.Add(6 * time.Second), Outcome: "approved", Origin: OriginScheduler},
		{Molecule: "P", Workflow: "pull-request", ParentStep: "s9", ParentMolecule: nil, StartedAt: t0.Add(7 * time.Second), EndedAt: t0.Add(7 * time.Second), Origin: OriginScheduler},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v, want %d rows", rows, len(want))
	}
	for i, w := range want {
		g := rows[i]
		samePM := (g.ParentMolecule == nil) == (w.ParentMolecule == nil) && (g.ParentMolecule == nil || *g.ParentMolecule == *w.ParentMolecule)
		g.ParentMolecule, w.ParentMolecule = nil, nil
		if g != w || !samePM {
			t.Errorf("row %d = %+v, want %+v (parent molecule match %v)", i, rows[i], want[i], samePM)
		}
	}
	for _, g := range []string{GapWorkflowsParentMolecule, GapWorkflowsOutcome, GapStepsMolecule} {
		if !slices.Contains(gaps, g) {
			t.Errorf("gaps %v lack %q", gaps, g)
		}
	}
}

func TestCountEvents(t *testing.T) {
	evs := journal(
		ev(0, events.RunClaimed, nil),
		ev(1, events.RunSpawned, nil), ev(2, events.RunSpawned, nil),
		ev(3, events.InputRequested, nil),
		ev(4, events.RunRespawned, nil),
		ev(5, events.RunStalled, nil), ev(6, events.RunStalled, nil), ev(7, events.RunStalled, nil),
		ev(8, events.RunLost, nil),
		ev(9, events.RunRevived, nil), ev(10, events.RunRevived, nil),
	)
	n := func(p *int64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	c, gaps := countEvents(evs, OriginScheduler)
	got := []any{n(c.Spawns), n(c.Questions), n(c.Respawns), n(c.Stalls), n(c.Lost), n(c.Revives), n(c.SubagentSpawns), n(c.ReviewRounds)}
	if want := []any{int64(2), int64(1), int64(1), int64(3), int64(1), int64(2), nil, nil}; !slices.Equal(got, want) || len(gaps) != 0 {
		t.Errorf("scheduler counts = %v gaps %v, want %v and no gaps", got, gaps, want)
	}
	c, gaps = countEvents(evs, OriginManual)
	got = []any{n(c.Spawns), n(c.Questions), n(c.Respawns), n(c.Stalls), n(c.Lost), n(c.Revives)}
	if want := []any{int64(2), int64(1), nil, nil, nil, nil}; !slices.Equal(got, want) {
		t.Errorf("manual counts = %v, want %v", got, want)
	}
	wantGaps := []string{GapCountRespawns, GapCountStalls, GapCountLost, GapCountRevives}
	if !slices.Equal(gaps, wantGaps) {
		t.Errorf("manual gaps = %v, want %v", gaps, wantGaps)
	}
}

func TestDeriveWorkflowAndLane(t *testing.T) {
	claim := func(wf string) events.Event {
		return ev(0, events.RunClaimed, map[string]any{events.RunClaimedWorkflowKey: wf})
	}
	cases := []struct {
		name            string
		evs             []events.Event
		workflow, wfGap string
		lane, laneGap   string
	}{
		{
			name: "lane from the build.merge entry report when the last build.end has none",
			evs: journal(claim("build"),
				pos(1, "build.implement", "mol=T step=s1"),
				pos(2, "build.merge", "mol=T step=s2 lane=multi packages=3"),
				pos(3, "build.end", "mol=T outcome=completed")),
			workflow: WorkflowBuild, lane: LaneMulti,
		},
		{
			name: "an arm report's lane and a nested molecule's lane are ignored",
			evs: journal(claim("build"),
				pos(1, "build.implement", "mol=T step=s1 lane=single"),
				pos(2, "build.implement", "mol=T step=s1 arm=a lane=multi"),
				pos(3, "build.implement", "mol=N parent=s1 step=s9 lane=multi")),
			workflow: WorkflowBuild, lane: LaneSingle,
		},
		{
			name: "conflicting lanes keep the last",
			evs: journal(claim("build"),
				pos(1, "build.plan", "mol=T step=s1 lane=single"),
				pos(2, "build.merge", "mol=T step=s2 lane=multi"),
				pos(3, "build.end", "mol=T lane=invalid")),
			workflow: WorkflowBuild, lane: LaneMulti,
		},
		{
			name: "any build-direct report takes precedence",
			evs: journal(claim("build"),
				pos(1, "build-direct.implement", "mol=T step=s1"),
				pos(2, "build.end", "mol=T lane=multi")),
			workflow: WorkflowBuild, lane: LaneDirect,
		},
		{
			name: "a mol-less build lane token is unknown with a gap",
			evs: journal(claim("build"),
				pos(1, "build.implement", "step=s1 lane=multi")),
			workflow: WorkflowBuild, lane: LaneUnknown, laneGap: GapLane,
		},
		{
			name: "a mol-less direct report still proves direct",
			evs: journal(claim("build"),
				pos(1, "build-direct.implement", "step=s1")),
			workflow: WorkflowBuild, lane: LaneDirect,
		},
		{
			name: "a mol-less lane does not override the known top",
			evs: journal(claim("build"),
				pos(1, "build.implement", "mol=T step=s1 lane=single"),
				pos(2, "build.end", "step=s2 lane=multi")),
			workflow: WorkflowBuild, lane: LaneSingle,
		},
		{
			name: "no lane token is unknown with a gap",
			evs: journal(claim("build"),
				pos(1, "build.implement", "mol=T step=s1"),
				pos(2, "build.end", "mol=T outcome=completed")),
			workflow: WorkflowBuild, lane: LaneUnknown, laneGap: GapLane,
		},
		{
			name: "a deploy-only scheduler run is deploy with no lane",
			evs: journal(claim("build"),
				pos(1, "deploy.apply", "mol=D step=s1 lane=single")),
			workflow: WorkflowDeploy, lane: LaneNone,
		},
		{
			name:     "a deploy claim is deploy with no lane even without deploy phase reports",
			evs:      journal(claim(events.WorkflowDeploy)),
			workflow: WorkflowDeploy, lane: LaneNone,
		},
		{
			name: "a research claim is research",
			evs: journal(claim("research"),
				pos(1, "research.plan", "mol=R step=s1")),
			workflow: WorkflowResearch, lane: LaneNone,
		},
		{
			name:     "a manual research run takes its top-level workflow",
			evs:      journal(pos(1, "research.plan", "mol=R step=s1")),
			workflow: WorkflowResearch, lane: LaneNone,
		},
		{
			name:     "a manual build-direct run is build direct",
			evs:      journal(pos(1, "build-direct.plan", "mol=B step=s1")),
			workflow: WorkflowBuild, lane: LaneDirect,
		},
		{
			name:     "a manual run with an unrecognized top-level workflow is gapped",
			evs:      journal(pos(1, "principal-planning.plan", "mol=X step=s1")),
			workflow: WorkflowBuild, wfGap: GapWorkflow, lane: LaneUnknown, laneGap: GapLane,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, top, _ := invocations(tc.evs, OriginScheduler)
			wf, wfGap := deriveWorkflow(tc.evs, top)
			if wf != tc.workflow || wfGap != tc.wfGap {
				t.Errorf("workflow = %q gap %q, want %q gap %q", wf, wfGap, tc.workflow, tc.wfGap)
			}
			lane, laneGap := deriveLane(tc.evs, wf, top)
			if lane != tc.lane || laneGap != tc.laneGap {
				t.Errorf("lane = %q gap %q, want %q gap %q", lane, laneGap, tc.lane, tc.laneGap)
			}
		})
	}
}
