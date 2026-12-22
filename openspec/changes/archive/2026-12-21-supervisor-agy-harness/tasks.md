# Tasks: `supervisor-agy-harness`

> Dependency legend: tasks without blocking dependencies can execute in parallel (strictly file-disjoint). To keep every PR green under both `mise run go:test` and `mise run go:test:it`, T1 keeps `DefaultSupervisorRuntime()` defaulting to `"pi"` while landing all `"agy"` config/validation machinery, and T6 atomically flips the built-in default to `"agy"` alongside docs and Tier-1 integration journeys after T2–T5 have merged.

- [ ] **T1: Local-only `[supervisor.runtime]` `agy` schema, `interactive_prompt_model`, layered reconciliation, and Pi-model validation**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/config/supervisor.go`, `internal/config/load.go`, `internal/config/supervisor_test.go`, `internal/config/enterprise_test.go`
  - **Acceptance:**
    - Adds `SupervisorHarnessAgy = "agy"`, `SupervisorHarnessPi = "pi"`, `DefaultSupervisorAgyModel = "gemini-4-neon-high"`, `DefaultSupervisorAgyPromptModel = "gemini-4-hydrogen-low"`, `DefaultSupervisorPiModel = "anthropic/claude-opus-5-5"`, `DefaultSupervisorCommandFor`, `DefaultSupervisorModelFor`, and local-only `InteractivePromptModel` (`toml:"interactive_prompt_model"`).
    - Keeps `DefaultSupervisorRuntime()` defaulting to `"pi"` (and `DefaultSupervisorModel = DefaultSupervisorPiModel`) until T6 so `mise run go:test:it` stays green before the ACP driver, CLI wiring, and integration shims land.
    - Extends `supervisorDefinedKeys` and adds `reconcileSupervisorRuntime` called from `LoadSupervisor`, `LoadSupervisorRuntime` (hoisting `var seen supervisorDefinedKeys` outside `if p, ok := top["supervisor"]` at `internal/config/supervisor.go:524-531`), and `load.go`: setting `harness = "agy"` without overriding `command`/`model`/`interactive_prompt_model` resolves `["agy", "acp", "--dangerously-skip-permissions"]`, `"gemini-4-neon-high"`, `"gemini-4-hydrogen-low"`, and `PromptCommand() = ["agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i"]` (omitting `--model` when `interactive_prompt_model = ""` is explicitly set); setting `harness = "pi"` resolves Pi defaults.
    - `supervisor.runtime.interactive_prompt_model` is refused in committed `.agents/lotan.toml` and rejects control characters.
    - Under `harness = "agy"`, Pi-style `<provider>/<model>` values containing `/` in `model` or `interactive_prompt_model` fail validation naming the dotted key (never echoing the value) and pointing to `agy models` or `harness = "pi"`.
    - `mise run go:test`, `mise run go:test:it`, and `mise run go:lint` pass standalone.

- [ ] **T2: Shared harness env/redaction helpers and `AgyACPDriver` (`agy acp` JSON-RPC 2.0)**
  - **Owner:** `senior-engineer`
  - **Depends on:** T1
  - **Files:** `internal/supervisorrun/harness_env.go`, `internal/supervisorrun/pi_rpc.go`, `internal/supervisorrun/agy_acp.go`, `internal/supervisorrun/agy_acp_test.go`
  - **Acceptance:**
    - Extracts shared credential-stripping env builder (`VAULT_*`/`LOTAN_*` `*TOKEN*`/`*SECRET*` removed; `LOTAN_SUPERVISOR_*` runtime vars exported) and secret-scrubbed stderr ring from `pi_rpc.go` into `harness_env.go`.
    - `AgyACPDriver` implements `HarnessDriver` over `agy acp` stdio JSON-RPC 2.0: `initialize`, `session/new` (with optional `_meta.antigravity.systemPrompt.append`), `session/set_model` (when `Model != ""`), non-blocking `Prompt` and `Steer` (both queuing into a turn queue delivered immediately on turn completion), `Abort` (`session/cancel`, resetting `aborting = false` when `turnActive` becomes `false` and on `NewSession`/new `Prompt` start so subsequent turns never drop queued follow-ups), `NewSession` (`session/close` + `session/new` + optional `session/set_model` + bootstrap prompt), `TrimContext` (`ErrTrimUnsupported`), and orderly `Close`.
    - Server-initiated `session/request_permission` requests are cancelled fail-closed immediately; `session/update` notifications map to `EventTextDelta`, `EventMessageEnd`, `EventToolStart`/`EventToolEnd`, `EventSubagentState` (for `invoke_subagent`), and `EventContextStats` (from `usage_update`); unexpected process exit emits `EventProcessExit` with scrubbed stderr tail.
    - Verified against a scripted fake ACP child process in `agy_acp_test.go`; `mise run go:test` and `mise run go:test:race` pass.

- [ ] **T3: Runner `agy` context-watermark auto-recycle & harness-aware interactive prompt panes**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1
  - **Files:** `internal/supervisorrun/runner.go`, `internal/supervisorrun/runner_test.go`, `internal/supervisorrun/prompt_panes.go`, `internal/supervisorrun/prompt_text.go`, `internal/supervisorrun/prompt_text_test.go`
  - **Acceptance:**
    - In `Runner.onEvent(EventContextStats)`, when `Runtime.Harness == "agy"` and `EstimatedTokens > TrimHighTokens` (> 0), requests a deferred clean recycle (`requestRecycle`) that waits until `CanRecycle` is true (no active turn, subagents, or pending approvals) before calling `NewSession`; `harness = "pi"` does not trigger this path.
    - `PromptConfig` carries `Harness`; `BuildPromptText` emits `ask_question` for `agy` and `ask_user_question` for `pi`, overridden when `filepath.Base(Command[0])` is explicitly `"pi"` or `"agy"`.
    - Behavioral unit tests in `runner_test.go` and `prompt_text_test.go` pass `mise run go:test`.

- [ ] **T4: User-scope `lotan install` supervisor skills for `agy` (`~/.gemini/config/plugins/lotan/skills/`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/adapters/skill.go`, `internal/adapters/skill_test.go`, `internal/install/scope.go`, `internal/install/expected_test.go`, `internal/install/verify_test.go`
  - **Acceptance:**
    - `adapters.RenderUserGeminiSupervisorSkills` renders `.lotan/skills/lotan-supervisor*.md` sources into `.lotan/harness/gemini/plugins/lotan/skills/<name>/SKILL.md` with `GeneratedMarker`, YAML frontmatter (`name`, `description`, `disable-model-invocation` when set), and an explicit `` `~/.lotan/skills/<name>.md` `` pointer (not repo-relative `.lotan/skills/...`).
    - `install.ExpectedEntries(ScopeUser)` includes these entries (placed under `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`). Existing `unexpectedUnder` coverage on the `.lotan/harness/gemini/plugins/lotan` root reports removed or stray files under `~/.gemini/config/plugins/lotan/skills/` as `Unexpected` in `lotan verify --user` (without touching `obsoleteAdapters`).
    - `skill_test.go`, `expected_test.go`, and `verify_test.go` are updated and pass `mise run go:test`.

- [ ] **T5: CLI harness factory wiring, `systemPrompt.append`, and legacy start hint**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T3
  - **Files:** `internal/cli/supervisor_run_cmd.go`, `internal/cli/supervisor_run_test.go`, `internal/supervisor/lifecycle.go`
  - **Acceptance:**
    - `supervisorHarness` dispatches on `rt.Harness`: `"agy"` creates `AgyACPDriver` with `SystemPromptAppend` pointing to the resolved `lotan-supervisor.md` path in precedence order: `<repoRoot>/.lotan/skills/lotan-supervisor.md` (repo scope, when present), then `<home>/.lotan/skills/lotan-supervisor.md`, then `<home>/.lotan/user-assets/.lotan/skills/lotan-supervisor.md` (stealth user init, when present), falling back to `~/.lotan/skills/lotan-supervisor.md`; `"pi"` creates `PiRPCDriver`.
    - `buildSupervisorRunnerConfig` threads `Harness: sup.Runtime.Harness` into `PromptConfig`.
    - `internal/supervisor/lifecycle.go:379` unset `[supervisor] command` hint suggests `command = ["lotan", "supervisor", "run"]`.
    - `supervisor_run_test.go` covers harness factory dispatch (`agy` vs `pi`), `SystemPromptAppend` skill-path fallback, and `PromptConfig.Harness`; `mise run go:test`, `mise run go:test:it`, and `mise run go:lint` pass standalone.

- [ ] **T6: Flip default supervisor harness to `agy`, update docs, `agy` ACP shim, and Tier-1 journeys**
  - **Owner:** `mid-engineer`
  - **Depends on:** T4, T5
  - **Files:** `internal/config/supervisor.go`, `internal/config/supervisor_test.go`, `docs/scheduler-enterprise.md`, `internal/itest/shims_test.go`, `internal/itest/seam_supervisor_test.go`, `internal/itest/seam_isolation_test.go`, `internal/itest/seam_trust_test.go`, `internal/itest/testdata/isolation/IT-ISO-04.user.config.toml`, `internal/itest/testdata/isolation/IT-ISO-04.repo.config.toml`
  - **Acceptance:**
    - Flips `DefaultSupervisorRuntime()` to `Harness: SupervisorHarnessAgy` (`DefaultSupervisorModel = DefaultSupervisorAgyModel`, `Command = ["agy", "acp", "--dangerously-skip-permissions"]`, `InteractivePromptModel = "gemini-4-hydrogen-low"`) and updates default assertions in `internal/config/supervisor_test.go`.
    - Updates `docs/scheduler-enterprise.md` to document the `agy` default harness, `pi` opt-in, `interactive_prompt_model`, `agy --mode auto -i` / `ask_question`, and watermark-driven clean recycle.
    - Upgrades `agyShim` in `shims_test.go` to speak ACP JSON-RPC 2.0 when invoked with `"acp"` (`initialize`, `session/new`, `session/set_model`, `session/prompt`, `session/cancel`, `session/close`, `agent_message_chunk`, `usage_update`, `EscalateTriage`) while keeping one-shot mode for non-ACP calls.
    - Updates `IT-SUP-01`..`07`, `IT-ISO-02`, `IT-ISO-04` (valid `agy` model IDs `itest-global`/`itest-repo`), `IT-ISO-05`, and `IT-TRUST-05` (`TestITTrust05PATForge`, `renovate` sub-leg at `internal/itest/seam_trust_test.go:984-1002`) to run against default `agy` ACP, with an opt-in `harness = "pi"` leg in `IT-SUP-01`.
    - `mise run go:test`, `mise run go:test:it`, `mise run go:lint`, and `mise run go:it:audit` all pass cleanly.
