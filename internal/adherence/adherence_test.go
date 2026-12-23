package adherence_test

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adherence"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

const (
	runID      = "tevel-run1"
	otherRunID = "tevel-run2"
	schedRun   = "_scheduler"
)

func rec(run, event, actor string, data map[string]any) events.Event {
	return events.Event{Actor: actor, Data: data, Event: event, Run: run}
}

func phase(p string) events.Event {
	return rec(runID, events.WorkerPhase, events.ActorWorker, map[string]any{"phase": p, "detail": "step=x"})
}

func usage(calls any) events.Event {
	return rec(runID, telemetry.WorkerUsageEvent, events.ActorWorker, map[string]any{"persona": "p", "subagent_calls": calls})
}

func poured(pouredBy, root string) events.Event {
	data := map[string]any{"beads": []any{root + ".a"}, "poured_by": pouredBy}
	if root != "" {
		data["root"] = root
	}
	return rec(schedRun, events.MoleculePoured, events.ActorWorker, data)
}

func verb(event, actor string) events.Event {
	return rec(runID, event, actor, map[string]any{"reason": "r"})
}

// fleetRun is a fleet-lane journal from build.claim to build.end with a
// review gate, two spawns and a completion. It deliberately carries one
// non-Build phase so the position filter has something to exclude.
func fleetRun() []events.Event {
	return []events.Event{
		rec(runID, events.RunClaimed, events.ActorScheduler, nil),
		phase("build.claim"),
		phase("starting"),
		phase("build.implement"),
		usage(json.Number("3")),
		phase("build.review-gate"),
		usage(float64(4)),
		phase("build.merge"),
		phase("build.end"),
		verb(events.WorkerCompleted, events.ActorWorker),
	}
}

func directRun(phases ...string) []events.Event {
	out := []events.Event{rec(runID, events.RunClaimed, events.ActorScheduler, nil)}
	for _, p := range phases {
		out = append(out, phase(p))
	}
	return out
}

func hasDirectPhase(records []events.Event) bool {
	for _, r := range records {
		if p, _ := r.Data["phase"].(string); strings.HasPrefix(p, "build-direct.") {
			return true
		}
	}
	return false
}

// at-1
// @spec-ref: openspec/specs/lotan/journal/spec.md#Orchestration adherence score components
func TestScore_FleetLaneFullRun(t *testing.T) {
	run := fleetRun()
	sched := []events.Event{poured(runID, "tevel-mol-1")}
	if hasDirectPhase(run) {
		t.Fatal("fixture: a fleet-lane run must carry no build-direct.* phase, or poured is not proven by the declaration")
	}

	got := adherence.Score(run, sched, runID)
	want := adherence.Components{
		Poured:          true,
		PersonasSpawned: 7,
		PositionReports: 5,
		ReviewGateRan:   true,
		FinalVerb:       "completed",
	}
	if got != want {
		t.Fatalf("Score = %+v, want %+v", got, want)
	}

	m := got.Map()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	wantKeys := []string{"final_verb", "personas_spawned", "position_reports", "poured", "review_gate_ran"}
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("Map keys = %v, want %v", keys, wantKeys)
	}
	wantMap := map[string]any{
		"poured":           true,
		"personas_spawned": int64(7),
		"position_reports": int64(5),
		"review_gate_ran":  true,
		"final_verb":       "completed",
	}
	if !reflect.DeepEqual(m, wantMap) {
		t.Fatalf("Map = %v, want %v", m, wantMap)
	}
}

// at-1, the fleet path of poured on its own: the declaration is the only
// thing that makes a fleet-lane run poured.
func TestScore_FleetLaneWithoutDeclarationIsNotPoured(t *testing.T) {
	if got := adherence.Score(fleetRun(), nil, runID); got.Poured {
		t.Fatalf("Poured = true for a fleet-lane run with no declared molecule")
	}
}

// at-2
// @spec-ref: openspec/specs/lotan/journal/spec.md#Orchestration adherence score components
func TestSigns_DirectLaneReportsPositionsWithoutDeclaring(t *testing.T) {
	run := directRun("build-direct.claim", "build-direct.implement", "build-direct.finish")

	positionReported, moleculeDeclared := adherence.Signs(run, nil, runID)
	if !positionReported || moleculeDeclared {
		t.Fatalf("Signs = (%v, %v), want (true, false)", positionReported, moleculeDeclared)
	}
	got := adherence.Score(run, nil, runID)
	if !got.Poured {
		t.Fatal("Poured = false for a direct-lane run that reported build-direct.* positions")
	}
	if got.PositionReports != 3 {
		t.Fatalf("PositionReports = %d, want 3", got.PositionReports)
	}
}

// at-2 on its own: a fleet-lane build.* position is a position report but
// does not make the run poured — only build-direct.* does.
func TestScore_FleetPositionAloneIsNotPoured(t *testing.T) {
	run := directRun("build.claim")
	positionReported, _ := adherence.Signs(run, nil, runID)
	if !positionReported {
		t.Fatal("fixture: build.claim must count as a position report")
	}
	if adherence.Score(run, nil, runID).Poured {
		t.Fatal("Poured = true from a build.* position with no declaration")
	}
}

// at-3
func TestDeclaresMolecule(t *testing.T) {
	forgotten := poured(runID, "tevel-mol-1")
	forgotten.Event = events.MoleculeForgotten
	nonStringRoot := poured(runID, "tevel-mol-1")
	nonStringRoot.Data["root"] = 7

	cases := []struct {
		name string
		rec  events.Event
		want bool
	}{
		{"own run with root", poured(runID, "tevel-mol-1"), true},
		{"another run's poured_by", poured(otherRunID, "tevel-mol-1"), false},
		{"no root", poured(runID, ""), false},
		{"empty root", func() events.Event { r := poured(runID, ""); r.Data["root"] = ""; return r }(), false},
		{"non-string root", nonStringRoot, false},
		{"not molecule.poured", forgotten, false},
		{"no poured_by", func() events.Event { r := poured(runID, "tevel-mol-1"); delete(r.Data, "poured_by"); return r }(), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := adherence.DeclaresMolecule(c.rec, runID); got != c.want {
				t.Fatalf("DeclaresMolecule = %v, want %v", got, c.want)
			}
		})
	}
}

// at-3, an empty run id never matches a record that names no pourer.
func TestDeclaresMolecule_EmptyRunIDMatchesNothing(t *testing.T) {
	r := poured("", "tevel-mol-1")
	if adherence.DeclaresMolecule(r, "") {
		t.Fatal("DeclaresMolecule matched an empty poured_by against an empty run id")
	}
}

// at-3, through Signs and Score: other runs' and rootless declarations in the
// scheduler journal are not counted.
func TestSigns_IgnoresOtherRunsAndRootlessDeclarations(t *testing.T) {
	sched := []events.Event{poured(otherRunID, "tevel-mol-1"), poured(runID, "")}
	run := fleetRun()

	_, moleculeDeclared := adherence.Signs(run, sched, runID)
	if moleculeDeclared {
		t.Fatal("moleculeDeclared = true from another run's or a rootless molecule.poured")
	}
	if adherence.Score(run, sched, runID).Poured {
		t.Fatal("Poured = true from another run's or a rootless molecule.poured")
	}
	// Control: the same scheduler journal with this run's declaration counts.
	_, moleculeDeclared = adherence.Signs(run, append(sched, poured(runID, "tevel-mol-2")), runID)
	if !moleculeDeclared {
		t.Fatal("control: this run's declaration was not counted")
	}
}

// Review focus: the declaration lives in the scheduler run's journal, so one
// found in the run's own journal is not read, by Signs or by Score.
func TestSigns_ReadsDeclarationOnlyFromSchedulerRecords(t *testing.T) {
	// fleetRun reports no build-direct.* position, so nothing else sets Poured.
	run := append(fleetRun(), poured(runID, "tevel-mol-1"))
	if _, declared := adherence.Signs(run, nil, runID); declared {
		t.Fatal("a molecule.poured in the run's own records was counted")
	}
	if adherence.Score(run, nil, runID).Poured {
		t.Fatal("Poured = true from a molecule.poured in the run's own records")
	}
}

// at-4
func TestSigns_PRWithoutPositionsOrDeclaration(t *testing.T) {
	run := []events.Event{
		rec(runID, events.RunClaimed, events.ActorScheduler, nil),
		rec(runID, events.WorkerPhase, events.ActorWorker, map[string]any{"phase": "reviewing"}),
		rec(runID, events.WorkerPR, events.ActorWorker, map[string]any{"number": json.Number("12"), "url": "https://example/pr/12"}),
	}
	positionReported, moleculeDeclared := adherence.Signs(run, nil, runID)
	if positionReported || moleculeDeclared {
		t.Fatalf("Signs = (%v, %v), want (false, false)", positionReported, moleculeDeclared)
	}
	got := adherence.Score(run, nil, runID)
	if got.FinalVerb != "none" {
		t.Fatalf("FinalVerb = %q, want none", got.FinalVerb)
	}
	if got.Poured || got.PositionReports != 0 || got.ReviewGateRan {
		t.Fatalf("Score = %+v, want nothing set", got)
	}
}

// at-5
func TestScoreAndSigns_ArePure(t *testing.T) {
	run := fleetRun()
	sched := []events.Event{poured(runID, "tevel-mol-1"), poured(otherRunID, "tevel-mol-2")}
	runCopy := deepCopy(t, run)
	schedCopy := deepCopy(t, sched)

	first := adherence.Score(run, sched, runID)
	second := adherence.Score(run, sched, runID)
	if first != second {
		t.Fatalf("Score differs across calls: %+v vs %+v", first, second)
	}
	if !reflect.DeepEqual(first.Map(), second.Map()) {
		t.Fatal("Map differs across calls")
	}
	p1, d1 := adherence.Signs(run, sched, runID)
	p2, d2 := adherence.Signs(run, sched, runID)
	if p1 != p2 || d1 != d2 {
		t.Fatalf("Signs differ across calls: (%v,%v) vs (%v,%v)", p1, d1, p2, d2)
	}
	if !reflect.DeepEqual(run, runCopy) || !reflect.DeepEqual(sched, schedCopy) {
		t.Fatal("Score or Signs modified its input")
	}
}

func deepCopy(t *testing.T, in []events.Event) []events.Event {
	t.Helper()
	out := make([]events.Event, len(in))
	for i, r := range in {
		out[i] = r
		if r.Data != nil {
			out[i].Data = make(map[string]any, len(r.Data))
			for k, v := range r.Data {
				out[i].Data[k] = v
			}
		}
	}
	return out
}

// at-6 and at-7
// @spec-ref: openspec/specs/lotan/journal/spec.md#Orchestration adherence score reads the review gate and the final verb
func TestScore_FinalVerb(t *testing.T) {
	cases := []struct {
		name    string
		records []events.Event
		want    string
	}{
		{"pane-reported exhausted", []events.Event{verb(events.RunExhausted, events.ActorWorker)}, "exhausted"},
		{"pane-reported blocked", []events.Event{verb(events.RunBlocked, events.ActorWorker)}, "blocked"},
		{"scheduler-journalled blocked alone", []events.Event{verb(events.RunBlocked, events.ActorScheduler)}, "none"},
		{"scheduler blocked after completion", []events.Event{
			verb(events.WorkerCompleted, events.ActorWorker),
			verb(events.RunBlocked, events.ActorScheduler),
		}, "completed"},
		{"blocked then completed", []events.Event{
			verb(events.RunBlocked, events.ActorWorker),
			verb(events.WorkerCompleted, events.ActorWorker),
		}, "completed"},
		{"completed then exhausted", []events.Event{
			verb(events.WorkerCompleted, events.ActorWorker),
			verb(events.RunExhausted, events.ActorWorker),
		}, "exhausted"},
		{"exhausted then blocked", []events.Event{
			verb(events.RunExhausted, events.ActorWorker),
			verb(events.RunBlocked, events.ActorWorker),
		}, "blocked"},
		{"unrelated events only", []events.Event{
			verb(events.RunUnblocked, events.ActorWorker),
			verb(events.WorkerFinished, events.ActorWorker),
		}, "none"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := adherence.Score(c.records, nil, runID).FinalVerb; got != c.want {
				t.Fatalf("FinalVerb = %q, want %q", got, c.want)
			}
		})
	}
}

// at-8
// @spec-ref: openspec/specs/lotan/journal/spec.md#Orchestration adherence score reads the review gate and the final verb
func TestScore_ReviewGateRan(t *testing.T) {
	fleetNoGate := []events.Event{}
	for _, r := range fleetRun() {
		if p, _ := r.Data["phase"].(string); p == "build.review-gate" {
			continue
		}
		fleetNoGate = append(fleetNoGate, r)
	}
	cases := []struct {
		name    string
		records []events.Event
		want    bool
	}{
		{"direct lane hygiene", directRun("build-direct.claim", "build-direct.implement", "build-direct.hygiene"), true},
		{"direct lane implement only", directRun("build-direct.claim", "build-direct.implement"), false},
		{"fleet lane review gate", directRun("build.claim", "build.review-gate"), true},
		{"fleet lane without review gate", fleetNoGate, false},
		{"gate spelled in the wrong lane", directRun("build.hygiene", "build-direct.review-gate"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := adherence.Score(c.records, nil, runID).ReviewGateRan; got != c.want {
				t.Fatalf("ReviewGateRan = %v, want %v", got, c.want)
			}
		})
	}
}

func TestIsBuildPosition(t *testing.T) {
	cases := map[string]bool{
		"build.claim":          true,
		"build-direct.hygiene": true,
		"build.":               true,
		"build":                false,
		"build-direct":         false,
		"builder.claim":        false,
		"build-directx.claim":  false,
		"rebuild.claim":        false,
		"Build.claim":          false,
		" build.claim":         false,
		"":                     false,
		"research.claim":       false,
	}
	for phase, want := range cases {
		if got := adherence.IsBuildPosition(phase); got != want {
			t.Errorf("IsBuildPosition(%q) = %v, want %v", phase, got, want)
		}
	}
}

// Position reports count only worker.phase records whose phase is a Build
// position; a Build-looking phase on another event, or a non-string phase,
// is not one.
// @spec-ref: openspec/specs/lotan/journal/spec.md#Orchestration adherence score components
func TestScore_PositionReportsCountsOnlyBuildPhases(t *testing.T) {
	run := []events.Event{
		phase("build.claim"),
		phase("reviewing"),
		rec(runID, events.WorkerPhase, events.ActorWorker, map[string]any{"phase": 3}),
		rec(runID, events.Note, events.ActorWorker, map[string]any{"phase": "build.merge"}),
		phase("build-direct.finish"),
	}
	if got := adherence.Score(run, nil, runID).PositionReports; got != 2 {
		t.Fatalf("PositionReports = %d, want 2", got)
	}
}

// personas_spawned sums subagent_calls over worker.usage records only, read
// exactly as telemetry.ParseWorkerUsage reads it.
// @spec-ref: openspec/specs/lotan/journal/spec.md#Orchestration adherence score components
func TestScore_PersonasSpawnedMatchesTelemetryParse(t *testing.T) {
	values := []any{
		json.Number("3"), json.Number("4.0"), json.Number("2.5"), json.Number("-1"),
		float64(2), float64(1.5), float64(-3), float32(6),
		int(5), int8(1), int16(1), int32(1), int64(9), uint8(1), uint16(1), uint32(1), uint64(2),
		"7", nil, true, []any{1},
	}
	var want int64
	run := []events.Event{}
	for _, v := range values {
		u := usage(v)
		parsed, ok := telemetry.ParseWorkerUsage(u.Data)
		if !ok {
			t.Fatalf("fixture: telemetry did not parse %#v", u.Data)
		}
		if parsed.SubagentCalls != nil {
			want += *parsed.SubagentCalls
		}
		run = append(run, u)
	}
	// subagent_calls on any other event is not a spawn.
	run = append(run,
		rec(runID, events.WorkerPhase, events.ActorWorker, map[string]any{"phase": "build.claim", "subagent_calls": 100}),
		rec(runID, events.WorkerPhase, events.ActorWorker, map[string]any{"phase": "reviewing", "subagent_calls": 100}),
		rec(runID, events.WorkerFinished, events.ActorWorker, map[string]any{"subagent_calls": 100}),
	)
	if want <= 0 {
		t.Fatal("fixture: expected a positive sum")
	}
	if got := adherence.Score(run, nil, runID).PersonasSpawned; got != want {
		t.Fatalf("PersonasSpawned = %d, want %d (telemetry's reading)", got, want)
	}
}

func TestRetiredDeclarationsDoNotCount(t *testing.T) {
	retired := rec(schedRun, events.MoleculeRetired, events.ActorHuman, map[string]any{"root": "old"})
	records := []events.Event{poured(runID, "old"), retired}
	_, declared := adherence.Signs(nil, records, runID)
	if declared || adherence.Score(nil, records, runID).Poured {
		t.Fatal("retired root counted")
	}
	active := poured(runID, "new")
	active.Data["generation"] = 2
	for _, tc := range []struct {
		name  string
		extra []events.Event
	}{
		{"active generation 2", []events.Event{active}},
		{"forgotten non-retired", []events.Event{poured(runID, "forgotten"), rec(schedRun, events.MoleculeForgotten, events.ActorHuman, map[string]any{"root": "forgotten"})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withActive := append(append([]events.Event{}, records...), tc.extra...)
			_, declared := adherence.Signs(nil, withActive, runID)
			if !declared {
				t.Error("Signs did not count declaration")
			}
			if !adherence.Score(nil, withActive, runID).Poured {
				t.Error("Score did not count declaration")
			}
		})
	}
}
