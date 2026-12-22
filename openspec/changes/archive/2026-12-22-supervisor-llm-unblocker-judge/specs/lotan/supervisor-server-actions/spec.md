# lotan/supervisor-server-actions Specification Delta

## ADDED Requirements

### Requirement: Scoped `RoleSupervisor` discovery and read-only bead inspection

`lotan-server` SHALL admit repo-scoped `RoleSupervisor` tokens on `GET /api/v1/repos` and `GET /api/v1/clients`, filtering results strictly to allowed repositories. `lotan-server` SHALL expose repo-scoped `GET /api/v1/repos/{repoId}/beads` (filtered listing excluding ephemeral wisps) and `GET /api/v1/repos/{repoId}/beads/{beadId}` (full record, dependencies, metadata, and ordered Dolt `comments` with secret redaction).

#### Scenario: Repo-scoped supervisor discovers only its allowed repository and clients

- **WHEN** a `RoleSupervisor` token scoped to `org/repo-a` calls `GET /api/v1/repos` and `GET /api/v1/clients`
- **THEN** `lotan-server` returns HTTP `200` listing only `org/repo-a` and its connected clients, omitting `org/repo-b`

#### Scenario: Bead detail returns ordered comments and scrubs secret-shaped tokens

- **WHEN** an authorized supervisor calls `GET /api/v1/repos/{repoId}/beads/{beadId}` for a bead whose comments contain a secret-shaped token
- **THEN** `lotan-server` returns the bead record, dependencies, metadata, and comments in `(created_at, id)` order with the secret-shaped value redacted

### Requirement: Bounded worker pane-tail and run-events telemetry relay

`lotan-server` SHALL expose repo-scoped `GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail` and `GET /api/v1/clients/{clientId}/runs/{runId}/events`, relayed over `HubService.Connect` (`PaneTail` / `RunEvents`) with size caps (`32 KiB` pane / `64 KiB` events) and terminal/secret scrubbing. Older workers returning `ERROR_CODE_UNSUPPORTED` SHALL map to HTTP `501`.

#### Scenario: Worker telemetry relay returns scrubbed pane tail and degrades cleanly on older workers

- **WHEN** an authorized supervisor calls `GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail` against a worker supporting `PaneTail`
- **THEN** `lotan-server` relays `Request_PaneTail` and returns HTTP `200` with terminal-scrubbed, secret-redacted text bounded to 32 KiB
- **AND** against an older worker lacking the handler, `lotan-server` responds HTTP `501`

### Requirement: Rolling 24h supervisor budgets and audited remediation verbs

`lotan-server` SHALL persist rolling 24h supervisor action records in `hub_supervisor_budgets` (SQLite and Postgres) and enforce configurable caps (`fix_bead` `3`, `clear_exhausted` `1` shared with `UnblockFlow`, `kill_pane` `1`, `lease_abort` `1`). Exceeding a cap SHALL return `409 budget-exceeded`; only `RoleAdmin` may pass `override: true` (`RoleSupervisor` receives `403`). Every mutation SHALL record a secret-scrubbed `hub_action_audit` row.

#### Scenario: Rolling 24h budget cap is shared across LLM and `UnblockFlow` and only `RoleAdmin` can override

- **WHEN** `UnblockFlow` or a supervisor spends the 1-per-24h `clear-exhausted` cap for a run and the supervisor retries `POST /api/v1/clients/{clientId}/clear-exhausted`
- **THEN** `lotan-server` refuses with HTTP `409 budget-exceeded`
- **AND** a `RoleSupervisor` sending `override: true` fails with HTTP `403`, while a `RoleAdmin` sending `override: true` succeeds

### Requirement: Open fix-bead deduplication and server-side drain guardrails

`POST /api/v1/repos/{repoId}/beads` SHALL accept `dedupKey` and `fixesBead`, refusing duplicate unfinished fix beads with HTTP `409 duplicate-fix-bead` carrying `existingBeadId`, and SHALL permit `drain: true` on `bug` fix beads unless carrying `needs-human`, `needs-spec`, or `never_unattended` guardrails (`409 guardrail-blocked`). `POST /api/v1/repos/{repoId}/drains` SHALL likewise refuse guarded beads with HTTP `409 guardrail-blocked` and audit every outcome.

#### Scenario: Duplicate open fix bead returns `409` with existing bead ID

- **WHEN** a supervisor calls `POST /api/v1/repos/{repoId}/beads` with `dedupKey: "fix-for:tevel-1:rffmpeg-argv"` while an open bead with label `dedup:fix-for:tevel-1:rffmpeg-argv` already exists
- **THEN** `lotan-server` creates no new bead, records a `denied` audit row, and returns HTTP `409` with `error: "duplicate-fix-bead"` and `existingBeadId` naming the open bead

#### Scenario: Guarded bead cannot be admitted to a drain or auto-drained

- **WHEN** a supervisor calls `POST /api/v1/repos/{repoId}/drains` for a bead labelled `needs-human` (or calls `POST /api/v1/repos/{repoId}/beads` with `drain: true` and a `never_unattended` label)
- **THEN** `lotan-server` refuses with HTTP `409 guardrail-blocked` and records a `denied` audit row

### Requirement: Immediate worker question push and two-phase `triaging` lifecycle

When a worker `RepoState` adds a new unanswered `lotan ask` question, `lotan-server` SHALL asynchronously push a `SupervisorWake` (`flow: "question"`, `kind: "worker-question"`, `severity: "actionable"`) over `SupervisorConnect`. Judgeable server wakes SHALL seed a `"triaging"` escalation (hidden from `open_escalations`) with a delivery-anchored `240s` fail-open SLA, `10m` queue backstop, and 1x `+180s` extension. Question triage SHALL run even when `PromptLauncher == nil`.

#### Scenario: Judgeable wake stays hidden in `triaging` during LLM verification and fails open on timeout

- **WHEN** a thin supervisor receives a `non-transient-exhaustion` wake while its LLM driver is healthy
- **THEN** it seeds a `"triaging"` escalation (keeping `open_escalations` unchanged and incrementing `triaging_escalations`), stamps the delivery-anchored 240s deadline on prompt delivery, allows at most one `+180s` extension, and automatically promotes the record to `"needs_decision"` if the deadline expires unresolved

#### Scenario: Headless supervisor triages a Hub-pushed `lotan ask` question without a local multiplexer

- **WHEN** a worker posts a new `lotan ask` question and the connected thin supervisor runs with `PromptLauncher == nil`
- **THEN** `lotan-server` immediately pushes a `worker-question` wake over `SupervisorConnect`, the supervisor triages it within the delivery-anchored SLA, and on explicit escalation or timeout records a `"needs_decision"` escalation that auto-resolves once the question is answered
