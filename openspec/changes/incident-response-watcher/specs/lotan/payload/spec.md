## ADDED Requirements

### Requirement: Incident-watcher triage guidance in lotan-supervisor-alerts skill and self-hosted compose bundle

The bundled `lotan-supervisor-alerts` skill SHALL instruct thin supervisors to inspect durable hub incidents (including correlated recent changes and parent/child blast-radius grouping) and check history via `lotan watcher incidents|show|checks`, delegate read-only Tier 0 forensic diagnosis before bead mutations, honor pending approval-gated Tier 1 remediation cards without bypassing approval, escalate rejected or circuit-open incidents to deduplicated Tier 2 beads, and process `postmortem` wakes by filing or enriching deduplicated toil-reduction beads. The repository SHALL also vendor a distroless `Dockerfile.watcher-runner`, a self-hosted `deploy/docker-compose.watcher.yml` supporting both `standalone` (local SQLite, no server) and `hub` (`lotan-server` + `lotan-watcher-runner`) profiles, an example TOML config, and self-hosted operator documentation.

#### Scenario: Thin supervisor alert triage delegates read-only Tier 0 diagnostics and escalates failed or rejected Tier 1 actions to Tier 2 beads

- **WHEN** `lotan-supervisor-alerts` handles an incident wake with a pending or rejected Tier 1 remediation
- **THEN** it gathers read-only forensic evidence via a diagnostic subagent, never bypasses a pending `incident-remediate` approval, and files or updates a single deduplicated Tier 2 bead when Tier 1 is rejected, unavailable, or circuit-open

#### Scenario: Vendored docker-compose.watcher.yml supports standalone SQLite and hub+runner self-hosted deployments

- **WHEN** a self-hosted operator deploys using `deploy/docker-compose.watcher.yml` with either the `standalone` or `hub` profile
- **THEN** the compose definition starts non-root read-only containers backed by local SQLite or hub+runner connectivity without requiring Kubernetes
