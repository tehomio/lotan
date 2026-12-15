---
name: lotan-context-test
description: Run the deterministic, model-free test suite on a repository's agent context or one context file and fix failures at their source. Invoke through lotan-context-author; not for standards review or measuring lift.
disable-model-invocation: true
---

<when-to-use>

Agent context changed and needs a deterministic pass or fail before merge; CI
repeats it.

</when-to-use>

<workflow>

1. Run `lotan context test --json <path>` with the path as for
   [`lotan-context-audit`](./lotan-context-audit.md). It makes no model call:
   it audits the target, validates `.agents/context-evals/evals.json` when present
   and runs bundled `test_*` scripts from `.agents/context-evals/scripts/` or
   `tests/` under a scrubbed environment and timeout (`--timeout`). A single
   file is audited only.
2. Exit 0 passes, 1 fails, 2 is usage or operational failure. Fix failures from
   the first down at their source: audit errors, a bad eval case, a failing or
   timed-out script. Re-run until exit 0.
3. A Lotan-owned repository runs its scripts automatically; a standalone one
   skips them unless `--run-scripts`, passed only after reading them.

</workflow>

<stop-conditions>

- Exit 2: report stderr verbatim and stop.
- A script times out: fix it; never raise the timeout to hide a hang.
- A pass proves structure only; outcomes are
  [`lotan-context-eval`](./lotan-context-eval.md)'s question.

</stop-conditions>
