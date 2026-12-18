# Proposal: Complete Supervisor Runtime & Plugin Production Backings

## Why

`lotan supervisor run` currently accepts configuration for eight built-in supervisor plugins (`closeout`, `unblock`, `deploy`, `self_release`, `alerts`, `renovate`, `vault`, `host_hygiene`), custom plugins (`[supervisor.plugins.<name>]`), periodic status snapshots (`status_interval_sec`), and approval cards (`pending_approvals`), yet most of these surfaces lack wired production backings in `internal/cli/supervisor_run_cmd.go` and `internal/cli/supervisor_flows.go`:

- `CloseoutFlow`, `UnblockFlow`, and `DeployFlow` are registered with zero-value structs (`Source`, `Git`, `GH`, `Approvals` all `nil`) and fail every tick.
- `AlertsFlow` lacks `AlertBeads` (disabling bead dedup/commenting) and `AlertsFeedClient` (causing OIDC HTTP alert sources to fail).
- `RenovateFlow` lacks `FixBeads`, `ClientID`, and multi-repo target iteration (failing outside a repository).
- `SelfReleaseFlow` lacks durable `Approvals` (causing `require_approval = true` to fail closed) and `localReleaseHost.Conductors()` returns `nil, nil` (skipping re-exec verification and waiting-run clearing).
- `RunnerConfig.Vault` and `RunnerConfig.Status` are `nil`, so Vault renewal only logs a skip notice and `status_interval_sec` produces no snapshot.
- `[supervisor.runtime]` duplicates Vault and `/tmp` switches (`vault_renew_enabled`, `vault_address`, `tmp_cleanup_enabled`) alongside `[supervisor.vault]` and `[supervisor.host_hygiene]`, and `supervisor_run_cmd.go` loads `[supervisor.runtime]` from the user-global file only, ignoring per-repository overrides.
- Approval decisions from `lotan supervisor attach` or Hub UI remove cards from `pending_approvals` without persisting the decision, so flows cannot observe approvals across ticks or restarts.
- Running `lotan supervisor run` outside a repository disables `PluginRegistry` (`rc.Plugins == nil`), skips skill fingerprinting, and cannot auto-scope across Hub clients and `~/.lotan/repos.json` repositories.

Operators who enable documented supervisor features should get real, end-to-end deterministic execution—and an invariant preventing unbacked enabled plugins from ever shipping again.

## What Changes

1. **Reconcile supervisor config tables & deprecate duplicates:** Make `[supervisor.vault]` (adding `address` and optional `token_file`) and `[supervisor.host_hygiene]` the single sources of truth; deprecate `[supervisor.runtime]` `vault_renew_enabled`, `vault_address`, and `tmp_cleanup_enabled` with backwards-compatible fallback and one-line warnings; fix per-repo `[supervisor.runtime]` layering in `supervisor run`.
2. **Pure-Go Vault HTTP renewer:** Implement `/v1/auth/token/lookup-self` and `/v1/auth/token/renew-self` over `internal/netutil` (proxy, `LOTAN_CA_BUNDLE`, `VAULT_CACERT`/`VAULT_CAPATH`, `VAULT_NAMESPACE`, redirects disabled, strict token redaction), honoring `renew_interval_minutes` and `escalate_interactive_auth`.
3. **Durable approval persistence:** Add bounded `resolved_approvals` to `RuntimeState` (`schema_version = 1`, additive) and a shared `supervisorrun.ApprovalStore` backing both `DeployFlow` and `SelfReleaseFlow`, wired to `attach` and Hub UI decisions.
4. **Full production adapter wiring & `StatusCollector`:** Wire production adapters for all eight built-in plugins (`vault`, `host_hygiene`, `alerts` with OIDC + `AlertBeads`, `renovate` with `FixBeads` + `ClientID` + multi-repo, `closeout`, `unblock`, `deploy`, `self_release` including `Conductors()` via `election.Probe`) and wire `StatusCollector` for `status_interval_sec`.
5. **Multi-repo auto-scope & Hub `PaneDigest` RPC:** Auto-scope `lotan supervisor run` to the current repo inside one, or all Hub clients + `~/.lotan/repos.json` repos outside one; fix `SupervisorSkill` fingerprinting outside repo scope; add additive `HubService.PaneDigest` gRPC RPC (and `Connect` relay + HTTP route) returning SHA-256 screen hashes only (never raw screen text) alongside local multiplexer reads (`herdr-core`/`tmux`/`zellij`).
6. **Custom plugin validation & optional `command` hook:** Validate enabled custom plugin skill files exist and are readable at `supervisor run` startup; add local-only optional deterministic `command` check hook (and `interval_seconds`), refused before decode in committed repo config.
7. **Startup invariant & contract test:** Fail fast with exit `2` at `supervisor run` startup on static config defects, missing custom plugin skill files, or unwired enabled built-in plugin adapters; keep transient runtime outages non-fatal; add a Go contract test proving every built-in plugin wires non-nil production adapters.

## Out of Scope

- Non-supervisor `[git] pr_title_template` rendering.
- SSH fan-out from Go to remote hosts (remote actions and screen digests stay strictly over the authenticated Hub relay).
- Changing Pi `TrimContext` (`ErrTrimUnsupported` remains unchanged).

## Settled decisions

1. **Scope:** Full supervisor backing sweep across all 8 built-in supervisor plugins (`closeout`, `unblock`, `deploy`, `self_release`, `alerts`, `renovate`, `vault`, `host_hygiene`), `StatusCollector` (`status_interval_sec`), durable approval decisions, multi-repo `lotan supervisor run`, and an invariant check forbidding unbacked enabled plugins/knobs. Non-supervisor `[git] pr_title_template`, SSH fan-out from Go, and changing Pi `TrimContext` (`ErrTrimUnsupported`) are out of scope.
2. **Config table reconciliation:** `[supervisor.vault]` and `[supervisor.host_hygiene]` are the single sources of truth. Add `address` and optional `token_file` to `[supervisor.vault]`; drive `/tmp` pruning directly from `[supervisor.host_hygiene]`. Deprecate `[supervisor.runtime]` `vault_renew_enabled`, `vault_address`, and `tmp_cleanup_enabled` with backwards-compatible fallback (when the plugin table does not set them) and a deprecation warning. Fix per-repo `[supervisor.runtime]` layering in `supervisor_run_cmd.go`.
3. **Pure-Go Vault HTTP renewer:** Implement `/v1/auth/token/lookup-self` and `/v1/auth/token/renew-self` over `internal/netutil` (proxy/CA aware, no `vault` binary required, local host only). Token precedence: explicit `[supervisor.vault] token_file` -> `VAULT_TOKEN` env -> `~/.vault-token`. Address precedence: `[supervisor.vault] address` -> `VAULT_ADDR` -> deprecated `[supervisor.runtime] vault_address`. Respect `VAULT_NAMESPACE`, `VAULT_CACERT`/`VAULT_CAPATH`; never log or expose tokens to the harness. Return `ErrVaultReauth` on missing/403/non-renewable token (honoring `escalate_interactive_auth`).
4. **Auto-scope multi-repo & remote `unblock`:** `lotan supervisor run` auto-scopes to the current repo when invoked inside one, and to all Hub clients + `~/.lotan/repos.json` repos when invoked outside (loading per-repo layered plugin configs and running plugin fingerprinting outside repo scope). Add a lightweight Hub `PaneDigest` gRPC RPC returning SHA-256 screen hashes (never raw screen text) for remote `UnblockFlow` stall detection, alongside local multiplexer screen reads (`herdr-core`/`tmux`/`zellij`).
5. **Custom plugins (`[supervisor.plugins.<name>]`):** Validate that the configured skill file exists and is readable at load/startup, fix fingerprinting outside repo scope, and add an optional local/user-layer-only deterministic `command` check hook (refused in committed repo config).
6. **Invariant enforcement:** Fail-fast exit `2` at `supervisor run` startup for static config defects or unwired enabled built-in plugin adapters, plus a Go contract test proving every built-in plugin wires non-nil production adapters. Transient runtime dependency outages (Vault, Hub, GitHub down) warn and wake without crashing `supervisor run`.
7. **Architect tier:** `principal-architect` (`frontier/max`).

## Impact

- **Affected domains:** `lotan/configuration`, `lotan/cli`, `lotan/web`, `lotan/worker`.
- **Blast radius:**
  - *Additive & backwards-compatible:* Protobuf additions (`HubService.PaneDigest`, `Request.pane_digest = 16`, `Reply.pane_digest = 17`), `RuntimeState.resolved_approvals` (`schema_version = 1`), `[supervisor.vault]` (`address`, `token_file`), `[supervisor.plugins.<name>]` (`command`, `interval_seconds`), and `UnblockPane.ScreenSHA256`. Older conductors answer `ERROR_CODE_UNSUPPORTED` (`codes.Unimplemented`), and older hubs answer `codes.Unimplemented`; the supervisor degrades gracefully without failing ticks.
  - *Behavioral tightening:* Default `DefaultSupervisorRuntime().TmpCleanupEnabled` becomes `false` so `[supervisor.host_hygiene] enabled = false` is the single default (operators who explicitly set `[supervisor.runtime] tmp_cleanup_enabled = true` retain `/tmp` pruning via fallback + deprecation warning). `lotan supervisor run` now exits `2` at startup if an enabled custom plugin's skill file is missing/unreadable or if `[supervisor.vault] enabled = true` has no address configured (`address`, `VAULT_ADDR`, or deprecated `vault_address`).
- **Rollback:** Fully reversible by reverting to the prior `lotan` / `lotan-server` binary. All persisted state changes (`resolved_approvals` in `runtime-state.json`) are additive JSON fields ignored by older binaries, and no schema migrations or destructive disk changes occur.
