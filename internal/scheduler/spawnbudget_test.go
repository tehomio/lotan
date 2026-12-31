package scheduler

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// -- fixtures ----------------------------------------------------------------

const (
	sbRun    = "tevel-a1"
	sbBudget = 600 * time.Second
)

// backstopWorld is a world whose every pane is handed a 600s spawn budget. Set
// BEFORE the spawning tick, so run.spawned journals 600.
func backstopWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.S.Config.SpawnBudget = config.SpawnBudget{
		DefaultSeconds: 600, FrontierSeconds: 600, Personas: map[string]float64{},
	}
	return w
}

// spawnBudgetRun spawns sbRun through a tick and returns its pane id. No
// wrapper is recorded: the pane has said nothing since its spawn.
func spawnBudgetRun(t *testing.T, w *world) string {
	t.Helper()
	w.ready(agenticBead(sbRun, "one"))
	w.tick()
	w.Beads.ReadyBeads = nil
	panes := w.workerPanes(worldSlavesTab)
	if len(panes) != 1 {
		t.Fatalf("fixture: worker panes = %v, want exactly one", panes)
	}
	return panes[0].PaneID
}

// liveWrapper is the pinned "live wrapper" fixture: the run's current wrapper
// reports pid, and the fake kill knows pid as the live wrapper behind paneID.
func liveWrapper(t *testing.T, w *world, pid int, paneID string) {
	t.Helper()
	w.record(sbRun, events.WorkerStarted,
		map[string]any{"pid": pid, "spawn": w.run(sbRun).SpawnToken}, events.ActorWorker)
	w.registerWrapper(pid, paneID)
	if got := w.run(sbRun).WorkerPID; got == nil || *got != int64(pid) {
		t.Fatalf("fixture: WorkerPID = %v, want %d", got, pid)
	}
}

// liveBudgetRun is backstopWorld + spawnBudgetRun + liveWrapper(4242).
func liveBudgetRun(t *testing.T) (*world, string) {
	t.Helper()
	w := backstopWorld(t)
	paneID := spawnBudgetRun(t, w)
	liveWrapper(t, w, 4242, paneID)
	return w, paneID
}

// assertQuiet pins the fixture's own premise: the run has been quiet exactly
// want seconds by the scheduler's clock.
func assertQuiet(t *testing.T, w *world, want float64) {
	t.Helper()
	quiet := w.S.quietFor(w.run(sbRun))
	if quiet == nil || *quiet != want {
		t.Fatalf("fixture: quiet = %v, want %v", quiet, want)
	}
}

func eventsNamed(records []events.Event, kind string) []events.Event {
	var found []events.Event
	for _, r := range records {
		if r.Event == kind {
			found = append(found, r)
		}
	}
	return found
}

func indexOf(records []events.Event, kind string, from int) int {
	for i := from; i < len(records); i++ {
		if records[i].Event == kind {
			return i
		}
	}
	return -1
}

// assertBudgetData pins an event's data to EXACTLY want's keys; numeric
// values must have read back as json.Number.
func assertBudgetData(t *testing.T, got, want map[string]any) {
	t.Helper()
	gotKeys := slices.Sorted(maps.Keys(got))
	wantKeys := slices.Sorted(maps.Keys(want))
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("data keys = %v, want %v (data %v)", gotKeys, wantKeys, got)
	}
	for k, v := range want {
		if n, isInt := v.(int); isInt {
			num, ok := got[k].(json.Number)
			if !ok || num.String() != fmt.Sprint(n) {
				t.Errorf("data[%q] = %#v, want json.Number %d", k, got[k], n)
			}
			continue
		}
		if got[k] != v {
			t.Errorf("data[%q] = %#v, want %#v", k, got[k], v)
		}
	}
}

func actionsOf(report TickReport, kind string) []Action {
	var found []Action
	for _, a := range report.Actions {
		if a.Kind == kind {
			found = append(found, a)
		}
	}
	return found
}

func assertActionContains(t *testing.T, report TickReport, kind, substr string) {
	t.Helper()
	for _, a := range actionsOf(report, kind) {
		if strings.Contains(a.Detail, substr) {
			return
		}
	}
	t.Errorf("no %q action containing %q in %v", kind, substr, report.Actions)
}

// assertNoBudgetVerdict: the backstop wrote nothing for sbRun.
func assertNoBudgetVerdict(t *testing.T, w *world) {
	t.Helper()
	records := w.journal(sbRun)
	if n := countEvents(records, events.RunRespawned); n != 0 {
		t.Errorf("run.respawned count = %d, want 0", n)
	}
	if n := countEvents(records, events.RunExhausted); n != 0 {
		t.Errorf("run.exhausted count = %d, want 0", n)
	}
}

// -- T1: the group path and its refusal twins --------------------------------

func TestSpawnBudgetGroupPathEndsTheWrapperGroupOnce(t *testing.T) {
	w, paneID := liveBudgetRun(t)
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	report := w.tick()

	respawned := eventsNamed(w.journal(sbRun), events.RunRespawned)
	if len(respawned) != 1 {
		t.Fatalf("run.respawned = %d, want 1", len(respawned))
	}
	if respawned[0].Actor != events.ActorScheduler {
		t.Errorf("actor = %q, want scheduler", respawned[0].Actor)
	}
	assertBudgetData(t, respawned[0].Data, map[string]any{
		"run": sbRun, "step": "", "persona": "", "budget_seconds": 600, "elapsed_seconds": 600, "by": "scheduler",
	})
	if got := w.groupsSignalled(); !slices.Equal(got, []int{4242}) {
		t.Errorf("groups signalled = %v, want [4242]", got)
	}
	if got := w.terminated(); len(got) != 0 {
		t.Errorf("wrapper signalled too: %v (a second signal)", got)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("the pane is still open")
	}
	if !hasAction(report, "respawned") {
		t.Errorf("no respawned action: %v", report.Actions)
	}
	released := actionsOf(report, "pane-released")
	if len(released) != 1 || !strings.Contains(released[0].Detail, "process group") {
		t.Errorf("pane-released = %v, want exactly one naming the process group", released)
	}
	if hasAction(report, "group-kept") {
		t.Errorf("group-kept on the group path: %v", report.Actions)
	}
	if n := countEvents(w.journal(sbRun), events.RunExhausted); n != 0 {
		t.Errorf("run.exhausted = %d, want 0", n)
	}
}

func TestSpawnBudgetNonLeaderSignalsTheWrapperAlone(t *testing.T) {
	w, paneID := liveBudgetRun(t)
	w.setPgid(4242, 4000)
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	report := w.tick()

	if got := w.groupsSignalled(); len(got) != 0 {
		t.Errorf("groups signalled = %v, want none", got)
	}
	if got := w.terminated(); !slices.Equal(got, []int{4242}) {
		t.Errorf("terminated = %v, want closeRunPane's wrapper SIGTERM [4242]", got)
	}
	assertActionContains(t, report, "group-kept", "does not lead its own process group")
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("the pane is still open")
	}
	if n := countEvents(w.journal(sbRun), events.RunRespawned); n != 1 {
		t.Errorf("run.respawned = %d, want 1", n)
	}
}

func TestSpawnBudgetUntiedWrapperFallsBackToClosePane(t *testing.T) {
	w, _ := liveBudgetRun(t)
	w.S.Tied = func(int64, string) bool { return false }
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	report := w.tick()

	if got := w.groupsSignalled(); len(got) != 0 {
		t.Errorf("groups signalled = %v, want none", got)
	}
	if got := w.terminated(); len(got) != 0 {
		t.Errorf("terminated = %v, want none", got)
	}
	assertActionContains(t, report, "group-kept", "not tied")
	assertActionContains(t, report, "pane-released", "closed pane")
	if n := countEvents(w.journal(sbRun), events.RunRespawned); n != 1 {
		t.Errorf("run.respawned = %d, want 1", n)
	}
}

func TestSpawnBudgetNoPidFallsBackToClosePane(t *testing.T) {
	w := backstopWorld(t)
	paneID := spawnBudgetRun(t, w)
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)
	if w.run(sbRun).WorkerPID != nil {
		t.Fatal("fixture: a wrapper pid is on record")
	}

	report := w.tick()

	assertActionContains(t, report, "group-kept", "no wrapper pid on record")
	assertActionContains(t, report, "pane-released", "closed pane")
	if !slices.Contains(w.Zellij.Closed, paneID) {
		t.Errorf("ClosePane was not called for %s: %v", paneID, w.Zellij.Closed)
	}
	if len(w.groupsSignalled())+len(w.terminated()) != 0 {
		t.Errorf("signalled something: groups %v, wrappers %v", w.groupsSignalled(), w.terminated())
	}
}

// -- T2: the boundary -------------------------------------------------------

func TestSpawnBudgetActsAtExactlyTheBudget(t *testing.T) {
	w, _ := liveBudgetRun(t)
	w.advanceBoth(sbBudget - time.Second)
	assertQuiet(t, w, 599)

	report := w.tick()
	if hasAction(report, "respawned") || hasAction(report, "exhausted") {
		t.Fatalf("acted at 599s: %v", report.Actions)
	}
	assertNoBudgetVerdict(t, w)

	w.advanceBoth(time.Second)
	assertQuiet(t, w, 600)
	report = w.tick()
	if !hasAction(report, "respawned") {
		t.Fatalf("did not act at 600s: %v", report.Actions)
	}
	respawned := eventsNamed(w.journal(sbRun), events.RunRespawned)
	if len(respawned) != 1 || fmt.Sprint(respawned[0].Data["elapsed_seconds"]) != "600" {
		t.Errorf("run.respawned = %v", respawned)
	}
}

// -- T3/T4: the cross-tick sequence -----------------------------------------

// respawnThenRevive drives T1 and T3: the backstop ends the pane, the next
// tick marks the run lost and revives it. Returns the old token and new pane.
func respawnThenRevive(t *testing.T, w *world) (string, string) {
	t.Helper()
	oldToken := w.run(sbRun).SpawnToken
	w.advanceBoth(sbBudget)
	w.tick()
	if n := countEvents(w.journal(sbRun), events.RunRespawned); n != 1 {
		t.Fatalf("respawn tick: run.respawned = %d, want 1", n)
	}
	if n := countEvents(w.journal(sbRun), events.RunLost); n != 0 {
		t.Fatalf("respawn tick already journalled run.lost")
	}

	w.tick()

	records := w.journal(sbRun)
	iResp := indexOf(records, events.RunRespawned, 0)
	iLost := indexOf(records, events.RunLost, iResp+1)
	iRev := indexOf(records, events.RunRevived, iLost+1)
	if iResp < 0 || iLost < 0 || iRev < 0 {
		t.Fatalf("want respawned < lost < revived, got indexes %d %d %d", iResp, iLost, iRev)
	}
	run := w.run(sbRun)
	if run.SpawnToken == "" || run.SpawnToken == oldToken {
		t.Fatalf("revived token %q, old %q: want a fresh one", run.SpawnToken, oldToken)
	}
	panes := w.workerPanes(worldSlavesTab)
	if len(panes) != 1 {
		t.Fatalf("worker panes after revive = %v, want one", panes)
	}
	return oldToken, panes[0].PaneID
}

func TestSpawnBudgetRedispatchGoesThroughLostAndRevive(t *testing.T) {
	w, _ := liveBudgetRun(t)
	oldToken, _ := respawnThenRevive(t, w)

	records := w.journal(sbRun)
	revived := eventsNamed(records, events.RunRevived)
	if fmt.Sprint(revived[len(revived)-1].Data[spawnBudgetSecondsKey]) != "600" {
		t.Errorf("run.revived spawn_budget_seconds = %v, want 600", revived[len(revived)-1].Data)
	}
	if n := countEvents(records, events.RunRespawned); n != 1 {
		t.Errorf("run.respawned = %d, want still 1", n)
	}

	// The old spawn is invalidated: its wrapper's exit no longer lands.
	w.record(sbRun, events.WorkerFinished, map[string]any{"exit_code": -15, "spawn": oldToken}, events.ActorWorker)
	if w.run(sbRun).WorkerExited() {
		t.Error("the old spawn's worker.finished landed on the revived run")
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Persona spawn wall-clock budget
func TestSpawnBudgetSecondSilenceExhaustsAndParks(t *testing.T) {
	w, _ := liveBudgetRun(t)
	_, newPane := respawnThenRevive(t, w)
	w.record(sbRun, events.WorkerStarted,
		map[string]any{"pid": 4343, "spawn": w.run(sbRun).SpawnToken}, events.ActorWorker)
	w.registerWrapper(4343, newPane)
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	report := w.tick()

	records := w.journal(sbRun)
	exhausted := eventsNamed(records, events.RunExhausted)
	if len(exhausted) != 1 {
		t.Fatalf("run.exhausted = %d, want 1 (actions %v)", len(exhausted), report.Actions)
	}
	if exhausted[0].Actor != events.ActorScheduler {
		t.Errorf("actor = %q", exhausted[0].Actor)
	}
	assertBudgetData(t, exhausted[0].Data, map[string]any{
		"run": sbRun, "step": "", "persona": "", "budget_seconds": 600, "elapsed_seconds": 600, "reason": "spawn-budget",
	})
	if n := countEvents(records, events.RunRespawned); n != 1 {
		t.Errorf("run.respawned = %d, want still 1", n)
	}
	if got := w.groupsSignalled(); !slices.Equal(got, []int{4242}) {
		t.Errorf("groups signalled = %v, want still [4242]", got)
	}
	assertActionContains(t, report, "exhausted", "already re-dispatched once")

	w.tick()
	parked, ok := lastParked(t, w, sbRun)
	if !ok {
		t.Fatal("park did not journal run.parked")
	}
	if g := gateData(t, parked); g["kind"] != GateKindExhausted {
		t.Errorf("human gate = %v, want kind exhausted", g)
	}
	if got := w.Beads.LabelsAdded[sbRun]; !slices.Contains(got, "needs-human") {
		t.Errorf("LabelsAdded = %v, want needs-human", got)
	}
}

// -- T5: a pane nothing can end ---------------------------------------------

// keepPaneMux is a ClosePane that does nothing — zellij with no client attached.
type keepPaneMux struct{ multiplexer.Client }

func (keepPaneMux) ClosePane(string, string) error { return nil }

func TestSpawnBudgetFailedCloseNeverStartsASecondPane(t *testing.T) {
	w := backstopWorld(t)
	paneID := spawnBudgetRun(t, w)
	w.S.Mux = keepPaneMux{w.S.Mux}
	// An UNREGISTERED pid: getpgid and kill both answer ESRCH.
	w.record(sbRun, events.WorkerStarted,
		map[string]any{"pid": 4999, "spawn": w.run(sbRun).SpawnToken}, events.ActorWorker)
	spawns := len(w.Zellij.Spawns)

	steady := func(label string) {
		t.Helper()
		records := w.journal(sbRun)
		if n := countEvents(records, events.RunLost) + countEvents(records, events.RunRevived); n != 0 {
			t.Errorf("%s: run.lost/run.revived journalled while the old pane stands", label)
		}
		if len(w.Zellij.Spawns) != spawns || len(w.workerPanes(worldSlavesTab)) != 1 {
			t.Errorf("%s: spawns %d -> %d, worker panes %v", label, spawns, len(w.Zellij.Spawns),
				w.workerPanes(worldSlavesTab))
		}
		if _, still := w.Zellij.Pane(paneID); !still {
			t.Errorf("%s: the old pane vanished", label)
		}
		if len(w.groupsSignalled())+len(w.terminated()) != 0 {
			t.Errorf("%s: signalled groups %v wrappers %v", label, w.groupsSignalled(), w.terminated())
		}
	}

	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)
	report := w.tick()
	if n := countEvents(w.journal(sbRun), events.RunRespawned); n != 1 {
		t.Fatalf("run.respawned = %d, want 1", n)
	}
	assertActionContains(t, report, "group-kept", "already gone")
	steady("respawn tick")

	w.advanceBoth(sbBudget - time.Second)
	assertQuiet(t, w, 1199)
	report = w.tick()
	if hasAction(report, "respawned") || hasAction(report, "exhausted") {
		t.Errorf("acted 599s after the respawn: %v", report.Actions)
	}
	if n := countEvents(w.journal(sbRun), events.RunExhausted); n != 0 {
		t.Errorf("run.exhausted = %d before a second budget", n)
	}
	steady("599s after")

	w.advanceBoth(time.Second)
	assertQuiet(t, w, 1200)
	w.tick()
	exhausted := eventsNamed(w.journal(sbRun), events.RunExhausted)
	if len(exhausted) != 1 || fmt.Sprint(exhausted[0].Data["elapsed_seconds"]) != "600" {
		t.Fatalf("run.exhausted = %v, want one with elapsed_seconds 600", exhausted)
	}
	steady("exhaust tick")
}

// -- T6: merge and deploy steps ---------------------------------------------

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#A silent run at merge or deploy is parked without a re-dispatch
func TestSpawnBudgetMergeOrDeployStepExhaustsAtOnce(t *testing.T) {
	for _, tc := range []struct {
		phase, step string
		exhausts    bool
	}{
		{"build.merge", "merge", true},
		{"build.deploy", "deploy", true},
		{"build-direct.finish", "finish", true},
		{"build-direct.merge", "merge", true},
		{"deploy.execute", "execute", true},
		{"build.merge-disposition", "merge-disposition", false},
		{"principal-planning.merge", "merge", false},
		{"build.implement", "implement", false},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			w, paneID := liveBudgetRun(t)
			w.record(sbRun, events.WorkerPhase, map[string]any{"phase": tc.phase}, events.ActorWorker)
			if got := w.run(sbRun).Phase; got != tc.phase {
				t.Fatalf("fixture: phase = %q", got)
			}
			w.advanceBoth(sbBudget)
			assertQuiet(t, w, 600)
			spawns := len(w.Zellij.Spawns)

			w.tick()

			records := w.journal(sbRun)
			want, other := events.RunRespawned, events.RunExhausted
			if tc.exhausts {
				want, other = events.RunExhausted, events.RunRespawned
			}
			got := eventsNamed(records, want)
			if len(got) != 1 || countEvents(records, other) != 0 {
				t.Fatalf("%s = %d, %s = %d", want, len(got), other, countEvents(records, other))
			}
			if got[0].Data["step"] != tc.step {
				t.Errorf("step = %v, want %q", got[0].Data["step"], tc.step)
			}
			if tc.exhausts {
				if len(w.groupsSignalled())+len(w.terminated()) != 0 {
					t.Errorf("signalled at a merge/deploy step: %v %v", w.groupsSignalled(), w.terminated())
				}
				if _, still := w.Zellij.Pane(paneID); !still {
					t.Error("the pane was closed by the backstop")
				}
				assertParkedWithoutRedispatch(t, w, spawns)
			}
		})
	}
}

// assertParkedWithoutRedispatch drives two more ticks after a run.exhausted
// and pins the park: a needs-human exhausted gate, and never a revive, a new
// spawn or a second pane. Park culls the parked pane, so reconcile then
// journals run.lost for it — bookkeeping, not a re-dispatch: revive skips an
// exhausted run, which the unchanged run.revived count and spawns pin.
func assertParkedWithoutRedispatch(t *testing.T, w *world, spawns int) {
	t.Helper()
	revived := countEvents(w.journal(sbRun), events.RunRevived)
	for tick := 1; tick <= 2; tick++ {
		report := w.tick()
		if n := countEvents(w.journal(sbRun), events.RunRevived); n != revived {
			t.Errorf("tick %d after exhaust: run.revived %d -> %d", tick, revived, n)
		}
		if len(actionsOf(report, "revived")) != 0 {
			t.Errorf("tick %d after exhaust: revived (actions %v)", tick, report.Actions)
		}
		if len(w.Zellij.Spawns) != spawns || len(w.workerPanes(worldSlavesTab)) > 1 {
			t.Errorf("tick %d after exhaust: spawns %d -> %d, worker panes %v", tick, spawns,
				len(w.Zellij.Spawns), w.workerPanes(worldSlavesTab))
		}
	}
	parked, ok := lastParked(t, w, sbRun)
	if !ok {
		t.Fatal("park did not journal run.parked")
	}
	if g := gateData(t, parked); g["kind"] != GateKindExhausted {
		t.Errorf("human gate = %v, want kind exhausted", g)
	}
	if got := w.Beads.LabelsAdded[sbRun]; !slices.Contains(got, "needs-human") {
		t.Errorf("LabelsAdded = %v, want needs-human", got)
	}
}

// A revived run silent at its merge step before its fresh wrapper re-reports
// a phase: worker.started folds Phase back to "starting", yet the step is the
// journal's last worker.phase, so the run is exhausted and parked, never
// re-dispatched.
func TestSpawnBudgetRevivedAtMergeStepExhausts(t *testing.T) {
	w, paneID := liveBudgetRun(t)
	w.record(sbRun, events.WorkerPhase, map[string]any{"phase": "build.merge"}, events.ActorWorker)
	w.Zellij.RemovePane(paneID)
	w.tick()
	if n := countEvents(w.journal(sbRun), events.RunRevived); n != 1 {
		t.Fatalf("fixture: run.revived = %d, want 1", n)
	}
	panes := w.workerPanes(worldSlavesTab)
	if len(panes) != 1 {
		t.Fatalf("fixture: worker panes after revive = %v, want one", panes)
	}
	w.record(sbRun, events.WorkerStarted,
		map[string]any{"pid": 4343, "spawn": w.run(sbRun).SpawnToken}, events.ActorWorker)
	w.registerWrapper(4343, panes[0].PaneID)
	if got := w.run(sbRun).Phase; got != "starting" {
		t.Fatalf("fixture: folded phase = %q, want starting", got)
	}
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)
	spawns := len(w.Zellij.Spawns)

	report := w.tick()

	records := w.journal(sbRun)
	exhausted := eventsNamed(records, events.RunExhausted)
	if len(exhausted) != 1 || countEvents(records, events.RunRespawned) != 0 {
		t.Fatalf("run.exhausted = %d, run.respawned = %d; want 1, 0 (actions %v)",
			len(exhausted), countEvents(records, events.RunRespawned), report.Actions)
	}
	if exhausted[0].Data["step"] != "merge" {
		t.Errorf("step = %v, want merge", exhausted[0].Data["step"])
	}
	assertActionContains(t, report, "exhausted", "merge or deploy step")
	if len(w.groupsSignalled())+len(w.terminated()) != 0 {
		t.Errorf("signalled at a merge step: %v %v", w.groupsSignalled(), w.terminated())
	}
	assertParkedWithoutRedispatch(t, w, spawns)
}

// -- T7: a re-spawn the pane journalled itself ------------------------------

func TestSpawnBudgetPaneRespawnCountsAsTheOne(t *testing.T) {
	w, _ := liveBudgetRun(t)
	w.record(sbRun, events.RunRespawned, map[string]any{"by": "pane", "persona": "x"}, events.ActorWorker)
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	report := w.tick()

	records := w.journal(sbRun)
	if n := countEvents(records, events.RunExhausted); n != 1 {
		t.Fatalf("run.exhausted = %d, want 1", n)
	}
	if n := countEvents(records, events.RunRespawned); n != 1 {
		t.Errorf("run.respawned = %d, want only the pane's", n)
	}
	assertActionContains(t, report, "exhausted", "its pane already re-spawned")
}

func TestSpawnBudgetPaneRespawnBeforeARevivedAttachIsSpent(t *testing.T) {
	w, paneID := liveBudgetRun(t)
	w.record(sbRun, events.RunRespawned, map[string]any{"by": "pane", "persona": "x"}, events.ActorWorker)
	w.Zellij.RemovePane(paneID)
	w.tick() // lost, then revived into a fresh pane
	if n := countEvents(w.journal(sbRun), events.RunRevived); n != 1 {
		t.Fatalf("fixture: run.revived = %d", n)
	}
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	w.tick()

	records := w.journal(sbRun)
	if n := countEvents(records, events.RunExhausted); n != 0 {
		t.Errorf("run.exhausted = %d, want 0", n)
	}
	var byScheduler int
	for _, r := range eventsNamed(records, events.RunRespawned) {
		if r.Data["by"] == spawnBudgetBy {
			byScheduler++
		}
	}
	if byScheduler != 1 {
		t.Errorf("scheduler run.respawned = %d, want 1", byScheduler)
	}
}

// -- T8: eligibility, one guard per row, each against an acting twin --------

// skipCase is one eligibility row: mutate the folded run, or place its pane
// outside the worker tabs, or mark it kept outside them by this tick's
// reconcile. The zero skipCase is the acting twin.
type skipCase struct {
	name    string
	mutate  func(*model.RunState)
	outside bool
	kept    bool
}

// directBudgetCheck runs the phase once, directly, against sbRun's folded
// state as the case shapes it — so no other phase of a tick reacts to the
// condition first and masks the guard under test.
func directBudgetCheck(t *testing.T, tc skipCase) (*world, TickReport) {
	t.Helper()
	w, paneID := liveBudgetRun(t)
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)
	snap, err := w.S.Mux.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	pane, found := snap.Pane(paneID)
	if !found {
		t.Fatal("fixture: pane missing from the snapshot")
	}
	tabs := tabSet(pane.TabID)
	if tc.outside {
		tabs = tabSet("no-such-tab")
	}
	if tc.kept {
		w.S.keptThisTick = map[string]struct{}{sbRun: {}}
	}
	run := w.run(sbRun)
	if tc.mutate != nil {
		tc.mutate(&run)
	}
	board := model.Board{Runs: map[string]model.RunState{sbRun: run}}
	report := TickReport{}
	if err := w.S.checkSpawnBudgets(board, snap, tabs, nil, &report); err != nil {
		t.Fatal(err)
	}
	return w, report
}

func TestSpawnBudgetSkipsRunsAnotherPhaseOwns(t *testing.T) {
	exitCode := int64(0)
	empty := ""
	for _, tc := range []skipCase{
		{name: "blocked", mutate: func(r *model.RunState) { r.Blocked = true }},
		{name: "exhausted", mutate: func(r *model.RunState) { r.Exhausted = true }},
		{name: "parked", mutate: func(r *model.RunState) { r.Lost, r.Exhausted = true, true }},
		{name: "lost", mutate: func(r *model.RunState) { r.Lost = true }},
		{name: "no pane", mutate: func(r *model.RunState) { r.PaneID = nil }},
		{name: "empty pane", mutate: func(r *model.RunState) { r.PaneID = &empty }},
		{name: "bead closed", mutate: func(r *model.RunState) { r.BeadClosed = true }},
		{name: "pr merged", mutate: func(r *model.RunState) {
			r.PR = &model.PullRequest{Number: 1, State: model.PrMerged}
		}},
		{name: "worker exited", mutate: func(r *model.RunState) { r.ExitCode = &exitCode }},
		{name: "worker failed", mutate: func(r *model.RunState) { r.Failure = "boom" }},
		{name: "pending question", mutate: func(r *model.RunState) {
			r.Questions = append(r.Questions, model.Question{ID: "q1", Text: "?", Actor: events.ActorWorker})
		}},
		{name: "handoff stuck", mutate: func(r *model.RunState) { r.HandoffStuck = true }},
		{name: "pane outside worker tabs", outside: true},
		{name: "kept outside worker tabs this tick", kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, report := directBudgetCheck(t, tc)
			assertNoBudgetVerdict(t, w)
			if len(report.Actions) != 0 {
				t.Errorf("actions = %v, want none", report.Actions)
			}
			if len(w.groupsSignalled())+len(w.terminated()) != 0 {
				t.Errorf("signalled: %v %v", w.groupsSignalled(), w.terminated())
			}
		})
	}
	t.Run("acting twin", func(t *testing.T) {
		w, report := directBudgetCheck(t, skipCase{})
		if n := countEvents(w.journal(sbRun), events.RunRespawned); n != 1 {
			t.Errorf("run.respawned = %d, want 1 (%v)", n, report.Actions)
		}
		if got := w.groupsSignalled(); !slices.Equal(got, []int{4242}) {
			t.Errorf("groups signalled = %v, want [4242]", got)
		}
	})
}

// -- T9: a fresh episode grants a fresh re-dispatch -------------------------

func TestSpawnBudgetResumeGrantsANewRedispatch(t *testing.T) {
	w, _ := liveBudgetRun(t)
	respawnThenRevive(t, w)
	w.record(sbRun, events.RunResumed, map[string]any{}, events.ActorScheduler)
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	w.tick()

	records := w.journal(sbRun)
	if n := countEvents(records, events.RunRespawned); n != 2 {
		t.Errorf("run.respawned = %d, want 2", n)
	}
	if n := countEvents(records, events.RunExhausted); n != 0 {
		t.Errorf("run.exhausted = %d, want 0", n)
	}
}

// -- T10: revive disabled ---------------------------------------------------

func TestSpawnBudgetReviveDisabledExhaustsAtOnce(t *testing.T) {
	w, paneID := liveBudgetRun(t)
	w.S.ReviveEnabled = false
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	report := w.tick()

	records := w.journal(sbRun)
	exhausted := eventsNamed(records, events.RunExhausted)
	if len(exhausted) != 1 || exhausted[0].Data["reason"] != spawnBudgetReason {
		t.Fatalf("run.exhausted = %v", exhausted)
	}
	if n := countEvents(records, events.RunRespawned); n != 0 {
		t.Errorf("run.respawned = %d, want 0", n)
	}
	assertActionContains(t, report, "exhausted", "revive is disabled")
	if _, still := w.Zellij.Pane(paneID); !still {
		t.Error("the backstop closed an exhausted run's pane")
	}
}

// -- T11: a budget the pane was never handed --------------------------------

// reattach re-records the run's current attach record as kind, without the
// spawn budget keys.
func reattach(t *testing.T, w *world, kind string) {
	t.Helper()
	spawned := eventsNamed(w.journal(sbRun), events.RunSpawned)
	data := maps.Clone(spawned[len(spawned)-1].Data)
	delete(data, spawnBudgetSecondsKey)
	delete(data, spawnBudgetPersonaKey)
	w.record(sbRun, kind, data, events.ActorScheduler)
}

func TestSpawnBudgetUnknownBudgetIsNotJudged(t *testing.T) {
	for _, tc := range []struct {
		name string
		with func(*testing.T, *world)
	}{
		{"hand-written run.spawned", func(t *testing.T, w *world) { reattach(t, w, events.RunSpawned) }},
		{"later run.adopted", func(t *testing.T, w *world) {
			spawned := eventsNamed(w.journal(sbRun), events.RunSpawned)
			w.record(sbRun, events.RunAdopted, maps.Clone(spawned[len(spawned)-1].Data), events.ActorScheduler)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := liveBudgetRun(t)
			tc.with(t, w)
			w.advanceBoth(100 * sbBudget)
			if q := w.S.quietFor(w.run(sbRun)); q == nil || *q < 100*600 {
				t.Fatalf("fixture: quiet = %v", q)
			}
			w.tick()
			assertNoBudgetVerdict(t, w)
		})
	}
}

// -- T12: the pane wedged at starting ---------------------------------------

func TestSpawnBudgetWedgedAtStartingIsEligible(t *testing.T) {
	w := backstopWorld(t)
	spawnBudgetRun(t, w)
	run := w.run(sbRun)
	if run.WorkerStarted || !run.AwaitingFirstReport {
		t.Fatalf("fixture: started %v awaiting %v", run.WorkerStarted, run.AwaitingFirstReport)
	}
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	w.tick()

	if n := countEvents(w.journal(sbRun), events.RunRespawned); n != 1 {
		t.Errorf("run.respawned = %d, want 1", n)
	}
}

// -- T13: elapsed rounding --------------------------------------------------

func TestSpawnBudgetElapsedRoundsHalfToEven(t *testing.T) {
	w, _ := liveBudgetRun(t)
	w.advanceBoth(sbBudget + 500*time.Millisecond)
	assertQuiet(t, w, 600.5)

	w.tick()

	respawned := eventsNamed(w.journal(sbRun), events.RunRespawned)
	if len(respawned) != 1 || fmt.Sprint(respawned[0].Data["elapsed_seconds"]) != "600" {
		t.Errorf("run.respawned = %v, want elapsed_seconds 600", respawned)
	}
}

// -- units -------------------------------------------------------------------

func TestSpawnBudgetFactsFromJournal(t *testing.T) {
	ts := func(sec int) string { return worldNow.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano) }
	ev := func(kind string, sec int, data map[string]any) events.Event {
		return events.Event{Event: kind, TS: ts(sec), Data: data}
	}
	budget := map[string]any{spawnBudgetSecondsKey: json.Number("600"), spawnBudgetPersonaKey: "p"}
	for _, tc := range []struct {
		name    string
		records []events.Event
		want    budgetFacts
	}{
		{"no attach", []events.Event{ev(events.RunClaimed, 0, nil)}, budgetFacts{}},
		{"spawned with a budget", []events.Event{ev(events.RunClaimed, 0, nil), ev(events.RunSpawned, 1, budget)},
			budgetFacts{known: true, budget: 600, persona: "p"}},
		{"zero budget", []events.Event{ev(events.RunSpawned, 1, map[string]any{spawnBudgetSecondsKey: json.Number("0")})},
			budgetFacts{}},
		{"adopted after", []events.Event{ev(events.RunSpawned, 1, budget), ev(events.RunAdopted, 2, budget)},
			budgetFacts{}},
		{"scheduler respawn this episode", []events.Event{
			ev(events.RunClaimed, 0, nil), ev(events.RunSpawned, 1, budget),
			ev(events.RunRespawned, 5, map[string]any{"by": "scheduler"}), ev(events.RunRevived, 6, budget),
		}, budgetFacts{known: true, budget: 600, persona: "p", schedulerRespawned: true,
			respawnAt: worldNow.Add(5 * time.Second), respawnAtOK: true}},
		{"scheduler respawn before a resume", []events.Event{
			ev(events.RunSpawned, 1, budget), ev(events.RunRespawned, 5, map[string]any{"by": "scheduler"}),
			ev(events.RunResumed, 6, nil),
		}, budgetFacts{known: true, budget: 600, persona: "p"}},
		{"scheduler respawn before a claim", []events.Event{
			ev(events.RunSpawned, 1, budget), ev(events.RunRespawned, 5, map[string]any{"by": "scheduler"}),
			ev(events.RunClaimed, 6, nil),
		}, budgetFacts{known: true, budget: 600, persona: "p"}},
		{"last reported phase survives a revive", []events.Event{
			ev(events.RunSpawned, 1, budget), ev(events.WorkerPhase, 2, map[string]any{"phase": "build.implement"}),
			ev(events.WorkerPhase, 3, map[string]any{"phase": "build.merge"}),
			ev(events.WorkerPhase, 4, map[string]any{}),
			ev(events.RunRevived, 5, budget), ev(events.WorkerStarted, 6, map[string]any{"pid": 1}),
		}, budgetFacts{known: true, budget: 600, persona: "p", lastReportedPhase: "build.merge"}},
		{"pane respawn after the attach", []events.Event{
			ev(events.RunSpawned, 1, budget), ev(events.RunRespawned, 2, map[string]any{"by": "pane"}),
		}, budgetFacts{known: true, budget: 600, persona: "p", paneRespawned: true}},
		{"pane respawn before the attach", []events.Event{
			ev(events.RunRespawned, 0, map[string]any{}), ev(events.RunRevived, 2, budget),
		}, budgetFacts{known: true, budget: 600, persona: "p"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := spawnBudgetFactsFrom(tc.records)
			if got.respawnAtOK && tc.want.respawnAtOK && got.respawnAt.Equal(tc.want.respawnAt) {
				got.respawnAt = tc.want.respawnAt
			}
			if got != tc.want {
				t.Errorf("facts = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSpawnBudgetJournalInt64(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want int64
		ok   bool
	}{
		{json.Number("600"), 600, true}, {json.Number("6.5"), 0, false}, {int64(7), 7, true}, {8, 8, true},
		{9.0, 9, true}, {9.5, 0, false}, {math.Inf(1), 0, false}, {math.NaN(), 0, false}, {"600", 0, false}, {nil, 0, false},
	} {
		got, ok := journalInt64(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("journalInt64(%#v) = %d, %v; want %d, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSpawnBudgetStepAndGrantPhases(t *testing.T) {
	for phase, want := range map[string]string{"build.merge": "merge", "starting": "", "": "", "deploy.a.b": "a.b"} {
		if got := stepOf(phase); got != want {
			t.Errorf("stepOf(%q) = %q, want %q", phase, got, want)
		}
	}
	var holding []string
	for _, p := range []string{"build.merge", "build.deploy", "build-direct.finish", "deploy.x", "deploy",
		"build.merge-disposition", "principal-planning.merge", "build.implement", "redeploy.x"} {
		if holdsMergeOrDeployGrants(p) {
			holding = append(holding, p)
		}
	}
	sort.Strings(holding)
	if want := []string{"build-direct.finish", "build.deploy", "build.merge", "deploy.x"}; !slices.Equal(holding, want) {
		t.Errorf("grant-holding = %v, want %v", holding, want)
	}
}

func TestSpawnBudgetMinBudgetFloor(t *testing.T) {
	w := newWorld(t)
	w.S.Config.SpawnBudget = config.SpawnBudget{
		DefaultSeconds: 900, FrontierSeconds: 1200, Personas: map[string]float64{"a": 450.7, "b": 2000},
	}
	if got := w.S.minSpawnBudgetSeconds(); got != 450 {
		t.Errorf("min = %d, want 450", got)
	}
	w.S.Config.SpawnBudget.Personas = map[string]float64{}
	if got := w.S.minSpawnBudgetSeconds(); got != 900 {
		t.Errorf("min = %d, want 900", got)
	}
}

// The floor gate: with the config raised after the spawn (minimum now 900),
// a run handed 600 is not read until quiet passes 900 — the documented delay,
// never an early act — and is then judged on the 600 it was handed.
func TestSpawnBudgetFloorSkipsBelowTheSmallestBudget(t *testing.T) {
	w, _ := liveBudgetRun(t)
	w.S.Config.SpawnBudget = config.SpawnBudget{DefaultSeconds: 900, FrontierSeconds: 900, Personas: map[string]float64{}}
	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)
	w.tick()
	assertNoBudgetVerdict(t, w)

	w.advanceBoth(300 * time.Second)
	w.tick()
	respawned := eventsNamed(w.journal(sbRun), events.RunRespawned)
	if len(respawned) != 1 || fmt.Sprint(respawned[0].Data["budget_seconds"]) != "600" {
		t.Errorf("run.respawned = %v, want one judged on the journalled 600", respawned)
	}
}

// endRunGroup honours closeRunPane's refusal rule and snapshot gate: the
// supervisor's home pane, a pane that is not one of this fleet's worker panes
// and a pane the snapshot no longer shows are never signalled — not as a
// group, and not by the fallback. The acting twin is T8's.
func TestSpawnBudgetRefusedPaneIsNeverSignalled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		home   bool
		shapes func(*multiplexer.Snapshot, string)
	}{
		{name: "home pane", home: true},
		{name: "absent from the snapshot", shapes: func(snap *multiplexer.Snapshot, paneID string) {
			snap.Panes = slices.DeleteFunc(snap.Panes, func(p multiplexer.PaneInfo) bool { return p.PaneID == paneID })
		}},
		{name: "not a worker candidate", shapes: func(snap *multiplexer.Snapshot, paneID string) {
			for i := range snap.Panes {
				if snap.Panes[i].PaneID == paneID {
					snap.Panes[i].IsWorkerCandidate = false
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, paneID := liveBudgetRun(t)
			w.advanceBoth(sbBudget)
			assertQuiet(t, w, 600)
			snap, err := w.S.Mux.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			pane, _ := snap.Pane(paneID)
			if tc.shapes != nil {
				tc.shapes(&snap, paneID)
			}
			var home *string
			if tc.home {
				home = &paneID
			}
			board := model.Board{Runs: map[string]model.RunState{sbRun: w.run(sbRun)}}
			report := TickReport{}
			if err := w.S.checkSpawnBudgets(board, snap, tabSet(pane.TabID), home, &report); err != nil {
				t.Fatal(err)
			}
			if n := countEvents(w.journal(sbRun), events.RunRespawned); n != 1 {
				t.Fatalf("run.respawned = %d, want 1", n)
			}
			if len(w.groupsSignalled())+len(w.terminated()) != 0 {
				t.Errorf("signalled a refused pane: groups %v wrappers %v", w.groupsSignalled(), w.terminated())
			}
			if hasAction(report, "pane-released") || hasAction(report, "group-kept") {
				t.Errorf("acted on a refused pane: %v", report.Actions)
			}
			if _, still := w.Zellij.Pane(paneID); !still {
				t.Error("the refused pane was closed")
			}
		})
	}
}
