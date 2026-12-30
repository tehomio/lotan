# lotan/cli/suites Specification

## Purpose
Standards, authoring, verification, benchmark, tier-resolution, and billing/fallback CLI suites: `lotan skill`, `context`, `standards`, `spec`, `bench`, `tiers`, `fallback`, and tier/billing reporting in `verify` and `status`.

## Requirements
### Requirement: Status, verify and tick state the billing mode

The read-only commands SHALL state the resolved billing mode, the value of `[usage] mode` after configuration loading, with exactly the literals `api` and `subscription`. `lotan status` SHALL print `billing: api` or `billing: subscription` as the first line of its text output, and `status --json` SHALL carry the key `billing_mode` with the same value. The tick report document that `tick --json` prints SHALL carry the key `billing_mode` with the same value, placed directly after `owns`; because the conductor nests that document under `report` in a domain's `reports.jsonl` stream, every stream entry for a successful tick SHALL carry it too. The tick text report SHALL be unchanged. `lotan verify` SHALL print the same `billing:` line as the last line of its text output when the repository configuration loads, and no billing line when it does not; the line SHALL be informational and SHALL never change the exit status, and the `verify --json` document SHALL gain no key.

#### Scenario: Status in API mode

- **WHEN** the local configuration layer sets `[usage] mode = "api"` and the operator runs `lotan status`
- **THEN** the first line of the output is `billing: api`, and `lotan --json status` carries `"billing_mode": "api"`

#### Scenario: Status with the key omitted

- **WHEN** no configuration layer sets `[usage] mode`
- **THEN** `lotan status` prints `billing: subscription` and `status --json` carries `"billing_mode": "subscription"`

#### Scenario: Tick report carries the billing mode

- **WHEN** a tick runs with `[usage] mode = "api"` and its report is printed with `tick --json`
- **THEN** the document carries `"billing_mode": "api"` directly after `owns`, and the same key appears under `report` in the conductor's `reports.jsonl` entry for that tick

#### Scenario: Verify states the mode without affecting its exit

- **WHEN** the configuration sets `[usage] mode = "api"` and an installed asset differs from the payload
- **THEN** `lotan verify` prints `billing: api` as its last text line and exits with the same drift status it would without the line, and `verify --json` carries no `billing_mode` key

#### Scenario: Verify without a loadable configuration

- **WHEN** `lotan verify` runs where no repository configuration can be loaded
- **THEN** it prints no billing line and exits as it would have before this change

### Requirement: Status states the usage role

In subscription billing mode `lotan status` SHALL print exactly one usage-role line directly after the `billing:` line, and `status --json` SHALL carry the same facts under the key `usage_role`. Status SHALL read the role only from the user-wide usage-writer record (`~/.lotan/usage-writer`, read through `usagewriter.ReadRecord`): it SHALL never take or probe the usage lease, never open `usage.lock` and never write the record, so a status probe cannot block a writer takeover. When the record holds this repository's key the line SHALL be `usage: writer`; when it holds another repository's key the line SHALL be `usage: follower (writer repo <key>)` with the record's 64-hex key; when the record is absent or invalid the line SHALL be `usage: follower (no writer record)`, status SHALL still exit 0, and it SHALL print no path and nothing on stderr for it. The JSON value SHALL be an object with `role` (`writer` or `follower`) and `writer_repo` (the record's key, omitted when there is no valid record). The line reports the record, which names the last lease holder and can be stale after that writer exits. In API billing mode status SHALL read no record and SHALL print no usage-role line and no `usage_role` key.

#### Scenario: This repository holds the record

- **WHEN** the billing mode is subscription and the usage-writer record holds this repository's key
- **THEN** the second line of `lotan status` is `usage: writer`, and `status --json` carries `"usage_role": {"role": "writer", "writer_repo": "<this repository's key>"}`

#### Scenario: Another repository holds the record

- **WHEN** the billing mode is subscription and the record holds another repository's key
- **THEN** the second line is `usage: follower (writer repo <that key>)`, and `status --json` carries `role` `follower` with that `writer_repo`

#### Scenario: No usable record

- **WHEN** the billing mode is subscription and the record is absent, or is not a private regular file holding one 64-lowercase-hex key
- **THEN** the second line is `usage: follower (no writer record)`, `status --json` carries `role` `follower` with no `writer_repo`, status exits 0 and writes nothing to stderr

#### Scenario: Status never takes the lease

- **WHEN** `lotan status` runs in subscription mode under a home with no `usage.lock`
- **THEN** it creates no `usage.lock` and leaves the record unchanged

#### Scenario: API mode shows no usage role

- **WHEN** the configuration sets `[usage] mode = "api"` and a record exists
- **THEN** `lotan status` prints no `usage:` line and `status --json` carries no `usage_role` key

### Requirement: verify and status print the tier binding table

`lotan verify` inside a repository and `lotan status` SHALL print the same tier binding table, built by one function: one row per persona of the ladder, giving its tier and, per provider, `model / effort`. The row of a persona whose tier is the top tier SHALL mark it `(top)`. Every persona of the ladder has a tier, so the tier binding table has no legacy row. `lotan verify` outside a repository SHALL print no table.

#### Scenario: The top tier is marked

- **WHEN** the ladder assigns `principal-architect` the tier `frontier` and `[top_tier] tier` resolves to `frontier`
- **THEN** `lotan status` prints a `tiers: top tier frontier` line and the `principal-architect` row reads `frontier (top)` followed by each provider's `model / effort`

#### Scenario: A persona without a tier is legacy

- **WHEN** one persona of the persona set has no `[personas.<persona>]` entry in any layer
- **THEN** no row reads `legacy`: the ladder fails to load, so `lotan verify` reports a `tiers: error:` line naming the persona and exits 1, and `lotan status` fails with that configuration error

### Requirement: The tier binding table in JSON and on load failure

With `--json` both SHALL carry the table as a `tiers` object holding `top_tier` and one `personas` entry per persona with its `tier`, `top` flag and `bindings`. A checkout whose ladder holds no persona SHALL print no table and carry no `tiers` key. A ladder or top tier that fails to load SHALL make `lotan verify` report one `tiers: error:` line and a `tiers.error` string and exit 1, and SHALL make `lotan status` fail with that configuration error.

#### Scenario: A broken ladder fails verify and status

- **WHEN** the repo override names a tier that no layer defines
- **THEN** `lotan verify` prints one `tiers: error:` line and exits 1, and `lotan status` exits non-zero with the configuration error naming the file

### Requirement: verify consults the harness catalog only for providers in use

`lotan verify` in the repository scope SHALL run `pi --list-models` at most once, and only when some persona with a tier is bound on a provider in use. A provider is in use when the ladder binds it and `[usage] auth_keys` names it; a provider is logged in when the catalog lists at least one model for it.

#### Scenario: No tiered persona on a provider in use

- **WHEN** no persona with a tier is bound on a provider that `[usage] auth_keys` names
- **THEN** `lotan verify` does not run `pi --list-models`

### Requirement: verify refuses tier model ids absent from the harness catalog

For a logged-in provider in use, a binding of a persona with a tier whose model id the catalog does not list SHALL be refused: verify prints one `refused:` line naming persona, tier, provider and model, and exits 1.

#### Scenario: An unknown model id is refused

- **WHEN** the repo override binds tier `capable` on `anthropic` to a model id the catalog does not list, and `anthropic` is logged in and named in `[usage] auth_keys`
- **THEN** `lotan verify` prints `refused: persona <persona> tier capable provider anthropic: model <id> is not in the harness catalog` for each persona of that tier and exits 1

### Requirement: verify reports providers it cannot check as unverified

A provider in use that is not logged in SHALL be reported `unverified` and never refused; a missing or failing `pi` SHALL report every provider in use `unverified`. No other command and no CI job SHALL run `pi --list-models` except through `lotan verify`. CI adds no direct catalog call or setup. Tests that install the embedded payload and run repository verify can reach verify's bounded probe when `pi` is on PATH; there, `unverified` is non-gating and a refusal fails the test.

#### Scenario: A provider without a login is unverified

- **WHEN** `openai-codex` is named in `[usage] auth_keys` and bound by the ladder but the catalog lists no model for it
- **THEN** `lotan verify` prints `unverified: provider openai-codex is in use but not logged in to pi`, refuses nothing for it, and its exit status does not depend on it

#### Scenario: No pi on PATH

- **WHEN** no `pi` executable is on PATH
- **THEN** `lotan verify` reports every provider in use `unverified` and its exit status does not depend on the tier check

### Requirement: verify reports effort clamped by pi

When the harness catalog shows that a bound model does not support thinking and the binding's effort is not `off`, `lotan verify` SHALL report the binding `clamped` with one `clamped:` line naming persona, tier, provider, model and effort, and SHALL NOT refuse it or change its exit status. Because the catalog shows only whether a model supports thinking, a reduction from one supported effort level to a lower one on a thinking-capable model SHALL NOT be reported.

#### Scenario: Effort on a model without thinking is clamped

- **WHEN** a logged-in provider in use binds a model whose catalog row shows thinking `no`, with effort `high`
- **THEN** `lotan verify` prints a `clamped:` line for that binding and exits 0 when nothing else fails

### Requirement: `lotan context` lifecycle subcommand family

`lotan` SHALL provide an offline, cwd-relative `context` subcommand family (`lint`, `standards`, `audit`, `test`, and `eval {prepare,run,score,calibrate}`) with `--json` output tagged `lotan.context.<action>/v1` and exit codes `0` (clean or warnings only), `1` (error finding or failed test), and `2` (usage error, invalid overlay, or refusal).

#### Scenario: Standalone repository audit succeeds without `.agents/docs/`

- **WHEN** `lotan context audit <repo> --json` runs on a repository containing `AGENTS.md` and no `.agents/docs/`
- **THEN** it audits `AGENTS.md` and any sibling harness entrypoints, emits a `lotan.context.audit/v1` document, and exits `0` when no error findings exist

#### Scenario: Cross-suite always-loaded budget roll-up excludes hidden skills

- **WHEN** `lotan context audit <repo> --json` runs on a repository containing `AGENTS.md`, passively advertised skills/personas, and skills with `disable-model-invocation: true`
- **THEN** the `budget_rollup` reports per-surface bytes (`entrypoints`, `skills`, `personas`, `total`) counting only passively advertised skills and personas and excluding hidden skills

#### Scenario: Overlay cannot relax locked context invariants

- **WHEN** `.agents/context-standards.toml` attempts to suppress or relax a `locked = true` rule or limit
- **THEN** `lotan context audit` refuses the overlay and exits `2`

#### Scenario: Broken progressive-disclosure link fails audit

- **WHEN** `AGENTS.md` or a file under `.agents/docs/` links to a missing relative target under `docs/` or `openspec/`
- **THEN** `lotan context audit` reports an error finding naming the file and target and exits `1`

### Requirement: `lotan standards` cross-suite integrity and staleness subcommand family

`lotan` SHALL provide an offline `standards` subcommand family (`status` and `check`) backed by the shared compiled research registry (`internal/researchstd`) across all four embedded domain suites (`skill`, `persona`, `context`, and `spec`), emitting `lotan.standards.<action>/v1` JSON when `--json` is passed.

#### Scenario: `lotan standards check` verifies cross-suite citation integrity

- **WHEN** `lotan standards check --json` runs
- **THEN** it verifies that every rule across `skill`, `persona`, `context`, and `spec` standards cites an active source in the shared registry and that no active source is orphaned, exiting `0` when valid and `1` on any integrity violation

#### Scenario: `lotan standards status` reports review freshness and domain coverage

- **WHEN** `lotan standards status --stale-days 180 --json` runs
- **THEN** it reports each source's `id`, `reviewed_at`, `status`, citing rule counts per domain (`skill`, `persona`, `context`, `spec`), and staleness flag, and exits `0`

### Requirement: Fallback management subcommand
The `lotan` CLI SHALL provide a `fallback` subcommand with verbs `status` (default when omitted), `on`, `off`, and `clear` (alias of `off`), supporting `--note TEXT` (on `on`) and global `--json`. `lotan fallback on` SHALL persist a manual latch in `~/.lotan/agy-fallback.json`; `lotan fallback off` and `lotan fallback clear` SHALL clear any active auto or manual latch; `lotan fallback status` SHALL report effective state, config mode, `agy` availability, latch source/reason/timestamps, and recent 429 count without mutating state.

#### Scenario: Manual toggle persists across invocations
- **WHEN** an operator runs `lotan fallback on --note "monthly limit"` followed by `lotan --json fallback status`
- **THEN** `status` exits `0` and reports `active: true`, `source: "manual"`, and `note: "monthly limit"`

#### Scenario: Clear removes an auto or manual latch
- **WHEN** `~/.lotan/agy-fallback.json` holds an active auto-latch and an operator runs `lotan fallback clear`
- **THEN** the command exits `0` and subsequent `lotan --json fallback status` reports `active: false`

### Requirement: Status reports active agy fallback
`lotan status` and `lotan --json status` SHALL include an `agy fallback:` line (text) and an `agy_fallback` object (JSON) in subscription billing mode whenever `google-ai-ultra` fallback is active or forced, and SHALL omit both when fallback is inactive or in API billing mode.

#### Scenario: Status shows active fallback
- **WHEN** `google-ai-ultra` fallback is active in subscription mode and an operator runs `lotan --json status`
- **THEN** the JSON output contains `agy_fallback` with `active: true`, `source`, and `reason`, and text output includes an `agy fallback:` line

#### Scenario: Status omits fallback when inactive
- **WHEN** `google-ai-ultra` fallback is inactive and `agy_fallback` is `"auto"`
- **THEN** `lotan status` text and JSON outputs omit `agy_fallback`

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

`lotan skill eval prepare` SHALL support `--all`, repeatable `--filter <glob>`, and `--affected <git-ref>` (with `--root`, default `.`), leaving `--skill` unchanged. Conflicting selectors or `--baseline`/`--cases` in corpus mode SHALL exit `2`. `--affected` SHALL expand to edited skills, parent routers of hidden sub-skills, and all advertised skills on frontmatter/template changes. When `origin/main` resolves to a commit other than the `--affected` ref, `--affected` SHALL keep only the skills that are also affected relative to `origin/main`: content identical to `origin/main` is never re-evaluated, whatever the PR's base branch; when `origin/main` does not resolve the selection SHALL stay unnarrowed. `suite.json` SHALL record `main_ref`, `main_commit` and `excluded_identical_to_main`, plus `commit` (the source root's `HEAD`) and `dirty`. An `--affected` selection whose every `--filter` matches a corpus skill but that resolves to no skill SHALL exit `0` with a suite holding `skills: []` and zero totals; every other empty selection (`--all`, `--filter` alone, or an `--affected` `--filter` matching no corpus skill) SHALL exit `2`. Corpus `prepare` SHALL write `0700` `suite.json` (`lotan.skill.eval.suite/v1`) with frozen `plan_sha256` and sibling catalogs. Corpus `prepare` SHALL stage, per skill, the newest earlier passing result with an identical reuse key, copied under `reused/<name>/` and recorded as the entry's `reuse_candidate` (digests, reuse key, source suite, source commit), from the evidence store plus repeatable `--reuse-from <suite-dir>` or, by default, every `.lotan/eval-runs/*/` suite; the fresh child plan SHALL always be staged too. Corpus `prepare` SHALL also publish every verifiable, known-identity result of those source suites to the evidence store, best effort. `--no-reuse` SHALL stage no candidate, skip the evidence store and force a full run.

#### Scenario: Corpus prepare refuses conflicting or unmatched selectors
- **WHEN** `lotan skill eval prepare --skill .lotan/skills/lotan-drain.md --all`, `lotan skill eval prepare --filter "no-such-skill-*"`, or `lotan skill eval prepare --affected HEAD --filter "no-such-skill-*"` runs
- **THEN** the command exits `2`, writes no plan directory, and explains the refusal on stderr

#### Scenario: `--affected` expands blast radius for hidden sub-skills and description edits
- **WHEN** a hidden skill `lotan-supervisor-vault` changes relative to `origin/main` and `lotan skill eval prepare --affected origin/main --json` runs
- **THEN** the prepared `lotan.skill.eval.suite/v1` plan includes both `lotan-supervisor-vault` and its parent router `lotan-supervisor`
- **AND** when an advertised skill's frontmatter description changes relative to `origin/main`, the prepared suite includes all advertised skills with their sibling catalogs

#### Scenario: `--affected` never re-evaluates content identical to `origin/main`
- **WHEN** a PR branch merges `main` into an epic branch and `lotan skill eval prepare --affected <epic>` runs
- **THEN** the skills that came unchanged from `origin/main` are left out and listed in `excluded_identical_to_main`, and a skill changed only on the PR branch is selected

#### Scenario: An `--affected` selection with no differing skill is a passing no-op
- **WHEN** `lotan skill eval prepare --affected HEAD` runs on a clean checkout
- **THEN** it exits `0` with a suite holding `skills: []`, `lotan skill eval run --plan <suite-dir> --approve-model-run` exits `0` with zero trials and no model call (exit `2` without `--approve-model-run`), and `lotan skill eval score --plan <suite-dir>` reports `passed: true` with `skills: 0` and exits `0`

### Requirement: `lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims

`lotan skill eval run` SHALL auto-detect `plan.json` vs. `suite.json`, require `--approve-model-run` first (exit `2`), and accept `--parallel N` (`1..8`, default `1`) and `--max-cost-usd F`. Before creating `records/` or calling any model, `run` SHALL estimate the dollar cost of the trials and rubric judgments it will execute (reused skills count `$0`; `--judge-only` counts `0` trials and prices judgments with the resolved judge model) from the evidence store along the cold-start ladder `skill-history` -> `model-history` -> `token-history` (repriced for the target model) -> `price-floor` (staged prompt, skill and catalog bytes/4 plus a minimal output floor, emitting a multi-turn warning) -> `unknown` (only when the model is unknown or unpriced, emitting a runtime-only cap warning), SHALL refuse with exit `2` without writing `records/` or calling a model when `--max-cost-usd > 0` and the known estimate exceeds `--max-cost-usd`, and SHALL report `estimated_cost_usd` (omitted when zero/unknown) and `estimate_basis` in the summary. Under `--max-cost-usd > 0`, `run` SHALL track USD spend via `internal/pricing` with Pi fallback, fail closed on unpriced calls, cancel unstarted work at cap (`budget_exceeded: true`), and exit `1`. Fixture `bin` dirs SHALL prepend to trial `PATH` only (refusing `bin/pi`). For a suite, `run` SHALL compute the run identity after preflight (`--model` or, when omitted, the harness's effective default model resolved offline at preflight; judge model; harness version; eval runner version; sandbox mode; timeout; Pi flags; credential source by name) and SHALL reuse a staged candidate only when its copy re-verifies and the identity that produced it equals this run's identity field by field with no unknown field (if the default model cannot be resolved unambiguously, `model` stays empty and nothing is reused); every other skill SHALL run all of its cases, and reused skills SHALL run no trial and spend nothing against the cap. `run` SHALL write `skills/<name>/run.json` (`lotan.skill.eval.run-manifest/v1`: identity and the SHA-256 of every record and judgment file) for every run skill and the suite `run.json` (`lotan.skill.eval.suite.run-manifest/v1`: identity and each skill's `run` or `reused` decision), including after a budget stop or invalid trials, and SHALL refuse (exit `2`) a suite that has already run. An empty `--affected` suite SHALL be a no-op: no preflight, price table or model call, exit `0`.

#### Scenario: `eval run` refuses before starting when the estimate exceeds `--max-cost-usd`
- **WHEN** `lotan skill eval run --plan <suite-dir> --approve-model-run --max-cost-usd 1` estimates a cost above `1` USD from evidence-store history or the staged-bytes price floor
- **THEN** it exits `2` naming the estimate and `--max-cost-usd` in stderr, creates no `records/` directory, and invokes no model

#### Scenario: `eval run` stops on `--max-cost-usd` and marks the run incomplete
- **WHEN** `lotan skill eval run --plan <suite-dir> --approve-model-run --parallel 4 --max-cost-usd 0.01` reaches cumulative spend `>= 0.01` USD after a completed trial
- **THEN** no further trials start, the summary reports `budget_exceeded: true`, `eval run` exits `1`, and `lotan skill eval score --plan <suite-dir>` reports unstarted trials as `missing` and exits `1`

#### Scenario: `eval run` refuses without `--approve-model-run` in corpus mode
- **WHEN** `lotan skill eval run --plan <suite-dir>` runs without `--approve-model-run`
- **THEN** it exits `2` and executes zero trials

#### Scenario: `eval run` reuses only under the same run identity
- **WHEN** a suite staged a reuse candidate for every skill and `lotan skill eval run --plan <suite-dir> --approve-model-run` runs with another `--model`, a changed or unresolvable default model, another runner or harness version, or an unstamped dev build
- **THEN** no skill is reused and every skill runs all of its cases; with the same identity (explicit `--model` or matching resolved default model) every staged skill is reused and no trial runs

### Requirement: `lotan skill eval run` enforces an epic eval budget

`lotan skill eval run` SHALL accept `--bead <id>` (defaulting to `$LOTAN_RUN`; validated as a bead/run ID, empty disables the gate). After `--max-cost-usd` pre-run checks pass and only when at least one trial or judgment will run, `run` SHALL resolve the bead's nearest epic (the bead itself when it is an epic) via `internal/evalbudget`. When no epic resolves, behavior SHALL be unchanged. When an epic resolves without `eval_budget_usd`, `run` SHALL record a hold before execution and settle actual spend after execution (including after a budget stop or error) without enforcing a cap. When the epic has a budget and the estimate is known and exceeds remaining budget (or remaining is `<= 0`), `run` SHALL ask one admin-only question (`approve`/`decline`) in the `$LOTAN_RUN` journal naming the epic, spent, held, budget, estimate and suite and wait with context cancellation; `"approve"` SHALL record an `approve` entry and raise remaining budget, while any other answer, cancellation, or an absent `$LOTAN_RUN` journal SHALL exit `2` before creating `records/` or calling any model, naming the numbers and `lotan skill eval budget --epic <id> --set <usd>` (with no self-approval flag). Within budget (or after approval), `run` SHALL record a `hold`, tighten the runtime cap to `min(--max-cost-usd, remaining)`, settle the hold with actual `CostUSD` on exit, and include `epic_budget` (`epic`, `budget_usd`, `spent_usd`, `remaining_usd`) in JSON and text output. `lotan skill eval budget --epic <id> [--set <usd>] [--json]` SHALL report the epic's budget status (`lotan.skill.eval.budget/v1`), optionally set `eval_budget_usd` (finite, `>= 0`), exit `2` on invalid values or non-epic IDs, and refuse `--set` under `$LOTAN_QA_PROBE`.

#### Scenario: Over-budget `eval run` asks an admin-only question and respects approve, decline, and missing journal
- **WHEN** epic `E` has budget `$10`, spent `$8`, and child bead `B` runs `lotan skill eval run` with an estimate of `$5`
- **THEN** with `$LOTAN_RUN=B`, `run` writes one admin-only question in `B`'s journal; an admin `"approve"` answer runs the suite, records `approve`, `hold`, and `settle` entries on `E`, and reports `epic_budget` in JSON and text output; a `"decline"` answer exits `2` with no trials run, no `records/` created, and no hold left open
- **AND** without `$LOTAN_RUN`, `run` exits `2` naming `lotan skill eval budget --epic E --set <usd>` without writing a question or running any trial

#### Scenario: Within-budget `eval run` tracks spend across beads and tightens the runtime cap
- **WHEN** child beads under epic `E` run `lotan skill eval run` within `E`'s remaining budget
- **THEN** no question is asked, each run records `hold` and `settle` with actual spend so later beads see the reduced remaining budget, and the runtime spend stop fires at `E`'s remaining budget even when `--max-cost-usd` is larger

#### Scenario: `lotan skill eval budget` sets and reports epic budget and refuses non-epics and QA probes
- **WHEN** `lotan skill eval budget --epic E --set 40 --json` and `lotan skill eval budget --epic E --json` run
- **THEN** both report budget `40` and the ledger sums, a non-epic ID exits `2`, and `--set` under `$LOTAN_QA_PROBE` is refused fail-closed

### Requirement: `lotan skill eval score` aggregates suite verdicts and enforces tamper checks

`lotan skill eval score` SHALL auto-detect suite plans (`suite.json`), verify every child `plan_sha256` (exiting `2` on tamper), score each child blind, and emit `lotan.skill.eval.suite.score/v1`. `provider_refused` and `waived` trial counts SHALL be reported apart from `invalid` and `missing`. On a single plan, `score` SHALL exit `1` when any trial is `invalid`, `missing`, or an unwaived `provider-refused` trial, and exit `0` when all `provider-refused` trials carry verified waivers with `0` invalid and `0` missing trials. A suite SHALL pass (exit `0`, `passed: true`) only when every child has `0` invalid trials, `0` missing trials, `0` unwaived `provider-refused` trials, non-waived `with_skill` pass rate `1.0` (or, when all `with_skill` trials are waived `provider-refused`, at least one waived trial with no failing case), and a non-`reject` verdict; otherwise `score` SHALL exit `1`. Any tampered waiver under a plan (invalid schema, case-digest or record-SHA-256 mismatch against the record or run manifest, wrong status, missing run manifest, or invalid metadata) or tampered `reused/<name>/waivers/` (altered, deleted, or planted relative to `waivers_sha256`) SHALL exit `2`. A skill the suite `run.json` marks `reused` SHALL be scored from `reused/<name>/` only after the same tamper checks as fresh trials plus its `reuse_candidate` digests (including `waivers_sha256`), every record and judgment digest in its run manifest (none extra), its arm and catalog snapshots, and its reuse key against both `suite.json` and the fresh child (which must hold no records); any failure SHALL exit `2`. A producing run identity that differs from the suite run's identity or has an unknown field (such as an empty `model`), or any fresh trial whose observed `provider/model` differs from the reused evidence's observed `provider/model`, SHALL fail that skill with reason `reuse-identity-mismatch`. Each result SHALL carry `evidence` (`source`: `run` or `reused`, `suite`, `commit`, `completed_at`), naming the source suite and commit for a reused skill, and the report SHALL list `run_skills` and `reused_skills`. An empty `--affected` suite SHALL pass with `skills: 0`.

#### Scenario: `eval score` fails on any failing behavioral trial or tampered suite
- **WHEN** any skill in a suite plan has `with_skill` pass rate `< 1.0`, any invalid/missing/unwaived provider-refused trial, or a `reject` verdict
- **THEN** `lotan skill eval score --plan <suite-dir> --json` emits `lotan.skill.eval.suite.score/v1` with `passed: false` and exits `1`
- **AND** if a child `plan.json`, a trial record, or a waiver's binding fields (`case_digest`, `record_sha256`, `status`) are altered after `prepare`/`run`/`waive`, `score` refuses the suite and exits `2`

#### Scenario: `eval score` marks reused skills and refuses tampered reused evidence
- **WHEN** a suite reused an earlier passing result for every unchanged skill and ran the changed one
- **THEN** `lotan skill eval score --plan <suite-dir> --json` passes, marks each result `evidence.source` `run` or `reused` with the source suite and commit, and lists `run_skills` and `reused_skills`
- **AND** if a record or waiver under `reused/<name>/` is edited after `run`, `score` refuses the suite and exits `2`

### Requirement: `lotan skill eval` reuses verified passing per-skill results

Corpus skill evals SHALL reuse a skill's earlier result only when everything that can change it is identical and only when that result passed. The reuse key (`lotan.skill.eval.reuse-key/v1`) SHALL hash the skill's name, kind and visibility; both arms' snapshots with exec bits (`SKILL.md` body and frontmatter, references, fixtures and graders); the `inputs/` the trial sandbox exposes, including fixture `bin/` shims; the frozen case and rubric digests; the repeats and trial counts; and the effective trial catalog as a sorted list of each member's name, description and visibility, so a sibling's description, visibility or catalog membership change invalidates the skill while a sibling's body change does not. Only a result that scored a pass with `0` invalid, `0` missing, and `0` unwaived `provider-refused` trials SHALL be reusable; a failed, invalid, unwaived provider-refused, partial or budget-stopped result never is, and a failed skill SHALL rerun all of its cases, never only the failing case. A human-waived passing result SHALL be reusable under identical reuse key and run identity: `waivers/` SHALL be copied alongside evidence, `waivers_sha256` SHALL be pinned on the reuse candidate and verified on `score` (exit `2` on tamper), and `score` SHALL keep `provider_refused`, `waived`, and each waived trial's waiver metadata visible in the reused report. Any doubt SHALL mean the skill runs again: a missing or unparsable record or manifest, a digest mismatch, an unknown harness or runner version (a dev build without a clean VCS revision), an unresolvable default model, mixed or unknown observed models, or any identity difference. A reused skill counts only through `score`. `--no-reuse` forces a full run, and the `--max-cost-usd` cap is unchanged and applies to the fresh work only.

Verified evidence SHALL outlive the suite and worktree that produced it in a durable evidence store at `<git-common-dir>/lotan/eval-evidence/` (resolved with `git rev-parse --path-format=absolute --git-common-dir` from `--root` at `prepare` and from `--plan`, else the working directory, at `run`), or `<private root>/eval-evidence/` outside git, created `0700` with `0600`/`0700` files. Each entry SHALL live at `skills/<name>/<reuse-key>/<identity-digest>/` and hold exactly the copied child plan evidence. A suite `run` (not `--judge-only`) SHALL publish every run skill whose run manifest verifies and whose identity is known, passing or not, by writing a sibling temporary copy and renaming it into place; a newer result SHALL replace an older one of the same kind, a pass SHALL replace a non-pass, a non-passing result SHALL never replace a passing entry, losing a concurrent publish SHALL be success, and a publish failure SHALL be a warning, never a run error. `prepare` SHALL consider store entries alongside its reuse sources with the same candidate checks and provenance; a tampered or unreadable entry SHALL silently not be a candidate, and `run` SHALL still require an identical run identity.

#### Scenario: One changed skill among several reruns alone
- **WHEN** one skill's body changes after a passing suite and `prepare --all` (or `--affected`), `run` and `score` follow
- **THEN** only that skill runs; every other skill is reused with the earlier suite and commit as its evidence, and the suite passes

#### Scenario: A changed advertised description reruns every advertised skill
- **WHEN** an advertised skill's frontmatter description changes after a passing suite
- **THEN** every advertised skill (each carries it in its catalog) runs again and none of them is reused

#### Scenario: Failed or tampered evidence is never reused
- **WHEN** an earlier suite's skill failed a case, had an invalid or unwaived provider-refused trial, was budget-stopped, or had its record or waiver edited after the run
- **THEN** a later `prepare` stages no candidate for it and the later run executes all of its cases

#### Scenario: Evidence survives the removal of the worktree that produced it
- **WHEN** a passing suite ran in one worktree of a repository, that worktree is removed, and `prepare --all` runs in another worktree with identical skill content and no `--reuse-from`
- **THEN** every skill is staged from the evidence store, a `run` with the same identity runs no trial, and `score` passes with each skill's evidence naming the removed worktree's suite and commit

#### Scenario: Human-waived passing skill is reused with pinned waivers digest
- **WHEN** an earlier suite's skill passed with a verified human waiver on a `provider-refused` trial and a later suite runs under the identical reuse key and run identity
- **THEN** the skill is reused with `0` fresh trials, `waivers_sha256` is verified by `score`, and the reused score report surfaces `provider_refused`, `waived`, and the trial's waiver metadata
- **AND** if `reused/<name>/waivers/` is edited, deleted, or planted after `run`, `score` refuses the suite and exits `2`

### Requirement: `lotan skill eval` records provider safety refusals and accepts tamper-checked human waivers

When a trial's final assistant message ends with a provider safety refusal (`rawStopReason: "refusal"` or `stopReason: "refusal"`), `lotan skill eval run` SHALL classify the trial as `provider-refused` (distinct from `invalid`) with masked, bounded `refusal_reason`, SHALL NOT retry or judge it, and SHALL report `provider_refused` separately from `invalid` in both JSON and text output. `lotan skill eval waive --plan <dir> (--trial <id> | --case <id> [--skill <name>]) --reason <text> [--by <name>] [--json]` SHALL auto-detect single plans vs. suites, default `--by` to the current OS user, write tamper-checked `waivers/<trial>.json` (`lotan.skill.eval.waiver/v1`) pinned to the frozen case digest and run-manifest record SHA-256, and emit `lotan.skill.eval.waive/v1` with `--json`. `waive` SHALL refuse (exit `2`) when `$LOTAN_RUN` is set (worker panes may not waive), when targeting a non-`provider-refused` trial, duplicate waiver, missing/invalid reason or actor (including control characters), reused suite skill, or missing/tampered plan, run manifest, record, or waiver.

#### Scenario: Provider safety refusal is recorded without retry and fails score until waived
- **WHEN** `lotan skill eval run --plan <dir> --approve-model-run` executes a trial whose final assistant message has `stopReason: "error"` and `rawStopReason: "refusal"`
- **THEN** `run` records the trial once as `provider-refused` (not `invalid`), prints the provider-refused count, and exits `1`
- **AND** `lotan skill eval score --plan <dir>` reports `provider_refused > 0`, `waived: 0`, and exits `1`

#### Scenario: Human operator waives a provider-refused trial on a single plan and suite
- **WHEN** a human operator outside a worker pane (`$LOTAN_RUN` unset) runs `lotan skill eval waive --plan <dir> --trial <id> --reason <text> --json` on a single plan or `lotan skill eval waive --plan <suite-dir> --skill <name> --case <id> --reason <text> --json` on a suite
- **THEN** `waive` exits `0`, emits `lotan.skill.eval.waive/v1` with `--by` defaulting to the current OS user, writes `waivers/<trial>.json`, and a subsequent `lotan skill eval score --plan <dir>` excludes the waived trial from pass-rate denominators and exits `0`

#### Scenario: Waive refuses worker panes, non-refused trials, and tampered waivers
- **WHEN** `lotan skill eval waive` runs with `$LOTAN_RUN` set, targets a non-`provider-refused` trial, repeats an existing waiver, or a recorded waiver or its underlying record is tampered with before `score`
- **THEN** `waive` (or `score` on tamper) exits `2` with an explanation on stderr and writes no invalid waiver

### Requirement: `lotan fallback status` reports `effective_reason` when an active latch is ineffective
Whenever fallback is active or forced (`active || forced`) and `effective` is `false`, `lotan fallback status` SHALL include `effective_reason` in JSON (and a parenthetical explanation on the `effective: false (...)` text line) using one of: `api-billing-mode`, `policy-off`, `outside-repo-unconfigured`, `provider-unconfigured`, or `agy-unavailable`. When `effective` is `true` or fallback is neither active nor forced, `effective_reason` SHALL be omitted.

#### Scenario: Fallback status outside a repository explains why active latch is not effective
- **WHEN** `~/.lotan/agy-fallback.json` holds an active latch and `lotan --json fallback status` runs in `~` (outside any git repository) where user-level config omits `google-ai-ultra` from `[usage] auth_keys`
- **THEN** the command exits `0`, emits `active: true`, `effective: false`, and `effective_reason: "outside-repo-unconfigured"`, and text output renders `effective: false` with a parenthetical advising `--repo <target>`

#### Scenario: Missing `agy` binary reports `agy-unavailable`
- **WHEN** fallback is active in a configured subscription-mode repository without `agy` on `PATH` and `lotan --json fallback status` runs
- **THEN** the command exits `0` and emits `effective: false` with `effective_reason: "agy-unavailable"`

### Requirement: `lotan spec check` enforces cross-language bidirectional spec-to-test traceability

`lotan` SHALL expose offline `spec check` with `--diff-base`, `--all`, `--require-every-spec`, `--spec-glob`, repeatable `--test-glob`, `--waiver-file`, and `--json`. CLI overrides SHALL take precedence over `[spec_tests]`; disabled `[spec_tests]` without strict or override flags SHALL skip cleanly (exit `0`). Duplicate `### Requirement:` titles in one file SHALL emit `duplicate-requirement` (exit `1`). Output SHALL use `lotan.spec.check/v1`, exiting `0` clean, `1` findings, or `2` error.

#### Scenario: `lotan spec check` passes on covered requirements and fails on uncovered or dangling references

- **WHEN** a repository enables `[spec_tests]` and adds a new `### Requirement:` without a matching `@spec-ref:`, Go `itest.Register` `SpecRef`, or justified waiver
- **THEN** `lotan spec check --diff-base origin/main --json` emits `lotan.spec.check/v1` naming the `uncovered-requirement` finding and exits `1`
- **AND** once a matching `@spec-ref:` or `SpecRef` is added, `lotan spec check --diff-base origin/main --json` exits `0`

#### Scenario: Disabled `[spec_tests]` skips cleanly

- **WHEN** `lotan spec check --json` runs in a repository whose resolved `[spec_tests] enabled` is `false` without `--all` or `--require-every-spec`
- **THEN** it emits `lotan.spec.check/v1` with `enabled: false`, `skipped: true`, and exits `0`

#### Scenario: Standalone CLI overrides run `lotan spec check` without `.agents/lifecycle.toml`

- **WHEN** `lotan spec check --spec-glob 'openspec/specs/**/spec.md' --test-glob 'tests/**/*.py' --all --json` runs in a repository without `[spec_tests]` enabled
- **THEN** it executes bidirectional traceability against the supplied globs and emits `lotan.spec.check/v1` without requiring `.agents/lifecycle.toml`

#### Scenario: Duplicate requirement titles in one spec file fail closed

- **WHEN** a canonical spec file defines two `### Requirement:` headings with the same normalized title
- **THEN** `lotan spec check --json` reports a `duplicate-requirement` error finding naming the file and line and exits `1`

### Requirement: `lotan spec` standards, lint, audit, and export-checker subcommands

`lotan` SHALL expose offline `spec standards`, `spec lint`, `spec audit`, and `spec export-checker` subcommands alongside `spec check`, installing no telemetry and exiting `0` when clean (or warnings only), `1` on error findings or checker drift, and `2` on usage, invalid overlay, or operational errors.

#### Scenario: `lotan spec standards` and `audit` inspect specifications against resolved standards

- **WHEN** `lotan spec standards --json` and `lotan spec audit --rubric --json <path>` run against a repository
- **THEN** `standards` emits `lotan.spec.standards/v1` with hydrated `researchstd` sources and resolved limits, rules, and waiver categories
- **AND** `audit` emits `lotan.spec.audit/v1` with machine findings, counts, and rubric criteria, exiting `1` on any error finding

#### Scenario: `lotan spec export-checker` scaffolds and drift-checks the standalone Python script

- **WHEN** `lotan spec export-checker --init-config --json` runs in a repository
- **THEN** it writes the embedded zero-dependency Python checker to `scripts/spec_check.py` (refusing overwrite without `--force`) and writes `openspec/spec-check.toml` without modifying `.github/`
- **AND** `lotan spec export-checker --check` exits `0` when the exported file matches the bundled script and `1` when missing or modified

### Requirement: Offline `lotan tiers resolve` resolves the detected scope's ladder

`lotan [--repo TARGET] [--json] tiers resolve [--agy] [--family F] [--provider P] [--json] <persona>` SHALL be offline and read-only, and SHALL resolve the scope's layered ladder (lotan/tiers) with the user overlay personas. It SHALL never read `.agents/overlay/`. It SHALL exit `2` on invalid usage (including `--user`) and `1` on lookup or validation errors, enforce tier floors, and emit `lotan.tiers.resolve/v1`.

#### Scenario: A consumer worktree resolves from the user core plus its committed override

- **WHEN** `lotan tiers resolve --agy mid-engineer --json` runs in a linked worktree of a consumer repository that has no `.lotan/` and has a branch-local `.agents/agy-tiers.toml`
- **THEN** it exits `0` with `target: "agy"` and the binding from `~/.lotan/user-assets` layered with the worktree override

#### Scenario: A committed overlay persona is not resolvable

- **WHEN** the checkout carries `.agents/overlay/overlay.toml` declaring persona `wt-specialist`, and no user overlay declares it
- **THEN** `lotan tiers resolve wt-specialist` exits `1`, naming an unknown persona

#### Scenario: Conflicting flags exit with usage code 2

- **WHEN** an operator invokes `lotan tiers resolve --agy --provider anthropic mid-engineer` or `lotan tiers resolve --family gemini mid-engineer`
- **THEN** the command exits `2` with a usage diagnostic on stderr

### Requirement: Eval runner `--unsafe-no-sandbox` escape hatch
`lotan bench run`, `lotan skill eval run`, `lotan persona eval run`, and `lotan context eval run` SHALL enforce OS-level trial sandboxing (`bwrap` on Linux, `sandbox-exec` on macOS) fail-closed by default and SHALL accept `--unsafe-no-sandbox` to explicitly opt out when running in environments without OS sandbox support.

#### Scenario: Eval run refuses when OS sandbox is unavailable unless `--unsafe-no-sandbox` is passed
- **GIVEN** an environment where `bwrap` (Linux) or `sandbox-exec` (macOS) is absent or cannot create a sandbox
- **WHEN** an operator invokes `lotan bench run --approve-model-run` (or `skill|persona|context eval run --approve-model-run`) without `--unsafe-no-sandbox`
- **THEN** the command MUST refuse before spending any model calls, name the unavailable sandbox capability and `--unsafe-no-sandbox` in stderr, and exit `2`;
- **AND WHEN** `--unsafe-no-sandbox` is explicitly passed
- **THEN** the command MUST execute trials unsandboxed inside the `0700` scratch directory.

### Requirement: `lotan bench compare` accepts `--allow-version-mismatch`
`lotan bench compare <base> <head>` SHALL refuse with exit `2` when `base` and `head` differ in `dataset_version`, and SHALL accept `--allow-version-mismatch` to proceed with a visible warning on stderr and in the comparison output.

#### Scenario: Version-mismatched compare exits 2 by default and warns when overridden
- **GIVEN** two snapshots or runs for the same `dataset_id` whose `dataset_version` values differ
- **WHEN** `lotan bench compare <base> <head>` runs without `--allow-version-mismatch`
- **THEN** it MUST exit `2` with an error naming both versions and `--allow-version-mismatch`;
- **AND WHEN** `lotan bench compare --allow-version-mismatch <base> <head>` runs
- **THEN** it MUST emit a version-mismatch warning on stderr and include the warning in the comparison output and `lotan.bench.compare/v1` JSON.
