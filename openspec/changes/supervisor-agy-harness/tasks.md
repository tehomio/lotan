# Tasks: `supervisor-agy-harness`

> Dependency legend: tasks without blocking dependencies can execute in parallel (strictly file-disjoint). Existing tests broken by a task are updated in that same task so every merge passes `mise run go:test`.

- [ ] **T1: Local-only `[supervisor.runtime]` `agy` defaults, `interactive_prompt_model`, and Pi-model validation**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/config/supervisor.go`, `internal/config/load.go`, `internal/config/supervisor_test.go`, `internal/config/enterprise_test.go`
  - **Acceptance:**
    - `[supervisor.runtime]` defaults to `harness = "agy"`, `command = ["agy", "acp", "--dangerously-skip-permissions"]`, `model = "gemini-4-neon-high"`, `interactive_prompt_model = "gemini-4-hydrogen-low"`; `PromptCommand()` returns `["agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i"]` by default and omits `--model` when `interactive_prompt_model = ""` is explicitly set.
    - Opting into `harness = "pi"` without overriding `command`/`model`/`interactive_prompt_model` resolves `command = ["pi", "--mode", "rpc"]`, `model = "anthropic/claude-opus-5-5"`, and `PromptCommand() = ["pi", "--model", <model>]` across user-global and per-repo layers via `reconcileSupervisorRuntime`.
    - `supervisor.runtime.interactive_prompt_model` is refused in committed `.agents/lotan.toml` and rejects control characters.
    - Under `harness = "agy"`, Pi-style `<provider>/<model>` values containing `/` in `model` or `interactive_prompt_model` fail validation naming the dotted key (never echoing the value) and pointing to `agy models` or `harness = "pi"`.
    - Existing config tests in `supervisor_test.go` and `enterprise_test.go` are updated and pass `mise run go:test`.

- [ ] **T2: Shared harness env/redaction helpers and `AgyACPDriver` (`agy acp` JSON-RPC 2.0)**
  - **Owner:** `senior-engineer`
  - **Depends on:** T1
  - **Files:** `internal/supervisorrun/harness_env.go`, `internal/supervisorrun/pi_rpc.go`, `internal/supervisorrun/agy_acp.go`, `internal/supervisorrun/agy_acp_test.go`
  - **Acceptance:**
    - Extracts shared credential-stripping env builder (`VAULT_*`/`LOTAN_*` `*TOKEN*`/`*SECRET*` removed; `LOTAN_SUPERVISOR_*` runtime vars exported) and secret-scrubbed stderr ring from `pi_rpc.go` into `harness_env.go`.
    - `AgyACPDriver` implements `HarnessDriver` over `agy acp` stdio JSON-RPC 2.0: `initialize`, `session/new` (with optional `_meta.antigravity.systemPrompt.append`), `session/set_model` (when `Model != ""`), non-blocking `Prompt` and `Steer` (both queuing into a turn queue delivered immediately on turn completion), `Abort` (`session/cancel`), `NewSession` (`session/close` + `session/new` + optional `session/set_model` + bootstrap prompt), `TrimContext` (`ErrTrimUnsupported`), and orderly `Close`.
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
  - **Files:** `internal/adapters/skill.go`, `internal/adapters/skill_test.go`, `internal/install/scope.go`, `internal/install/verify_adapters.go`, `internal/install/expected_test.go`, `internal/install/verify_adapters_test.go`
  - **Acceptance:**
    - `adapters.RenderUserGeminiSupervisorSkills` renders `.lotan/skills/lotan-supervisor*.md` sources into `.lotan/harness/gemini/plugins/lotan/skills/<name>/SKILL.md` with `GeneratedMarker`, YAML frontmatter (`name`, `description`, `disable-model-invocation` when set), and a pointer to `~/.lotan/skills/<name>.md`.
    - `install.ExpectedEntries(ScopeUser)` includes these entries (placed under `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`), and `obsoleteAdapters` scans `adapters.UserGeminiSkillWrapperPattern` so removed wrappers are flagged cleanly.
    - `expected_test.go`, `skill_test.go`, and `verify_adapters_test.go` are updated and pass `mise run go:test`.

- [ ] **T5: CLI harness factory wiring, `systemPrompt.append`, legacy start hint, and docs**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T3
  - **Files:** `internal/cli/supervisor_run_cmd.go`, `internal/cli/supervisor_run_test.go`, `internal/supervisor/lifecycle.go`, `docs/scheduler-enterprise.md`
  - **Acceptance:**
    - `supervisorHarness` dispatches on `rt.Harness`: `"agy"` creates `AgyACPDriver` with `SystemPromptAppend` pointing to the resolved `lotan-supervisor.md` path (repo root when in repo scope, else `~/.lotan/skills/lotan-supervisor.md`); `"pi"` creates `PiRPCDriver`.
    - `buildSupervisorRunnerConfig` threads `Harness: sup.Runtime.Harness` into `PromptConfig`.
    - `internal/supervisor/lifecycle.go:379` unset `[supervisor] command` hint suggests `command = ["lotan", "supervisor", "run"]`.
    - `docs/scheduler-enterprise.md` documents the `agy` default harness, `pi` opt-in, `interactive_prompt_model`, `agy --mode auto -i` / `ask_question`, and watermark-driven clean recycle.
    - `supervisor_run_test.go` covers harness factory dispatch and `PromptConfig.Harness`; `mise run go:test` and `mise run go:lint` pass.

- [ ] **T6: Integration test `agy` ACP shim and Tier-1 supervisor/isolation/trust journeys**
  - **Owner:** `mid-engineer`
  - **Depends on:** T4, T5
  - **Files:** `internal/itest/shims_test.go`, `internal/itest/seam_supervisor_test.go`, `internal/itest/seam_isolation_test.go`, `internal/itest/seam_trust_test.go`, `internal/itest/testdata/isolation/IT-ISO-04.user.config.toml`, `internal/itest/testdata/isolation/IT-ISO-04.repo.config.toml`
  - **Acceptance:**
    - `agyShim` speaks ACP JSON-RPC 2.0 when invoked with `"acp"` (handling `initialize`, `session/new`, `session/set_model`, `session/prompt`, `session/cancel`, `session/close`, streaming `agent_message_chunk` + `usage_update`, and supporting `EscalateTriage`) while keeping one-shot mode for non-ACP calls.
    - `IT-SUP-01`..`07`, `IT-ISO-02`, `IT-ISO-04`, `IT-ISO-05`, and `IT-TRUST-04` run against default `agy` ACP (with `IT-ISO-04` fixtures using valid `agy` model IDs and `IT-SUP-01` verifying opt-in `harness = "pi"` compatibility as well).
    - `mise run go:test`, `mise run go:test:it`, and `mise run go:it:audit` all pass cleanly.
