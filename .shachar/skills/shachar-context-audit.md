---
name: shachar-context-audit
description: Audit a repository's agent context or one context file against the versioned standards, report the session-start budget roll-up and judge the rubric criteria. Invoke through shachar-context-author; not for writing, running tests or measuring lift.
disable-model-invocation: true
---

<when-to-use>

[`shachar-context-author`](./shachar-context-author.md) routed a context review,
or a change to `AGENTS.md`, a harness entrypoint or `.agents/docs/` needs a
standards verdict before merge.

</when-to-use>

<workflow>

1. Run `shachar context audit --rubric --json <path>`; it makes no model call. The
   path is a repository root (entrypoints, nested `AGENTS.md`, `.agents/docs/` and
   the budget roll-up) or one context file (that file alone). Exit 0 is clean or
   warnings only, 1 error findings, 2 usage or a refused overlay.
2. **Errors** (entrypoint size, instruction-budget caps, broken links, machine-local
   path leaks): fix each at its source and re-run. **Warnings** (target size,
   always-loaded budget, harness divergence, docs index health, doc duplication):
   fix them or record why they stay.
3. **Budget:** report the roll-up's entrypoint, skill, persona and total bytes;
   only passively advertised skills and personas count toward it.
4. **Rubric.** Grade each listed criterion pass, concern or fail with a one-line
   reason citing the text: signal density, progressive disclosure, placement,
   primacy and recency, prefix stability and verifiable instructions.
5. Report the exit status, errors, unfixed warnings, the budget and rubric grades.
   An overlay may tighten rules, never relax a locked invariant.

</workflow>

<stop-conditions>

- Exit 2: report stderr verbatim and stop; never grade by hand instead.
- The same error survives two edits: stop and report the rule and text.

</stop-conditions>
