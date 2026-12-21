## ADDED Requirements

### Requirement: Server-side OTLP telemetry and bounded-cardinality DevOps velocity metrics

`lotan-server` SHALL install `internal/telemetry` with `service.name="lotan-server"`, `lotan.component="server"`, and `lotan.version`, silent when unconfigured and never-fatal on exporter errors. Both `lotan-server` and `lotan` SHALL export 18 bounded-cardinality, unit-normalized `lotan.devops.*` metrics covering CI latency/queue/runs/reruns/cache, test duration/flakes, SLO compliance/budget/targets, regressions, self-heal wakes/beads, and factory velocity.

#### Scenario: `lotan-server` exports bounded-cardinality DevOps metrics and stays alive if OTLP fails

- **WHEN** `lotan-server` runs with `OTEL_EXPORTER_OTLP_ENDPOINT` pointed at a collector and `DevOpsFlow` evaluates CI runs, tests, SLOs, and regressions
- **THEN** the collector receives `lotan.devops.*` points carrying `service.name="lotan-server"`, `lotan.component="server"`, `lotan.version`, closed-set labels capped at 32 workflows/suites per repo (`"other"` overflow), and zero `head_sha`, `run_id`, `pr_number`, `bead_id`, or `test_name` attributes
- **AND** when the collector is unreachable, `lotan-server` continues serving requests and running flows without error
