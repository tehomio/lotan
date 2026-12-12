# shachar/cli Specification Delta

## ADDED Requirements

### Requirement: Repo-scope `init` auto-activates `.pi/settings.json` when a matching profile exists
In repository scope (neither `--user` nor `--stealth`), `shachar init` SHALL check whether `.pi/persona-profiles/` contains a matching persona profile (matching existing `.pi/settings.json`'s `defaultProvider`, the sole profile, or the tier ladder's `default_provider`). When a profile resolves unambiguously and `.pi/settings.json` differs from `activation.Render` output, `shachar init` SHALL include `.pi/settings.json` in its plan and atomically re-activate it (even when all payload assets already match). When no profile directory or profiles exist, `shachar init` SHALL skip activation without error.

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
In repository scope (and stealth mode) when the configured harness is `pi` and the overlay is valid, `shachar verify` SHALL read-only compare `.pi/settings.json` against `activation.Render` output and verify that every provider in `[usage] auth_keys` is routable for `build-orchestrator` in `.pi/settings.json` (and that `subagents.reviewerBindings` is present when multiple providers are bound). On any mismatch or missing provider, `shachar verify` SHALL record a `pi-settings` finding naming the drift/missing provider and the remediation command (`shachar activate <profile>` or `shachar init --yes`), set `ok` to `false`, and exit `1`.

#### Scenario: Stale `.pi/settings.json` missing a configured `auth_keys` provider fails `verify`
- **WHEN** `[usage] auth_keys` lists `["anthropic", "google-ai-ultra"]` and `.pi/settings.json` lacks `google-ai-ultra` in `subagents.agentOverridesByProvider` or lacks `subagents.reviewerBindings`
- **THEN** `shachar verify` reports a `pi-settings` finding naming `google-ai-ultra` and the remediation command and exits `1`

#### Scenario: Clean activated `.pi/settings.json` passes `verify`
- **WHEN** `.pi/settings.json` matches `activation.Render` and routes every configured `[usage] auth_keys` provider
- **THEN** `shachar verify` reports no `pi-settings` finding and exits `0` (assuming all other checks pass)
