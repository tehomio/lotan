# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Complete production backings in `lotan supervisor run`
`lotan supervisor run` SHALL wire production adapters for all eight built-in supervisor plugins (`closeout`, `unblock`, `deploy`, `self_release`, `alerts` with OIDC and beads, `renovate` with fix beads and multi-repo `ClientID`, `vault`, and `host_hygiene`), `StatusCollector`, durable approvals, `LivePluginRegistry` in repo and user scopes, and `CustomPluginFlow` for custom `command` hooks.

#### Scenario: Every enabled built-in plugin runs with wired production adapters
- **WHEN** all eight built-in supervisor plugins and `status_interval_sec` are enabled in `lotan supervisor run`
- **THEN** `ValidateRunnerWiring` passes in both repository and user scopes with non-nil production backings for every plugin, `StatusCollector`, and `LivePluginRegistry`

### Requirement: Fail-fast startup invariant for static defects with non-fatal transient outages
Before starting the harness, attach socket, or local registration, `lotan supervisor run` SHALL exit `2` on invalid config, any enabled built-in plugin missing production adapter wiring (including enabled Vault without a resolved address), or any enabled custom plugin whose `skill` file is missing, unreadable, or relative outside repo scope. Transient Vault, Hub, GitHub, or tracker outages SHALL warn and wake without crashing.

#### Scenario: Enabled custom plugin with missing skill file fails fast with exit `2`
- **WHEN** an operator enables `[supervisor.plugins.backups]` pointing to a nonexistent `skill` file and runs `lotan supervisor run`
- **THEN** `lotan supervisor run` exits `2` naming `supervisor.plugins.backups.skill` without starting the harness or creating the attach socket

#### Scenario: Enabled Vault plugin with no address fails fast with exit `2`
- **WHEN** `[supervisor.vault] enabled = true` with no `address`, no `VAULT_ADDR`, and no deprecated `vault_address`
- **THEN** `lotan supervisor run` exits `2` naming `supervisor.vault.address` without starting the harness

#### Scenario: Unreachable Hub or Vault is non-fatal at startup
- **WHEN** `[server] enabled = true` points to an unreachable Hub and `[supervisor.vault] enabled = true` points to an unreachable loopback Vault URL
- **THEN** `lotan supervisor run` starts normally, serves the attach socket, logs/wakes on transient failures, and continues running

### Requirement: Pure-Go Vault HTTP token renewal in `lotan supervisor run`
When `[supervisor.vault] enabled = true`, `lotan supervisor run` SHALL renew local Vault tokens via `lookup-self` and `renew-self` over `internal/netutil` (proxy/CA/`VAULT_NAMESPACE`-aware, redirects disabled, TLS verified, no `vault` binary). Address precedence SHALL be `[supervisor.vault] address` -> `VAULT_ADDR` -> deprecated `vault_address`; token precedence (symlink-free, read fresh per pass) SHALL be `token_file` -> `VAULT_TOKEN` -> `~/.vault-token`, never exposing token bytes.

#### Scenario: Renewable Vault token renews quietly without waking the LLM
- **WHEN** `[supervisor.vault] enabled = true` and Vault answers `200` (`renewable: true`) to `lookup-self` and `200` to `renew-self`
- **THEN** the pass completes with zero LLM wakes and never writes the token to logs, errors, state, or the harness environment

#### Scenario: Non-renewable, missing, or expired token respects `escalate_interactive_auth`
- **WHEN** the Vault token is missing, non-renewable, or Vault answers `403` to `lookup-self`
- **THEN** the renewer returns `ErrVaultReauth`, emitting a single `"vault:reauth"` wake if `escalate_interactive_auth = true`, or logging quietly with zero wakes if `escalate_interactive_auth = false`

### Requirement: Durable approval decisions across `supervisor run`, `attach`, and `self-release run`
Approval decisions submitted via `lotan supervisor attach` or the Hub API SHALL be persisted atomically in `runtime-state.json` under `resolved_approvals` (capped at 256 newest entries) while clearing `pending_approvals`. `DeployFlow` and `SelfReleaseFlow` SHALL read and publish cards through this store, and `lotan supervisor attach` SHALL accept `/self-release`.

#### Scenario: Approved deploy or self-release card survives restart and resumes flow
- **WHEN** `DeployFlow` or `SelfReleaseFlow` (`require_approval = true`) publishes a pending approval card and an operator approves it via `lotan supervisor attach` or the Hub UI
- **THEN** `runtime-state.json` records the `"approved"` decision in `resolved_approvals`, removes the card from `pending_approvals`, and the flow observes the approval even after a supervisor restart

### Requirement: Auto-scoped multi-repo `lotan supervisor run` and `self-release` conductor rollout
`lotan supervisor run` SHALL scope to the current repository when invoked inside one (or with `--repo`/`--config`), and outside a repository SHALL scope to all `~/.lotan/repos.json` repositories (with per-repo layered plugin configs) plus connected Hub clients. `localReleaseHost.Conductors()` SHALL discover live local conductors via `election.Probe` and collect their exhausted runs.

#### Scenario: Out-of-repo `lotan supervisor run` operates across registered local repos and Hub clients
- **WHEN** `lotan supervisor run` is invoked outside any git repository with two repositories registered in `~/.lotan/repos.json` and a remote client registered on the Hub
- **THEN** `StatusCollector` and the enabled deterministic flows inspect both local repositories using their per-repository layered configs alongside the remote Hub client, and `LivePluginRegistry` tracks user-scope skills and plugins

### Requirement: `lotan supervisor vault --json` projects non-secret Vault settings
`lotan supervisor vault [--json]` and `lotan supervisor plugins [--json]` SHALL include the non-secret `address` and expanded `token_file` fields of `[supervisor.vault]` without reading or echoing any token value.

#### Scenario: `lotan supervisor vault --json` shows `address` and `token_file` without reading tokens
- **WHEN** `[supervisor.vault]` sets `address = "https://vault.internal:8200"` and `token_file = "~/.config/vault/token"`
- **THEN** `lotan supervisor vault --json` prints `address` and the home-expanded `token_file` and never opens the token file
