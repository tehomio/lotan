## ADDED Requirements

### Requirement: Lotan DevOps and Velocity SLOs Grafana dashboard

There SHALL be one authoritative, visualization-only Grafana dashboard titled `"Lotan DevOps & Velocity SLOs"` (`uid: lotan-devops-slo`, folder `"Lotan"`), managed as `grafana_dashboard.lotan_devops_slo` (`overwrite = true`, no `ignore_changes`) from `dashboards/lotan/devops-slo.json` in `tevel`'s Grafana Terraform stack. It SHALL query only `grafanacloud-prom` using `lotan/observability` names (`$repo`, `$workflow`), define zero alert rules, and show five ordered rows.

#### Scenario: Dashboard displays all five DevOps SLO rows from `lotan/observability` metrics

- **WHEN** an operator opens dashboard `lotan-devops-slo` in folder `"Lotan"` and selects a repository in `$repo`
- **THEN** `"SLO Compliance & Error Budgets"` shows compliance ratio and error budget remaining by `lotan_devops_slo_kind`
- **AND** `"CI Pipeline & Queue Latency"` separates CI execution p50/p90 from runner queue wait p90 alongside SLO target overlays and cache hit ratio
- **AND** `"Test Suite & Flake Waste"` shows suite p90, flake rate, rerun rate, and rolling 7-day wasted minutes
- **AND** `"Change-Point Regressions & Self-Healing"` shows open regressions, regression detections, self-healing wakes, and open `devops-velocity` beads
- **AND** `"Factory Delivery Velocity"` shows `ci_merge_wait` p90, build wall-clock p90, and retry/exhaustion waste ratio

#### Scenario: Dashboard defines no duplicate Grafana alert rules and stays authoritative in Terraform

- **WHEN** the Grafana Terraform stack in `tevel` is applied with `dashboards/lotan/devops-slo.json`
- **THEN** `grafana_dashboard.lotan_devops_slo` creates or updates `lotan-devops-slo` cleanly with a zero-diff follow-up plan, and no duplicate Grafana alert rules are provisioned for DevOps SLO breaches
