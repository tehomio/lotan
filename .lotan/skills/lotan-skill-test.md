---
name: lotan-skill-test
description: Run the deterministic, model-free test suite on one skill, owned pair or Lotan source root and fix failures at their source. Invoke through lotan-skill-author; not for standards review or measuring lift with a model.
disable-model-invocation: true
---

# Skill test — offline proof that a skill is well formed

<when-to-use>

A skill was created or changed and needs a deterministic pass or fail before
merge; this is the check CI repeats.

</when-to-use>

<workflow>

1. Run `lotan skill test --json <path>` (path as for
   [`lotan-skill-audit`](./lotan-skill-audit.md)). It makes no model call: it audits the
   target, validates `evals/evals.json` with every fixture and grader confined
   to the package, and runs bundled `scripts/test_*` or `tests/test_*` scripts
   under a scrubbed environment and timeout (`--timeout`, default 60s).
   In a Lotan checkout add `--require-evals` to also fail a skill that lacks
   a complete `evals/evals.json` (required trigger, anti-trigger and loaded
   cases, router delegation coverage); default behaviour is unchanged.
2. Exit 0 passes; 1 fails; 2 is a usage or operational failure.
3. Read each failure from the first one down and fix it at its source:
   audit errors per [`lotan-skill-audit`](./lotan-skill-audit.md), a bad
   eval case or a fixture that escapes the package, or a failing or timed-out
   script. Re-run until exit 0.
4. Repository-owned scripts run automatically. For a standalone package the
   report counts skipped scripts; run them with `--run-scripts` only after
   reading them, and never for a package you do not trust.
5. Adapter freshness is not covered here; in a Lotan checkout the adapter
   check task owns it.

</workflow>

<stop-conditions>

- Exit 2: report stderr verbatim and stop.
- A script times out: fix the script or its fixture; never raise the timeout to
  hide a hang.
- A pass proves structure only. Whether the skill improves outcomes is
  [`lotan-skill-eval`](./lotan-skill-eval.md)'s question; in a Lotan checkout
  an edit under `.lotan/skills/` or `.lotan/workflows/` also needs its passing
  blast-radius eval (standing approval, cost-capped) before merge. If
  credentials or budget are unavailable, stop and block; do not substitute this
  offline pass.

</stop-conditions>
