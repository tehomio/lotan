# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: `lotan skill test --require-evals` enforces per-skill eval presence and mode coverage

`lotan skill test` SHALL accept `--require-evals` (default `false`). When false, existing behavior, JSON (`lotan.skill.test/v1`), and exit codes stay unchanged. When true, each skill SHALL have a valid `evals/evals.json` matching its name, non-empty assertions on `loaded` cases, `trigger` + `anti-trigger` + `loaded` for advertised skills, and `loaded` with zero `trigger` cases for hidden skills. Violations SHALL exit `1`.

#### Scenario: Missing evals fails only when `--require-evals` is set
- **WHEN** a skill package has no `evals/evals.json` and passes structural audit
- **THEN** `lotan skill test <path>` exits `0`
- **AND** `lotan skill test --require-evals <path>` reports `missing required evals/evals.json` and exits `1`

#### Scenario: Advertised skill missing required mode fails completeness
- **WHEN** an advertised skill's `evals/evals.json` declares `trigger` and `loaded` cases but no `anti-trigger` case
- **THEN** `lotan skill test --require-evals <path>` reports the missing `anti-trigger` mode and exits `1`

#### Scenario: Hidden skill declaring a trigger case fails completeness
- **WHEN** a hidden skill (`disable-model-invocation: true`) declares a `trigger` case in `evals/evals.json`
- **THEN** `lotan skill test --require-evals <path>` reports the forbidden `trigger` case and exits `1`

### Requirement: `lotan skill test --require-evals` enforces parent-router delegation in corpus mode

In `owned corpus` mode with `--require-evals`, `lotan skill test` SHALL require every hidden skill with a parent advertised router (matched by `<router>-` prefix or direct `./<hidden>.md` link) to be covered by at least one delegation case in that router's `evals/evals.json`. Standalone hidden skills with no parent router SHALL NOT require a router delegation case. Violations SHALL exit `1`.

#### Scenario: Missing router delegation fails corpus completeness
- **WHEN** a hidden skill with a parent advertised router has no delegation case referencing it in that router's `evals/evals.json`
- **THEN** `lotan skill test --require-evals <repo>` reports the missing delegation coverage and exits `1`

#### Scenario: Standalone hidden skill without parent router passes with loaded coverage
- **WHEN** a hidden skill with no parent router (such as `lotan-frontier-research-update`) declares valid `loaded` cases with behavioral assertions and zero `trigger` cases
- **THEN** `lotan skill test --require-evals <repo>` does not require a router-delegation case for it

### Requirement: `lotan skill eval prepare` supports corpus selection and blast-radius expansion

`lotan skill eval prepare` SHALL support `--all`, repeatable `--filter <glob>`, and `--affected <git-ref>` (with `--root`, default `.`), leaving `--skill` unchanged. Conflicting selectors or `--baseline`/`--cases` in corpus mode SHALL exit `2`. `--affected` SHALL expand to edited skills, parent routers of hidden sub-skills, and all advertised skills on frontmatter or template changes. Corpus `prepare` SHALL write a `0700` `suite.json` (`lotan.skill.eval.suite/v1`) with frozen `plan_sha256` and sibling catalogs.

#### Scenario: Corpus prepare refuses conflicting or unmatched selectors
- **WHEN** `lotan skill eval prepare --skill .lotan/skills/lotan-drain.md --all` or `lotan skill eval prepare --filter "no-such-skill-*"` runs
- **THEN** the command exits `2`, writes no plan directory, and explains the refusal on stderr

#### Scenario: `--affected` expands blast radius for hidden sub-skills and description edits
- **WHEN** a hidden skill `lotan-supervisor-vault` changes relative to `origin/main` and `lotan skill eval prepare --affected origin/main --json` runs
- **THEN** the prepared `lotan.skill.eval.suite/v1` plan includes both `lotan-supervisor-vault` and its parent router `lotan-supervisor`
- **AND** when an advertised skill's frontmatter description changes relative to `origin/main`, the prepared suite includes all advertised skills with their sibling catalogs

### Requirement: `lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims

`lotan skill eval run` SHALL auto-detect `plan.json` vs. `suite.json`, require `--approve-model-run` first (exit `2`), and accept `--parallel N` (`1..8`, default `1`) and `--max-cost-usd F`. Under `--max-cost-usd > 0`, `run` SHALL track USD spend via `internal/pricing` with Pi fallback, fail closed on unpriced calls, cancel unstarted work at cap (`budget_exceeded: true`), and exit `1`. Fixture `bin` dirs SHALL prepend to trial `PATH` only (refusing `bin/pi`).

#### Scenario: `eval run` stops on `--max-cost-usd` and marks the run incomplete
- **WHEN** `lotan skill eval run --plan <suite-dir> --approve-model-run --parallel 4 --max-cost-usd 0.01` reaches cumulative spend `>= 0.01` USD after a completed trial
- **THEN** no further trials start, the summary reports `budget_exceeded: true`, `eval run` exits `1`, and `lotan skill eval score --plan <suite-dir>` reports unstarted trials as `missing` and exits `1`

#### Scenario: `eval run` refuses without `--approve-model-run` in corpus mode
- **WHEN** `lotan skill eval run --plan <suite-dir>` runs without `--approve-model-run`
- **THEN** it exits `2` and executes zero trials

### Requirement: `lotan skill eval score` aggregates suite verdicts and enforces tamper checks

`lotan skill eval score` SHALL auto-detect suite plans (`suite.json`), verify every child `plan_sha256` (exiting `2` on tamper), score each child blind, and emit `lotan.skill.eval.suite.score/v1`. A suite SHALL pass (exit `0`, `passed: true`) only when every child has `0` invalid trials, `0` missing trials, `with_skill` pass rate `1.0`, and a non-`reject` verdict; otherwise `score` SHALL exit `1`.

#### Scenario: `eval score` fails on any failing behavioral trial or tampered suite
- **WHEN** any skill in a suite plan has `with_skill` pass rate `< 1.0`, any invalid/missing trial, or a `reject` verdict
- **THEN** `lotan skill eval score --plan <suite-dir> --json` emits `lotan.skill.eval.suite.score/v1` with `passed: false` and exits `1`
- **AND** if a child `plan.json` is altered after `prepare`, `score` refuses the suite and exits `2`
