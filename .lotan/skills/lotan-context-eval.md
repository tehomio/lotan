---
name: lotan-context-eval
description: Measure whether agent context, or a context edit, lifts task outcomes enough to pay its always-loaded cost, with blinded ablation or A/B and offline scoring. Invoke through lotan-context-author after operator approval of model use; not for structural review or offline tests.
disable-model-invocation: true
---

<when-to-use>

An edit can change agent behaviour (new or removed invariants, commands, or
moved guidance) and the operator approves model time. Typo, link or format
repairs need only audit and test.

</when-to-use>

<workflow>

1. **Freeze cases first** in `.agents/context-evals/evals.json`: the targeted
   behaviour, non-regression cases, the context files under evaluation and a
   held-out part you do not tune on.
2. **Prepare:** `lotan context eval prepare --repo <dir>`. Alone it plans an
   ablation (with versus without the context files). Add `--baseline <dir>`, for
   example a checkout of the previous revision, for an A/B of the edit.
3. **Run only with the operator's approval:** `lotan context eval run --plan
   <dir> --approve-model-run [--key-env <VAR>] [--model <provider>/<model>]`.
   Without --key-env, trials use your local Pi login. Each trial runs once in a
   fresh isolated Pi session; a failed or timed-out trial is invalid. Isolation is
   not a sandbox.
4. **Score offline:** `lotan context eval score --plan <dir>` verifies the
   digests, then reports `pass@k`, `pass^k`, paired lift, the context cost
   (always-loaded bytes, input and cache-write tokens, turns) and a verdict:
   `keep`, `revise`, `reject` or `run-more`. When a rubric decides, calibrate the
   judge: `lotan context eval calibrate --plan <dir> --human <file>`.
5. **Record** result, runs, uncertainty, cost and verdict in the PR.

</workflow>

<stop-conditions>

- No explicit approval: run nothing (`eval run` exits 2 without
  `--approve-model-run`).
- An invalid or missing trial yields `run-more`; never score around it.
- A tie that adds always-loaded bytes is a reject; a shorter file that ties is a
  saving to record.

</stop-conditions>
