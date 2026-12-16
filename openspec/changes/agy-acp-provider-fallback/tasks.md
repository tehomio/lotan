# Tasks: Automatic `agy` Fallback for `google-ai-ultra` Monthly Quota Exhaustion

Dependency-ordered, file-disjoint work packages. Engineer owners are assigned to the lowest capable tier per `.lotan/adapters/lifecycle.toml` `package_owners`.

- **Recommended domain label:** none required (repository uses `[selection] mode = "drains"`; realm `lotan`).

## T1: `fallback-latch-store`
- **Depends on:** none
- **Owner:** `mid-engineer`
- **Files:**
  - `internal/events/vocabulary.go`
  - `internal/config/layout.go`
  - `internal/usage/fallback.go`
  - `internal/usage/fallback_test.go`
  - `internal/model/runstate.go`
  - `internal/model/fold.go`
  - `internal/model/fold_spawn_env_test.go`
- **Acceptance criteria:**
  - `events.UsageAgyFallbackActivated`, `events.UsageAgyFallbackCleared`, and `events.RunSpawnedAgyFallbackKey` (`"agy_fallback"`) are registered in the event vocabulary and journal allowlists.
  - `config.Layout.AgyFallbackPath` resolves to `<PrivateRoot>/agy-fallback.json`.
  - `internal/usage/fallback.go` implements atomic `0600` read/write/lock of `AgyFallbackState`, `NextMonthResetUTC`, `RecordAgyFallback429` (immediate quota-exhausted latch and 2-in-5m sliding window), `SetAgyFallbackManual`, `ClearAgyFallback`, and `IsActive(now)` / `IsExpired(now)`.
  - `model.RunState.AgyFallback` folds `agy_fallback` from `run.spawned` and `run.revived` (defaulting to `false` when absent).
  - `go test ./internal/events/... ./internal/config/... ./internal/usage/... ./internal/model/...` passes.

## T2: `usage-fallback-config`
- **Depends on:** none
- **Owner:** `mid-engineer`
- **Files:**
  - `internal/config/types.go`
  - `internal/config/usage.go`
  - `internal/config/load.go`
  - `internal/config/usage_test.go`
  - `internal/cli/config_cmd.go`
  - `internal/cli/config_cmd_test.go`
  - `internal/cli/testdata/*`
- **Acceptance criteria:**
  - `config.Usage.AgyFallback` (`toml:"agy_fallback"`) defaults to `"auto"`, accepts `"auto"`, `"off"`, `"force"` in any layer with local-over-committed precedence, and refuses any other value with a `KindConfig` error naming `usage.agy_fallback` and the setting layer.
  - `lotan config` prints `agy_fallback` in text and JSON outputs without breaking existing config goldens.
  - `go test ./internal/config/... ./internal/cli/... -run TestConfig` passes.

## T3: `conductor-fallback-throttle`
- **Depends on:** `T1`, `T2`
- **Owner:** `senior-engineer`
- **Files:**
  - `internal/conductor/throttle.go`
  - `internal/conductor/conductor.go`
  - `internal/conductor/throttle_fallback_test.go`
  - `internal/cli/usage_wiring.go`
  - `internal/cli/conduct.go`
  - `internal/scheduler/types.go`
- **Acceptance criteria:**
  - `scheduler.ThrottleOrders.AgyFallback` and `scheduler.HandoffTarget.Reason` are wired from `Conductor.throttleCeiling` using effective fallback evaluation (`subscription` mode, `google-ai-ultra` in `auth_keys`, `agy_fallback != "off"`, `agy` available, and `force` or active latch).
  - Expired auto-latches are atomically cleared on rotation and journal `usage.agy_fallback_cleared` (`reason: "month-reset"`).
  - When fallback is active and `anthropic` is halted, `google-ai-ultra` is marked `Halted: true`, `Share: 0`, `Cap: 0` in `ThrottleOrders.Providers`, and fleet `Halted` is recomputed across discovered providers (leaving healthy `openai-codex` open).
  - When fallback is active, running owned non-parked native `google-ai-ultra` Build panes (`!run.AgyFallback`) are emitted in `RequestHandoff` with `Reason: "agy-fallback"`, while already-recycled (`run.AgyFallback`), parked, and Research panes are not.
  - `go test ./internal/conductor/... ./internal/cli/...` passes.

## T4: `scheduler-fallback-routing`
- **Depends on:** `T1`, `T3`
- **Owner:** `senior-engineer`
- **Files:**
  - `internal/scheduler/scheduler.go`
  - `internal/scheduler/tick.go`
  - `internal/scheduler/paneprovider.go`
  - `internal/scheduler/panemodel.go`
  - `internal/scheduler/spawnpane.go`
  - `internal/scheduler/revive.go`
  - `internal/scheduler/throttlephase.go`
  - `internal/scheduler/paneprovider_fallback_test.go`
- **Acceptance criteria:**
  - `Scheduler` carries `AgyFallbackPath` (wired from `internal/cli/conduct.go` in `T3` to avoid per-tick `ResolveLayout`) and a per-`(run, spawn)` dedupe map for belt-and-braces `ExitRateLimited` 429 recording on `google-ai-ultra` when `agy_fallback == "auto"`.
  - During fallback (`orders.AgyFallback`), scheduler-dispatched Research panes check `anthropic`'s `Discovered`/`Halted` status directly, pin to `anthropic` when available, and defer admission if `anthropic` is halted (never selecting `google-ai-ultra`).
  - During fallback, Build panes selected for `google-ai-ultra` keep logical `Provider: "google-ai-ultra"`, resolve `{model}`, `{effort}`, and `orchestratorFloor` from `anthropic`, set `CrossFamily` from `anthropic` availability, and journal `provider: "google-ai-ultra"` and `agy_fallback: true` on `run.spawned`/`run.revived` (`agy_fallback` omitted when false).
  - `applyThrottle` delivers a fallback-specific `HandoffNotice` when `target.Reason == "agy-fallback"` and recycles the pane cleanly via `forceHandoff` + `ResumeFirst` spawn.
  - `go test ./internal/scheduler/...` passes.

## T5: `cli-fallback-and-status`
- **Depends on:** `T1`, `T2`
- **Owner:** `mid-engineer`
- **Files:**
  - `internal/cli/fallback_cmd.go`
  - `internal/cli/fallback_cmd_test.go`
  - `internal/cli/dispatch.go`
  - `internal/cli/argv.go`
  - `internal/cli/board_cmd.go`
  - `internal/cli/board_cmd_test.go`
- **Acceptance criteria:**
  - `lotan fallback [status|on|off|clear] [--note TEXT] [--json]` is dispatched and persists manual toggle/clear in `~/.lotan/agy-fallback.json` across restarts.
  - `lotan status` (text and JSON) surfaces `agy_fallback` when active or forced in subscription mode and omits it when inactive or in API mode (existing status goldens remain green).
  - `go test ./internal/cli/...` passes.

## T6: `lotan-extension-fallback`
- **Depends on:** `T1`
- **Owner:** `senior-engineer`
- **Files:**
  - `.lotan/harness/lotan/src/agy-fallback.ts`
  - `.lotan/harness/lotan/src/reviewer-routing.ts`
  - `.lotan/harness/lotan/src/subscription-status.ts`
  - `.lotan/harness/lotan/src/render-usage.ts`
  - `.lotan/harness/lotan/index.ts`
  - `.lotan/harness/lotan/test/agy-fallback.test.ts`
  - `.lotan/harness/lotan/test/reviewer-routing.test.ts`
  - `.lotan/harness/lotan/test/render-usage.test.ts`
- **Acceptance criteria:**
  - Telemetry-independent `registerAgyFallback(pi)` observes `message_end` for `google-ai-ultra` 429s, updates `~/.lotan/agy-fallback.json` atomically (immediate latch on monthly/quota exhaustion, 2 consecutive 429s within 5 minutes, non-error clears `recent429Ms`), and is never-fatal.
  - `reviewer-routing.ts` registers `lotan-agy-<persona>` `external-cli` agents backed by `.lotan/scripts/antigravity_delegate/launch.mjs` for every delegable review/build persona with a rendered `agy-<persona>.md`.
  - During fallback, `reviewer-routing.ts` reads journal `provider` + `agy_fallback` first, enforces `pi-subagents` `external-cli` guardrails (`16 KiB` `WORKFLOW_INPUT_MAX_BYTES`, blocking `async: false` single-call rewrite to 1-task `workflow: "parallel"`, and ineligible-override fallback to Pi/Claude), and routes: `anthropic` pane → Claude build / `lotan-agy-*` review (falling back to same-family Claude if `agy` Gemini quota is unavailable); latched `google-ai-ultra` pane → `lotan-agy-*` build (`LOTAN_AGY_TASK_V2:` base64url envelope) / native Claude review.
  - `subscription-status.ts` passes `readAgyFallback` and the pane's journal logical provider to `render-usage.ts`, which displays `G(agy):` (or `*G(agy):` when active) during fallback within the 80-column budget.
  - `mise run harness-telemetry:test` passes.

## T7: `docs-and-verification`
- **Depends on:** `T3`, `T4`, `T5`, `T6`
- **Owner:** `junior-engineer`
- **Files:**
  - `docs/scheduler-usage-throttle.md`
  - `.agents/docs/reference/scheduler-cli.md`
- **Acceptance criteria:**
  - Scheduler usage/throttle docs and CLI reference document `[usage] agy_fallback`, `lotan fallback`, `~/.lotan/agy-fallback.json`, mid-run recycling, and fallback subagent routing.
  - `mise run go:generate`, `mise run harness-telemetry:test`, `mise run go:test`, `mise run go:lint`, and `mise run go:adapters:check` all pass cleanly.
