package scheduler

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/watchdog"
	"github.com/tehomio/lotan/internal/worker"
)

// -- fixtures ----------------------------------------------------------------

const whRun = sbRun

// healthWorld is a world whose spawn budget is far longer than anything these
// rows advance the clock by, so phase 8.5 never fires first: the watchdog is
// the only phase judging the silence.
func healthWorld(t *testing.T) (*world, string) {
	t.Helper()
	w := newWorld(t)
	w.S.Config.SpawnBudget = config.SpawnBudget{
		DefaultSeconds: 86400, FrontierSeconds: 86400, Personas: map[string]float64{},
	}
	return w, spawnBudgetRun(t, w)
}

// writeHeartbeat writes the run's worker-heartbeat.json for its CURRENT spawn
// token, last advanced age ago on the scheduler's clock.
func writeHeartbeat(t *testing.T, w *world, age time.Duration, rateLimited bool) {
	t.Helper()
	dir := w.S.Config.RunDir(whRun)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	hb := worker.ACPHeartbeat{
		Spawn:       w.run(whRun).SpawnToken,
		EventSeq:    7,
		LastEventAt: w.clock.now.Add(-age).UTC().Format(time.RFC3339Nano),
		TurnActive:  true,
		RateLimited: rateLimited,
	}
	if err := worker.WriteACPHeartbeat(dir, hb); err != nil {
		t.Fatal(err)
	}
}

func watchdogRespawns(w *world) []events.Event {
	var found []events.Event
	for _, rec := range eventsNamed(w.journal(whRun), events.RunRespawned) {
		if by, _ := rec.Data["by"].(string); by == workerWatchdogBy {
			found = append(found, rec)
		}
	}
	return found
}

// -- unresponsive workers ----------------------------------------------------

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogReplacesAnUnresponsiveWorker(t *testing.T) {
	w, paneID := healthWorld(t)
	oldToken := w.run(whRun).SpawnToken
	w.advanceBoth(20 * time.Minute) // past stall.grace_seconds (900)
	writeHeartbeat(t, w, 20*time.Minute, false)

	report := w.tick()

	respawns := watchdogRespawns(w)
	if len(respawns) != 1 {
		t.Fatalf("watchdog run.respawned = %d, want 1 (actions %v)", len(respawns), report.Actions)
	}
	if got := respawns[0].Data["state"]; got != string(watchdog.Unresponsive) {
		t.Errorf("state = %v, want unresponsive", got)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("the unresponsive worker's pane is still open")
	}
	if n := countEvents(w.journal(whRun), events.RunExhausted); n != 0 {
		t.Errorf("run.exhausted = %d, want 0", n)
	}

	// The next tick loses the run and revive refills it with a new identity.
	w.tick()
	if n := countEvents(w.journal(whRun), events.RunRevived); n != 1 {
		t.Fatalf("run.revived = %d, want 1", n)
	}
	if w.run(whRun).SpawnToken == oldToken {
		t.Error("the replacement kept the replaced worker's spawn token")
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogLeavesAHealthyWorkerAlone(t *testing.T) {
	cases := []struct {
		name string
		hb   func(t *testing.T, w *world)
	}{
		{"fresh heartbeat", func(t *testing.T, w *world) { writeHeartbeat(t, w, time.Minute, false) }},
		{"rate limited", func(t *testing.T, w *world) { writeHeartbeat(t, w, 20*time.Minute, true) }},
		{"no heartbeat", func(*testing.T, *world) {}},
		{"another spawn's heartbeat", func(t *testing.T, w *world) {
			writeHeartbeat(t, w, 20*time.Minute, false)
			dir := w.S.Config.RunDir(whRun)
			hb, err := worker.ReadACPHeartbeat(dir)
			if err != nil {
				t.Fatal(err)
			}
			hb.Spawn = "someone-else"
			if err := worker.WriteACPHeartbeat(dir, hb); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, paneID := healthWorld(t)
			w.advanceBoth(20 * time.Minute)
			tc.hb(t, w)

			w.tick()

			if n := len(watchdogRespawns(w)); n != 0 {
				t.Errorf("watchdog replaced a healthy worker (%d run.respawned)", n)
			}
			if _, still := w.Zellij.Pane(paneID); !still {
				t.Error("the pane was closed")
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogHoldsAWorkerWithAJournalSignOfLife(t *testing.T) {
	w, paneID := healthWorld(t)
	w.advanceBoth(20 * time.Minute)
	writeHeartbeat(t, w, 20*time.Minute, false)
	w.record(whRun, events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)

	w.tick()

	if n := len(watchdogRespawns(w)); n != 0 {
		t.Errorf("watchdog replaced a worker whose agent just journalled (%d run.respawned)", n)
	}
	if _, still := w.Zellij.Pane(paneID); !still {
		t.Error("the pane was closed")
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogBoundsReplacementsThenParks(t *testing.T) {
	w, _ := healthWorld(t)
	for i := 1; i <= watchdog.DefaultMaxReplacements; i++ {
		w.advanceBoth(20 * time.Minute)
		writeHeartbeat(t, w, 20*time.Minute, false)
		w.tick() // ends the pane
		w.tick() // revive refills it
		if got := len(watchdogRespawns(w)); got != i {
			t.Fatalf("after failure %d: watchdog respawns = %d, want %d", i, got, i)
		}
		if got := countEvents(w.journal(whRun), events.RunRevived); got != i {
			t.Fatalf("after failure %d: run.revived = %d, want %d", i, got, i)
		}
	}

	w.advanceBoth(20 * time.Minute)
	writeHeartbeat(t, w, 20*time.Minute, false)
	report := w.tick()

	if got := len(watchdogRespawns(w)); got != watchdog.DefaultMaxReplacements {
		t.Errorf("watchdog respawns = %d, want it to stop at %d", got, watchdog.DefaultMaxReplacements)
	}
	exhausted := eventsNamed(w.journal(whRun), events.RunExhausted)
	if len(exhausted) != 1 || exhausted[0].Data["reason"] != workerWatchdogReason {
		t.Fatalf("run.exhausted = %v, want one with reason %q", exhausted, workerWatchdogReason)
	}
	assertActionContains(t, report, "exhausted", "already replaced")
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogNeverReplacesAtAMergeStep(t *testing.T) {
	w, _ := healthWorld(t)
	w.record(whRun, events.WorkerPhase, map[string]any{"phase": "build.merge"}, events.ActorWorker)
	w.advanceBoth(20 * time.Minute)
	writeHeartbeat(t, w, 20*time.Minute, false)

	report := w.tick()

	if n := len(watchdogRespawns(w)); n != 0 {
		t.Errorf("a worker at the merge step was replaced (%d run.respawned)", n)
	}
	assertActionContains(t, report, "exhausted", "merge or deploy step")
}

// -- crashed workers ---------------------------------------------------------

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogReplacesACrashedWrapper(t *testing.T) {
	w, paneID := healthWorld(t)
	// worker.started recorded pid 4242, but nothing holds it: SIGKILLed, so
	// no worker.finished / worker.failed ever followed.
	w.record(whRun, events.WorkerStarted,
		map[string]any{"pid": 4242, "spawn": w.run(whRun).SpawnToken}, events.ActorWorker)
	w.advanceBoth(3 * time.Minute) // past guardrails.dead_worker_grace_seconds (120)

	report := w.tick()

	respawns := watchdogRespawns(w)
	if len(respawns) != 1 || respawns[0].Data["state"] != string(watchdog.Crashed) {
		t.Fatalf("watchdog respawns = %v, want one crashed (actions %v)", respawns, report.Actions)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Error("the crashed worker's pane is still open")
	}
	w.tick()
	if n := countEvents(w.journal(whRun), events.RunRevived); n != 1 {
		t.Errorf("run.revived = %d, want 1", n)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogKeepsALiveWrapperAndAFreshExit(t *testing.T) {
	t.Run("live wrapper", func(t *testing.T) {
		w, paneID := healthWorld(t)
		liveWrapper(t, w, 4242, paneID)
		w.advanceBoth(3 * time.Minute)

		w.tick()

		if n := len(watchdogRespawns(w)); n != 0 {
			t.Errorf("a live wrapper was replaced (%d run.respawned)", n)
		}
	})
	t.Run("gone inside the grace", func(t *testing.T) {
		w, _ := healthWorld(t)
		w.record(whRun, events.WorkerStarted,
			map[string]any{"pid": 4242, "spawn": w.run(whRun).SpawnToken}, events.ActorWorker)
		w.advanceBoth(30 * time.Second)

		w.tick()

		if n := len(watchdogRespawns(w)); n != 0 {
			t.Errorf("a wrapper gone for 30s was replaced (%d run.respawned)", n)
		}
	})
	t.Run("reported its exit", func(t *testing.T) {
		w, _ := healthWorld(t)
		w.record(whRun, events.WorkerStarted,
			map[string]any{"pid": 4242, "spawn": w.run(whRun).SpawnToken}, events.ActorWorker)
		w.record(whRun, events.WorkerFailed,
			map[string]any{"exit_code": 1, "spawn": w.run(whRun).SpawnToken}, events.ActorWorker)
		w.advanceBoth(3 * time.Minute)

		report := w.tick()

		if n := len(watchdogRespawns(w)); n != 0 {
			t.Errorf("watchdog took phase 9's run (%d run.respawned)", n)
		}
		if !hasAction(report, "released-dead-worker") {
			t.Errorf("phase 9 did not release the run: %v", report.Actions)
		}
	})
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogOffWithItsThresholds(t *testing.T) {
	w, _ := healthWorld(t)
	w.S.Config.Stall.Enabled = false
	w.S.Config.Guardrails.DeadWorkerGraceSeconds = 0
	w.record(whRun, events.WorkerStarted,
		map[string]any{"pid": 4242, "spawn": w.run(whRun).SpawnToken}, events.ActorWorker)
	w.advanceBoth(20 * time.Minute)
	writeHeartbeat(t, w, 20*time.Minute, false)

	w.tick()

	if n := len(watchdogRespawns(w)); n != 0 {
		t.Errorf("a disabled watchdog replaced a worker (%d run.respawned)", n)
	}
	if strings.Contains(strings.Join(w.tick().Errors, "\n"), "watchdog") {
		t.Error("a disabled watchdog reported an error")
	}
}

// -- invariants the first review found broken -------------------------------

// A replacement whose pane close is a silent no-op (zellij with no client
// attached) must not park the run's fate forever: held off within the grace,
// then exhausted for a person.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogExhaustsAReplacementWhosePaneNeverClosed(t *testing.T) {
	w, paneID := healthWorld(t)
	w.S.Mux = adaptFake(failingZellij{Client: w.Zellij, closeNoop: true})
	w.advanceBoth(20 * time.Minute)
	writeHeartbeat(t, w, 20*time.Minute, false)

	w.tick()
	if _, still := w.Zellij.Pane(paneID); !still {
		t.Fatal("fixture: the no-op close took the pane")
	}
	w.advanceBoth(time.Minute)
	w.tick()
	if n := len(watchdogRespawns(w)); n != 1 || countEvents(w.journal(whRun), events.RunExhausted) != 0 {
		t.Fatalf("inside the grace: respawns = %d, exhausted = %d, want 1 and 0",
			n, countEvents(w.journal(whRun), events.RunExhausted))
	}

	w.advanceBoth(workerReplacementGrace)
	w.tick()

	exhausted := eventsNamed(w.journal(whRun), events.RunExhausted)
	if len(exhausted) != 1 || exhausted[0].Data["reason"] != workerWatchdogReason {
		t.Fatalf("run.exhausted = %v, want one with reason %q", exhausted, workerWatchdogReason)
	}
	if n := len(watchdogRespawns(w)); n != 1 {
		t.Errorf("watchdog respawns = %d, want it to stay at 1", n)
	}
}

// A worker that journals its exit and leaves between the board snapshot and
// the pid probe is phase 9's, not a crash.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestWorkerWatchdogLeavesAnExitJournalledDuringTheProbe(t *testing.T) {
	w, _ := healthWorld(t)
	token := w.run(whRun).SpawnToken
	w.record(whRun, events.WorkerStarted, map[string]any{"pid": 4242, "spawn": token}, events.ActorWorker)
	w.advanceBoth(3 * time.Minute)
	w.S.OpenProcess = func(int) (terminate.Process, error) {
		w.record(whRun, events.WorkerFailed, map[string]any{"exit_code": 1, "spawn": token}, events.ActorWorker)
		return nil, syscall.ESRCH
	}

	w.tick()

	if n := len(watchdogRespawns(w)); n != 0 {
		t.Errorf("watchdog replaced a worker that had reported its exit (%d run.respawned)", n)
	}
}
