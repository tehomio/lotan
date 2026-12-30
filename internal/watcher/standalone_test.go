package watcher_test

import (
	"context"
	"path/filepath"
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
	st, eng, _, _, _ := newStandaloneApprovalFixture(t)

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
}

func TestDecideLocalActionApproveDuringResolveKeepsIncidentResolved(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	st, eng, _, _, rem := newStandaloneApprovalFixture(t)
	rep, err := eng.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	actID := rep.Checks[0].ActionID
	incID := rep.Checks[0].IncidentID

	wrapped := &fakeResolveOnApproveStore{
		Store:     st,
		resolveAt: now.Add(time.Minute),
	}
	if _, err := watcher.DecideLocalAction(ctx, wrapped, eng, actID, true, "op", "approve", now.Add(time.Minute)); err == nil {
		t.Fatal("DecideLocalAction(approve) unexpectedly succeeded when incident resolved mid-approval")
	}
	if wrapped.resolveErr != nil {
		t.Fatalf("injected ResolveIncident failed: %v", wrapped.resolveErr)
	}

	inc, err := st.GetIncident(ctx, incID)
	if err != nil {
		t.Fatalf("GetIncident: %v", err)
	}
	if inc.Status != "resolved" {
		t.Fatalf("incident status = %q, want resolved", inc.Status)
	}

	act, err := st.GetIncidentAction(ctx, actID)
	if err != nil {
		t.Fatalf("GetIncidentAction: %v", err)
	}
	if act.Status != "suppressed" || act.CompletedAt == nil {
		t.Fatalf("action = status %q completed_at=%v, want suppressed with completed_at set", act.Status, act.CompletedAt)
	}

	if rem.executed.Load() != 0 {
		t.Fatalf("expected 0 remediation executions on resolved incident, got %d", rem.executed.Load())
	}
}

func TestStandaloneRejectionDoesNotReopenApprovalUntilNewEpisode(t *testing.T) {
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
	rem := &fakeRemediationPlugin{name: "fake-rem"}
	notifier := &fakeNotifierPlugin{name: "fake-notifier"}

	reg := watcher.NewRegistry()
	for _, p := range []watcher.Plugin{probe, rem, notifier} {
		if err := reg.Register(p); err != nil {
			t.Fatalf("Register(%s): %v", p.Name(), err)
		}
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	eng, err := watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
		Store: st,
		Reg:   reg,
		Config: watcher.StandaloneConfig{
			HubRepoID: "standalone",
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
			Notifiers: map[string]watcher.StandaloneNotifierConfig{
				"ops": {
					Enabled: true,
					Plugin:  "fake-notifier",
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

	// Cycle 1: failing check opens incident and requests Tier 1 approval.
	rep, err := eng.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce cycle 1: %v", err)
	}
	if rep.PendingApprovals != 1 || len(rep.Checks) != 1 || rep.Checks[0].ActionID == "" {
		t.Fatalf("cycle 1 expected 1 pending approval, got %+v", rep)
	}
	actA := rep.Checks[0].ActionID
	incID := rep.Checks[0].IncidentID
	if got := notifier.countKind("approval_pending"); got != 1 {
		t.Fatalf("cycle 1 approval_pending notifications = %d, want 1", got)
	}

	// Operator rejects the pending approval -> action rejected, incident escalated.
	dec, err := watcher.DecideLocalAction(ctx, st, eng, actA, false, "operator", "handle manually", now.Add(10*time.Second))
	if err != nil {
		t.Fatalf("DecideLocalAction(reject): %v", err)
	}
	if dec.Action.Status != "rejected" || dec.Incident.Status != "escalated" {
		t.Fatalf("reject result = action:%q incident:%q, want rejected/escalated", dec.Action.Status, dec.Incident.Status)
	}

	// Cycle 2: check is still failing; must NOT re-open approval, flip status, or re-notify.
	rep, err = eng.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce cycle 2: %v", err)
	}
	if rep.PendingApprovals != 0 || rep.Checks[0].ActionID != "" || rep.Checks[0].ActionStatus != "" {
		t.Fatalf("cycle 2 after rejection unexpectedly opened/reported action: %+v", rep)
	}
	inc, err := st.GetIncident(ctx, incID)
	if err != nil {
		t.Fatalf("GetIncident after cycle 2: %v", err)
	}
	if inc.Status != "escalated" || inc.ApprovalID != "" {
		t.Fatalf("incident after cycle 2 = status:%q approval_id:%q, want escalated/empty", inc.Status, inc.ApprovalID)
	}
	actions, err := st.ListIncidentActions(ctx, hubstore.IncidentActionFilter{IncidentID: incID, Limit: 20})
	if err != nil {
		t.Fatalf("ListIncidentActions after cycle 2: %v", err)
	}
	if len(actions) != 1 || actions[0].ActionID != actA || actions[0].Status != "rejected" {
		t.Fatalf("actions after cycle 2 = %+v, want only rejected %s", actions, actA)
	}
	if got := notifier.countKind("approval_pending"); got != 1 {
		t.Fatalf("cycle 2 approval_pending notifications = %d, want 1", got)
	}
	if rem.executed.Load() != 0 {
		t.Fatalf("remediation executions = %d, want 0", rem.executed.Load())
	}

	// Cycle 3: check recovers -> incident resolves, ending the episode.
	probe.status = watcher.StatusOK
	rep, err = eng.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce cycle 3 (recovery): %v", err)
	}
	if rep.Resolved != 1 {
		t.Fatalf("cycle 3 Resolved = %d, want 1", rep.Resolved)
	}

	// Cycle 4: fresh failure starts a new episode -> remediation is evaluated again.
	probe.status = watcher.StatusFailing
	rep, err = eng.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce cycle 4 (new episode): %v", err)
	}
	if rep.IncidentsOpened != 1 || rep.PendingApprovals != 1 || rep.Checks[0].ActionID == "" || rep.Checks[0].ActionID == actA {
		t.Fatalf("cycle 4 new episode expected fresh pending approval != %s, got %+v", actA, rep)
	}
	inc, err = st.GetIncident(ctx, incID)
	if err != nil {
		t.Fatalf("GetIncident after cycle 4: %v", err)
	}
	if inc.Status != "awaiting_approval" || inc.ApprovalID != rep.Checks[0].ActionID {
		t.Fatalf("incident after cycle 4 = status:%q approval_id:%q, want awaiting_approval/%s", inc.Status, inc.ApprovalID, rep.Checks[0].ActionID)
	}
	if got := notifier.countKind("approval_pending"); got != 2 {
		t.Fatalf("cycle 4 approval_pending notifications = %d, want 2", got)
	}
}
