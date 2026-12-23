## MODIFIED Requirements

### Requirement: Pure-Go Vault HTTP token renewal in `lotan supervisor run`

When `[supervisor.vault] enabled = true` in standalone mode (`[server] enabled = false`), or in hub mode with explicit `[supervisor.vault] local_renew_in_hub_mode = true`, `lotan supervisor run` SHALL renew local Vault tokens via `lookup-self` and `renew-self` over `internal/netutil` (proxy/CA/`VAULT_NAMESPACE`-aware, redirects disabled, TLS verified, no `vault` binary). Address precedence SHALL be `[supervisor.vault] address` -> `VAULT_ADDR` -> deprecated `vault_address`; token precedence (symlink-free, read fresh per pass) SHALL be `token_file` -> `VAULT_TOKEN` -> `~/.vault-token`, never exposing token bytes. In hub mode (`[server] enabled = true`) without `local_renew_in_hub_mode = true`, local Vault renewal SHALL remain disabled so `lotan-server` owns Vault liveness.

#### Scenario: Renewable Vault token renews quietly without waking the LLM

- **WHEN** `[server] enabled = false`, `[supervisor.vault] enabled = true`, and Vault answers `200` (`renewable: true`) to `lookup-self` and `200` to `renew-self`
- **THEN** the pass completes with zero LLM wakes and never writes the token to logs, errors, state, or the harness environment

#### Scenario: Non-renewable, missing, or expired token respects `escalate_interactive_auth`

- **WHEN** standalone `[supervisor.vault] enabled = true` encounters a missing, non-renewable, or HTTP `403` Vault token
- **THEN** the renewer returns `ErrVaultReauth`, emitting a single `"vault:reauth"` wake if `escalate_interactive_auth = true`, or logging quietly with zero wakes if `escalate_interactive_auth = false`

#### Scenario: Hub-mode supervisor skips local Vault renewal by default

- **WHEN** `[server] enabled = true` and `[supervisor.vault] enabled = true` without `local_renew_in_hub_mode = true` on a host with no `~/.vault-token`
- **THEN** `lotan supervisor run` starts cleanly and emits zero `vault:reauth` wakes

## ADDED Requirements

### Requirement: `lotan service refresh` and post-update `service.env` refresh

`lotan service refresh [TARGET ... | --all] [--json]` SHALL re-render `0600` `service.env` (and LaunchAgent plist environment on macOS) for installed repository units without altering enablement or disrupting running worker panes. After a successful binary swap, `lotan update` SHALL automatically invoke a non-fatal service refresh over installed units and report any refresh warning without rolling back the swap.

#### Scenario: `lotan service refresh` updates `service.env` with mode `0600`

- **WHEN** an operator runs `lotan service refresh --all --json` after `PATH` changes
- **THEN** each installed repository's `service.env` is rewritten atomically with mode `0600` carrying the refreshed environment and `lotan.service.status/v1` reports the refreshed units

### Requirement: Drain hold, CI deploy job status, and lock inspection CLI verbs

`lotan drain add <id>` SHALL accept `--hold` and `--hold-reason`, and `lotan drain hold <id> [--reason "..."]` / `lotan drain unhold <id>` SHALL toggle `hold_closeout` via the hub API (`lotan drain status` SHALL surface active holds in text and JSON). `lotan supervisor deploy status <job-id>` SHALL query `GET /api/v1/repos/{repoId}/deploy-jobs/{jobId}`, and `lotan supervisor locks [--hub-repo <id>]` SHALL query `GET /api/v1/locks`.

#### Scenario: Operator holds and releases a hub drain from CLI

- **WHEN** an admin runs `lotan drain hold ep-1 --reason "manual-only until cutover"` and then `lotan drain status --json`
- **THEN** the hub persists `hold_closeout = true`, `drain status` renders the hold and reason, and `lotan drain unhold ep-1` clears the hold
