package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
	"github.com/tehomio/lotan/internal/zellij"
)

const hbRunID = "tevel-hb1"

func heartbeatStallWorld(t *testing.T, spawnToken, provider string) (*Scheduler, *store.Store, *zellij.Fake, *watchClock, string) {
	t.Helper()
	s, st, zf, _, _, clock := newWatchScheduler(t)
	s.Config.Stall.GraceSeconds = 60
	s.Config.Stall.FirstReportGraceSeconds = 0
	s.Config.Stall.SettleSeconds = 1
	s.Sleep = func(float64) {}
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, hbRunID)
	mustRecord(t, st, hbRunID, events.RunClaimed, map[string]any{"bead": hbRunID, "domain": "rust"}, events.ActorScheduler)
	spawnData := map[string]any{"pane_id": paneID, "tab_id": tabID, "spawn": spawnToken}
	if provider != "" {
		spawnData["provider"] = provider
	}
	mustRecord(t, st, hbRunID, events.RunSpawned, spawnData, events.ActorScheduler)
	mustRecord(t, st, hbRunID, events.WorkerStarted, map[string]any{"spawn": spawnToken}, events.ActorWorker)
	mustRecord(t, st, hbRunID, events.WorkerPhase, map[string]any{"phase": "build"}, events.ActorWorker)
	return s, st, zf, clock, paneID
}

func writeTestHeartbeat(t *testing.T, s *Scheduler, runID string, hb worker.ACPHeartbeat) worker.ACPHeartbeat {
	t.Helper()
	if err := worker.WriteACPHeartbeat(s.Config.RunDir(runID), hb); err != nil {
		t.Fatalf("WriteACPHeartbeat: %v", err)
	}
	got, err := worker.ReadACPHeartbeat(s.Config.RunDir(runID))
	if err != nil {
		t.Fatalf("ReadACPHeartbeat: %v", err)
	}
	return got
}

func runStallPass(t *testing.T, s *Scheduler, st *store.Store) *TickReport {
	t.Helper()
	report := &TickReport{}
	if err := s.checkStalledPanes(loadBoard(t, st), multiplexer.Snapshot{}, nil, report); err != nil {
		t.Fatalf("checkStalledPanes: %v", err)
	}
	return report
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestStallsHeartbeatAdvancingEventSeqClearsWithoutDumpScreen(t *testing.T) {
	s, st, zf, clock, _ := heartbeatStallWorld(t, "spawn-1", events.ProviderAgyGemini)
	// Seed a prior stall so we prove an advancing heartbeat retracts it too.
	mustRecord(t, st, hbRunID, events.RunStalled, map[string]any{"reason": "earlier stall"}, events.ActorScheduler)

	t0 := clock.now
	writeTestHeartbeat(t, s, hbRunID, worker.ACPHeartbeat{
		Spawn:         "spawn-1",
		EventSeq:      3,
		LastEventAt:   t0.Format(time.RFC3339Nano),
		TurnActive:    true,
		LastEventKind: "tool_start",
	})

	// During settle, the worker advances event_seq and last_event_at.
	s.Sleep = func(float64) {
		clock.advance(time.Second)
		writeTestHeartbeat(t, s, hbRunID, worker.ACPHeartbeat{
			Spawn:         "spawn-1",
			EventSeq:      4,
			LastEventAt:   clock.now.Format(time.RFC3339Nano),
			TurnActive:    true,
			LastEventKind: "tool_end",
		})
	}

	clock.advance(65 * time.Second)
	report := runStallPass(t, s, st)

	if len(zf.Dumped) != 0 {
		t.Errorf("DumpScreen called %v, want zero calls with a matching heartbeat", zf.Dumped)
	}
	if stalledAction(report) {
		t.Errorf("unexpected stalled action on advancing heartbeat: %+v", report.Actions)
	}
	if !hasAction(*report, "unstalled") {
		t.Errorf("expected unstalled action when heartbeat advanced, got %+v", report.Actions)
	}
	if loadBoard(t, st).Runs[hbRunID].Stalled {
		t.Error("run remained stalled after advancing event_seq")
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestStallsHeartbeatUnchangedDigestConfirmsStallWithoutDumpScreen(t *testing.T) {
	s, st, zf, clock, _ := heartbeatStallWorld(t, "spawn-2", events.ProviderAgyGemini)
	hb := writeTestHeartbeat(t, s, hbRunID, worker.ACPHeartbeat{
		Spawn:         "spawn-2",
		EventSeq:      7,
		LastEventAt:   clock.now.Format(time.RFC3339Nano),
		TurnActive:    true,
		LastEventKind: "message_delta",
	})

	clock.advance(65 * time.Second)
	report := runStallPass(t, s, st)

	if len(zf.Dumped) != 0 {
		t.Errorf("DumpScreen called %v, want zero calls with a matching heartbeat", zf.Dumped)
	}
	if !stalledAction(report) {
		t.Fatalf("expected stalled action on unchanged heartbeat digest, got %+v", report.Actions)
	}
	run := loadBoard(t, st).Runs[hbRunID]
	if !run.Stalled {
		t.Fatal("run is not marked stalled")
	}
	rec := lastEventOfKind(t, st, hbRunID, events.RunStalled)
	sum := sha256.Sum256([]byte(hb.StateDigest))
	wantDigest := hex.EncodeToString(sum[:])[:StallDigestChars]
	if got, _ := rec.Data["digest"].(string); got != wantDigest {
		t.Errorf("run.stalled digest = %q, want %q", got, wantDigest)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestStallsHeartbeatRateLimitedDrivesProviderHoldWithoutDumpScreen(t *testing.T) {
	s, st, zf, clock, paneID := heartbeatStallWorld(t, "spawn-3", events.ProviderAgyGemini)
	// Put clean non-429 text on the screen so any hold MUST come from the
	// structured heartbeat, never from screen scraping or budget.ClassifyScreen.
	zf.Screens[paneID] = []string{"clean terminal output with no error text"}

	writeTestHeartbeat(t, s, hbRunID, worker.ACPHeartbeat{
		Spawn:           "spawn-3",
		EventSeq:        5,
		LastEventAt:     clock.now.Format(time.RFC3339Nano),
		TurnActive:      true,
		LastEventKind:   "message_end",
		RateLimited:     true,
		RateLimitDetail: "RESOURCE_EXHAUSTED: quota exceeded",
	})

	clock.advance(65 * time.Second)
	report := runStallPass(t, s, st)

	if len(zf.Dumped) != 0 {
		t.Errorf("DumpScreen called %v, want zero calls with a matching heartbeat", zf.Dumped)
	}
	if !hasAction(*report, ProviderHoldKind) {
		t.Fatalf("expected %s action from heartbeat rate_limited, got actions=%+v errors=%v",
			ProviderHoldKind, report.Actions, report.Errors)
	}
	foundDetail := false
	for _, a := range report.Actions {
		if a.Kind == ProviderHoldKind && strings.Contains(a.Detail, "RESOURCE_EXHAUSTED: quota exceeded") {
			foundDetail = true
		}
	}
	if !foundDetail {
		t.Errorf("provider-hold action did not include rate_limit_detail: %+v", report.Actions)
	}
	if _, _, held := s.providerHeld(events.ProviderAgyGemini); !held {
		t.Errorf("provider %s is not held after heartbeat rate_limited", events.ProviderAgyGemini)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestStallsFallsBackToDumpScreenWhenHeartbeatAbsentOrMismatchedSpawn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *Scheduler, now time.Time)
	}{
		{
			name:  "absent heartbeat",
			setup: func(*testing.T, *Scheduler, time.Time) {},
		},
		{
			name: "mismatched spawn token",
			setup: func(t *testing.T, s *Scheduler, now time.Time) {
				writeTestHeartbeat(t, s, hbRunID, worker.ACPHeartbeat{
					Spawn:         "stale-previous-spawn",
					EventSeq:      99,
					LastEventAt:   now.Format(time.RFC3339Nano),
					TurnActive:    true,
					LastEventKind: "tool_start",
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, zf, clock, paneID := heartbeatStallWorld(t, "current-spawn", events.ProviderAnthropic)
			zf.Screens[paneID] = []string{"frozen screen\nError: 429 Too Many Requests\n> "}
			tc.setup(t, s, clock.now)

			clock.advance(65 * time.Second)
			report := runStallPass(t, s, st)

			if len(zf.Dumped) != 2 {
				t.Errorf("DumpScreen calls = %d (%v), want 2 on fallback", len(zf.Dumped), zf.Dumped)
			}
			if !stalledAction(report) {
				t.Errorf("expected stalled action on screen fallback, got %+v", report.Actions)
			}
			if !hasAction(*report, ProviderHoldKind) {
				t.Errorf("expected provider-hold from screen 429 fallback, got %+v", report.Actions)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestPaneActivityCountsMatchingWorkerHeartbeat(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", "")
	w, _ := liveBudgetRun(t)
	w.record(sbRun, events.WorkerPhase, map[string]any{"phase": "build-direct.merge"}, events.ActorWorker)
	spawnToken := w.run(sbRun).SpawnToken
	if spawnToken == "" {
		t.Fatal("fixture: expected non-empty SpawnToken")
	}

	w.advanceBoth(sbBudget)
	assertQuiet(t, w, 600)

	// A mismatched-spawn heartbeat does not count as pane activity.
	writeTestHeartbeat(t, w.S, sbRun, worker.ACPHeartbeat{
		Spawn:         "other-spawn",
		EventSeq:      10,
		LastEventAt:   w.clock.now.Add(-time.Second).Format(time.RFC3339Nano),
		TurnActive:    true,
		LastEventKind: "tool_start",
	})
	if _, ok := w.S.latestPaneActivity(w.run(sbRun)); ok {
		t.Fatal("mismatched-spawn heartbeat must not count as pane activity")
	}

	// A matching heartbeat with advancing event_seq and recent last_event_at
	// counts as activity and holds the spawn-budget backstop.
	writeTestHeartbeat(t, w.S, sbRun, worker.ACPHeartbeat{
		Spawn:         spawnToken,
		EventSeq:      11,
		LastEventAt:   w.clock.now.Add(-time.Second).Format(time.RFC3339Nano),
		TurnActive:    true,
		LastEventKind: "tool_start",
	})

	report := w.tick()
	assertNoBudgetVerdict(t, w)
	assertActionContains(t, report, "budget-held", "worker heartbeat activity")

	// Once the heartbeat itself ages past the budget, the run is judged again.
	w.advanceBoth(sbBudget)
	w.tick()
	if n := countEvents(w.journal(sbRun), events.RunExhausted); n != 1 {
		t.Errorf("run.exhausted after heartbeat aged out = %d, want 1", n)
	}
}
