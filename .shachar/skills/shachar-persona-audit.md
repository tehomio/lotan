---
name: shachar-persona-audit
description: Audit one persona, one owned persona or a Shachar repository's whole roster against the versioned standards and judge the rubric criteria. Invoke through shachar-persona-author; not for writing, running tests or measuring lift.
disable-model-invocation: true
---

<when-to-use>

[`shachar-persona-author`](./shachar-persona-author.md) routed a persona review, or
a change needs a standards verdict before merge.

</when-to-use>

<workflow>

1. Run `shachar persona audit --rubric --json <path>`; it makes no model call. The
   path is a persona file, a directory holding `PERSONA.md`, or a repository root.
   Exit 0 is clean or warnings only, 1 error findings, 2 usage or a refused overlay.
2. **Errors** (manifest and tier parity, tool boundaries, escalation targets, limits,
   links, canonical structure, byte ceilings): fix each at its source, never in a
   generated adapter, and re-run. **Warnings** (template duplication, redundant
   tier claims, sibling overlap, missing exclusion): fix them or record why they stay.
3. **Rubric.** Grade each listed criterion pass, concern or fail with a one-line
   reason citing the text: seat justification, role orthogonality, tool and
   authority alignment, tier fit, KV-cache conciseness, escalation clarity,
   portability and lift evidence.
4. Report the exit status, errors, unfixed warnings and rubric grades. An overlay
   may tighten rules, never relax a locked invariant.

</workflow>

<stop-conditions>

- Exit 2: report stderr verbatim and stop; never grade by hand instead.
- The same error survives two edits: stop and report the rule and text.

</stop-conditions>
