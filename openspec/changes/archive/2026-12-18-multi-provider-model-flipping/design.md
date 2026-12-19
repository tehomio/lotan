# Design: Multi-Provider Model Flipping with Native Pi `google-ai-ultra`

## Overview

This design replaces the synthetic `antigravity-gemini` external-CLI bridge with native Pi `google-ai-ultra` execution and generalizes Lotan's model-flipping stack from 2 providers to N providers across Build panes, Research panes, and dynamic cross-family reviewer routing.

```mermaid
flowchart LR
  subgraph Usage["Usage Sampling (internal/usage + agy)"]
    OAuth["OAuth Rotations (anthropic, openai-codex, ...)"]
    Agy["agy usage --json (gemini-5h, gemini-weekly)"]
    Snap["~/.shachar/usage.json (v1 compatible)"]
    OAuth --> Snap
    Agy --> Snap
  end

  subgraph Scheduler["Scheduler & Conductor (Go)"]
    FC["FleetController (N providers, weights, caps, 95% handoff)"]
    Sel["choosePaneProvider (Build + Research, auth_keys tie-break)"]
    Snap --> FC --> Sel
  end

  subgraph PiPane["Pi Pane + Lotan Extension"]
    Orch["Native Pi Orchestrator / Research Agent (chosen provider)"]
    RR["reviewer-routing.ts (healthiest non-self provider, else same-family)"]
    Sel --> Orch
    Snap --> RR
    Orch --> RR
  end
```

## Architecture & Interfaces

### 1. Generalized `internal/usage` and Wire-Compatible `usage.json`

- **Provider constants (`internal/usage/rotation.go`, `internal/events/vocabulary.go`)**:
  - Add `ProviderGoogleAIUltra = "google-ai-ultra"` in both `internal/usage` and `internal/events`.
  - Generalize `Rotations` from `[2]Rotation` to `[]Rotation` and `Snapshot.Rotations` from `[2]RotationObservation` to `[]RotationObservation`.
  - Generalize `Sampler` (`internal/usage/provider.go`) from fixed `[2]familyState` / `[2]adapter` / `[2]Health` to slices/maps keyed by `Provider`, returning `Health() []Health`.
- **Backward-compatible `~/.shachar/usage.json` v1 contract (`internal/usage/snapshot.go`, `.shachar/harness/lotan/src/snapshot.ts`)**:
  - Existing deployed Lotan extensions validate `usage.json` with a strict closed-object check on top-level keys (`['version', 'publishedAtMs', 'freshForMs', 'rotations']` + optional `'antigravity'`). Adding a new top-level key in v1 would break in-flight extensions during rollout.
  - Therefore, v1 keeps those exact top-level keys:
    - `rotations`: ordered array of OAuth-polled provider rotations (`anthropic` first, `openai-codex` second when present, extensible to additional rotation providers).
    - `antigravity`: optional `agy usage --json` snapshot containing `sampledAtMs` and `buckets` (`gemini-5h`, `gemini-weekly`, etc.).
  - Both Go (`internal/usage`, `cmd/shachar/usage_wiring.go`) and the updated Lotan extension (`.shachar/harness/lotan/src/snapshot.ts`) derive `google-ai-ultra` availability and `usedPercent` from `antigravity.buckets['gemini-5h']` and `antigravity.buckets['gemini-weekly']`.
  - `snapshot.ts` relaxes `rotations.length === 2` to `rotations.length >= 1` with any valid provider label while keeping strict per-member validation.

### 2. Conductor & Usage Wiring (`cmd/shachar/usage_wiring.go`, `internal/conductor/throttle.go`)

- Wire `events.ProviderGoogleAIUltra` in `cmd/shachar/usage_wiring.go` to `agyFleetProvider(k, u.ProviderWeights[k], agy, w.now)`, replacing the `ProviderAntigravityGemini` branch.
- Remove `pauseOnAnthropicHalt` from `internal/conductor/throttle.go`. Because `google-ai-ultra` runs its own native Pi orchestrator and subagents, an Anthropic halt never pauses `google-ai-ultra`.
- `internal/throttle/fleet.go` (`FleetController`) and `internal/throttle/shares.go` are already N-provider generic and isolate per-provider caps, hardening, and 95% forced handoffs.
- `retireProviderTargets` (`internal/conductor/throttle.go`) already iterates `board.SlotHolders()` without filtering out Research runs; once Research runs journal `provider`, they are automatically eligible for 95% forced handoff alongside Build panes (verified via behavioral test).
- Update `cmd/shachar/usage_wiring.go` (`poolsFor`) to look up rotations by `rot.Provider` rather than fixed `[2]` indices, and guard `rotationsEqual` in `cmd/shachar/usage_writer.go` with a length check.

### 3. Configuration (`internal/config/`, `cmd/shachar/config_cmd.go`)

- **Retire `antigravity-gemini`**:
  - In `internal/config/usage.go` (`resolveAuthKeys`), refuse `"antigravity-gemini"` with a `KindConfig` error: `usage.auth_keys: "antigravity-gemini" is retired for Pi; replace it with "google-ai-ultra"`.
  - Remove the `antigravity-gemini` → `anthropic` special-case rewrite in `internal/config/tiers.go` (`validateTierRefs`) so `google-ai-ultra` validates directly against `ladder.Providers()`.
- **`[worker] research_persona` and `research_command`**:
  - Add `ResearchPersona string` (`toml:"research_persona"`) to `config.Worker`, defaulting to `"architect"` in `DefaultWorker()`, validated with the same persona-name validator as `orchestrator_persona`, and displayed by `shachar config`.
  - Allow `{model}` and `{effort}` placeholders in `[worker] research_command`.

### 4. Scheduler Provider Selection & Research Panes (`internal/scheduler/`)

- **N-provider `choosePaneProvider` (`internal/scheduler/paneprovider.go`)**:
  - Pass 1: among `orders.Providers` that are `Discovered && !Halted`, `routable(p)`, and `live[p] < p.Cap`, pick the lowest `Pct`.
  - Pass 2: same without the `p.Cap` check.
  - **Tie-breaking**: `paneProviderBetter(a, b)` returns `a.Pct < b.Pct` strictly. Because `orders.Providers` is ordered by `[usage] auth_keys`, ties go to the earliest provider in `auth_keys` order (removing the hardcoded `anthropic` bias).
  - **Fallback** (when `orders == nil`, `orders.Providers` is empty, or no provider passes Pass 1/Pass 2) and **API mode** (`apiPaneProvider`): pick the first `routable` provider in `authKeys`, else `authKeys[0]`.
  - Delete `orchestratorSettingsProvider`; every Pi provider resolves its own tier bindings directly.
- **N-provider `crossFamily(orders, provider)`**:
  - Returns `true` iff `orders != nil` and there exists at least one other provider `q != provider` in `orders.Providers` that is `Discovered && !Halted`. Returns `false` in API mode or when all other providers are undiscovered or halted.
- **Research panes (`internal/scheduler/panemodel.go`, `spawnpane.go`, `revive.go`)**:
  - Resolve Research pane persona from `[worker] research_persona` (default `"architect"`).
  - When `research_command` contains `{model}` or `{effort}`, select the provider through the exact same `apiPaneChooseRoute` / `chooseProvider` path as Build panes (skipping Build's `orchestratorFloor` check, which applies only to `build-orchestrator`).
  - Journal `provider` alongside `cross_family` (and `persona`, `model`, `effort`) on Research `run.spawned` and `run.revived` events.
  - Stop filtering out Research panes in `chooseProvider` (`slices.DeleteFunc(..., model.RunState.IsResearch)`) so Research panes count toward their provider's live cap.

### 5. Default Tier Bindings & Activation (`.shachar/adapters/tiers.toml`, `internal/activation/render.go`)

- **`.shachar/adapters/tiers.toml`**:
  - Add `[tiers.<tier>.google-ai-ultra]` defaults matching `.shachar/adapters/agy-tiers.toml`:
    - `frontier`: `model = "gemini-4-neon"`, `effort = "xhigh"`
    - `capable`: `model = "gemini-4-neon"`, `effort = "high"`
    - `balanced`: `model = "gemini-4-neon"`, `effort = "medium"`
    - `efficient`: `model = "gemini-4-hydrogen"`, `effort = "low"`
  - Leave `.shachar/adapters/agy-tiers.toml` untouched for the standalone `agy` harness.
- **`internal/activation/render.go`**:
  - Continue rendering `subagents.agentOverridesByProvider` for every bound provider (plus `anthropic-account-2..10` mirrors) as static fallback.
  - Emit a structured reviewer binding map at `subagents.reviewerBindings` in `.pi/settings.json`:
    ```json
    "subagents": {
      "reviewerBindings": {
        "<review-persona>": {
          "<provider>": { "model": "<provider>/<model>", "thinking": "<effort>" }
        }
      }
    }
    ```
    so `.shachar/harness/lotan/src/reviewer-routing.ts` uses the exact ladder-resolved bindings without re-parsing TOML.
  - Under `subagents.modelScope.strict = true`, emit `modelScope.agents["shachar-review-<provider>-<persona>"] = { allow: ["<provider>/<model>"] }` for every `(reviewPersona, provider)` pair (including `anthropic-account-2..10/<model>` mirrors for `anthropic`).

### 6. Lotan Pi Extension (`.shachar/harness/lotan/src/`)

- **`snapshot.ts`**:
  - Accept `rotations.length >= 1` with any valid provider label.
  - Export `providerHeadroom(snapshot, provider) -> { available: boolean, usedPercent: number }`:
    - For `google-ai-ultra`: reads `antigravity['gemini-5h']` and `antigravity['gemini-weekly']`. Available iff both exist, are fresh, and have `remainingFraction > 0.05`; `usedPercent = max(fiveHour.usedPercent, weekly.usedPercent)`.
    - For rotation providers (`anthropic`, `openai-codex`, etc.): available iff at least one member is `fresh` with at least one present window and all present windows `< 95%`; `usedPercent` is the minimum over fresh available members of `max(fiveHour?.usedPercent ?? 0, sevenDay?.usedPercent ?? 0)`.
- **`reviewer-routing.ts`**:
  - Retire `shachar-agy-*` `external-cli` registration, `launch.mjs` / `agy-<persona>.md` checks, `SHACHAR_AGY_TASK_V2:` encoding, and the blocking-single `workflow: "parallel"` workaround.
  - On `session_start`, read the workspace `.pi/settings.json` reviewer bindings and each review persona's rendered `.pi/agents/<persona>.md`, and register native Pi runtime agents `shachar-review-<provider>-<persona>` via `pi-subagents:runtime-agent-register:v1` with `model: "<provider>/<model>"` and `thinking: "<effort>"`.
  - On `tool_call` (`subagent` tool) for targets in `REVIEW_SET`:
    1. Determine `paneProvider` from `ctx.model?.provider` (normalizing `anthropic-account-N` → `anthropic`), falling back to the run journal's `provider`.
    2. Evaluate `providerHeadroom(snapshot, p)` for every other provider `p != paneProvider` that has a registered `shachar-review-<p>-<persona>` agent.
    3. Pick the available non-self provider with the lowest `usedPercent` (breaking ties deterministically by provider order in the bindings map) and rewrite `target.item.agent = "shachar-review-<chosen>-<persona>"`.
    4. If all other providers are unavailable/halted (or the snapshot is absent/stale), rewrite `target.item.agent = "shachar-review-<paneProvider>-<persona>"` (explicit same-family fallback).
- **`render-usage.ts`**:
  - Recognize `ctx.model?.provider === 'google-ai-ultra'` (forwarded verbatim by `subscription-status.ts`) and highlight the `G:` statusline segment with `*G:`.

## Failure Modes & Mitigations

| Failure mode | Behavior |
|---|---|
| `agy usage --json` fails or is stale | `google-ai-ultra` reports `Known: true, Detected: false` (fail-closed halt); remaining healthy providers absorb its fleet share automatically via `FleetController.Shares`. |
| `antigravity-gemini` remains in `.agents/scheduler.toml` | `config.Load` fails fast with a `KindConfig` migration message naming `google-ai-ultra`. |
| `google-ai-ultra` not logged in to `pi` | `shachar verify` reports `unverified: provider google-ai-ultra is in use but not logged in to pi` (existing `cli/spec.md` behavior). |
| All non-self providers halted during a review call | `reviewer-routing.ts` rewrites the review call to `shachar-review-<paneProvider>-<persona>` (same-family fallback) instead of failing or hitting a halted provider. |
| Mixed-version rollout of `shachar` writer and Lotan extension | `usage.json` keeps exact v1 top-level keys (`version`, `publishedAtMs`, `freshForMs`, `rotations`, optional `antigravity`), so older extensions never fail closed on unknown keys. |

## Testing Strategy

Behavior-driven tests through public interfaces only (per `AGENTS.md`; no prose or inventory tests):

- `internal/usage`: N-provider `Rotations`/`Sampler` behavior and v1 `usage.json` encode/decode round-trip.
- `internal/config`: `antigravity-gemini` migration refusal naming `google-ai-ultra`; `[worker] research_persona` default and validation; `{model}`/`{effort}` in `research_command`.
- `internal/conductor` & `cmd/shachar`: `google-ai-ultra` wired to `agyFleetProvider`; Anthropic halt does not pause `google-ai-ultra`; Research panes included in per-provider 95% handoff targets.
- `internal/scheduler`: 3-provider `choosePaneProvider` tie-breaking and fallback in `auth_keys` order; N-provider `crossFamily`; Research pane provider selection, `{model}`/`{effort}` expansion, `provider` journaling, and cap counting.
- `internal/activation`: multi-provider `Render` emitting reviewer bindings and strict `modelScope` entries for `shachar-review-<provider>-<persona>`.
- `.shachar/harness/lotan/test/`: `snapshot.test.ts` (N rotations + `providerHeadroom`), `reviewer-routing.test.ts` (3-provider healthiest-other selection + all-others-halted same-family fallback), `render-usage.test.ts` (`*G:` highlight).
- Full validation: `mise run go:generate`, `mise run go:test`, `mise run harness-telemetry:test`, `mise run go:adapters:check`, `mise run go:lint`.
