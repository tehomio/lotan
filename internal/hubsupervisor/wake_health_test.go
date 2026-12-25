package hubsupervisor_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func TestWakeHealthConsecutiveSkipsEscalateAndReset(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	var changes atomic.Int32
	tracker := &hubsupervisor.WakeHealthTracker{
		Store:    st,
		Audit:    st,
		OnChange: func() { changes.Add(1) },
		Now:      func() time.Time { return now },
	}

	ev := hubsupervisor.WakeOutcomeEvent{
		Flow:         supervisorflows.AlertsFlowName,
		Target:       "zaphon",
		Repo:         repoID,
		SupervisorID: "sup-1",
		Outcome:      hubsupervisor.WakeOutcomeSkipped,
		Reason:       "mcp-server-unhealthy:zaphon",
	}

	// Skips 1 and 2 stay below the default threshold of 3.
	for i, outcome := range []string{hubsupervisor.WakeOutcomeSkipped, hubsupervisor.WakeOutcomeDegraded} {
		ev.Outcome = outcome
		w, cleared, err := tracker.RecordWakeOutcome(ctx, ev)
		if err != nil {
			t.Fatalf("skip %d: %v", i+1, err)
		}
		if w != nil || cleared != "" {
			t.Fatalf("skip %d: got wake=%+v cleared=%q, want nil/empty", i+1, w, cleared)
		}
	}

	// Skip 3 reaches threshold and emits supervisor-wake-skipped with sev1 facts.
	ev.Outcome = hubsupervisor.WakeOutcomeDropped
	w3, cleared, err := tracker.RecordWakeOutcome(ctx, ev)
	if err != nil {
		t.Fatalf("skip 3: %v", err)
	}
	if w3 == nil || cleared != "" {
		t.Fatalf("skip 3: got wake=%+v cleared=%q, want escalation wake", w3, cleared)
	}
	if w3.Kind != hubsupervisor.WakeSupervisorWakeSkipped || w3.Flow != hubsupervisor.WakeHealthFlowName {
		t.Fatalf("skip 3 wake = %s/%s, want %s/%s", w3.Flow, w3.Kind, hubsupervisor.WakeHealthFlowName, hubsupervisor.WakeSupervisorWakeSkipped)
	}
	sev3, atRisk3, _ := supervisorflows.Classify(w3.Flow, w3.Kind, w3.Severity, w3.Facts)
	if sev3 != supervisorflows.Sev1 {
		t.Fatalf("Classify(skip 3) = %s, want sev1", sev3)
	}
	wantCause := hubsupervisor.WakeSkipCause(supervisorflows.AlertsFlowName, "zaphon")
	if got := supervisorflows.Cause(w3.Flow, w3.Kind, w3.Repo, w3.Target, w3.Facts); got != wantCause {
		t.Fatalf("Cause = %q, want %q", got, wantCause)
	}
	if changes.Load() != 1 {
		t.Fatalf("OnChange calls = %d, want 1", changes.Load())
	}

	// Skip 4 worsens ConditionRank so supervisorflows.Worse detects progression.
	ev.Outcome = hubsupervisor.WakeOutcomeSkipped
	w4, _, err := tracker.RecordWakeOutcome(ctx, ev)
	if err != nil || w4 == nil {
		t.Fatalf("skip 4: wake=%+v err=%v, want escalation wake", w4, err)
	}
	sev4, atRisk4, _ := supervisorflows.Classify(w4.Flow, w4.Kind, w4.Severity, w4.Facts)
	worse, what := supervisorflows.Worse(
		supervisorflows.NewSnapshot(sev3, atRisk3, w3.Facts),
		supervisorflows.NewSnapshot(sev4, atRisk4, w4.Facts),
	)
	if !worse || !strings.Contains(what, "condition 3->4") {
		t.Fatalf("Worse(3->4) = (%v, %q), want (true, condition 3->4)", worse, what)
	}

	// An "ok" ack (empty outcome is also accepted as "ok") resets the counter and returns the cleared cause.
	ev.Outcome = ""
	ev.Reason = ""
	wOK, clearedOK, err := tracker.RecordWakeOutcome(ctx, ev)
	if err != nil {
		t.Fatalf("ok ack: %v", err)
	}
	if wOK != nil || clearedOK != wantCause {
		t.Fatalf("ok ack: wake=%+v cleared=%q, want nil / %q", wOK, clearedOK, wantCause)
	}

	// Counter was reset: two more skips do not escalate.
	ev.Outcome = hubsupervisor.WakeOutcomeSkipped
	for i := range 2 {
		w, c, err := tracker.RecordWakeOutcome(ctx, ev)
		if err != nil || w != nil || c != "" {
			t.Fatalf("post-reset skip %d: wake=%+v cleared=%q err=%v, want none", i+1, w, c, err)
		}
	}

	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: "supervisor.wake_skipped"})
	if err != nil || len(audits) == 0 {
		t.Fatalf("audit rows for supervisor.wake_skipped = %d (err=%v), want >= 1", len(audits), err)
	}
}

func TestWakeHealthWatermarkStalenessEscalatesOnceAndClears(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	tracker := &hubsupervisor.WakeHealthTracker{
		Store: st,
		Audit: st,
		Now:   func() time.Time { return now },
	}

	sources := map[string]config.AlertSource{
		"zaphon": {
			Enabled:    true,
			Transport:  "mcp",
			TargetRepo: repoID,
		},
	}

	// Seed an initial alerts watermark at t0.
	putAlertsState := func(stateJSON string, at time.Time) {
		t.Helper()
		if err := st.PutFlowState(ctx, hubstore.FlowState{
			FlowName:      supervisorflows.AlertsFlowName,
			StateKey:      "poll:zaphon",
			SchemaVersion: 1,
			StateJSON:     stateJSON,
			UpdatedAt:     at,
		}); err != nil {
			t.Fatalf("PutFlowState: %v", err)
		}
	}
	putAlertsState(`{"last_acked_at":"2026-12-24T12:00:00Z","channels":{"alerts":"100"}}`, now)

	// At t0 + 20m (< 30m default stale window): no escalation.
	now = now.Add(20 * time.Minute)
	wakes, cleared, err := tracker.CheckAlertWatermarks(ctx, sources, 5*time.Minute)
	if err != nil || len(wakes) != 0 || len(cleared) != 0 {
		t.Fatalf("at +20m: wakes=%d cleared=%v err=%v, want none", len(wakes), cleared, err)
	}

	// Even if MCP last_polled_at updates when a poll wake is sent, the watermark
	// has not advanced. At t0 + 35m (>= 30m): escalate once.
	now = now.Add(15 * time.Minute)
	putAlertsState(`{"last_polled_at":"2026-12-24T12:35:00Z","last_acked_at":"2026-12-24T12:00:00Z","channels":{"alerts":"100"}}`, now)
	wakes, cleared, err = tracker.CheckAlertWatermarks(ctx, sources, 5*time.Minute)
	if err != nil {
		t.Fatalf("at +35m: %v", err)
	}
	if len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeAlertWatermarkStale {
		t.Fatalf("at +35m: wakes=%+v, want 1 alert-watermark-stale", wakes)
	}
	if len(cleared) != 0 {
		t.Fatalf("at +35m: cleared=%v, want empty", cleared)
	}
	wantCause := hubsupervisor.AlertWatermarkCause("zaphon")
	if got := supervisorflows.Cause(wakes[0].Flow, wakes[0].Kind, wakes[0].Repo, wakes[0].Target, wakes[0].Facts); got != wantCause {
		t.Fatalf("watermark cause = %q, want %q", got, wantCause)
	}

	// Still stale at t0 + 45m: must NOT re-escalate within the same stale window.
	now = now.Add(10 * time.Minute)
	wakes, cleared, err = tracker.CheckAlertWatermarks(ctx, sources, 5*time.Minute)
	if err != nil || len(wakes) != 0 || len(cleared) != 0 {
		t.Fatalf("at +45m: wakes=%d cleared=%v err=%v, want silent", len(wakes), cleared, err)
	}

	// Watermark advances at t0 + 50m: clears the escalation.
	now = now.Add(5 * time.Minute)
	putAlertsState(`{"last_acked_at":"2026-12-24T12:50:00Z","channels":{"alerts":"101"}}`, now)
	wakes, cleared, err = tracker.CheckAlertWatermarks(ctx, sources, 5*time.Minute)
	if err != nil || len(wakes) != 0 {
		t.Fatalf("at +50m: wakes=%+v err=%v, want 0 wakes", wakes, err)
	}
	if len(cleared) != 1 || cleared[0] != wantCause {
		t.Fatalf("at +50m: cleared=%v, want [%q]", cleared, wantCause)
	}

	// Going stale again in a new window (+35m later) escalates once more.
	now = now.Add(35 * time.Minute)
	wakes, cleared, err = tracker.CheckAlertWatermarks(ctx, sources, 5*time.Minute)
	if err != nil || len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeAlertWatermarkStale || len(cleared) != 0 {
		t.Fatalf("new stale window: wakes=%+v cleared=%v err=%v, want 1 wake", wakes, cleared, err)
	}
}

func TestHostWakeHealthRoutesAndPrunesCleared(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	sink := &fakeSink{}
	skipCause := hubsupervisor.WakeSkipCause(supervisorflows.AlertsFlowName, "zaphon")
	escs := newFakeEscalations("sup-1", &hubpb.SupervisorEscalation{
		Id:       "esc-skip",
		Flow:     hubsupervisor.WakeHealthFlowName,
		Kind:     hubsupervisor.WakeSupervisorWakeSkipped,
		Severity: string(supervisorflows.Sev1),
		Cause:    skipCause,
	})

	host, err := hubsupervisor.New(hubsupervisor.Options{
		Sink: sink,
		Stale: &hubsupervisor.StaleReconciler{
			Escalations: escs,
		},
		WakeHealth: &hubsupervisor.WakeHealthTracker{
			Store:         st,
			SkipThreshold: 2,
			Now:           func() time.Time { return now },
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("hubsupervisor.New: %v", err)
	}

	ev := hubsupervisor.WakeOutcomeEvent{
		Flow:    supervisorflows.AlertsFlowName,
		Target:  "zaphon",
		Repo:    repoID,
		Outcome: hubsupervisor.WakeOutcomeSkipped,
		Reason:  "queue-full",
	}
	if err := host.RecordWakeOutcome(ctx, ev); err != nil {
		t.Fatalf("skip 1: %v", err)
	}
	if len(sink.got()) != 0 {
		t.Fatalf("skip 1 emitted %d wakes, want 0", len(sink.got()))
	}
	if err := host.RecordWakeOutcome(ctx, ev); err != nil {
		t.Fatalf("skip 2: %v", err)
	}
	if got := sink.got(); len(got) != 1 || got[0].GetKind() != hubsupervisor.WakeSupervisorWakeSkipped {
		t.Fatalf("skip 2 wakes = %+v, want 1 supervisor-wake-skipped", got)
	}

	// Recording an "ok" outcome prunes the open escalation with that cause.
	ev.Outcome = hubsupervisor.WakeOutcomeOK
	ev.Reason = ""
	if err := host.RecordWakeOutcome(ctx, ev); err != nil {
		t.Fatalf("ok: %v", err)
	}
	if open := escs.state("sup-1"); len(open) != 0 {
		t.Fatalf("open escalations after ok = %v, want empty", open)
	}
}
