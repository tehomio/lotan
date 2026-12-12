# shachar/cli Specification Delta

## ADDED Requirements

### Requirement: Repo-scope `init` auto-activates `.pi/settings.json` when a matching profile exists
In repository scope (neither `--user` nor `--stealth`), `shachar init` SHALL resolve a matching profile from `.pi/persona-profiles/` (matching `.pi/settings.json`'s `defaultProvider`, the sole profile, or the ladder's `default_provider`). When resolved and `.pi/settings.json` differs from `activation.Render`, `shachar init` SHALL include it in the plan and atomically re-activate it even if payload assets match. When no profiles exist, it SHALL skip activation without error.

#### Scenario: `shachar init --yes` refreshes stale `.pi/settings.json` after tier ladder update
- **WHEN** `shachar init --yes` runs in a repository whose `.shachar/adapters/tiers.toml` adds `google-ai-ultra` and `.pi/persona-profiles/claude.json` exists
- **THEN** `.pi/settings.json` is atomically updated with `google-ai-ultra` in `subagents.agentOverridesByProvider`, `subagents.reviewerBindings`, and `subagents.modelScope`, while preserving unowned keys

#### Scenario: `shachar init --yes` refreshes `.pi/settings.json` even when payload assets already match
- **WHEN** all payload assets already match on disk, `.pi/persona-profiles/claude.json` exists, and `.pi/settings.json` is drifted from `activation.Render`
- **THEN** `shachar init --yes` does not exit as a no-op; it re-activates `.pi/settings.json` and reports the activation

#### Scenario: `shachar init --user` does not touch `.pi/settings.json`
- **WHEN** `shachar init --user --yes` runs
- **THEN** no repository `.pi/settings.json` is read or modified

### Requirement: `verify` checks `.pi/settings.json` for activation drift and `auth_keys` routability
In repository and stealth scopes when the harness is `pi` and the overlay is valid, `shachar verify` SHALL read-only compare `.pi/settings.json` against `activation.Render` and verify that every `[usage] auth_keys` provider is routable for `build-orchestrator` (and `subagents.reviewerBindings` is present for multi-provider ladders). On drift or missing providers, `shachar verify` SHALL emit a `pi-settings` finding with remediation, set `ok` to `false`, and exit `1`.

#### Scenario: Stale `.pi/settings.json` missing a configured `auth_keys` provider fails `verify`
- **WHEN** `[usage] auth_keys` lists `["anthropic", "google-ai-ultra"]` and `.pi/settings.json` lacks `google-ai-ultra` in `subagents.agentOverridesByProvider` or lacks `subagents.reviewerBindings`
- **THEN** `shachar verify` reports a `pi-settings` finding naming `google-ai-ultra` and the remediation command and exits `1`

#### Scenario: Clean activated `.pi/settings.json` passes `verify`
- **WHEN** `.pi/settings.json` matches `activation.Render` and routes every configured `[usage] auth_keys` provider
- **THEN** `shachar verify` reports no `pi-settings` finding and exits `0` (assuming all other checks pass)
