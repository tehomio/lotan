# lotan/payload Specification Delta

## ADDED Requirements

### Requirement: Five extracted hidden built-in supervisor plugin skills
The embedded payload SHALL carry five additional hidden skills (`lotan-supervisor-closeout.md`, `lotan-supervisor-deploy.md`, `lotan-supervisor-self-release.md`, `lotan-supervisor-vault.md`, `lotan-supervisor-host-hygiene.md`) under `.lotan/skills/`, each with `disable-model-invocation: true`, canonical XML sections, and body ≤ 250 lines. Adapter rendering SHALL propagate `disable-model-invocation: true` so all seven built-in plugin skills add 0 passive context bytes.

#### Scenario: All seven built-in plugin skills render hidden and pass skill and context lints
- **WHEN** `mise run go:adapters:render`, `mise run go:skills:lint`, and `mise run go:context:lint` run on the repository
- **THEN** all seven `.agents/skills/lotan-supervisor-*/SKILL.md` wrappers carry `disable-model-invocation: true`, contribute 0 passive context bytes, and pass skill and context lints with zero errors

### Requirement: Unified plugin gate and slimmed `lotan-supervisor` core skill
`.lotan/skills/lotan-supervisor.md` SHALL stay within the 250-line target body budget by keeping only core floor-manager responsibilities and gating all built-in and custom plugins behind `lotan supervisor plugins --json`. It SHALL load a plugin's skill only when `active: true`, skip every inactive plugin, and soft-refresh in place without resetting context on supervisor skill updates.

#### Scenario: Unconfigured repository loads zero supervisor plugin skills
- **WHEN** a supervisor starts in a repository where `lotan supervisor plugins --json` reports `active: false` for every plugin
- **THEN** `lotan-supervisor` runs only its core unblock, watching, heartbeat, and status loop and loads none of the built-in or custom plugin skills
