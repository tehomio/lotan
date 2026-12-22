# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: lotan drain deploy-auth manages repo-level blanket deploy authorization

`lotan drain deploy-auth [repo]` SHALL target a repo via positional `[repo]` or `--repo` (mutually exclusive) and route to the hub in worker mode or `_scheduler` in standalone mode. Grants require one of `--for`, `--expires`, or `--no-expiry` (plus optional `--note` <= 256 bytes); revokes use `--revoke`; bare reads emit `lotan.drain.deploy-auth/v1` under `--json`. Mutations SHALL exit `2` on invalid TTL or when `$LOTAN_RUN` is set.

#### Scenario: Grant requires explicit TTL or `--no-expiry`

- **WHEN** an operator runs `lotan drain deploy-auth --for 0s`, `--for -1h`, or `--expires 2020-01-01T00:00:00Z`
- **THEN** the command exits `2` and writes nothing to the journal or hub

#### Scenario: Grant with `--for 4h` and live JSON inspection

- **WHEN** an operator runs `lotan drain deploy-auth --for 4h --note "maint window"` and then `lotan drain deploy-auth --json`
- **THEN** the JSON output has `schema: "lotan.drain.deploy-auth/v1"`, `active: true`, `effective: true`, `status: "active"`, non-empty `grant.grant_id`, UTC `grant.expires_at`, and `grant.note: "maint window"`

#### Scenario: Worker pane cannot grant or revoke deploy auth but can inspect read-only

- **WHEN** `$LOTAN_RUN` is set inside a sandboxed worker pane
- **THEN** `--for` and `--revoke` exit `2` without mutating state, while read-only `lotan drain deploy-auth --json` succeeds against `_scheduler` (standalone) or `<StateDir>/hub-state/deploy-auth.json` (`$LOTAN_HUB_LEASE`)

### Requirement: status and drain status surface active deploy authorization

`lotan status` (text and `--json`) and `lotan drain status` (text and `--json`, both standalone and hub-worker modes) SHALL include live deploy-authorization state (`deploy_auth` in standalone JSON, omitted when inactive and unheld; `deployAuth` in hub-mode `protojson`; and a human summary line with expiry or `BLOCKED BY DEPLOY HOLD` even when zero drains are active) whenever a grant is active or held.

#### Scenario: Active grant appears in `lotan status` and `lotan drain status`

- **WHEN** a repo has an active blanket deploy grant
- **THEN** `lotan status` and `lotan drain status` display a deploy-auth line with expiry/no-expiry and note, and their `--json` outputs include `deploy_auth` with `active: true` and `grant_id`
