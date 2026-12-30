## ADDED Requirements

### Requirement: User-scope Gemini plugin publishes all core skills and workflows
`adapters.RenderUserGeminiSkills` SHALL render every non-excluded `.lotan/skills/*.md` and `.lotan/workflows/*.md` file to `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md` with `GeneratedMarker`, forwarded YAML frontmatter (`description`, `disable-model-invocation: true`), `UserScopeSkills` lint-first preambles, and an absolute `<coreRoot>/.lotan/{skills,workflows}/<name>.md` pointer. User-scope `verify` and `retireObsolete` SHALL clean stale marker-bearing wrappers.

#### Scenario: Interactive `agy` session in a consumer repository discovers core skills and workflows
- **WHEN** user-scope `lotan init --yes` or `lotan update --assets-only` runs
- **THEN** `~/.gemini/config/plugins/lotan/skills/lotan-build/SKILL.md` points to `<coreRoot>/.lotan/workflows/lotan-build.md`, `~/.gemini/config/plugins/lotan/skills/lotan-research/SKILL.md` points to `<coreRoot>/.lotan/skills/lotan-research.md`, hidden skills retain `disable-model-invocation: true`, and `lotan verify` exits `0`

#### Scenario: Stale marker-bearing Gemini skill wrapper is retired on reconcile
- **WHEN** a previously generated marker-bearing `~/.gemini/config/plugins/lotan/skills/retired-skill/SKILL.md` is no longer in the payload and user-scope `lotan update --assets-only` runs
- **THEN** `retireObsolete` removes `retired-skill/SKILL.md`, records it in `Retired`, and `lotan verify` exits `0`

### Requirement: Canonical Agy persona tool names, read-only enforcement, MCP grants, and Step protocol
`addAgy` SHALL emit canonical `agy` CLI tool names (`read_file`, `write_file`, `edit_file`, `run_command`, `call_mcp_tool`, `list_resources`, `read_resource`, `invoke_subagent`) and honor `adapter.toml` `excludeTools` and `mcp:` declarations, reserving `invoke_subagent` for orchestrator/research seats. `agy-persona.md.tmpl` SHALL include `## Context brief`, `## Tool binding`, and `## Step protocol`. `personaaudit` SHALL reject canonical and legacy mutating tools on review personas.

#### Scenario: Read-only author and MCP personas receive exact Agy tool boundaries
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run on the core roster
- **THEN** `agy-architecture-diagrammer.md` carries `read_file`, `run_command`, `call_mcp_tool`, `list_resources`, and `read_resource` with neither `write_file` nor `edit_file`, `agy-architect.md` and `agy-principal-architect.md` omit `edit_file`, and every canonical persona adapter includes `## Tool binding` and `## Step protocol`

#### Scenario: Legacy or canonical mutating tool on a review persona fails persona audit
- **WHEN** a review persona's Agy adapter grants `write_file`, `edit_file`, `write_to_file`, `replace_file_content`, `invoke_subagent`, or (outside `review_shell`) `run_command`
- **THEN** `personaaudit.Audit` reports a `review-agy-mutating-tool` error finding

## MODIFIED Requirements

### Requirement: Bundled qa-breaker review persona with audited shell-review isolation
Payload SHALL bundle `.lotan/personas/qa-breaker.md` (`role = "review"`) across Pi, Claude, Codex, and Agy. Pi/Claude SHALL mask edit/write/spawn while keeping shell; Agy SHALL grant `run_command` only via `review_shell` while masking canonical and legacy write/edit/spawn tools (`write_file`, `edit_file`, `write_to_file`, `replace_file_content`, `invoke_subagent`), verified by `personaaudit`. `qa-breaker` MUST receive only specs, public interfaces, and git diff, and leave a clean tree.

#### Scenario: qa-breaker renders safely across all harnesses while other reviewers stay shell-masked on Agy
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run
- **THEN** `qa-breaker` masks `edit`/`write` on Pi/Claude and receives `run_command` without `write_file`/`edit_file`/`write_to_file`/`replace_file_content`/`invoke_subagent` on Agy
- **AND** granting `run_command` to any review persona not declared in `review_shell` fails `personaaudit`
