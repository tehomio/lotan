# Tasks: `context-*` Lifecycle Suite and `frontier-research-update`

> Engineer owners follow `.shachar/adapters/lifecycle.toml` (`package_owners` default tiering: lowest capable tier per task complexity).

## Phase 1: Shared Research Foundations & `shachar standards` CLI

- [ ] **T1. Create `internal/researchstd` compiled registry and integrity checker**
  - **Owner:** `senior-engineer`
  - **Depends on:** none
  - **Files:** `internal/researchstd/sources.toml`, `internal/researchstd/types.go`, `internal/researchstd/load.go`, `internal/researchstd/check.go`, `internal/researchstd/check_test.go`
  - **Acceptance:** `sources.toml` consolidates all existing `skillstd` + `personastd` sources (normalizing duplicate IDs such as `openai:evals`) and seeds the context-file frontier sources (`anthropic:claude-md`, `openai:agents-md`, `ethz:agents-md-eval`, `chroma:context-rot`, `liu:lost-in-the-middle`) with `reviewed_at`, `status`, `domains`, and `key_findings`. `Check` validates citation resolution, superseded-source usage, orphan detection, and staleness.

- [ ] **T2. Migrate `internal/skillstd` and `internal/personastd` to reference `internal/researchstd`**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1
  - **Files:** `internal/skillstd/standards.toml`, `internal/skillstd/load.go`, `internal/personastd/standards.toml`, `internal/personastd/load.go`, `internal/skillstd/*_test.go`, `internal/personastd/*_test.go`
  - **Acceptance:** Duplicated `[[sources]]` blocks removed from `skillstd` and `personastd`; loaders hydrate `Standards.Sources` from `researchstd` so `shachar {skill,persona} standards --json` output remains backwards-compatible; `mise run go:skills:lint` and `mise run go:personas:lint` pass.

## Phase 2: `internal/context*` Packages & `shachar context` CLI

- [ ] **T3. Implement `internal/contextstd` manifest, overlay loader, and instruction-budget parser**
  - **Owner:** `senior-engineer`
  - **Depends on:** T1
  - **Files:** `internal/contextstd/standards.toml`, `internal/contextstd/types.go`, `internal/contextstd/load.go`, `internal/contextstd/evals.go`, `internal/contextstd/load_test.go`
  - **Acceptance:** Embedded `standards.toml` defines context limits, machine rules (`CTX-*`), and rubric rules citing `researchstd` IDs; `.agents/context-standards.toml` overlay tightening and `locked = true` refusal work identically to `skillstd`/`personastd`; `.agents/instruction-budget.toml` parsing supported.

- [ ] **T4. Implement `internal/contextlint` and `internal/contextaudit` (including cross-suite budget roll-up & progressive-disclosure checks)**
  - **Owner:** `senior-engineer`
  - **Depends on:** T3
  - **Files:** `internal/contextlint/*.go`, `internal/contextaudit/*.go`
  - **Acceptance:** Discovers root/nested `AGENTS.md`, harness entrypoints (`CLAUDE.md`, `GEMINI.md`, `.cursorrules`), and `.agents/docs/**` in both standalone and Shachar-owned modes; enforces size/budget/link/path-leak/index/harness-divergence/Jaccard-duplication checks; computes read-only session-start `budget_rollup` across entrypoints + passively advertised skills + passively advertised personas (excluding `disable-model-invocation: true`). Behavior-driven tests pass.

- [ ] **T5. Implement `internal/contexttest` and `internal/contexteval`**
  - **Owner:** `mid-engineer`
  - **Depends on:** T4
  - **Files:** `internal/contexttest/*.go`, `internal/contexteval/*.go`
  - **Acceptance:** `contexttest` runs audit + validates `evals/evals.json` + runs `test_*` scripts under scrubbed env and timeout; `contexteval` wires blinded A/B context ablations onto `internal/evalcore` (`prepare`, `run`, `score`, `calibrate`). Unit tests verify contracts without live model calls.

- [ ] **T6. Wire `shachar context` and `shachar standards` CLI subcommands**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T5
  - **Files:** `cmd/shachar/dispatch.go`, `cmd/shachar/main.go`, `cmd/shachar/context_cmd.go`, `cmd/shachar/context_eval_cmd.go`, `cmd/shachar/standards_cmd.go`, `cmd/shachar/context_cmd_test.go`, `cmd/shachar/standards_cmd_test.go`
  - **Acceptance:** `shachar context {lint,standards,audit,test,eval}` and `shachar standards {status,check}` registered offline/cwd-relative with `shachar.context.*/v1` and `shachar.standards.*/v1` JSON schemas and exit codes `0`/`1`/`2`.

## Phase 3: Neutral Skills, Adapter Rendering, Mise & CI

- [ ] **T7. Author the 5 `shachar-context-*` skills and `shachar-frontier-research-update`**
  - **Owner:** `senior-engineer`
  - **Depends on:** T6
  - **Files:** `.shachar/skills/shachar-context-author.md`, `.shachar/skills/shachar-context-create.md`, `.shachar/skills/shachar-context-audit.md`, `.shachar/skills/shachar-context-test.md`, `.shachar/skills/shachar-context-eval.md`, `.shachar/skills/shachar-frontier-research-update.md`
  - **Acceptance:** `shachar-context-author` passively advertised with placement gate and relative links to 4 hidden siblings; `shachar-frontier-research-update` sets `disable-model-invocation: true` and encodes the baseline → gather/triage → diff/impact → two-stage promotion → verify workflow; all 6 skills pass `shachar skill audit` and `shachar skill test`.

- [ ] **T8. Register all 6 new skills in `adapters.UserScopeSkills`, render adapters, and wire mise/CI gates**
  - **Owner:** `mid-engineer`
  - **Depends on:** T7
  - **Files:** `internal/adapters/skill.go`, `internal/adapters/*_test.go`, `.agents/skills/shachar-context-*/SKILL.md`, `.agents/skills/shachar-frontier-research-update/SKILL.md`, `.config/mise/conf.d/go.toml`, `.github/workflows/ci.yml`
  - **Acceptance:** `UserScopeSkills` contains all 16 skills; `mise run go:adapters:render` and `go:adapters:check` pass; `mise run go:context:lint` and `mise run go:standards:check` pass on `lotan` and run in `.github/workflows/ci.yml`; `mise run go:generate && mise run go:test` passes.

## Phase 4: Documentation & OpenSpec Registry

- [ ] **T9. Update repository docs and `openspec/specs/shachar/README.md`**
  - **Owner:** `technical-writer`
  - **Depends on:** T8
  - **Files:** `AGENTS.md`, `openspec/specs/shachar/README.md`, `docs/scheduler-payload.md`
  - **Acceptance:** `AGENTS.md` documents `mise run go:context:lint` and `mise run go:standards:check` while staying cleanly within `shachar context audit` limits; `openspec/specs/shachar/README.md` records the `context-frontier-suite` delta on `cli`, `payload`, and `harness`; `docs/scheduler-payload.md` reflects the 16 user-scope lifecycle skills.
