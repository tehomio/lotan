# Behavioral Skill Test Suite (`skill-test-suite`)

## Problem

`tehomio/lotan` ships 34 canonical agent skills and workflows under `.lotan/{skills,workflows}/` (13 passively advertised, 21 hidden behind `disable-model-invocation: true`), plus existing offline structural/standards tooling (`lotan skill lint|standards|audit|test`) and single-skill blinded model evaluation (`lotan skill eval`). Yet today:

1. **Zero behavioral test coverage:** None of the 34 skills has `evals/evals.json` or deterministic `tests/test_*` suites verifying advertised behaviors, workflow branches, guardrails, stop-conditions, or router delegation.
2. **Broken cold-trigger discovery on legacy skills:** 9 of the 13 advertised skills/workflows (`lotan-ci-status`, `lotan-deploy`, `lotan-drain-status`, `lotan-hygiene-review`, `lotan-pull-request`, `lotan-research`, `lotan-scheduler`, `lotan-supervisor`, `lotan-build`) lack YAML frontmatter and render generic fallback descriptions (`"Adapter for the canonical <name> skill|workflow."`), while `lotan-drain` lacks an anti-trigger exclusion clause. Moreover, `internal/adapters` does not forward source frontmatter for `.lotan/workflows/*.md`.
3. **No corpus runner, cost cap, or completeness gate:** `lotan skill eval` runs only one `--skill` at a time sequentially with no `--all`, `--filter`, `--affected`, `--parallel`, or `--max-cost-usd` budget cap; `lotan skill test` does not enforce eval presence or coverage completeness; and `archive.Collect` would bundle skill `evals/` and `tests/` directories into `payload.tar.gz`.
4. **No mandatory model-invoking test rule for skill edits:** `.lotan/skills/lotan-skill-eval.md` currently permits a "lint-only" exemption, and neither `AGENTS.md` nor the Build review gate requires passing model-invoking eval evidence before merging skill changes.

## Scope

### In scope
- **Payload & adapter plumbing (`lotan/payload`):** Exclude `evals/` and `tests/` subdirectories under `.lotan/{skills,workflows}/<name>/` from `payload.tar.gz` (`archive.Collect`, `Build`, `Read`) and `install.Verify`; exclude `tests/` alongside `evals/` from `skilleval` arm snapshots; forward source frontmatter for `.lotan/workflows/*.md` in `internal/adapters` and `.lotan/adapters/templates/workflow.md.tmpl`.
- **Offline completeness gate & repo tightening (`lotan/cli`):** Add opt-in `--require-evals` to `lotan skill test` enforcing 100% eval presence, skill identity, mode coverage (`trigger` + `anti-trigger` + `loaded` for advertised; `loaded`, no `trigger`, and parent-router delegation for hidden), and non-empty behavioral assertions; commit `.agents/skill-standards.toml` tightening overlay; wire `--require-evals` into `mise run go:skills:lint`.
- **Corpus model-eval runner & fixture shims (`lotan/cli`):** Extend `lotan skill eval prepare|run|score` with corpus selection (`--all`, `--filter`, `--affected <git-ref>`), bounded parallelism (`--parallel 1..8` via `evalcore.RunParallel`), and fail-closed USD spend capping (`--max-cost-usd` via `internal/pricing` + Pi transcript cost); support fixture `bin/` PATH injection in `evalcore.PiRunner` for mocked CLI shims; leave single-skill `--skill` behavior unchanged.
- **Legacy frontmatter repair:** Add third-person descriptions with exclusions to the 9 legacy skills/workflows and an anti-trigger clause to `lotan-drain`, then re-render `.agents/skills/*`.
- **34/34 behavioral test suites:** Author per-skill `evals/evals.json` (positive, negative/guardrail, edge, and trigger/anti-trigger or router-delegation cases), mocked CLI shims/fixtures, code graders, and deterministic `tests/test_*` contract scripts for all 34 skills.
- **Agent rules & Build review gate:** Add standing-approval mandatory skill-eval rules to `AGENTS.md`, `lotan-skill-{author,eval,test}.md`, `lotan-build.md`, `lotan-build.formula.toml`, `lotan-build-direct.formula.toml`, and `mol-lotan-build-package-arm.formula.toml`, removing the lint-only exemption and blocking merges on missing or failing blast-radius eval reports.
- **Full verification & documentation:** Pass all offline CI checks and a full 34/34 `--all --approve-model-run` corpus eval, and update `openspec/specs/lotan/README.md`, `docs/scheduler-payload.md`, and `docs/agent-tooling.md`.

### Out of scope
- Adding live-LLM jobs (`workflow_dispatch`, scheduled, or PR) to `.github/workflows/ci.yml` (CI remains strictly zero-LLM).
- Enabling `--require-evals` by default for standalone or external consumer repositories (stays opt-in via flag).
- Authoring persona (`lotan persona eval`) or context (`lotan context eval`) test suites or changing `lotan bench`.
- Promoting `body-concise` (advisory 250-line target) to an error rule (`.lotan/skills/lotan-scheduler.md` is 466 lines under the 500-line hard cap).

## Settled decisions

1. **Test layers:** Two-tier — offline deterministic CI checks (audit, eval schema/fixture/grader validation, completeness gate, deterministic grader/shim contract scripts) plus model-run behavioral evals gated by `--approve-model-run`.
2. **Canonical suite home & runner:** Per-skill `evals/evals.json` + `tests/test_*` under `.lotan/{skills,workflows}/<name>/`, driven at corpus scale by extending `lotan skill eval prepare|run|score` with `--all`, `--filter`, `--parallel`, and `--max-cost-usd` (leaving single-skill `--skill` unchanged).
3. **Legacy frontmatter repair:** Add frontmatter descriptions with exclusions to the 9 legacy skills and an anti-trigger clause to `lotan-drain`, re-render adapters, and enable cold-trigger testing across all 13 advertised skills.
4. **Coverage & behavioral completeness:** Full 34/34 skill coverage enforced by a CI completeness gate. Every skill's advertised behaviors, workflow branches, guardrails, and stop-conditions must have explicit behavioral test coverage (positive, negative/guardrail, and edge paths) using the same behavior-driven methodology as code (`docs/testing.md`). Advertised skills (13) require `trigger` + `anti-trigger` + `loaded` coverage; hidden skills (21) require `loaded` + router-delegation coverage; external-tool skills use mocked CLI shims/fixtures.
5. **Payload bundling:** Exclude `evals/` and `tests/` directories under `.lotan/{skills,workflows}/` from `payload.tar.gz`.
6. **Completeness & strictness enforcement:** Repo tightening overlay (`.agents/skill-standards.toml`) plus opt-in `lotan skill test --require-evals` wired into `mise run go:skills:lint` (preserving backward compatibility for standalone/consumer repos).
7. **CI cadence:** PR CI remains strictly zero-LLM (audit + eval schema/fixture/grader validation + completeness gate + deterministic grader/shim tests); no `workflow_dispatch` live-LLM job in CI.
8. **Mandatory model-invoking agent rule & blast-radius selection:** Any agent touching skills in this repo MUST run the full model-invoking test flow (`lotan skill eval`) and pass every test before merge — no "lint-only" exemption. The mandatory run covers all edited skill(s), plus the parent router whenever a hidden sub-skill changes, plus all advertised skills whenever frontmatter/descriptions change (to catch sibling trigger collisions).
9. **Standing approval & enforcement:** Skill edits carry pre-authorized standing approval for `lotan skill eval ... --approve-model-run` under a configured per-run cost cap (`--max-cost-usd`). If credentials or budget are unavailable, the agent stops/blocks instead of skipping. The passing score report is attached to the PR/bead, and the Build review gate / agent rules enforce that all tests pass before merge.

## Affected Specifications and Documentation

- **Specs:** `lotan/cli`, `lotan/payload` (no other registered realm is modified; `lotan/bench` and `lotan/harness` surfaces remain unchanged).
- **Workflow, formulas, and rules:** `AGENTS.md`, `.agents/skill-standards.toml`, `.config/mise/conf.d/go.toml`, `.lotan/adapters/templates/workflow.md.tmpl`, `.lotan/skills/*.md` (10 description repairs + `lotan-skill-{author,eval,test}.md`), `.lotan/workflows/lotan-build.md`, `.beads/formulas/lotan-build*.formula.toml`, `.beads/formulas/mol-lotan-build-package-arm.formula.toml`, `.agents/skills/*` (rendered).
- **Suites:** `.lotan/{skills,workflows}/<name>/{evals,tests}/**` across all 34 skills.
- **Docs & registry:** `docs/scheduler-payload.md`, `docs/agent-tooling.md`, `openspec/specs/lotan/README.md`.
