# Proposal: Supervisor Renovate Watch & Research Epic Auto-Close (`supervisor-renovate-epics`)

## Problem

An active `lotan-supervisor` session already unblocks stalled runs, closes `epic/<id>` integration PRs, and manages deploys, but it has two operational gaps:

1. **No opt-in Renovate dependency PR automation:** Repositories using Renovate (`renovate.json`, `automerge: false`) accumulate routine dependency PRs that need manual monitoring to merge when CI is green, request rebases when behind `main` or conflicting, and file/drain fix beads when a dependency update breaks CI. Hardcoding Renovate behavior into every supervisor session would bloat passive context and activate unwanted PR automation in repositories where operators do not want it.
2. **Research-created epics stall on OpenSpec holds or stay open when non-drained:** While `lotan-supervisor.md` already auto-merges `epic/<id>` integration PRs (archiving OpenSpec on the branch) without asking when `release_pr_merge == "auto"`, a research epic whose children merge directly to `main` (no `epic/<id>` branch) gets held open by the scheduler on the active `openspec/changes/<name>` hold with no supervisor handler to archive it. Likewise, finished non-drained research epics with all children closed and OpenSpec archived remain open until a human closes them manually.

## Scope

### In scope

- **Local-only `[supervisor.renovate]` configuration (`internal/config`):** Strictly local-only `[supervisor.renovate]` table (excluded from `committableKeys`, refused before decode in committed `.agents/lotan.toml`), loadable from `~/.lotan/config.toml` (global defaults) and overridden per-repo in `~/.lotan/repos/<key>/config.toml`, default `enabled = false`, exposed in `lotan config` JSON, and readable standalone outside a repo via `config.LoadSupervisorRenovate(home)`.
- **Read-only CLI (`internal/cli`):** `lotan supervisor renovate [--json]` (`schema: "lotan.supervisor.renovate/v1"`) resolving effective user-global or repo-layered Renovate settings (`enabled`, `active`, `state_file`, `poll_interval_minutes`, `auto_merge_majors`, `merge_method`, `max_fix_attempts`, `authors`, `labels`).
- **Hidden secondary Renovate skill (`.lotan/skills/lotan-supervisor-renovate.md`):** Core skill with `disable-model-invocation: true` (0 bytes passive session context, rendered to `.agents/skills/lotan-supervisor-renovate/SKILL.md`), loaded by `lotan-supervisor.md` ONLY when `lotan supervisor renovate --json` reports `active: true`. Handles rate-limited polling (state at `~/.lotan/supervisor/renovate-state.json`, `0600`), fail-safe major detection, Renovate rebase checkbox triggers on conflicts/behind-main, `no-spec` fix-bead creation + auto-drain pushing to the Renovate PR branch (capped at 1 active bead/PR and `max_fix_attempts`), `[guardrails]` / `never_unattended` enforcement, and `--match-head-commit` merging.
- **Research epic auto-close without confirmation (`.lotan/skills/lotan-supervisor.md`):** Add two targeted closeout paths without changing `release_pr_merge` behavior:
  1. When a finished research epic is held on `openspec/changes/<name>` with no `epic/<id>` branch, spawn a single-flight background `release-mechanic` subagent to open, drive green, and merge an OpenSpec archive PR on `main` (respecting `terminal_gate`) so the scheduler releases the hold and closes the epic.
  2. When a finished research epic is not in an active drain, once all children are closed and any `openspec_change` is archived on `origin/main`, close the epic directly (`bd close`) without asking the human.
- **Standalone/additive design:** Zero hard dependency on `supervisor-alert-watch` (`lotan-d0b6`) or `research-auto-drain-epic` (`lotan-25eq`); can be drained in either order.

### Non-goals

- Modifying repository `renovate.json` schedules, grouping rules, or Renovate's native `automerge` settings.
- Overriding `release_pr_merge = "human"` confirmation prompts on Release Please PRs.
- Shipping a Go polling daemon inside `lotan loop` for Renovate PRs (PR inspection, rebase triggers, bead filing, and merging are performed by the supervisor agent and its background subagents).
- Supporting non-GitHub forges out of the box (though `authors` is configurable).

## Settled decisions

1. **Settings structure & scoping:** Local-only `[supervisor.renovate]` table in `~/.lotan/config.toml` (global default) + `~/.lotan/repos/<key>/config.toml` (per-repo override), default `enabled = false`, refused in committed `.agents/lotan.toml` (matching `[supervisor.alerts]`).
2. **Auto-merge policy:** Auto-merge non-major green Renovate PRs by default; gate major bumps behind `auto_merge_majors` (default `false` — notify/ask human). Always respect repo `[guardrails]` / `never_unattended`. Fail-safe major detection (title/body/labels; ambiguous treated as major).
3. **Conflicts & failing CI handling:** On merge conflicts / behind-main, trigger Renovate's rebase checkbox first. On failing CI checks (including major PRs when `auto_merge_majors = false`), file a `no-spec` bead in that repo and auto-drain it (`lotan drain add`), pushing fix commits directly to the Renovate PR branch; capped at 1 active bead per PR and `max_fix_attempts = 2` before escalating. Once green, auto-merge non-major PRs or notify human for major PRs.
4. **Operational defaults:** `poll_interval_minutes = 15`, `merge_method = "squash"` (with `--match-head-commit`), `max_fix_attempts = 2`, `authors = ["renovate[bot]"]`.
5. **Research epic auto-close:** Auto-archive OpenSpec via PR on `main` when a finished research epic is held on `openspec/changes/<name>` (no `epic/<id>` branch) so the scheduler closes it, AND directly close non-drained finished research epics automatically once all children are closed and OpenSpec is archived. Keep `release_pr_merge` respected.
6. **Epic ordering:** Keep this epic standalone/additive so it can be drained in either order relative to `supervisor-alert-watch` (`lotan-d0b6`) and `research-auto-drain-epic` (`lotan-25eq`).
