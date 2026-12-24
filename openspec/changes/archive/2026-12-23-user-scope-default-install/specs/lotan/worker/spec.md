# lotan/worker Specification Delta

## ADDED Requirements

### Requirement: Consumer worker panes run on the user-level asset roots

A consumer pane SHALL get `LOTAN_ASSETS_ROOT`, `LOTAN_RENDERED_ROOT`, `LOTAN_TRACKER_DIR` and `LOTAN_OPENSPEC_ROOT`, and `BEADS_DIR` only for a tracker under `~/.lotan`. No pane SHALL get `LOTAN_STEALTH`. Harness flags SHALL be passed only for rendered directories that exist. A sandbox SHALL re-expose the existing user roots read-only, while tokens and other repositories' layers stay masked. A source pane keeps the checkout roots.

#### Scenario: A consumer pane finds its build workflow from a worktree

- **WHEN** a Build pane spawns in a linked worktree of an onboarded consumer repository
- **THEN** its environment carries `LOTAN_ASSETS_ROOT` and `LOTAN_RENDERED_ROOT`, its Pi argv carries `--skill <rendered>/.agents/skills/lotan-build`, and the workflow path that skill names exists

#### Scenario: Committed wrappers are not duplicated

- **WHEN** the worktree still commits `.agents/skills/lotan-build/SKILL.md`
- **THEN** the Pi argv carries a `--skill` for every other rendered skill but none for `lotan-build`

#### Scenario: Claude and Codex panes get the rendered adapters

- **WHEN** a consumer pane runs the `claude` or `codex` harness and the rendered root holds `.claude/` or `.codex/`
- **THEN** the argv carries `--add-dir <rendered>/.claude`, or the environment carries `CODEX_HOME=<rendered>/.codex`

#### Scenario: Missing rendered directories add no flag

- **WHEN** a consumer repository was never onboarded and a Pi pane spawns
- **THEN** its argv carries no `--skill`, and the sandbox adds no bind for the missing roots

#### Scenario: The sandbox exposes the user roots read-only

- **WHEN** a consumer pane runs under `bwrap` and writes to `$LOTAN_ASSETS_ROOT/.lotan/skills/x.md`
- **THEN** the write fails, reading `$LOTAN_RENDERED_ROOT` and `~/.lotan/overlay/repos/<key>/deploy/` succeeds, and neither `~/.lotan/server.token` nor another repository's `~/.lotan/overlay/repos/<other>/` is readable

### Requirement: Prompt fingerprints watch the resolved core, including Research

The built-in `[prompts]` defaults SHALL name only existing core files, including the Research skill and formula. `prompts.Resolve` SHALL read `.lotan/` patterns under the core root (the source checkout, else `~/.lotan/user-assets`) and `.beads/formulas/` patterns under the formulas directory (the checkout, else `~/.beads/formulas`). It SHALL follow absolute core references, so updating the user core moves the fingerprints.

#### Scenario: The defaults name existing files

- **WHEN** no layer sets `[prompts]`
- **THEN** `supervisor` is `.lotan/skills/lotan-scheduler.md` and `.lotan/skills/lotan-drain.md`, and `worker` is `.lotan/workflows/lotan-build.md`, `.lotan/skills/lotan-research.md`, and the `lotan-build`, `lotan-build-direct` and `lotan-research` formulas

#### Scenario: Updating the installed research skill moves the worker fingerprint

- **WHEN** `~/.lotan/user-assets/.lotan/skills/lotan-research.md` changes in a consumer repository
- **THEN** the next spawn's `prompt_fingerprint` differs from the previous one
