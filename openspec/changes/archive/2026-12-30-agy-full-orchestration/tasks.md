# Tasks: `agy-full-orchestration`

> Dependency legend: tasks within the same Wave with satisfied `Depends on:` have strictly disjoint file sets and can execute in parallel. No task modifies live infrastructure (all pre-merge code, assets, tests, and docs). Every task must pass `mise run go:test` and `mise run go:lint` standalone with only its `Depends on:` merged.

## Wave 1 — Prerequisites (`lotan-o6rnk` & `addAgy` Fixes) & Shared ACP Core

- [x] **T1: Publish all core skills and workflows in `RenderUserGeminiSkills` (`lotan-o6rnk`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/adapters/skill.go`, `internal/adapters/skill_test.go`, `internal/install/scope.go`, `internal/install/expected_test.go`, `internal/install/gemini_test.go`, `docs/scheduler-payload.md`
  - **Acceptance:**
    - `adapters.RenderUserGeminiSkills(entries, coreRoot)` discovers all flat non-excluded `.lotan/skills/*.md` AND `.lotan/workflows/*.md` entries (including `lotan-build`, `lotan-research`, `lotan-drain`, `lotan-pull-request`, `lotan-ux`, `docs-arch-*`, `lotan-supervisor*`, `lotan-session-handoff`), rendering both through `r.tmpls["skills"]` with `mapping["pointer"]` rewritten to `` `<coreRoot>/.lotan/{skills,workflows}/<name>.md` `` at `.lotan/harness/gemini/plugins/lotan/skills/<name>/SKILL.md` (leaving `workflow.md.tmpl` unchanged for repo-scope renders).
    - Preserves `disable-model-invocation: true` frontmatter and `UserScopeSkills` lint-first preambles.
    - Behavioral tests in `skill_test.go`, `expected_test.go`, and `gemini_test.go` cover core skills, workflows (`lotan-build`), hidden skills, `lotan verify`, and `retireObsolete` cleanup of stale marker-bearing wrappers; bound with `@spec-ref:`.
    - `docs/scheduler-payload.md` updated; `mise run go:test` and `mise run go:lint` pass.

- [x] **T2: Fix `addAgy` canonical tool names, read-only enforcement, MCP grants, `Step protocol` template, `OrchestratorFloorForAgy`, and `personaaudit` boundaries**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/adapters/render.go`, `internal/adapters/user_agents.go`, `internal/adapters/render_test.go`, `internal/adapters/user_agents_test.go`, `internal/adapters/orchestrator_floor.go`, `internal/adapters/orchestrator_floor_test.go`, `.lotan/adapters/templates/agy-persona.md.tmpl`, `internal/personaaudit/boundaries.go`, `internal/personaaudit/audit_test.go`, `.agents/agy-agents/agy-*.md`, `internal/itest/seam_isolation_test.go`
  - **Acceptance:**
    - `addAgy` emits canonical `agy` CLI tool names (`read_file`, `write_file`, `edit_file`, `run_command`, `call_mcp_tool`, `list_resources`, `read_resource`, `invoke_subagent`) and zero legacy IDE tool names (`list_dir`, `grep_search`, `find_by_name`, `write_to_file`, `replace_file_content`).
    - Honors `[persona.pi.<name>]` `excludeTools` and `tools`: `architecture-diagrammer` gets read + shell + MCP tools with zero `write_file`/`edit_file`; `architect` and `principal-architect` get zero `edit_file`; `build-orchestrator` and `lotan-research` get MCP + `invoke_subagent`; `role = "review"` gets zero mutating tools except `run_command` for `review_shell` (`qa-breaker`).
    - `.lotan/adapters/templates/agy-persona.md.tmpl` includes `## Tool binding` (naming `agy` tools and `lotan_run_subagent`/`lotan subagent run`) and `## Step protocol` (`LIVE CONFIRMATION`, `NAVIGATION`, `SPAWN BUDGET`), gated behind the same persona-only token as `{{context_brief}}` so `agy-lotan-research.md` stays clean.
    - Adds `adapters.OrchestratorFloorForAgy(l, family, persona)` with unit tests.
    - Updates `personaaudit` `agyMutating` to forbid both canonical (`write_file`, `edit_file`) and legacy (`write_to_file`, `replace_file_content`) mutating tools on review personas; re-renders `.agents/agy-agents/agy-*.md`; updates `IT-ISO-07` in `internal/itest/seam_isolation_test.go` (`// itaudit:drift-reviewed=agy-full-orchestration`).
    - `mise run go:adapters:check`, `mise run go:personas:lint`, `mise run go:context:lint`, `mise run go:test`, and `mise run go:lint` pass.

- [x] **T3: Extract shared `internal/agyacp` JSON-RPC 2.0 ACP client from `internal/supervisorrun/agy_acp.go`**
  - **Owner:** `senior-engineer`
  - **Depends on:** none
  - **Files:** `internal/agyacp/client.go`, `internal/agyacp/stderr.go`, `internal/agyacp/client_test.go`, `internal/supervisorrun/agy_acp.go`, `internal/supervisorrun/agy_acp_test.go`, `internal/supervisorrun/harness_env.go`
  - **Acceptance:**
    - Extracts the ACP stdio JSON-RPC 2.0 client (`initialize`, `session/new` with `_meta.antigravity.systemPrompt.append` and `mcpServers`, `session/set_model`, `session/prompt`, queued `Steer`, `session/cancel` `Abort`, `session/close` `NewSession`, fail-closed `session/request_permission` cancellation, `usage_update`, `tool_call`/`tool_call_update`, `ProcessGroup` support, and scrubbed stderr ring) into `internal/agyacp`.
    - `internal/supervisorrun/agy_acp.go` delegates to `*agyacp.Client` with zero behavior change to `HarnessDriver` or supervisor tests.
    - `mise run go:test`, `mise run go:test:race`, and `mise run go:lint` pass.

## Wave 2 — Config, Harness Adapter, OS Sandbox Confinement, & Dual-Family Throttling

- [x] **T4: Multi-harness `[worker] harnesses` list & `[worker.profiles.*]`, first-class `"agy"`, `[antigravity] claude_review_order`, `agy-gemini`/`agy-claude` validation, and `[usage.api_budget]` fail-closed guard**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2
  - **Files:** `internal/events/vocabulary.go`, `internal/config/types.go`, `internal/config/load.go`, `internal/config/usage.go`, `internal/config/tiers.go`, `internal/config/enterprise.go`, `internal/config/load_test.go`, `internal/config/tiers_test.go`, `internal/config/research_persona_test.go`, `internal/config/usage_test.go`
  - **Acceptance:**
    - Adds `events.ProviderAgyGemini = "agy-gemini"` and `events.ProviderAgyClaude = "agy-claude"`.
    - Adds local-only `[worker] harnesses` (`[]string`, scalar `[worker] harness` preserved as 1-element alias with `Harness == Harnesses[0]`) and `[worker.profiles.<name>]` (`command`, `research_command`, `acceptance_command`), removing the `WorkerHarnessAgy` deprecation warning/Pi rewrite and validating every listed harness (`agy` requires `agy acp`, refuses `--server`) plus provider↔harness compatibility against `[usage] auth_keys`.
    - Adds local-only `[antigravity] claude_review_order` (`[]string`, default `["agy", "pi"]`, valid non-empty unique subset of `{"agy", "pi"}`, refused in committed `.agents/lotan.toml`).
    - Defaults unset `[usage] auth_keys` under `harnesses = ["agy"]` to `["agy-gemini", "agy-claude"]` (and mixed `["agy", "pi"]` to `["agy-gemini", "anthropic"]`); updates `validateTierRefs` to validate `"agy-gemini"`/`"agy-claude"` against `agy-tiers.toml` families `"gemini"`/`"claude"`.
    - Adds `APIBudget.HasCaps()` and fails config load closed (exit `2`) when `cfg.Worker.HasHarness(WorkerHarnessAgy)` is combined with any positive `[usage.api_budget]` USD/token cap.
    - Unit tests cover every rule and bind `@spec-ref:`; `mise run go:test` and `mise run go:lint` pass.

- [x] **T5: Implement `internal/harness/agy.go` (`agyAdapter`, `KindAgy`, and `ParseAgyACPWorkerArgv`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T4
  - **Files:** `internal/harness/adapter.go`, `internal/harness/agy.go`, `internal/harness/adapter_test.go`, `internal/harness/agy_test.go`
  - **Acceptance:**
    - `harness.For(config.WorkerHarnessAgy)` returns `agyAdapter{}` (`Kind() == KindAgy`).
    - `agyAdapter.BuildLaunch` enforces `agy acp`, refuses `--server`, ensures `--process-per-session`, adds `--add-dir <renderedRoot>` for consumer repos when present, expands placeholders, and exports `LOTAN_AGY_FAMILY`.
    - `ParseAgyACPWorkerArgv` cleanly separates real `agy acp` flags from `--model`, `--effort`, and trailing initial prompt argument(s).
    - `harness.LaunchEnv(config.WorkerHarnessAgy, lc)` succeeds without requiring full `agy acp` argv validation and exports `LOTAN_AGY_FAMILY`; unit tests cover `LaunchEnv("agy", ...)` and bind `@spec-ref:`; `mise run go:test` and `mise run go:lint` pass.

- [x] **T6: First-class `agy` OS sandbox confinement on Linux `bwrap` (`pasta`/`proxy-only`) and macOS `sandbox-exec`**
  - **Owner:** `senior-engineer`
  - **Depends on:** T4
  - **Files:** `internal/sandbox/sandbox.go`, `internal/sandbox/bwrap.go`, `internal/sandbox/seatbelt.go`, `internal/sandbox/agy.go`, `internal/sandbox/sandbox_test.go`, `internal/sandbox/agy_test.go`, `internal/sandbox/integration_test.go`
  - **Acceptance:**
    - Keeps `~/.gemini` completely masked for all non-`agy` harnesses.
    - When `Spec.Harness == "agy"`, denies host `~/.gemini` by default (never exposing `conversations/`, `brain/`, `history.jsonl`, `mcp_oauth_tokens.json`, `daemon/`, `persistent_terminals/`, or `mcp_config.json`), binds/stages isolated RW `AgyAppDataDir`, stages only read-only credential/runtime files and `~/.gemini/config/plugins/lotan` (refusing escaping symlinks, zero secret copies written to `StateRunDir`; on macOS Seatbelt exports `LOTAN_AGY_GEMINI_DIR` and `LOTAN_AGY_APP_DATA_DIR` via `WrapResult.EnvOverrides` without mutating non-`agy` probe argv), and exposes `~/.pi/agent/auth.json` strictly read-only when `Spec.AllowPiFailover` is true.
    - Verified across `bwrap` (`full`, `isolated` via `pasta`, `proxy-only` via `_sandbox-proxy-bridge`, `none`) and `sandbox-exec` (`full`, `proxy-only`, `none`; fails closed on `isolated`).
    - Unit tests bind `@spec-ref:`; `mise run go:test` and `mise run go:lint` pass.

- [x] **T7: Dual-family `agy-gemini` + `agy-claude` (`3p-*`) quota observation and fleet throttling wiring**
  - **Owner:** `mid-engineer`
  - **Depends on:** T4
  - **Files:** `internal/conductor/agy.go`, `internal/conductor/agy_test.go`, `internal/cli/usage_wiring.go`, `internal/cli/usage_wiring_test.go`, `internal/cli/conduct.go`, `internal/cli/conduct_test.go`
  - **Acceptance:**
    - Generalizes `conductor.AgyUsage` with `ObservedFamily(family)` and `ObservationForFamily(family, now)` for both `"gemini"` (`gemini-5h`/`gemini-weekly`) and `"claude"` (`3p-5h`/`3p-weekly`), keeping `Observed()`/`Observation(now)` backwards-compatible.
    - `observesAgyUsage(cfg)` returns true in subscription mode whenever `cfg.Antigravity.PublishMixedCache || cfg.Worker.HasHarness(config.WorkerHarnessAgy)`.
    - `buildUsageWiring` wires `events.ProviderAgyGemini`, `events.ProviderAgyClaude`, and `events.ProviderGoogleAIUltra` into `throttle.FleetController` independently per family.
    - Unit tests verify independent shares, caps, halts, and forced handoffs per family and bind `@spec-ref:`; `mise run go:test` and `mise run go:lint` pass.

## Wave 3 — `lotan worker` ACP Runner, Steering IPC, Heartbeat, & In-Pane Subagent Broker

- [x] **T8: `lotan worker` ACP runner (`--harness agy`, `--oneshot`), run-dir steering IPC, heartbeat, and streamed logs**
  - **Owner:** `senior-engineer`
  - **Depends on:** T3, T5, T6
  - **Files:** `internal/worker/worker.go`, `internal/worker/acp_runner.go`, `internal/worker/acp_runner_test.go`, `internal/worker/steer.go`, `internal/worker/steer_test.go`, `internal/cli/worker_cmd.go`, `internal/cli/worker_cmd_test.go`
  - **Acceptance:**
    - Adds `--harness` and `--oneshot` flags to `lotan worker`; populates `SandboxSpec.AgyAppDataDir` and sets `AllowPiFailover = cfg.Antigravity.AllowsPiReviewFailover()`.
    - Drives sandboxed `agy acp --process-per-session` over stdio JSON-RPC 2.0 via `internal/agyacp` (appending `--gemini-dir`/`--app-data-dir` from `WrapResult.EnvOverrides` when present on macOS Seatbelt), injecting `lotan subagent mcp` into `session/new` `mcpServers` and `systemPrompt.append`, applying `session/set_model`, and sending the initial prompt.
    - Streams formatted logs to stdout and bounded rolling `<StateRunDir>/worker-stream.jsonl`, writes atomic `0600` `worker-acp.json` and `worker-heartbeat.json`, polls atomic `0600` `steer-*.json` -> `acpClient.Steer`, and enforces clean `Abort`/process-group teardown on `SIGINT`/`SIGTERM`.
    - Unit tests bind `@spec-ref:`; `mise run go:test`, `mise run go:test:race`, and `mise run go:lint` pass.

- [x] **T9: In-pane subagent broker (`internal/subagent`) and `lotan subagent run|mcp` with cross-family failover**
  - **Owner:** `senior-engineer`
  - **Depends on:** T2, T4, T7
  - **Files:** `internal/subagent/broker.go`, `internal/subagent/broker_test.go`, `internal/subagent/mcp.go`, `internal/subagent/mcp_test.go`, `internal/cli/subagent_cmd.go`, `internal/cli/subagent_cmd_test.go`, `internal/cli/dispatch.go`, `internal/cli/argv.go`, `internal/cli/probe_guard.go`
  - **Acceptance:**
    - Implements `internal/subagent.Run`: loads 4-layer `agy-tiers.toml` + `tiers.toml` + `adapter.toml` + overlay agent resolution (`agy-ovl-<h8>-<name>` vs `agy-<name>`) + read-only `~/.lotan/usage.json`.
    - Authoring calls run `agy --no-server -p --agent <agent> --model <m> --effort <e>`.
    - Cross-family Claude reviews iterate `[antigravity] claude_review_order` (default `["agy", "pi"]`, supporting `["pi", "agy"]` for Pi-first workstations and `["agy"]` for pure-`agy`), trying `agy --no-server -p` (`3p-*` Claude) and/or `pi -p` Anthropic (respecting `excludeTools`) in configured order on exhaustion/halt/429, and degrading to same-family `agy` Gemini (`cross_family: false, degraded: true`) only if every configured Claude backend is unavailable.
    - Exposes `lotan subagent run [--json]` (`lotan.subagent.run/v1`, exit `0`/`1`/`2`) and `lotan subagent mcp` (`lotan_run_subagent` stdio MCP tool); enforces `Setpgid` + timeout kill.
    - Unit tests cover all failover paths, read-only role enforcement, and MCP tool invocation; bind `@spec-ref:`; `mise run go:test` and `mise run go:lint` pass.

## Wave 4 — Scheduler Integration, `lotan attach --run`, & Hub `PaneDigest`

- [x] **T10: Scheduler `agy` pane model resolution, ACP steering delivery, heartbeat stalls/activity, and `main-sync --oneshot`**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T5, T7, T8
  - **Files:** `internal/scheduler/deliver.go`, `internal/scheduler/panemodel.go`, `internal/scheduler/paneorchestrator.go`, `internal/scheduler/spawnpane.go`, `internal/scheduler/brief.go`, `internal/scheduler/refreshphase.go`, `internal/scheduler/reviewloop.go`, `internal/scheduler/throttlephase.go`, `internal/scheduler/stalls.go`, `internal/scheduler/providerhold.go`, `internal/scheduler/paneactivity.go`, `internal/scheduler/mainsync.go`, `internal/scheduler/panemodel_harness_test.go`, `internal/scheduler/paneorchestrator_test.go`, `internal/scheduler/agy_acp_scheduler_test.go`
  - **Acceptance:**
    - `panemodel`/`paneorchestrator` dynamically select each pane's harness from `[worker] harnesses` based on headroom-chosen provider (`agy-gemini`/`agy-claude` -> `agy` with `[worker.profiles.agy]`; `anthropic`/`google-ai-ultra`/`openai-codex` -> `pi`/`claude`/`codex` with its profile), resolving Build, Research, and Acceptance models/efforts from 4-layer `agy-tiers.toml` for `agy` panes, applying `OrchestratorFloorForAgy`, and mapping `"agy-gemini"`/`"agy-claude"` to `ThrottleOrders`.
    - `spawnpane.go` passes `--harness <selected>` to `lotan worker`; `mainsync.go` selects `Harnesses[0]`'s profile and wraps `agy acp` via `lotan worker --oneshot` when launching on `agy`.
    - `deliverPaneMessage` writes atomic `steer-*.json` when `worker-acp.json` is active across `brief.go`, `refreshphase.go`, `reviewloop.go`, and `throttlephase.go` (falling back to `Mux.WriteChars` for non-ACP panes).
    - `stalls.go`, `providerhold.go` (new `observePaneRateLimit` helper extracted from `observePaneScreen`), and `paneactivity.go` read `worker-heartbeat.json` (detecting streaming progress and structured rate limits without calling `Mux.DumpScreen` or `budget.ClassifyScreen`).
    - Unit tests cover all paths and bind `@spec-ref:`; `mise run go:test` and `mise run go:lint` pass.

- [x] **T11: Operator inspection and steering via `lotan attach --run`, ACP-aware `lotan brief`, and heartbeat-backed Hub `PaneDigest`**
  - **Owner:** `mid-engineer`
  - **Depends on:** T7, T8
  - **Files:** `internal/cli/conduct.go`, `internal/cli/conduct_flags.go`, `internal/cli/worker_attach_cmd.go`, `internal/cli/worker_attach_cmd_test.go`, `internal/cli/lifecycle_cmd.go`, `internal/cli/lifecycle_cmd_test.go`, `internal/hubclient/actions.go`, `internal/hubclient/actions_test.go`
  - **Acceptance:**
    - `lotan attach --run <run-id> [--follow] [--steer TEXT]` streams `<StateRunDir>/worker-stream.jsonl`, displays pending `lotan ask` prompts, and delivers operator steering via `steer-*.json` (or answers via journal); refuses combining `--run` with any conductor-only flag on `conductAttachFlagSet` (`--max-priority`, `--interval`, `--max-ticks`, `--no-revive`, `--verbose`, `--no-reload`) with exit `2`; preserves bare `lotan attach [--max-priority N]` unchanged.
    - `lotan brief --run <id> <text>` delivers via `steer-*.json` when `worker-acp.json` is active (no `Mux.WriteChars` required).
    - Hub `Actions.PaneDigest` (`internal/hubclient/actions.go`) reads `<a.Config.RunDir(run.RunID)>/worker-heartbeat.json` (matching `run.SpawnToken`) and hashes `state_digest` before falling back to `a.ScreenReader`, enabling non-empty digests on `headless` ACP workers while leaving `Actions.PaneTail` untouched.
    - Unit tests bind `@spec-ref:`; `mise run go:test` and `mise run go:lint` pass.

## Wave 5 — Integration Journeys, Architecture/Docs, & Audit Verification

- [x] **T12: Tier-1 `agy` worker orchestration & dual-family throttle journeys (`IT-COND-12`, `IT-THR-05`) and Tier-2 live `agy` sandbox leg (`IT-LIVE-03`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T9, T10, T11
  - **Files:** `internal/itest/shims_test.go`, `internal/itest/seam_conductor_test.go`, `internal/itest/seam_throttle_test.go`, `internal/itest/live/seam_sandbox_live_test.go`
  - **Acceptance:**
    - Extends `agyShim` (`shims_test.go`) for one-shot `agy --no-server -p` subagent calls with per-family 429 fault injection and `agy usage --json`.
    - Adds `IT-COND-12` (dynamic multi-harness `harnesses = ["agy", "pi"]` spawning `agy` ACP Build/Research panes + dynamic `pi` failover when `agy-gemini` halts, `lotan subagent run` cross-family failover under both `["pi", "agy"]` and `["agy", "pi"]` orders + `agy-gemini` degradation, run-dir steering brief + `lotan attach --run --steer`, heartbeat stall check, clean reap; zero `time.Sleep`).
    - Adds `IT-THR-05` (dual-family `agy-gemini` + `agy-claude` admission and 95% `3p-5h` forced handoff via `steer-*.json`; `[usage.api_budget]` fail-closed guard is covered at the unit tier).
    - Adds `agy` sandbox confinement leg to `IT-LIVE-03` (`seam_sandbox_live_test.go`).
    - `mise run go:test:it`, `mise run go:it:audit` (total Tier-1 count = 48 < 50), and `mise run go:lint` pass.

- [x] **T13: Update `ARCHITECTURE.md`, `openspec/specs/lotan/README.md`, and scheduler reference docs; verify full spec-test traceability**
  - **Owner:** `junior-engineer`
  - **Depends on:** T12
  - **Files:** `ARCHITECTURE.md`, `openspec/specs/lotan/README.md`, `docs/scheduler-enterprise.md`, `docs/scheduler-usage-throttle.md`, `.agents/docs/reference/scheduler-cli.md`
  - **Acceptance:**
    - Updates `ARCHITECTURE.md` (containers, `internal/agyacp`, `internal/subagent`, `agy` worker sandbox staging, steering IPC) and `openspec/specs/lotan/README.md` registry entries.
    - Documents `[worker] harnesses`, `[worker.profiles.*]`, `lotan subagent run|mcp`, `lotan attach --run`, `[antigravity] claude_review_order`, dual-family `agy-gemini`/`agy-claude` throttling, and `[usage.api_budget]` fail-closed rule in `docs/scheduler-enterprise.md`, `docs/scheduler-usage-throttle.md`, and `.agents/docs/reference/scheduler-cli.md`.
    - `lotan spec check --all --require-every-spec --json`, `mise run go:it:audit`, `mise run go:context:lint`, and `mise run go:lint` exit `0`.

- [x] **T14: Dynamic fleet operational metrics and structured `lotan.fleet.audit/v1` audit logging (`lotan-6e8w6.9`)**
  - **Owner:** `senior-engineer`
  - **Depends on:** T7, T8, T10
  - **Files:** `internal/telemetry/attrs.go`, `internal/telemetry/fleet.go`, `internal/telemetry/fleet_test.go`, `internal/audit/audit.go`, `internal/audit/filesink.go`, `internal/audit/audit_test.go`, `internal/harness/select.go`, `internal/harness/select_telemetry_test.go`, `internal/throttle/fleet.go`, `internal/throttle/fleet_telemetry_test.go`, `internal/scheduler/fleettelemetry.go`, `internal/scheduler/fleettelemetry_test.go`, `internal/worker/acp_runner.go`, `internal/worker/retry.go`, `internal/worker/retry_telemetry_test.go`, `openspec/changes/agy-full-orchestration/specs/lotan/observability/spec.md`
  - **Acceptance:**
    - Emits closed-set bounded `lotan.fleet.*` operational metrics (`operations`, `harness.{selections,failovers}`, `scale.{target,decisions}`, `worker.{retries,retry.backoff_seconds}`, `acp.{events,duration}`) with zero run/bead/session identifiers.
    - Emits redacted, control-char-stripped, length-bounded `lotan.fleet.audit/v1` OTel log records (`audit.<action>`) across scheduler (`spawn`/`reap`/`revive`/`release`/handoff/admit), harness (`select`/`failover`), throttle (`scale.advance`/`throttle.transition`), worker retry, and ACP lifecycle, coexisting with journal and tick-error logs; unit tests bind `@spec-ref:`.
