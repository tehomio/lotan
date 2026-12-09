---
name: shachar-skill-audit
description: Audit one skill, owned pair or Shachar source root against the versioned standards and judge the rubric criteria. Invoke through shachar-skill-author; not for writing, running tests or measuring lift.
disable-model-invocation: true
---

# Skill audit — deterministic findings plus rubric judgment

<when-to-use>

[`shachar-skill-author`](./shachar-skill-author.md) routed a request to review
a skill, or a skill change needs a standards verdict before merge.

</when-to-use>

<inputs>

An explicit path: a portable package, `SKILL.md`, an owned source such as
`.shachar/skills/<name>.md`, or a Shachar source root. An optional repository
overlay is loaded from `.agents/skill-standards.toml` or passed with
`--standards <file>`.

</inputs>

<workflow>

1. Run `shachar skill audit --rubric --json <path>` and read the result; it makes
   no model call. Exit 0 means clean or warnings only, 1 means error findings, 2
   means usage or a refused overlay.
2. **Errors** (frontmatter, name, length limits, links, path leaks, owned-pair
   integrity, evals schema and, on owned skills, canonical section structure):
   fix each at its source, never in a generated wrapper, and re-run.
3. **Warnings** (anchors, unreachable resources, over-target description or
   body, missing anti-trigger, first- or second-person description, generic
   adapter description, sibling vocabulary collision, model-specific prompt
   hacks): fix them or record why the skill keeps them. Sibling collisions
   ignore hidden skills.
4. **Rubric.** The report lists the judgment criteria. Read the skill once and
   grade each as pass, concern or fail with a one-line reason pointing at the
   text: context-rot conciseness, progressive disclosure depth, KV-cache prefix
   stability, error visibility in stop conditions, evidence of lift, and
   cross-model portability.
5. Report findings by severity (rule id, location, fix), the exit status and the
   rubric grades; proof is [`shachar-skill-test`](./shachar-skill-test.md)'s and lift
   [`shachar-skill-eval`](./shachar-skill-eval.md)'s. An overlay may tighten rules or suppress an unlocked warning
   with a stated reason; it can never relax a locked invariant.

</workflow>

<stop-conditions>

- The command exits 2: report its stderr verbatim and stop; never grade by hand
  instead.
- The same error survives two edits: stop and report the rule and the text.
- Never edit a generated wrapper to silence a finding.

</stop-conditions>
