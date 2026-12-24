# Proposal: User scope is the default install (`user-scope-default-install`)

## Problem

Every repository except `tehomio/lotan` should run Lotan from the user's home, with nothing committed. Today it doesn't, and the half-way state breaks workers:

1. **Consumer worktrees cannot find the core.** `tevel` and `zaphon` gitignore `/.lotan/` and the core formulas but commit the rendered wrappers (`.agents/skills/*/SKILL.md`, `.agents/agents/*.md`). Those wrappers and about 120 references in core sources point at repo-relative `.lotan/...` paths (93 of them in formulas, 63 of those `python3 .lotan/scripts/report_position.py`). A linked worker worktree has no `.lotan/`, so the first read fails.
2. **Committed wrappers shadow the working user agents.** Project `.agents/agents/*.md` win over the inlined user personas in `$PI_CODING_AGENT_DIR/agents/lotan/`, so the inlined copies never get used.
3. **The user scope is incomplete.** It publishes only the 16 `adapters.UserScopeSkills` wrappers to Pi (`internal/adapters/skill.go`, `.lotan/harness/lotan/src/skill-discovery.ts`). `--user` installs the core into `~/.lotan/` (home root), while stealth and `[repo] mode = "auto"` read `~/.lotan/user-assets/`. That gives two user core roots, and neither one is the default.
4. **Per-repository user settings are not portable.** Home files are keyed by `sha256(git common dir)` (`internal/config/layout.go`), so nothing can be backed up. `deploy_adapter` is pinned to the committed `.agents/overlay/deploy` (`internal/lifecycleconfig/validate.go:96`, `resolve.go:163`). The tracker identity must be committed in `.agents/lotan.toml`. `[ux]` in `.agents/lotan.toml` is silently ignored.
5. **Stale defaults.** The built-in `[prompts] supervisor` names `.lotan/skills/lotan-epic-drain.md`, which does not exist, and the worker list leaves out the research workflow (`internal/config/types.go:1071`).

## Live evidence

From discovery on tree `40f70af1` (Pi session logs, 2026-12-19..22):

| Repository | First read of `lotan-build.md` failed (worktree Build sessions) | Persona pointer first read failed |
| --- | --- | --- |
| tevel | 87 / 107 | 348 / 790 |
| zaphon | 74 / 75 | 564 / 918 |
| lotan (repo scope) | 0 / 192 | — |

Other facts: `bd` already resolves formulas from `~/.beads/formulas`. The sandbox masks `~/.lotan` except the read-only `AssetsRoot`/`RenderedRoot` binds (`internal/sandbox/sandbox.go:539`). `release_watch.go` already skips the repo scope of this repository through `install.IsPayloadSource`. The `--user` flag is registered on `init`, `update`, `verify`, `activate` and `tiers resolve` (`internal/cli/install_scope.go`). `.beads/metadata.json` is untracked in `tehomio/lotan` but tracked in `tevel` and `zaphon`.

## Scope

### In scope

- **One install scope per invocation, detected:** the source repository (marker file plus a `tehomio/lotan` Git remote) keeps repo scope. Every other repository, and every invocation outside a repository, uses user scope. `--user` and `--stealth` exit 2.
- **One user core root:** `~/.lotan/user-assets/` for the core, `~/.beads/formulas/` for formulas, `~/.lotan/user-assets/rendered/` for the user-wide render, and `~/.lotan/repos/<hash>/rendered/` for each repository's render. Every repo-relative `.lotan/<file>` reference in installed core text is rewritten to an absolute path at install time.
- **User-level layers keyed by `owner/repo`:** `~/.lotan/overlay/` and `~/.lotan/overlay/repos/<key>/` hold the config, lifecycle, tier, blast-radius and overlay files, plus the deploy adapter. A one-time copy-forward migration moves existing user files there.
- **Committed files stay optional:** `.agents/{lotan,lifecycle,tiers}.toml` stay allowlisted overrides. A committed `.agents/overlay/` is never read, and `verify` reports it along with other leftover generated assets.
- **Tracker identity:** shape, host and port come from user layers (built-in default `local`). The database comes from bd's `.beads/metadata.json`.
- **Delivery to harnesses:** the full skill suite reaches Pi, overlay personas reach pi-subagents, and Claude, Codex and agy panes get the rendered roots.
- Fixed prompt defaults, and prompt fingerprints that read the user-level core.
- Removal of the code this makes dead: stealth install, `[repo] mode`, the asset-update PR publisher, and the private Pi wrappers.

### Out of scope

- Moving lotan-server infrastructure out of `tevel`. A built-in overlay sync feature. Lotan on the work machine. Changes to pi-subagents or bd.
- Editing `.lotan/workflows/` or formula sources. The paths are rewritten at install time instead.
- The consumer repository rollouts. They are listed under "External rollout" in `tasks.md` and run as beads in those repositories' trackers.

## Settled decisions

1. User scope is the only Lotan install scope for every repository except `tehomio/lotan`. That repository keeps repo scope so assets are tested before release; it is detected, never an option or flag.
2. `--user` and `--stealth` are removed. Passing either exits 2 with a message naming plain `lotan init`. No deprecation release.
3. Stealth merges into the default: `[repo] mode` and the stealth layout go away. Plain init uses the repository's `.beads/` when it has one, otherwise keeps the tracker under `~/.lotan`.
4. Lotan ships sane defaults. A repository MAY commit settings that override them (`.agents/lotan.toml`, `.agents/lifecycle.toml`, `.agents/tiers.toml`); none is required.
5. Overlays (personas, skills, workflows, deploy adapter) are user level only. A committed `.agents/overlay/` is never read; `verify` reports it.
6. Per-repo user files are keyed by owner/repo at `~/.lotan/overlay/repos/<owner>/<repo>/` (config.toml, lifecycle.toml, overlay.toml, personas/, deploy/ ...); `~/.lotan/overlay/` applies to every repo. Repos without a remote fall back to the path-hash key. Runtime state stays under `~/.lotan/repos/<hash>/`.
7. The expected tracker database comes from bd's tracked `.beads/metadata.json`; shape, host and port come from user-level config, overridable per repo at user level. Server mode, host and port are never written to metadata.json.
8. tevel and zaphon: delete `.agents/lotan.toml`, all generated assets, `.pi/settings.json` Lotan bindings, overlays, ignore rules, Lotan workflow text in AGENTS.md, scheduler mise tasks and docs about using Lotan. Keep lotan-server infra, its runbooks and tests, and zaphon's `lotan.supervisor.alerts.feed/v1` API.
9. Each keeps a small committed `.agents/lifecycle.toml` with only code-coupled settings: zaphon `[ux]` (moved from lotan.toml, where it is silently ignored today), tevel `[architecture]` guidance and Miro settings. tevel's deploy adapter, infra-devops-engineer persona and blast-radius patterns move to user level.
10. Rollout per repo is two PRs, tracked as beads in that repo's tracker: (a) removal, (b) review of AGENTS.md, .agents/docs and remaining setup (tevel: openspec-* and beads skills), keeping repo-specific rules rewritten without Lotan. zaphon goes first.
11. `~/.lotan/overlay` is backed up in the private dotfiles repo, whose init copies files into place, only under `--personal`. `--personal` replaces `--personal-pi` (old flag errors) and covers personal Pi setup plus Lotan config; the `personal` dotfile group stays separate. Work-machine Lotan config, when wanted, comes from the private work checkout.
12. Lotan's stale prompt defaults are fixed (`lotan-epic-drain.md` does not exist; the research workflow is missing).

Out of scope: moving lotan-server infra out of tevel; a built-in overlay sync feature; Lotan on the work machine; pi-subagents or bd changes.

## Design notes the requester must confirm

- **One-time seed from committed files (approved by the requester, 2026-12-22).** The first new-binary run in a consumer repository can copy settings into user level, once, so running loops are not disrupted. In tehomio/lotan only the `[tracker]` values are copied. It copies the committed `.agents/overlay/`, `deploy_adapter` and `.agents/blast-radius.toml` into `~/.lotan/overlay/repos/<key>/`, and the committed `[tracker]` shape, host and port into `~/.lotan/repos/<hash>/config.toml`. It copies only when no user-level file sets them. After that, committed copies are never read. This is a narrow, one-shot exception to decisions 5 and 7. Without it, a loop that auto-updates before dotfiles runs would halt claims (`shape-mismatch`) and silently skip tevel deploys until then. The alternative is an attended pause, then upgrade, then dotfiles.
- **tevel's gates are deleted, not moved.** tevel's `[quality_gates]`, `[terminal_gate]` and `[handoff]` equal Lotan's core defaults (`.lotan/adapters/lifecycle.toml`), so its PR (a) deletes them. Only `deploy_adapter` moves to `~/.lotan/overlay/repos/tehomio/tevel/lifecycle.toml`, and only `[architecture]` stays committed.
- **Pi overlay personas run under a namespaced name.** A plain-name runtime agent would throw on every subagent call while a consumer still commits an agent of the same name. The extension therefore registers overlay personas as `lotan-ovl-<name>` and rewrites calls to `<name>` to that name in the persona's repository. The user-level overlay copy wins over a leftover committed agent (design.md decision 6).

## Affected Public Surfaces

- `lotan/cli`: `init`, `update`, `verify`, `activate` and `tiers resolve` resolve their scope instead of taking `--user`/`--stealth` (exit 2). `init` onboards a consumer repository with zero checkout writes. `update` and the release watch no longer publish asset PRs. `verify` reports leftover committed assets and misplaced settings. `config --paths` reports the asset roots. The tracker commit follows the user-level identity and the metadata database.
- `lotan/configuration`: the layer list and its precedence, `~/.lotan/overlay/` keyed by `owner/repo`, user-level tracker identity, retirement of `[repo]` and the committed tracker identity keys, local-only `deploy_adapter`, misplaced-table warnings, and prompt defaults.
- `lotan/payload`: the user core, formula and rendered roots, absolute core references in installed text, two user-level overlay layers, per-repository agy overlay agents under namespaced names, and no private Pi wrappers.
- `lotan/harness`: the Lotan Pi extension offers the full rendered suite outside the source repository (scope from `config --paths`) and registers overlay personas as namespaced `lotan-ovl-<name>` runtime agents from the rendered root.
- `lotan/tiers`: tier and agy-tier layer paths under `~/.lotan/overlay/`. Nothing skips the checkout.
- `lotan/worker`: consumer panes get the user-level asset environment, rendered skills and sandbox read-only binds, and prompt fingerprints read the user-level core.
