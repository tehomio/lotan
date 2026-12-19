# Proposal: Multi-Provider Model Flipping with Native Pi `google-ai-ultra`

## Problem

When Google Gemini was not natively available in `pi`, Lotan bridged Gemini into the fleet via a synthetic `antigravity-gemini` provider:

- Build panes assigned to `antigravity-gemini` still launched their Pi orchestrator on `anthropic` (`orchestratorSettingsProvider`), forcing `pauseOnAnthropicHalt` to halt `antigravity-gemini` whenever Anthropic halted.
- `.shachar/harness/lotan/src/reviewer-routing.ts` hardcoded `"anthropic" | "antigravity-gemini"` and intercepted `subagent` tool calls to shell out to external `shachar-agy-*` CLI agents (`launch.mjs`), carrying external-process overhead and a `16 KiB` workflow input limit.
- `internal/usage` hardcoded a fixed `[2]Rotation` (`anthropic`, `openai-codex`), `scheduler/paneprovider.go` hardcoded `anthropic` as tie-breaker and fallback, `activation/render.go` statically picked the first sorted other provider for reviewers, and scheduler-dispatched Research panes were pinned to `anthropic` without participating in headroom flipping.

`pi` (v1.8.0+) now provides Google Gemini models directly via the native `google-ai-ultra` provider (`gemini-4-neon`, `gemini-4-carbon`, `gemini-4-hydrogen`, `gemini-3.5-flash-lite`). Lotan can now run Pi orchestrators, builders, Research panes, and cross-family reviewers natively across N providers without the `antigravity-gemini` external-CLI shim.

## Scope

### In scope
- Replace `antigravity-gemini` with native Pi `google-ai-ultra` (retire `shachar-agy-*` external-CLI Pi rewriting, `orchestratorSettingsProvider` Anthropic shim, and `pauseOnAnthropicHalt`).
- Feed `google-ai-ultra` subscription quota from `agy usage --json` (`gemini-5h` / `gemini-weekly` buckets in `~/.shachar/usage.json`), decoupled from Anthropic halts, while keeping `usage.json` v1 wire-compatible during rollout.
- Generalize `internal/usage` and scheduler pane provider selection to N providers (`anthropic`, `google-ai-ultra`, optional `openai-codex`, etc.) with tie-breaking and fallback in `[usage] auth_keys` order.
- Reject retired `antigravity-gemini` in configuration with a clear migration error naming `google-ai-ultra`.
- Ship default `google-ai-ultra` tier bindings in `.shachar/adapters/tiers.toml` matching `agy-tiers.toml`.
- Include scheduler-dispatched Research panes in N-provider headroom flipping (`{model}`/`{effort}` in `[worker] research_command`, `[worker] research_persona` defaulting to `"architect"`, `provider` journaling, per-provider caps and 95% forced handoffs).
- Replace binary `reviewer-routing.ts` external-CLI rewriting with dynamic N-provider quota-aware cross-family reviewer routing over native Pi runtime agents, falling back to same-family only when all other providers are halted.

### Out of scope
- Mid-session model switching inside a running Pi pane on rate-limit or quota exhaustion.
- Building a direct HTTP/OAuth quota probe for `google-ai-ultra` (reuses `agy usage --json` until one exists).
- Removing standalone `agy` harness support (`.shachar/adapters/agy-tiers.toml` and Antigravity IDE/CLI agent rendering remain untouched).
- Changes to the external `pi-multi-pass` package.

## Settled decisions

1. **Replace `antigravity-gemini` with native Pi `google-ai-ultra`**: Retire the external-CLI `agy` bridge, Anthropic orchestrator shim, and `pauseOnAnthropicHalt` for Pi; keep `agy-tiers.toml` for standalone `agy` harness only.
2. **Quota source**: Reuse `agy usage --json` (`gemini-5h` / `gemini-weekly` buckets in `usage.json`) for `google-ai-ultra` quota, decoupled from `anthropic` halt.
3. **N-provider fleet & tie-breaking**: Generalize flipping and usage to N providers (`anthropic`, `google-ai-ultra`, optional `openai-codex`, etc.) with tie-breaking and fallback in `[usage] auth_keys` order, removing hardcoded `anthropic` bias.
4. **Dynamic cross-family reviewer routing**: Route review personas dynamically in the Lotan Pi extension to the healthiest *other* provider (different family from the builder/pane), falling back to same-family only if all other providers are halted.
5. **Default tier bindings**: Ship `google-ai-ultra` defaults in `.shachar/adapters/tiers.toml` matching `agy-tiers.toml` (`frontier`: `gemini-4-neon`/`xhigh`, `capable`: `gemini-4-neon`/`high`, `balanced`: `gemini-4-neon`/`medium`, `efficient`: `gemini-4-hydrogen`/`low`).
6. **Research panes**: Scheduler-dispatched Research panes participate in N-provider headroom flipping like Build panes (`{model}`/`{effort}` in `research_command` resolved from `[worker] research_persona` defaulting to `architect`, journaling `provider`, and counting toward provider caps/95% handoff).
7. **Flipping granularity**: Flip pane provider at spawn, revive, and 95% forced handoff only; dynamic routing applies to subagent reviewer calls.
8. **Backward compatibility**: Clean cutover in config (reject `antigravity-gemini` with a migration error naming `google-ai-ultra`), while keeping `~/.shachar/usage.json` backward-compatible during rollout (preserving `rotations` + `antigravity` alongside generalized N-provider fields).

## Affected Public Surfaces

- `shachar/tiers` — default `google-ai-ultra` tier bindings in `.shachar/adapters/tiers.toml`.
- `shachar/configuration` — `[worker] research_persona`, `{model}`/`{effort}` in `[worker] research_command`, rejection of `antigravity-gemini` in `[usage] auth_keys`.
- `shachar/throttling` — generalized N-provider `usage.json` v1 compatibility, `google-ai-ultra` backed by `agy` Gemini quota buckets without Anthropic coupling, Research panes counted in per-provider caps/handoffs.
- `shachar/worker` — N-provider headroom selection with `auth_keys`-order tie-breaking/fallback for both Build and Research panes, N-provider `cross_family`, retirement of `.pi/settings.same-family.json` swap.
- `shachar/journal` — Research `run.spawned`/`run.revived` journaling `provider`.
- `shachar/cli` — `shachar activate` emitting reviewer bindings and strict `modelScope` entries for native Pi cross-family reviewer agents.
- `shachar/harness` — Lotan Pi extension dynamic N-provider cross-family reviewer routing and `*G:` statusline highlight for `google-ai-ultra`.
