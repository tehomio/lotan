# Scheduler: agentic benchmark suite (`lotan bench`)

> Detailed reference linked from [`scheduler.md`](./scheduler.md), the canonical overview.

`lotan bench` measures whether the agentic surfaces a repository ships (its
`AGENTS.md` and `.agents/docs/` context files, its skills, and a task's persona
prompt) earn their cost. It runs the same golden tasks under an N-arm ablation
matrix, grades each trial with deterministic checks first, prices the usage, and
returns a `keep`, `revise`, `reject` or `run-more` verdict for the candidate
against the baseline. Everything except `bench run` is offline: no network, no
model call.

## Where the code lives

| Path | Role |
|---|---|
| `internal/cli/bench_cmd.go` | The `lotan bench` subcommands, flags, JSON documents and exit codes |
| `internal/bench/` | Dataset schema and offline validator (`manifest.go`), matrices (`matrix.go`), tier binding (`tierbind.go`), trial execution (`executor.go`), grading, Pareto and verdict (`grade.go`), reports (`report.go`), snapshots (`snapshot.go`), the SQLite store (`store.go`) and the scaffolder (`init.go`) |
| `internal/releasegolden/` | Two-tier Golden Bug-Bead Regression Suite engine (`RunTierA` deterministic replay, `SelectTierBSlice` / `RunTierB` sliced agentic replay, `ScaffoldTask`, `GraduateTask`) |
| `internal/evalcore/` | The shared engine: `AssignMatrixTrials`, `PiRunner`, `RunParallel`, the blinded `Judge`, Wilson and pass@k / pass^k statistics |
| `internal/pricing/` | The versioned USD-per-million-token table (`prices.toml`) |
| `.agents/benchmarks/golden/` | Lotan's own dataset: `bench.toml`, `tasks/`, `fixtures/`, `snapshots/` |
| `.agents/benchmarks/release-regression/` | Bug-bead regression dataset (`kind = "release-regression"`): one `tasks/<bead>.toml` with a `[regression]` table per escape, and for Tier A tasks a `fixtures/<bead>/replay.sh`. Each Tier A replay exits 0 only while its bug stays fixed; they run against every release candidate |
| `internal/hubserver/bench.go`, `internal/hubclient/bench.go`, `internal/hubui/web/src/screens/Benchmarks.tsx` | The read-only Hub view, see [Reading results in the Hub](#reading-results-in-the-hub) |

The mise task `mise run go:bench:validate` runs `lotan bench validate` over
the golden and the release-regression datasets and is a CI gate. It depends on `go:generate`.

## Commands

Dataset paths resolve against the working directory. `<path>` is a dataset
directory, or a repository root that holds the default dataset
(`.agents/benchmarks/golden/`). `--json` may come before `bench` (`lotan --json bench ...`) or after the action.

| Command | Purpose | Model calls | Exit |
|---|---|---|---|
| `lotan bench init [<dir>] [--force]` | Scaffold a valid starter dataset: `bench.toml`, one micro task with its fixture, an empty `snapshots/` | none | 0 written, 2 usage or refusal |
| `lotan bench validate [<path>]` | Check the manifest, matrices, every task, fixture paths, pinned commits, rubric digests, committed snapshots and `prices.toml` | none | 0 valid, 1 issues, 2 bad path |
| `lotan bench plan [<path>]` | Show the counterbalanced trial schedule, arms, the resolved model and the trial count | none | 0, 1 invalid dataset |
| `lotan bench run [<path>] --approve-model-run` | Execute the matrix inside the OS trial sandbox, grade it, store the run in `bench.sqlite` (`--unsafe-no-sandbox` opts out) | **yes** | 0 `keep`, 1 `reject`/`revise`/`run-more` or invalid dataset, 2 refusal |
| `lotan bench report [<run-id>]` | Render a run or snapshot: `harness_version`, arms, per-surface breakdown, Pareto flags, verdict | none | 0 |
| `lotan bench compare <base> <head> [--allow-version-mismatch]` | Diff two runs or snapshots: deltas, paired sign-test p-value, verdict | none | 0 `keep`, 1 `reject`/`revise`/`run-more`, 2 refusal |
| `lotan bench snapshot <run-id>` | Export a compact `lotan.bench.snapshot/v1` file | none | 0 |

`report` and `compare` accept a stored run id or a committed snapshot id (or a
snapshot file). With no run id, `report` uses the latest stored run.
`compare` refuses with exit `2` when the two sides differ in `dataset_version`
(naming both versions); pass `--allow-version-mismatch` to compare across
dataset revisions with a warning on stderr and in the output/JSON.

## Dataset authoring

A dataset is a directory:

```text
.agents/benchmarks/golden/
  bench.toml          # manifest: version, default matrix, repeats, guardrails, custom matrices
  tasks/<id>.toml     # one file per task
  fixtures/<id>/...   # self-contained micro-task files (optional per task)
  snapshots/<id>.json # committed compact baselines
```

Start a new dataset with `lotan bench init <dir>`, then run `lotan bench validate <dir>`
until it reports `valid`.

### `bench.toml`

```toml
schema_version = 1                               # must be 1
dataset_id = "lotan-golden"                      # lowercase letters, digits, '.', '_', '-'; starts with a lowercase letter or digit
dataset_version = "2026.12.2"                    # required, free text
kind = "golden"                                  # optional: "" | "golden" | "release-regression"
default_matrix = "ablation-4"                    # built-in, or a [[matrices]] name in this file
default_repeats = 3                              # >= 1
default_judge_model = "anthropic/claude-sonnet-5-6" # optional judge model for rubric tasks

[guardrails]                                     # all optional; defaults shown
max_usd_delta_pct = 25.0                         # >= 0
max_token_tax_pct = 30.0                         # >= 0
min_cache_hit_ratio = 0.25                       # within [0, 1]
min_pass_pow_k_delta = 0.0
max_sign_test_p = 0.10                           # within (0, 1]; 1.0 disables the significance gate
```

Custom matrices are declared with `[[matrices]]` and `[[matrices.arms]]`; see
[Ablation matrices](#ablation-matrices). The name `ablation-4` cannot be redeclared.

### `tasks/<id>.toml`

```toml
id = "ctx-01-fake-go-file"         # unique; same pattern as the dataset id; must equal the file name
title = "Put the test fake in a fake*.go file per AGENTS.md"
surface = "context"                # context | skill | persona | cross-surface
tier = "micro"                     # micro | repo-worktree
prompt = """The task the agent is given."""
timeout_s = 180                    # 1..3600

[fixture]                          # micro: dir only; repo-worktree: ref only
dir = "fixtures/ctx-01-fake-go-file"

[persona]                          # required when surface = "persona"; optional otherwise
name = "mid-engineer"              # needs .lotan/personas/<name>.md in the repository

[regression]                       # optional (required when bench.toml kind = "release-regression")
bead_id = "lotan-ymbx"             # confirmed bug bead id
commit_sha = ""                    # optional 40-char lowercase hex SHA (provenance on micro tasks)
escaped_version = "v0.14.7"        # required version in which the bug escaped
regression_tier = "deterministic"  # deterministic (Tier A) | agentic (Tier B)
status = "active"                  # active | graduated
graduated_test = ""                # required non-empty when status = "graduated"
components = ["hubsupervisor"]     # optional subsystem tags for Tier B slicing
risk_weight = 5                    # 1..10 (default 5)
created_at = "2026-12-22T00:00:00Z" # optional RFC3339 timestamp
replay_command = ["fixtures/lotan-ymbx/replay.sh"] # required for deterministic tier; dataset-relative file

[expect.outcome]                   # what the agent produced
contains = []
not_contains = []
regex = []
[[expect.outcome.code_graders]]    # deterministic checks run in the work directory
id = "go-test"
command = ["go", "test", "-count=1", "./..."]
timeout_s = 120

[expect.process]                   # how it got there (from the transcript)
tool_not_called = ["write"]        # optional; skill_read = true is skipped on arms without skills
max_turns = 20
max_tool_errors = 0

[expect.style]
not_contains = []
max_output_chars = 2000

[expect.efficiency]                # cost and speed ceilings
max_tokens = 80000
max_wall_ms = 300000
min_cache_hit_ratio = 0.20

[expect.rubric]                    # optional blinded LLM judge
pass_threshold = 0.75
digest = "..."                     # optional pin; validate fails if the criteria drift
[[expect.rubric.criteria]]
id = "convention-adherence"
pillar = "outcome"                 # outcome | process | style | efficiency
description = "..."
weight = 1.0                       # > 0
```

Rules `validate` enforces:

- A task needs at least one `[expect.*]` table, a non-empty title and prompt, and a
  `timeout_s` within 1 to 3600. Every regex must compile.
- **Surfaces:** `context`, `skill`, `persona` and `cross-surface` are the only values. A
  `persona` task must have a `[persona]` table. Task ids are unique.
- **`micro` tasks** may set `fixture.dir` only. It is a relative path inside the
  dataset, must exist, must be a directory, and must not resolve (through a symlink)
  outside the dataset.
- **`repo-worktree` tasks** may set `fixture.ref` only. It must be a lowercase
  40-character commit SHA, and in a repository it must exist as a commit. Each trial
  extracts that commit's tree with `git archive` into a fresh single-commit repository
  (its `HEAD` is the fixture, so `git diff HEAD` works, but the host's history,
  objects, refs and remotes are absent), so pin a commit that stays
  reachable (the golden `repo-01` task keeps its pin reachable with a durable tag,
  `bench/lotan-golden/repo-01-pricing-base`, as explained in its file).
- **Code graders** need a command with a program name and a `timeout_s` within 1 to
  3600. Graders receive no provider API keys.
- **Rubrics** need at least one criterion, each with a description and a weight
  above zero. A `digest` must equal the rubric's computed digest.
- **Snapshots** in `snapshots/` must carry the `lotan.bench.snapshot/v1` schema, a
  `snapshot_id` equal to the file name, and the manifest's `dataset_id`. A file over
  1 MiB is refused.

### Writing a good task

- Make the outcome checkable by a grader or by `contains`/`regex`, and use a rubric
  only for judgments a grader cannot make. Rubric tasks cost an extra judge call per
  valid trial.
- Keep a task to one surface. A `cross-surface` task is for work that needs more
  than one, such as the golden repository tasks.
- Keep fixtures small. Every arm copies them into its own `0700` scratch directory.
- Write graders as behaviour checks, for example `go test` on the package the task
  touches, in line with [Testing Policy](./testing.md).

## Ablation matrices

A matrix is an ordered list of arms. Each arm says which surfaces the harness sees:

| Arm | Context (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.agents/docs/`) | Skills (`.agents/skills/`, `.lotan/skills/`) | Persona (task's `[persona]` prompt) |
|---|---|---|---|
| `bare` | stripped | none | none |
| `context-only` | mounted, context discovery on | none | none |
| `skills-only` | stripped | mounted | none |
| `full-baseline` | mounted | mounted | mounted |
| `candidate` (only with `--candidate <dir>`) | mounted, overlay applied | mounted, overlay applied | mounted, overlay applied |

- **`ablation-4`** is the built-in default: `bare`, `context-only`, `skills-only`,
  `full-baseline`. It is the default for every dataset whose `default_matrix` is
  unset or names it.
- **Candidate overlay.** `--candidate <dir>` appends a `candidate` arm that mounts
  every surface and applies the directory over them. Overlay files replace the host
  files at the same path, and an overlay skill replaces the host skill of the same
  name. Use it to test a proposed change to `AGENTS.md`, a skill or a persona
  without committing it. The overlay directory is not validated against the
  dataset, so it can live anywhere the operator can read.
- **Custom matrices** live in `bench.toml`:

  ```toml
  [[matrices]]
  name = "context-vs-bare"
  [[matrices.arms]]
  name = "bare"
  [[matrices.arms]]
  name = "context-only"
  context = true
  ```

  An arm has a `name` (lowercase letters, digits, `.`, `_`, `-`, unique in the matrix), and
  booleans `context`, `skills` and `persona`, plus an optional `overlay` directory. A
  matrix needs at least two arms. Pass a matrix file with `--matrix path/to/file.toml`
  (its top level is `name` plus `[[arms]]`), or a name from `bench.toml` with
  `--matrix <name>`.
- **`--arms a,b`** keeps the named arms, in matrix order. Use it to rerun a subset
  without editing the matrix.

### Counterbalancing and blinding

`evalcore.AssignMatrixTrials` builds one block per `(task, repeat)`. Each block holds
exactly one trial per arm, under an opaque trial id. Blocks are shuffled with a
cryptographically seeded generator, and the arm order rotates cyclically from block
to block, so no arm always runs first. Blinded judging sees only the judge request:
never the arm name, usage or grader output.

`lotan bench plan` prints the schedule, so you can check the trial count before
spending anything. Trials = tasks × repeats × arms.

### Verdict pairing

The run verdict pairs two arms of one run:

- **Head** is the `candidate` arm when present, otherwise the last arm of the matrix.
- **Base** is `full-baseline` when it is present and not the head, otherwise the first arm.

With `ablation-4` and no candidate, the verdict asks whether the full surface set
beats the bare harness.

`compare` does not pair arms. It judges one shared arm of `<head>` against the same
arm of `<base>`: `candidate` when both sides have it, else `full-baseline`, else the
first arm (alphabetically) both sides share. Arms present on only one side are listed,
not judged. Its sign test runs over that arm's per-task pass-rate changes.

## Running a model

`lotan bench run` is the only command that spends money. It refuses (exit 2)
before reading the dataset unless `--approve-model-run` is passed. Run `plan` first.

```sh
lotan bench plan --tier balanced --repeats 3
lotan bench run --approve-model-run --tier balanced --repeats 3 --parallel 4
```

- **Binding.** `--tier <name>` binds the model through the tier ladder (see
  [the tier ladder in Agent tooling](./agent-tooling.md#15-persona-sdlc-roster)), optionally narrowed by `--provider`. `--model
  <provider>/<model>` overrides the tier. The judge resolves in order:
  `--judge-model`, then `bench.toml`'s `default_judge_model`, then the bound model.
- **Preflight & sandbox.** Immediately after `--approve-model-run` and dataset
  validation, `bench run` preflights the runner before spending any model calls:
  it resolves `pi` and any `mise` shims once to concrete binaries (including
  script interpreters such as `node`), records `harness_version` from
  `pi --version`, probes the OS trial sandbox (`bwrap` on Linux, `sandbox-exec`
  on macOS), and resolves every required code-grader tool across the dataset.
  If the sandbox is unavailable or any required grader tool is missing, the
  command refuses with exit `2`. Pass `--unsafe-no-sandbox` (also accepted by
  `skill eval run`, `persona eval run`, and `context eval run`) to opt out of
  OS sandboxing in environments without `bwrap`/user namespaces or `sandbox-exec`.
- **Keys.** The provider's standard variable is read from the environment
  (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`), or the variable named by
  `--api-key-env`. When `--api-key-env` is unset and the standard variable is empty,
  trials fall back to the local Pi login (`~/.pi/agent/auth.json` or
  `PI_CODING_AGENT_DIR/auth.json`) if present; otherwise the run is refused. An
  explicit `--api-key-env` that is unset or empty always refuses. Keys and OAuth
  tokens go only to the harness, never to code graders, and are masked as `***` in
  transcripts, errors and the store.
- **Parallelism.** `--parallel` is 1 to 8 (default 4). Checkout, agent execution and
  grading run in parallel; trials share no git state.
- **Timeouts.** Each task's `timeout_s` applies unless `--timeout <duration>`
  overrides it for the run.
- **Harness.** `--pi <path>` selects the `pi` executable. The v1 runner is `pi`.

### Cost guardrails

Pass `--max-cost-usd <USD>` on `lotan bench run` for a fail-closed absolute USD
spend cap (halting unstarted trials and refusing unpriced models once the cap is
reached). In addition, cost is controlled in three ways:

1. **Shape the spend before the run.** Fewer arms (`--arms`), fewer repeats
   (`--repeats`), fewer or cheaper tasks, a lower `--parallel`, and a tighter
   `timeout_s` and `[expect.efficiency].max_tokens` on each task all cap what a run
   can cost. `plan` gives the trial count.
2. **Judge what the run cost.** A candidate verdict compares the head arm to the base
   arm on per-task-median cost (the mean over tasks of each task's median trial) and
   breaches a verdict when the candidate costs more than the baseline. An ablation
   verdict (a head arm other than `candidate`) reports the same deltas but enforces no
   cost guardrail:
   - `max_usd_delta_pct`: USD per trial may rise by at most this percentage. It applies
     when both arms are priced (by `internal/pricing`, else by the harness-reported
     cost); then `max_token_tax_pct` is reported but not enforced.
   - `max_token_tax_pct`: when either arm is unpriced, tokens per trial may rise by at
     most this percentage.
   - `min_cache_hit_ratio`: the head arm's mean KV-cache hit ratio
     (`CacheRead / (Input + CacheRead + CacheWrite)`) must stay at or above this
     floor whenever cache telemetry is present (`cache_known = true`, including
     a true `0.0` hit ratio). It applies in both modes.
3. **Refuse on an empty return.** A candidate that raises cost with no pass-rate lift
   returns `reject`, and any incomplete trial returns `run-more`.

Price rows live in the embedded `internal/pricing/prices.toml`. `validate` loads
the embedded table, so a broken edit fails the offline gate. `bench run` overlays
`~/.lotan/prices.toml` and `<repo>/prices.toml` via
`pricing.LoadPricesWithOverrides` (refusing with exit `2` if an override file is
malformed) and falls back to Pi's per-message `Usage.CostUSD` for unpriced or
tiered models (such as `claude-haiku-5-5`).

Trials are graded with `evalcore.PillarPass`: quality pillars (`outcome`,
`process`, `style`) determine `pass_rate`, while `[expect.efficiency]` limits
are tracked separately as `efficiency_pass_rate`. `skill_read = true` is checked
only on arms that mount skills (skipped on `bare` and `context-only`).

### Verdicts

Precedence, highest first; the verdict is mutually exclusive:

| Verdict | When | Exit |
|---|---|---|
| `run-more` | Any compared arm has an invalid, timed-out or missing trial; a pass-rate change whose sign-test p exceeds `max_sign_test_p` (with no guardrail breach on a negative one); or no difference observed between the arms | 1 |
| `reject` | `pass^k` delta below `min_pass_pow_k_delta`; a significant negative pass-rate lift, or an insignificant one with a cost or cache breach; zero lift with a cost tax (candidate mode) or a cache breach | 1 |
| `revise` | Positive lift, but a cost or cache guardrail is breached, whatever its significance; the breach is listed in `verdict_reason` | 1 |
| `keep` | A significant positive lift within every guardrail, or zero lift at lower cost (a Pareto improvement) | 0 |

The verdict follows the arms' aggregate change: the pass-rate and `pass^k` deltas, the
cost change and the guardrails. The exact sign test over paired `(task, repeat)` blocks
(per-task changes for `compare`) gates a pass-rate change: it is significant when its p
is at most `max_sign_test_p`, always at `1.0`.

Reports also show per-arm pass rate with a 95% Wilson interval, `pass@k` and
`pass^k` at `k = repeats`, mean tokens and USD, per-task-median USD, cost per pass, the efficiency pass rate, mean wall time, cache hit ratio and
the Pareto flag. An arm is Pareto-optimal when no other arm has both a pass rate at
least as high and a cost (per-task-median USD, else mean USD, else tokens) at most as high, with one of the two strictly better.

## Snapshotting

A snapshot is the committed, reviewable record of one run.

```sh
lotan bench snapshot <run-id>                 # writes snapshots/<run-id>.json
lotan bench snapshot <run-id> --name baseline-2026-12 --force
```

- **Output.** `--out <dir>` (default `<dataset>/snapshots`), `--name` for the id and
  file stem (default: the run id), `--force` to overwrite. The output is deterministic
  JSON with a fixed key order, so a re-export of the same run is byte-identical and
  git diffs stay small.
- **Contents.** Schema `lotan.bench.snapshot/v1` with dataset id and version, git
  SHA, harness and its version, model, tier, matrix, repeats, per-arm summary metrics and Pareto
  flags, per-task per-arm pass rates and metrics, and the verdict.
- **Excluded.** Raw model transcripts, grader stdout and stderr, API keys, and host
  filesystem paths. A snapshot contains no content that a model or a grader produced.
- **Limits.** Export refuses a snapshot over 64 KiB. Reads accept up to 1 MiB.
- **Use.** `validate` checks every committed snapshot. `compare` and `report` accept a
  snapshot id as a baseline, so a branch can be measured against a committed baseline
  with `lotan bench compare <baseline-id> <run-id>`. Snapshots of different datasets
  are refused.

The golden dataset (`dataset_version = "2026.12.2"`, 16 tasks) ships with its
committed `baseline-2026-12` snapshot (`2026.12.1`) under
`snapshots/baseline-2026-12.json`. Legacy snapshots remain readable and can be
compared against `2026.12.2` runs with
`lotan bench compare --allow-version-mismatch baseline-2026-12 <run-id>`.

## Reading results in the Hub

The Hub dashboard's **Benchmarks** repository tab
([Hub dashboard](./scheduler-web.md)) is read-only. The loop's client reads the
repository's committed snapshots and opens its `bench.sqlite` read-only. The hub
relays three `GET` routes under `/api/v1/clients/{clientId}/benchmarks`: the list, one
run or snapshot, and `compare`. The tab shows baselines and run history with
verdict badges, the arm table, an inline-SVG Pareto chart and a diff view. It has no
run or mutation controls. The arm table and chart show median USD per trial, cost per
pass and the efficiency pass rate, and the run header names the harness version. Runs
recorded before those fields existed show mean cost and `—` instead. The chart plots
median cost only when every arm has one, like the Pareto marking. When a compare is
refused because the two entries use different dataset versions, the diff view offers
an opt-in **Compare across dataset versions** retry
(`compare?allow_version_mismatch=true`) and shows the returned warning above the
verdict. A client that predates the benchmark messages answers
`ERROR_CODE_UNSUPPORTED`; the relay returns it as HTTP 501, and the tab shows that
`unsupported` error inline. No upgrade hint is shown. The other tabs keep working.

## Storage and safety

- **Store.** Runs are written to `<state_dir>/bench.sqlite`, in a `0700` state
  directory, with the file created `0600` in WAL mode. `lotan config --paths` prints
  the effective state directory. Reads for `report` and `compare` open the store
  read-only.
- **Scratch.** Every trial runs in a single-commit `git archive` checkout (for
  `repo-worktree` tasks) or a copy of its fixture, inside a `0700` temporary directory
  that is removed even when the trial fails. Archive entries and symlinks never
  resolve outside the checkout, and `StripPaths` never escapes it. Every trial gets a
  scratch `GOCACHE` and the host module cache read-only (`GOPROXY=off`).
- **OS sandbox.** `pi` and every code grader run fail-closed inside `bwrap` (Linux)
  or an inline `sandbox-exec` Seatbelt profile (macOS): only the scratch directory
  is writable, only the OS directories, the resolved toolchain install roots and
  `GOMODCACHE` are readable outside it, and the real `$HOME` and the host
  repository are unreadable. Code graders also run without network. Where the
  sandbox is missing or cannot start (for example, unprivileged user namespaces
  are disabled), the run refuses with exit `2` before any model call unless
  `--unsafe-no-sandbox` is explicitly passed. Tools are resolved once to their
  concrete binaries, so a `mise` shim is never run under the trial's private
  `HOME`, and `pi --version` is recorded as `harness_version`. Invalid-trial
  stderr tails are persisted in `bench.sqlite` (`bench_trials.error`) but never
  exported to snapshots.
- **Isolation.** Every trial runs `pi` in JSON mode with `--no-session --no-extensions
  --no-mcp --no-skills --no-prompt-templates --no-themes --no-approve --offline`, and
  skills arrive only as explicit `--skill` paths. `--no-context-files` is dropped only
  for arms that mount context files. Only the arm's own surfaces are mounted.

## Golden Bug-Bead Regression Suite (`.agents/benchmarks/release-regression/`)

Confirmed escaped release defects live in `.agents/benchmarks/release-regression/`, a sibling dataset validated alongside `.agents/benchmarks/golden/` by `mise run go:bench:validate` with zero changes to `lotan.bench.*/v1` schemas or `bench.sqlite` schema v1:

- **Additive metadata:** `bench.toml` sets `kind = "release-regression"` and each task carries a `[regression]` table (`bead_id`, `escaped_version`, `regression_tier = "deterministic" | "agentic"`, `status = "active" | "graduated"`, `graduated_test`, `components`, `risk_weight`, `created_at`, and dataset-relative `replay_command` for Tier A). `bench.Validate` rejects missing required fields and requires a non-empty `graduated_test` whenever `status = "graduated"`.
- **Tier A (Deterministic Replay, zero LLM, every RC, `<= 5m`):** `lotan release golden run --tier deterministic --rc-bin <lotan> --rc-server-bin <lotan-server>` executes every active deterministic task in an isolated temp workdir with scrubbed environment and fails closed on any non-zero replay or code-grader exit.
- **Tier B (Agentic Replay, sliced on RC / full suite nightly):** `lotan release golden run --tier agentic --approve-model-run [--max-tasks 8] [--max-cost-usd 5.0]` refuses exit `2` without `--approve-model-run`, ranks active agentic tasks deterministically by risk weight, changed-file component match, and recency, and enforces fail-closed `--max-cost-usd` via `bench.Execute`. The nightly `nightly_golden_tier_b` job in `.github/workflows/nightly_tests.yml` runs the full suite (`--max-tasks 0 --repeats 3 --max-cost-usd 15.0`) when `LOTAN_RC_LLM_API_KEY` is configured and skips cleanly with a notice otherwise.
- **Auto-scaffold & graduation:** `lotan release golden scaffold --bead <id> --escaped <ver> --tier deterministic|agentic --title <t>` creates and validates a new regression entry (invoked from `lotan-defect-retro` / `lotan-defect-fix`). Once a permanent fast unit or Tier-1 integration test protects the bug, `lotan release golden graduate --task <id> --test <symbol>` marks it `graduated` so it stays validated for traceability while skipping RC runtime budgets.

## Related

- [Release pipeline & RC qualification](./scheduler-release-pipeline.md)
- [Scheduler reference](./scheduler.md) — overview and the detailed references
- [Hub dashboard](./scheduler-web.md) — the Benchmarks tab
- [Agent tooling](./agent-tooling.md#15-persona-sdlc-roster) — personas, skills and the tier ladder the suite exercises
- [Testing policy](./testing.md)
