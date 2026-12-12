# Proposal: Pi Settings Auto-Activation, Drift Verification, and Unroutable Provider Handling

## Problem

After shipping native Pi `google-ai-ultra` support and N-provider model flipping (`shachar 0.6.0`), repositories upgraded via `shachar init --yes` updated `.shachar/adapters/tiers.toml` and switched `.agents/scheduler.toml` to `usage.auth_keys = ["anthropic", "google-ai-ultra"]`, yet every Build pane continued spawning on `anthropic` — even when Anthropic was throttled to `cap = 1` at 80% usage while `google-ai-ultra` had ~55% headroom:

1. **Repo-scope `shachar init` does not re-activate `.pi/settings.json`.** Unlike `--stealth` (which calls `activation.ActivateStealth`), repo-scope `init` updates `.shachar/adapters/tiers.toml` and leaves `.pi/settings.json` silently stale — missing both `subagents.agentOverridesByProvider["google-ai-ultra"]` and `subagents.reviewerBindings`.
2. **`shachar verify` does not check `.pi/settings.json`.** It validates `tiers.toml` against `pi --list-models` and reports `0 modified` and `tiers: 30 verified` even when `.pi/settings.json` lacks newly bound providers or `reviewerBindings`.
3. **The scheduler silently drops unroutable configured providers and misreports `cross_family`.** `paneBinding.routable()` returns `false` when `.pi/settings.json` lacks a provider table; `choosePaneProvider` silently skips the provider with no diagnostic, allows Pass 2 to exceed another provider's throttle cap to absorb the spawn, and `crossFamily()` still journals `cross_family: true` without checking routability.
4. **`lotan`'s own repository config** lacks `google-ai-ultra` in `[usage] auth_keys` (no committed `.agents/scheduler.toml` enabling it) and has a stale `.pi/settings.json`.

## Scope

### In scope
- **Repo-scope `shachar init` auto-activation (`cmd/shachar/init_cmd.go`, `internal/activation/`):** Automatically re-activate `.pi/settings.json` during repo-scope `shachar init` when a matching profile exists in `.pi/persona-profiles/` (matching existing `.pi/settings.json`'s `defaultProvider`, or the sole profile / ladder default provider when unambiguous), mirroring `--stealth` behavior.
- **`shachar verify` `.pi/settings.json` drift & routability check (`cmd/shachar/verify_cmd.go`, `internal/activation/`):** Compare `.pi/settings.json` against `activation.Render` output (full-document drift check) AND verify every configured `[usage] auth_keys` provider is routable in `.pi/settings.json` (and present in `reviewerBindings` when multiple providers are bound). Fail `shachar verify` (exit `1`) with a `verifyFinding` naming the drift/missing provider and exact remediation command (`shachar activate <profile>` or `shachar init`).
- **Scheduler unroutable-provider handling & `crossFamily` accuracy (`internal/scheduler/`):**
  - Emit a scheduler diagnostic warning/journal event when a discovered, un-halted `[usage] auth_keys` provider is unroutable in the active `.pi/settings.json`.
  - Respect other providers' throttle caps: Pass 2 in `choosePaneProvider` MUST NOT exceed a healthy provider's throttle cap solely because a discovered sibling provider with remaining cap is unroutable (refuse/defer admission or wait for capacity rather than silently blowing past the cap).
  - Require routability in `crossFamily()` so `run.spawned` / `run.revived` never journals `cross_family: true` when no other discovered, un-halted provider is actually routable in the active binding.
- **Lotan repository configuration:** Re-activate `lotan`'s `.pi/settings.json` and document/align `lotan`'s provider configuration if committed `.agents/scheduler.toml` is desired.

### Out of scope
- Removing `.pi/settings.json` as Pi's runtime settings file (Pi and the Lotan extension require it on disk).
- Modifying machine-private `~/.shachar/repos/<key>/config.toml` files (e.g., `tevel`'s local `research_command`).
- Changing `--stealth` activation behavior (already calls `activation.ActivateStealth`).

## Settled decisions

1. **Repo-scope `shachar init` auto-activation**: Auto-re-activate `.pi/settings.json` during repo-scope `shachar init` when a matching profile exists in `.pi/persona-profiles/` (mirroring `--stealth`).
2. **`shachar verify` drift check**: Perform a full drift check of `.pi/settings.json` against `activation.Render` AND verify all configured `[usage] auth_keys` providers are routable, failing `shachar verify` (exit 1) with an explicit remediation command.
3. **Scheduler unroutable-provider behavior**: Warn/journal an explicit drift diagnostic when a configured, discovered `[usage] auth_keys` provider is unroutable in `.pi/settings.json`, respect other providers' throttle caps (do not blow past a provider's cap in Pass 2 because a sibling is unroutable), and fix `crossFamily` to require routability.

## Live evidence

Observed on 2026-12-12 with `shachar 0.6.0` across `tevel`, `zaphon`, and `lotan`:
- `tevel` (`usage.auth_keys = ["anthropic", "google-ai-ultra"]`): `anthropic` at 80% (`cap=1, force_cap=1`), `google-ai-ultra` at 45% (`level=none`); both live Build panes (`tevel-abhaus` at `20:43:44Z`, `tevel-sx94ru` at `20:52:35Z`) spawned on `anthropic/claude-opus-5-5` with `cross_family: true`.
- `zaphon` (`usage.auth_keys = ["anthropic", "google-ai-ultra"]`): live Build pane (`zaphon-ljqp` at `20:43:51Z`) spawned on `anthropic/claude-opus-5-5` with `cross_family: true`.
- `jq '.subagents.agentOverridesByProvider | keys' .pi/settings.json` returned only `["anthropic", "anthropic-account-2".."anthropic-account-10"]` (and `subagents.reviewerBindings == null`) in all three repos (`tevel`, `zaphon`, `lotan`).
- `shachar verify` exited `0` (`129 matches, 0 modified`, `tiers: 30 verified, 0 unverified`) in `tevel` despite the stale `.pi/settings.json`.
- `lotan` has no `.agents/scheduler.toml`, defaults to `usage.auth_keys = ["anthropic"]`, and has a stale `.pi/settings.json` (Dec 9).

## Affected Public Surfaces

- `shachar/cli` — repo-scope `shachar init` auto-activation of `.pi/settings.json` (and JSON/text reporting), `shachar verify` `.pi/settings.json` drift and routability finding (exit 1 on drift).
- `shachar/worker` — `choosePaneProvider` cap-respecting behavior when a discovered sibling is unroutable, scheduler drift diagnostic note/event for unroutable configured providers, and `crossFamily` requiring routability.
