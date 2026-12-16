# Design: Automatic `agy` Fallback for `google-ai-ultra` Monthly Quota Exhaustion

## Architecture Overview

The fallback mechanism operates transparently on the existing `google-ai-ultra` provider without adding a synthetic provider key to `[usage] auth_keys`. A single user-wide state file (`~/.lotan/agy-fallback.json`) coordinates latch state across all repositories, the Go conductor/scheduler/CLI, and the Lotan Pi extension.

```text
  Pi pane (google-ai-ultra)                Operator CLI
   │ message_end HTTP 429                   │ lotan fallback on|off|clear
   ▼                                        ▼
  .lotan/harness/lotan/src/agy-fallback.ts  internal/cli/fallback_cmd.go
   └──────────────► ~/.lotan/agy-fallback.json (0600, atomic) ◄──────────┘
                         │                        │
                         ▼                        ▼
          Conductor.throttleCeiling        reviewer-routing.ts (tool_call)
           • auto-clear past 1st 00:00 UTC  • reads journal provider + agy_fallback
           • Anthropic 95% → halt fallback  • anthropic pane: Claude build / agy review
           • recycle native google Build    • google fallback pane: agy build / Claude review
                         │                  • non-delegable → Pi/Claude
                         ▼
          Scheduler.buildPaneModel
           • Research → pinned to anthropic
           • Build (google-ai-ultra + fallback) → Claude orchestrator model/effort,
             journals provider="google-ai-ultra", agy_fallback=true
```

## 1. Latch Persistence & Reset Math

### Path & Security (`internal/config/layout.go`, `internal/usage/fallback.go`)
- Stored at `~/.lotan/agy-fallback.json` (`Layout.AgyFallbackPath`, alongside `UsageSnapshotPath`, `UsageLockPath`, `UsageWriterPath`).
- Lockfile: `~/.lotan/agy-fallback.lock` (used for serialized read-modify-write between concurrent Pi panes, conductor, and CLI).
- Permissions: `0600` regular file inside `0700` `~/.lotan`, written atomically via temp file + `fsync` + `rename` (`fspath.OpenPrivateDir` / `fspath.OpenPrivateRegular` in Go; `O_NOFOLLOW` + uid/mode/size checks matching `read-snapshot.ts` in TypeScript).
- Max file size: `16 KiB` (`MaxFallbackBytes = 16384`). A missing file (`ENOENT`) reads as inactive with no error; a corrupt or unsafe file fails closed to inactive (never wedging the fleet or crashing Pi).

### JSON Schema (`version: 1`)
```json
{
  "version": 1,
  "active": true,
  "source": "auto",
  "reason": "quota-exhausted",
  "latchedAtMs": 1765920000000,
  "expiresAtMs": 1767225600000,
  "recent429Ms": [1765919900000, 1765920000000],
  "note": ""
}
```
- `source`: `"auto"` | `"manual"` | `""` (when inactive).
- `reason`: `"quota-exhausted"` | `"consecutive-429"` | `"manual"` | `""`.
- `latchedAtMs`: Unix epoch milliseconds when the latch activated (`0` when inactive).
- `expiresAtMs`: For `source == "auto"`, `NextMonthResetUTC(now).UnixMilli()`. For `source == "manual"`, `0` (persists across restarts and month boundaries until explicitly cleared via `lotan fallback off` / `clear`).
- `recent429Ms`: Bounded list (max 8 entries) of recent `google-ai-ultra` 429 timestamps within the 5-minute sliding window (`FallbackWindow = 5 * time.Minute`).

### Clock & Month-Reset Math
```go
func NextMonthResetUTC(now time.Time) time.Time {
    t := now.UTC()
    return time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}
```
- Go's `time.Date` normalizes `December + 1` to `January 1, 00:00:00 UTC` of `Year + 1`; TypeScript uses `Date.UTC(d.getUTCFullYear(), d.getUTCMonth() + 1, 1, 0, 0, 0, 0)`.
- `State.IsActive(now time.Time) bool`: returns `true` iff `Active` is true AND (`Source != "auto"` OR `ExpiresAtMs == 0` OR `now.UnixMilli() < ExpiresAtMs`).
- When `Active` is true and `Source == "auto"` and `now.UnixMilli() >= ExpiresAtMs`, `State.IsExpired(now)` is true: the conductor clears the file atomically (`active: false`, `recent429Ms: []`) and journals `usage.agy_fallback_cleared` (`reason: "month-reset"`) on `_scheduler`.

## 2. 429 Detection & Latching Rules

### Classification (`internal/usage/fallback.go` & `.lotan/harness/lotan/src/agy-fallback.ts`)
- **HTTP 429 match**: `status === 429` or error text matching `/\b429\b|too many requests|resource_exhausted|rate.?limit/i`.
- **Monthly / quota exhaustion match** (immediate latch): error text matching `/monthly|quota|billing|resource_exhausted|limit\s+exceeded|exhausted/i` alongside an HTTP 429 signal.
- **Consecutive 429 rule**:
  - Prune `recent429Ms` to entries where `nowMs - ts <= 5 * 60 * 1000`.
  - Append `nowMs`.
  - If `quotaExhausted` → latch immediately (`source: "auto"`, `reason: "quota-exhausted"`, `expiresAtMs: NextMonthResetUTC(now)`).
  - Else if `recent429Ms.length >= 2` → latch (`source: "auto"`, `reason: "consecutive-429"`, `expiresAtMs: NextMonthResetUTC(now)`).
- **Consecutive reset**: When a `google-ai-ultra` assistant turn finishes without error (`stopReason !== "error"`) while the latch is inactive and `recent429Ms` is non-empty, clear `recent429Ms` so only *consecutive* 429s within 5 minutes latch. A non-error response never clears an already-active latch.

### Detection Paths
1. **Primary (Pi extension, telemetry-independent)**: `registerAgyFallback(pi)` registered unconditionally in `.lotan/harness/lotan/index.ts`. Listens on `message_end`: when `msg.role === "assistant"` and `normalizeProvider(msg.provider) === "google-ai-ultra"`:
   - On error matching HTTP 429: updates `~/.lotan/agy-fallback.json` under `~/.lotan/agy-fallback.lock` (bounded non-blocking retry, never-fatal).
   - On non-error: if cached/read state has non-empty `recent429Ms` and is inactive, clears `recent429Ms`.
2. **Belt-and-braces (Go scheduler)**: If a `google-ai-ultra` worker exits with `worker.failed`/`worker.finished` classified as `budget.ExitRateLimited` (e.g., Pi crashed before `message_end`), the scheduler's tick feeds `usage.RecordAgyFallback429` once per `(run, spawn)` when `[usage] agy_fallback == "auto"`.

## 3. Configuration Surface (`internal/config/`)

Add `AgyFallback string` (`toml:"agy_fallback"`) to `config.Usage` (`internal/config/types.go`):
- Constants: `AgyFallbackAuto = "auto"` (default), `AgyFallbackOff = "off"`, `AgyFallbackForce = "force"`.
- Layering: allowed in any layer (committed or local; local overrides committed by ordinary layer order, tracked in `usageKeyLayers.agyFallback` in `internal/config/load.go`).
- Validation (`validateUsage` in `internal/config/usage.go`): refuses any value other than `"auto"`, `"off"`, `"force"` with `errs.Configf("usage.agy_fallback (set in %s) must be %q, %q, or %q, got %q", ...)`.
- `lotan config`: prints `agy_fallback` under `[usage]` (text and JSON).

### Effective Fallback Activation
Fallback is **effective** on a conductor rotation iff all of the following hold:
1. Billing mode is `subscription` (`!cfg.Usage.APIMode()`).
2. `events.ProviderGoogleAIUltra` is present in `cfg.Usage.AuthKeys`.
3. `cfg.Usage.AgyFallback != config.AgyFallbackOff`.
4. `agy` is available (`exec.LookPath("agy") == nil`, injected via seam `Conductor.Seams.AgyAvailable` for tests).
5. Either `cfg.Usage.AgyFallback == config.AgyFallbackForce`, OR `~/.lotan/agy-fallback.json` is active at `now` (`state.IsActive(now)`).

If `cfg.Usage.AgyFallback == config.AgyFallbackForce` and `agy` is unavailable, the conductor emits a one-time notice and keeps fallback inactive rather than crashing.

## 4. Conductor & Throttle Semantics (`internal/conductor/throttle.go`, `internal/scheduler/types.go`)

- Add `AgyFallback bool` to `scheduler.ThrottleOrders` and `Reason string` to `scheduler.HandoffTarget` (empty for ordinary 95% throttle handoffs, `"agy-fallback"` for fallback recycling).
- **Anthropic 95% halt coupling (Settled Decision 5)**:
  - In `Conductor.throttleCeiling`, when `agyFallback` is effective and the `anthropic` entry in `c.orders.Providers` has `Halted == true`:
    - Set the `google-ai-ultra` entry in `c.orders.Providers` to `Halted = true`, `Share = 0`, `Cap = 0`.
    - Recompute `c.orders.Halted` as `true` iff every `Discovered` provider in `c.orders.Providers` is `Halted` (so `openai-codex`, if configured and healthy, continues unaffected).
    - Recompute `c.orders.Cap` / return cap accordingly so admission pauses fallback panes while `anthropic` is halted.
- **Mid-run recycling (Settled Decision 4)**:
  - `model.RunState` gains `AgyFallback bool`, folded from `run.spawned` and `run.revived` key `"agy_fallback"` (absent folds as `false`).
  - When `agyFallback` is effective, `retireNativeGoogleBuildTargets(reg, board, dec.Pending)` collects every owned, non-parked, non-pending **Build** slot holder (`run.Workflow != events.WorkflowResearch`) with `run.EffectiveProvider() == events.ProviderGoogleAIUltra && !run.AgyFallback`, and appends them to `c.orders.RequestHandoff` with `Provider: events.ProviderGoogleAIUltra`, `Reason: "agy-fallback"`.
  - The existing `applyThrottle` phase (`internal/scheduler/throttlephase.go`) delivers `HandoffNotice` (noting provider fallback when `Reason == "agy-fallback"`), retires the pane after grace or early exit via `forceHandoff` (which archives the run and hands the bead back), and `ResumeFirst` + spawn immediately launches a replacement pane onto Claude orchestrator + `agy` fallback (`AgyFallback: true`).
- **Transition journaling**:
  - Conductor tracks `lastAgyFallback bool` in memory (initialized from the first rotation) and journals `usage.agy_fallback_activated` / `usage.agy_fallback_cleared` on `_scheduler` when the latch transitions or auto-expires.

## 5. Scheduler Pane Routing (`internal/scheduler/`)

In `Scheduler.buildPaneModel(workflow, runID)` (`internal/scheduler/panemodel.go`):
- Add `AgyFallback bool` to `paneRoute` (written to `run.spawned`/`run.revived` as `"agy_fallback": true` only when true, keeping existing journals unchanged when false).
- **Research panes (`workflow == events.WorkflowResearch`) during fallback (`s.paneOrders != nil && s.paneOrders.AgyFallback`)**:
  - Check `anthropic`'s `Discovered` and `Halted` status directly in `panemodel.go` (do not rely on filtering `choosePaneProvider`, which falls through to `firstRoutableKey`). Pin to `events.ProviderAnthropic` when `anthropic` is discovered and not halted; if `anthropic` is halted or unavailable, defer admission rather than launching on `google-ai-ultra` or another provider.
- **Build panes (`workflow != events.WorkflowResearch`) during fallback (`s.paneOrders != nil && s.paneOrders.AgyFallback`)**:
  - `choosePaneProvider` still weighs `anthropic`, `google-ai-ultra`, and any other configured provider by headroom (`Pct`, `Cap`, `auth_keys` order).
  - When `choosePaneProvider` selects `events.ProviderGoogleAIUltra`:
    - Logical/accounting `route.Provider` stays `"google-ai-ultra"` (counts against `google-ai-ultra`'s cap in `liveByProvider`).
    - `route.AgyFallback = true`.
    - Orchestrator `{model}`, `{effort}`, and `orchestratorFloor` are resolved for `settingsProvider = events.ProviderAnthropic` (Claude is always the orchestrator).
    - `route.CrossFamily` is `true` iff `anthropic` is discovered and not halted (since Claude reviews `agy`'s build work).

## 6. Lotan Pi Extension Subagent Routing (`reviewer-routing.ts`, `agy-fallback.ts`, `render-usage.ts`)

### Runtime Agent Registration (`session_start`)
- Locate `.lotan/scripts/antigravity_delegate/launch.mjs` (checking `cwd`, then `process.env.LOTAN_REPO`, with `.shachar/` legacy fallback).
- Define:
  - `REVIEW_PERSONAS`: `["plan-architect", "review-senior-engineer", "sdet", "test-verifier"]` (existing).
  - `DELEGABLE_BUILD_PERSONAS`: `["architect", "principal-architect", "junior-engineer", "mid-engineer", "senior-engineer", "technical-writer", "failure-triager", "workflow-mechanic", "release-mechanic"]` (all canonical non-orchestrator build/design/docs/triage personas).
- For every persona in `REVIEW_PERSONAS ∪ DELEGABLE_BUILD_PERSONAS` that has a rendered `.lotan/agy-agents/agy-<persona>.md` file (checked alongside `launch.mjs`), register a runtime agent `lotan-agy-<persona>` via `pi.events.emit("pi-subagents:runtime-agent-register:v1", ...)`:
  ```ts
  {
    version: 1,
    name: `lotan-agy-${persona}`,
    definition: {
      description: `Antigravity CLI delegation for ${persona}`,
      systemPrompt: "Follow the task using the selected Antigravity agent.",
      runner: {
        type: "external-cli",
        command: process.execPath,
        args: [launchPath, persona, sessionId, traceparent],
        promptDelivery: "stdin",
      },
    },
  }
  ```
- Existing native Pi `shachar-review-<provider>-<persona>` runtime agents continue to be registered as before.

### Subagent Routing Matrix (`tool_call` on `subagent`)
- Read `detectPaneRoute(env.LOTAN_JOURNAL, env.LOTAN_SPAWN)` returning `{ provider, agyFallback }`.
- Determine `fallbackActive`: `paneRoute.agyFallback || (await readAgyFallback(now())).active`.
- **When `fallbackActive` is `false`**: existing native Pi `shachar-review-<provider>-<persona>` routing runs unchanged; build subagents are untouched.
- **When `fallbackActive` is `true`**:
  - Determine logical pane provider: `paneRoute.provider ?? contextProvider(ctx) ?? "anthropic"`. (Checking `paneRoute.provider` first is required because both `anthropic` panes and latched `google-ai-ultra` panes run Claude as `ctx.model.provider`.)
  - Check `agy` Gemini headroom via `providerHeadroom(snapshot, "google-ai-ultra")`.
  - **Build subagent target (`DELEGABLE_BUILD_PERSONAS`)**:
    - If logical pane provider is `"google-ai-ultra"` AND `lotan-agy-<persona>` is registered AND `typeof target.item.task === "string" && target.item.task.trim() !== ""` AND `agy` Gemini quota is available (or snapshot absent in manual mode): rewrite `target.item.agent = "lotan-agy-" + persona` and `target.item.task = "LOTAN_AGY_TASK_V2:" + Buffer.from(target.item.task, "utf8").toString("base64url")`.
    - If logical pane provider is `"anthropic"`: leave untouched (runs on Pi/Claude).
  - **Review subagent target (`REVIEW_PERSONAS`)**:
    - If logical pane provider is `"anthropic"`: prefer healthiest non-self provider; when `"google-ai-ultra"` is chosen (and `lotan-agy-<persona>` is registered with non-empty `task`), rewrite to `lotan-agy-<persona>` + `LOTAN_AGY_TASK_V2:` envelope instead of native `shachar-review-google-ai-ultra-<persona>`. If `agy` Gemini quota is halted/unavailable, fall back to `shachar-review-anthropic-<persona>` (or another healthy native provider like `openai-codex`).
    - If logical pane provider is `"google-ai-ultra"`: route to native Pi Claude (`shachar-review-anthropic-<persona>`, or healthiest non-`google-ai-ultra` native provider).
  - **`pi-subagents` `external-cli` guardrails (restoring pre-`eac3840` contract)**:
    - Before rewriting any target to `lotan-agy-<persona>`, verify: (a) `task` is a non-empty string with no unresolved chain/workflow placeholders (`{task}`, `{previous}`, `{outputs.*}`), (b) the call has no ineligible overrides (`model`, `fast`, `thinking`, `outputSchema`, `acceptance`, `gate`, `agentContract`, `toolBudget`, `context: "fork"`, or non-empty `skill`), and (c) the serialized `workflow` / `tasks` / `chain` payload after `LOTAN_AGY_TASK_V2:<base64url>` encoding fits within `WORKFLOW_INPUT_MAX_BYTES = 16 KiB` (`16384` bytes). Any target failing these checks stays unmodified on Pi/Claude.
    - Because `pi-subagents` refuses `async: false` on a direct `external-cli` call but awaits `external-cli` workflow children, rewrite a blocking (`async: false`) single-call target into a one-task `workflow: "parallel"` call (provided the resulting `args` fit within `WORKFLOW_INPUT_MAX_BYTES`; otherwise leave on Pi/Claude).
  - **Non-delegable subagents** (`build-orchestrator`, custom/overlay personas without `agy-<persona>.md`, calls with `action`, `workflowScript`, or `options.script`, or calls failing the `external-cli` guardrails above): left untouched on Pi/Claude.

### Statusline (`subscription-status.ts`, `render-usage.ts`)
- `registerUsageStatus` in `.lotan/harness/lotan/src/subscription-status.ts` reads `readAgyFallback(now())` and the pane's journal logical provider (`detectPaneRoute`) and passes `{ agyFallback, logicalProvider }` into `renderUsage` (since latched `google-ai-ultra` panes run Claude as `ctx.model.provider`).
- `renderUsage` in `render-usage.ts` accepts optional `agyFallback?: boolean` and logical pane provider: when `agyFallback` is true, render the Gemini segment label as `G(agy):...` (highlighted `*G(agy):...` when the pane's logical provider is `google-ai-ultra`), preserving the 80-column compaction rules.

## 7. CLI & Status Observability

### `lotan fallback` (`internal/cli/fallback_cmd.go`)
- `lotan fallback [status]` (`--json`): read-only inspection of effective fallback state, config mode, `agy` availability, latch source/reason/timestamps, and recent 429 count.
- `lotan fallback on [--note TEXT]` (`--json`): atomically writes `source: "manual"`, `active: true`, `reason: "manual"`, `expiresAtMs: 0` to `~/.lotan/agy-fallback.json`.
- `lotan fallback off` / `lotan fallback clear` (`--json`): atomically clears `~/.lotan/agy-fallback.json` (`active: false`, `recent429Ms: []`) regardless of whether it was auto or manual.
- Registered in `internal/cli/dispatch.go` and `internal/cli/argv.go`; exit codes `0` (ok), `1` (runtime/I/O error), `2` (usage/config error).

### `lotan status` (`internal/cli/board_cmd.go`)
- In subscription mode when `google-ai-ultra` is configured and fallback is active or forced:
  - Text output adds `agy fallback: active (<source>, <reason>, resets <RFC3339>)` (or `agy fallback: active (manual)` / `agy fallback: forced`).
  - JSON output adds `"agy_fallback": { ... }` (`omitempty` when inactive/API mode, preserving all existing golden outputs).

## 8. Failure Modes & Edge Cases

- **Concurrent 429s across panes**: Serialized via `~/.lotan/agy-fallback.lock` with bounded retry + atomic temp-file rename; if lock acquisition times out, the Pi hook degrades silently (never blocks or crashes a turn).
- **`agy` binary missing on PATH**: Effective fallback evaluates to `false`; native `google-ai-ultra` is not recycled onto a broken delegate, and `config == "force"` logs a one-time warning.
- **`agy` Gemini quota itself hits 95%**: `agyFleetProvider` halts `google-ai-ultra` independently; `reviewer-routing.ts` falls back to same-family Claude reviews.
- **`anthropic` hits 95% while fallback is active**: `google-ai-ultra` fallback share/cap is zeroed and marked halted, pausing fallback admission until `anthropic` recovers.
- **Parked / blocked / exhausted native `google-ai-ultra` Build pane when latch activates**: Excluded by `retireCandidates` (`run.BlockedOrExhausted()`), never recycled or stripped of its human-held worktree.
- **Month boundary crossing (`Dec 31 23:59:59 UTC` → `Jan 1 00:00:00 UTC`)**: `NextMonthResetUTC` rolls the year cleanly; conductor clears the expired auto-latch on the first rotation at or after `00:00 UTC` and journals `usage.agy_fallback_cleared`; manual latches (`expiresAtMs == 0`) are untouched.
- **Non-string or empty `task` on a `subagent` call**: `reviewer-routing.ts` skips `lotan-agy-*` rewrite and leaves the call on Pi/Claude rather than failing `launch.mjs` envelope validation.

## 9. Testing Strategy

Following `docs/testing.md` (behavior-driven, public interfaces, no prose/config-inventory tests):
- **`internal/usage/fallback_test.go`**: Table-driven tests for `NextMonthResetUTC` (including leap-year Feb and Dec→Jan rollover), immediate quota-exhausted 429 latch, 2-in-5m consecutive 429 latch, >5m expiry of first 429, non-error reset of `recent429Ms`, auto-expiry at `00:00 UTC`, manual latch surviving month rollover, and corrupt/missing file fail-closed behavior.
- **`internal/config/usage_test.go`**: Validation of `[usage] agy_fallback` (`"auto"`, `"off"`, `"force"`, invalid value refusal naming layer and key, local-over-committed layering).
- **`internal/conductor/throttle_fallback_test.go`**: Anthropic 95% halt pausing `google-ai-ultra` during fallback (while leaving `openai-codex` open), immediate `RequestHandoff` recycling of running native `google-ai-ultra` Build panes (skipping already-recycled `AgyFallback: true`, parked, and Research panes), auto-clear on month reset journaling `usage.agy_fallback_cleared`, and `agy_fallback = "off"` ignoring the latch file.
- **`internal/scheduler/paneprovider_fallback_test.go`**: Latched Build pane choosing `google-ai-ultra` by headroom while resolving `{model}`/`{effort}`/`orchestratorFloor` from `anthropic` and journaling `provider: "google-ai-ultra"` + `agy_fallback: true`; Research pane pinned to `anthropic` during fallback (never choosing `google-ai-ultra`); `agy_fallback` omitted when false.
- **`internal/cli/fallback_cmd_test.go` & `board_cmd_test.go`**: End-to-end `lotan fallback on|status|off|clear --json` persistence across invocations, and `lotan status` text/JSON rendering when active vs omitted when inactive.
- **`.lotan/harness/lotan/test/agy-fallback.test.ts`, `reviewer-routing.test.ts`, `render-usage.test.ts`**: `message_end` 429 detection & latch file writing; full Build/Review routing matrix for `anthropic` vs latched `google-ai-ultra` panes (including `LOTAN_AGY_TASK_V2:` base64url encoding, non-delegable fallback to Pi/Claude, and `agy` quota exhaustion fallback to same-family); `G(agy):` statusline rendering.
