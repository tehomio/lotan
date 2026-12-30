package supervisorflows

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

func TestDigestPolicyShouldBatch(t *testing.T) {
	def := DigestPolicyFromConfig(config.DefaultSupervisorDigest())
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	realDevOpsRun := &devopsRun{
		t:     DevOpsTarget{Repo: "org/app"},
		now:   t0,
		guard: unionTokens(config.DefaultGuardrails().NeverUnattended, nil),
	}
	benignDevOpsWake := realDevOpsRun.wake(
		devopsCandidate{
			kind:        DevOpsWakeCILatency,
			fingerprint: "ci:build",
			summary:     "ci-latency-regression regression on org/app: p50 4m0s -> 4m14s (+6%)",
		},
		true, "", 0,
	).Normalize(DevOpsFlowName, t0)
	guardHitDevOpsWake := realDevOpsRun.wake(
		devopsCandidate{
			kind:        DevOpsWakeCILatency,
			fingerprint: "ci:release",
			summary:     "ci-latency-regression regression on org/app: p50 4m0s -> 4m14s (+6%)",
		},
		true, "secrets", 0,
	).Normalize(DevOpsFlowName, t0)

	cases := []struct {
		name   string
		policy DigestPolicy
		wake   WakeException
		want   bool
	}{
		{
			name:   "disabled policy batches nothing",
			policy: DigestPolicy{Enabled: false, Flows: []string{"renovate"}, Kinds: []string{"renovate-*"}},
			wake: WakeException{
				Flow: RenovateFlowName, Kind: RenovateWakeGuardrail, Severity: WakeEscalate,
				Repo: "org/app", Target: "#42", Summary: "Renovate hold on #42",
			},
			want: false,
		},
		{
			name:   "sev1 production alert stays immediate even when matching alert pattern",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeNewAlert, Severity: WakeEscalate,
				Repo: "org/infra", Target: "HostRebootRequired",
				Summary: "HostRebootRequired on prod-db-1",
				Facts:   map[string]any{FactAlertSeverity: "critical", FactAtRisk: []string{AtRiskProduction}},
			},
			want: false,
		},
		{
			name:   "sev1 critical alert_severity stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeNewAlert, Severity: WakeEscalate,
				Repo: "org/infra", Target: "terraform_drift",
				Summary: "terraform_drift critical",
				Facts:   map[string]any{FactAlertSeverity: "critical"},
			},
			want: false,
		},
		{
			name:   "active worker question stays immediate",
			policy: def,
			wake: WakeException{
				Flow: "question", Kind: "worker-question", Severity: WakeActionable,
				Repo: "org/app", Target: "q-123",
				Summary: "Should we proceed with terraform_drift?",
			},
			want: false,
		},
		{
			name:   "owner decision kind stays immediate",
			policy: def,
			wake: WakeException{
				Flow: DevOpsFlowName, Kind: WakeParkedNeedsHuman, Severity: WakeEscalate,
				Repo: "org/app", Target: "lotan-1",
				Summary: "Needs owner decision on renovate hold",
			},
			want: false,
		},
		{
			name:   "deploy prod approval stays immediate",
			policy: def,
			wake: WakeException{
				Flow: DeployFlowName, Kind: "deploy-approval", Severity: WakeApproval,
				Repo: "org/app", Target: "dep-1",
				Summary: "Approve production deploy",
			},
			want: false,
		},
		{
			name:   "security rotate approval stays immediate",
			policy: def,
			wake: WakeException{
				Flow: SecurityFlowName, Kind: SecurityRotateApprovalKind, Severity: WakeApproval,
				Repo: "org/app", Target: "rot-1",
				Summary: "Approve secret rotation",
			},
			want: false,
		},
		{
			name:   "destructive terraform_drift stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "terraform_drift",
				Summary: "terraform_drift plan destroys 2 resources",
				Facts:   map[string]any{FactAlertSeverity: "warning", "destructive": true},
			},
			want: false,
		},
		{
			name:   "prod environment terraform_drift stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "terraform_drift",
				Summary: "terraform_drift in prod",
				Facts:   map[string]any{FactAlertSeverity: "warning", "environment": "production"},
			},
			want: false,
		},
		{
			name:   "renovate approval with destructive flag stays immediate",
			policy: def,
			wake: WakeException{
				Flow: RenovateFlowName, Kind: RenovateWakeMajorApproval, Severity: WakeApproval,
				Repo: "org/app", Target: "#99",
				Summary: "Major database upgrade",
				Facts:   map[string]any{"destructive": true},
			},
			want: false,
		},
		{
			name:   "non-urgent HostRebootRequired alert batches into digest",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeNewAlert, Severity: WakeEscalate,
				Repo: "org/infra", Target: "HostRebootRequired",
				Summary: "HostRebootRequired on worker-03 after kernel update",
				Facts:   map[string]any{FactAlertSeverity: "warning", FactAlertKey: "HostRebootRequired:worker-03"},
			},
			want: true,
		},
		{
			name:   "non-destructive terraform_drift batches into digest",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "staging-vpc",
				Summary: "non-destructive terraform_drift tag update on staging",
				Facts:   map[string]any{FactAlertSeverity: "warning", "destructive": false, "environment": "staging"},
			},
			want: true,
		},
		{
			name:   "renovate hold batches into digest",
			policy: def,
			wake: WakeException{
				Flow: RenovateFlowName, Kind: RenovateWakeGuardrail, Severity: WakeEscalate,
				Repo: "org/app", Target: "#77",
				Summary: "Renovate hold: touches workflow file",
			},
			want: true,
		},
		{
			name:   "renovate guardrail destructive infra path and reason stay immediate",
			policy: def,
			wake: WakeException{
				Flow: RenovateFlowName, Kind: RenovateWakeGuardrail, Severity: WakeEscalate,
				Repo: "org/infra", Target: "#78",
				Summary: "Renovate PR touches a never-unattended area (destructive infra); not merging or auto-draining",
				Facts:   map[string]any{"path": "terraform/prod/main.tf", "reason": "destructive infra"},
			},
			want: false,
		},
		{
			name:   "renovate guardrail terraform .tf path alone stays immediate",
			policy: def,
			wake: WakeException{
				Flow: RenovateFlowName, Kind: RenovateWakeGuardrail, Severity: WakeEscalate,
				Repo: "org/infra", Target: "#79",
				Summary: "Renovate hold on PR #79",
				Facts:   map[string]any{"path": "infra/modules/net/main.tf"},
			},
			want: false,
		},
		{
			name:   "renovate guardrail secrets reason stays immediate",
			policy: def,
			wake: WakeException{
				Flow: RenovateFlowName, Kind: RenovateWakeGuardrail, Severity: WakeEscalate,
				Repo: "org/app", Target: "#80",
				Summary: "Renovate PR touches a never-unattended area (secrets path); not merging or auto-draining",
				Facts:   map[string]any{"reason": "secrets path"},
			},
			want: false,
		},
		{
			name:   "opentofu recurring noise with destroy stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeRecurringNoise, Severity: WakeEscalate,
				Repo: "org/infra", Target: "tofu-drift",
				Summary: "OpenTofu drift detected",
				Facts:   map[string]any{FactAlertSeverity: "warning", "title": "OpenTofu drift detected", "body": "Plan: 0 to add, 0 to change, 3 to destroy"},
			},
			want: false,
		},
		{
			name:   "terraform_drift with plan_summary destroy stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "staging-db",
				Summary: "terraform_drift detected",
				Facts:   map[string]any{FactAlertSeverity: "warning", "plan_summary": "Plan: 0 to add, 1 to change, 3 to destroy"},
			},
			want: false,
		},
		{
			name:   "drift with []string body containing destroy stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeRecurringNoise, Severity: WakeEscalate,
				Repo: "org/infra", Target: "drift-list",
				Summary: "OpenTofu drift detected",
				Facts:   map[string]any{FactAlertSeverity: "warning", "body": []string{"3 to destroy"}},
			},
			want: false,
		},
		{
			name:   "renovate major approval stays immediate even without explicit destructive flag",
			policy: def,
			wake: WakeException{
				Flow: RenovateFlowName, Kind: RenovateWakeMajorApproval, Severity: WakeApproval,
				Repo: "org/app", Target: "#88",
				Summary: "Green major Renovate PR #88 awaits your merge approval",
				Facts:   map[string]any{"major_reason": "title (major); repository deploys on merge"},
			},
			want: false,
		},
		{
			name:   "destructive terraform_drift in facts.body stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeNewAlert, Severity: WakeEscalate,
				Repo: "org/infra", Target: "drift-1",
				Summary: "New alert on gh/infra: terraform_drift detected",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"title":           "terraform_drift detected",
					"body":            "Plan: 0 to add, 1 to change, 3 to destroy.",
				},
			},
			want: false,
		},
		{
			name:   "terraform_drift replacement in facts.body stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeNewAlert, Severity: WakeEscalate,
				Repo: "org/infra", Target: "drift-2",
				Summary: "New alert on gh/infra: terraform_drift detected",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"title":           "terraform_drift detected",
					"body":            "aws_db_instance.main must be replaced",
				},
			},
			want: false,
		},
		{
			name:   "non-destructive terraform_drift with 0 to destroy in facts.body batches",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeNewAlert, Severity: WakeEscalate,
				Repo: "org/infra", Target: "drift-3",
				Summary: "New alert on gh/infra: terraform_drift detected",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"title":           "terraform_drift detected",
					"body":            "Plan: 0 to add, 1 to change, 0 to destroy.",
				},
			},
			want: true,
		},
		{
			name:   "actionable wakes stay on autonomous path and are never batched",
			policy: def,
			wake: WakeException{
				Flow: DevOpsFlowName, Kind: DevOpsWakeCILatency, Severity: WakeActionable,
				Repo: "org/app", Target: "ci-build",
				Summary: "CI latency regression (+18s p90)",
			},
			want: false,
		},
		{
			name:   "alert_patterns do not match non-alerts flows",
			policy: def,
			wake: WakeException{
				Flow: SecurityFlowName, Kind: "security-rotation-failed", Severity: WakeEscalate,
				Repo: "org/infra", Target: "rot-1",
				Summary: "Rotation failed for terraform-drift service account",
			},
			want: false,
		},
		{
			name:   "low-priority devops regression batches into digest",
			policy: def,
			wake: WakeException{
				Flow: DevOpsFlowName, Kind: DevOpsWakeCILatency, Severity: WakeEscalate,
				Repo: "org/app", Target: "ci-build",
				Summary: "CI latency regression (+18s p90)",
			},
			want: true,
		},
		{
			name:   "real devopsRun.wake with default guardrails batches benign ci-latency-regression",
			policy: def,
			wake:   benignDevOpsWake,
			want:   true,
		},
		{
			name:   "real devopsRun.wake with never_unattended_hit stays immediate",
			policy: def,
			wake:   guardHitDevOpsWake,
			want:   false,
		},
		{
			name:   "terraform show -json resource_changes delete at depth 5 stays immediate",
			policy: def,
			wake: WakeException{
				Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "staging-db",
				Summary: "terraform_drift detected on staging-db",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"resource_changes": []any{
						map[string]any{
							"address": "aws_db_instance.main",
							"change": map[string]any{
								"actions": []any{"delete"},
							},
						},
					},
				},
			}.Normalize(AlertsFlowName, t0),
			want: false,
		},
		{
			name:   "facts nested deeper than maxFactsDepth fail safe and stay immediate",
			policy: def,
			wake: WakeException{
				Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "staging-net",
				Summary: "terraform_drift detected on staging-net",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"l1": map[string]any{
						"l2": map[string]any{
							"l3": map[string]any{
								"l4": map[string]any{
									"l5": map[string]any{
										"l6": map[string]any{
											"l7": "benign",
										},
									},
								},
							},
						},
					},
				},
			}.Normalize(AlertsFlowName, t0),
			want: false,
		},
		{
			name:   "nested numeric destroy key greater than zero stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "staging-vpc",
				Summary: "terraform_drift detected on staging-vpc",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"plan":            map[string]any{"add": 0, "change": 1, "destroy": 2},
				},
			},
			want: false,
		},
		{
			name:   "unknown top-level numeric to_destroy key greater than zero stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "staging-vpc",
				Summary: "terraform_drift detected on staging-vpc",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"to_destroy":      2,
				},
			},
			want: false,
		},
		{
			name:   "nested numeric destroy key equal to zero batches",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: "terraform_drift", Severity: WakeEscalate,
				Repo: "org/infra", Target: "staging-vpc",
				Summary: "terraform_drift detected on staging-vpc",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"plan":            map[string]any{"add": 0, "change": 1, "destroy": 0},
				},
			},
			want: true,
		},
		{
			name:   "prod slug in channel name and URL does not block recurring-noise batching",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeRecurringNoise, Severity: WakeEscalate,
				Repo: "org/infra", Target: "HostRebootRequired:worker-03",
				Summary: "New alert on prom/alerts-prod: HostRebootRequired on worker-03",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"channel":         "alerts-prod",
					"url":             "https://grafana.example/d/prod-overview",
					"body":            "Dashboard: https://grafana.example/d/prod-overview",
					"title":           "HostRebootRequired on worker-03",
				},
			},
			want: true,
		},
		{
			name:   "stage prod environment field stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeRecurringNoise, Severity: WakeEscalate,
				Repo: "org/infra", Target: "HostRebootRequired:worker-03",
				Summary: "HostRebootRequired on worker-03",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"stage":           "prod",
				},
			},
			want: false,
		},
		{
			name:   "standalone production word in title stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeRecurringNoise, Severity: WakeEscalate,
				Repo: "org/infra", Target: "db-maint",
				Summary: "Maintenance warning",
				Facts: map[string]any{
					FactAlertSeverity: "warning",
					"title":           "Production database vacuum lag",
				},
			},
			want: false,
		},
		{
			name:   "alert recurring noise batches into digest",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeRecurringNoise, Severity: WakeEscalate,
				Repo: "org/infra", Target: "disk-warn",
				Summary: "Recurring warning alert",
				Facts:   map[string]any{FactAlertSeverity: "warning"},
			},
			want: true,
		},
		{
			name:   "alerts mcp poll and resolved recheck never batch",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeResolvedRecheck, Severity: WakeActionable,
				Repo: "org/infra", Target: "HostRebootRequired",
				Summary: "HostRebootRequired resolved; recheck bead",
				Facts:   map[string]any{FactAlertState: "resolved"},
			},
			want: false,
		},
		{
			name:   "unmatched sev2 alert stays immediate",
			policy: def,
			wake: WakeException{
				Flow: AlertsFlowName, Kind: AlertsWakeNewAlert, Severity: WakeEscalate,
				Repo: "org/app", Target: "HighErrorRate",
				Summary: "Elevated 5xx on staging API",
				Facts:   map[string]any{FactAlertSeverity: "warning"},
			},
			want: false,
		},
		{
			name: "custom configured flow, kind and pattern",
			policy: DigestPolicy{
				Enabled:       true,
				Flows:         []string{"custom-maint"},
				Kinds:         []string{"cert-expiry-*"},
				AlertPatterns: []string{"backup-verify-warn"},
			},
			wake: WakeException{
				Flow: AlertsFlowName, Kind: "cert-expiry-30d", Severity: WakeEscalate,
				Repo: "org/infra", Target: "cert-1", Summary: "Cert expires in 30d",
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.policy.ShouldBatch(tc.wake); got != tc.want {
				t.Fatalf("ShouldBatch(%+v) = %v, want %v", tc.wake, got, tc.want)
			}
		})
	}
}
