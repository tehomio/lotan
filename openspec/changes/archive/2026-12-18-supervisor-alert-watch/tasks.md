# Tasks: Supervisor Alert Watch (`supervisor-alert-watch`)

Dependency-ordered, file-disjoint work packages mapped to lifecycle `package_owners` (`junior-engineer`, `mid-engineer`, `senior-engineer`).

## T1 — Local-only `[supervisor.alerts]` config schema, map-merge decode & validation

- [ ] 1.1 Implement local-only `[supervisor.alerts]` types, defaults, map-merge decode, validation, and tests (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** none
- **Files:**
  - `internal/config/supervisor.go` (new)
  - `internal/config/supervisor_test.go` (new)
  - `internal/config/types.go`
  - `internal/config/decode.go`
  - `internal/config/load.go`
  - `internal/config/enterprise_test.go`
- **Work:**
  - Define `Supervisor`, `SupervisorAlerts`, `AlertSource` types, defaults (`DefaultSupervisor`, `DefaultSupervisorAlerts`, `DefaultAlertSource`), path helpers (`SupervisorDir`, `SupervisorAlertsStatePath`, `SupervisorRegistryPath`, `SupervisorBriefStatePath`), `LoadSupervisorAlerts(home)`, and `validateSupervisor` in `internal/config/supervisor.go`.
  - Wire `Supervisor` field on `config.Config` and `DefaultConfig` in `types.go`; wire `{"supervisor", &cfg.Supervisor}` and `decodeSupervisor` (per-source map-level merge preserving lower-layer fields and merging `channel_repos`) in `decode.go`; update `knownBelow` in `decode.go` to step through `reflect.Map` into `t.Elem()` so unknown keys inside `[supervisor.alerts.sources.<name>]` are caught.
  - Wire `validateSupervisor` into `validateEnterprise` in `load.go` (keeping `supervisor` out of `committableKeys` so committed layers refuse it before decode).
  - Add behavioral tests in `supervisor_test.go` and committed-layer refusal cases in `enterprise_test.go`.
- **Acceptance criteria:**
  - Default `config.Load` resolves `Supervisor.Alerts.Enabled == false`, `PollIntervalSeconds == 600`, `LookbackHours == 24`, `DrainMode == "auto"`, `MaxDrainPriority == nil`, non-nil empty `Sources`.
  - Committed `.agents/lotan.toml` setting any `[supervisor]` key fails load before decode naming the key and local layer without echoing values.
  - User-global `~/.lotan/config.toml` + per-repo `~/.lotan/repos/<key>/config.toml` merge sources by name and merge fields within a named source (e.g., per-repo `enabled = false` or `target_repo` override preserves global `provider`/`transport`/`server`/`channel_patterns`).
  - Invalid providers, transports, globs, priorities, source names, endpoints, or unknown keys under `sources.<name>` fail load naming the offending key.
  - `go test ./internal/config/...` passes.

## T2 — Supervisor skill fingerprinting in `internal/prompts`

- [ ] 2.1 Add independent `SupervisorSkill` fingerprinting over core root and 3-layer overlays (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** none *(parallel with T1)*
- **Files:**
  - `internal/prompts/prompts.go`
  - `internal/prompts/supervisor_skill_test.go` (new)
- **Work:**
  - Add `SupervisorSkill string` and `SupervisorSkillPaths []string` to `prompts.Prompts` and `(p Prompts) SupervisorSkillChangedFrom(recorded string) bool`.
  - Compute `SupervisorSkill` in `ResolveAt(cfg, coreRoot)` over `<coreRoot>/.lotan/skills/lotan-supervisor.md`, `<coreRoot>/.lotan/skills/lotan-supervisor-alerts.md`, immediate regular `.md` files under `<coreRoot>/.lotan/skills/lotan-supervisor-alerts/references/` (no-follow via `appendCoreReferenceLeaves`/`readCoreReference`), and applicable 3-layer overlay files (`~/.lotan/overlay`, `<repoRoot>/.agents/overlay` skipped when `cfg.Repo.Mode == config.RepoModeStealth`, `~/.lotan/repos/<key>/overlay`).
  - Keep `Prompts.Supervisor` completely independent so edits to `lotan-supervisor*.md` never move `Prompts.Supervisor`.
  - Add behavioral tests in `supervisor_skill_test.go` (isolating `t.Setenv("HOME", t.TempDir())` so host `~/.lotan/overlay` never leaks into test runs).
- **Acceptance criteria:**
  - Editing `lotan-supervisor.md`, `lotan-supervisor-alerts.md`, a file under `lotan-supervisor-alerts/references/`, or an overlay file moves `SupervisorSkill` without moving `Prompts.Supervisor` or `Prompts.Worker`.
  - Stealth mode (`coreRoot = ~/.lotan/user-assets`) hashes files from `coreRoot` rather than the checkout.
  - `SupervisorSkillChangedFrom("")` returns `false`; `SupervisorSkillChangedFrom(other)` returns `true` iff `SupervisorSkill != "" && SupervisorSkill != other`.
  - `go test ./internal/prompts/...` passes.

## T3 — Same-host supervisor registry, `herdr-core` supervisor label, and cross-conductor skill-brief delivery (`internal/supervisor`, `internal/herdrcore`)

- [ ] 3.1 Implement `internal/supervisor` registry, hub merge, flock-deduped pane briefs, and `herdrcore` `lotan.supervisor` label support (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T1
- **Files:**
  - `internal/herdrcore/herdrcore.go`
  - `internal/herdrcore/client.go`
  - `internal/herdrcore/herdrcore_test.go`
  - `internal/supervisor/registry.go` (new)
  - `internal/supervisor/brief.go` (new)
  - `internal/supervisor/supervisor_test.go` (new)
- **Work:**
  - Add `LabelSupervisor = "lotan.supervisor"` and `SetSupervisorLabel(paneID, supervisorID string) error` (setting or clearing `lotan.supervisor` via `hc label -- <paneID> lotan.supervisor=<id>`) to `internal/herdrcore`, and allow `herdrcore.CLI.WriteChars` on terminals carrying `LabelFleet != "" || LabelSupervisor != ""` while continuing to refuse terminals carrying neither (`TestWriteCharsRefusesTerminalsOutsideAnyFleet` preserved; add `TestWriteCharsAllowsSupervisorLabelledTerminal`).
  - Implement atomic `0600` (inside `0700` `~/.lotan/supervisor/`) `UpsertRegistry`, `RemoveRegistry`, and `LoadLiveLocal` over `config.SupervisorRegistryPath(home)` with `flock` locking and 20-minute staleness pruning.
  - Implement `DiscoverSameHost` merging live same-host entries from local registry (preferred for `mux_backend`/`session` metadata) and Hub `GET /api/v1/supervisors` (only when `[server] enabled == true`, 3s timeout via `netutil.NewHTTPClient`, bearer token from `hubserver.ReadToken`, non-fatal on hub error; Hub-only entries with empty `MuxBackend` fall back to the caller's bound non-headless mux).
  - Implement `BriefOnSkillChange` with cross-conductor `flock` deduplication in `config.SupervisorBriefStatePath(home)` (`skill-briefs.json`) keyed by `(supervisor_id, digest)`.
  - Compose fixed one-line soft-refresh notice carrying only the 12-char digest prefix; send via injected `WriteChars` callback (never resetting panes, recording briefed state only after write succeeds).
  - Add behavioral unit tests in `supervisor_test.go` (including concurrent cross-conductor dedup, stale entry filtering, hub merge preferring local metadata, and write-failure retry).
- **Acceptance criteria:**
  - `herdrcore.CLI.WriteChars` succeeds on a terminal carrying `lotan.supervisor` and still refuses unlabelled foreign terminals (`go test ./internal/herdrcore/...` passes).
  - Private files/dirs are created `0700`/`0600` via `fspath.EnsurePrivateDir`; unsafe/symlinked private paths fail closed without modifying files.
  - N concurrent conductors notifying the same `(supervisor_id, digest)` invoke `WriteChars` exactly once.
  - Failed `WriteChars` returns a non-fatal error and does not mark `(supervisor_id, digest)` as briefed so a later tick retries.
  - `go test ./internal/herdrcore/... ./internal/supervisor/...` passes.

## T4 — `lotan config` JSON, `lotan supervisor alerts [--json]`, and heartbeat registry sync

- [ ] 4.1 Wire `lotan config` JSON, `lotan supervisor alerts [--json]`, and local heartbeat registry sync (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T1, T3
- **Files:**
  - `internal/cli/config_cmd.go`
  - `internal/cli/testdata/golden/TestConfigGolden/synthesised-layer.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/telemetry-from-environment-layer.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/telemetry-routing-and-disabled.golden`
  - `internal/cli/testdata/golden/TestConfigGolden/worker-command-from-environment.golden`
  - `internal/cli/supervisor_cmd.go`
  - `internal/cli/supervisor_cmd_test.go`
  - `internal/cli/argv.go`
- **Work:**
  - Add `Supervisor` (`configSupervisorDocument`) to `configDocument` in `config_cmd.go` with non-nil empty slices/maps (`[]`/`{}`), and update the four `TestConfigGolden` fixtures.
  - Extend `runSupervisorSubcommand` in `supervisor_cmd.go` to dispatch `heartbeat` and `alerts` (updating usage in `supervisor_cmd.go` and `argv.go`).
  - Implement `lotan supervisor alerts [--json]` supporting global and subcommand `--json`, repo-scoped layered config (detecting git via `internal/cli`'s `runGit` seam so `stubGit` tests stay deterministic; inheriting `--repo` for empty `target_repo`) and user-scoped fallback outside git (`config.LoadSupervisorAlerts`), emitting `lotan.supervisor.alerts/v1` JSON or compact human text.
  - Update `runSupervisorHeartbeat` to auto-detect terminal/mux (`HC_TERMINAL_ID`, `HERDR_PANE_ID`, `ZELLIJ_PANE_ID` + `ZELLIJ_SESSION_NAME`, `TMUX_PANE`), sync `~/.lotan/supervisor/registry.json` on heartbeat and `--offline` even when `[server] enabled = false`, and best-effort stamp/clear `lotan.supervisor=<id>` via `herdrcore.CLI.SetSupervisorLabel` when `mux_backend == "herdr-core"` and `terminalID != ""`.
  - Add behavioral tests in `supervisor_cmd_test.go`.
- **Acceptance criteria:**
  - `lotan supervisor alerts --json` emits valid `lotan.supervisor.alerts/v1` in both repo scope and outside-git user scope, resolves effective `target_repo`/`drain_mode`/`max_drain_priority`, sets `active` accurately, and exits `2` on invalid or committed-layer alert config.
  - `lotan supervisor heartbeat` updates local `registry.json` and `--offline` removes it regardless of `[server] enabled`.
  - `TestConfigGolden` and `go test ./internal/cli/...` pass.

## T5 — Dual-channel skill-update propagation (`TickReport`, Hub `RepoState` proto/SSE, conductor)

- [ ] 5.1 Propagate `supervisor_skill_fingerprint` via `TickReport`, Hub `RepoState`/SSE, and conductor seams (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T2, T3 *(parallel with T4)*
- **Files:**
  - `proto/lotan/hub/v1/hub.proto`
  - `internal/scheduler/types.go`
  - `internal/scheduler/tick.go`
  - `internal/scheduler/document.go`
  - `internal/scheduler/document_test.go`
  - `internal/hubclient/state.go`
  - `internal/hubclient/hubclient_test.go`
  - `internal/conductor/conductor.go`
  - `internal/conductor/serve.go`
  - `internal/conductor/supervisor_skill_test.go` (new)
  - `internal/cli/fleet.go`
- **Work:**
  - Add additive `string supervisor_skill_fingerprint = 4;` to `RepoState` in `proto/lotan/hub/v1/hub.proto` (without bumping `hubversion.Min()`), run `mise run go:generate` to regenerate gitignored `internal/hubpb/*.pb.go`.
  - Add `PromptsSupervisorSkill` to `scheduler.TickReport` and `TickReportDocument` (`prompts_supervisor_skill`, directly after `prompts_supervisor`), populate in `Scheduler.tick`, and update `document_test.go`.
  - Populate `SupervisorSkillFingerprint: prompts.Resolve(s.Config).SupervisorSkill` in `hubclient.StateSource.Compose`; add test in `hubclient_test.go` verifying fingerprint inclusion and `sameState` change detection.
  - Add `NotifySupervisorSkill func(digest string) (bool, error)` to `conductor.Seams`; in `conductor.serve`, persist/compare `<stateDir>/supervisor-skill-fingerprint` via a stdlib-only helper inside `internal/conductor` (keeping `internal/conductor` free of `internal/supervisor`/`hubserver`/`grpc` imports; baseline on first sighting, notify on change, update baseline on completion) and wire production delivery in `internal/cli/fleet.go` via `internal/supervisor` (falling back to the conductor's bound non-headless mux client for Hub-only entries with empty `MuxBackend`).
  - Add behavioral tests in `conductor/supervisor_skill_test.go` covering first-start baseline, change notification, reload re-exec persistence, and non-fatal delivery failure.
- **Acceptance criteria:**
  - `tick --json` and `reports.jsonl` include `prompts_supervisor_skill`.
  - Changing a supervisor skill file changes `RepoState.SupervisorSkillFingerprint` and triggers a Hub `ConnectRequest_State` push / SSE `event: state`.
  - First tick writes baseline and sends zero pane briefs; changing digest sends one deduped brief; restarting conductor with unchanged digest sends zero briefs.
  - `mise run go:generate`, `buf lint`, and `go test ./internal/scheduler/... ./internal/hubclient/... ./internal/hubserver/... ./internal/conductor/... ./internal/cli/...` pass.

## T6 — Hidden secondary skill `.lotan/skills/lotan-supervisor-alerts.md`, `references/discord-mcp.md`, and `lotan-supervisor.md` integration

- [ ] 6.1 Author `lotan-supervisor-alerts` skill, `discord-mcp` reference, `lotan-supervisor` gate/refresh, and render adapters (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T4, T5
- **Files:**
  - `.lotan/skills/lotan-supervisor-alerts.md` (new)
  - `.lotan/skills/lotan-supervisor-alerts/references/discord-mcp.md` (new)
  - `.lotan/skills/lotan-supervisor.md`
  - `.agents/skills/lotan-supervisor-alerts/SKILL.md` (rendered via `mise run go:adapters:render`)
- **Work:**
  - Author `.lotan/skills/lotan-supervisor-alerts.md` with `disable-model-invocation: true`, canonical XML sections, concise body (<= 250 lines), zero hardcoded MCP server names/channel patterns, watermark state schema (`~/.lotan/supervisor/alerts-state.json`), open-bead dedup, read-only diagnosis, structured bead format (`alert`, `source:<name>`, `open|noisy|flaky|flapping`), `drain_mode` / `max_drain_priority` / `parent_epic` admission, `[guardrails] never_unattended` → `needs-human` enforcement, and Alert Triage summary table.
  - Author one-hop `.lotan/skills/lotan-supervisor-alerts/references/discord-mcp.md` covering `<server>:list_channels`, `<server>:read_messages` (`after` snowflake cursor, newest-first ordering, `limit` pagination), Grafana embed parsing, and atomic watermark advancement.
  - Update `.lotan/skills/lotan-supervisor.md` (keeping total body ≤ 250 lines to satisfy `target_body_lines_max` with zero `body-concise` warnings): startup & 10m gate on `lotan supervisor alerts --json` (loading `./lotan-supervisor-alerts.md` only when `enabled && active`), soft in-place refresh reaction (no context reset) on `lotan: supervisor skill updated` notice or `prompts_supervisor_skill` / `supervisorSkillFingerprint` change, conditional Alert Triage table in `<outputs>`, clarified `<stop-conditions>` distinguishing gate friction from configured alert triage, and residual `~/.shachar/` → `~/.lotan/` path fixes on lines 20, 22, and 135.
  - Run `mise run go:adapters:render` and `mise run go:generate`.
- **Acceptance criteria:**
  - `.agents/skills/lotan-supervisor-alerts/SKILL.md` carries `disable-model-invocation: true` and points to `.lotan/skills/lotan-supervisor-alerts.md`.
  - `mise run go:adapters:check`, `mise run go:skills:lint`, and `mise run go:context:lint` exit `0` with zero errors (and 0 passive context bytes added).

## T7 — Reference docs, OpenSpec registry & full verification

- [ ] 7.1 Update docs, OpenSpec registry, and run full verification gate (`junior-engineer`)

- **Owner:** `junior-engineer`
- **Depends on:** T6
- **Files:**
  - `docs/scheduler-enterprise.md` (document local-only `[supervisor.alerts]` trust boundary & config reference)
  - `docs/scheduler-web.md` (document additive `RepoState.supervisor_skill_fingerprint` SSE field)
  - `.agents/docs/reference/scheduler-cli.md` (document `lotan supervisor alerts|heartbeat`)
  - `openspec/specs/lotan/README.md` (record `supervisor-alert-watch` deltas under `configuration`, `cli`, `payload`, `worker`, `web`)
- **Work:**
  - Update documentation concisely with exact keys, defaults, CLI usage, and SSE field.
  - Run the complete verification gate and confirm zero regressions:
    - `mise run go:generate`
    - `mise run go:adapters:render && mise run go:adapters:check`
    - `mise run go:skills:lint`
    - `mise run go:context:lint`
    - `mise run go:lint`
    - `mise run repo:lint`
    - `mise run go:test`
- **Acceptance criteria:**
  - All listed verification commands exit `0` cleanly, with no untracked generated artifacts (`payload.tar.gz`, `*.pb.go`, `internal/hubui/dist/`).
