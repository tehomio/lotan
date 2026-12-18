---
name: lotan-persona-eval
description: Measure whether a persona, or a persona change, helps, with blinded ablation, prompt or tier A/B and offline scoring. Invoke through lotan-persona-author after operator approval of model use; not for structural review or offline tests.
disable-model-invocation: true
---

<when-to-use>

A change can alter delegation, boundaries, steps or tier and the operator approves
model time. Typo, link or format repairs need only audit and test.

</when-to-use>

<workflow>

1. **Freeze cases first** in `evals/evals.json` or `--cases <file>`: the targeted
   improvement, boundary and delegation cases, a non-regression margin and a
   held-out part you do not tune on.
2. **Prepare:** `lotan persona eval prepare --persona <path|name>`. Alone it
   plans an ablation (with versus without). Add `--baseline <p>` for a prompt A/B,
   `--model` with `--baseline-model` for a tier A/B, `--roster <repo>` for delegation.
3. **Run only with the operator's approval:** `lotan persona eval run --plan
   <dir> --approve-model-run [--key-env <VAR>] [--model <provider>/<model>]`.
   Without --key-env, trials use your local Pi login. Each trial runs once in a
   fresh isolated Pi session; a failed or timed-out trial is invalid. Isolation is not a sandbox.
4. **Score offline:** `lotan persona eval score --plan <dir>` verifies the
   digests, then reports outcome, process, style and efficiency, `pass@k`,
   `pass^k`, paired lift, cache cost, the first failing step and a verdict:
   `keep`, `revise`, `reject` or `run-more`. Any boundary violation blocks `keep`.
   When a rubric decides, calibrate the judge: `lotan persona eval calibrate
   --plan <dir> --human <file>`.
5. **Record** result, guardrails, runs, uncertainty, cost and verdict in the PR.

</workflow>

<stop-conditions>

- No explicit approval: run nothing (`eval run` exits 2 without
  `--approve-model-run`).
- An invalid or missing trial yields `run-more`; never score around it.
- A tie that adds cost is a reject; a cheaper tier that ties is a saving to record.

</stop-conditions>
