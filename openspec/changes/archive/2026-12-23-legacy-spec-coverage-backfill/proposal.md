# Proposal: Legacy Spec Coverage Backfill & Strict Full-Repo Traceability (`coverage_mode = "all"`)

## Problem

`lotan-64ns` (`epic-acceptance-and-scope-integrity`) introduces cross-language bidirectional spec-to-test traceability (`internal/spectrace` + `lotan spec check` + `[spec_tests]`) and enables it on `tehomio/lotan` with `coverage_mode = "diff"`, `require_every_spec = true`, and `test_globs = ["internal/itest/**/*_test.go"]`. While that fails closed on every new or modified `### Requirement:` going forward and eliminates 0%-covered capability specs, it intentionally leaves **~485–500 legacy individual `### Requirement:` headings** across 15 in-repo `openspec/specs/lotan/*/spec.md` capability files unbound to any test or waiver (from 586 at HEAD → 603 after `lotan-3f9v` + `lotan-64ns`).

As a result:
1. `tehomio/lotan` cannot yet flip `[spec_tests] coverage_mode` from `"diff"` to `"all"` to guarantee 100% continuous bidirectional traceability across the entire specification corpus.
2. Existing behavioral tests across the repository (**894** Go unit test files, **38** TypeScript harness `node:test` suites, **9** React Hub UI Vitest suites, and **4** Playwright + axe-core E2E specs) already verify most legacy requirements at the lowest-cost boundary mandated by `docs/testing.md`, yet lack `@spec-ref:` annotations—so `lotan spec check` cannot detect spec drift or accidental regression on those requirements.
3. Eight confirmed-dead legacy requirements (`lotan web` HTTP server, `[web]` config table, `lotan mirror-settings`) and deleted paths in `openspec/specs/lotan/README.md` (`tests/python/agents/lotan_stock_smoke/`, `internal/web/`, `internal/cli/web_cmd.go`) still sit in canonical specs after their code was removed, distorting corpus coverage.

## Scope

### In scope

- **Multi-boundary `[spec_tests]` expansion (Wave 0 → Wave 2):** First expand `.agents/lifecycle.toml` `[spec_tests] test_globs` in a minimal Wave-0 prerequisite package (keeping `coverage_mode = "diff"` and `run_command = "mise run go:test:it"`) so every Wave-1 PR immediately validates `@spec-ref:` annotations across all CI-gated behavioral suites (`internal/**/*_test.go`, `.lotan/harness/lotan/test/*.test.ts`, `internal/hubui/web/test/*.test.ts`, `internal/hubui/web/test/*.test.tsx`, `internal/hubui/web/e2e/*.spec.ts`) in PR CI; then flip `coverage_mode = "all"` in the final Wave-2 convergence package.
- **Truthful capability-by-capability legacy backfill (Wave 1):** Audit all 15 in-repo `openspec/specs/lotan/*/spec.md` files across 7 file-disjoint parallel capability-cluster packages (including a dedicated `ux-designer` package for `internal/hubui/web/`), linking each live requirement via `// @spec-ref:` (or existing `itest.Register` `SpecRefs`) to the lowest-cost behavioral test that genuinely verifies it, and writing new unit/TS behavioral tests for genuine uncovered gaps (e.g. `bead_tracker.py` `hc` terminal labelling).
- **Stale requirement reconciliation (Wave 2):** Formally remove 8 confirmed-dead legacy requirements (`lotan web` subcommand, `[web]` config table, standalone `lotan web` HTTP server rules, and `lotan mirror-settings`) via OpenSpec `REMOVED` deltas across `cli`, `configuration`, `web`, and `worker`, remove deleted paths (`tests/python/agents/lotan_stock_smoke/`, `internal/web/`, `internal/cli/web_cmd.go`) from `openspec/specs/lotan/README.md`, and link `lotan focus` to its existing CLI tests.
- **Strict five-category waiver allowlist:** Codify in `openspec/specs/lotan/testing/spec.md` and `docs/testing.md` that `.agents/spec-waivers.toml` entries are restricted exclusively to `external-repo`, `ci-workflow`, `repro-or-container`, `skill-eval`, and `meta-or-one-time-migration`, each citing its concrete verifier; prohibit waiving live Go/TS/UI runtime behavior.
- **Full-repo strict verification:** Gate the convergence package on `lotan spec check --all --require-every-spec --json` exiting `0` (zero uncovered or dangling requirements), Tier-1 integration count `<=45` and wall-clock `<=60s`, `go:it:audit` clean, and all Go/TS/UI CI suites green.

### Out of scope

- Changes to the `[spec_tests]` TOML schema or `lotan spec check` CLI flags (owned by prerequisite `lotan-64ns`). One engine change was decided in Wave 2 (lotan-sfys.9, human decision): `coverage_mode = "all"` counts only canonical specs, like `diff`, because unarchived planning deltas describe work not built yet and cannot have tests.
- Removing the live transitional `lotan focus` alias (tracked separately as the contract follow-up to `shachar-epic-only-drains`).
- Relaxing `docs/testing.md` Tier-1 scenario count (`25–45` target, `50` warn, `60` fail) or wall-clock (`<=60s`) budgets.
- Writing prohibited tests of prose, static config values, or CI YAML (explicitly barred by `docs/testing.md`).

## Settled decisions

1. **Multi-boundary `test_globs`:** Expand `[spec_tests] test_globs` in `.agents/lifecycle.toml` to all CI-gated behavioral suites (`internal/**/*_test.go`, `.lotan/harness/lotan/test/*.test.ts`, `internal/hubui/web/test/*.test.ts`, `internal/hubui/web/test/*.test.tsx`, `internal/hubui/web/e2e/*.spec.ts`). Link each requirement to the lowest-cost genuine behavioral test per `docs/testing.md`, add missing unit/TS tests for genuine gaps, and reserve Tier-1 ITs for true multi-process seam gaps (`<=45` scenarios, `<=60s` CI wall-clock).
2. **Stale requirement reconciliation:** Formally remove confirmed-dead legacy requirements (`lotan web` HTTP server, `[web]` config table, `mirror-settings` / `.pi/settings.same-family.json`, and any additional confirmed-dead headings uncovered during package audits) via OpenSpec `REMOVED` deltas, fix the dead `tests/python/agents/lotan_stock_smoke/` path in `openspec/specs/lotan/README.md`, and reconcile live transitional `lotan focus` with its transitional tests.
3. **Strict waiver allowlist:** Restrict `.agents/spec-waivers.toml` entries to five explicit categories, each citing its concrete verifier: `external-repo`, `ci-workflow`, `repro-or-container`, `skill-eval`, and `meta-or-one-time-migration`. Waiving live Go/TS/UI runtime behavior is prohibited.
4. **Keep `run_command` fast:** Retain `[spec_tests] run_command = "mise run go:test:it"`. PR CI, Build, and Acceptance already execute `go:test`, `hubui:test`, `hubui:verify`, and `harness-telemetry:test` independently, while `lotan spec check` statically validates all `test_globs` in `<1s`.
5. **Single-epic execution shape:** Deliver as one epic (`lotan-sfys`, blocked on `lotan-64ns`) containing ~7–9 file-disjoint parallel capability-cluster packages followed by one final convergence package that consolidates `.agents/spec-waivers.toml`, applies stale-spec OpenSpec deltas, flips `coverage_mode = "all"` in `.agents/lifecycle.toml`, updates `testing/spec.md` and `docs/testing.md`, and verifies all CI gates.

## Sequencing & Blast-Radius / Rollback

- **Sequencing:** `lotan-sfys` depends on `lotan-64ns` (`epic-acceptance-and-scope-integrity`, which depends on `lotan-3f9v`), so `internal/spectrace`, `lotan spec check`, `[spec_tests]` in `.agents/lifecycle.toml`, `.agents/spec-waivers.toml`, and `IT-HUB-10`/`IT-COND-07`/`IT-COND-08`/`IT-ISO-06` are already merged on `main` before Wave 1 starts.
- **Blast radius:** Test-annotation and behavioral-test additions across existing test suites, 8 confirmed-dead `REMOVED` spec headings, `.agents/spec-waivers.toml`, `.agents/lifecycle.toml`, and `docs/testing.md`. Zero production runtime code changes, zero CLI/API/proto/schema changes, and zero deploy steps.
- **Rollback:** Reverting `.agents/lifecycle.toml`'s `coverage_mode` back from `"all"` to `"diff"` immediately restores diff-only enforcement without disturbing any added behavioral tests or `@spec-ref:` annotations.

## Affected Public Surfaces

Per `openspec/specs/lotan/README.md`, this change modifies specifications in five registered domains:
- `lotan/testing` — `tehomio/lotan` flips `[spec_tests] coverage_mode` to `"all"`, expands `test_globs` to all CI-gated behavioral suites, retains `run_command = "mise run go:test:it"`, and enforces the 5-category waiver allowlist.
- `lotan/cli` — removes 2 dead `lotan web` subcommand requirements (`cli/spec.md:282,296`).
- `lotan/configuration` — removes 1 dead `[web]` `Console table` requirement (`configuration/spec.md:152`).
- `lotan/web` — removes 4 dead standalone `lotan web` HTTP server requirements (`web/spec.md:8,107,116,130`).
- `lotan/worker` — removes 1 dead `lotan mirror-settings` requirement (`worker/spec.md:533`).
- `lotan/worker` (Wave 2 additions from Wave-1 audits) — also removes `The settings swap is undone around refresh and at pane end` (the `.pi/settings.same-family.json` swap was retired; no production code restores or re-applies it) and the stale, contradictory `The throttle off applies no swap` (code and `Same-family fallback is applied per pane worktree` give `cross_family` false with the throttle off).
- `lotan/tiers` (Wave 2 addition) — corrects `The shipped default ladder defines four tiers` to the shipped `anthropic` and `google-ai-ultra` bindings (the text still named `openai-codex` models).
