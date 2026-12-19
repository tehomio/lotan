# lotan/worker Specification Delta

## ADDED Requirements

### Requirement: Auto-fingerprinting of all supervisor plugin skills and overlays
`prompts.Resolve` / `prompts.ResolveAt` SHALL compute `Prompts.SupervisorSkill` over all regular `.lotan/skills/lotan-supervisor*.md` files, immediate `.lotan/skills/lotan-supervisor*/references/*.md` leaves (from the resolved core root), matching 3-layer overlay files (plus contributing `overlay.toml`, skipping `.agents/overlay/` in stealth), and enabled custom plugin skill files in `cfg.Supervisor.Plugins`, staying independent of `Prompts.Supervisor`.

#### Scenario: Editing any built-in plugin skill or its reference moves `SupervisorSkill` without moving `Supervisor`
- **WHEN** `.lotan/skills/lotan-supervisor-closeout.md`, `.lotan/skills/lotan-supervisor-renovate.md`, or a `.md` file under `.lotan/skills/lotan-supervisor-alerts/references/` changes while `.lotan/skills/lotan-scheduler.md` is unchanged
- **THEN** `Prompts.SupervisorSkill` changes and `Prompts.Supervisor` is unchanged

#### Scenario: Enabled custom plugin skill files are auto-fingerprinted; disabled ones are ignored
- **WHEN** `[supervisor.plugins.custom]` has `enabled = true` and `skill = "/path/to/custom.md"` and `/path/to/custom.md` is edited
- **THEN** `Prompts.SupervisorSkill` changes; when `enabled = false`, editing `/path/to/custom.md` leaves `Prompts.SupervisorSkill` unchanged

### Requirement: Generalized soft-refresh pane brief wording
`supervisor.Notice(digest)` SHALL emit a single fixed-text soft-refresh notice carrying only the 12-char lowercase hex digest prefix and directing supervisors to re-read `.lotan/skills/lotan-supervisor.md` and re-run `lotan supervisor plugins --json` without resetting context.

#### Scenario: Soft-refresh notice directs supervisors to `lotan supervisor plugins --json`
- **WHEN** `supervisor.Notice(digest)` formats a soft-refresh notice for a valid hex digest
- **THEN** the returned single-line notice carries the 12-char lowercase hex prefix, references `.lotan/skills/lotan-supervisor.md` and `lotan supervisor plugins --json`, and includes no untrusted text
