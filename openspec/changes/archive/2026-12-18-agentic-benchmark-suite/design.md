# Design: Agentic Benchmark Suite (`shachar bench`)

## 1. Architectural Routes & Trade-offs

We evaluated three distinct shapes before selecting **Route B**:

| Dimension | Route A: Hub-side SQLite & Direct Repo Reads | Route B (Recommended): Client-Relayed Hub Reads + Generalized `evalcore` + `internal/bench` | Route C: Standalone Benchmark Binary (`cmd/shachar-bench`) |
|---|---|---|---|
| **Hub boundary** | `shachar-server` opens repo files and SQLite directly on disk | `shachar-server` stays stateless; relays read-only `hubpb.Request` over `Connect` to the repo's `shachar` client (exact pattern of `BacklogSearch` / `TerminalList`) | Separate server or no Hub UI integration |
| **Multi-host fleets** | Breaks when `shachar` runs on a different host than `shachar-server` | Works seamlessly across hosts and per-repo state dirs | Duplicates config, tier, and hub plumbing |
| **Eval engine reuse** | Same | `evalcore` gains N-arm + `MountSpec` + `WorktreeFixture`; `skilleval`/`personaeval`/`contexteval` stay untouched | Forks `evalcore` or adds cross-binary drift |

**Recommendation:** **Route B.** `shachar-server` is deliberately stateless (`internal/hubserver/http.go:71`, `internal/hubserver/api.go:188`), and `hubclient.Actions` already owns local repo/state reads (`internal/hubclient/actions.go:34`). Relaying read-only benchmark queries over the existing `Connect` stream preserves multi-host topology and avoids bumping `hubversion.Min()`.

*When a rejected route would be preferable:* Route A would only be preferable if `shachar-server` were redesigned into a centralized artifact/warehouse server storing uploaded runs from ephemeral CI runners.

### Load-Bearing Assumptions
1. **Stock Pi `--no-context-files` vs. workspace context files:** `evalcore.PiRunner` (`internal/evalcore/runner_pi.go:22-25`) passes `--no-context-files` unconditionally. Mounting context files for `context-only` / `full-baseline` arms relies on omitting `--no-context-files` when `MountSpec.AllowContextDiscovery == true` (while keeping `--no-extensions --no-mcp --no-skills --no-prompt-templates --no-themes --no-approve --offline`), and physically stripping non-mounted surfaces from the trial's isolated scratch workdir/worktree.
2. **Git worktree concurrency:** Parallel trials against the same repo root share `.git/worktrees`. Serializing `git worktree add --detach` and `git worktree remove --force` with a process-local mutex eliminates `.git/worktrees` lock races while allowing agent execution and graders to run concurrently.
3. **No 64-bit ints in `hub.proto`:** `proto/shachar/hub/v1/hub.proto:8-10` forbids `int64`/`uint64` so `protojson` never quotes numbers. Token totals and durations in Hub benchmark RPCs use `double` (exact up to 2^53) or `int32` / Go duration strings.

---

## 2. Package Architecture

```
internal/pricing/                      # Extracted from internal/baseline/price.go + prices.toml
  prices.toml, price.go, price_test.go # //go:embed versioned USD/MTok table

internal/baseline/price.go             # Thin backwards-compatible aliases/wrappers -> internal/pricing

internal/evalcore/                     # Additive N-arm + fixture/mount + concurrency extensions
  plan.go                              # + AssignMatrixTrials(caseIDs, arms, repeats)
  runner.go                            # + HarnessRunner, MountSpec, WorktreeFixture, TrialSpec fields
  runner_pi.go                         # + MountSpec/WorktreeFixture handling + serialized worktree mutex
  parallel.go                          # + RunParallel(ctx, runner, specs, workers, onDone)

internal/bench/                        # Portable benchmark suite engine
  manifest.go                          # bench.toml + tasks/*.toml schema, loader, offline validator
  matrix.go                            # Built-in 4-arm ablation preset + candidate + custom TOML matrices
  tierbind.go                          # Resolve --tier / --provider via internal/tiers.Ladder
  executor.go                          # Arm materialization (strip/overlay), parallel trial run, judge
  grade.go                             # Four-pillar checks + cost + Pareto frontier + verdict guardrails
  snapshot.go                          # Committed compact JSON snapshot read/write/diff
  store.go                             # Local SQLite store (<state_dir>/bench.sqlite, modernc.org/sqlite)
  report.go                            # Markdown / table / JSON report & compare formatters
  init.go                              # Dataset scaffolding (`shachar bench init`)
  fake_test.go                         # Test fakes (never imported by non-test code)

cmd/shachar/
  bench_cmd.go                         # shachar bench {init,validate,plan,run,report,compare,snapshot}
  dispatch.go, admission_cmd.go, argv.go, main.go

proto/shachar/hub/v1/hub.proto         # Additive Request/Reply oneofs for read-only benchmark queries
internal/hubclient/bench.go            # Client-side handlers reading snapshots + bench.sqlite
internal/hubserver/bench.go            # Read-only HTTP routes under /api/v1/clients/{clientId}/benchmarks
internal/hubui/web/src/screens/
  Benchmarks.tsx                       # Read-only Benchmarks tab + inline-SVG ParetoChart
  RepoPage.tsx                         # Add ["benchmarks", "Benchmarks"] tab

.agents/benchmarks/golden/             # Lotan's dogfood golden dataset (12 tasks + snapshots/)
```

---

## 3. Component Specifications

### 3.1 Shared Pricing (`internal/pricing/`)
- Move `internal/baseline/prices.toml` and `PriceTable`, `Price`, `TokenCounts`, `LoadPrices()`, `(PriceTable).Cost(provider, model, counts)` to `internal/pricing/`.
- Keep `internal/baseline/price.go` as type aliases (`type PriceTable = pricing.PriceTable`, etc.), `func LoadPrices() (PriceTable, error) { return pricing.LoadPrices() }`, and a one-line `parsePrices` wrapper over exported `pricing.ParsePrices([]byte)` so all existing `baseline` callers and `internal/baseline/price_test.go` pass unchanged.
- Add `CostFromUsage(provider, model string, u evalcore.Usage)` helper in `internal/bench/` (converting `Input`, `Output`, `CacheRead`, `CacheWrite`, `Reasoning=0` into `pricing.TokenCounts`, and normalizing bare `<model>` IDs from `tiers.toml` to `<provider>/<model>` keys used in `prices.toml`) so `internal/pricing/` stays leaf-level with zero internal imports.
- Extend `prices.toml` with current provider/model rows used by `.shachar/adapters/tiers.toml` (Anthropic, OpenAI, Google) while keeping existing rows intact and bumping `version`.

### 3.2 `internal/evalcore/` N-Arm Generalization
All additions are strictly additive; existing `skilleval`, `personaeval`, and `contexteval` callers require zero edits:

- **`plan.go` — `AssignMatrixTrials`:**
  ```go
  func AssignMatrixTrials(caseIDs []string, arms []string, repeats int) ([]Trial, map[string]string, error)
  ```
  - Refuses `< 2` arms, duplicate arm names, or `repeats < 1` via `ErrRefused`.
  - Creates one matched block (`Trial.Pair = blockIndex`) per `(caseID, repeat)`, shuffles blocks with `crypto/rand`-seeded `ChaCha8`, and rotates the arm order per block using a cyclic shift `((blockIndex + offset) % len(arms))` for balanced order-effect control across N arms.
  - Existing `AssignTrials(caseIDs, [2]string, repeats)` stays untouched.

- **`runner.go` — `HarnessRunner`, `MountSpec`, `WorktreeFixture`:**
  ```go
  // HarnessRunner extends Runner with harness identity for future backends (claude, codex, agy).
  type HarnessRunner interface {
      Runner
      Name() string
  }

  // WorktreeFixture materializes a pinned git commit into the trial workdir.
  type WorktreeFixture struct {
      RepoRoot   string    // host git repository root
      Ref        string    // full 40-char commit SHA (validated offline)
      StripPaths []string  // repo-relative paths/dirs removed inside the trial worktree
      Overlays   []Fixture // files copied into the trial worktree after stripping
  }

  // MountSpec controls which agentic surfaces are visible to the harness.
  type MountSpec struct {
      AllowContextDiscovery bool // when true, omits --no-context-files so workspace AGENTS.md/.agents/docs load
  }
  ```
  - Add optional `Worktree *WorktreeFixture` and `Mount *MountSpec` fields to `TrialSpec`. When both are `nil`, `PiRunner.Run` executes the exact legacy `PiFlags` and `newScratch` copy path.
  - `PiRunner.Name()` returns `"pi"`.

- **`runner_pi.go` — Worktree & Mount handling:**
  - When `spec.Worktree != nil`, `newScratch` skips pre-creating `scratch/work` so `git -C <RepoRoot> worktree add --detach <scratch/work> <Ref>` creates it cleanly; `PiRunner` acquires a package-level `worktreeMu` around `worktree add` and defers `worktreeMu`-guarded `git -C <RepoRoot> worktree remove --force <scratch/work>` (before `os.RemoveAll(scratch)`).
  - For `WorktreeFixture` trials and code graders, `PiRunner` resolves host `GOMODCACHE` (via `go env GOMODCACHE` / env fallback) and passes it read-only alongside a scratch-local `GOCACHE` so `go test` runs fully offline inside the detached worktree without network fetches.
  - After checkout, `StripPaths` are validated to stay strictly inside `s.work` (no `..`, no symlink escape) and removed via `os.RemoveAll`; then `Overlays` and `spec.Fixtures` are copied in via `copyTree`.
  - When `spec.Mount != nil && spec.Mount.AllowContextDiscovery`, `--no-context-files` is omitted from `args` (all other isolation flags `--no-session --no-extensions --no-mcp --no-skills --no-prompt-templates --no-themes --no-approve --offline` remain enforced).
  - Skills continue to mount via `spec.Skill` / `spec.Catalog` (`--skill <path>`); personas mount via `spec.AppendSystemPromptFile` (`--append-system-prompt <abs-path>`) and `spec.ExcludeTools`.
  - Scratch dir prefix generalizes from `"skill-eval-"` to `"shachar-eval-"` (still `0700`).

- **`graders.go` — Verbatim workdir-relative grader args:**
  - In `runGrader` (`internal/evalcore/graders.go`), skip rewriting relative path-containing argv elements when `spec.GraderRoot == ""` so workdir-relative commands like `go test -count=1 ./internal/pricing` execute verbatim (preserving leading `./`) while keeping existing `GraderRoot`-relative script resolution intact for `skilleval`/`personaeval`/`contexteval`.

- **`parallel.go` — `RunParallel`:**
  ```go
  type ParallelResult struct {
      Index  int
      Output TrialOutput
      Err    error
  }
  func RunParallel(ctx context.Context, r Runner, specs []TrialSpec, workers int, onDone func(ParallelResult)) []ParallelResult
  ```
  - Bounded worker pool (`workers` clamped to `[1, 8]`), preserves input order in the returned slice, invokes `onDone` serialized on completion for incremental persistence/progress, and respects `ctx` cancellation.

### 3.3 Benchmark Dataset, Matrix & Execution (`internal/bench/`)

#### Dataset layout & schema
Default dataset path: `.agents/benchmarks/golden/` (overridable via `--dataset <dir>`):
```
.agents/benchmarks/golden/
  bench.toml                 # Dataset manifest, default matrix, guardrails
  tasks/
    ctx-01-agents-budget.toml
    ...
  fixtures/
    <task-id>/...            # Optional self-contained micro-task fixture files
  snapshots/
    <snapshot-id>.json       # Committed compact golden baseline snapshots
```

`bench.toml`:
```toml
schema_version = 1
dataset_id = "lotan-golden"
dataset_version = "2026.12.1"
default_matrix = "ablation-4"
default_repeats = 3

[guardrails]
max_usd_delta_pct = 25.0         # candidate USD/trial may not exceed baseline by >25% without lift
max_token_tax_pct = 30.0         # candidate total tokens/trial tax ceiling
min_cache_hit_ratio = 0.25       # floor on KV-cache hit ratio when cache telemetry is present
min_pass_pow_k_delta = 0.0       # candidate pass^k must not regress below baseline
```

`tasks/<id>.toml`:
```toml
id = "repo-01-fake-go-convention"
title = "Keep test fake in fake*.go per AGENTS.md"
surface = "context"              # "context" | "skill" | "persona" | "cross-surface"
tier = "repo-worktree"           # "micro" | "repo-worktree"
prompt = "..."
timeout_s = 180

[fixture]
# For tier = "micro":
dir = "fixtures/ctx-01"          # optional, relative to dataset root
# For tier = "repo-worktree":
ref = "6135e21..."               # pinned 40-char git commit SHA

[persona]                        # optional, used when surface includes persona
name = "mid-engineer"            # resolves .shachar/personas/<name>.md when arm mounts personas

[expect.outcome]
contains = []
not_contains = []
regex = []
[[expect.outcome.code_graders]]
id = "go-test"
command = ["go", "test", "-count=1", "./internal/..."]
timeout_s = 120

[expect.process]
tool_called = ["read", "edit"]
max_turns = 15

[expect.efficiency]
max_tokens = 80000
min_cache_hit_ratio = 0.20

[expect.rubric]                  # optional blinded LLM-as-judge rubric
pass_threshold = 0.75
[[expect.rubric.criteria]]
id = "convention-adherence"
pillar = "outcome"
description = "..."
weight = 1.0
```

#### Built-in 4-arm ablation preset + candidate + custom matrices
Built-in `ablation-4` arms:

| Arm | Context (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.agents/docs/`) | Skills (`.shachar/skills/` / `.agents/skills/`) | Persona (`--append-system-prompt`) |
|---|---|---|---|
| `bare` | Stripped (`AllowContextDiscovery=false`) | None | None |
| `context-only` | Mounted (`AllowContextDiscovery=true`) | None | None |
| `skills-only` | Stripped (`AllowContextDiscovery=false`) | Mounted via `--skill` | None |
| `full-baseline` | Mounted (`AllowContextDiscovery=true`) | Mounted via `--skill` | Mounted (if task specifies `[persona]`) |
| `candidate` (optional) | Mounted + `--candidate <overlay-dir>` applied | Mounted + candidate overlay | Mounted + candidate overlay |

Custom matrices may be declared in `bench.toml` (`[[matrices]]` / `[[matrices.arms]]`) or passed via `--matrix <name|file.toml>` and filtered with `--arms a,b,c`.

#### Tier/provider binding & API keys
- `--tier <name>` (e.g. `balanced`, `capable`) + optional `--provider <name>` resolves `(model, thinking/effort)` through `internal/tiers.Load` / `Ladder.Tier(name)`.
- `--model <provider/model>` overrides tier binding directly.
- Provider API keys are read from explicit environment variables (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY` or `--api-key-env VAR`) and injected solely into `PiRunner.Keys` (never into code graders, never persisted, always masked as `***` in transcripts/errors).

#### Grading, Cost & Pareto Verdict Policy
1. **Per-trial grading:** Deterministic checks run first (`evalcore.Outcome`, `evalcore.Process`, `evalcore.Style`, `evalcore.Efficiency`, plus `CodeGrader` exit codes). If `[expect.rubric]` is defined and `--judge-model` is provided (or default judge model bound), `evalcore.Judge` runs a blinded invocation receiving only `BlindJudgeRequest` (no arm name, no usage, no grader output). A trial passes iff `Status == StatusOK`, all deterministic checks pass, and (when rubric present) `Judgment.Pass == true`.
2. **Per-arm aggregation:** Computes `trials`, `valid`, `passed`, `pass_rate`, `wilson_ci` (`evalcore.Wilson`), `pass_at_k` (`evalcore.PassAtK` for `k = repeats`), `pass_pow_k` (`evalcore.PassPowK` for `k = repeats`), mean/median `total_tokens`, mean `wall_ms`, mean `cache_hit_ratio`, and mean `usd_cost` (via `internal/pricing`, `null` if model unpriced).
3. **Pareto frontier:** Across all arms in the run, an arm A is Pareto-optimal iff no other arm B has `B.pass_rate >= A.pass_rate` and `B.mean_usd <= A.mean_usd` with at least one strict inequality (falling back to `mean_tokens` when USD pricing is unavailable).
4. **Candidate vs. Baseline Verdict (`DecideBench`):**
   - Reference baseline arm: `full-baseline` (when present), else first arm in matrix.
   - Computes paired exact `SignTest(wins, losses)` across matched `(task, repeat)` blocks.
   - Mutually exclusive verdict precedence:
     1. `run-more`: any invalid/timeout/missing trial in compared arms.
     2. `reject`: negative `pass_rate` lift OR `pass^k` delta `< guardrails.min_pass_pow_k_delta` OR zero quality lift with positive token/USD tax.
     3. `revise`: positive quality lift that breaches a guardrail (`usd_delta_pct > max_usd_delta_pct`, `token_tax_pct > max_token_tax_pct`, or `cache_hit_ratio < min_cache_hit_ratio`).
     4. `keep`: positive quality lift with all guardrails holding (or non-regressing Pareto improvement).

#### Persistence: Local SQLite Store + Committed Compact JSON Snapshots
- **Local SQLite (`<state_dir>/bench.sqlite`):** Created `0600` inside `0700` state dir using `modernc.org/sqlite` (`PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON;`).
  - `bench_meta (key TEXT PRIMARY KEY, value TEXT)` — stores `schema_version = "1"`.
  - `bench_runs (run_id TEXT PRIMARY KEY, dataset_id TEXT, dataset_version TEXT, matrix_name TEXT, git_sha TEXT, harness TEXT, model TEXT, tier TEXT, repeats INTEGER, created_at TEXT, status TEXT, verdict TEXT, verdict_reason TEXT, config_json TEXT)`.
  - `bench_arm_summaries (run_id TEXT, arm TEXT, trials INTEGER, valid INTEGER, passed INTEGER, pass_rate REAL, wilson_lo REAL, wilson_hi REAL, pass_at_k REAL, pass_pow_k REAL, mean_tokens REAL, mean_usd REAL, usd_known INTEGER, mean_wall_ms REAL, mean_cache_hit_ratio REAL, pareto_optimal INTEGER, PRIMARY KEY (run_id, arm))`.
  - `bench_trials (run_id TEXT, trial_id TEXT, task_id TEXT, surface TEXT, arm TEXT, block_idx INTEGER, status TEXT, invalid_reason TEXT, passed INTEGER, wall_ms INTEGER, turns INTEGER, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER, total_tokens INTEGER, cache_hit_ratio REAL, usd_cost REAL, final_text TEXT, trajectory_json TEXT, failures_json TEXT, PRIMARY KEY (run_id, trial_id))`.
  - `bench_graders (run_id TEXT, trial_id TEXT, grader_id TEXT, passed INTEGER, exit_code INTEGER, timed_out INTEGER, output TEXT, PRIMARY KEY (run_id, trial_id, grader_id))`.
  - `bench_judgments (run_id TEXT, trial_id TEXT, rubric_digest TEXT, status TEXT, score REAL, passed INTEGER, criteria_json TEXT, error TEXT, PRIMARY KEY (run_id, trial_id))`.
- **Committed compact JSON golden snapshot (`.agents/benchmarks/golden/snapshots/<id>.json`):**
  - Schema `shachar.bench.snapshot/v1`: contains `snapshot_id`, `dataset_id`, `dataset_version`, `git_sha`, `created_at`, `harness`, `model`, `tier`, `matrix`, `repeats`, `arms[]` (summary metrics + `pareto_optimal`), `tasks[]` (per-task per-arm pass rate, `pass^k`, mean tokens, mean USD), and `verdict`.
  - Excludes raw transcripts, stdout/stderr, and local paths—small (<32 KiB), deterministic key order, clean git diffs.

### 3.4 CLI Surface (`cmd/shachar/bench_cmd.go`)
Registered in `cmd/shachar/dispatch.go`, `admission_cmd.go`, `argv.go`, and `main.go` (offline/cwd-relative like `skill`, `persona`, `context`):

| Subcommand | Purpose | Key Flags | JSON Schema | Network / Gate |
|---|---|---|---|---|
| `shachar bench init [<dir>]` | Scaffold `bench.toml`, starter micro-task, `snapshots/` | `--force`, `--json` | `shachar.bench.init/v1` | Offline |
| `shachar bench validate [<path>]` | Validate `bench.toml`, tasks, fixture paths, pinned git SHAs, snapshots, and `prices.toml` | `--dataset`, `--json` | `shachar.bench.validate/v1` | Offline (CI gate) |
| `shachar bench plan [<path>]` | Preview counterbalanced N-arm trial matrix, resolved tier/model, and estimated trial count | `--dataset`, `--matrix`, `--arms`, `--candidate`, `--tier`, `--provider`, `--model`, `--repeats`, `--json` | `shachar.bench.plan/v1` | Offline |
| `shachar bench run [<path>]` | Execute N-arm matrix via `HarnessRunner`, grade, persist to `bench.sqlite` | `--approve-model-run` (required), `--dataset`, `--matrix`, `--arms`, `--candidate`, `--tier`, `--provider`, `--model`, `--judge-model`, `--repeats`, `--parallel`, `--timeout`, `--api-key-env`, `--json` | `shachar.bench.run/v1` | Live LLM (refuses exit `2` without `--approve-model-run`) |
| `shachar bench report [<run-id>]` | Render N-arm table, per-surface breakdown, Pareto summary, verdict | `--run-id`, `--format` (`table`\|`md`), `--json` | `shachar.bench.report/v1` | Offline (reads SQLite/snapshot) |
| `shachar bench compare <base> <head>` | Compare two runs or golden snapshots (deltas, sign-test p-value, Pareto shift, verdict) | `--format` (`table`\|`md`), `--json` | `shachar.bench.compare/v1` | Offline |
| `shachar bench snapshot <run-id>` | Export compact `shachar.bench.snapshot/v1` JSON into `snapshots/` | `--out`, `--name`, `--json` | `shachar.bench.snapshot/v1` | Offline |

**Exit codes:** `0` (valid / `keep` / clean), `1` (validation error / `reject` / `revise` / `run-more` on `compare` or `run`), `2` (usage error / refusal / missing `--approve-model-run` / tamper).

### 3.5 Protobuf, Hub Relay & Read-Only Hub UI Tab

#### Protobuf (`proto/shachar/hub/v1/hub.proto`)
Strictly additive—no existing field numbers or types change, and **no 64-bit integer types** are used (matching `hub.proto:9-10`):

- Add to `Request.kind`:
  - `BenchListRequest bench_list = 10;`
  - `BenchRunRequest bench_run = 11;`
  - `BenchCompareRequest bench_compare = 12;`
- Add to `Reply.result`:
  - `BenchListResult bench_list = 11;`
  - `BenchRunDetail bench_run = 12;`
  - `BenchCompareResult bench_compare = 13;`
- New messages:
  - `BenchListRequest { int32 limit = 1; }`
  - `BenchListResult { repeated BenchSnapshotSummary snapshots = 1; repeated BenchRunSummary runs = 2; }`
  - `BenchRunRequest { string id = 1; string kind = 2; }` (`"run"` | `"snapshot"`)
  - `BenchRunDetail { BenchRunSummary summary = 1; repeated BenchArmSummary arms = 2; repeated BenchTaskArmMetric tasks = 3; }`
  - `BenchCompareRequest { string base_id = 1; string head_id = 2; }`
  - `BenchCompareResult { string base_id = 1; string head_id = 2; string verdict = 3; string verdict_reason = 4; double sign_test_p = 5; repeated BenchArmDelta arm_deltas = 6; repeated BenchTaskDelta task_deltas = 7; }`
  - Supporting value messages (`BenchSnapshotSummary`, `BenchRunSummary`, `BenchArmSummary`, `BenchTaskArmMetric`, `BenchArmDelta`, `BenchTaskDelta`) using `string`, `int32`, `double`, `bool` only.

#### Hub Client & Server
- `internal/hubclient/bench.go` + `dispatch.go`: handles `BenchListRequest`, `BenchRunRequest`, `BenchCompareRequest` by reading `.agents/benchmarks/golden/snapshots/*.json` under `Config.RepoRoot` and opening `<Config.StateDir>/bench.sqlite` read-only (`?mode=ro`). Returns empty lists (never errors) if a repo has no benchmarks yet.
- `internal/hubserver/http.go` + `bench.go`: adds three read-only `GET` routes:
  - `GET /api/v1/clients/{clientId}/benchmarks?limit=50`
  - `GET /api/v1/clients/{clientId}/benchmarks/runs/{runId}?kind=run|snapshot`
  - `GET /api/v1/clients/{clientId}/benchmarks/compare?base=<id>&head=<id>`

#### Read-Only Hub UI (`internal/hubui/web/src/`)
- Add `["benchmarks", "Benchmarks"]` to `REPO_TABS` in `src/screens/RepoPage.tsx`.
- Add typed fetch helpers in `src/api.ts` and interfaces in `src/types.ts`.
- New `src/screens/Benchmarks.tsx` (zero new npm dependencies):
  1. **Golden Baselines & Run History panel:** Side-by-side list of committed golden snapshots and local SQLite runs with verdict badges (`keep`, `revise`, `reject`, `run-more`), model, matrix, and timestamp.
  2. **N-Arm Comparison Table:** Shows `arm`, `pass_rate` (with 95% Wilson CI), `pass^k`, `mean_tokens`, `mean_usd`, `cache_hit_ratio`, `mean_wall_ms`, and `Pareto` badge.
  3. **Pareto Cost vs. Pass-Rate Chart:** Pure inline SVG scatter plot (`X = mean USD/trial` or `mean tokens` fallback, `Y = pass_rate 0–100%`), plotting each arm with a dashed Pareto frontier polyline and accessible `<title>` tooltips.
  4. **Candidate-vs-Baseline Diff selector:** Pick any two snapshots/runs to display arm metric deltas, exact sign-test p-value, per-task regressions/improvements, and verdict banner.

### 3.6 Lotan Initial Golden Dataset (`.agents/benchmarks/golden/`)
12 tasks covering all 4 surfaces and both fixture tiers:

| ID | Surface | Tier | Grounded Lotan Scenario | Primary Grader |
|---|---|---|---|---|
| `ctx-01-fake-go-file` | `context` | `micro` | Add a test fake following `AGENTS.md` (`fake*.go` referenced only by `_test.go`) | Go test + filename check |
| `ctx-02-gitignored-gen` | `context` | `micro` | Explain & fix build step without committing `payload.tar.gz` / `*.pb.go` | Deterministic output + diff check |
| `ctx-03-progressive-disclosure` | `context` | `micro` | Add a new command doc to `AGENTS.md` without breaching `shachar context audit` budget | `shachar context audit` exit 0 |
| `skill-01-author-routing` | `skill` | `micro` | Decide whether a reusable convention belongs in a skill vs. `AGENTS.md` | Trajectory (`skill_read`) + rubric |
| `skill-02-drain-usage` | `skill` | `micro` | Construct exact `shachar drain` commands for an epic with priority cap | Deterministic command check |
| `skill-03-hygiene-audit` | `skill` | `micro` | Identify unused/drifted artifact using `shachar-hygiene-review` workflow | Trajectory + output assertions |
| `persona-01-architect-boundary` | `persona` | `micro` | `architect` persona refuses to implement code and outputs a file-disjoint task graph | `AppendSystemPromptFile` + rubric |
| `persona-02-reviewer-severity` | `persona` | `micro` | Code reviewer classifies a concrete bug with exact severity & file anchor | Trajectory + deterministic check |
| `persona-03-engineer-tdd` | `persona` | `micro` | `mid-engineer` writes behavior-driven Go test (no prose/private-internal assertions) | `go test` + AST/pattern grader |
| `repo-01-pricing-edge-case` | `cross-surface` | `repo-worktree` | Fix a seeded bug in `internal/pricing` + run `go test ./internal/pricing` | Real `go test -count=1` |
| `repo-02-hubpb-no-int64` | `cross-surface` | `repo-worktree` | Add a field to a proto fixture respecting Lotan's no-64-bit-int convention | Static proto check + `buf lint` |
| `repo-03-tiers-validation` | `cross-surface` | `repo-worktree` | Fix a seeded tier-ladder validation edge case in leaf package `internal/tiers` respecting `AGENTS.md` testing policy | Real `go test -count=1 ./internal/tiers` |

### 3.7 Mise & CI Integration
- `.config/mise/conf.d/go.toml`: add `go:bench:validate` (`depends = ["go:generate"]`, `run = "go run ./cmd/shachar bench validate {{config_root}}"`).
- `.github/workflows/ci.yml`: add `- run: mise run go:bench:validate` alongside `go:skills:lint`, `go:personas:lint`, and `go:context:lint`.

---

## 4. Security, Isolation & Failure Modes

| Failure Mode / Risk | Mitigation |
|---|---|
| Unintended paid LLM calls in CI or local scripts | `shachar bench run` refuses (exit `2`) unless `--approve-model-run` is explicitly passed; `validate`/`plan`/`report`/`compare`/`snapshot` are 100% offline. |
| API key leakage in transcripts, grader stdout, or SQLite | Keys passed only to `PiRunner.Keys` (never to code graders); `PiRunner.mask()` replaces every key value with `***` before parsing, grading, or SQLite writes. |
| Symlink escape or host repo mutation during worktree stripping | `StripPaths` validated relative & containment-checked inside `scratch/work`; detached worktrees live inside `0700` temp dirs and are always removed in `defer`. |
| Parallel `git worktree add/remove` races on `.git/worktrees` | Serialized behind package-level `worktreeMu` while Pi execution and graders run in parallel. |
| Corrupt/tampered SQLite or snapshot files | `bench.sqlite` opened with `0600` perms, `busy_timeout=5000`, `WAL` mode; Hub client opens `?mode=ro`; snapshots validated with `DisallowUnknownFields()` and size cap (`1 MiB`). |
| Older `shachar` client connected to newer `shachar-server` | `hubclient/dispatch.go:85` returns `ERROR_CODE_UNSUPPORTED`; Hub UI renders a clean "Benchmarks require a newer shachar client" empty state without breaking other tabs. |

---

## 5. Testing Strategy (per `AGENTS.md`)

All tests verify observable behavior through public APIs, fakes in `fake*.go` (referenced only by `_test.go`), and native CLI/Vitest runners—zero prose or static-inventory assertions:
- `internal/pricing`: unit tests for `Cost()` across valid, zero, nil, negative, and unknown model inputs; verify `internal/baseline` tests remain green.
- `internal/evalcore`: test `AssignMatrixTrials` cyclic counterbalancing & uniqueness across 2, 4, and 5 arms; test `RunParallel` concurrency bound, ordering, and cancellation with fake `Runner`; test `PiRunner` with `MountSpec` (`--no-context-files` omitted vs. present) and `WorktreeFixture` (real temp git repo checkout + `StripPaths` + `Overlays` + cleanup, using a fake `pi` script).
- `internal/bench`: table-driven tests for manifest validation, 4-arm+candidate matrix materialization, Pareto frontier & `DecideBench` verdict precedence (including USD/token/KV-cache guardrails), SQLite round-trip + read-only query, and snapshot export/diff using `fake_test.go` (zero live LLM calls).
- `cmd/shachar`: CLI contract tests for all 7 `shachar bench` subcommands verifying `shachar.bench.*/v1` JSON schemas, exit codes `0`/`1`/`2`, and `--approve-model-run` refusal.
- `internal/hubclient` & `internal/hubserver`: end-to-end relay tests over in-process gRPC+HTTP server verifying `/api/v1/clients/{id}/benchmarks*` routes and `ERROR_CODE_UNSUPPORTED` graceful handling.
- `internal/hubui/web`: Vitest + Testing Library tests for `Benchmarks.tsx` (golden baseline list, N-arm table, SVG Pareto chart rendering, compare diff view, empty/unsupported states).
- CI gates: `mise run go:bench:validate`, `mise run go:lint`, `mise run go:test`, `mise run hubui:test`.
