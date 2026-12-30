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
<<<<<<<< HEAD:openspec/changes/agy-full-orchestration/specs/lotan/payload/install-and-rendering/spec.md
|||||||| 3b22cb1b:openspec/changes/agy-full-orchestration/specs/lotan/payload/spec.md

## MODIFIED Requirements

### Requirement: Bundled qa-breaker review persona with audited shell-review isolation
Payload SHALL bundle `.lotan/personas/qa-breaker.md` (`role = "review"`) across Pi, Claude, Codex, and Agy. Pi/Claude SHALL mask edit/write/spawn while keeping shell; Agy SHALL grant `run_command` only via `review_shell` while masking canonical and legacy write/edit/spawn tools (`write_file`, `edit_file`, `write_to_file`, `replace_file_content`, `invoke_subagent`), verified by `personaaudit`. `qa-breaker` MUST receive only specs, public interfaces, and git diff, and leave a clean tree.

#### Scenario: qa-breaker renders safely across all harnesses while other reviewers stay shell-masked on Agy
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run
- **THEN** `qa-breaker` masks `edit`/`write` on Pi/Claude and receives `run_command` without `write_file`/`edit_file`/`write_to_file`/`replace_file_content`/`invoke_subagent` on Agy
- **AND** granting `run_command` to any review persona not declared in `review_shell` fails `personaaudit`
========

### Requirement: Payload runtime-bundle completeness check and `lotan verify` harness-bundle finding
`archive.HarnessBundles` SHALL declare each harness's required runtime bundle (`pi`: `index.js`; `agy`: `plugin.json`, `hooks.json`, `index.cjs`). `archive.HarnessBundle`, `payload.HarnessBundle`, `VerifyHarnessBundles`, and `payload/gen` SHALL fail closed on unknown harnesses or missing/empty required files. In repository scope, `lotan verify` SHALL check `payload.HarnessBundle` for each configured harness and emit a `harness-bundle` finding on failure.

#### Scenario: Payload archive and generator fail closed on missing or empty harness bundle files
- **WHEN** `archive.HarnessBundle`, `archive.VerifyHarnessBundles`, or `internal/payload/gen` (`generate` or `check`) inspects entries missing a required file or containing an empty required file for `pi` (`index.js`) or `agy` (`plugin.json`, `hooks.json`, `index.cjs`), or an unknown harness name
- **THEN** it returns an error naming the harness and every missing or empty file path, and `generate` writes no `payload.tar.gz` artifact

#### Scenario: `lotan verify` reports a `harness-bundle` finding for an incomplete configured harness bundle
- **WHEN** `lotan verify` runs in a repository whose config loads cleanly and configures a harness from `archive.HarnessBundles` (`pi` or `agy`)
- **THEN** `verifyHarnessBundles` validates `payload.HarnessBundle` for each configured harness and appends a `harness-bundle` finding if the embedded bundle is missing or empty

## MODIFIED Requirements

### Requirement: Bundled qa-breaker review persona with audited shell-review isolation
Payload SHALL bundle `.lotan/personas/qa-breaker.md` (`role = "review"`) across Pi, Claude, Codex, and Agy. Pi/Claude SHALL mask edit/write/spawn while keeping shell; Agy SHALL grant `run_command` only via `review_shell` while masking canonical and legacy write/edit/spawn tools (`write_file`, `edit_file`, `write_to_file`, `replace_file_content`, `invoke_subagent`), verified by `personaaudit`. `qa-breaker` MUST receive only specs, public interfaces, and git diff, and leave a clean tree.

#### Scenario: qa-breaker renders safely across all harnesses while other reviewers stay shell-masked on Agy
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run
- **THEN** `qa-breaker` masks `edit`/`write` on Pi/Claude and receives `run_command` without `write_file`/`edit_file`/`write_to_file`/`replace_file_content`/`invoke_subagent` on Agy
- **AND** granting `run_command` to any review persona not declared in `review_shell` fails `personaaudit`
>>>>>>>> origin/main:openspec/changes/archive/2026-12-30-agy-full-orchestration/specs/lotan/payload/spec.md
