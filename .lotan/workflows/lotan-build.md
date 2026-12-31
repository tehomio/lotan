---
name: lotan-build
description: Drives one bead from claim to merged PR, tracker close and optional deploy handoff, choosing the direct or full lane. Not for needs-spec beads, deploy-labelled beads, or merely opening a pull request.
---

# Build — bead → merged PR → optional rollout

*Executable state lives in
`.beads/formulas/lotan-build-direct.formula.toml`,
`.beads/formulas/lotan-build.formula.toml`, and
`.beads/formulas/mol-lotan-build-package-arm.formula.toml`.*

<when-to-use>

Build is one autonomous software-factory pipeline from bead to merged PR,
durable tracker close, and optional rollout handoff.

</when-to-use>

<workflow>

## Pane contract

1. Run `bd prime`, triage the lane below, then wisp `lotan-build-direct` or
   pour `lotan-build`.
2. Work `bd ready --mol <root>` (`--include-ephemeral` for a direct wisp). For
   each ready step, spawn the persona named on its `Persona:` line directly
   with a concise brief (goal, worktree path, step id, goal bead). Record the
   result in step notes and close the step.
3. No pane edits, commits, PRs, or model overrides; personas never spawn
   personas.

## Pre-pour checks

- **Deploy beads are not built.** If the goal bead carries a `deploy` label
  (bare or `dimension:value`, case-insensitive), pour nothing and hand off
  directly to [`lotan-deploy`](../skills/lotan-deploy.md).
- **Spec label.** `no-spec` or unlabelled proceeds immediately; `needs-spec`
  stops before claiming so Research runs first.
- **Already satisfied.** If `origin/main` already satisfies the goal, close
  via `bead_tracker.py close --bead <goal> --reason "superseded: <pointer>"`,
  run `bead_tracker.py sync`, report `build.end outcome=superseded`, and stop
  with `lotan done`.
- **Clean break.** Never carry legacy receipts, disposition JSON, or
  policy-drift shims. If a worktree is wedged, reset cleanly once rather than
  stacking workarounds.

## Lane triage (never ask — announce and start)

**Direct lane (`lotan-build-direct`, default):** one engineer, one worktree,
one PR, lifecycle `review.rounds` (default 1) bug + test-admission review, CI, merge, optional deploy
handoff. Use Direct unless a **trigger** fires:

- adds a new service, crate, host, or IaC stack;
- changes a DB schema, proto message, or public interface;
- designs or changes an auth path or secret handling;
- changes behavior across more than one domain (co-located docs/tests do not
  count);
- archives an OpenSpec consolidation child (`## OpenSpec archive`); or
- builds from a multi-package published Research plan (`--var change=<slug>`).

### Engineer ladder

A single `persona:<name>` label on the bead wins; else a `paths` match in
lifecycle `package_owners` (`lotan --json status | jq .lifecycle`) picks that
persona; else the lowest capable tier:

| Tier | Persona | Use for |
|---|---|---|
| Junior | `junior-engineer` | Mechanical edits, renames, single-file tweaks |
| Mid | `mid-engineer` | Local feature or bug fix reading neighbouring code |
| Senior | `senior-engineer` | Local design decisions, tricky concurrency/contracts |


### Full Build architect tier

Default to `architect` (`capable/high`). Escalate to `principal-architect`
(`frontier/max`) ONLY for novel, cross-domain, or high-blast-radius design.
Skip `design` and `graph-review` when reusing a reviewed Research plan.

## Starting a run

The `intake-claim` step ensures the worktree.

```sh
# Direct lane
bd mol wisp lotan-build-direct --var goal="<goal>" --var slug=<slug> \
  --var run_worktree=<abs-path> --var engineer=<persona> [--var goal_bead=<id>]

# Full lane
bd mol pour lotan-build --var goal="<goal>" --var slug=<slug> \
  --var run_worktree=<abs-path> [--var goal_bead=<id>] [other vars per formula]
```

After a pour or `bd mol bond`, register steps with `lotan molecule --root
<root> --bead <id>...` when `lotan` is on PATH.

## Cross-step SDLC rules

- **Scope integrity:** implementers must satisfy every requirement and
  acceptance criterion in the full bead description (`bd show <goal>`) — never
  silently narrow scope or defer in-scope criteria (block or escalate with the
  exact conflict instead). `review-senior-engineer` compares the diff against
  the full bead description and acceptance criteria and classifies any omitted
  requirement or unapproved deferral as blocking `must-fix` (never `advisory`).
  PR bodies require a `## Scope check` section and ban unresolved scope
  deferrals from `## Advisory notes`.
- **Testing discipline:** follow [`docs/testing.md`](../../docs/testing.md).
  Write minimal behavioral tests when observable behavior changes; zero new
  tests is valid for refactors, config, docs, or covered behavior.
  `test-verifier` gates added/modified tests; on a seam/spec diff, whenever
  lifecycle `[spec_tests] enabled` is `true`, or when `lotan` is absent and
  `scripts/spec_check.py` exists, `sdet` verifies integration and spec-to-test
  coverage (`go:test:it` + `go:it:audit` when both `internal/itest` and
  `internal/itaudit` exist and seams are touched; dual-mode spec check: if
  `lotan` is on `PATH` and `[spec_tests] enabled` is `true`, run
  `[spec_tests].check_command` if set else `lotan spec check --diff-base
  "origin/${LOTAN_PR_BASE_BRANCH:-main}"`, plus `[spec_tests] run_command` when
  set; if `lotan` is absent and `scripts/spec_check.py` exists, run `python3
  scripts/spec_check.py --diff-base "origin/${LOTAN_PR_BASE_BRANCH:-main}"`;
  skip cleanly when none apply); `review-senior-engineer` blocks on real bugs, regressions, broken
  contracts, and scope omissions ONLY (advisory notes go in the PR body, never
  block, never auto-file beads). Stance and extra reviewers: lifecycle
  `review.stance`, `review.extra_personas` (spawn each extra persona too).
- **Skill-eval gate:** a diff touching `.lotan/skills/` or `.lotan/workflows/`
  needs a passing blast-radius `lotan skill eval` score report
  (`lotan.skill.eval.suite.score/v1`, `passed: true`, 0 invalid, 0 missing)
  from `prepare --affected origin/main` (the only reference; content identical
  to `origin/main` is never re-evaluated), `run --approve-model-run --parallel 4
  --max-cost-usd 25`, `score --json`. Reuse is the default: only skills that
  passed with 0 invalid/0 missing and identical inputs are reused, a failed
  skill reruns all cases, any doubt reruns, `--no-reuse` forces a full run, and
  `score` re-checks reused evidence and marks each skill `run`/`reused` with
  source suite and commit. Any diff touching `internal/skilleval/` (the suite
  engine) needs a full-corpus `prepare --all` report (`--max-cost-usd 50`,
  reusing earlier passes of unchanged skills is allowed,
  `failed_skills`/`invalid`/`missing` all 0), which replaces the affected one.
  `implement` (direct) and each arm's `implement`/`verify` (full) run it under
  standing approval and record it in step notes; `review-verify` / `review-gate`
  block without it; `pr` quotes it. No credentials or budget: stop and block.
- **Merge-only sync:** PR sync is a merge (`lotan worktrees sync --strategy merge`), never a rebase or `--force-with-lease`; `merged-pr` merges directly whenever GitHub reports the PR `MERGEABLE` and not `DIRTY` (including `CLEAN` and `BEHIND`), and merge-syncs only on `CONFLICTING` or `DIRTY`. After a merge-sync, run
  `review_carry_forward.py` — never require an exact-tip `origin/main` seal.
- **Terminal gate:** resolved at claim from lifecycle `terminal_gate` (a
  `gate:<token>` label narrows within `allowed`): `commit` pushes only,
  `draft-pr` opens a draft, `ready-pr` marks ready after green CI (applying
  `ready_for_review` reviewers/teams/labels; CI checks per `required_checks`),
  `merged-pr` merges with `${LOTAN_GIT_MERGE_STRATEGY:-squash}` (must be squash|merge|rebase; halt otherwise)
  (`--match-head-commit`). Never push to `main` or pass `--delete-branch`.
- **Hooks:** lifecycle `hooks.<stage>` run at `pre_intake` (intake-claim),
  `pre_review`, `pre_pr`, `pre_merge`. `command` runs in the sandboxed worktree
  only; `skill` and `persona` are spawned; `ask` uses `lotan ask`. A failed
  `required` hook blocks the stage (`required` defaults true).
- **Single fork:** ask at most one real fork question per run:
  `lotan ask --timeout 3600`. Hook `ask` prompts are exempt from this cap.
- **Rollout handoff:** only under `merged-pr` with lifecycle `deploy_adapter`
  set **and** when the PR merged into the default branch (`git fetch origin`
  and `git merge-base --is-ancestor <merge-sha> origin/<default branch>`, never
  an `epic/<id>` or feature branch; approval never overrides). If merged into an
  epic/feature branch and live rollout is needed, refuse rollout handoff, defer
  to a `post-merge` child of the epic (`bd create --parent <epic> --labels
  post-merge`), and close the current bead. Read-only plans and probes from a
  branch stay allowed. Otherwise, if a rollout is needed (or `security_trigger`
  paths are touched), run `blast_radius.py` and hand off to `lotan-deploy` (1
  human approval).
- **Post-merge follow-ups:** any live apply/deploy/rollout or step needing
  `epic/<id>` merged to `main` first (default-branch workflow,
  `@refs/heads/main` OIDC, Flux/Argo `main` sync) is deferred to a follow-up
  child labelled `post-merge`; the current bead then closes. `lotan blocked
  --reason` is only for a run that must itself stay open waiting with no
  `blocks` edge; never `--by <parent-epic>`.
- **Architecture document:** `architecture-documenter` owns
  `lifecycle.architecture.path.value` (default `ARCHITECTURE.md`; policy in
  `lotan --json status | jq .lifecycle.architecture`). Before the PR (Direct
  `arch-docs`, Full `docs-archive`) a scope check on the branch diff either
  records `arch_changed=false` and spawns nothing, or runs `docs-arch-update`
  and records `arch_changed=true`. After merge, `deploy-close` spawns
  `architecture-diagrammer`, the only persona with the Miro canvas tools, for
  `docs-arch-miro-sync` only under `merged-pr` with
  `architecture.miro.enabled.value` true and `arch_changed=true` (or the merged
  diff touched the document). Unmerged work never changes a board; a refused
  launch or Miro outage is a warning, never a blocker.
- **UX verify:** the required `ux-verify` step (Direct after `implement`, Full
  after `packages-barrier`) is a fast no-op, recording `ux_changed=false` and
  spawning nothing, when `lotan --json status | jq .lifecycle.ux` is absent
  (host `lotan` before 0.14), `ux.paths.value` is empty, or no branch-diff path
  matches a `ux.paths.value` prefix. Otherwise `ux-designer` runs
  `lotan-ux-verify` fail-closed: `web`/`hybrid` need Playwright browser checks
  against `preview_command`/`preview_url`; `native`/`tui`/`hybrid` need
  `verify_command` plus inspected `screenshot_dir` screenshots. A failure is
  fixed in the worktree (re-run the `test` gate, commit) or blocks the step;
  it never closes on failure. Records `ux_changed=true` with evidence.
- **QA verify:** the required `qa-verify` step (Direct and Full, after
  `ux-verify`) is a fast no-op, recording `qa_changed=false` and spawning
  nothing, when `lotan --json status | jq .lifecycle.qa` is absent,
  `qa.enabled.value` is `false`, `qa.paths.value` is empty, or no branch-diff
  path matches a `qa.paths.value` prefix. Otherwise run `lotan-qa-verify` via
  `qa-breaker` with a strictly isolated brief (worktree, base ref, head SHA,
  diff, specs/public contracts, `lifecycle.qa` — zero builder transcripts) and
  verify `git status --porcelain` stays clean. Confirmed `must-fix` defects
  route to the owning engineer to fix and add 1–3 minimal behavioral regression
  tests per broken invariant (hard ceiling 5 per change), gated by
  `test-verifier` and the anti-over-mocking rule; zero defects means zero
  committed tests.
- **Defect repro gate:** when the claimed goal bead carries
  `defect:repro-required`, `implement` enforces `lotan-defect-fix`: write or run
  a deterministic red-first reproduction test before any production code edit,
  confirm `origin_epic`/`origin_commit` via `git blame` or PR history, and if
  reproduction fails make zero production edits, label the bead `needs-human`,
  record an escalation, and stop fail-closed.
- **Position reports:** `python3 .lotan/scripts/report_position.py <phase> "<detail>" || true`.

</workflow>

<stop-conditions>

- A trigger hit mid-flight escalates via the `implement` escape hatch.
- CI retries are bounded (3 direct / 4 full); exhaust cleanly on budget end.
- In a scheduler pane (`$LOTAN_RUN` set), end on exactly one verb
  after cleanup and `report_position.py`: `lotan done`, `lotan blocked
  --by <bead>` or `--reason "..."`, or `lotan exhausted --at <step> --reason "..."`.

</stop-conditions>
