# Tasks: Unified Supervisor Plugin System (`supervisor-plugins`)

Dependency-ordered, file-disjoint work packages mapped to lifecycle `package_owners` (`junior-engineer`, `mid-engineer`, `senior-engineer`, `technical-writer`).

## T1 — Unified plugin registry, local-only config schema, layering & validation

- [ ] 1.1 Implement built-in plugin descriptors, 5 new plugin schemas, `[supervisor.plugins.<name>]`, `LoadSupervisor`, and behavioral tests (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** none
- **Files:**
  - `internal/config/supervisor.go`
  - `internal/config/supervisor_plugins.go` (new)
  - `internal/config/supervisor_plugins_test.go` (new)
  - `internal/config/enterprise_test.go`
- **Work:**
  - Add `SupervisorPluginDescriptor`, `BuiltinSupervisorPlugins()`, and `LookupBuiltinSupervisorPlugin()` in `internal/config/supervisor_plugins.go` covering all 7 built-ins (`alerts`, `closeout`, `deploy`, `host_hygiene`, `renovate`, `self_release`, `vault`).
  - Extend `Supervisor` in `internal/config/supervisor.go` with `Closeout`, `Deploy`, `SelfRelease`, `Vault`, `HostHygiene`, and `Plugins map[string]SupervisorCustomPlugin`; update `DefaultSupervisor()`, `decodeSupervisor()` (including name-by-name + `config` key-by-key merging for `plugins`), and `validateSupervisor()`.
  - Add `LoadSupervisor(home string) (Supervisor, error)` enforcing private `0600`/non-symlink user-global checks, rejecting unknown keys under `supervisor.*`, and validating the whole `[supervisor]` table. Keep `LoadSupervisorAlerts(home)` and `LoadSupervisorRenovate(home)` scoped to their own subtable's unknown keys and validation so sibling `[supervisor.*]` tables remain tolerated and `TestLoadSupervisorRenovate/sibling_alerts_table_tolerated` stays green.
  - Add behavioral tests in `supervisor_plugins_test.go` (defaults, layering, partial custom `config` merge, validation refusals, name collisions, `LoadSupervisor` private-file enforcement) and committed-layer refusal tests in `enterprise_test.go` for all new built-ins and `[supervisor.plugins.<name>]`.
- **Acceptance criteria:**
  - All 7 built-in plugins default to `enabled = false`; `Plugins` defaults to empty non-nil map.
  - Committed `.agents/lotan.toml` setting any `[supervisor.<builtin>]` or `[supervisor.plugins.<name>]` key is refused before decode.
  - Per-repo local overrides preserve untouched global fields for both built-ins and custom plugins.
  - `go test ./internal/config/...` passes.

## T2 — Auto-fingerprinting & generalized soft-refresh notice

- [ ] 2.1 Generalize `resolveSupervisorSkill` auto-fingerprinting and `supervisor.Notice()` (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T1
- **Files:**
  - `internal/prompts/prompts.go`
  - `internal/prompts/supervisor_skill_test.go`
  - `internal/supervisor/brief.go`
  - `internal/supervisor/supervisor_test.go`
- **Work:**
  - Update `resolveSupervisorSkill` in `internal/prompts/prompts.go` to auto-discover `.lotan/skills/lotan-supervisor*.md`, immediate regular `.md` leaves under `.lotan/skills/lotan-supervisor*/references/`, matching files across the 3 overlay layers (plus `overlay.toml` when a layer contributes any file, skipping `.agents/overlay` in stealth mode), and enabled custom plugin skill files from `cfg.Supervisor.Plugins` (expanded via `fspath.ExpandUser`, relative paths resolved against `cfg.RepoRoot`, read via `readRegularFile`).
  - Update `Notice(digest string)` in `internal/supervisor/brief.go` to instruct `re-run lotan supervisor plugins --json` instead of `lotan supervisor alerts --json`.
  - Add/update behavioral tests in `internal/prompts/supervisor_skill_test.go` and `internal/supervisor/supervisor_test.go` (including updating `TestNoticeCarriesOnlyTheDigestPrefix` for the generalized `lotan supervisor plugins --json` notice).
- **Acceptance criteria:**
  - Editing any `lotan-supervisor-*.md`, its `references/*.md`, an overlay, or an enabled custom plugin skill file moves `Prompts.SupervisorSkill` without moving `Prompts.Supervisor`.
  - Editing a disabled custom plugin skill file does not move `Prompts.SupervisorSkill`.
  - `supervisor.Notice` emits the generalized `lotan supervisor plugins --json` line and rejects non-hex digests.
  - `go test ./internal/prompts/... ./internal/supervisor/...` passes.

## T3 — Unified `lotan supervisor plugins` CLI, per-plugin subcommands & `lotan config` JSON

- [ ] 3.1 Implement `lotan supervisor plugins`, 5 new `lotan supervisor <verb>` subcommands, and `lotan config` JSON (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T1
- **Files:**
  - `internal/cli/supervisor_cmd.go`
  - `internal/cli/supervisor_cmd_test.go`
  - `internal/cli/config_cmd.go`
  - `internal/cli/argv.go`
  - `internal/cli/testdata/golden/TestConfigGolden/synthesised-layer.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/telemetry-from-environment-layer.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/telemetry-routing-and-disabled.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/worker-command-from-environment.golden`
- **Work:**
  - Refactor `runSupervisorSubcommand` in `internal/cli/supervisor_cmd.go` to dispatch `heartbeat`, `plugins`, and all 7 built-in plugin verbs (`alerts`, `renovate`, `closeout`, `deploy`, `self-release`, `vault`, `host-hygiene`) through a shared scope-resolution helper (`resolveConfig` in repo scope, `config.LoadSupervisor` in user scope).
  - Implement `lotan supervisor plugins [--json]` emitting `lotan.supervisor.plugins/v1` (built-ins alphabetical, then custom plugins alphabetical, expanded custom skill paths, scrubbed text output) and the 5 new per-plugin JSON schemas (`lotan.supervisor.{closeout,deploy,self-release,vault,host-hygiene}/v1`) while keeping `lotan.supervisor.alerts/v1` and `lotan.supervisor.renovate/v1` unchanged.
  - Update `supervisorUsage` and `internal/cli/argv.go`.
  - Extend `configSupervisorDocument` in `internal/cli/config_cmd.go` with all 5 new built-ins and `plugins`, and update the 4 `TestConfigGolden` fixtures.
  - Add behavioral tests in `internal/cli/supervisor_cmd_test.go`.
- **Acceptance criteria:**
  - `lotan supervisor plugins --json` and all 7 `lotan supervisor <verb> --json` commands work in repo scope and user scope, create no files, and exit `2` on invalid or committed-layer config.
  - `TestConfigGolden` and `go test ./internal/cli/...` pass.

## T4 — 5 new hidden built-in plugin skills, slimmed `lotan-supervisor.md` & adapter rendering

- [ ] 4.1 Author the 5 built-in plugin skills, slim `lotan-supervisor.md`, update `alerts`/`renovate` skills, and render adapters (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T3
- **Files:**
  - `.lotan/skills/lotan-supervisor.md`
  - `.lotan/skills/lotan-supervisor-alerts.md`
  - `.lotan/skills/lotan-supervisor-renovate.md`
  - `.lotan/skills/lotan-supervisor-closeout.md` (new)
  - `.lotan/skills/lotan-supervisor-deploy.md` (new)
  - `.lotan/skills/lotan-supervisor-self-release.md` (new)
  - `.lotan/skills/lotan-supervisor-vault.md` (new)
  - `.lotan/skills/lotan-supervisor-host-hygiene.md` (new)
  - `.agents/skills/lotan-supervisor-alerts/SKILL.md` (rendered)
  - `.agents/skills/lotan-supervisor-renovate/SKILL.md` (rendered)
  - `.agents/skills/lotan-supervisor-closeout/SKILL.md` (rendered)
  - `.agents/skills/lotan-supervisor-deploy/SKILL.md` (rendered)
  - `.agents/skills/lotan-supervisor-self-release/SKILL.md` (rendered)
  - `.agents/skills/lotan-supervisor-vault/SKILL.md` (rendered)
  - `.agents/skills/lotan-supervisor-host-hygiene/SKILL.md` (rendered)
- **Work:**
  - Author the 5 new built-in plugin skills with `disable-model-invocation: true`, third-person descriptions with negative triggers, canonical XML sections, and body ≤ 250 lines, preserving all operational guardrails from the extracted workflows.
  - Slim `.lotan/skills/lotan-supervisor.md` (target ≤ 150 lines) to core unblock/watch/status responsibilities + one unified `lotan supervisor plugins --json` plugin gate and soft-refresh section.
  - Update `.lotan/skills/lotan-supervisor-alerts.md` and `.lotan/skills/lotan-supervisor-renovate.md` to reference `lotan supervisor plugins --json` alongside their dedicated verbs.
  - Run `mise run go:adapters:render` and `mise run go:generate`.
- **Acceptance criteria:**
  - All 7 built-in plugin adapters under `.agents/skills/lotan-supervisor-*/SKILL.md` carry `disable-model-invocation: true` and contribute 0 passive context bytes.
  - `mise run go:adapters:check`, `mise run go:skills:lint`, and `mise run go:context:lint` exit `0`.

## T5 — Reference documentation, OpenSpec registry & full verification

- [ ] 5.1 Update reference docs, OpenSpec registry, and run full verification gate (`technical-writer`)

- **Owner:** `technical-writer`
- **Depends on:** T2, T4
- **Files:**
  - `docs/scheduler-enterprise.md`
  - `.agents/docs/reference/scheduler-cli.md`
  - `openspec/specs/lotan/README.md`
- **Work:**
  - Document the unified `[supervisor.<plugin>]` tables, defaults, trust boundary, and `[supervisor.plugins.<name>]` custom plugin contract in `docs/scheduler-enterprise.md`.
  - Document `lotan supervisor plugins [--json]` and all 7 `lotan supervisor <verb> [--json]` commands in `.agents/docs/reference/scheduler-cli.md`.
  - Record the `supervisor-plugins` deltas in `openspec/specs/lotan/README.md` under `lotan/configuration`, `lotan/cli`, `lotan/worker`, and `lotan/payload`.
  - Run the full verification gate:
    - `mise run go:generate`
    - `mise run go:adapters:render && mise run go:adapters:check`
    - `mise run go:skills:lint`
    - `mise run go:context:lint`
    - `mise run go:lint`
    - `mise run repo:lint`
    - `mise run go:test`
- **Acceptance criteria:**
  - All verification commands exit `0` cleanly with no untracked generated artifacts (`payload.tar.gz`, `*.pb.go`, `internal/hubui/dist/`).
