# Agent Tooling

Reference for `shachar`'s harness-neutral personas, skills, workflows, formulas,
and generated adapters.

## Supported Layout

- `AGENTS.md` — standalone repository entrypoint.
- `.shachar/personas/*.md` — canonical neutral core persona definitions.
- `.shachar/skills/*.md`, `.shachar/workflows/*.md` — canonical single-agent and
  multi-agent runbooks.
- `.shachar/adapters/{adapter.toml,tiers.toml}` — adapter manifest and shipped
  4-tier capability ladder.
- `.beads/formulas/{shachar-,mol-shachar-}*.formula.toml` — core workflow DAG
  formulas.
- `.agents/agents/*.md`, `.agents/skills/shachar-*/SKILL.md`,
  `.shachar/agy-agents/*.md` — generated harness adapters kept in sync via
  `mise run go:adapters:render` and verified by `mise run go:adapters:check`.

## 15-Persona SDLC Roster

The core neutral suite ships 14 personas under `.shachar/personas/` across four
capability tiers (`frontier`, `capable`, `balanced`, `efficient`) defined in
`.shachar/adapters/tiers.toml`. Consumer repositories may add domain-specific
overlay personas under `.agents/overlay/personas/` (for example, an
infrastructure seat) and override tier bindings in `.agents/tiers.toml`.
