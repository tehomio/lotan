package watcher_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/watcher"
)

func newStandaloneApprovalFixture(t *testing.T) (
	hubstore.Store,
	*watcher.StandaloneEngine,
	*fakeProbePlugin,
	*fakeSilencePlugin,
	*fakeRemediationPlugin,
) {
	t.Helper()
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(t.TempDir(), "hub.sqlite"),
	})
	if err != nil {
		t.Fatalf("hubstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	probe := &fakeProbePlugin{name: "fake-probe", status: watcher.StatusFailing}
	silence := &fakeSilencePlugin{name: "fake-silence"}
	rem := &fakeRemediationPlugin{name: "fake-rem"}

	reg := watcher.NewRegistry()
	for _, p := range []watcher.Plugin{probe, silence, rem} {
		if err := reg.Register(p); err != nil {
			t.Fatalf("Register(%s): %v", p.Name(), err)
		}
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	eng, err := watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
		Store: st,
		Reg:   reg,
		Config: watcher.StandaloneConfig{
			HubRepoID:       "standalone",
			SilenceProvider: "maint",
			Providers: map[string]watcher.StandaloneProviderConfig{
				"maint": {Plugin: "fake-silence"},
			},
			Checks: map[string]watcher.StandaloneCheckConfig{
				"api_health": {
					Enabled:          true,
					Service:          "api",
					Plugin:           "fake-probe",
					FailureThreshold: 1,
					Severity:         watcher.SeveritySev2,
					Remediation:      "restart_api",
				},
			},
			Remediations: map[string]watcher.StandaloneRemediationConfig{
				"restart_api": {
					Enabled:         true,
					Plugin:          "fake-rem",
					Action:          "restart",
					RequireApproval: true,
				},
			},
		},
		Now: func() time.Time {
			now = now.Add(time.Minute)
			return now
		},
	})
	if err != nil {
		t.Fatalf("NewStandaloneEngine: %v", err)
	}
	return st, eng, probe, silence, rem
}

func TestStandaloneWithdrawsPendingApprovalsOnRecoveryAndSuppression(t *testing.T) {
	ctx := context.Background()

	t.Run("StatusOK withdraws pending approval and blocks late approve", func(t *testing.T) {
		st, eng, probe, _, rem := newStandaloneApprovalFixture(t)

		rep, err := eng.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce failing: %v", err)
		}
		if rep.PendingApprovals != 1 || len(rep.Checks) != 1 || rep.Checks[0].ActionID == "" {
			t.Fatalf("expected 1 pending approval, got report=%+v", rep)
		}
		actID := rep.Checks[0].ActionID
		incID := rep.Checks[0].IncidentID

		// Check recovers to StatusOK.
		probe.status = watcher.StatusOK
		rep, err = eng.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce recovered: %v", err)
		}
		if rep.Resolved != 1 {
			t.Fatalf("expected Resolved=1, got %d", rep.Resolved)
		}

		act, err := st.GetIncidentAction(ctx, actID)
		if err != nil {
			t.Fatalf("GetIncidentAction: %v", err)
		}
		if act.Status != "suppressed" || act.CompletedAt == nil {
			t.Fatalf("expected action withdrawn (suppressed, completed_at set), got status=%q completed_at=%v", act.Status, act.CompletedAt)
		}
		inc, err := st.GetIncident(ctx, incID)
		if err != nil {
			t.Fatalf("GetIncident: %v", err)
		}
		if inc.Status != "resolved" || inc.ApprovalID != "" {
			t.Fatalf("expected resolved incident with cleared approval_id, got status=%q approval_id=%q", inc.Status, inc.ApprovalID)
		}

		if _, err := watcher.DecideLocalAction(ctx, st, eng, actID, true, "op", "late", time.Now().UTC()); err == nil {
			t.Fatal("expected DecideLocalAction to fail after recovery withdrawal")
		}
		if rem.executed.Load() != 0 {
			t.Fatalf("expected 0 remediation executions after recovery, got %d", rem.executed.Load())
		}
	})

	t.Run("StatusSuppressed withdraws pending approval and blocks late approve", func(t *testing.T) {
		st, eng, _, silence, rem := newStandaloneApprovalFixture(t)

		rep, err := eng.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce failing: %v", err)
		}
		actID := rep.Checks[0].ActionID
		incID := rep.Checks[0].IncidentID

		// Maintenance silence suppresses the check.
		silence.silenced = true
		silence.reason = "planned maintenance"
		if _, err := eng.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce suppressed: %v", err)
		}

		act, err := st.GetIncidentAction(ctx, actID)
		if err != nil {
			t.Fatalf("GetIncidentAction: %v", err)
		}
		if act.Status != "suppressed" || act.CompletedAt == nil {
			t.Fatalf("expected action withdrawn (suppressed, completed_at set), got status=%q completed_at=%v", act.Status, act.CompletedAt)
		}
		inc, err := st.GetIncident(ctx, incID)
		if err != nil {
			t.Fatalf("GetIncident: %v", err)
		}
		if inc.Status != "open" || inc.ApprovalID != "" {
			t.Fatalf("expected open incident with cleared approval_id, got status=%q approval_id=%q", inc.Status, inc.ApprovalID)
		}

		if _, err := watcher.DecideLocalAction(ctx, st, eng, actID, true, "op", "late", time.Now().UTC()); err == nil {
			t.Fatal("expected DecideLocalAction to fail after suppression withdrawal")
		}
		if rem.executed.Load() != 0 {
			t.Fatalf("expected 0 remediation executions after suppression, got %d", rem.executed.Load())
		}
	})
}

func TestDecideLocalActionRejectsNonActiveIncidents(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	for _, terminalStatus := range []string{"resolved", "suppressed"} {
		t.Run(terminalStatus, func(t *testing.T) {
			st, eng, _, _, rem := newStandaloneApprovalFixture(t)

			rep, err := eng.RunOnce(ctx)
			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			actID := rep.Checks[0].ActionID
			incID := rep.Checks[0].IncidentID

			// Simulate an out-of-band status transition leaving a stale pending_approval row behind.
			if terminalStatus == "resolved" {
				if _, err := st.ResolveIncident(ctx, incID, "operator", "manual resolve", now); err != nil {
					t.Fatalf("ResolveIncident: %v", err)
				}
			} else {
				inc, err := st.GetIncident(ctx, incID)
				if err != nil {
					t.Fatalf("GetIncident: %v", err)
				}
				inc.Status = "suppressed"
				inc.SuppressedBy = "operator"
				inc.UpdatedAt = now
				if err := st.UpdateIncident(ctx, inc); err != nil {
					t.Fatalf("UpdateIncident: %v", err)
				}
			}

			for _, approve := range []bool{true, false} {
				if _, err := watcher.DecideLocalAction(ctx, st, eng, actID, approve, "op", "stale", now); err == nil {
					t.Fatalf("DecideLocalAction(approve=%v) unexpectedly succeeded for %s incident", approve, terminalStatus)
				}
			}
			if rem.executed.Load() != 0 {
				t.Fatalf("expected 0 remediation executions for %s incident, got %d", terminalStatus, rem.executed.Load())
			}
			inc, err := st.GetIncident(ctx, incID)
			if err != nil {
				t.Fatalf("GetIncident: %v", err)
			}
			if inc.Status != terminalStatus {
				t.Fatalf("incident status mutated to %q, want %q", inc.Status, terminalStatus)
			}
		})
	}
}

func TestStandaloneApprovedActionNotExecutedAfterMidCycleRecoveryOrSuppression(t *testing.T) {
	ctx := context.Background()

	t.Run("approve mid-cycle then recover performs zero executions", func(t *testing.T) {
		st, eng, probe, _, rem := newStandaloneApprovalFixture(t)

		rep, err := eng.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce failing: %v", err)
		}
		actID := rep.Checks[0].ActionID
		incID := rep.Checks[0].IncidentID

		// Next patrol sees StatusOK, but an operator approves --local db (engine=nil)
		// while the check probe is in flight.
		probe.status = watcher.StatusOK
		var approveErr error
		probe.onProbe = func() {
			probe.onProbe = nil
			var res watcher.LocalDecisionResult
			res, approveErr = watcher.DecideLocalAction(ctx, st, nil, actID, true, "op", "approve mid-cycle", time.Date(2026, 6, 1, 12, 2, 0, 0, time.UTC))
			if approveErr == nil && (res.Action.Status != "approved" || res.Incident.Status != "remediating") {
				t.Errorf("mid-cycle approve = action=%q incident=%q, want approved/remediating", res.Action.Status, res.Incident.Status)
			}
		}

		rep, err = eng.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce recovering: %v", err)
		}
		if approveErr != nil {
			t.Fatalf("mid-cycle DecideLocalAction: %v", approveErr)
		}
		if rep.Resolved != 1 {
			t.Fatalf("expected Resolved=1, got %d", rep.Resolved)
		}

		// Follow-up patrol calls runApprovedActions; must perform 0 executions.
		if _, err := eng.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce follow-up: %v", err)
		}
		if rem.executed.Load() != 0 {
			t.Fatalf("expected 0 remediation executions after mid-cycle recovery, got %d", rem.executed.Load())
		}
		act, err := st.GetIncidentAction(ctx, actID)
		if err != nil {
			t.Fatalf("GetIncidentAction: %v", err)
		}
		if act.Status != "suppressed" || act.CompletedAt == nil {
			t.Fatalf("expected approved action suppressed with completed_at, got status=%q completed_at=%v", act.Status, act.CompletedAt)
		}
		inc, err := st.GetIncident(ctx, incID)
		if err != nil {
			t.Fatalf("GetIncident: %v", err)
		}
		if inc.Status != "resolved" || inc.ApprovalID != "" {
			t.Fatalf("expected resolved incident with cleared approval_id, got status=%q approval_id=%q", inc.Status, inc.ApprovalID)
		}
	})

	t.Run("approve mid-cycle then silence suppresses approved action", func(t *testing.T) {
		st, eng, probe, silence, rem := newStandaloneApprovalFixture(t)

		rep, err := eng.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce failing: %v", err)
		}
		actID := rep.Checks[0].ActionID
		incID := rep.Checks[0].IncidentID

		silence.silenced = true
		silence.reason = "maintenance window"
		var approveErr error
		probe.onProbe = func() {
			probe.onProbe = nil
			_, approveErr = watcher.DecideLocalAction(ctx, st, nil, actID, true, "op", "approve mid-cycle", time.Date(2026, 6, 1, 12, 2, 0, 0, time.UTC))
		}

		if _, err := eng.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce suppressed: %v", err)
		}
		if approveErr != nil {
			t.Fatalf("mid-cycle DecideLocalAction: %v", approveErr)
		}
		if _, err := eng.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce follow-up: %v", err)
		}
		if rem.executed.Load() != 0 {
			t.Fatalf("expected 0 remediation executions after suppression, got %d", rem.executed.Load())
		}
		act, err := st.GetIncidentAction(ctx, actID)
		if err != nil {
			t.Fatalf("GetIncidentAction: %v", err)
		}
		if act.Status != "suppressed" || act.CompletedAt == nil {
			t.Fatalf("expected approved action suppressed, got status=%q completed_at=%v", act.Status, act.CompletedAt)
		}
		inc, err := st.GetIncident(ctx, incID)
		if err != nil {
			t.Fatalf("GetIncident: %v", err)
		}
		if inc.Status != "open" || inc.ApprovalID != "" {
			t.Fatalf("expected open incident with cleared approval_id, got status=%q approval_id=%q", inc.Status, inc.ApprovalID)
		}
	})
}

func TestStandaloneRunApprovedActionsRefusesInactiveIncident(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st, eng, probe, _, rem := newStandaloneApprovalFixture(t)

	rep, err := eng.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce failing: %v", err)
	}
	actID := rep.Checks[0].ActionID
	incID := rep.Checks[0].IncidentID

	// Approve without executing (simulates --local db without --config).
	if _, err := watcher.DecideLocalAction(ctx, st, nil, actID, true, "op", "approve", now); err != nil {
		t.Fatalf("DecideLocalAction: %v", err)
	}
	// Resolve the incident out-of-band while the action is still 'approved'.
	if _, err := st.ResolveIncident(ctx, incID, "op", "resolved manually", now.Add(time.Minute)); err != nil {
		t.Fatalf("ResolveIncident: %v", err)
	}

	// Even with the playbook disabled, runApprovedActions must suppress the stale approved action.
	disabledEng, err := watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
		Store: st,
		Reg:   watcher.NewRegistry(),
		Config: watcher.StandaloneConfig{
			HubRepoID: "standalone",
			Remediations: map[string]watcher.StandaloneRemediationConfig{
				"restart_api": {Enabled: false, Plugin: "fake-rem", Action: "restart", RequireApproval: true},
			},
		},
		Now: func() time.Time { return now.Add(2 * time.Minute) },
	})
	if err != nil {
		t.Fatalf("NewStandaloneEngine(disabled): %v", err)
	}
	if _, err := disabledEng.RunOnce(ctx); err != nil {
		t.Fatalf("disabledEng.RunOnce: %v", err)
	}

	act, err := st.GetIncidentAction(ctx, actID)
	if err != nil {
		t.Fatalf("GetIncidentAction: %v", err)
	}
	if act.Status != "suppressed" || act.CompletedAt == nil {
		t.Fatalf("expected stale approved action suppressed even with disabled playbook, got status=%q completed_at=%v", act.Status, act.CompletedAt)
	}

	// Re-running with the enabled engine must still perform 0 executions.
	probe.status = watcher.StatusOK
	if _, err := eng.RunOnce(ctx); err != nil {
		t.Fatalf("eng.RunOnce: %v", err)
	}
	if rem.executed.Load() != 0 {
		t.Fatalf("expected 0 executions on resolved incident, got %d", rem.executed.Load())
	}
}

func TestDecideLocalActionConcurrentResolveNeverFlipsToRemediating(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	for i := range 16 {
		st, eng, probe, _, rem := newStandaloneApprovalFixture(t)
		rep, err := eng.RunOnce(ctx)
		if err != nil {
			t.Fatalf("iter %d RunOnce: %v", i, err)
		}
		actID := rep.Checks[0].ActionID
		incID := rep.Checks[0].IncidentID

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _ = watcher.DecideLocalAction(ctx, st, nil, actID, true, "op", "approve", now.Add(time.Minute))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _ = st.ResolveIncident(ctx, incID, "watcher-standalone", "check recovered", now.Add(time.Minute))
		}()
		close(start)
		wg.Wait()

		// After the concurrent resolve, incident must be resolved (never flipped back to remediating).
		inc, err := st.GetIncident(ctx, incID)
		if err != nil {
			t.Fatalf("iter %d GetIncident: %v", i, err)
		}
		if inc.Status != "resolved" {
			t.Fatalf("iter %d incident status = %q, want resolved (concurrent approve overwrote resolve)", i, inc.Status)
		}

		// Follow-up patrol must never execute any action for the resolved incident.
		probe.status = watcher.StatusOK
		if _, err := eng.RunOnce(ctx); err != nil {
			t.Fatalf("iter %d follow-up RunOnce: %v", i, err)
		}
		if rem.executed.Load() != 0 {
			t.Fatalf("iter %d remediation executed %d times on resolved incident, want 0", i, rem.executed.Load())
		}
		act, err := st.GetIncidentAction(ctx, actID)
		if err != nil {
			t.Fatalf("iter %d GetIncidentAction: %v", i, err)
		}
		if act.Status == "succeeded" || act.Status == "approved" || act.Status == "dispatched" {
			t.Fatalf("iter %d action ended in %q on resolved incident", i, act.Status)
		}
	}
}
