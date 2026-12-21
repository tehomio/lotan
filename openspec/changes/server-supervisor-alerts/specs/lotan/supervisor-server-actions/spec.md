## ADDED Requirements

### Requirement: Opt-in server-hosted deterministic supervisor flows and durable flow state

`lotan-server` SHALL host `alerts`, `unblock`, `closeout`, `renovate`, and `deploy` alongside `vault` when explicitly enabled via `[flows.<name>] enabled = true` in `--supervisor-config` (default `false`; `vault` retains default `true` with `[vault]`). Startup SHALL exit `2` if an enabled flow lacks required backends. Alert and Renovate flow state SHALL persist in `hubstore` (`hub_flow_state`, migration v3) across restarts on SQLite and Postgres.

#### Scenario: Enabled flow lacking required server forge fails closed at startup

- **WHEN** `lotan-server serve` starts with `[flows.closeout] enabled = true` or `[flows.renovate] enabled = true` and no `[forge]` or `--forge-*` configuration
- **THEN** `lotan-server` refuses to start and exits with code `2`

#### Scenario: Alert and renovate flow state survives server restart

- **WHEN** `lotan-server` processes an alert poll or Renovate PR check and then restarts against the same `hubstore`
- **THEN** cursors, processed IDs, alert episodes, and Renovate PR state reload from `hub_flow_state` without duplicating wakes or fix beads

### Requirement: Authenticated alert push webhook and recurring-noise re-wake

`lotan-server` SHALL expose `POST /api/v1/alerts/webhook/{source}` accepting Grafana and Alertmanager JSON payloads into `AlertsFlow`, authenticated by a constant-time per-source Bearer token (scoped strictly to that route) OR a `RoleAdmin`/`RoleSupervisor` token, audited as `alert.webhook`. Open alert beads reaching `noise_rewake_occurrences` (default `5`) firings and `noise_rewake_cooldown` (default `6h`) since last wake SHALL emit `alert-recurring-noise`, resetting on resolution.

#### Scenario: Per-source webhook token authenticates only its own webhook route

- **WHEN** a caller sends `POST /api/v1/alerts/webhook/grafana` with the `grafana` webhook secret
- **THEN** `lotan-server` ingests the Grafana `alerts[]` payload, emits a `new-alert` `SupervisorWake`, records an `ok` `alert.webhook` audit row, and returns `200`
- **AND** presenting that same secret to `POST /api/v1/alerts/webhook/other` or `GET /api/v1/repos` fails with HTTP `401`

#### Scenario: Recurring firings on an open alert bead trigger `alert-recurring-noise` after cooldown

- **WHEN** an alert with an open bead receives `>= noise_rewake_occurrences` firing deliveries and `>= noise_rewake_cooldown` has elapsed since the last wake
- **THEN** `AlertsFlow` emits an `alert-recurring-noise` wake naming the open bead and resets the counter
- **AND** a subsequent `resolved` delivery comments resolution and clears the episode state

### Requirement: Symlink-friendly file and environment secret sourcing for alert feeds and webhooks

`--supervisor-config` SHALL support mutually exclusive `*_file` and `*_env` secret sourcing for HTTP alert Bearer credentials (`credential_file`/`credential_env`), OIDC client credentials (`client_id_*`, `client_secret_*`), and webhook secrets (`secret_file`/`secret_env`). File secrets SHALL be read through symlinks on use so mounted rotations apply live without leaking secret values in errors.

#### Scenario: Rotated symlinked secret file takes effect without restart

- **WHEN** a Kubernetes-style symlinked `secret_file` or OIDC `client_secret_file` is atomically swapped to a new secret value
- **THEN** the next webhook authentication or OIDC token mint reads the rotated secret live without restarting `lotan-server`

### Requirement: Safe coexistence of server-hosted flows over shared hub backends

When server-hosted flows and `release_train.watch` run concurrently in `lotan-server`, mirror worktrees SHALL serialize per repository, `CloseoutFlow` and `RenovateFlow` SHALL enforce the release-train merge gate, `UnblockFlow` and `RenovateFlow` SHALL admit hub-repo drains to `hub_drains` and wake `hubdispatch`, and `DeployFlow` SHALL run Go-native blast-radius checks and trigger `DeployRunner` without disturbing ad-hoc deploy cards.

#### Scenario: Concurrent server flows enforce release-train gate and preserve ad-hoc approvals

- **WHEN** all six flows and `hubcloseout.Runner` run concurrently while a repo is in `patch-only` mode with an ad-hoc pending deploy card
- **THEN** capability PR merges from `CloseoutFlow` and `RenovateFlow` are held, `DeployFlow` preserves the ad-hoc card and executes its own approved card via `DeployRunner`, and mirror worktrees never contend

### Requirement: Read-only diagnostic subagent alert triage and durable escalation recording

The `lotan-supervisor` and `lotan-supervisor-alerts` skills SHALL delegate every `new-alert` and `alert-recurring-noise` wake (Grafana and GitHub CI/drift alerts) to an isolated read-only diagnostic subagent (`capable` tier) to gather live evidence before filing or updating a bead, and SHALL record or update a durable escalation (`lotan supervisor escalation`) for every `needs-human` alert bead, held-plan operator action, or `alert-recurring-noise` wake.

#### Scenario: Alert triage gathers live evidence read-only and escalates `needs-human` and recurring noise

- **WHEN** a thin supervisor handles a `new-alert` for a held Terraform drift plan or an `alert-recurring-noise` wake
- **THEN** it delegates read-only diagnosis before mutating beads, never runs local `bd`/`gh`/live mutations, and creates or updates a durable escalation record via `lotan supervisor escalation`
