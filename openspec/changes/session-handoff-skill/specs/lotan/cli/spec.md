# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: `lotan disk` and `lotan disk gc` include the `handoff_archive` category

`lotan disk [--json]` SHALL report the read-only `handoff_archive` category measuring archived session handoff `.md` files under `~/.lotan/handoffs/*/archive/`. `lotan disk gc [--apply] [--json]` SHALL plan (without `--apply`) and execute (with `--apply`, under `~/.lotan/disk-gc.lock`) TTL pruning of aged archived `.md` files per `[disk] handoff_archive_max_days` while never modifying active unarchived handoffs.

#### Scenario: `lotan disk` measures and `lotan disk gc --apply` prunes aged archived handoffs

- **WHEN** `~/.lotan/handoffs/proj/archive/old.md` exceeds `[disk] handoff_archive_max_days` and `~/.lotan/handoffs/proj/active.md` is unarchived
- **THEN** `lotan disk --json` reports `handoff_archive` bytes without deleting anything, `lotan disk gc --json` plans 1 item without deleting anything, and `lotan disk gc --apply --json` deletes `archive/old.md` while preserving `active.md`

### Requirement: User-scope `lotan install`, `update`, and `verify` publish `lotan-session-handoff` for `agy`

User-scope `lotan init --user`, `update --user`, and `verify --user` SHALL manage `~/.gemini/config/plugins/lotan/skills/lotan-session-handoff/SKILL.md` (with `` `~/.lotan/skills/lotan-session-handoff.md` `` pointer and no `disable-model-invocation: true`) and flag missing, modified, or stray files under `~/.gemini/config/plugins/lotan/skills/`. Repo-scope `init`/`update` SHALL write nothing for it.

#### Scenario: User-scope install publishes `lotan-session-handoff` in the `agy` Lotan plugin

- **WHEN** `lotan init --user --yes` (or `lotan update --user`) runs
- **THEN** `~/.gemini/config/plugins/lotan/skills/lotan-session-handoff/SKILL.md` exists carrying `GeneratedMarker`, the skill's frontmatter description, and `` `~/.lotan/skills/lotan-session-handoff.md` ``, and `lotan verify --user` exits `0`
