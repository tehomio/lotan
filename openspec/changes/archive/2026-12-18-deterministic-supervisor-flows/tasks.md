# Tasks: `deterministic-supervisor-flows`

> Dependency legend: tasks in the same wave are strictly file-disjoint and can run in parallel. Tasks marked **[after `supervisor-runtime`]** or **[after `supervisor-plugins`]** sequence behind those epics landing on `main`.

### Wave 1 — Foundation & Contracts (parallel, no cross-epic blockers)

- [ ] **T1: Local-only `[supervisor.unblock]` config & validation**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `internal/config/supervisor.go`, `internal/config/supervisor_test.go`
  - **Acceptance:** Adds `SupervisorUnblock` (`enabled=false`, `poll_interval_seconds=300`, `max_auto_clears_per_run=2`, `stall_minutes=15`, `max_branch_resets=1`, `auto_admit_blockers=true`, default `transient_patterns`) to `config.Supervisor`, excludes `supervisor.unblock.` in `LoadSupervisorAlerts`'s unknown-key filter, enforces committed-layer refusal (exit `2`), and validates all bounds without echoing values.

- [ ] **T2: `internal/supervisorforge` package (`gh` merge/write wrapper)**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/supervisorforge/forge.go`, `internal/supervisorforge/github.go`, `internal/supervisorforge/fake.go`, `internal/supervisorforge/github_test.go`
  - **Acceptance:** Implements `Client` (`ListOpenPRs`, `PRFiles`, `EditPRTitle`, `EditPRBody`, `MergePR` requiring non-empty `headSHA` with `--match-head-commit`, `ClosePR`, `ReopenPR`, `ViewRelease`, `DownloadReleaseAsset`) honoring `[forge] host` and `token_env`, scrubbing secrets, leaving `internal/forge.Forge` untouched, and passing a Go import-graph test proving `internal/scheduler` never imports `internal/supervisorforge`.

- [ ] **T3: Hub gRPC relay commands (`ClearExhausted`, `DrainAdd`, `KillPane`) & HTTP endpoints**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `proto/lotan/hub/v1/hub.proto`, `internal/hubclient/actions.go`, `internal/hubclient/dispatch.go`, `internal/hubclient/hubclient_test.go`, `internal/hubserver/api.go`, `internal/hubserver/http.go`, `internal/hubserver/relay.go`, `internal/hubserver/server_test.go`
  - **Acceptance:** Adds `ClearExhausted`, `DrainAdd`, and `KillPane` to `HubService.Connect` `Request`/`Reply` (`buf lint` + `mise run go:generate` clean), implements authenticated `POST /api/v1/clients/{clientId}/{clear-exhausted,drain-add,kill-pane}` routes, enforces client-side guardrails (`needs-spec`/`needs-human`/`never_unattended` refusal on `DrainAdd`, run-owned pane check via `HC` returning `ERROR_CODE_UNAVAILABLE` when `HC` is nil on `KillPane`), and maps unsupported/refused errors cleanly.

- [ ] **T4: Generic HTTP/JSON alerts feed client (`lotan.supervisor.alerts.feed/v1`) & `command` parser**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `internal/supervisorflows/alerts_feed.go`, `internal/supervisorflows/alerts_feed_test.go`
  - **Acceptance:** Fetches `GET <endpoint>?since=<cursor>` with optional `Authorization: Bearer $<credential_env>` (never logging tokens, 15s timeout, 4 MiB cap) and executes `command` argv with `LOTAN_ALERTS_SINCE`, validating `schema == "lotan.supervisor.alerts.feed/v1"` and returning normalized channels, messages, and next cursor. Tested against `httptest.Server` and a fake command binary.

### Wave 2 — Flow Engine & Six Parallel State Machines **[after `supervisor-runtime`]**

- [ ] **T5: Flow registry, `WakeException` envelope & `supervisorrun.Runner` integration [after `supervisor-runtime`]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T3, `supervisor-runtime`
  - **Files:** `internal/supervisorflows/registry.go`, `internal/supervisorflows/wake.go`, `internal/supervisorflows/registry_test.go`, `internal/supervisorrun/flows.go`, `internal/supervisorrun/runner.go`, `internal/supervisorrun/hub_bridge.go`
  - **Acceptance:** Defines `Flow`, `Env`, `ActionRelay` (local + Hub HTTP client), `WakeException` (`lotan.supervisor.wake/v1`) with `term.ScrubTerminalText` + `<untrusted-flow-data>` framing and `DedupKey` suppression, wires periodic/explicit flow execution into `supervisorrun.Runner` with 0 LLM wakes on quiet ticks, and dispatches `SupervisorControl` `action: "self_release"` through `hub_bridge.go` to `FlowRegistry`.

- [ ] **T6: Flow #1 — Deterministic Epic Closeout (`closeout.go`) [after `supervisor-runtime`, `supervisor-plugins`]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T5, `supervisor-plugins`
  - **Files:** `internal/supervisorflows/closeout.go`, `internal/supervisorflows/closeout_test.go`
  - **Acceptance:** Handles research epic auto-close, OpenSpec archive & delta-spec sync check (`delta-spec-unsynced` wake), Conventional Commit title normalization, detached-worktree rebase capped at `max_rebase_rounds` (`rebase-conflict` wake), CI check (`ci-red` wake), `--match-head-commit` merge, and Release Please PR wait/close-reopen nudge/merge (`release-failed` wake).

- [ ] **T7: Flow #2 — Deterministic Renovate PRs (`renovate.go`) [after `supervisor-runtime`]**
  - **Owner:** `junior-engineer`
  - **Depends on:** T2, T5
  - **Files:** `internal/supervisorflows/renovate.go`, `internal/supervisorflows/renovate_test.go`
  - **Acceptance:** Polls Renovate PRs by `authors`/`labels`, checks `never_unattended` guardrails, toggles rebase checkbox via `EditPRBody` once per SHA on conflict/behind, merges green minor/patch PRs via `supervisorforge.MergePR`, gates majors on `auto_merge_majors` (`renovate-major-approval` wake once per SHA), tracks fix attempts in `renovate-state.json` (`0600` atomic), and escalates past `max_fix_attempts`.

- [ ] **T8: Flow #3 — Deterministic Mechanical Unblocking (`unblock.go`) [after `supervisor-runtime`]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1, T3, T5
  - **Files:** `internal/supervisorflows/unblock.go`, `internal/supervisorflows/unblock_test.go`
  - **Acceptance:** Auto-clears allowlisted transient exhaustions (max `max_auto_clears_per_run`, default 2), auto-admits eligible upstream blockers via `DrainAdd`, reaps panes unchanged `>= stall_minutes` via `KillPane`, caps branch resets at `max_branch_resets` (default 1), works over Hub relay without SSH, and wakes LLM on non-transient/capped cases.

- [ ] **T9: Flow #4 — Deterministic Self-Release runner (`self_release.go`) [after `supervisor-runtime`, `supervisor-plugins`]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T5, `supervisor-plugins`
  - **Files:** `internal/supervisorflows/self_release.go`, `internal/supervisorflows/self_release_test.go`
  - **Acceptance:** Explicit-trigger only (`Interval() == 0`); fails closed on `RELEASE_HOLD`, honors `require_approval`, tags+pushes `<tag_prefix>X.Y.Z`, waits for `release.yml`, verifies SHA-256 checksum before install, runs `lotan init --user --yes` + `lotan verify`, verifies local conductor re-execs (`/proc/<pid>/exe --version` on Linux, fallback on Darwin), and clears waiting runs.

- [ ] **T10: Flow #5 — Deterministic Alert Watch poller (`alerts.go`) [after `supervisor-runtime`]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T3, T4, T5
  - **Files:** `internal/supervisorflows/alerts.go`, `internal/supervisorflows/alerts_test.go`
  - **Acceptance:** Polls `http` and `command` sources with atomic `alerts-state.json` watermarks, filters globs, maps `channel_repos`/`target_repo`, deduplicates against open beads, posts occurrence/resolution comments in Go (0 LLM tokens), enforces `drain_mode`/`max_drain_priority`/`never_unattended`, wakes LLM once per brand-new unrecognized alert, and schedules `alerts-mcp-poll` fallback for `transport = "mcp"`.

- [ ] **T11: Flow #6 — Deterministic Deploy Plumbing (`deploy.go`) [after `supervisor-runtime`, `supervisor-plugins`]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T3, T5, `supervisor-plugins`
  - **Files:** `internal/supervisorflows/deploy.go`, `internal/supervisorflows/deploy_test.go`
  - **Acceptance:** Detects unblocked deploy beads and `lotan ask` deploy approvals, runs bounded `blast_radius.py` summary, publishes `pending_approvals` cards, enforces `never_unattended` before `require_approval = false`, wakes LLM with `deploy-exec` on approval, and runs post-deploy bead closure check + dependent `ClearExhausted`.

### Wave 3 — CLI, Hub UI & Plugin Skills **[after `supervisor-plugins` & `supervisor-runtime`]**

- [ ] **T12: Plugin registry wiring, CLI `lotan supervisor unblock`, `self-release run`, and runner wiring [after `supervisor-plugins`, `supervisor-runtime`]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1, T6, T7, T8, T9, T10, T11, `supervisor-plugins`
  - **Files:** `internal/config/supervisor_plugins.go`, `internal/cli/supervisor_cmd.go`, `internal/cli/supervisor_run_cmd.go`, `internal/cli/config_cmd.go`, `internal/cli/supervisor_flows_test.go`, `internal/cli/testdata/golden/TestConfigGolden/`
  - **Acceptance:** Registers `unblock` in `BuiltinSupervisorPlugins()` (`internal/config/supervisor_plugins.go`), adds read-only `lotan supervisor unblock [--json]` (`lotan.supervisor.unblock/v1`), explicit `lotan supervisor self-release run [--json]`, registers all 6 flows in `lotan supervisor run`, updates `lotan config` JSON + golden fixtures, and verifies exit `0`/`2` contracts.

- [ ] **T13: Hub control `self_release` action & `hubui` deploy/self-release controls [after `supervisor-runtime`]**
  - **Owner:** `junior-engineer`
  - **Depends on:** T9, T11, `supervisor-runtime`
  - **Files:** `internal/hubserver/supervisor_relay.go`, `internal/hubui/web/src/screens/Supervisors.tsx`, `internal/hubui/web/src/api.ts`, `internal/hubui/web/src/screens/Supervisors.test.tsx`
  - **Acceptance:** Extends `POST /api/v1/supervisors/{id}/control` to accept `action: "self_release"`, renders `blast_radius.py` summary details on deploy `pending_approvals` cards, and adds an explicit **Trigger Self-Release** control button; `mise run hubui:build` and `mise run hubui:test` pass.

- [ ] **T14: Update supervisor plugin skills to exception-handler posture & add `lotan-supervisor-unblock.md` [after `supervisor-plugins`]**
  - **Owner:** `junior-engineer`
  - **Depends on:** T12, `supervisor-plugins`
  - **Files:** `.lotan/skills/lotan-supervisor.md`, `.lotan/skills/lotan-supervisor-unblock.md`, `.lotan/skills/lotan-supervisor-closeout.md`, `.lotan/skills/lotan-supervisor-renovate.md`, `.lotan/skills/lotan-supervisor-self-release.md`, `.lotan/skills/lotan-supervisor-alerts.md`, `.lotan/skills/lotan-supervisor-deploy.md` (plus `mise run go:adapters:render`)
  - **Acceptance:** Authors hidden `lotan-supervisor-unblock.md` (`disable-model-invocation: true`, 0 passive bytes), updates the 6 plugin skills to handle structured `lotan.supervisor.wake/v1` exceptions when run under `lotan supervisor run`, and passes `mise run go:adapters:check`, `mise run go:skills:lint`, and `mise run go:context:lint`.
