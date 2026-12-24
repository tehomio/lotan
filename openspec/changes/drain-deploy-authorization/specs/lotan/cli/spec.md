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

`lotan status` and `lotan drain status` (text and `--json`) SHALL include live deploy-authorization state (`deploy_auth` in standalone JSON, omitted when inactive and unheld; `deployAuth` in hub-mode `protojson`; and a summary line with expiry or `BLOCKED BY DEPLOY HOLD`, even with zero drains active) whenever a grant is active or held. In a hub-worker repository `lotan status` reads the host's hub deploy-auth mirror and `lotan drain status` reads the hub.

#### Scenario: Active grant appears in `lotan status` and `lotan drain status`

- **WHEN** a standalone repo has an active blanket deploy grant
- **THEN** `lotan status` and `lotan drain status` display a deploy-auth line with expiry/no-expiry and note, and their `--json` outputs include `deploy_auth` with `active: true` and `grant_id`

#### Scenario: Hub-worker repository grant appears in `lotan status` from the mirror

- **WHEN** a hub-worker repository's grant is active on the hub and the host's fresh hub deploy-auth mirror carries it
- **THEN** `lotan status` displays the deploy-auth line (or `BLOCKED BY DEPLOY HOLD` when held) and its `--json` output includes `deploy_auth` with `active: true` and `grant_id`, while a missing, disconnected, stale or future-dated mirror shows no active grant (read offline, with no hub request; `<StateDir>/hub-state/deploy-auth.json`)
