---
name: lotan-persona-test
description: Run the deterministic, model-free test suite on one persona, owned persona or Lotan repository roster and fix failures at their source. Invoke through lotan-persona-author; not for standards review or measuring lift.
disable-model-invocation: true
---

<when-to-use>

A persona changed and needs a deterministic pass or fail before merge; CI repeats it.

</when-to-use>

<workflow>

1. Run `lotan persona test --json <path>` with the path as for
   [`lotan-persona-audit`](./lotan-persona-audit.md). It makes no model call: it
   audits the target, validates `evals/evals.json` with every fixture and grader
   confined to `evals/`, and runs bundled `evals/scripts/test_*` scripts under a
   scrubbed environment and timeout (`--timeout`, default 60s).
2. Exit 0 passes, 1 fails, 2 is usage or operational failure. Fix failures from the
   first down at their source: audit errors, a bad eval case or escaping fixture, a
   failing or timed-out script. Re-run until exit 0.
3. Owned scripts run automatically; a standalone persona skips them unless
   `--run-scripts`, passed only after reading them.

</workflow>

<stop-conditions>

- Exit 2: report stderr verbatim and stop.
- A script times out: fix it; never raise the timeout to hide a hang.
- A pass proves structure only; outcomes are
  [`lotan-persona-eval`](./lotan-persona-eval.md)'s question.

</stop-conditions>
