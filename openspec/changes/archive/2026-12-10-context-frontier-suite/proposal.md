# Proposal: `context-*` Lifecycle Suite and `frontier-research-update`

## Problem

Shachar currently enforces frontier-lab standards for skills (`shachar-skill-*` + `shachar skill`) and personas (`shachar-persona-*` + `shachar persona`), but two structural gaps remain:

1. **No lifecycle suite for repository context artifacts:** Always-loaded entrypoints (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`), curated agent documentation (`.agents/docs/**`), instruction budgets (`.agents/instruction-budget.toml`), progressive-disclosure pointers into raw documentation (`docs/`, `openspec/`), and the aggregate session-start context tax across `AGENTS.md` + advertised skills + personas have no machine linter, standards manifest, auditor, offline test runner, or blinded A/B eval suite.
2. **Duplicated, static research foundations with no refresh path:** `internal/skillstd/standards.toml` and `internal/personastd/standards.toml` duplicate ~10 identical `[[sources]]` entries (already drifting on IDs such as `openai:skill-evals` vs `openai:evals`), carry no review-freshness or finding provenance metadata, and lack a repeatable workflow to ingest new frontier-lab research and propagate rule/limit/rubric updates safely across `skill-*`, `persona-*`, and `context-*` without breaking CI or downstream repos.

## Scope

### In scope
- **Shared compiled research registry (`internal/researchstd/`):** Single canonical `sources.toml` embedded into the `shachar` binary with `id`, `org`, `title`, `year`, `ref`, `reviewed_at`, `status` (`active` | `superseded`), `superseded_by`, `domains`, and `key_findings`. Migrate `internal/skillstd/standards.toml` and `internal/personastd/standards.toml` to reference canonical IDs from `researchstd`, and seed `internal/contextstd/standards.toml` from the same registry.
- **Full `context-*` lifecycle suite (parity with `skill-*` and `persona-*`):**
  - 5 neutral skills under `.shachar/skills/`: `shachar-context-author.md` (passively advertised router), `shachar-context-create.md`, `shachar-context-audit.md`, `shachar-context-test.md`, `shachar-context-eval.md` (hidden siblings with `disable-model-invocation: true`).
  - Go packages `internal/context{std,lint,audit,test,eval}` reusing `internal/mdstruct` and `internal/evalcore`.
  - CLI subcommand family `shachar context {lint,standards,audit,test,eval {prepare,run,score,calibrate}}` with `shachar.context.*/v1` JSON schemas and exit codes `0`/`1`/`2`.
  - Standalone-repo and Shachar-repo modes; honors `.agents/instruction-budget.toml` and `.agents/context-standards.toml` overlay; computes read-only cross-suite always-loaded context budget roll-up; validates progressive-disclosure pointers into `docs/` and `openspec/`.
  - `mise run go:context:lint` and CI integration in `.github/workflows/ci.yml`.
- **`frontier-research-update` skill + offline CLI integrity checker:**
  - `.shachar/skills/shachar-frontier-research-update.md` (`disable-model-invocation: true`, included in `UserScopeSkills`) defining the end-to-end research refresh workflow: gather/triage frontier findings → diff against `researchstd` and `{skill,persona,context}std` → impact-analyze against repo corpus → apply edits using two-stage promotion (`rubric`/`warning` first; `error`/`machine` only with operator sign-off) → verify across all three suites.
  - CLI subcommand family `shachar standards {status,check}` (`shachar.standards.*/v1`) for offline cross-suite citation integrity, orphan detection, staleness reporting, and rule-to-source matrix inspection.
  - `mise run go:standards:check` wired into CI.
- **Adapter rendering, payload, and user-scope wrappers:** Register all 6 new skills in `adapters.UserScopeSkills` (16 total user-scope skills), re-render `.agents/skills/` adapters, and update `openspec/specs/shachar/README.md` and relevant docs.

### Out of scope
- Runtime supervisor pane compaction / reset mechanics (already owned by `docs/scheduler-context-maintenance-{1,2}.md`).
- Enforcing `AGENTS.md`-style line caps on human reference documentation under `docs/` or specifications under `openspec/`.
- Automatic unattended web-scraping cron jobs or mutating standards at runtime outside the compiled binary.
- Rewriting `skill-*` or `persona-*` rules beyond migrating their `[[sources]]` references to `internal/researchstd/` and decoupling prose rubric lists where they duplicate `--rubric`.

## Settled decisions

1. **Artifact boundary of `context-*`:** Repo context layer + cross-suite always-loaded budget roll-up: directly governs `AGENTS.md` (root and nested), harness entrypoints (`CLAUDE.md`/`GEMINI.md`), `.agents/docs/**`, and instruction budgets, plus computes total session-start tax across `AGENTS.md` + advertised skills + personas without duplicating skill/persona rules.
2. **Suite parity:** Full parity with `skill-*` and `persona-*`: 5 skills (`author`/`create`/`audit`/`test`/`eval`) + `shachar context {lint,standards,audit,test,eval}` + `internal/context*` packages + CI gate (`go:context:lint`) + `UserScopeSkills` registration.
3. **Shared research foundations:** Single shared compiled research registry (`sources.toml` embedded in Go under `internal/researchstd/`) referenced by `skillstd`, `personastd`, and `contextstd` — eliminates 3-way citation duplication and adds `reviewed_at`/`status`/`key_findings` metadata.
4. **`frontier-research-update` shape and rollout posture:** Skill (`shachar-frontier-research-update`) + offline CLI integrity/staleness checker (`shachar standards status|check`), defaulting new research rules to `rubric` or `warning` first before promoting to `error` with explicit operator sign-off and corpus clean-pass.
5. **Invocation and scope of `shachar-frontier-research-update`:** `disable-model-invocation: true` (explicit invocation only, zero passive context tax) + installed in `UserScopeSkills` so it works across repositories.
6. **Handling of raw documentation (`docs/` and `openspec/`):** Direct audit of `AGENTS.md`, harness entrypoints, and `.agents/docs/**`, plus progressive-disclosure checks on pointers into `docs/` and `openspec/` (link liveness, no raw-doc duplication inlined into always-loaded files, index health) without enforcing `AGENTS.md` size caps on human `docs/`.
7. **Instruction budgets and overlays:** Honor `.agents/instruction-budget.toml` when present (same as `personaaudit`) AND support `.agents/context-standards.toml` overlay for context limits, rules, and warning suppressions.
8. **Publish / beads handoff:** Another pane is initializing the `lotan` beads database; complete design, review, and approval, then pause before bead creation until beads are ready.
