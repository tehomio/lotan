package supervisorrun

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Read-only diagnostic subagent alert triage and durable escalation recording
func TestRunnerDigestBatchesNonUrgentMaintenanceAndFlushesDaily(t *testing.T) {
	f := &supervisorflows.FakeFlow{
		FlowName: supervisorflows.AlertsFlowName, Every: time.Minute, Ticked: make(chan struct{}, 8),
	}
	// Non-urgent sev2 HostRebootRequired from a local flow.
	reboot := supervisorflows.WakeException{
		Kind:     supervisorflows.AlertsWakeNewAlert,
		Severity: supervisorflows.WakeEscalate,
		Repo:     "org/infra",
		Target:   "HostRebootRequired:node-03",
		Summary:  "HostRebootRequired on node-03 after kernel update",
		Facts:    map[string]any{supervisorflows.FactAlertSeverity: "warning", supervisorflows.FactAlertKey: "HostRebootRequired:node-03"},
		DedupKey: "alerts|new-alert|prom|HostRebootRequired:node-03",
	}
	f.Set(nil, reboot)

	reg, err := supervisorflows.NewRegistry(f)
	if err != nil {
		t.Fatal(err)
	}
	g := newRig(t, func(c *RunnerConfig) {
		c.Flows = reg
		c.Runtime.IdleRecycleMinutes = 0
	})
	g.prompt() // bootstrap
	g.settle()
	g.clock.waitFor(FlowPollInterval)
	g.clock.waitFor(PromptReconcileInterval)

	// 1. Local flow HostRebootRequired routes to DigestQueue without opening an
	//    individual needs_decision escalation or waking the LLM.
	g.clock.Advance(FlowPollInterval)
	mustReceive(t, f.Ticked, "alerts tick 1")
	eventually(t, "1 queued digest item", func() bool {
		return len(g.state().DigestQueue) == 1
	})
	g.sync()
	g.noPrompt()
	if got := len(g.state().Escalations); got != 0 {
		t.Fatalf("open escalations after HostRebootRequired = %d, want 0", got)
	}

	// 2. Server-side non-urgent maintenance wakes (non-destructive terraform_drift,
	//    renovate hold, low-priority DevOps regression) also batch into DigestQueue.
	sendWake := func(flow string, e supervisorflows.WakeException) {
		t.Helper()
		e = e.Normalize(flow, g.clock.Now())
		if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &e}); err != nil {
			t.Fatal(err)
		}
	}
	sendWake(supervisorflows.AlertsFlowName, supervisorflows.WakeException{
		Kind: "terraform_drift", Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "staging-vpc",
		Summary: "non-destructive terraform_drift tag delta on staging",
		Facts:   map[string]any{supervisorflows.FactAlertSeverity: "warning", "destructive": false, "environment": "staging"},
	})
	sendWake(supervisorflows.RenovateFlowName, supervisorflows.WakeException{
		Kind: supervisorflows.RenovateWakeGuardrail, Severity: supervisorflows.WakeEscalate,
		Repo: "org/app", Target: "#42",
		Summary: "Renovate hold: PR #42 touches workflow file",
	})
	sendWake(supervisorflows.DevOpsFlowName, supervisorflows.WakeException{
		Kind: supervisorflows.DevOpsWakeCILatency, Severity: supervisorflows.WakeEscalate,
		Repo: "org/app", Target: "ci-build",
		Summary: "CI latency regression (+14s p90)",
		Facts:   map[string]any{"never_unattended": []string{"destructive", "secrets"}},
	})
	sendWake(supervisorflows.AlertsFlowName, supervisorflows.WakeException{
		Kind: supervisorflows.AlertsWakeRecurringNoise, Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "disk-warn",
		Summary: "Recurring warning alert on disk-warn",
		Facts:   map[string]any{supervisorflows.FactAlertSeverity: "warning", "channel": "alerts-prod"},
	})
	// Duplicate HostRebootRequired increments Count rather than adding a 6th item.
	sendWake(supervisorflows.AlertsFlowName, reboot)

	eventually(t, "5 deduplicated digest items", func() bool {
		st := g.state()
		if len(st.DigestQueue) != 5 {
			return false
		}
		for _, d := range st.DigestQueue {
			if d.Target == "HostRebootRequired:node-03" && d.Count >= 2 {
				return true
			}
		}
		return false
	})
	g.sync()
	g.noPrompt()
	if got := len(g.state().Escalations); got != 0 {
		t.Fatalf("open escalations before daily flush = %d, want 0", got)
	}

	// 3. Advancing less than 24h does not flush yet.
	f.Set(nil) // quiet subsequent ticks
	g.clock.Advance(12 * time.Hour)
	g.sync()
	g.noPrompt()
	if got := len(g.state().Escalations); got != 0 {
		t.Fatalf("open escalations at 12h = %d, want 0", got)
	}

	// 4. Advancing past the 24h daily cadence flushes into a single daily-ops-digest
	//    summary escalation (sev2, never sev1) and one framed LLM wake.
	g.clock.Advance(12*time.Hour + PromptReconcileInterval)
	wake := g.prompt()
	if !strings.Contains(wake, supervisorflows.DigestWakeSummary) {
		t.Fatalf("digest wake missing kind %q: %q", supervisorflows.DigestWakeSummary, wake)
	}
	if !strings.Contains(wake, "5 items") {
		t.Fatalf("digest wake missing item count: %q", wake)
	}
	st := g.state()
	if len(st.DigestQueue) != 0 {
		t.Fatalf("DigestQueue after flush = %d, want 0", len(st.DigestQueue))
	}
	if st.LastDigestAt.IsZero() {
		t.Fatal("LastDigestAt not stamped after flush")
	}
	if len(st.Escalations) != 1 {
		t.Fatalf("open escalations after flush = %d, want 1 daily digest summary", len(st.Escalations))
	}
	rec := st.Escalations[0]
	if rec.Flow != supervisorflows.DigestFlowName || rec.Kind != supervisorflows.DigestWakeSummary {
		t.Errorf("digest record flow/kind = %s/%s, want %s/%s", rec.Flow, rec.Kind, supervisorflows.DigestFlowName, supervisorflows.DigestWakeSummary)
	}
	if rec.Severity != supervisorflows.Sev2 {
		t.Errorf("digest record severity = %q, want sev2", rec.Severity)
	}
	for _, want := range []string{"HostRebootRequired", "terraform_drift", "renovate-guardrail", "ci-latency-regression", "alert-recurring-noise", "(x2)"} {
		if !strings.Contains(rec.Diagnosis, want) {
			t.Errorf("digest diagnosis missing %q:\n%s", want, rec.Diagnosis)
		}
	}
	g.settle()

	// 5. Quiet next day emits nothing.
	g.clock.Advance(24*time.Hour + PromptReconcileInterval)
	g.sync()
	g.noPrompt()
}

func TestRunnerDigestKeepsSev1QuestionsAndDestructiveProdApprovalsImmediate(t *testing.T) {
	g := newRig(t, nil)
	g.prompt() // bootstrap
	g.settle()

	sendWake := func(flow string, e supervisorflows.WakeException) {
		t.Helper()
		e = e.Normalize(flow, g.clock.Now())
		if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &e}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Sev1 alert (even with HostRebootRequired in summary) escalates immediately.
	sendWake(supervisorflows.AlertsFlowName, supervisorflows.WakeException{
		Kind: supervisorflows.AlertsWakeNewAlert, Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "HostRebootRequired:prod-db",
		Summary: "HostRebootRequired on prod-db",
		Facts:   map[string]any{supervisorflows.FactAlertSeverity: "critical", supervisorflows.FactAtRisk: []string{supervisorflows.AtRiskProduction}},
	})
	// 2. Destructive terraform_drift escalates immediately.
	sendWake(supervisorflows.AlertsFlowName, supervisorflows.WakeException{
		Kind: "terraform_drift", Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "prod-rds",
		Summary: "terraform_drift plan destroys prod RDS instance",
		Facts:   map[string]any{supervisorflows.FactAlertSeverity: "warning", "destructive": true},
	})
	// 3. Prod deploy approval escalates immediately.
	sendWake(supervisorflows.DeployFlowName, supervisorflows.WakeException{
		Kind: "deploy-approval", Severity: supervisorflows.WakeApproval,
		Repo: "org/app", Target: "dep-42",
		Summary: "Approve production deploy v1.2.3",
	})
	// 4. Renovate guardrail touching destructive infra / prod escalates immediately.
	sendWake(supervisorflows.RenovateFlowName, supervisorflows.WakeException{
		Kind: supervisorflows.RenovateWakeGuardrail, Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "#104",
		Summary: "Renovate PR touches a never-unattended area (destructive infra); not merging or auto-draining",
		Facts:   map[string]any{"path": "terraform/prod/main.tf", "reason": "destructive infra"},
	})
	// 5. Active worker question reaches the LLM immediately.
	sendWake(QuestionWakeFlow, supervisorflows.WakeException{
		Kind: QuestionWakeKind, Severity: supervisorflows.WakeActionable,
		Repo: "org/app", Target: "q-99",
		Summary: "Confirm migration target?",
	})

	eventually(t, "4 immediate escalations (sev1, destructive drift, deploy approval, destructive guardrail)", func() bool {
		return len(g.state().Escalations) == 4
	})
	wantWakes := []string{"HostRebootRequired:prod-db", "terraform_drift", "deploy-approval", "renovate-guardrail", "[flow:question]"}
	var wakes strings.Builder
	hasAll := func() bool {
		s := wakes.String()
		for _, want := range wantWakes {
			if !strings.Contains(s, want) {
				return false
			}
		}
		return true
	}
	for range len(wantWakes) {
		if hasAll() {
			break
		}
		wakes.WriteString(g.prompt())
		wakes.WriteString("\n")
		g.settle()
	}
	allWakes := wakes.String()
	for _, want := range wantWakes {
		if !strings.Contains(allWakes, want) {
			t.Errorf("immediate wakes missing %q:\n%s", want, allWakes)
		}
	}
	if got := len(g.state().DigestQueue); got != 0 {
		t.Fatalf("DigestQueue = %d, want 0 (none of sev1/question/destructive/prod should batch)", got)
	}
}

func TestRunnerDigestWorseningToSev1AndCauseClearRemoveQueuedEntry(t *testing.T) {
	f := &supervisorflows.FakeFlow{
		FlowName: supervisorflows.AlertsFlowName, Every: time.Minute, Ticked: make(chan struct{}, 8),
	}
	warnReboot := supervisorflows.WakeException{
		Kind: supervisorflows.AlertsWakeNewAlert, Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "HostRebootRequired:node-1",
		Summary: "HostRebootRequired warning on node-1",
		Facts: map[string]any{
			supervisorflows.FactAlertSeverity: "warning",
			supervisorflows.FactSource:        "prom",
			supervisorflows.FactAlertKey:      "reboot-node-1",
		},
		DedupKey: "alerts|new-alert|prom|reboot-node-1|warn",
	}
	warnDrift := supervisorflows.WakeException{
		Kind: "terraform_drift", Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "staging-net",
		Summary: "non-destructive terraform_drift on staging-net",
		Facts: map[string]any{
			supervisorflows.FactAlertSeverity: "warning",
			supervisorflows.FactSource:        "prom",
			supervisorflows.FactAlertKey:      "drift-staging-net",
		},
		DedupKey: "alerts|terraform_drift|prom|drift-staging-net",
	}
	f.Set(nil, warnReboot, warnDrift)
	g := newFlowRig(t, f)

	g.clock.Advance(FlowPollInterval)
	mustReceive(t, f.Ticked, "tick 1")
	eventually(t, "2 digest items queued", func() bool {
		return len(g.state().DigestQueue) == 2
	})

	// Worsen warnReboot to sev1: must escalate immediately and remove from DigestQueue.
	critReboot := warnReboot
	critReboot.DedupKey = "alerts|new-alert|prom|reboot-node-1|crit"
	critReboot.Facts = map[string]any{
		supervisorflows.FactAlertSeverity: "critical",
		supervisorflows.FactSource:        "prom",
		supervisorflows.FactAlertKey:      "reboot-node-1",
	}
	critReboot = critReboot.Normalize(supervisorflows.AlertsFlowName, g.clock.Now())
	if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &critReboot}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "sev1 escalation opened and removed from digest queue", func() bool {
		st := g.state()
		return len(st.Escalations) == 1 && st.Escalations[0].Severity == supervisorflows.Sev1 && len(st.DigestQueue) == 1
	})
	g.prompt()
	g.settle()

	// Clear warnDrift's cause on the next tick: must remove it from DigestQueue.
	f.Set(nil)
	f.Hook = func(_ context.Context, env supervisorflows.Env) {
		env.Clear("alert:prom|drift-staging-net")
	}
	g.clock.Advance(time.Minute)
	mustReceive(t, f.Ticked, "tick 2")
	eventually(t, "cleared drift removed from digest queue", func() bool {
		return len(g.state().DigestQueue) == 0
	})
}

func TestRunnerDigestDisabledRestoresImmediateEscalations(t *testing.T) {
	g := newRig(t, func(c *RunnerConfig) { c.Runtime.Digest.Enabled = false })
	g.prompt() // bootstrap
	g.settle()

	w := supervisorflows.WakeException{
		Kind: supervisorflows.RenovateWakeGuardrail, Severity: supervisorflows.WakeEscalate,
		Repo: "org/app", Target: "#7", Summary: "Renovate hold",
	}.Normalize(supervisorflows.RenovateFlowName, g.clock.Now())
	if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &w}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "immediate escalation when digest disabled", func() bool {
		return len(g.state().Escalations) == 1
	})
	if len(g.state().DigestQueue) != 0 {
		t.Fatalf("DigestQueue = %d, want 0 when disabled", len(g.state().DigestQueue))
	}
}

func TestRunnerDigestSameDayFlushesCreateDistinctRecords(t *testing.T) {
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.Digest.IntervalMinutes = 60
		c.Runtime.IdleRecycleMinutes = 0
	})
	g.prompt() // bootstrap
	g.settle()
	g.clock.waitFor(PromptReconcileInterval)

	sendWake := func(flow string, e supervisorflows.WakeException) {
		t.Helper()
		e = e.Normalize(flow, g.clock.Now())
		if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &e}); err != nil {
			t.Fatal(err)
		}
	}

	// Flush 1: queue item A and flush after 61m.
	sendWake(supervisorflows.RenovateFlowName, supervisorflows.WakeException{
		Kind: supervisorflows.RenovateWakeGuardrail, Severity: supervisorflows.WakeEscalate,
		Repo: "org/app", Target: "#51", Summary: "Renovate hold on #51",
	})
	eventually(t, "item A queued", func() bool { return len(g.state().DigestQueue) == 1 })
	g.clock.Advance(61 * time.Minute)
	g.prompt()
	g.settle()

	st1 := g.state()
	if len(st1.Escalations) != 1 || !strings.Contains(st1.Escalations[0].Diagnosis, "#51") {
		t.Fatalf("after flush 1 escalations = %+v, want 1 listing #51", st1.Escalations)
	}
	firstID := st1.Escalations[0].ID

	// Flush 2 on the same UTC day: queue item B and flush after 61m.
	sendWake(supervisorflows.DevOpsFlowName, supervisorflows.WakeException{
		Kind: supervisorflows.DevOpsWakeCILatency, Severity: supervisorflows.WakeEscalate,
		Repo: "org/app", Target: "ci-latency", Summary: "CI latency regression",
	})
	eventually(t, "item B queued", func() bool { return len(g.state().DigestQueue) == 1 })
	g.clock.Advance(61 * time.Minute)
	g.prompt()
	g.settle()

	st2 := g.state()
	if len(st2.Escalations) != 2 {
		t.Fatalf("after same-day flush 2 escalations = %d, want 2 distinct records", len(st2.Escalations))
	}
	var hasFirst, hasSecond bool
	for _, r := range st2.Escalations {
		if r.ID == firstID && strings.Contains(r.Diagnosis, "#51") {
			hasFirst = true
		}
		if r.ID != firstID && strings.Contains(r.Diagnosis, "ci-latency") && r.Answer == "" && r.AnsweredAt.IsZero() {
			hasSecond = true
		}
	}
	if !hasFirst || !hasSecond {
		t.Fatalf("same-day flushes lost items or reused record: %+v", st2.Escalations)
	}
}

func TestRunnerDigestSkipsSubjectCoveredByOpenEscalation(t *testing.T) {
	g := newRig(t, nil)
	g.prompt() // bootstrap
	g.settle()

	// Open a sev1 critical escalation for HostRebootRequired.
	crit := supervisorflows.WakeException{
		Kind: supervisorflows.AlertsWakeNewAlert, Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "HostRebootRequired:node-9",
		Summary: "HostRebootRequired critical on node-9",
		Facts: map[string]any{
			supervisorflows.FactAlertSeverity: "critical",
			supervisorflows.FactSource:        "prom",
			supervisorflows.FactAlertKey:      "reboot-node-9",
		},
		DedupKey: "alerts|new-alert|prom|reboot-node-9|crit",
	}.Normalize(supervisorflows.AlertsFlowName, g.clock.Now())
	if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &crit}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "sev1 escalation opened", func() bool {
		st := g.state()
		return len(st.Escalations) == 1 && st.Escalations[0].Severity == supervisorflows.Sev1
	})
	g.prompt()
	g.settle()

	// Warning re-fire on the same alert key must not be duplicated into DigestQueue.
	warn := supervisorflows.WakeException{
		Kind: supervisorflows.AlertsWakeNewAlert, Severity: supervisorflows.WakeEscalate,
		Repo: "org/infra", Target: "HostRebootRequired:node-9",
		Summary: "HostRebootRequired warning on node-9",
		Facts: map[string]any{
			supervisorflows.FactAlertSeverity: "warning",
			supervisorflows.FactSource:        "prom",
			supervisorflows.FactAlertKey:      "reboot-node-9",
		},
		DedupKey: "alerts|new-alert|prom|reboot-node-9|warn",
	}.Normalize(supervisorflows.AlertsFlowName, g.clock.Now())
	if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &warn}); err != nil {
		t.Fatal(err)
	}
	g.sync()
	st := g.state()
	if len(st.DigestQueue) != 0 {
		t.Fatalf("DigestQueue = %d, want 0 when open sev1 already covers subject", len(st.DigestQueue))
	}
	if len(st.Escalations) != 1 || st.Escalations[0].Severity != supervisorflows.Sev1 {
		t.Fatalf("Escalations = %+v, want open sev1 preserved", st.Escalations)
	}
}

func TestRunnerDigestFlushesEarlyAtCapAndSurfacesDrops(t *testing.T) {
	// 1. Live runner flushes early when DigestQueue reaches maxDigestEntries (64)
	//    so no items are dropped.
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.IdleRecycleMinutes = 0
	})
	g.prompt() // bootstrap
	g.settle()

	for i := range maxDigestEntries {
		e := supervisorflows.WakeException{
			Kind: supervisorflows.DevOpsWakeCILatency, Severity: supervisorflows.WakeEscalate,
			Repo: fmt.Sprintf("org/repo%02d", i), Target: fmt.Sprintf("ci-%02d", i),
			Summary: fmt.Sprintf("CI latency regression on repo%02d", i),
		}.Normalize(supervisorflows.DevOpsFlowName, g.clock.Now())
		if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &e}); err != nil {
			t.Fatal(err)
		}
	}

	wake := g.prompt()
	if !strings.Contains(wake, supervisorflows.DigestWakeSummary) || !strings.Contains(wake, "64 items") {
		t.Fatalf("early cap flush wake = %q, want %s with 64 items", wake, supervisorflows.DigestWakeSummary)
	}
	g.settle()
	st := g.state()
	if len(st.DigestQueue) != 0 {
		t.Fatalf("DigestQueue after early cap flush = %d, want 0", len(st.DigestQueue))
	}
	if len(st.Escalations) != 1 {
		t.Fatalf("Escalations after early cap flush = %d, want 1", len(st.Escalations))
	}
	if strings.Contains(st.Escalations[0].Summary, "dropped") {
		t.Fatalf("unexpected drop notice after early flush: %q", st.Escalations[0].Summary)
	}

	// 2. If a single flow tick emits more than maxDigestEntries digest-eligible
	//    wakes, dropped items are never lost silently: the runner flushes into
	//    one daily-ops-digest escalation and LLM wake surfacing the dropped count.
	f := &supervisorflows.FakeFlow{
		FlowName: supervisorflows.DevOpsFlowName, Every: time.Minute, Ticked: make(chan struct{}, 8),
	}
	burst := make([]supervisorflows.WakeException, maxDigestEntries+6)
	for i := range burst {
		burst[i] = supervisorflows.WakeException{
			Kind: supervisorflows.DevOpsWakeCILatency, Severity: supervisorflows.WakeEscalate,
			Repo: fmt.Sprintf("org/burst%02d", i), Target: fmt.Sprintf("ci-%02d", i),
			Summary: fmt.Sprintf("CI latency regression on burst%02d", i),
		}
	}
	f.Set(nil, burst...)
	reg, err := supervisorflows.NewRegistry(f)
	if err != nil {
		t.Fatal(err)
	}
	gBurst := newRig(t, func(c *RunnerConfig) {
		c.Flows = reg
		c.Runtime.IdleRecycleMinutes = 0
	})
	gBurst.prompt() // bootstrap
	gBurst.settle()
	gBurst.clock.waitFor(FlowPollInterval)

	gBurst.clock.Advance(FlowPollInterval)
	mustReceive(t, f.Ticked, "burst tick")
	f.Set(nil) // quiet subsequent ticks

	burstWake := gBurst.prompt()
	if !strings.Contains(burstWake, supervisorflows.DigestWakeSummary) ||
		!strings.Contains(burstWake, fmt.Sprintf("%d items", maxDigestEntries)) ||
		!strings.Contains(burstWake, "6 earlier item(s) dropped") {
		t.Fatalf("burst flush wake = %q, want %s with %d items and dropped notice", burstWake, supervisorflows.DigestWakeSummary, maxDigestEntries)
	}
	gBurst.settle()
	stBurst := gBurst.state()
	if len(stBurst.DigestQueue) != 0 {
		t.Fatalf("DigestQueue after burst flush = %d, want 0", len(stBurst.DigestQueue))
	}
	if len(stBurst.Escalations) != 1 || stBurst.Escalations[0].Kind != supervisorflows.DigestWakeSummary {
		t.Fatalf("Escalations after burst flush = %+v, want 1 %s", stBurst.Escalations, supervisorflows.DigestWakeSummary)
	}
	if !strings.Contains(stBurst.Escalations[0].Summary, "6 earlier item(s) dropped") {
		t.Fatalf("digest summary missing dropped count: %q", stBurst.Escalations[0].Summary)
	}
	if !strings.Contains(stBurst.Escalations[0].Diagnosis, "6 earlier item(s) dropped") {
		t.Fatalf("digest diagnosis missing dropped count: %q", stBurst.Escalations[0].Diagnosis)
	}
}

func TestRunnerDigestDisabledFlushesStrandedQueueAndAnchorsSporadicItems(t *testing.T) {
	// 1. Restarting with digest disabled flushes any stranded DigestQueue once
	//    and bootstrap prompt does not claim items are waiting for a future flush.
	queuedAt := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	gDisabled := newRig(t, func(c *RunnerConfig) {
		if _, err := c.Store.Update(func(s *RuntimeState) {
			e := supervisorflows.WakeException{
				Kind: supervisorflows.DevOpsWakeCILatency, Severity: supervisorflows.WakeEscalate,
				Repo: "org/app", Target: "ci-build", Summary: "CI latency regression (+12s)",
			}.Normalize(supervisorflows.DevOpsFlowName, queuedAt)
			enqueueDigestEntry(s, e, queuedAt)
		}); err != nil {
			t.Fatal(err)
		}
		c.Runtime.Digest.Enabled = false
		c.Runtime.IdleRecycleMinutes = 0
	})
	boot := gDisabled.prompt()
	if strings.Contains(boot, "waiting for the next digest flush") {
		t.Fatalf("bootstrap prompt claimed pending flush while digest disabled: %q", boot)
	}
	gDisabled.settle()
	wake := gDisabled.prompt()
	if !strings.Contains(wake, supervisorflows.DigestWakeSummary) {
		t.Fatalf("expected stranded queue flush wake, got %q", wake)
	}
	gDisabled.settle()
	st := gDisabled.state()
	if len(st.DigestQueue) != 0 {
		t.Fatalf("DigestQueue after disabled drain = %d, want 0", len(st.DigestQueue))
	}
	if len(st.Escalations) != 1 || st.Escalations[0].Kind != supervisorflows.DigestWakeSummary {
		t.Fatalf("Escalations after disabled drain = %+v, want 1 daily-ops-digest", st.Escalations)
	}

	// 2. A lone sporadic item arriving after a quiet period waits for a full
	//    interval from its arrival rather than flushing immediately on the next tick.
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.Digest.IntervalMinutes = 60
		c.Runtime.IdleRecycleMinutes = 0
	})
	g.prompt() // bootstrap
	g.settle()
	g.clock.waitFor(PromptReconcileInterval)

	send := func(target string) {
		t.Helper()
		e := supervisorflows.WakeException{
			Kind: supervisorflows.DevOpsWakeCILatency, Severity: supervisorflows.WakeEscalate,
			Repo: "org/app", Target: target, Summary: "CI latency regression on " + target,
		}.Normalize(supervisorflows.DevOpsFlowName, g.clock.Now())
		if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &e}); err != nil {
			t.Fatal(err)
		}
	}

	send("first")
	eventually(t, "first queued", func() bool { return len(g.state().DigestQueue) == 1 })
	g.clock.Advance(61 * time.Minute)
	g.prompt()
	g.settle()

	// Stay quiet for 3 hours (well past the 60m interval).
	g.clock.Advance(3 * time.Hour)
	g.sync()
	g.noPrompt()

	// Now send one sporadic item; 15s later it must still be queued, not flushed.
	send("sporadic")
	eventually(t, "sporadic queued", func() bool { return len(g.state().DigestQueue) == 1 })
	g.clock.Advance(PromptReconcileInterval)
	g.sync()
	g.noPrompt()
	if len(g.state().DigestQueue) != 1 {
		t.Fatalf("sporadic item flushed too early; DigestQueue = %d, want 1", len(g.state().DigestQueue))
	}

	// After a full 60m interval from arrival, it flushes.
	g.clock.Advance(60 * time.Minute)
	wake2 := g.prompt()
	if !strings.Contains(wake2, supervisorflows.DigestWakeSummary) {
		t.Fatalf("expected sporadic flush after interval, got %q", wake2)
	}
	g.settle()
	if len(g.state().DigestQueue) != 0 {
		t.Fatalf("DigestQueue after interval = %d, want 0", len(g.state().DigestQueue))
	}
}
