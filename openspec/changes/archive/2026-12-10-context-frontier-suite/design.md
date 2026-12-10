# Design: `context-*` Lifecycle Suite and `frontier-research-update`

## 1. Architecture Overview

```
internal/researchstd/                  # Single compiled research foundation registry
  sources.toml                         # //go:embed canonical [[sources]] with provenance
  load.go, types.go, check.go          # Registry loader + cross-suite integrity/staleness checks

internal/skillstd/    (migrated)  ──┐
internal/personastd/  (migrated)  ──┼── reference canonical source IDs in internal/researchstd/
internal/contextstd/  (new)       ──┘

internal/contextlint/                  # Structural & link/budget lint (reuses internal/mdstruct)
internal/contextaudit/                 # Standards checks, rubric, cross-suite budget roll-up
internal/contexttest/                  # Offline audit + evals.json validation + test_* scripts
internal/contexteval/                  # Blinded A/B evals (reuses internal/evalcore)

cmd/shachar/
  context_cmd.go, context_eval_cmd.go  # shachar context {lint,standards,audit,test,eval}
  standards_cmd.go                     # shachar standards {status,check}

.shachar/skills/
  shachar-context-{author,create,audit,test,eval}.md
  shachar-frontier-research-update.md
```

All commands in `shachar context` and `shachar standards` remain strictly offline, cwd-relative, deterministic, and telemetry-free (matching `shachar skill` and `shachar persona` in `cmd/shachar/main.go`).

## 2. Shared Research Foundations (`internal/researchstd`)

### 2.1 `sources.toml` Schema
Embedded via `//go:embed sources.toml`:

```toml
schema_version = 1
catalog_version = "2026.12"

[[sources]]
id = "anthropic:context-eng"
org = "Anthropic"
title = "Effective context engineering for AI agents"
year = 2025
ref = "https://www.anthropic.com/engineering/effective-context-engineering-for-ai-agents"
reviewed_at = "2026-12-09"
status = "active"            # "active" | "superseded"
superseded_by = ""           # optional canonical source ID when status == "superseded"
domains = ["skill", "persona", "context"]
key_findings = [
  "Treat context as a finite attention budget; maximize signal-to-token ratio.",
  "Prefer progressive disclosure over eager injection of reference material.",
]
```

### 2.2 Domain Standards Integration & Import Seam
- `internal/skillstd/standards.toml`, `internal/personastd/standards.toml`, and `internal/contextstd/standards.toml` drop their duplicated `[[sources]]` blocks and instead resolve every `rule.sources` ID through `researchstd.Load()`.
- The public JSON output of `shachar {skill,persona,context} standards --json` remains backwards-compatible: each loader hydrates `Standards.Sources` with the subset of `researchstd.Source` entries cited by that domain's rules (plus any overlay-added sources).
- Existing duplicate IDs are normalized (e.g., `openai:skill-evals` and `openai:evals` unify to `openai:evals`).
- To avoid any Go import cycle (since `skillstd`, `personastd`, and `contextstd` import `internal/researchstd`), `researchstd.Check(cat *Catalog, suites []DomainSuite, now time.Time)` accepts value-type `DomainSuite` structs (domain name, schema/standards versions, and rule source citations). `cmd/shachar/standards_cmd.go` loads all three embedded manifests and passes them into `researchstd.Check`.

### 2.3 Initial Research Seed for `contextstd`
In addition to the existing frontier-lab sources from `skillstd`/`personastd` (Anthropic, Google DeepMind, OpenAI, Manus, Moonshot/Kimi, SkillsBench, DeepSeek, Qwen, MAST), `sources.toml` seeds context-file-specific frontier sources:
- `anthropic:claude-md` — Anthropic Claude Code memory & `CLAUDE.md` guidance (concise always-loaded instructions, pointer-over-dump, hierarchical loading).
- `openai:agents-md` — OpenAI Codex / `AGENTS.md` open standard (repo entrypoint scope, nested overrides, command & constraint focus).
- `ethz:agents-md-eval` — ETH Zurich (Gloaguen et al., 2026) empirical evaluation of `AGENTS.md` files (showing bloated/redundant context files add inference cost and can degrade task success vs targeted constraints).
- `chroma:context-rot` — Chroma (2025) *Context Rot* (attention degradation as input context length grows, even well below nominal window limits).
- `liu:lost-in-the-middle` — Liu et al. (2024) *Lost in the Middle* (primacy/recency bias; critical invariants belong at top/bottom, not buried mid-document).

## 3. `shachar context` Package & Rule Design

### 3.1 Target Discovery & Modes
`shachar context {lint,audit,test} <path>` accepts either:
- **A repository root** (directory): discovers root `AGENTS.md`, nested `**/AGENTS.md` (excluding `.git`, `node_modules`, `.worktrees`, `vendor`, build outputs), harness entrypoints (`CLAUDE.md`, `GEMINI.md`, `.cursorrules`), `.agents/docs/**`, `.agents/instruction-budget.toml`, and `.agents/context-standards.toml`. Automatically detects **Shachar-owned** mode (presence of `.shachar/` or `.agents/docs/`) vs **standalone** mode (arbitrary repo with `AGENTS.md` / `CLAUDE.md`).
- **A single context file** (e.g., `AGENTS.md` or `.agents/docs/gotchas/foo.md`): lints/audits that file in isolation (skipping repo-wide roll-ups).

### 3.2 `internal/contextstd/standards.toml` Limits & Rules
Key defaults (tightenable via `.agents/context-standards.toml`, never relaxable for `locked = true`):
- `[limits]`:
  - `max_entrypoint_lines = 150` (warning above `target_entrypoint_lines_max = 80`, error above `150` — locked)
  - `max_entrypoint_bytes = 8192`
  - `max_agent_doc_lines = 250` (for `.agents/docs/**/*.md`)
  - `max_always_loaded_bytes = 24576` (aggregate session-start tax: root `AGENTS.md` + advertised skill frontmatter descriptions + advertised persona frontmatter descriptions)
  - `max_reference_hops = 1` (entrypoint → doc; no multi-hop indirection chains inside `.agents/docs/`)
  - `max_file_bytes = 1048576`
- **Machine rules (`mode = "machine"`, lowercase kebab-case IDs matching `^[a-z0-9][a-z0-9:._-]*$` used by `skillstd`/`personastd`):**
  - `entrypoint-size` (locked error): Always-loaded entrypoint exceeds `max_entrypoint_lines` or `max_entrypoint_bytes`.
  - `entrypoint-target-size` (warning): Entrypoint exceeds `target_entrypoint_lines_max` or `.agents/docs/` file exceeds `max_agent_doc_lines`.
  - `instruction-budget` (locked error): Any file listed in `.agents/instruction-budget.toml` `[files]` exceeds its byte cap.
  - `always-loaded-budget` (warning): Aggregate always-loaded session-start context (root `AGENTS.md` + passively advertised skills + passively advertised personas) exceeds `max_always_loaded_bytes`. Reports exact per-surface byte breakdown (`entrypoints`, `skills`, `personas`, `total`) in both text and JSON output.
  - `links-valid` (locked error): Broken relative Markdown link from `AGENTS.md` or `.agents/docs/**` to any target (including pointers into `docs/` and `openspec/`).
  - `harness-divergence` (warning): Duplicate diverging harness entrypoints (e.g., both `AGENTS.md` and `CLAUDE.md` exist with substantial divergent content instead of a thin pointer/symlink).
  - `path-leak` (locked error): Machine-local absolute path leak (`/home/...`, `/Users/...`, `C:\...`) in committed context files (reuses `internal/mdstruct`).
  - `docs-index-health` (warning): `.agents/docs/README.md` or `docs/README.md` (when present) fails to index sibling docs or links to missing files.
  - `doc-duplication` (warning): High Jaccard similarity between `AGENTS.md` paragraphs and linked `docs/` or `.agents/docs/` files (detecting inlined raw-doc dumps instead of progressive-disclosure pointers).
- **Rubric rules (`mode = "rubric"`):**
  - Signal-to-token density (every line earns its token cost; no generic LLM platitudes or restating obvious repo tree).
  - Progressive disclosure discipline (invariants + commands + pointers in `AGENTS.md`; deep explanations in `.agents/docs/` or `docs/`).
  - Placement correctness (always-loaded invariant vs on-demand skill vs persona boundary vs durable agent doc vs human doc).
  - Primacy/recency ordering (critical constraints and prohibitions at top/bottom, not buried).
  - KV-cache prefix stability (no volatile timestamps, counters, or dynamically churned status tables in always-loaded files).
  - Verifiable, concrete instructions (exact commands, paths, and exit criteria rather than vague aspirations).

### 3.3 `shachar context` CLI & Exit Codes
Mirrors `shachar skill` and `shachar persona` (`cmd/shachar/context_cmd.go`, `context_eval_cmd.go`):
- `shachar context lint <path> [--json]` → `shachar.context.lint/v1`
- `shachar context standards [--standards <file>] [--json]` → `shachar.context.standards/v1`
- `shachar context audit <path> [--standards <file>] [--rubric] [--json]` → `shachar.context.audit/v1` (includes `budget_rollup` object)
- `shachar context test <path> [--standards <file>] [--run-scripts] [--timeout <dur>] [--json]` → `shachar.context.test/v1`
- `shachar context eval {prepare,run --approve-model-run,score,calibrate}` → `shachar.context.eval.*/v1` (reuses `internal/evalcore` for blinded A/B ablations: e.g., baseline repo without edit vs with `AGENTS.md`/`.agents/docs/` edit to prove positive lift over context cost).
- Exit codes: `0` (clean / warnings only), `1` (error finding / failed test), `2` (usage error / invalid overlay / refusal).

## 4. `shachar standards` CLI & `shachar-frontier-research-update`

### 4.1 `shachar standards` CLI (`cmd/shachar/standards_cmd.go`)
- `shachar standards status [--stale-days N] [--json]` (`shachar.standards.status/v1`):
  - Lists every source in `internal/researchstd/sources.toml` with `reviewed_at`, `status`, `domains`, count of citing rules per domain (`skill`, `persona`, `context`), and staleness flag (default threshold: `180` days).
- `shachar standards check [--json]` (`shachar.standards.check/v1`):
  - Exits `0` if valid, `1` on integrity failure:
    1. Every `rule.sources` ID across `skillstd`, `personastd`, and `contextstd` resolves to a known `researchstd` source ID.
    2. No active rule cites a `superseded` source without migration.
    3. Every `active` source in `sources.toml` is cited by at least one rule in its declared `domains` (no silent orphans).
    4. All three domain manifests share a valid `schema_version` and non-empty `standards_version`.
  - Wired as `mise run go:standards:check` and added to `.github/workflows/ci.yml`.

### 4.2 `shachar-frontier-research-update` Skill
- Path: `.shachar/skills/shachar-frontier-research-update.md`
- Frontmatter: `disable-model-invocation: true`, concise third-person description with explicit exclusions (`Not for auditing a single skill, persona, or context file`).
- Registered in `adapters.UserScopeSkills` (16 total user-scope skills).
- Workflow phases:
  1. **Baseline:** Run `shachar standards status --json` and `shachar standards check --json` to inventory current sources, staleness, and rule mappings.
  2. **Gather & Triage:** Search frontier lab publications (Anthropic, OpenAI, Google DeepMind, Manus, Moonshot, DeepSeek, Qwen, peer-reviewed agent benchmarks) for empirical findings on context engineering, skills, personas, multi-agent coordination, and agent evals. Filter out hype/anecdotes; require primary-source evidence.
  3. **Diff & Impact Analysis:** Map each accepted finding to:
     - `internal/researchstd/sources.toml` (add new source, update `reviewed_at`, or mark older source `superseded` with `superseded_by`).
     - Affected domain manifests (`internal/{skill,persona,context}std/standards.toml`) and affected prose (keeping prose decoupled from `--rubric` lists).
     - Impact preview: run `shachar {skill,persona,context} audit` against the repo to list every newly triggered finding before promoting severity.
  4. **Two-Stage Promotion Policy:**
     - New findings default to `mode = "rubric"` or `mode = "machine"` with `severity = "warning"`, `locked = false`.
     - Promoting a rule to `severity = "error"` or `locked = true` requires explicit operator sign-off AND a clean corpus pass (`mise run go:skills:lint`, `mise run go:personas:lint`, `mise run go:context:lint`, `mise run go:standards:check`).
  5. **Verify & Hand Off:** Bump `catalog_version` / `standards_version`, run `mise run go:test`, `go:standards:check`, `go:skills:lint`, `go:personas:lint`, `go:context:lint`, and summarize the exact rule/source delta for review.

## 5. Adapter Rendering, Harness Discovery, Payload & CI Integration

- `internal/adapters/skill.go`: Add `ContextAuthoringSkill = "shachar-context-author"` and append `shachar-context-{author,create,audit,test,eval}` plus `shachar-frontier-research-update` to `UserScopeSkills` (16 skills total).
- `.shachar/harness/lotan/src/skill-discovery.ts` (+ `.shachar/harness/lotan/test/skill-discovery.test.ts`): Add `CONTEXT_AUTHORING_SKILL = "shachar-context-author"`, append all 6 new skills to `LIFECYCLE_SKILLS`, and add `CONTEXT_AUTHORING_SKILL` to `REPO_MARKERS` so Lotan discovers and offers the user-scope wrappers outside repository installs.
- `internal/payload/archive/archive.go`: `.shachar/skills` is already a payload root; no new root required.
- `.config/mise/conf.d/go.toml`: Add `go:context:lint` (`shachar context audit` + `shachar context test`) and `go:standards:check` (`shachar standards check`).
- `.github/workflows/ci.yml`: Run `mise run go:context:lint` and `mise run go:standards:check` alongside `go:skills:lint` and `go:personas:lint`.
- `AGENTS.md` and `docs/`: Document the new `go:context:lint` and `go:standards:check` commands and update `openspec/specs/shachar/README.md`.

## 6. Failure Modes & Mitigations

| Failure Mode | Mitigation |
|---|---|
| `shachar context audit` fails on non-Shachar repos lacking `.agents/docs/` | Standalone mode gracefully audits whatever entrypoints (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`) exist; Shachar-specific `.agents/docs/` checks activate only when `.agents/docs/` is present. |
| Cross-suite budget roll-up double-counts hidden skills (`disable-model-invocation: true`) | Roll-up parser reads `skillmeta` frontmatter and counts only passively advertised skills and personas (matching actual session-start prompt injection). |
| Overlay relaxes a `locked = true` invariant | `contextstd.Load` enforces the same lock invariant as `skillstd` / `personastd`, returning exit code `2` on attempted relaxation. |
| Frontier research update silently breaks downstream consumer repos | Two-stage promotion defaults new rules to `rubric`/`warning`; `shachar standards check` prevents broken/orphaned citations before merge. |
| Symlink loops or huge ignored directories during repo discovery | Discovery skips `.git`, `node_modules`, `.worktrees`, `vendor`, refuses symlink escapes outside repo root, and caps per-file reads at `max_file_bytes`. |

## 7. Testing Strategy (per `docs/testing.md`)

All tests verify observable behavior through public package APIs and CLI invocations — **zero tests asserting prose wording, markdown headings, or static TOML inventories**:
- `internal/researchstd`: Verify `Check()` catches unknown source IDs, citations to `superseded` sources, orphaned active sources, and stale-day threshold calculation on synthetic fixtures; verify embedded catalog passes `Check()`.
- `internal/contextstd`: Verify overlay tightening, lock-violation refusal (error returned), `.agents/instruction-budget.toml` parsing, and source hydration from `researchstd`.
- `internal/contextlint` & `internal/contextaudit`: Table-driven temp-dir fixtures covering standalone vs Shachar-owned repos, entrypoint line/byte caps, broken relative links into `docs/`/`openspec/`, machine-local path leaks, diverging `AGENTS.md` + `CLAUDE.md`, cross-suite always-loaded budget roll-up (verifying hidden skills are excluded), and Jaccard duplication warnings.
- `internal/contexttest` & `internal/contexteval`: Verify offline `evals.json` validation, scrubbed-env `test_*` execution with timeout, and `evalcore` prepare/score wiring (no live LLM calls in unit tests).
- `cmd/shachar`: CLI contract tests for `shachar context {lint,standards,audit,test,eval}` and `shachar standards {status,check}` verifying JSON schema tags (`shachar.context.*/v1`, `shachar.standards.*/v1`) and exit codes (`0`, `1`, `2`).
- Native validators in CI: `mise run go:standards:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, `mise run go:context:lint`, `mise run go:adapters:check`, `mise run go:test`.
