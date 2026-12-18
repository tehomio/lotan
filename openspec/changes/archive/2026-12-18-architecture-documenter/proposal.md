# Architecture Documenter Persona, Modular Skill Family, and Miro Sync

## Problem

Lotan repositories currently lack a dedicated, standards-backed mechanism to author, maintain, audit, and visualize high-level software architecture:

1. **Root `ARCHITECTURE.md` is currently prohibited.** `.lotan/personas/technical-writer.md` forbids root `ARCHITECTURE.md`, and `technical-writer` (efficient tier) is scoped to narrative `/docs/` consolidation rather than high-level architecture synthesis and diagramming.
2. **No structured writing or diagramming standard exists.** Without a shared standard combining concise controlled prose (software-adapted ASD-STE100 + Google Developer Documentation Style Guide) with proven architectural structure (matklad + arc42 + C4), architecture docs drift into stale prose, leak low-level implementation details, or omit error-handling strategy.
3. **No lifecycle configuration or `/build` integration exists.** Repositories have no declarative way in `.agents/lifecycle.toml` to configure an architecture document path, repo-specific architectural guidance, or an optional Miro board target (`shared-board` or `per-repo`), and `/build` neither updates `ARCHITECTURE.md` pre-PR nor syncs Miro diagrams post-merge.

## Scope

### In scope
- Create a dedicated core persona `architecture-documenter` (`capable` tier, `medium` effort) paired with a modular owned skill family: `docs-arch-create`, `docs-arch-update`, `docs-arch-audit`, and `docs-arch-miro-sync` (plus shared reference leaves).
- Lift the root `ARCHITECTURE.md` ban in `.lotan/personas/technical-writer.md` and `.agents/docs/conventions/documentation.md`, assigning `ARCHITECTURE.md` and Miro architecture diagram ownership to `architecture-documenter` while `technical-writer` retains ownership of `/docs/` narrative documentation and Tier-2 package `README.md`s.
- Extend `.lotan/schemas/lifecycle.schema.yaml`, `.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `internal/lifecycleconfig/`, and `lotan status` (`--json` and text) with an optional `[architecture]` block (`path`, `guidance`, and optional `[architecture.miro]`).
- Wire split-timing architecture documentation into both `.beads/formulas/lotan-build-direct.formula.toml` and `.beads/formulas/lotan-build.formula.toml` (and `.lotan/workflows/lotan-build.md`): pre-PR `ARCHITECTURE.md` updates gated by an architectural-scope check, and post-merge Miro sync in `deploy-close` only when `terminal_gate == merged-pr` and architectural scope / `ARCHITECTURE.md` changed.
- Bootstrap `tehomio/lotan`'s own root `ARCHITECTURE.md` and `.agents/lifecycle.toml` `[architecture]` configuration targeting the HomeLab Miro board (`https://miro.com/app/board/uXjVEDAiQ5U=/`, `mode = "shared-board"`, `section = "lotan"`).

### Out of scope
- Configuring or bootstrapping `ARCHITECTURE.md` or Miro boards inside other repositories (`tevel`, `zaphon`); they adopt via their own `.agents/lifecycle.toml` using the core capability.
- Making Miro mandatory, blocking `/build` when Miro MCP is unavailable, or embedding error-handling prose on Miro boards.
- Adding scheduler-side Miro HTTP clients or credentials in Go; Miro diagram sync runs strictly through the agent's Miro MCP tools when available.
- Writing prose-matching or static config-inventory tests prohibited by `docs/testing.md`.

## Settled decisions

1. **Persona & skill**: Create a dedicated core persona `architecture-documenter` (`capable` tier, `medium` effort) paired with a modular owned skill family (`docs-arch-create`, `docs-arch-update`, `docs-arch-audit`, and `docs-arch-miro-sync`, authored per `lotan-persona-author` and `lotan-skill-author` standards). Lift the root `ARCHITECTURE.md` ban in `.lotan/personas/technical-writer.md` and `.agents/docs/conventions/documentation.md`, assigning `ARCHITECTURE.md` ownership to `architecture-documenter` while `technical-writer` continues owning `docs/` narrative docs.
2. **Build lifecycle timing**: Split timing across `/build`:
   - **Pre-PR** (on the run branch, before review/PR): update `ARCHITECTURE.md` when architectural scope changes so documentation ships and is reviewed in the same PR.
   - **Post-merge** (in `deploy-close`, only when `terminal_gate == merged-pr` and architectural scope / `ARCHITECTURE.md` changed): sync Miro diagrams so unmerged or abandoned PRs never mutate live Miro boards.
3. **Build lanes & triggering**: Wire into both `lotan-build-direct` and `lotan-build` (full lane), gated by an architectural-scope check (fast no-op exit on trivial/non-architectural changes).
4. **Miro optionality, modes, & failure policy**: Miro is strictly optional and disabled unless configured. Support both `shared-board` (multiple repos in dedicated named frames/sections on one board, e.g., HomeLab `https://miro.com/app/board/uXjVEDAiQ5U=/`) and `per-repo` (one dedicated board per repo). Updates are autonomous when configured; if Miro MCP is unavailable or errors, warn and continue (non-blocking). Never delete unrelated frames or items; update the repo's frame in place via Canvas Composer SVG (`canvas_search` / `canvas_read_as_svg` / `canvas_create_from_svg` / `canvas_update_from_svg`).
5. **Writing & diagramming standard**: Software-adapted ASD-STE100 writing rules (active voice, <=25-word descriptive / <=20-word procedural sentences, one idea/instruction per sentence, consistent domain terminology, no fluff or vague phrasal verbs) combined with Google Developer Documentation Style Guide (sentence-case headings, direct precision) and matklad + arc42 + C4 (System Context / Container / Component) structure. High-level focus (internal details only when strictly necessary); error-handling strategy documented directly in `ARCHITECTURE.md` (not on the Miro board).
6. **Configuration surface**: Extend `.agents/lifecycle.toml` (and `.lotan/schemas/lifecycle.schema.yaml` + `internal/lifecycleconfig/` + `lotan --json status`) with an optional `[architecture]` block (`path` defaulting to `ARCHITECTURE.md`, optional `guidance`, and optional `[architecture.miro]` with `enabled`, `mode = "shared-board" | "per-repo"`, `board_url`, `section`).
7. **Initial rollout scope**: Deliver the core Lotan capability (persona, skill family, adapters, lifecycle config schema/resolver, `/build` formulas) AND bootstrap `tehomio/lotan`'s own `ARCHITECTURE.md` and `.agents/lifecycle.toml` Miro config (HomeLab board `https://miro.com/app/board/uXjVEDAiQ5U=/`, `mode = "shared-board"`, `section = "lotan"`). Other repos (`tevel`, `zaphon`) adopt via their own `.agents/lifecycle.toml` using the same capability.

## Live evidence

- Miro HomeLab board `https://miro.com/app/board/uXjVEDAiQ5U=/` queried via `miro:canvas_search` (`result_mode: "overview"`): currently empty (`total_items: 0`, `container_count: 0`).
- Miro MCP exposes `canvas_search`, `canvas_read_as_svg`, `canvas_create_from_svg`, `canvas_update_from_svg`, and `canvas_get_canvas_composer_skill` (supporting frames as board sections and `<foreignObject data-type="diagram">` Mermaid diagrams).

## Affected Specifications and Documentation

- **Specs:** `lotan/configuration` (lifecycle `[architecture]` and `[architecture.miro]` schema, defaults, layering, validation), `lotan/cli` (`lotan status` text/JSON and `lotan verify` surfacing resolved `[architecture]` policy).
- **Personas & manifests:** `.lotan/personas/architecture-documenter.md`, `.lotan/personas/technical-writer.md`, `.lotan/adapters/adapter.toml`, `.lotan/adapters/tiers.toml`, `.lotan/adapters/agy-tiers.toml`, rendered `.agents/agents/` and `.lotan/agy-agents/`.
- **Skills & references:** `.lotan/skills/docs-arch-create.md`, `.lotan/skills/docs-arch-update.md`, `.lotan/skills/docs-arch-audit.md`, `.lotan/skills/docs-arch-miro-sync.md`, `.lotan/skills/docs-arch-create/references/writing-standard.md`, `.lotan/skills/docs-arch-create/references/repo-archetypes.md`, rendered `.agents/skills/docs-arch-*/SKILL.md`.
- **Formulas & workflows:** `.beads/formulas/lotan-build-direct.formula.toml`, `.beads/formulas/lotan-build.formula.toml`, `.lotan/workflows/lotan-build.md`.
- **Docs & repository bootstrap:** `.agents/docs/conventions/documentation.md`, `openspec/specs/lotan/README.md`, `ARCHITECTURE.md`, `.agents/lifecycle.toml`.
