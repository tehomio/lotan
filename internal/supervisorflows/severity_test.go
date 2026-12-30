package supervisorflows

import (
	"context"
	"slices"
	"testing"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flow  string
		kind  string
		wake  WakeSeverity
		facts map[string]any
		want  Severity
		risk  []string
	}{
		{"critical firing alert", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{FactAlertSeverity: "CRITICAL", FactAlertState: "firing"}, Sev1, []string{AtRiskProduction}},
		{"critical alert without state", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{FactAlertSeverity: "critical"}, Sev1, []string{AtRiskProduction}},
		{"resolved alert", AlertsFlowName, AlertsWakeNewAlert, WakeEscalate,
			map[string]any{FactAlertSeverity: "critical", FactAlertState: "Resolved"}, Sev3, nil},
		{"redundancy at risk from JSON facts", "supervisor", "disk-failing", WakeEscalate,
			map[string]any{FactAtRisk: []any{"Redundancy"}}, Sev1, []string{AtRiskRedundancy}},
		{"renovate kind with ordinary flow name", "whatever", RenovateWakeCIRed, WakeEscalate, nil, Sev3, nil},
		{"renovate approval stays sev3", RenovateFlowName, RenovateWakeMajorApproval, WakeApproval, nil, Sev3, nil},
		{"recurring noise", AlertsFlowName, AlertsWakeRecurringNoise, WakeEscalate,
			map[string]any{FactAlertSeverity: "warning"}, Sev3, nil},
		{"release and blocking", "release-train", "release-stuck", WakeEscalate,
			map[string]any{FactAtRisk: []string{AtRiskRelease}, FactBlocking: true}, Sev1, []string{AtRiskRelease}},
		{"release alone", "release-train", "release-stuck", WakeEscalate,
			map[string]any{FactAtRisk: []string{AtRiskRelease}}, Sev2, []string{AtRiskRelease}},
		{"approval wake", "hub", "reauth-required", WakeApproval, nil, Sev2, nil},
		{"unknown kind", "hub", "x", WakeEscalate, nil, Sev2, nil},
		{"owner decision stays sev2", UnblockFlowName, WakeParkedNeedsHuman, WakeEscalate, nil, Sev2, nil},
		{"warning alert", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev2, nil},
		{"ProxmoxSmart* warning alert", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "ProxmoxSmartWarning", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{AtRiskData, AtRiskRedundancy}},
		{"TruenasPoolUnhealthy warning alert", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "TruenasPoolUnhealthy", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{AtRiskData, AtRiskRedundancy}},
		{"TruenasScrubErrors warning alert", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "TruenasScrubErrors", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{AtRiskData, AtRiskRedundancy}},
		{"TruenasCriticalAlerts warning alert", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "TruenasCriticalAlerts", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{AtRiskData, AtRiskRedundancy}},
		{"TrueNASCriticalAlerts vendor casing", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "TrueNASCriticalAlerts", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{AtRiskData, AtRiskRedundancy}},
		{"storage fault with production at_risk unions data and redundancy", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "TrueNASCriticalAlerts", FactAtRisk: []string{AtRiskProduction}, FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{AtRiskData, AtRiskProduction, AtRiskRedundancy}},
		{"PbsBackupStale warning alert", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "PbsBackupStale", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{AtRiskData, AtRiskRedundancy}},
		{"PbsVerifyFailed warning alert", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "PbsVerifyFailed", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{AtRiskData, AtRiskRedundancy}},
		{"at_risk containing redundancy/data", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{FactAtRisk: "redundancy/data", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{"redundancy/data"}},
		{"at_risk data_loss token matches", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{FactAtRisk: "data_loss", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev1, []string{"data_loss"}},
		{"at_risk metadata does not match data token", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{FactAtRisk: "metadata", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev2, []string{"metadata"}},
		{"at_risk database does not match data token", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{FactAtRisk: "database", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev2, []string{"database"}},
		{"alert source name backup/pbs does not leak", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{FactSource: "pbs", FactCause: "alert:pbs|HighErrorRate", "title": "HighErrorRate", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev2, nil},
		{"chore wake with failing disk title stays sev2", ChoresFlowName, WakeChoreOverdue, WakeActionable,
			map[string]any{FactBead: "c-1", FactCause: "bead:c-1", "title": "Replace failing disk in pve01"}, Sev2, nil},
		{"chore wake with storage_fault fact stays sev2", ChoresFlowName, WakeChoreOverdue, WakeActionable,
			map[string]any{FactBead: "c-2", FactStorageFault: true}, Sev2, nil},
		{"deploy wake with backup verify title stays sev2", DeployFlowName, WakeDeployExec, WakeActionable,
			map[string]any{"title": "Fix failed backup verification job"}, Sev2, nil},
		{"worker question with failing disk title stays sev2", "question", "worker-question", WakeEscalate,
			map[string]any{"title": "Should I skip the failing disk test?"}, Sev2, nil},
		{"capacity warning stays sev2", AlertsFlowName, AlertsWakeNewAlert, WakeActionable,
			map[string]any{"title": "PBS datastore usage above 90%", FactAlertSeverity: "warning", FactAlertState: "firing"}, Sev2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sev, risk, _ := Classify(tc.flow, tc.kind, tc.wake, tc.facts)
			if sev != tc.want || !slices.Equal(risk, tc.risk) {
				t.Fatalf("Classify = %s %v, want %s %v", sev, risk, tc.want, tc.risk)
			}
		})
	}
}

func TestClassifyReturnsImpact(t *testing.T) {
	_, _, impact := Classify("f", "k", WakeEscalate, map[string]any{FactImpact: "  pool leviathan is degraded "})
	if impact != "pool leviathan is degraded" {
		t.Fatalf("impact = %q", impact)
	}
}

func TestSubjectMergesPRSpellingsAndSeparatesRepos(t *testing.T) {
	a := Subject(RenovateFlowName, RenovateWakeCIRed, "tehomio/tevel", "#3604", nil)
	b := Subject("hub", "approval", "tehomio/tevel", "3604", nil)
	c := Subject("x", "y", "tehomio/tevel", "other", map[string]any{FactPR: float64(3604)})
	if a != b || a != c || a != "tehomio/tevel|pr|#3604" {
		t.Fatalf("PR subjects = %q %q %q, want one", a, b, c)
	}
	if d := Subject(RenovateFlowName, RenovateWakeCIRed, "tehomio/other", "#3604", nil); d == a {
		t.Fatalf("different repo gave the same subject %q", d)
	}
}

func TestSubjectFallsBackToBeadThenAlertThenKind(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string
		facts  map[string]any
		want   string
	}{
		{"bead", "x", map[string]any{FactBead: "lotan-1"}, "r|bead|lotan-1"},
		{"epic", "x", map[string]any{FactEpic: "lotan-2"}, "r|bead|lotan-2"},
		{"alert key even when numeric", "12345", map[string]any{FactAlertKey: "disk-1", FactSource: "truenas"}, "r|alert|disk-1"},
		{"all-digit fingerprint is no PR", "1234567890123456", map[string]any{FactBead: "sec-1"}, "r|bead|sec-1"},
		{"nothing", "t", nil, "r|f|k|t"},
	} {
		if got := Subject("f", "k", "r", tc.target, tc.facts); got != tc.want {
			t.Errorf("%s: Subject = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCause(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string
		facts  map[string]any
		want   string
	}{
		{"explicit wins", "#1", map[string]any{FactCause: "alert:a|b", FactPR: 1}, "alert:a|b"},
		{"alert", "k", map[string]any{FactAlertKey: "k", FactSource: "truenas"}, "alert:truenas|k"},
		{"workflow", "", map[string]any{FactWorkflow: "ci"}, "workflow:ci"},
		{"approval", "", map[string]any{FactApproval: "renovate-merge-3"}, "approval:renovate-merge-3"},
		{"pr", "3604", nil, "pr:#3604"},
		{"bead", "x", map[string]any{FactBead: "lotan-9"}, "bead:lotan-9"},
		{"none", "x", nil, ""},
	} {
		if got := Cause("f", "k", "r", tc.target, tc.facts); got != tc.want {
			t.Errorf("%s: Cause = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestWorseDetectsEachDimensionWithStableText(t *testing.T) {
	base := NewSnapshot(Sev2, []string{AtRiskRelease}, map[string]any{FactAlertSeverity: "warning", FactConditionRank: 1})
	for _, tc := range []struct {
		name string
		next Snapshot
		want string
	}{
		{"severity", Snapshot{Severity: Sev1, AtRisk: base.AtRisk, AlertSeverity: "warning", ConditionRank: 1}, "severity sev2->sev1"},
		{"at risk", NewSnapshot(Sev2, []string{AtRiskRelease, AtRiskSecurity, AtRiskData}, map[string]any{FactAlertSeverity: "warning", FactConditionRank: 1}), "at risk +data +security"},
		{"alert severity", NewSnapshot(Sev2, []string{AtRiskRelease}, map[string]any{FactAlertSeverity: "Critical", FactConditionRank: 1}), "alert severity warning->critical"},
		{"condition", NewSnapshot(Sev2, []string{AtRiskRelease}, map[string]any{FactAlertSeverity: "warning", FactConditionRank: float64(2)}), "condition 1->2"},
		{"all four", NewSnapshot(Sev1, []string{AtRiskData}, map[string]any{FactAlertSeverity: "critical", FactConditionRank: 3}),
			"severity sev2->sev1; at risk +data; alert severity warning->critical; condition 1->3"},
	} {
		worse, what := Worse(base, tc.next)
		if !worse || what != tc.want {
			t.Errorf("%s: Worse = %v %q, want true %q", tc.name, worse, what, tc.want)
		}
	}
}

func TestWorseIsFalseForSameOrBetter(t *testing.T) {
	prev := NewSnapshot(Sev1, []string{AtRiskData, AtRiskRedundancy}, map[string]any{FactAlertSeverity: "critical", FactConditionRank: 2})
	better := NewSnapshot(Sev2, []string{AtRiskData}, map[string]any{FactAlertSeverity: "warning", FactConditionRank: 1})
	for name, next := range map[string]Snapshot{"same": prev, "better": better} {
		if worse, what := Worse(prev, next); worse || what != "" {
			t.Errorf("%s: Worse = %v %q, want false", name, worse, what)
		}
	}
}

func TestClearedCausesReachTheReport(t *testing.T) {
	f := &FakeFlow{FlowName: "alerts", Hook: func(_ context.Context, env Env) {
		env.ClearCause("alert:truenas|b")
		env.ClearCause("alert:truenas|a")
		env.ClearCause("alert:truenas|b")
		env.ClearCause("")
	}}
	r, _ := NewRegistry(f)
	var outer []string
	rep, err := r.RunReport(context.Background(), "alerts", Env{Now: testNow, Clear: func(c string) { outer = append(outer, c) }})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"alert:truenas|a", "alert:truenas|b"}
	if !slices.Equal(rep.Cleared, want) {
		t.Fatalf("Cleared = %v, want %v", rep.Cleared, want)
	}
	if len(outer) != 3 {
		t.Fatalf("outer Clear saw %v, want the three non-empty calls", outer)
	}

	quiet := &FakeFlow{FlowName: "quiet"}
	r2, _ := NewRegistry(quiet)
	if rep, _ := r2.RunReport(context.Background(), "quiet", Env{Now: testNow}); rep.Cleared != nil {
		t.Fatalf("quiet run Cleared = %v, want nil", rep.Cleared)
	}
}

func TestIsOwnerDecisionKindAndQuestionSubject(t *testing.T) {
	for _, tc := range []struct {
		flow, kind, action string
		want               bool
	}{
		{"question", "worker-question", "reply", true},
		{UnblockFlowName, WakeParkedNeedsHuman, "", true},
		{UnblockFlowName, WakeBlockerHeld, "", true},
		{"supervisor", "owner-decision", "", true},
		{"supervisor", "cost-gate", OwnerDecisionAction, true},
		{"release-pipeline", "release-plan-blocked", "", false},
		{UnblockFlowName, WakeEpicWedged, "", false},
		{"question", "other", "", false},
	} {
		if got := IsOwnerDecisionKind(tc.flow, tc.kind, tc.action); got != tc.want {
			t.Errorf("IsOwnerDecisionKind(%q, %q, %q) = %v, want %v", tc.flow, tc.kind, tc.action, got, tc.want)
		}
	}

	// Worker questions key Subject on "<repo>|question|<target>" even when
	// facts carry a bead or epic id, so they never merge into an unrelated
	// bead/epic escalation and keep their own text.
	qSubj := Subject("question", "worker-question", "tehomio/lotan", "q-123", map[string]any{FactBead: "lotan-1", FactPR: 42})
	if qSubj != "tehomio/lotan|question|q-123" {
		t.Fatalf("question Subject = %q, want %q", qSubj, "tehomio/lotan|question|q-123")
	}
	beadSubj := Subject(UnblockFlowName, WakeEpicWedged, "tehomio/lotan", "lotan-1", map[string]any{FactBead: "lotan-1"})
	if qSubj == beadSubj {
		t.Fatalf("question subject %q collided with bead subject %q", qSubj, beadSubj)
	}
	for _, tc := range []struct {
		flow, kind, target string
		facts              map[string]any
		want               string
	}{
		{UnblockFlowName, WakeParkedNeedsHuman, "run-1", map[string]any{FactBead: "lotan-1"}, "tehomio/lotan|owner-decision|parked-needs-human|lotan-1"},
		{UnblockFlowName, WakeBlockerHeld, "blk-1", map[string]any{FactBead: "lotan-1"}, "tehomio/lotan|owner-decision|blocker-held|blk-1"},
		{UnblockFlowName, WakeBlockerHeld, "", map[string]any{"blocker": "blk-1"}, "tehomio/lotan|owner-decision|blocker-held|blk-1"},
		{"supervisor", "cost-gate", "run-1", map[string]any{FactBead: "lotan-1", FactSuggestedAction: OwnerDecisionAction}, "tehomio/lotan|owner-decision|cost-gate|lotan-1"},
		{"supervisor", "cost-gate", "lotan-2", map[string]any{FactBead: "lotan-1", FactSuggestedAction: OwnerDecisionAction}, "tehomio/lotan|owner-decision|cost-gate|lotan-2"},
	} {
		got := Subject(tc.flow, tc.kind, "tehomio/lotan", tc.target, tc.facts)
		if got != tc.want {
			t.Errorf("Subject(%q, %q, %q) = %q, want %q", tc.flow, tc.kind, tc.target, got, tc.want)
		}
		if got == beadSubj {
			t.Errorf("owner-decision subject %q collided with bead subject %q", got, beadSubj)
		}
	}
}
