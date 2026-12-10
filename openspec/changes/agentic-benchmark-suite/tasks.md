# Tasks: Agentic Benchmark Suite (`shachar bench`)

> Prerequisite: `lotan-3s8` (`openspec/changes/archive/2026-12-10-context-frontier-suite/`) must be merged before starting this epic.
> Tasks are file-disjoint where parallelizable and sized to the lowest capable engineer tier per `.shachar/adapters/lifecycle.toml`.

## Phase 1: Shared Pricing & `evalcore` Generalization

- [ ] **T1. Extract shared `internal/pricing` package from `internal/baseline`**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `internal/pricing/prices.toml`, `internal/pricing/price.go`, `internal/pricing/price_test.go`, `internal/baseline/price.go`, `internal/baseline/prices.toml` (removed)
  - **Acceptance:** `internal/pricing` embeds `prices.toml` and exports `PriceTable`, `Price`, `TokenCounts`, `LoadPrices()`, `ParsePrices()`, and `Cost()`; `internal/baseline/price.go` delegates via type aliases/wrappers (including `parsePrices`) with zero behavior change; `go test ./internal/pricing ./internal/baseline` passes.

- [ ] **T2. Generalize `internal/evalcore` for N-arm matrices, `HarnessRunner`, `MountSpec`, `WorktreeFixture`, and `RunParallel`**
  - **Owner:** `senior-engineer`
  - **Depends on:** none
  - **Files:** `internal/evalcore/plan.go`, `internal/evalcore/runner.go`, `internal/evalcore/runner_pi.go`, `internal/evalcore/graders.go`, `internal/evalcore/parallel.go`, `internal/evalcore/matrix_test.go`, `internal/evalcore/parallel_test.go`, `internal/evalcore/worktree_test.go`
  - **Acceptance:** `AssignMatrixTrials` counterbalances N arms via cyclic shifts; `PiRunner` implements `HarnessRunner`, honors `MountSpec.AllowContextDiscovery` and `WorktreeFixture` (skips pre-creating `scratch/work`, serialized detached worktree checkout, containment-checked `StripPaths`, `Overlays`, host `GOMODCACHE` + scratch `GOCACHE` for offline `go test`, guaranteed cleanup); `graders.go` skips path rewriting when `GraderRoot == ""` so `./internal/...` args run verbatim; `RunParallel` enforces worker cap and deterministic ordering; all existing `evalcore`, `skilleval`, `personaeval`, and `contexteval` tests pass unchanged.

## Phase 2: `internal/bench` Core Engine

- [ ] **T3. Implement `internal/bench` manifest schema, offline validator, built-in ablation matrices, and `init` scaffolder**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1
  - **Files:** `internal/bench/doc.go`, `internal/bench/manifest.go`, `internal/bench/matrix.go`, `internal/bench/init.go`, `internal/bench/manifest_test.go`, `internal/bench/matrix_test.go`
  - **Acceptance:** Parses `bench.toml` + `tasks/*.toml`, validates fixture paths, pinned 40-char git SHAs, rubric digests, and snapshots offline; builds `ablation-4` (`bare`, `context-only`, `skills-only`, `full-baseline`), optional `candidate`, and custom TOML matrices; `Init()` scaffolds a valid dataset that passes `Validate()`.

- [ ] **T4. Implement `internal/bench` SQLite run store and compact JSON snapshot reader/writer**
  - **Owner:** `mid-engineer`
  - **Depends on:** T3
  - **Files:** `internal/bench/store.go`, `internal/bench/snapshot.go`, `internal/bench/store_test.go`, `internal/bench/snapshot_test.go`
  - **Acceptance:** Opens/creates `0600` `bench.sqlite` (`modernc.org/sqlite`, WAL, `schema_version = 1`) with full run/arm/trial/grader/judgment tables plus read-only query APIs (`ListRuns`, `GetRun`, `OpenReadOnly`); exports/reads compact deterministic `shachar.bench.snapshot/v1` JSON without raw transcripts or local paths.

- [ ] **T5. Implement `internal/bench` executor, tier/provider binder, Pareto verdict engine, and report/compare formatters**
  - **Owner:** `senior-engineer`
  - **Depends on:** T2, T4
  - **Files:** `internal/bench/tierbind.go`, `internal/bench/executor.go`, `internal/bench/grade.go`, `internal/bench/report.go`, `internal/bench/fake_test.go`, `internal/bench/executor_test.go`, `internal/bench/grade_test.go`
  - **Acceptance:** Resolves `--tier`/`--provider` via `internal/tiers.Ladder`; runs N-arm matrices via `evalcore.RunParallel` with arm-specific stripping/overlay and optional blinded `evalcore.Judge`; computes `pass_rate`, Wilson CI, `pass@k`, `pass^k`, exact `SignTest`, USD cost via `internal/pricing`, Pareto frontier, and guardrail verdicts (`keep`/`revise`/`reject`/`run-more`); renders markdown/table/JSON reports and run/snapshot comparisons using `fake_test.go` with zero live LLM calls.

## Phase 3: CLI Surface, Golden Dataset & CI Gate

- [ ] **T6. Wire `shachar bench` CLI subcommands**
  - **Owner:** `mid-engineer`
  - **Depends on:** T5
  - **Files:** `cmd/shachar/bench_cmd.go`, `cmd/shachar/bench_cmd_test.go`, `cmd/shachar/dispatch.go`, `cmd/shachar/admission_cmd.go`, `cmd/shachar/argv.go`, `cmd/shachar/main.go`
  - **Acceptance:** `shachar bench {init,validate,plan,run,report,compare,snapshot}` wired offline/cwd-relative with `shachar.bench.*/v1` JSON schemas and exit codes `0`/`1`/`2`; `run` refuses (exit `2`) without `--approve-model-run`; `TestAdmissionRootUsageListsEverySubcommand` and CLI contract tests pass.

- [ ] **T7. Author Lotan's initial golden dataset (`.agents/benchmarks/golden/`) and wire `go:bench:validate` CI gate**
  - **Owner:** `mid-engineer`
  - **Depends on:** T6
  - **Files:** `.agents/benchmarks/golden/bench.toml`, `.agents/benchmarks/golden/tasks/*.toml`, `.agents/benchmarks/golden/fixtures/**/*`, `.config/mise/conf.d/go.toml`, `.github/workflows/ci.yml`
  - **Acceptance:** 12 tasks across `context`, `skill`, `persona`, and `cross-surface` (9 micro-tasks + 3 pinned repo-worktree tasks) pass `mise run go:bench:validate` offline; `go:bench:validate` runs in `.github/workflows/ci.yml`.

## Phase 4: Hub Proto, Relay & Read-Only Benchmarks UI

- [ ] **T8. Add additive Hub protobuf messages and client/server read-only benchmark relay**
  - **Owner:** `mid-engineer`
  - **Depends on:** T4, T5
  - **Files:** `proto/shachar/hub/v1/hub.proto`, `internal/hubclient/bench.go`, `internal/hubclient/dispatch.go`, `internal/hubserver/bench.go`, `internal/hubserver/http.go`, `internal/hubserver/bench_test.go`, `internal/hubclient/bench_test.go`
  - **Acceptance:** Additive `Request`/`Reply` benchmark messages obey no-64-bit-int rule and regenerate cleanly via `mise run go:generate`; `GET /api/v1/clients/{clientId}/benchmarks{,/runs/{runId},/compare}` relay to the connected client's snapshots + read-only `bench.sqlite`; older clients without support return clean `501`/unsupported without breaking other hub endpoints.

- [ ] **T9. Build read-only Hub UI Benchmarks tab with inline-SVG Pareto chart**
  - **Owner:** `mid-engineer`
  - **Depends on:** T8
  - **Files:** `internal/hubui/web/src/types.ts`, `internal/hubui/web/src/api.ts`, `internal/hubui/web/src/screens/RepoPage.tsx`, `internal/hubui/web/src/screens/Benchmarks.tsx`, `internal/hubui/web/src/screens/Benchmarks.test.tsx`, `internal/hubui/web/src/styles.css`
  - **Acceptance:** `Benchmarks` tab renders golden baselines, local run history, N-arm comparison table (with Wilson CI, `pass^k`, USD, KV-cache, Pareto badge), inline-SVG Pareto cost/pass-rate scatter plot, and candidate-vs-baseline diff selector; strictly read-only (zero run/mutate controls); `mise run hubui:test` and `mise run go:generate` pass.

## Phase 5: Documentation & OpenSpec Registry

- [ ] **T10. Update `AGENTS.md`, `openspec/specs/shachar/README.md`, and scheduler docs**
  - **Owner:** `technical-writer`
  - **Depends on:** T7, T9
  - **Files:** `AGENTS.md`, `openspec/specs/shachar/README.md`, `docs/scheduler-bench.md`
  - **Acceptance:** `AGENTS.md` lists `mise run go:bench:validate` while passing `shachar context audit`; `openspec/specs/shachar/README.md` registers `shachar/bench` and records the `cli` and `web` deltas; `docs/scheduler-bench.md` documents dataset authoring, ablation matrices, cost guardrails, and snapshotting.
