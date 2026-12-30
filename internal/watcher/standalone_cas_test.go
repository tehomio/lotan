package watcher_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/watcher"
)

func setupPendingStandaloneAction(t *testing.T) (hubstore.Store, *watcher.StandaloneEngine, *stubRemediator, hubstore.Incident, hubstore.IncidentAction) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "watcher.db")
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    dbPath,
	})
	if err != nil {
		t.Fatalf("hubstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rem := &stubRemediator{}
	reg := watcher.NewRegistry()
	if err := reg.Register(rem); err != nil {
		t.Fatalf("Register stubRemediator: %v", err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	eng, err := watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
		Store: st,
		Reg:   reg,
		Config: watcher.StandaloneConfig{
			HubRepoID: "local/app",
			Remediations: map[string]watcher.StandaloneRemediationConfig{
				"restart_api": {
					Plugin:          rem.Name(),
					Action:          "restart",
					Enabled:         true,
					RequireApproval: true,
				},
			},
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewStandaloneEngine: %v", err)
	}

	up, err := st.UpsertIncident(ctx, hubstore.Incident{
		HubRepoID:   "local/app",
		Fingerprint: "api-down",
		SourceKind:  "probe",
		CheckName:   "api_health",
		Service:     "api",
		Title:       "api unhealthy",
		Severity:    "sev2",
		Status:      "awaiting_approval",
		FirstSeenAt: now,
		LastSeenAt:  now,
		UpdatedAt:   now,
	})
	if err != nil {
		t.Fatalf("UpsertIncident: %v", err)
	}

	act := hubstore.IncidentAction{
		ActionID:   "act-cas-1",
		IncidentID: up.Incident.IncidentID,
		HubRepoID:  "local/app",
		Playbook:   "restart_api",
		Plugin:     rem.Name(),
		TargetRef:  "api",
		Tier:       1,
		Status:     "pending_approval",
		ParamsJSON: "{}",
		ResultJSON: "{}",
		StartedAt:  now,
	}
	if err := st.UpsertIncidentAction(ctx, act); err != nil {
		t.Fatalf("UpsertIncidentAction: %v", err)
	}
	return st, eng, rem, up.Incident, act
}

func TestDecideLocalActionConcurrentApproveExecutesOnce(t *testing.T) {
	st, eng, rem, inc, act := setupPendingStandaloneAction(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 1, 0, 0, time.UTC)

	const workers = 16
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		executed  atomic.Int32
		failed    atomic.Int32
	)
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			<-start
			res, err := watcher.DecideLocalAction(ctx, st, eng, act.ActionID, true, fmt.Sprintf("op-%d", id), "go", now)
			if err != nil {
				failed.Add(1)
				return
			}
			succeeded.Add(1)
			if res.Executed {
				executed.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := succeeded.Load(); got != 1 {
		t.Fatalf("succeeded calls = %d, want 1 (failed=%d)", got, failed.Load())
	}
	if got := failed.Load(); got != workers-1 {
		t.Fatalf("failed calls = %d, want %d", got, workers-1)
	}
	if got := executed.Load(); got != 1 {
		t.Fatalf("res.Executed count = %d, want 1", got)
	}
	if got := rem.executed.Load(); got != 1 {
		t.Fatalf("remediation Execute calls = %d, want 1", got)
	}

	gotAct, err := st.GetIncidentAction(ctx, act.ActionID)
	if err != nil {
		t.Fatalf("GetIncidentAction: %v", err)
	}
	if gotAct.Status != "succeeded" {
		t.Fatalf("final action status = %q, want succeeded", gotAct.Status)
	}
	gotInc, err := st.GetIncident(ctx, inc.IncidentID)
	if err != nil {
		t.Fatalf("GetIncident: %v", err)
	}
	if gotInc.Status != "resolved" {
		t.Fatalf("final incident status = %q, want resolved", gotInc.Status)
	}
	events, err := st.ListIncidentEvents(ctx, inc.IncidentID, 50)
	if err != nil {
		t.Fatalf("ListIncidentEvents: %v", err)
	}
	decidedEvents := 0
	for _, ev := range events {
		if ev.Kind == "approval_decided" {
			decidedEvents++
		}
	}
	if decidedEvents != 1 {
		t.Fatalf("approval_decided events = %d, want 1", decidedEvents)
	}
}

func TestDecideLocalActionConcurrentApproveAndRejectNeverClobbers(t *testing.T) {
	st, eng, rem, inc, act := setupPendingStandaloneAction(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 1, 0, 0, time.UTC)

	const perSide = 8
	start := make(chan struct{})
	var (
		wg            sync.WaitGroup
		approveWins   atomic.Int32
		rejectWins    atomic.Int32
		totalFailures atomic.Int32
	)
	wg.Add(perSide * 2)
	for i := range perSide {
		go func(id int) {
			defer wg.Done()
			<-start
			if _, err := watcher.DecideLocalAction(ctx, st, eng, act.ActionID, true, fmt.Sprintf("approver-%d", id), "approve", now); err != nil {
				totalFailures.Add(1)
				return
			}
			approveWins.Add(1)
		}(i)
		go func(id int) {
			defer wg.Done()
			<-start
			if _, err := watcher.DecideLocalAction(ctx, st, eng, act.ActionID, false, fmt.Sprintf("rejector-%d", id), "reject", now); err != nil {
				totalFailures.Add(1)
				return
			}
			rejectWins.Add(1)
		}(i)
	}
	close(start)
	wg.Wait()

	wins := approveWins.Load() + rejectWins.Load()
	if wins != 1 {
		t.Fatalf("total winners = %d (approve=%d, reject=%d), want 1", wins, approveWins.Load(), rejectWins.Load())
	}
	if got := totalFailures.Load(); got != perSide*2-1 {
		t.Fatalf("total failures = %d, want %d", got, perSide*2-1)
	}

	gotAct, err := st.GetIncidentAction(ctx, act.ActionID)
	if err != nil {
		t.Fatalf("GetIncidentAction: %v", err)
	}
	gotInc, err := st.GetIncident(ctx, inc.IncidentID)
	if err != nil {
		t.Fatalf("GetIncident: %v", err)
	}
	if approveWins.Load() == 1 {
		if rem.executed.Load() != 1 {
			t.Fatalf("approve won but Execute calls = %d, want 1", rem.executed.Load())
		}
		if gotAct.Status != "succeeded" || gotInc.Status != "resolved" {
			t.Fatalf("approve won but final state action=%q incident=%q, want succeeded/resolved", gotAct.Status, gotInc.Status)
		}
	} else {
		if rem.executed.Load() != 0 {
			t.Fatalf("reject won but Execute calls = %d, want 0", rem.executed.Load())
		}
		if gotAct.Status != "rejected" || gotInc.Status != "escalated" {
			t.Fatalf("reject won but final state action=%q incident=%q, want rejected/escalated", gotAct.Status, gotInc.Status)
		}
	}
}

func TestRunOnceConcurrentApprovedDispatchExecutesOnce(t *testing.T) {
	st, eng, rem, _, act := setupPendingStandaloneAction(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 1, 0, 0, time.UTC)

	// Approve without an engine so the action rests in status="approved".
	res, err := watcher.DecideLocalAction(ctx, st, nil, act.ActionID, true, "operator", "approved for next run", now)
	if err != nil {
		t.Fatalf("DecideLocalAction(engine=nil): %v", err)
	}
	if res.Executed || res.Action.Status != "approved" {
		t.Fatalf("DecideLocalAction(engine=nil) = %+v, want status=approved executed=false", res)
	}

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			<-start
			if _, err := eng.RunOnce(ctx); err != nil {
				t.Errorf("RunOnce: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := rem.executed.Load(); got != 1 {
		t.Fatalf("remediation Execute calls across concurrent RunOnce = %d, want 1", got)
	}
	gotAct, err := st.GetIncidentAction(ctx, act.ActionID)
	if err != nil {
		t.Fatalf("GetIncidentAction: %v", err)
	}
	if gotAct.Status != "succeeded" {
		t.Fatalf("final action status = %q, want succeeded", gotAct.Status)
	}
}
