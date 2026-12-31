# Agent Tooling

Reference for `lotan`'s harness-neutral personas, skills, workflows, formulas,
and generated adapters.

## Supported Layout

- `AGENTS.md` — standalone repository entrypoint.
- `.lotan/personas/*.md` — canonical neutral core persona definitions.
- `.lotan/skills/*.md`, `.lotan/workflows/*.md` — canonical single-agent and
  multi-agent runbooks.
- `.lotan/adapters/{adapter.toml,tiers.toml}` — adapter manifest and shipped
  4-tier capability ladder.
- `.beads/formulas/{shachar-,mol-shachar-}*.formula.toml` — core workflow DAG
  formulas.
- `.agents/agents/*.md`, `.agents/skills/shachar-*/SKILL.md`,
  `.agents/agy-agents/*.md` (with `.agents/agents.json`) — generated harness
  adapters kept in sync via `mise run go:adapters:render` and verified by
  `mise run go:adapters:check`. The agy agents moved from the retired
  gitignored `.lotan/agy-agents/`; `init`/`update` retire the old generated
  files.
- User and consumer scope (plain `lotan init` in any consumer repository or
  outside a repository): core suite at `~/.lotan/user-assets/`, formulas at
  `~/.beads/formulas/`, user render at `~/.lotan/user-assets/rendered/`,
  per-repository consumer render at `~/.lotan/repos/<hash>/rendered/`, and
  inlined persona agents at `~/.gemini/config/plugins/lotan/agents/agy-<name>.md`
  (agy, plus `agy-ovl-<h8>-<name>.md` for per-repository overlay personas) and
  `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md` (Pi), with repo-relative
  `.lotan/` references rewritten to absolute paths. Plain `lotan activate`
  outside a repository merges the user ladder's
  `subagents.{agentOverrides,agentOverridesByProvider,reviewerBindings}` into
  `$PI_CODING_AGENT_DIR/settings.json`; in a consumer repository it also
  re-renders `~/.lotan/repos/<hash>/rendered/.pi/settings.json`. The `--user`
  and `--stealth` flags were removed and exit `2`.
- `lotan tiers resolve [--agy] [--family F | --provider P] [--json]
  <persona>` — offline, read-only binding lookup over the detected scope's
  layered ladder (the reader `launch.mjs` calls). `--agy` reads
  `agy-tiers.toml` instead of `tiers.toml`. Layers compose core
  (`~/.lotan/user-assets/.lotan/adapters/` in consumer/user scope, or the
  checkout in `tehomio/lotan`), `~/.lotan/overlay/`, committed `.agents/`
  (inside a repository), and `~/.lotan/overlay/repos/<key>/` (inside a
  repository). Committed `.agents/overlay/` is never read. Exit `1` when the
  ladder cannot satisfy the request; exit `2` on usage errors (including removed
  `--user`/`--stealth`).

## 15-Persona SDLC Roster

The core neutral suite ships 14 personas under `.lotan/personas/` across four
capability tiers (`frontier`, `capable`, `balanced`, `efficient`) defined in
`.lotan/adapters/tiers.toml`. Consumer repositories may add domain-specific
overlay personas under `~/.lotan/overlay/repos/<key>/personas/` (for example, an
infrastructure seat) and override tier bindings in `~/.lotan/overlay/tiers.toml`,
`.agents/tiers.toml` or `~/.lotan/overlay/repos/<key>/tiers.toml`.

## Lifecycle authoring skills

Four skill families follow the same `*-author` router plus hidden siblings
shape, each under `.lotan/skills/`: `lotan-skill-*`, `lotan-persona-*`,
`lotan-context-*` and `lotan-spec-*`. Only the `*-author` router is passively
advertised; the siblings carry `disable-model-invocation: true` and load
through the router. Together with `lotan-frontier-research-update`, the payload ships 20 lifecycle
skills: four routers and 16 hidden skills.

The `lotan-spec-*` family covers OpenSpec behavioral specifications
(`openspec/specs/**/spec.md`) and spec-to-test traceability:

- `lotan-spec-author` (advertised router): placement gate (canonical spec vs
  `design.md` vs `docs/` vs `AGENTS.md`), dispatch to one sibling, then close
  the loop with `lotan spec audit <path>` and the active spec-to-test check.
- `lotan-spec-create`: write, split or restructure canonical specs from
  `lotan spec standards` (RFC 2119 obligations, EARS patterns, bold
  GIVEN/WHEN/THEN scenarios).
- `lotan-spec-audit`: judge specs against the versioned standards and grade the
  six rubric criteria with `lotan spec audit --rubric`, or the standalone
  `scripts/spec_check.py` when `lotan` is absent.
- `lotan-spec-enforce`: configure and run bidirectional traceability in
  Lotan-managed repositories (`[spec_tests]`, `lotan spec check`) or standalone
  ones (`lotan spec export-checker --init-config`, `python3
  scripts/spec_check.py`), binding tests or justifying waivers under the
  allowed categories. See
  [`testing.md`](./testing.md#spec-to-test-traceability-spec_tests-and-lotan-spec-check).

The user core also carries `.lotan/scripts/spec_check.py`, the standalone
checker that `lotan spec export-checker` writes into a repository.

## Skill test suite

Every owned skill and workflow (`.lotan/skills/<name>.md`,
`.lotan/workflows/<name>.md`) carries a behavioral suite beside its source in
`<name>/evals/evals.json` (cases, fixtures, deterministic code graders) and
`<name>/tests/` (grader and fixture-shim contract tests). Both directories are
authoring-only: `archive.IsSkillTestPath` keeps them out of `payload.tar.gz`
and `lotan verify` ignores them (see `docs/scheduler-payload.md`). The suite
has two tiers.

**Tier 1: offline, no model.** `mise run go:skills:lint` runs
`lotan skill audit` and `lotan skill test --require-evals` against the repo,
with the committed `.agents/skill-standards.toml` overlay promoting the
description, anti-trigger and resource-reachability rules to errors.
`--require-evals` (default off, so consumer and standalone runs and the
`lotan.skill.test/v1` JSON are unchanged) is the completeness gate:

- each skill has a valid `evals/evals.json` whose `skill` matches its name;
- `loaded` cases carry non-empty behavioral assertions;
- an advertised skill declares `trigger`, `anti-trigger` and `loaded` cases;
  a hidden skill (`disable-model-invocation: true`) declares `loaded` cases
  and no `trigger` case;
- in owned-corpus mode every hidden skill with a parent advertised router
  (`<router>-` prefix or a direct `./<hidden>.md` link) is covered by a
  delegation case in that router's evals. Standalone hidden skills need none.

**Tier 2: model-invoking corpus eval.** `lotan skill eval` runs the suites
against a real model, blinded and in isolated scratch directories:

```sh
lotan skill eval prepare --all                    # or --filter <glob> (repeatable), --affected <git-ref>
lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 25
lotan skill eval waive --plan <dir> (--trial <id> | --case <id> [--skill <name>]) --reason <text> [--by <name>] [--json]
lotan skill eval score --plan <dir> --json        # lotan.skill.eval.suite.score/v1
lotan skill eval budget --epic <id> [--set <usd>] [--json]
```

- `prepare` selects with `--all`, `--filter` or `--affected <git-ref>`
  (`--root` sets the repo; `--skill` still prepares a single skill). `--filter`
  narrows `--all` or `--affected`; `--all` with `--affected`, or `--skill`
  with any corpus selector, exits `2`. `--affected` expands to edited skills, the parent
  routers of edited hidden skills, and every advertised skill when a
  frontmatter description or adapter template changes. Content identical to
  `origin/main` is never re-evaluated, whatever the PR's base branch: when
  `origin/main` resolves to a commit other than the `--affected` ref, only
  skills also affected relative to `origin/main` are kept (the rest are listed
  in `excluded_identical_to_main`); when `origin/main` does not resolve, the
  selection stays unnarrowed. An `--affected` selection that resolves to no
  skill is a passing no-op (`skills: []`; `run` makes no model call, `score`
  passes with `skills: 0`); every other empty selection exits `2`. It writes
  `suite.json` (`lotan.skill.eval.suite/v1`) with a frozen `plan_sha256` per
  child plan.
- **Reuse is the default** in corpus mode. `prepare` stages, per skill, the
  newest earlier passing result with an identical reuse key from the
  evidence store and `.lotan/eval-runs/*/` (or repeatable
  `--reuse-from <suite-dir>`, which adds to the store rather than replacing
  it), and always stages the fresh child plan too. The evidence store is
  `<git-common-dir>/lotan/eval-evidence/` (outside git,
  `~/.lotan/eval-evidence/`): every worktree of a repository shares it and it
  survives worktree removal. `run` publishes every run skill's verified
  evidence to it (passing or not; a non-passing result never replaces a
  passing one, and a publish failure is only a warning), and `prepare`
  backfills it from every verifiable reuse source. An entry is keyed by skill,
  reuse key and run identity and re-verified like any other source; a
  tampered entry is silently not a candidate. Only a skill that passed with `0` invalid
  and `0` missing trials and identical inputs is reused: its package (body,
  frontmatter, references, evals, fixtures, graders), the sandbox `inputs/`
  (including `bin/` shims), the case and rubric digests, the trial counts, the
  catalog descriptions and visibility, and at `run` time the same model
  (explicit `--model`, or when omitted the harness's resolved default model
  probed at preflight), judge model, harness and eval-runner version, sandbox
  mode, timeout, Pi flags and credential source. A failed, invalid, partial or
  budget-stopped result is never reused, and a failed skill reruns all of its
  cases, never only the failing case. Any doubt (a missing or unparsable record
  or manifest, a digest mismatch, an unknown harness or runner version such as
  a dirty dev build, an unresolvable default model, mixed models) means the
  skill runs again. `--no-reuse` forces a full run and skips the store.
  Reused skills run no trial and spend nothing against the cap.
- `run` refuses without `--approve-model-run` (exit `2`). `--parallel N`
  (`1..8`, default `1`) bounds concurrent trials. `--max-cost-usd F` estimates
  cost before starting (reused skills count `$0`; `--judge-only` counts `0`
  trials and prices judgments with `--judge-model`) along the cold-start ladder
  `skill-history` → `model-history` → `token-history` (stored token counts
  repriced for the target model) → `price-floor` (staged prompt + skill +
  catalog bytes/4 plus a minimal output floor, with a warning that multi-turn
  cost may be higher) → `unknown` (only when the model is unknown or unpriced,
  proceeding with a warning that the cap is enforced during the run only). When
  the known estimate exceeds `--max-cost-usd`, `run` refuses with exit `2`
  before creating `records/` or calling any model. During execution,
  `--max-cost-usd` fails closed: spend is priced from Pi usage and
  `internal/pricing`, an unpriced model stops the run, and at the cap no
  further trial starts (`budget_exceeded: true`, exit `1`; unstarted trials
  score as `missing`). Both single-skill and suite run summaries include
  `estimated_cost_usd` (omitted when zero/unknown) and `estimate_basis`.
- **Epic eval budgets.** `lotan skill eval budget --epic <id> [--set <usd>] [--json]`
  inspects or sets an epic's USD eval budget (`eval_budget_usd` metadata plus an
  append-only spend ledger in epic comments; non-epic IDs exit `2`, and `--set`
  is refused under `$LOTAN_QA_PROBE`). When `eval run` has `--bead <id>`
  (default `$LOTAN_RUN`), it resolves the bead's nearest epic (the bead itself
  when it is an epic). If an epic
  resolves without a configured budget, `run` records a hold and settles actual
  spend on the epic without enforcing a cap. When the epic has a budget, `run`
  tightens the runtime cap to `min(--max-cost-usd, remaining)` and reports
  `epic_budget` (`epic`, `budget_usd`, `spent_usd`, `remaining_usd`) in JSON and
  text output. If the pre-run estimate exceeds remaining budget (or remaining is
  `<= 0`), `run` asks an admin-only question in the run journal with options
  `approve`/`decline` and waits for a person to answer via `lotan answer` (there
  is no `--approve-over-budget` flag so an agent cannot approve itself). Answering
  `approve` records an approval entry and proceeds; any other answer, signal
  cancellation, or running without `$LOTAN_RUN` refuses with exit `2` before
  creating `records/` or calling a model, naming the ledger numbers and
  `lotan skill eval budget --epic <id> --set <usd>`. When zero trials and zero
  judgments will run (for example, everything is reused), the budget gate and
  ledger writes are skipped.
- `score` verifies every `plan_sha256` (tamper exits `2`) and passes (exit `0`,
  `passed: true`) only with zero invalid and missing trials, `with_skill` pass
  rate `1.0` for every skill, and no `reject` verdict. It re-checks reused
  evidence with the same tamper checks as fresh trials (plus its record,
  judgment and snapshot digests and reuse key; tamper exits `2`) and marks
  each result `evidence.source` `run` or `reused` with the source suite and
  commit (`run_skills`, `reused_skills`). A reused skill counts only through
  `score`; never hand-assemble a report.
- A trial the runner could not finish is `invalid`, never a pass, and is
  never retried; a run cannot be resumed. See *Invalid trials* below.
- Fixture `bin/` (or `*/bin/`) directories are prepended to the trial `PATH`
  so a case can mock `lotan`, `gh`, `bd`, `git` and the like; `bin/pi` is
  refused and the host `PATH` stays available to code graders.

**Standing approval and blast radius.** As recorded in `AGENTS.md`, any change
under `.lotan/skills/` or `.lotan/workflows/` carries standing approval to run
`prepare --affected origin/main`, `run --approve-model-run --parallel 4
--max-cost-usd 25` and `score --json`; the score must pass before merge, with
no lint-only exemption, and the report is attached to the PR or bead. The
reference is always `origin/main`, never the PR's base or run branch, and
unchanged passing skills are reused automatically. Without
credentials or budget, stop and block rather than skip. The Build review gate
blocks a skill-touching diff that lacks a passing blast-radius score. Before
a change to the suite itself (`internal/skilleval/`) merges, run the full
corpus (`prepare --all`, `--max-cost-usd 50`); it may reuse earlier passes of
unchanged skills and must score `passed: true` with `failed_skills`, `invalid`
and `missing` all `0`.

**Invalid trials.** A score with `invalid > 0` has not passed, whatever the
other trials show, and its affected skills score `run-more`. Never edit,
delete or re-score records to get around it. Instead:

1. Read why each trial is invalid. Score counts every record under
   `<plan>/skills/<skill>/records/` whose `status` is not `ok` (`invalid`
   or `timeout`) as invalid; each carries an `invalid_reason` and an `error`:
   `jq -r 'select(.status != "ok") | [.case, .status, .invalid_reason, .error] | @tsv' <plan>/skills/*/records/*.json`.
   If every record is `ok`, a rubric judgment failed instead:
   `jq -r 'select(.status != "ok") | [.trial, .status, .error] | @tsv' <plan>/skills/*/judgments/*.json`.
2. **Transient failure** (`truncated:error` from a provider API error, a
   `runner-error` or `cancelled` from a cancelled or killed run, or a
   one-off timeout):
   prepare a fresh suite with the same selection (`--affected origin/main`),
   then run and score it again. Skills that already passed are reused when
   their inputs and run identity are unchanged; the incomplete skill reruns
   all of its cases. The gate needs one passing report for
   the current head. A `--filter <skill>` run of only the incomplete skills is
   useful for diagnosis, but it does not replace that report. If the fresh
   run would take total spend past the standing `--max-cost-usd 25`, ask the
   operator before you start it (`lotan ask` in a pane).
3. **Repeatable failure** (the same case is invalid again, or the reason is
   `no-final-text`, `output-cap` or `nonzero-exit`): treat it as a case
   defect, like a failing case. Read the trial's `.jsonl` events, fix the
   case (for example a prompt that sends the agent into an unbounded task),
   and run again.
4. Record each run, with its invalid count and reasons, in the bead or PR
   notes next to the passing report.

**Provider-refused trials.** When a trial's final assistant message ends with a
provider safety refusal (`rawStopReason: "refusal"` or `stopReason: "refusal"`),
`run` classifies it as `provider-refused` (distinct from `invalid`) without
retrying or judging it, and `score` reports `provider_refused` separately from
`invalid`. An unwaived `provider-refused` trial fails `score` (exit `1`) and is
never reused. Never re-run it at cost or reword the eval case to dodge the
safety filter. Instead, ask a human operator outside a worker pane (`$LOTAN_RUN`
unset) to inspect and record a tamper-checked waiver:

```sh
lotan skill eval waive --plan <dir> (--trial <id> | --case <id> [--skill <name>]) --reason <text> [--by <name>] [--json]
```

`waive` defaults `--by` to the current OS user, writes `waivers/<trial>.json`
(`lotan.skill.eval.waiver/v1`) pinned to the frozen case digest and record
SHA-256, and emits `lotan.skill.eval.waive/v1` with `--json`. It exits `2` when
`$LOTAN_RUN` is set, when targeting a non-`provider-refused` trial, on a
duplicate waiver, missing/invalid reason, reused suite skill, or tampered
plan/record/waiver. Verified waived trials are excluded from pass-rate
denominators, accepted by `score` (exit `0` with `0` invalid, `0` missing, `0`
unwaived `provider-refused`, non-waived `with_skill` pass rate `1.0` or at least
one waived trial with no failing case, and non-`reject` verdict), and reusable
under identical reuse key and run identity (`waivers/` copied alongside
evidence with `waivers_sha256` verified by `score`).

**Case fixtures.** A trial starts in an empty work directory with only the
case's `fixtures` copied in, and a skill's sibling files (such as a router's
hidden working skills) are not installed beside it. A case that needs a
repository, policy (`lotan --json status`) or git history must ship them as
fixtures and shims, and say in the prompt where to work. A router case states
that siblings are not installed and grades a final `Dispatch: <skill>` line.
Otherwise a correct agent stops on the empty sandbox and the case fails.

## Overlay layers and modes

Overlays are user-level only and compose in two layers, in order: the
user-global `~/.lotan/overlay/` and the per-repository
`~/.lotan/overlay/repos/<key>/` (where `<key>` is the lowercase `owner/repo`
key parsed from `origin`, `<host>/<owner>/<repo>` for non-GitHub hosts, or the
64-hex path hash when `origin` is absent or unusable). There is no committed
`.agents/overlay/` layer: a committed `.agents/overlay/` is never read at
runtime, and `lotan verify` reports it as a leftover.

Both user overlay layers enforce the private-file rule (owner-owned, regular
files, mode `0600`, no symlinks); a layer's `overlay.toml` and `config.toml`
that break it are refused before they are read. The overlay walker ignores the reserved root
entries `repos/`, `config.toml`, `lifecycle.toml`, `tiers.toml`,
`agy-tiers.toml` and `blast-radius.toml`. `deploy/` (the local deploy adapter)
is allowed only in the per-repository user layer
`~/.lotan/overlay/repos/<key>/deploy/`. Per-repository overlay formulas are
refused at render and reported by `lotan verify` because `bd` has no
per-repository formula search path outside the checkout; global overlay
formulas go to `~/.beads/formulas/`.

Each layer has its own `overlay.toml`; an entry may set `mode`:

- `add` (the default) declares a new asset. It is refused (`shadowing`) when
  core or an earlier layer already renders to its destination. An `add` asset
  points at its absolute file under `~/.lotan/overlay/`.
- `append` (skills, workflows, personas) adds a body after the target's. The
  target must exist in core or an earlier layer (`missing-target`). The
  rendered adapter inlines the target's source body (frontmatter stripped)
  and then, for each layer in order,
  `<!-- lotan-overlay-append: <layer>:<source> -->` and that layer's
  addendum.
- `override` (skills, workflows, personas, formulas) inlines
  `<!-- lotan-overlay-override: <layer>:<source> -->` and the replacement
  body in place of everything before it. The installer does not support
  formula overrides yet, so rendering refuses them.

Scripts are `add`-only. An `append` or `override` entry may set only `mode`
and, for a persona, `exclude_tools`. A composed persona keeps its generated
frontmatter and `## Context brief` ahead of the inlined body. Core personas
with `role = "review"` in `adapter.toml` `[roles]` are read-only seats: an
overlay entry whose `exclude_tools` for one of them drops `edit` or `write` is
refused in every layer. `lotan init`, `update` and `verify` compose the user
layers into `~/.lotan/user-assets/rendered/` (global layer) and
`~/.lotan/repos/<hash>/rendered/` (both layers) through
`adapters.RenderRepoLayered`.

## Tier ladder layers and enterprise providers

`tiers.LoadLayered` merges four ladders key by key: core
(`~/.lotan/user-assets/.lotan/adapters/tiers.toml` in consumer/user scope, or
the checkout's `.lotan/adapters/tiers.toml` in `tehomio/lotan`), the
user-global `~/.lotan/overlay/tiers.toml`, the committed `.agents/tiers.toml`
(optional), and the per-repository user layer
`~/.lotan/overlay/repos/<key>/tiers.toml` (`agy-tiers.toml` follows the same
four layers). Config load checks `[top_tier]`, `[spawn_budget.tiers]` and
`usage.auth_keys` against that merged ladder.

`[providers.<name>]` binds a provider name used in tier bindings to a backend
(`anthropic`, `openai`, `google`, `bedrock`, `vertex`, `azure-openai`,
`openai-compat`, `anthropic-compat`) with `region`, `project`, `deployment`,
`api_version`, `base_url`, `api_key_env`, `auth_env` and `headers`. `bedrock`
needs `region`; `vertex` needs `project` and `region`; `azure-openai` needs
`base_url` and `deployment`; the `-compat` backends need `base_url`.
`base_url` must be `https://`, or `http://` on a loopback host.

The whole `[providers.*]` table is local-only. It is refused in the committed
`.agents/tiers.toml`, and in `.lotan/adapters/tiers.toml` whenever the core root is
the repository itself, naming the file and the dotted key (never the value). A
repository therefore cannot redirect endpoints or credentials. Define providers in
`~/.lotan/overlay/tiers.toml` or `~/.lotan/overlay/repos/<key>/tiers.toml`. Both must be `0600`,
owned by you, and not symlinks or hard links; otherwise `tiers.LoadLayered` fails closed
naming the file. Every directory below `~/.lotan` must be `0700` and owned by you, and
`~/.lotan` and your home directory must not be writable by group or others.

Outside a repository (user scope), only the core ladder and
`~/.lotan/overlay/tiers.toml` (or `agy-tiers.toml`) are read.

## Scheduler integration test suite

The seam-level integration suite and its governance (policy, budgets,
registration and quarantine rules in
[`docs/testing.md`](testing.md#integration-testing-policy); contract in
`openspec/specs/lotan/testing/spec.md`) has two tiers, both off the bare
`mise run go:test` path:

| Tier | Run with | Notes |
| --- | --- | --- |
| 1 — hermetic (`internal/itest`, `//go:build integration`) | `mise run go:test:it` | `go test -race`, 60s budget; compiles `lotan` and `lotan-server` once in `TestMain`, stubs only external tools. Required on every PR by the `go-integration` CI job. |
| 1, flake-stress | `mise run go:test:it:flake` | Three `-race` passes (`-count=3`); the nightly `nightly_go_it_flake` job. |
| 2 — live (`internal/itest/live`, `//go:build integration_live`) | `mise run go:test:it:live` | Real `bd`/Dolt, multiplexer, OS sandbox and Postgres. Skips absent dependencies; `LOTAN_ITEST_LIVE_STRICT=1` fails instead. |

`mise run go:it:audit` runs the offline `internal/itaudit` engine
(`go run ./internal/itaudit -repo-root . [-diff-base <ref>] [-json]`). It checks
scenario metadata and `SpecRefs` against `openspec/specs/lotan/`, the Tier-1
count and no-sleep budgets, quarantines, orphan fixtures and the
structural manifests (supervisor plugins, Hub routes and RPCs, CLI commands,
trust-boundary config tables), and exits `1` on any error finding. Set
`LOTAN_ITAUDIT_DIFF_BASE=<ref>` (or pass `-diff-base <ref>`) to add the
`spec-drift` check: a `MODIFIED` requirement fails unless a bound `IT-*` file
changed in the branch diff (for example by adding or updating
`// itaudit:drift-reviewed=<change-or-pr>`), and a `REMOVED`
requirement a scenario still references fails. CI runs it inside `go-lint`,
with the PR base ref as the diff base on pull requests.

Before cutting a minor release, run the read-only `lotan-it-audit` skill
(`.lotan/skills/lotan-it-audit.md`, hidden from model invocation, loaded on
request and only when `internal/itest/` and `internal/itaudit/` exist). It runs
the audit (with `-diff-base <previous tag>`), profiles Tier-1 durations
against the budget, inspects quarantines and reports `retire`, `consolidate`
or `fix` candidates without editing anything. The `sdet` and `test-verifier`
personas cover the per-PR side in the Build review gates.

On an opt-in weekly and post-minor-release cadence, operators can run the
read-only `lotan-agent-army-performance-review` skill
(`.lotan/skills/lotan-agent-army-performance-review.md`, hidden from model
invocation) to audit monitoring personas, operator load, alerting hygiene, and
the three mechanical tuning thresholds (rubber-stamp consolidation, noisy
`sev1` demotion, and dead-monitor detection) as recommendations only. See
[Agent-army performance review cadence (opt-in)](./scheduler-enterprise.md#agent-army-performance-review-cadence-opt-in)
for `[supervisor.plugins.performance_review]` reminder wiring.
