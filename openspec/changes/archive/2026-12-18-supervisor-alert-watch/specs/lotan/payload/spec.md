# lotan/payload Specification Delta

## ADDED Requirements

### Requirement: Bundled hidden secondary skill `lotan-supervisor-alerts`
The embedded payload SHALL carry `.lotan/skills/lotan-supervisor-alerts.md` with YAML frontmatter `disable-model-invocation: true` and its one-hop provider reference `.lotan/skills/lotan-supervisor-alerts/references/discord-mcp.md`. Adapter rendering SHALL propagate `disable-model-invocation: true` to `.agents/skills/lotan-supervisor-alerts/SKILL.md` so it adds 0 bytes to passive session context and is never auto-triggered by models.

#### Scenario: Rendered wrapper preserves hidden invocation and passes skill and context lints
- **WHEN** `adapters.Render` renders the embedded payload and `lotan skill lint` and `lotan context audit` run on the repository
- **THEN** `.agents/skills/lotan-supervisor-alerts/SKILL.md` carries `disable-model-invocation: true`, `.lotan/skills/lotan-supervisor-alerts/references/discord-mcp.md` is linked directly in one hop from `.lotan/skills/lotan-supervisor-alerts.md`, and `lotan context audit` counts 0 passive bytes for `lotan-supervisor-alerts`

### Requirement: Runtime-gated alert-watch loading and soft refresh in `lotan-supervisor`
`.lotan/skills/lotan-supervisor.md` SHALL gate loading `./lotan-supervisor-alerts.md` on `lotan supervisor alerts --json` reporting `enabled: true` and `active: true`, SHALL contain zero hardcoded MCP server names or channel patterns, and SHALL instruct a soft in-place refresh (re-reading skills and re-checking config without resetting context) on supervisor skill updates.

#### Scenario: Unconfigured repository never loads alert-watch skill
- **WHEN** a supervisor starts in a repository where `lotan supervisor alerts --json` reports `active: false`
- **THEN** `lotan-supervisor` skips alert watching and does not read `./lotan-supervisor-alerts.md`
