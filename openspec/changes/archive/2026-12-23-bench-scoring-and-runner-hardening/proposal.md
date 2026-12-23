# Proposal: Benchmark Scoring Validity, Runner Isolation & Golden Dataset Hardening (`bench-scoring-and-runner-hardening`)

## Problem

Empirical `lotan bench` runs comparing `anthropic/claude-opus-5-5` vs `anthropic/claude-opus-5-6` across the 12-task golden dataset (`2026.12.1`) exposed structural defects across five layers that corrupt benchmark signal, leak host state into trials, and break operator workflows:

1. **Verdict & guardrail distortion (`internal/bench/grade.go`, `report.go`):**
   - Within-run `ablation-4` (`full-baseline` vs `bare`) enforces the same tight `max_usd_delta_pct` (25%) and `max_token_tax_pct` (30%) caps meant for `candidate` vs `full-baseline` regressions, turning legitimate surface lift into `revise` whenever context + skills legitimately add prompt tokens.
   - Arm cost aggregation uses arithmetic means across trials, letting a single runaway retry outlier flip a verdict; `max_token_tax_pct` fires even when USD is already priced; and `DecideBench` ignores paired sign-test significance (`SignTestP`), issuing noisy `keep`/`reject` verdicts on statistically insignificant deltas.
   - `bench` bypasses `evalcore.PillarPass` (`internal/bench/executor.go:433`), conflating `expect.efficiency` limits (`max_tokens`, `max_wall_ms`, `min_cache_hit_ratio`) into binary `PassRate` rather than separating quality pillars (`outcome`, `process`, `style`) from efficiency.
   - `hubclient.BenchCompare` (`internal/hubclient/bench.go:217`) hardcodes `bench.DefaultGuardrails()` instead of loading the dataset's `bench.toml` guardrails.
2. **Broken trial isolation, `mise` shim failures, & lost diagnostics (`internal/evalcore/`):**
   - `PiRunner` (`internal/evalcore/runner_pi.go`) runs `pi` and code graders unsandboxed as the operator, allowing a trial to read the host repository checkout, future commits, or real `$HOME`.
   - `repo-worktree` uses `git worktree add --detach`, sharing host `.git/objects` and refs (`origin/main`) with the trial worktree.
   - Setting `HOME`/`XDG_DATA_HOME` to scratch breaks `mise` shims (`pi`, `go`, `buf`, `lotan`), causing silent trial failures; missing grader tools are discovered only after paying for LLM calls; `harness_version` (`pi --version`) is unrecorded; and `gradeResult` drops `TrialOutput.Error` stderr tails because `bench_trials` has no `error` column.
3. **Pricing & `CacheHitRatio` inaccuracy (`internal/pricing/`, `internal/evalcore/transcript.go`):**
   - Embedded `prices.toml` lacks current flat Anthropic models (`claude-opus-5-6`, `claude-sonnet-5-6`, `claude-fable-5-2`), `bench` ignores `~/.lotan/prices.toml` + repo overrides (`pricing.LoadPricesWithOverrides`), and unpriced/tiered models (e.g., `claude-haiku-5-5` with >100k tiers) report unpriced instead of falling back to Pi's per-message `Usage.CostUSD`.
   - `evalcore/transcript.go:106` (and aggregate recomputations in `skilleval`, `personaeval`, `contexteval`) computes `CacheRead / (Input + CacheRead)`, omitting `CacheWrite` and inflating cache-hit ratios toward `0.999`. `bench.cacheKnown` omits `CacheWriteTokens`, and `bench.Compare` sets `HeadCacheKnown: hs.MeanCacheHitRatio > 0`, silently skipping the cache floor on a true `0.0` hit ratio.
4. **Golden dataset (`2026.12.1`) defects & ceiling saturation (`.agents/benchmarks/golden/`):**
   - 10 of 12 tasks enforce `tool_called = ["read"]`, falsely failing valid `bash`/`grep` inspection trajectories, and `skill_read = true` is enforced even on `bare`/`context-only` arms that mount no skills.
   - Seven confirmed task/fixture/regex defects distort results: `skill-02-drain-usage` (prose regex + `not_contains` trap), `persona-02-reviewer-severity` (line-range anchor mismatch), `ctx-02-gitignored-gen` (regex conflicting with `mise run go:generate`), `persona-03-engineer-tdd` (`retry/retry.go` int64 overflow under a pinned checksum), `repo-02-hubpb-no-int64` (prompt contradicting `hub.proto`'s Go-duration rule), `skill-01-author-routing` (`AGENTS.md` confound), and `ctx-03-progressive-disclosure` (`svc/AGENTS.md` leaking progressive-disclosure instructions into `bare`).
   - Opus-class `bare` saturates near ceiling on existing tasks, and skill-skipping is under-tested on rules living exclusively in `.lotan/skills/<name>.md`.
5. **Cross-version comparison & Hub inspection gaps (`proto/lotan/hub/v1/hub.proto`, `Benchmarks.tsx`):**
   - `bench compare` silently compares runs from different `dataset_version` values without warning or refusal.
   - Hub UI and proto lack median cost, cost-per-pass, efficiency pass rate, and `harness_version` visibility.

## Scope

### In Scope
- **Verdict & scoring policy (`internal/bench`):** Separate candidate vs ablation guardrails, per-task median arm cost aggregation, USD-first gating, cost-per-pass reporting, configurable paired sign-test significance gate (`guardrails.max_sign_test_p`), `evalcore.PillarPass` quality-vs-efficiency separation, arm-aware `skill_read` grading, dataset version-mismatch refusal with `--allow-version-mismatch`, and `default_judge_model` in `bench.toml`.
- **Global `CacheHitRatio` fix (`internal/evalcore`, `internal/bench`, `internal/skilleval`, `internal/personaeval`, `internal/contexteval`):** Fix denominator to `Input + CacheRead + CacheWrite`, update `bench.cacheKnown`, and persist explicit `cache_known` so `0.0` hit ratios remain gated.
- **Runner hardening (`internal/evalcore`, `internal/bench`, `internal/cli`):** Fail-closed OS-level sandboxing (`bwrap` on Linux / `sandbox-exec` on macOS) for ALL `PiRunner` trials and their code graders with `--unsafe-no-sandbox` escape hatch; `git archive` -> `git init` single-commit checkout for `repo-worktree`; once-at-startup `mise` shim resolution & preflight tool checks; `harness_version` capture; invalid-trial `error` stderr tail persistence in `bench.sqlite`.
- **Pricing (`internal/pricing`, `internal/bench`, `internal/cli`):** Update embedded `prices.toml` with flat Anthropic rates (`claude-opus-5-6`, `claude-sonnet-5-6`, `claude-fable-5-2`; keep `claude-haiku-5-5` out due to tiered >100k pricing), load `~/.lotan/prices.toml` + repo overrides via `pricing.LoadPricesWithOverrides`, and fall back to Pi's `Usage.CostUSD` for unpriced/tiered models.
- **Backward-compatible storage, snapshots, proto & Hub UI (`internal/bench`, `proto/lotan/hub/v1/hub.proto`, `internal/hubclient`, `internal/hubserver`, `internal/hubui`):** Additive schema-v1 SQLite column migration preserving `OpenReadOnly` on existing DBs; additive optional `lotan.bench.snapshot/v1` fields preserving `baseline-2026-12.json` readability; additive `hub.proto` fields with zero `hubversion.Min()` bump; `hubclient` dataset guardrail loading fix; Hub UI `Benchmarks.tsx` updates (`ux-designer`, WCAG 2.2 AA).
- **Golden dataset `2026.12.2` (`.agents/benchmarks/golden/`):** Drop `tool_called = ["read"]` from all 10 tasks, fix all 7 confirmed defects, pin `default_judge_model` and `max_sign_test_p`, and add 4 harder non-saturated tasks (`skill-04-ci-status-recheck`, `skill-05-deploy-approval-attestation`, `repo-04-closeout-head-ref`, `repo-05-worktreesweep-exiting-cwd`).

### Out of Scope
- `--max-cost-usd` budget gating and `.agents/benchmarks/release-regression/` (owned by `openspec/changes/agentic-release-pipeline`).
- Live LLM task piloting and regenerating `.agents/benchmarks/golden/snapshots/baseline-*.json` (manual operator step after Build; automated Build stays offline with zero model spend).
- Bumping `hubversion.Min()` or adding mutating/run-triggering endpoints to the Hub Benchmarks tab.
- Adding tiered pricing tables to `internal/pricing/prices.toml` (handled via Pi's `Usage.CostUSD` fallback).

## Settled decisions

1. **Verdict & guardrail policy (`DecideBench`):**
   - Separate candidate vs ablation guardrails: tight cost/token caps (`max_usd_delta_pct`, `max_token_tax_pct`) gate `candidate` vs `full-baseline` and cross-run `bench compare`, while within-run `full-baseline` vs `bare` reports cost without gating on those caps.
   - Use per-task medians for arm cost aggregation (eliminating single-trial outlier flips) and USD-first gating (apply `max_token_tax_pct` only when unpriced); report cost-per-pass.
   - Gate pass-rate `keep`/`reject` verdicts on paired sign-test significance via configurable `guardrails.max_sign_test_p` (default `0.10`; `1.0` disables). Non-significant pass-rate deltas return `run-more` unless a hard cost, cache, or `pass^k` guardrail is breached.
2. **Quality vs efficiency pillars & golden dataset (`dataset_version = "2026.12.2"`):**
   - Align `bench` with `evalcore.PillarPass`: quality pillars (`outcome`, `process`, `style`) determine `PassRate`, while `efficiency` (`max_tokens`, `max_wall_ms`, `min_cache_hit_ratio`) is tracked and reported separately rather than conflated into binary pass/fail.
   - Drop `tool_called = ["read"]` from all 10 golden tasks; keep meaningful process checks (`tool_not_called`, `max_turns`, and `skill_read = true` on skill tasks — skipped on arms where no skills are mounted, e.g. `bare` and `context-only`).
   - Fix all confirmed dataset/fixture/regex defects: `skill-02-drain-usage` (structured `IN_FLIGHT: continues|stopped` line + fix `not_contains` trap), `persona-02-reviewer-severity` (overlapping line range acceptance), `ctx-02-gitignored-gen` (remove redundant `go generate` regex conflicting with `mise run go:generate`), `persona-03-engineer-tdd` (fix `retry/retry.go` int64 overflow and update pinned checksum), `repo-02-hubpb-no-int64` (align prompt with proto duration rule), `skill-01-author-routing` (remove `AGENTS.md` confound), `ctx-03-progressive-disclosure` (prevent fixture `svc/AGENTS.md` context leak into `bare`).
   - Author harder, non-saturated `repo-*` and skill-only tasks in this same change so Opus-class `bare` drops well below ceiling (and skill-skipping is genuinely tested on rules that live only inside `.lotan/skills/<name>.md`).
   - Pin `default_judge_model` in `golden/bench.toml` (optional `bench.toml` field overridden by `--judge-model`). Keep live task piloting and golden baseline snapshot regeneration as a manual operator step after Build (automated Build remains offline with zero model spend).
3. **Runner isolation, shim resilience, & pricing:**
   - Replace `git worktree add` for `repo-worktree` trials with a detached single-commit checkout (`git archive <ref>` -> `git init` -> single commit `HEAD`) so `.git/objects` and future commits/refs (`origin/main`) cannot leak, while preserving `git diff HEAD`.
   - Enforce OS-level sandboxing in `evalcore.PiRunner` fail-closed by default on Linux (`bwrap`) and macOS (`sandbox-exec`) for ALL trials (`micro` and `repo-worktree`), bind-mounting only scratch + read-only OS/toolchain/Go-cache paths (blocking host repo and real `$HOME` reads), with an explicit `--unsafe-no-sandbox` escape hatch.
   - Resolve `mise` shims once at startup in `evalcore` (for `pi` and code-grader tools), preflight grader tools before spending, record `harness_version` (`pi --version`), and persist `TrialOutput.Error` stderr tail on invalid trials in `bench.sqlite`.
   - Update embedded `internal/pricing/prices.toml` with flat Anthropic rates (`claude-opus-5-6`, `claude-sonnet-5-6`, `claude-fable-5-2`; hold `claude-haiku-5-5` due to tiered >100k pricing), load `~/.lotan/prices.toml` + repo override via `pricing.LoadPricesWithOverrides`, and fall back to Pi's per-message `Usage.CostUSD` for unpriced/tiered models.
4. **Global `CacheHitRatio` fix:**
   - Fix `evalcore/transcript.go` globally to `CacheRead / (Input + CacheRead + CacheWrite)` across `bench`, `skilleval`, `personaeval`, and `contexteval` (updating `internal/skilleval/eval_test.go`), fix `bench.cacheKnown` to include `CacheWriteTokens`, and fix `bench.Compare` `HeadCacheKnown` so a true `0.0` cache hit ratio is still gated.
5. **Versioning, schema compatibility, & Hub UI/proto:**
   - Refuse `bench compare` (exit `2`) when `base.DatasetVersion != head.DatasetVersion`, with an explicit `--allow-version-mismatch` flag (and warning).
   - Keep `bench.sqlite` and `lotan.bench.snapshot/v1` backward-compatible via additive migrations/fields (ensuring `hubclient` `OpenReadOnly` and existing `baseline-2026-12.json` remain readable, and avoiding conflicts with `openspec/changes/agentic-release-pipeline`).
   - Extend `proto/lotan/hub/v1/hub.proto` with additive fields only (NO `hubversion.Min()` bump) and update `internal/hubclient/bench.go`, `internal/hubserver/bench.go`, and `internal/hubui/web/src/screens/Benchmarks.tsx` to display median cost, cost-per-pass, and `harness_version`.
   - Leave `--max-cost-usd` and `.agents/benchmarks/release-regression/` owned by `openspec/changes/agentic-release-pipeline`.

## Blast Radius & Rollback Posture

- **Blast radius:**
  - **Deployed services (`lotan-server` + `lotan` clients):** Purely additive proto3 fields on existing `Bench*` messages; `hubversion.Min()` is NOT bumped. Older clients talk to newer servers seamlessly (new fields decode as proto3 zero values; UI falls back to mean cost and hides empty `harness_version`). Newer clients talk to older servers seamlessly (proto3 drops unknown trailing fields).
  - **Local `bench.sqlite` stores:** `bench_meta.schema_version` stays `"1"` with idempotent additive `ALTER TABLE ADD COLUMN` on read-write `Open` and dynamic `PRAGMA table_info` column detection on `OpenReadOnly`. Existing databases remain readable without migration; newly migrated databases remain readable by older `OpenReadOnly` binaries.
  - **Committed golden snapshots:** `baseline-2026-12.json` (`2026.12.1`) continues to pass `ReadSnapshot` and `lotan bench validate` unchanged.
  - **Eval CLI callers (`bench`, `skill eval`, `persona eval`, `context eval`):** `PiRunner` enforces OS sandboxing fail-closed by default; environments lacking `bwrap`/user namespaces or `sandbox-exec` fail fast with exit `2` and instruct the operator to install bubblewrap or pass `--unsafe-no-sandbox`.
  - **Sibling OpenSpec change (`agentic-release-pipeline`):** Zero conflict — `bench.sqlite` stays schema v1, `lotan.bench.*/v1` stays additive, and `--max-cost-usd` + `.agents/benchmarks/release-regression/` are untouched.
- **Reversibility & rollback:**
  - Every code, proto, UI, and dataset change is cleanly revertible via a single rollback PR without data loss.
  - Added `bench.sqlite` columns carry defaults and are ignored by older `SELECT` statements (`OpenReadOnly` rollback is non-destructive).
  - Operators encountering host-specific `bwrap`/`sandbox-exec` issues can immediately unblock with `--unsafe-no-sandbox` without downgrading binaries.
  - Cross-version comparisons against `2026.12.1` baselines remain available via `--allow-version-mismatch`.

## Affected Public Surfaces

Per `openspec/specs/lotan/README.md`:
- `lotan/bench` — `DecideBench` verdict/guardrail policy, per-task median cost aggregation & cost-per-pass, quality-vs-efficiency pillar split, OS-sandboxed `PiRunner` & `git archive` checkout, `mise` shim resolution & preflight, `Usage.CostUSD` & override pricing, global `CacheHitRatio` formula, additive `bench.sqlite` + `lotan.bench.snapshot/v1` + `hub.proto` fields, dataset version-mismatch guard, and golden dataset `2026.12.2`.
- `lotan/cli` — `--unsafe-no-sandbox` on eval `run` commands (`bench run`, `skill eval run`, `persona eval run`, `context eval run`) and `--allow-version-mismatch` on `bench compare`.
