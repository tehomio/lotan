# lotan/payload Specification Delta

## ADDED Requirements

### Requirement: User-only `lotan-session-handoff` skill in payload and user scope

The embedded payload SHALL bundle `.lotan/skills/lotan-session-handoff.md` and `references/template.md` as a `UserOnlySkills` entry. Repository scope (`adapters.Render`, `RenderRepo`, `RenderStealth`, `ExpectedEntries(ScopeRepo)`) SHALL install and render nothing for `UserOnlySkills`; user scope SHALL install the neutral files under `~/.lotan/skills/` plus Pi (`UserScopeSkills`, no lint-first preamble) and Gemini plugin wrappers.

#### Scenario: User-scope install writes source, Pi wrapper, and Gemini wrapper for `lotan-session-handoff`

- **WHEN** `lotan init --user --yes` runs
- **THEN** `~/.lotan/skills/lotan-session-handoff.md`, `~/.lotan/skills/lotan-session-handoff/references/template.md`, `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` (carrying `GeneratedMarker`, a relative link to `../../../skills/lotan-session-handoff.md`, and no `lotan skill lint` preamble), and `~/.gemini/config/plugins/lotan/skills/lotan-session-handoff/SKILL.md` (carrying `GeneratedMarker` and `` `~/.lotan/skills/lotan-session-handoff.md` ``) are written, and `lotan verify --user` exits `0`

#### Scenario: Repository-scope and stealth installs carry zero `lotan-session-handoff` files

- **WHEN** `lotan init --yes` or `lotan init --stealth --yes` runs at repository scope
- **THEN** neither `.lotan/skills/lotan-session-handoff*` nor `.agents/skills/lotan-session-handoff/SKILL.md` (nor `.claude/skills/` / `.codex/skills/` copies) is written, `lotan context audit` counts `0` passive bytes for it, and `lotan verify` exits `0`

#### Scenario: Payload source repository passes `verify`, `skill lint`, and `skill audit` without a repo wrapper

- **WHEN** `lotan verify`, `lotan skill lint .`, `lotan skill audit .`, and `lotan skill test --require-evals .` run in the `tehomio/lotan` source checkout containing `.lotan/skills/lotan-session-handoff.md` and no `.agents/skills/lotan-session-handoff/SKILL.md`
- **THEN** `verify` does not flag the user-only source as unexpected, `skill lint` and `skill audit` validate the canonical source frontmatter and check sibling vocabulary collisions without reporting `wrapper-missing`, and all four commands exit `0`

### Requirement: Best-effort bead-close handoff cleanup in `bead_tracker.py`

On `close --bead <id>`, `.lotan/scripts/bead_tracker.py` SHALL run a best-effort, non-fatal stdlib-only sweep deleting regular `.md` files directly inside `~/.lotan/handoffs/<project>/` and `~/.lotan/handoffs/<project>/archive/` whose YAML frontmatter `bead:` scalar equals `<id>`. It SHALL refuse symlinks and path traversal outside `~/.lotan/handoffs/` and never alter `close`'s exit status.

#### Scenario: Closing a bead deletes matching active and archived handoffs only

- **WHEN** `~/.lotan/handoffs/proj/20261222-100000-work.md` (active) and `~/.lotan/handoffs/proj/archive/20261221-090000-work.md` (archived) declare `bead: lotan-h1` in YAML frontmatter, while sibling files declare `bead: lotan-h10` or carry no frontmatter, and `bead_tracker.py close --bead lotan-h1` succeeds
- **THEN** both `lotan-h1` handoff files are deleted, the `lotan-h10` and frontmatter-less files remain untouched, and `close` exits `0`

#### Scenario: Symlinked handoff files and directories are refused without failing close

- **WHEN** `~/.lotan/handoffs/proj/link.md` is a symbolic link to an external `.md` file carrying `bead: lotan-h1` and `bead_tracker.py close --bead lotan-h1` runs
- **THEN** the external target file is untouched and `close` still exits `0`
