---
name: lotan-skill-eval
description: Measure whether a skill or a skill change helps, with blinded ablation or old-versus-new trials and offline scoring. Invoke through lotan-skill-author after operator approval of model use; not for structural review or offline tests.
disable-model-invocation: true
---

# Skill eval — blinded evidence that a skill earns its context

<when-to-use>

A change can alter discoverability (name, description), the steps or examples an
agent executes, or a guardrail. Any edit under `.lotan/skills/` or
`.lotan/workflows/` in a Lotan checkout must pass the blast-radius eval below
before merge, including typo, link or format repairs: there is no lint-only
exemption. Elsewhere the operator approves spending model time.

</when-to-use>

<workflow>

1. **Freeze the cases first** in `<skill>/evals/evals.json` or `--cases <file>`,
   before any run: modes `trigger` (loads cold; one or two prompts), `anti-trigger`
   (must not; one distractor) and `loaded` (already in context; one task), each
   with `outcome`, `process`, `style`, `efficiency` and optional `rubric`
   expectations, the improvement targeted and a non-regression margin per
   guardrail. Hold part out and do not tune against it.
2. **Prepare.** `lotan skill eval prepare --skill <path> [--baseline <path>]
   [--catalog <dir>] [--repeats N]`. Without `--baseline` it plans an ablation
   (with skill versus without); with it, an old-versus-new comparison. The plan
   directory (default under `.lotan/eval-runs/`) holds opaque, counterbalanced
   trial ids and frozen case and rubric digests; only `private/` names the arms.
3. **Run, only with the operator's approval.** `lotan skill eval run --plan
   <dir> --approve-model-run [--key-env <VAR>] [--model <provider>/<model>]
   [--judge-model <m>] [--timeout <dur>]`. Without --key-env, trials use your
   local Pi login. Each trial runs once in a fresh isolated Pi environment
   and is never retried; a failed or timed-out trial is invalid, never a pass.
   Isolation separates sessions; it is not a sandbox, so Pi runs as you with
   network access.
4. **Score offline.** `lotan skill eval score --plan <dir>` verifies the frozen
   digests, then reports `pass@k`, `pass^k`, paired lift with uncertainty,
   activation separate from task quality, token, turn and cache cost, the first
   failing step and a verdict: `keep`, `revise`, `reject` or `run-more`. Read
   open-ended outputs in `records/` before looking at `private/`.
5. **Calibrate the judge** when a rubric decides the result: collect human
   verdicts and run `lotan skill eval calibrate --plan <dir> --human <file>` for
   agreement, kappa and the disagreed trials.
6. **Blast-radius corpus run (Lotan checkout).** Repository policy
   (`AGENTS.md`) grants standing approval for edits under `.lotan/skills/` or
   `.lotan/workflows/`, so run without asking: `lotan skill eval prepare
   --affected origin/main` (edited skills, parent routers of edited hidden
   skills, and every advertised skill when a frontmatter header changes; also
   `--all` or `--filter <glob>`), then `lotan skill eval run --plan <dir>
   --approve-model-run --parallel 4 --max-cost-usd 25`, then `lotan skill eval
   score --plan <dir> --json`. The reference is always `origin/main`; content
   identical to it is never re-evaluated, and an empty selection is a passing
   no-op. Reuse is the default when an explicit `--model` is passed: only a
   skill that passed with 0 invalid, 0 missing and identical inputs (package,
   sandbox, catalog, trial count, explicit `--model`, harness and runner
   versions) is reused; runs without `--model` never reuse, a failed skill
   reruns all of its cases, any doubt reruns, and `--no-reuse` forces a full
   run. `score`
   re-checks reused evidence with the same tamper checks and marks each skill
   `run` or `reused` with its source suite and commit; never hand-assemble a
   report. It passes only with `passed: true`, 0 invalid and 0 missing; attach
   the report to the PR or bead.
7. **Record** the target result, each guardrail, the run count, the uncertainty,
   cost and the verdict in the PR body or bead notes.

</workflow>

<stop-conditions>

- Credentials, the model or budget are unavailable, or the cap stops the run
  (`budget_exceeded`): stop and block the change; never skip the eval or fall
  back to lint.
- Outside a Lotan checkout, without explicit approval run nothing; `eval run` refuses without
  `--approve-model-run` and exits 2.
- Isolation cannot be shown, or the cases cannot represent real use: record the
  reason instead of a result.
- Any invalid or missing trial yields `run-more`; do not score around it.
- A tie with extra cost is a reject: a skill adding tokens without lift does not ship.
- Trigger-rate studies over many prompts are opt-in: the operator asks, or a
  description change is contested. Fix the model, harness and installed skills
  across arms and change only the description under test.

</stop-conditions>
