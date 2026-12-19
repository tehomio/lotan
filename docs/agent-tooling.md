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
  `.lotan/agy-agents/*.md` — generated harness adapters kept in sync via
  `mise run go:adapters:render` and verified by `mise run go:adapters:check`.

## 15-Persona SDLC Roster

The core neutral suite ships 14 personas under `.lotan/personas/` across four
capability tiers (`frontier`, `capable`, `balanced`, `efficient`) defined in
`.lotan/adapters/tiers.toml`. Consumer repositories may add domain-specific
overlay personas under `.agents/overlay/personas/` (for example, an
infrastructure seat) and override tier bindings in `.agents/tiers.toml`.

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
lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10
lotan skill eval score --plan <dir> --json        # lotan.skill.eval.suite.score/v1
```

- `prepare` selects with `--all`, `--filter` or `--affected <git-ref>`
  (`--root` sets the repo; `--skill` still prepares a single skill). `--filter`
  narrows `--all` or `--affected`; `--all` with `--affected`, or `--skill`
  with any corpus selector, exits `2`. `--affected` expands to edited skills, the parent
  routers of edited hidden skills, and every advertised skill when a
  frontmatter description or adapter template changes. It writes
  `suite.json` (`lotan.skill.eval.suite/v1`) with a frozen `plan_sha256` per
  child plan.
- `run` refuses without `--approve-model-run` (exit `2`). `--parallel N`
  (`1..8`, default `1`) bounds concurrent trials. `--max-cost-usd F` fails
  closed: spend is priced from Pi usage and `internal/pricing`, an unpriced
  model stops the run, and at the cap no further trial starts
  (`budget_exceeded: true`, exit `1`; unstarted trials score as `missing`).
- `score` verifies every `plan_sha256` (tamper exits `2`) and passes (exit `0`,
  `passed: true`) only with zero invalid and missing trials, `with_skill` pass
  rate `1.0` for every skill, and no `reject` verdict.
- Fixture `bin/` (or `*/bin/`) directories are prepended to the trial `PATH`
  so a case can mock `lotan`, `gh`, `bd`, `git` and the like; `bin/pi` is
  refused and the host `PATH` stays available to code graders.

**Standing approval and blast radius.** As recorded in `AGENTS.md`, any change
under `.lotan/skills/` or `.lotan/workflows/` carries standing approval to run
`prepare --affected origin/main`, `run --approve-model-run --parallel 4
--max-cost-usd 10` and `score --json`; the score must pass before merge, with
no lint-only exemption, and the report is attached to the PR or bead. Without
credentials or budget, stop and block rather than skip. The Build review gate
blocks a skill-touching diff that lacks a passing blast-radius score. Before
a change to the suite itself merges, run the full corpus
(`prepare --all`, `--max-cost-usd 15`); it must score `passed: true` with
`failed_skills`, `invalid` and `missing` all `0`.

## Overlay layers and modes

Overlays compose in three layers, in order: the user-global
`~/.lotan/overlay/` (trusted), the committed `.agents/overlay/` (untrusted)
and the per-repository home-local `~/.lotan/repos/<key>/overlay/` (trusted).
Each layer has its own `overlay.toml`; an entry may set `mode`:

- `add` (the default) declares a new asset. It is refused (`shadowing`) when
  core or an earlier layer already renders to its destination. A repository
  `add` asset renders the same pointer stub as before
  (``Read `.agents/overlay/...` ``); a home-layer `add` asset points at its
  absolute file.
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

A materialised formula's first-line `# lotan-overlay-source:` marker is the only
spelling recognised; the pre-rename `lotan` spelling is not.

Scripts are `add`-only. An `append` or `override` entry may set only `mode`
and, for a persona, `exclude_tools`. A composed persona keeps its generated
frontmatter and `## Context brief` ahead of the inlined body. Core personas
with `role = "review"` in `adapter.toml` `[roles]` are read-only seats: an
overlay entry whose `exclude_tools` for one of them drops `edit` or `write` is
refused in every layer, trusted home layers included, not only the untrusted
repository layer. `lotan init`, `update` and `verify` render the
repository layer only for now; `adapters.RenderRepoLayered` composes all three.

## Tier ladder layers and enterprise providers

`tiers.LoadLayered` merges four ladders key by key: the shipped
`.lotan/adapters/tiers.toml`, the user-global `~/.lotan/tiers.toml`, the
committed `.agents/tiers.toml` and the home-local
`~/.lotan/repos/<key>/tiers.toml`. Config load checks `[top_tier]`,
`[spawn_budget.tiers]` and `usage.auth_keys` against that merged ladder.

`[providers.<name>]` binds a provider name used in tier bindings to a backend
(`anthropic`, `openai`, `google`, `bedrock`, `vertex`, `azure-openai`,
`openai-compat`, `anthropic-compat`) with `region`, `project`, `deployment`,
`api_version`, `base_url`, `api_key_env`, `auth_env` and `headers`. `bedrock`
needs `region`; `vertex` needs `project` and `region`; `azure-openai` needs
`base_url` and `deployment`; the `-compat` backends need `base_url`.
`base_url` must be `https://`, or `http://` on a loopback host.

The whole `[providers.*]` table is local-only. It is refused in the committed
`.agents/tiers.toml`, and in `.shachar/adapters/tiers.toml` whenever the core root is
the repository itself, naming the file and the dotted key (never the value). A
repository therefore cannot redirect endpoints or credentials. Define providers in
`~/.shachar/tiers.toml` or `~/.shachar/repos/<key>/tiers.toml`. Both must be `0600`,
owned by you, and not symlinks or hard links; otherwise `tiers.LoadLayered` fails closed
naming the file. Every directory below `~/.shachar` must be `0700` and owned by you, and
`~/.shachar` and your home directory must not be writable by group or others.

In stealth mode (`RepoRoot` blank) the repo tier file and `.agents/overlay/` are skipped,
but the two home tier files and the home overlays still load.
