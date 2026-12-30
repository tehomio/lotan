## ADDED Requirements

### Requirement: Dynamic fleet operational metrics

When telemetry is enabled, `lotan` SHALL emit `lotan.fleet.operations`, `lotan.fleet.harness.{selections,failovers}`, `lotan.fleet.scale.{target,decisions}`, `lotan.fleet.worker.{retries,retry.backoff_seconds}`, and `lotan.fleet.acp.{events,duration}`. Every attribute SHALL normalize to a closed-set vocabulary (`other`/`unknown` fallback), no metric SHALL carry run, bead, or session identifiers, non-finite durations SHALL be dropped, and a `nil` meter SHALL be a no-op.

#### Scenario: Fleet metrics record bounded attributes and normalize unknown values

- **WHEN** `lotan` records fleet operations, harness selections, failovers, worker retries (including a `NaN` backoff), and ACP lifecycle events with both known and out-of-vocabulary harness, provider, and reason strings
- **THEN** all nine `lotan.fleet.*` instruments are exported with out-of-vocabulary harness, provider, and reason values normalized to `other`, non-finite durations dropped, and no run, bead, or session identifier attribute attached

#### Scenario: Fleet scale target and throttle decisions emit per provider without session identifiers

- **WHEN** `throttle.FleetController.Advance` evaluates a multi-provider fleet where `agy-claude` is halted and `agy-gemini` absorbs redistributed slots
- **THEN** `lotan.fleet.scale.target` records the per-provider slot target and throttle level and `lotan.fleet.scale.decisions` increments with `lotan.fleet.decision=halt` and `lotan.fleet.reason=quota_halted` for `agy-claude`

### Requirement: Structured fleet audit log records (lotan.fleet.audit/v1)

Fleet ops SHALL emit `lotan.fleet.audit/v1` OTel log records (body `audit.<action>`, `lotan.audit.*` attributes), coexisting with journal and tick-error logs, across `fleet` (spawn, reap, revive, release), `harness` (select, failover), `throttle` (scale.advance, transition, admit, handoff), `worker` (retry), and `acp` (lifecycle). Severity SHALL map `failed` to `ERROR`, `denied`/`retried` to `WARN`, and `ok`/`skipped` to `INFO`. `FileSink` is a library sink not wired by the scheduler.

#### Scenario: Audit outcomes map to OTel log severities and coexist with journal logs

- **WHEN** `audit.Record` emits `ok`, `denied`, and `failed` events alongside scheduler journal and tick-error logs
- **THEN** the OTel log records are exported with bodies `audit.<action>` and severities `INFO`, `WARN`, and `ERROR` respectively, carrying `lotan.audit.*` attributes without altering or suppressing journal or tick-error log records

#### Scenario: Fleet operations emit correlated audit records across scheduler, harness, throttle, and worker

- **WHEN** the scheduler spawns, revives, releases, and reaps runs, `harness.Select` routes or fails over harnesses, `throttle.FleetController` advances across a throttle transition, and `worker.RunACPWithRetry` retries a transient error and completes
- **THEN** corresponding `audit.fleet.*`, `audit.harness.*`, `audit.scale.advance`, `audit.worker.retry*`, and `audit.acp.*` OTel log records are emitted with redacted details and bounded attributes

### Requirement: Fleet audit record redaction and bounds

Before emission to any sink, `internal/audit` SHALL stamp `lotan.fleet.audit/v1`, replace control, format (`Cf`), and Unicode line/paragraph separator (`U+2028`, `U+2029`) runes with spaces, redact secrets via `redact.Secrets` and `redact.Value`, and bound token fields to 128 UTF-8 bytes, `detail` and string values to 512 UTF-8 bytes, and `fields` to 16 keys.

#### Scenario: Audit records redact secrets, strip control characters, and enforce length bounds

- **WHEN** an audit event carries embedded newlines, bearer tokens, API keys, URL credentials, or secret-named `fields` keys
- **THEN** the sanitized event stamps `schema=lotan.fleet.audit/v1`, strips all control and line-separator characters, redacts every secret value before export, and bounds token fields to 128 bytes, `detail` to 512 bytes, and `fields` to at most 16 keys
