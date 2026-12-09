package runrecord

import (
	"math"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

const (
	buildFormula  = ".beads/formulas/shachar-build.formula.toml"
	reviewFormula = ".beads/formulas/shachar-review.formula.toml"
)

// testPhases is a phase map of two formula files.
func testPhases(t *testing.T) PhaseMap {
	t.Helper()
	m, err := LoadPhases(map[string][]byte{
		buildFormula: []byte(`
[[steps]]
id = "implement"
description = "run report_position.py build.implement now"
phase = "implement"
[[steps]]
id = "verify"
description = "run report_position.py build.verify now"
phase = "review"
[[steps]]
id = "pr"
description = "run report_position.py build.pr now"
phase = "ship"
`),
		reviewFormula: []byte(`
[[steps]]
id = "check"
description = "run report_position.py review.check now"
phase = "review"
`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func sha(m PhaseMap, token string) string {
	d, _ := m.Resolve(token)
	return d.SHA256
}

// classesOf lists the five classes in contract order; a null class is NaN.
func classesOf(tc TimeClasses) [5]float64 {
	var out [5]float64
	for i, c := range tc.named() {
		out[i] = math.NaN()
		if c.v != nil {
			out[i] = *c.v
		}
	}
	return out
}

// sameClasses compares class seconds, NaN matching NaN.
func sameClasses(a, b [5]float64) bool {
	for i := range a {
		if !(a[i] == b[i] || math.IsNaN(a[i]) && math.IsNaN(b[i])) {
			return false
		}
	}
	return true
}

func started(sec int, spawn string) events.Event {
	return ev(sec, events.WorkerStarted, map[string]any{"spawn": spawn})
}

func finished(sec int, spawn string) events.Event {
	return ev(sec, events.WorkerFinished, map[string]any{"spawn": spawn})
}

var (
	nan       = math.NaN()
	humanGate = map[string]any{"kind": "needs-human", "action": "decide", "blockers": []any{}}
)

// stepWant is an expected step row.
type stepWant struct {
	key    stepKey
	phase  string
	rounds int64
	time   [5]float64
}

// timelineCase is one TestTimeline case.
type timelineCase struct {
	name    string
	origin  string
	derived bool
	asset   func(int64, string) (string, bool)
	evs     []events.Event
	wall    float64
	classes [5]float64 // human, ci, overhead, agent, unattributed
	dep     float64
	gaps    []string
	noGaps  []string
	steps   []stepWant
	phases  []PhaseRow // Time ignored
}

func TestTimeline(t *testing.T) {
	phases := testPhases(t)
	cases := []timelineCase{
		{
			name: "claim to spawn to worker start is scheduler overhead",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				ev(5, events.RunSpawned, nil),
				started(10, "a"),
				pos(10, "build.implement", "mol=T step=s1"),
				finished(100, "a"),
				ev(110, events.RunReaped, nil)),
			wall: 110, classes: [5]float64{0, 0, 10, 90, 10},
			noGaps: []string{GapStartedAt, GapEndedAt, GapTimeWorkerEnd},
			steps:  []stepWant{{stepKey{"T", "build", "implement", ""}, "implement", 1, [5]float64{0, 0, 0, 90, 10}}},
		},
		{
			name: "post-end park is human wait, the revive gap overhead, and no end step row",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				ev(0, events.RunSpawned, nil),
				started(0, "a"),
				pos(0, "build.implement", "mol=T step=s1"),
				pos(50, "build.end", "mol=T outcome=completed"),
				finished(60, "a"),
				ev(70, events.RunParked, map[string]any{"reason": "x", "human_gate": humanGate}),
				ev(100, events.RunUnparked, nil),
				ev(110, events.RunRevived, nil),
				started(120, "b"),
				finished(130, "b"),
				ev(140, events.RunReaped, nil),
				ev(500, events.RunArchived, nil)),
			wall: 140, classes: [5]float64{30, 0, 30, 70, 10},
			steps: []stepWant{{stepKey{"T", "build", "implement", ""}, "implement", 1, [5]float64{0, 0, 0, 50, 0}}},
		},
		{
			name: "a park without human_gate is not human wait",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				finished(60, "a"),
				ev(70, events.RunParked, map[string]any{"reason": "x"}),
				ev(100, events.RunUnparked, nil),
				started(120, "b"),
				finished(130, "b"),
				ev(140, events.RunReaped, nil)),
			wall: 140, classes: [5]float64{0, 0, 60, 70, 10},
		},
		{
			name: "a dependency block is overhead and dependency wait, not human wait",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				ev(10, events.RunBlocked, map[string]any{"reason": "deps", "blocked_by": []any{"tevel-x"}}),
				ev(40, events.RunUnblocked, nil),
				finished(50, "a"),
				ev(60, events.RunReaped, nil)),
			wall: 60, classes: [5]float64{0, 0, 30, 20, 10}, dep: 30,
		},
		{
			name: "a human-gated block is human wait",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				ev(10, events.RunBlocked, map[string]any{"reason": "ask", "human_gate": humanGate}),
				ev(40, events.RunUnblocked, nil),
				finished(50, "a"),
				ev(60, events.RunReaped, nil)),
			wall: 60, classes: [5]float64{30, 0, 0, 20, 10},
		},
		{
			name: "a reason-only block falls through to the remaining rules",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				ev(10, events.RunBlocked, map[string]any{"reason": "stuck"}),
				ev(40, events.RunUnblocked, nil),
				finished(50, "a"),
				ev(60, events.RunReaped, nil)),
			wall: 60, classes: [5]float64{0, 0, 0, 50, 10},
		},
		{
			name: "a reaped run revived later closes at the final terminal event",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				finished(50, "a"),
				ev(60, events.RunReaped, nil),
				ev(70, events.RunRevived, nil),
				started(80, "b"),
				finished(90, "b"),
				ev(100, events.RunArchived, nil),
				ev(300, events.Note, nil)),
			wall: 100, classes: [5]float64{0, 0, 30, 60, 10},
		},
		{
			name: "no claim and no terminal event open and close at the journal ends",
			evs: journal(
				ev(0, events.RunSpawned, nil),
				started(10, "a"),
				ev(20, events.RunLost, nil),
				ev(30, events.Note, nil)),
			wall: 30, classes: [5]float64{0, 0, 10, 10, 10},
			gaps: []string{GapStartedAt, GapEndedAt, GapTimeWorkerEnd},
		},
		{
			name:   "manual run opens and closes at its worker events with human wait",
			origin: OriginManual,
			evs: journal(
				ev(0, events.RunSpawned, nil),
				started(10, "m"),
				pos(10, "research.plan", "mol=R step=s1"),
				ev(20, events.InputRequested, nil),
				ev(50, events.InputAnswered, nil),
				finished(60, "m"),
				ev(80, events.Note, nil)),
			wall: 50, classes: [5]float64{30, 0, 0, 20, 0},
			gaps:   []string{GapStepsPhase},
			noGaps: []string{GapStartedAt, GapEndedAt, GapTimeAgentActive},
			steps:  []stepWant{{stepKey{"R", "research", "plan", ""}, PhaseUnknown, 1, [5]float64{30, 0, 0, 20, 0}}},
		},
		{
			name:   "manual run without worker events leaves agent_active null",
			origin: OriginManual,
			evs: journal(
				ev(0, events.RunSpawned, nil),
				pos(5, "build.implement", "mol=T step=s1"),
				ev(10, events.InputRequested, nil),
				ev(20, events.InputAnswered, nil),
				pos(30, "build.verify", "mol=T step=s2")),
			wall: 30, classes: [5]float64{10, 0, 0, nan, 20},
			gaps: []string{GapStartedAt, GapEndedAt, GapTimeAgentActive},
		},
		{
			name: "a duplicate report is one round",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				pos(0, "build.implement", "mol=T step=s1"),
				pos(10, "build.implement", "mol=T step=s1"),
				pos(20, "build.verify", "mol=T step=s2"),
				pos(30, "build.implement", "mol=T step=s3"),
				finished(40, "a"),
				ev(40, events.RunReaped, nil)),
			wall: 40, classes: [5]float64{0, 0, 0, 40, 0},
			steps: []stepWant{
				{stepKey{"T", "build", "implement", ""}, "implement", 2, [5]float64{0, 0, 0, 30, 0}},
				{stepKey{"T", "build", "verify", ""}, "review", 1, [5]float64{0, 0, 0, 10, 0}},
			},
		},
		{
			name: "a nested workflow invoked twice keeps separate step rows and one phase row",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				pos(0, "build.implement", "mol=T step=s1"),
				pos(10, "review.check", "mol=R1 parent=s1 step=r1"),
				pos(20, "review.end", "mol=R1 parent=s1 outcome=approved"),
				pos(30, "build.verify", "mol=T step=s2"),
				pos(40, "review.check", "mol=R2 parent=s2 step=r2"),
				pos(45, "review.end", "mol=R2 parent=s2 outcome=approved"),
				pos(50, "build.end", "mol=T outcome=completed"),
				finished(60, "a"),
				ev(60, events.RunReaped, nil)),
			wall: 60, classes: [5]float64{0, 0, 0, 60, 0},
			steps: []stepWant{
				{stepKey{"R1", "review", "check", ""}, "review", 1, [5]float64{0, 0, 0, 10, 0}},
				{stepKey{"R2", "review", "check", ""}, "review", 1, [5]float64{0, 0, 0, 5, 0}},
				{stepKey{"T", "build", "implement", ""}, "implement", 1, [5]float64{0, 0, 0, 20, 0}},
				{stepKey{"T", "build", "verify", ""}, "review", 1, [5]float64{0, 0, 0, 15, 0}},
			},
			phases: []PhaseRow{
				{Workflow: "build", Phase: "implement", Rounds: 1},
				{Workflow: "build", Phase: "review", Rounds: 1},
				{Workflow: "review", Phase: "review", Rounds: 2},
			},
		},
		{
			name: "an arm end report closes only its arm",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				pos(0, "build.implement", "mol=T step=s1"),
				pos(10, "build.implement", "mol=T step=s1 arm=x"),
				pos(20, "build.end", "mol=T arm=x"),
				finished(30, "a"),
				ev(30, events.RunReaped, nil)),
			wall: 30, classes: [5]float64{0, 0, 0, 30, 0},
			steps: []stepWant{
				{stepKey{"T", "build", "implement", ""}, "implement", 1, [5]float64{0, 0, 0, 10, 0}},
				{stepKey{"T", "build", "implement", "x"}, "implement", 1, [5]float64{0, 0, 0, 10, 0}},
			},
		},
		{
			name: "a ship step with an open PR and pending CI is ci merge wait until merged",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				pos(0, "build.pr", "mol=T step=s1"),
				ev(10, events.RunPRState, map[string]any{"state": "open", "ci": "pending"}),
				ev(30, events.RunPRState, map[string]any{"state": "open", "ci": "success"}),
				ev(40, events.RunPRState, map[string]any{"state": "merged", "ci": "success"}),
				finished(50, "a"),
				ev(50, events.RunReaped, nil)),
			wall: 50, classes: [5]float64{0, 30, 0, 20, 0},
			steps: []stepWant{{stepKey{"T", "build", "pr", ""}, "ship", 1, [5]float64{0, 30, 0, 20, 0}}},
		},
		{
			name: "an open PR outside a ship step is not ci merge wait",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				pos(0, "build.implement", "mol=T step=s1"),
				ev(10, events.RunPRState, map[string]any{"state": "open", "ci": "pending"}),
				finished(50, "a"),
				ev(50, events.RunReaped, nil)),
			wall: 50, classes: [5]float64{0, 0, 0, 50, 0},
		},
		{
			name:    "a backfill with the matching asset hash keeps the phase",
			derived: true,
			asset: func(_ int64, path string) (string, bool) {
				return sha(phases, "build.implement"), path == buildFormula
			},
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				pos(0, "build.implement", "mol=T step=s1"),
				finished(10, "a"),
				ev(10, events.RunReaped, nil)),
			wall: 10, classes: [5]float64{0, 0, 0, 10, 0},
			noGaps: []string{GapStepsPhaseUnverified},
			steps:  []stepWant{{stepKey{"T", "build", "implement", ""}, "implement", 1, [5]float64{0, 0, 0, 10, 0}}},
		},
		{
			name:    "a backfill with a mismatching asset hash is unverified",
			derived: true,
			asset:   func(int64, string) (string, bool) { return "0000", true },
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				pos(0, "build.implement", "mol=T step=s1"),
				finished(10, "a"),
				ev(10, events.RunReaped, nil)),
			wall: 10, classes: [5]float64{0, 0, 0, 10, 0},
			gaps:  []string{GapStepsPhaseUnverified},
			steps: []stepWant{{stepKey{"T", "build", "implement", ""}, PhaseUnknown, 1, [5]float64{0, 0, 0, 10, 0}}},
		},
		{
			name:    "a backfill whose spawns carried no asset hashes is unverified",
			derived: true,
			asset:   func(int64, string) (string, bool) { return "", false },
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(0, "a"),
				pos(0, "build.implement", "mol=T step=s1"),
				finished(10, "a"),
				ev(10, events.RunReaped, nil)),
			wall: 10, classes: [5]float64{0, 0, 0, 10, 0},
			gaps:  []string{GapStepsPhaseUnverified},
			steps: []stepWant{{stepKey{"T", "build", "implement", ""}, PhaseUnknown, 1, [5]float64{0, 0, 0, 10, 0}}},
		},
		{
			name: "an out-of-order stamp is clamped to zero length with a gap",
			evs: journal(
				ev(0, events.RunClaimed, nil),
				started(10, "a"),
				ev(5, events.Note, nil),
				finished(20, "a"),
				ev(20, events.RunReaped, nil)),
			wall: 20, classes: [5]float64{0, 0, 10, 10, 0},
			gaps: []string{GapTime},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origin := tc.origin
			if origin == "" {
				origin = OriginScheduler
			}
			res := timeline(tc.evs, timelineInput{Phases: phases, Origin: origin, Derived: tc.derived, Asset: tc.asset})
			checkTimeline(t, tc, res)
		})
	}
}

// checkTimeline checks res against every expectation tc sets.
func checkTimeline(t *testing.T, tc timelineCase, res timelineResult) {
	t.Helper()
	if res.WallSeconds != tc.wall {
		t.Errorf("wall = %v, want %v", res.WallSeconds, tc.wall)
	}
	if sum := res.Time.Sum(); math.Abs(sum-res.WallSeconds) > 1e-9 {
		t.Errorf("classes sum to %v, wall %v", sum, res.WallSeconds)
	}
	if got := classesOf(res.Time); !sameClasses(got, tc.classes) {
		t.Errorf("classes = %v, want %v", got, tc.classes)
	}
	if res.TimeDetail.DependencyWait != tc.dep {
		t.Errorf("dependency_wait = %v, want %v", res.TimeDetail.DependencyWait, tc.dep)
	}
	checkGaps(t, res.Gaps, tc.gaps, tc.noGaps)
	checkSteps(t, res.Steps, tc.steps)
	checkPhases(t, res.Phases, tc.phases)
}

// checkGaps checks that gaps holds every path of want and none of notWant.
func checkGaps(t *testing.T, gaps, want, notWant []string) {
	t.Helper()
	for _, g := range want {
		if !slices.Contains(gaps, g) {
			t.Errorf("gaps %v lack %q", gaps, g)
		}
	}
	for _, g := range notWant {
		if slices.Contains(gaps, g) {
			t.Errorf("gaps %v hold %q", gaps, g)
		}
	}
}

// checkSteps checks that no step row is an end step and, when want is set,
// that the rows match it.
func checkSteps(t *testing.T, got []StepRow, want []stepWant) {
	t.Helper()
	for _, s := range got {
		if s.Step == endStep {
			t.Errorf("step row %+v is an end step", s)
		}
	}
	if want == nil {
		return
	}
	if len(got) != len(want) {
		t.Fatalf("steps = %+v, want %d rows", got, len(want))
	}
	for i, w := range want {
		g := got[i]
		key := stepKey{g.Molecule, g.Workflow, g.Step, g.Arm}
		if key != w.key || g.Phase != w.phase || g.Rounds != w.rounds || !sameClasses(classesOf(g.Time), w.time) {
			t.Errorf("step %d = %+v %v, want %+v", i, g, classesOf(g.Time), w)
		}
	}
}

// checkPhases checks, when want is set, that the phase rows match it on
// workflow, phase and rounds.
func checkPhases(t *testing.T, got, want []PhaseRow) {
	t.Helper()
	if want == nil {
		return
	}
	if len(got) != len(want) {
		t.Fatalf("phases = %+v, want %d rows", got, len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.Workflow != w.Workflow || g.Phase != w.Phase || g.Rounds != w.Rounds {
			t.Errorf("phase %d = %+v, want %+v", i, g, w)
		}
	}
}

func TestTimelinePhaseRowSumsInvocations(t *testing.T) {
	evs := journal(
		ev(0, events.RunClaimed, nil),
		started(0, "a"),
		pos(0, "build.implement", "mol=T step=s1"),
		pos(10, "review.check", "mol=R1 parent=s1 step=r1"),
		pos(20, "review.end", "mol=R1 parent=s1"),
		pos(30, "review.check", "mol=R2 parent=s1 step=r2"),
		pos(35, "review.end", "mol=R2 parent=s1"),
		finished(40, "a"),
		ev(40, events.RunReaped, nil))
	res := timeline(evs, timelineInput{Phases: testPhases(t), Origin: OriginScheduler})
	i := slices.IndexFunc(res.Phases, func(p PhaseRow) bool { return p.Workflow == "review" && p.Phase == "review" })
	if i < 0 {
		t.Fatalf("no review phase row in %+v", res.Phases)
	}
	if p := res.Phases[i]; p.Rounds != 2 || p.Time.AgentActive == nil || *p.Time.AgentActive != 15 {
		t.Errorf("review phase row = %+v, want 2 rounds and 15 agent seconds", p)
	}
}
