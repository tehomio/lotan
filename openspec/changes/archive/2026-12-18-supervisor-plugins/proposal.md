# Proposal: Unified Supervisor Plugin System (`supervisor-plugins`)

## Problem

`.lotan/skills/lotan-supervisor.md` has grown to 264 lines (exceeding the 250-line `target_body_lines_max` budget in `internal/skillstd/standards.toml`) because five optional, environment-specific operational workflows are hardcoded directly in the always-loaded core supervisor skill:

1. **Epic closeout** (rebasing `epic/<id>` PRs, archiving OpenSpec, driving CI green, merging Release Please PRs, closing research epics).
2. **Proactive subagent deploys** (`lotan-deploy` preparation, approval prompting, detached worktree execution).
3. **Self-release patch cutting** (tagging `cmd/lotan` releases, waiting on `release.yml`, installing and verifying conductor re-execs).
4. **Vault session renewal** (`vault token renew` / `vault login` loop).
5. **Shared-host `/tmp` hygiene** (pruning temp/pytest directories on tmpfs pressure).

Meanwhile, two opt-in supervisor capabilities (`alerts` and `renovate`) already exist as separate hidden secondary skills (`lotan-supervisor-alerts.md`, `lotan-supervisor-renovate.md`) with separate config loaders, separate CLI subcommands, hardcoded fingerprinting (which only watches `lotan-supervisor-alerts.md` and misses `lotan-supervisor-renovate.md`), and an `alerts`-specific soft-refresh notice in `internal/supervisor/brief.go`. Operators also have no supported way to register their own local-only custom supervisor plugins without editing core skills.

## Scope

### In scope

- **Unified plugin registry & local-only configuration (`internal/config`):**
  - Extract all 5 workflows (`closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`) into separate local-only `[supervisor.<name>]` tables, all defaulting to `enabled = false`.
  - Fold existing `[supervisor.alerts]` and `[supervisor.renovate]` into the same unified `Supervisor` struct, `BuiltinSupervisorPlugins()` descriptor registry, and `LoadSupervisor(home)` standalone user-global loader (7 built-in plugins total).
  - Add local-only `[supervisor.plugins.<name>]` for custom user/repo plugins (`enabled`, `skill`, optional `when`, `notes`, and freeform `config` table).
  - Enforce the committed-layer trust boundary (all `[supervisor.*]` keys excluded from `committableKeys`, refused before decode in committed `.agents/lotan.toml` with exit `2`).
  - Expose all 7 built-in plugin tables and `plugins` in `lotan config` JSON.
- **Unified & per-plugin read-only CLI (`internal/cli`):**
  - Add `lotan supervisor plugins [--json]` (`schema: "lotan.supervisor.plugins/v1"`) listing all 7 built-in plugins and any configured custom plugins with effective `enabled`, `active`, `skill`, `state_file`, and `config`.
  - Provide dedicated top-level read-only `lotan supervisor <verb> [--json]` subcommands for every built-in plugin: `alerts`, `renovate`, `closeout`, `deploy`, `self-release`, `vault`, `host-hygiene` (preserving `lotan.supervisor.alerts/v1` and `lotan.supervisor.renovate/v1` verbatim).
- **Generalized skill fingerprinting & soft refresh (`internal/prompts`, `internal/supervisor`):**
  - Auto-fingerprint all `.lotan/skills/lotan-supervisor*.md`, `.lotan/skills/lotan-supervisor*/references/*.md`, their 3-layer overlays (skipping `.agents/overlay` in stealth mode), and enabled custom plugin skill files under `Prompts.SupervisorSkill`.
  - Generalize `supervisor.Notice()` in `internal/supervisor/brief.go` from `lotan supervisor alerts --json` to `lotan supervisor plugins --json`.
- **Slimmed core skill & 5 new hidden built-in plugin skills (`.lotan/skills/`):**
  - Author 5 new hidden core skills (`lotan-supervisor-closeout.md`, `lotan-supervisor-deploy.md`, `lotan-supervisor-self-release.md`, `lotan-supervisor-vault.md`, `lotan-supervisor-host-hygiene.md`), each with `disable-model-invocation: true` (0 passive context bytes).
  - Slim `.lotan/skills/lotan-supervisor.md` to core floor-manager responsibilities + a single unified plugin gate (`lotan supervisor plugins --json`) and soft-refresh loop.
  - Align `lotan-supervisor-alerts.md` and `lotan-supervisor-renovate.md` with the unified plugin gate.
  - Render generated harness wrappers via `mise run go:adapters:render`.

### Non-goals

- Shipping Go polling daemons or background executors inside `lotan loop` for plugin workflows (plugins remain agent-executed skills gated by read-only CLI inspection).
- Allowing committed repository configs (`.agents/lotan.toml`) to enable or configure any built-in or custom supervisor plugin.
- Changing the `lotan supervisor heartbeat` wire protocol or Hub SSE schema.
- Requiring operators to migrate existing `[supervisor.alerts]` or `[supervisor.renovate]` TOML blocks (existing local configs remain 100% compatible).

## Settled decisions

1. **Extracted built-in plugins + unified folding:** Extract all 5 candidates (`closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`) as separate built-in plugins (`vault` and `host_hygiene` are independent, not combined), AND fold the existing `alerts` and `renovate` plugins (their internal workflows, skills, config, and CLI handlers) into the same unified plugin system (7 built-in plugins total).
2. **Uniform opt-in & trust posture:** All built-in plugins (`[supervisor.<name>]`) and custom plugins (`[supervisor.plugins.<name>]`) are local-only (`~/.lotan/config.toml` → `~/.lotan/repos/<key>/config.toml`, refused before decode in committed `.agents/lotan.toml` with exit `2`) and default to `enabled = false`. Every built-in plugin skill sets `disable-model-invocation: true` in frontmatter.
3. **Self-release placement:** `self_release` ships as a built-in opt-in plugin (`[supervisor.self_release]`, default `enabled = false`), not a repo-only overlay.
4. **CLI shape:** Add unified `lotan supervisor plugins [--json]` (`lotan.supervisor.plugins/v1`) AND dedicated top-level `lotan supervisor <name> [--json]` subcommands for every built-in plugin (`alerts`, `renovate`, `closeout`, `deploy`, `self-release`, `vault`, `host-hygiene`).
5. **Custom plugin contract:** Local-only `[supervisor.plugins.<name>]` supports `enabled` (bool, default false), `skill` (path to markdown skill file), optional `when`, `notes`, and freeform `config` table; refused in committed config; surfaced in `lotan supervisor plugins --json` and auto-fingerprinted when present.
6. **Fingerprinting & soft refresh:** Auto-fingerprint all `.lotan/skills/lotan-supervisor*.md`, `.lotan/skills/lotan-supervisor*/references/*.md`, their 3-layer overlays, and enabled custom plugin skill files; generalize `internal/supervisor/brief.go` (`Notice()`) from `alerts`-specific to `lotan supervisor plugins --json`.

## Impact

- **Affected OpenSpec domains:** `lotan/configuration`, `lotan/cli`, `lotan/worker`, `lotan/payload`.
- **Behavioral change for existing operators:** The 5 extracted workflows (`closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`) are now opt-in (`enabled = false` by default). Operators who want them active add `[supervisor.<name>] enabled = true` in `~/.lotan/config.toml` (global) or `~/.lotan/repos/<key>/config.toml` (per-repo). Existing `[supervisor.alerts]` and `[supervisor.renovate]` configs work unchanged.
- **Context & skill hygiene:** `.lotan/skills/lotan-supervisor.md` drops well under the 250-line target budget, and all 7 built-in plugin skills carry `disable-model-invocation: true`, adding 0 bytes to passive session context.
