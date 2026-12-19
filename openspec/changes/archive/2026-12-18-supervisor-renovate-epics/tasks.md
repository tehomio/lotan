# Tasks: Supervisor Renovate Watch & Research Epic Auto-Close (`supervisor-renovate-epics`)

Dependency-ordered, file-disjoint work packages mapped to lifecycle `package_owners` (`junior-engineer`, `mid-engineer`, `senior-engineer`). Designed to be standalone and additive with respect to `supervisor-alert-watch` (`lotan-d0b6`) and `research-auto-drain-epic` (`lotan-25eq`).

## T1 — Local-only `[supervisor.renovate]` config schema, layering & validation

- [ ] 1.1 Implement local-only `[supervisor.renovate]` types, defaults, validation, standalone loader, and tests (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** none
- **Files:**
  - `internal/config/supervisor.go` (create or extend if already present)
  - `internal/config/supervisor_renovate_test.go` (new)
  - `internal/config/types.go`
  - `internal/config/decode.go`
  - `internal/config/load.go`
  - `internal/config/enterprise_test.go`
- **Work:**
  - Define `Supervisor` (with `Renovate SupervisorRenovate`) and `SupervisorRenovate` (`enabled`, `poll_interval_minutes`, `auto_merge_majors`, `merge_method`, `max_fix_attempts`, `authors`, `labels`), `DefaultSupervisor`, `DefaultSupervisorRenovate`, path helpers (`SupervisorDir`, `SupervisorRenovateStatePath`), `LoadSupervisorRenovate(home)`, and `validateSupervisorRenovate` in `internal/config/supervisor.go`.
  - Wire `Supervisor` onto `config.Config` and `DefaultConfig` in `types.go`, wire `{"supervisor", &cfg.Supervisor}` in `decode.go` (extending `decodeSupervisor` if already present), and call `validateSupervisorRenovate` from `validateEnterprise` in `load.go` (keeping `supervisor` excluded from `committableKeys`).
  - Ensure `LoadSupervisorRenovate` enforces private `0600`/non-symlink user-global checks, returns defaults when absent, rejects unknown keys under `supervisor.renovate`, and tolerates sibling `[supervisor.alerts]` if present.
  - Add behavioral tests in `supervisor_renovate_test.go` and committed-layer refusal tests in `enterprise_test.go`.
- **Acceptance criteria:**
  - Default `config.Load` resolves `Supervisor.Renovate` to `Enabled: false`, `PollIntervalMinutes: 15`, `AutoMergeMajors: false`, `MergeMethod: "squash"`, `MaxFixAttempts: 2`, `Authors: ["renovate[bot]"]`, `Labels: []`.
  - Committed `.agents/lotan.toml` setting any `[supervisor.renovate]` key (table, dotted key, inline table) fails load before decode naming the key and local layer.
  - Per-repo `~/.lotan/repos/<key>/config.toml` partial overrides (e.g., `enabled = false` or `auto_merge_majors = true`) preserve untouched global `~/.lotan/config.toml` fields.
  - Invalid `poll_interval_minutes`, `merge_method`, `max_fix_attempts`, empty/whitespace `authors`, or unknown keys fail load naming the offending key.
  - `go test ./internal/config/...` passes.

## T2 — `lotan config` JSON & `lotan supervisor renovate [--json]` CLI

- [ ] 2.1 Expose `supervisor.renovate` in `lotan config` JSON and implement `lotan supervisor renovate [--json]` (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T1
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
  - Add `Supervisor` (`renovate`) to `configDocument` in `config_cmd.go` with non-nil empty slices (`[]`, never `null`), and update the four `TestConfigGolden` fixtures.
  - Extend `runSupervisorSubcommand` in `supervisor_cmd.go` to dispatch `renovate` alongside `heartbeat` (and `alerts` if present), updating `supervisorUsage` and `argv.go`.
  - Implement read-only `lotan supervisor renovate [--json]` supporting global and subcommand `--json`, repo-scoped layered resolution (via `runGit` seam) and outside-git user-global fallback (`config.LoadSupervisorRenovate`), emitting `lotan.supervisor.renovate/v1` JSON or compact human text.
  - Add behavioral tests in `supervisor_cmd_test.go`.
- **Acceptance criteria:**
  - `lotan supervisor renovate --json` emits valid `lotan.supervisor.renovate/v1` in both repo scope (with per-repo override) and outside-git user scope, creates no files, sets `active` accurately, and exits `2` on invalid or committed-layer config.
  - `TestConfigGolden` and `go test ./internal/cli/...` pass.

## T3 — Hidden secondary skill `.lotan/skills/lotan-supervisor-renovate.md` & `lotan-supervisor.md` updates

- [ ] 3.1 Author `lotan-supervisor-renovate.md`, update `lotan-supervisor.md` for Renovate gate and research epic auto-close, and render adapters (`mid-engineer`)

- **Owner:** `mid-engineer`
- **Depends on:** T2
- **Files:**
  - `.lotan/skills/lotan-supervisor-renovate.md` (new)
  - `.lotan/skills/lotan-supervisor.md`
  - `.agents/skills/lotan-supervisor-renovate/SKILL.md` (rendered via `mise run go:adapters:render`)
- **Work:**
  - Author `.lotan/skills/lotan-supervisor-renovate.md` with `disable-model-invocation: true`, canonical XML sections, body ≤ 250 lines, covering: rate-limited polling via `~/.lotan/supervisor/renovate-state.json` (`0600`), fail-safe major detection, `[guardrails]` / `never_unattended` checks, Renovate rebase checkbox trigger on conflicts/behind-main, `no-spec` + `renovate-fix` bead filing and one-bead auto-drain pushing to the Renovate PR branch (including major PRs; capped at 1 active bead/PR and `max_fix_attempts`), `--match-head-commit` merging, human notification for green majors when `auto_merge_majors == false`, and conditional Renovate summary table.
  - Surgically update `.lotan/skills/lotan-supervisor.md` (keeping total body ≤ 250 lines):
    1. Gate loading `./lotan-supervisor-renovate.md` on `lotan --repo <root> supervisor renovate --json` (`active: true`).
    2. Under `Proactive epic closeout`, add single-flight background OpenSpec-archive-on-`main` PR handling for finished research epics held on `openspec/changes/<name>` without an `epic/<id>` branch, plus direct `bd close` for non-drained finished research epics once all children are closed and OpenSpec is archived (preserving `release_pr_merge` behavior).
    3. Clarify `<stop-conditions>` so "Do NOT auto-file bug beads" excludes configured Renovate CI fix beads under `./lotan-supervisor-renovate.md`.
  - Run `mise run go:adapters:render` and `mise run go:generate`.
- **Acceptance criteria:**
  - `.agents/skills/lotan-supervisor-renovate/SKILL.md` carries `disable-model-invocation: true` and points to `.lotan/skills/lotan-supervisor-renovate.md`.
  - `mise run go:adapters:check`, `mise run go:skills:lint`, and `mise run go:context:lint` exit `0` with zero errors (and 0 passive context bytes added).

## T4 — Reference docs, OpenSpec registry & full verification

- [ ] 4.1 Update reference docs, OpenSpec registry, and run full verification gate (`junior-engineer`)

- **Owner:** `junior-engineer`
- **Depends on:** T3
- **Files:**
  - `docs/scheduler-enterprise.md` (document local-only `[supervisor.renovate]` settings & defaults)
  - `.agents/docs/reference/scheduler-cli.md` (document `lotan supervisor renovate [--json]`)
  - `openspec/specs/lotan/README.md` (record `supervisor-renovate-epics` deltas under `configuration`, `cli`, `payload`)
- **Work:**
  - Update reference docs concisely with exact `[supervisor.renovate]` keys, defaults, trust boundary, and `lotan supervisor renovate` CLI usage.
  - Run the complete verification gate:
    - `mise run go:generate`
    - `mise run go:adapters:render && mise run go:adapters:check`
    - `mise run go:skills:lint`
    - `mise run go:context:lint`
    - `mise run go:lint`
    - `mise run repo:lint`
    - `mise run go:test`
- **Acceptance criteria:**
  - All listed verification commands exit `0` cleanly, with no untracked generated artifacts (`payload.tar.gz`, `*.pb.go`, `internal/hubui/dist/`).
