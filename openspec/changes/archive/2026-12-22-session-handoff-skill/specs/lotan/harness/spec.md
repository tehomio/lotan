# lotan/harness Specification Delta

## ADDED Requirements

### Requirement: Lotan offers user-only `lotan-session-handoff` both outside and inside repository installs

`skill-discovery.ts` SHALL include `lotan-session-handoff` in `LIFECYCLE_SKILLS` and `USER_ONLY_SKILLS`, offering its valid `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` wrapper passively both outside **and** inside Lotan repository installs. It SHALL suppress the offer only when `<ancestor>/.agents/skills/lotan-session-handoff/SKILL.md` or `~/.agents/skills/lotan-session-handoff/SKILL.md` already exists.

#### Scenario: Non-repository Pi session discovers `lotan-session-handoff` alongside lifecycle wrappers

- **WHEN** a Pi session starts outside a Lotan repository install with a valid user-scope install
- **THEN** `resources_discover` includes `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` passively alongside `lotan-skill-author`, `lotan-persona-author`, and `lotan-context-author`

#### Scenario: Repository Pi session still discovers user-only `lotan-session-handoff` without duplicating repo skills

- **WHEN** a Pi session starts inside a Lotan repository carrying `.lotan/adapters/adapter.toml` and no `.agents/skills/lotan-session-handoff/SKILL.md`
- **THEN** `resources_discover` suppresses the 16 repo-installed lifecycle wrappers and offers only `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md`

#### Scenario: Explicit repo or user `.agents/skills/` copy shadows `lotan-session-handoff`

- **WHEN** either `<repo>/.agents/skills/lotan-session-handoff/SKILL.md` or `~/.agents/skills/lotan-session-handoff/SKILL.md` exists
- **THEN** `skill-discovery.ts` suppresses `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` so Pi sees no duplicate skill
