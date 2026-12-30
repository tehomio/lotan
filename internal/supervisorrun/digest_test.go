package supervisorrun

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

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
	})
	// Duplicate HostRebootRequired increments Count rather than adding a 5th item.
	sendWake(supervisorflows.AlertsFlowName, reboot)

	eventually(t, "4 deduplicated digest items", func() bool {
		st := g.state()
		if len(st.DigestQueue) != 4 {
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
	if !strings.Contains(wake, "4 items") {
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
	for _, want := range []string{"HostRebootRequired", "terraform_drift", "renovate-guardrail", "ci-latency-regression", "(x2)"} {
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
	// 4. Active worker question reaches the LLM immediately.
	sendWake(QuestionWakeFlow, supervisorflows.WakeException{
		Kind: QuestionWakeKind, Severity: supervisorflows.WakeActionable,
		Repo: "org/app", Target: "q-99",
		Summary: "Confirm migration target?",
	})

	eventually(t, "3 immediate escalations (sev1, destructive drift, deploy approval)", func() bool {
		return len(g.state().Escalations) == 3
	})
	var wakes strings.Builder
	wakes.WriteString(g.prompt())
	g.settle()
	// Drain any coalesced follow-up prompt so we observe the worker-question wake too.
	select {
	case p := <-g.drv.prompts:
		wakes.WriteString("\n")
		wakes.WriteString(p)
		g.settle()
	case <-time.After(200 * time.Millisecond):
	}
	allWakes := wakes.String()
	for _, want := range []string{"HostRebootRequired:prod-db", "terraform_drift", "deploy-approval", "[flow:question]"} {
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
