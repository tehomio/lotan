---
name: shachar-skill-create
description: Create or restructure one Agent Skill or Shachar-owned skill from the active standards, with realistic prompts and a minimal body. Invoke through shachar-skill-author; not for auditing, testing or measuring.
disable-model-invocation: true
---

# Skill create — scaffold a skill from the standards

<when-to-use>

[`shachar-skill-author`](./shachar-skill-author.md) routed a request to write a
new skill or to restructure an existing one, and placement already chose a
skill as the home.

</when-to-use>

<workflow>

1. **Gather inputs:** the audience, the requests that must load the skill, nearby
   ones that must not, two or three realistic trigger prompts and one that should
   not, and the layout (portable or Shachar-owned).
2. **Read the active standards:** `shachar skill standards` prints the limits,
   the canonical section structure and every rule. Scaffold from that output,
   not from memory; it is versioned with the binary and may carry a repository
   overlay (`--standards <file>`).
3. **Observe the failure first.** Run the baseline prompts without the skill and
   note where the agent goes wrong. Write only what closes those gaps; assume
   the model already knows the defaults.
4. **Write the description.** Say when to load, not how to execute; third
   person; roughly 200-300 characters; name the trigger situations and at least
   one exclusion. Capability skills describe the task neutrally; guardrail
   skills lead with the consequence they prevent.
5. **Scaffold the body** as the structure `shachar skill standards` lists: the
   declared XML section tags in canonical order, each tag alone on its line with
   a blank line before and after it, so links and headings inside still parse.
   Required: `when-to-use`, `workflow`, `stop-conditions`; optional: `inputs`,
   `outputs`, `references`. Write imperative steps in steady-state wording, give
   the reason behind a rule instead of capitals, and state stop and skip
   conditions explicitly.
6. **Layout.** Portable: `<name>/SKILL.md` with `name` equal to the directory,
   plus `references/`, `scripts/`, `assets/` linked directly from `SKILL.md`,
   assuming no particular repository, VCS, OS or harness. Shachar-owned: the
   neutral `.shachar/skills/<name>.md` (namespace new names `shachar-...`) with
   companions under `.shachar/skills/<name>/`, linked relative to the source and
   never to files outside `.shachar/skills/`, so every link resolves in a home
   install. Add `disable-model-invocation: true` to a skill that should only be
   invoked explicitly.
7. **Optional evidence.** Put cases in `<skill>/evals/evals.json` for
   [`shachar-skill-eval`](./shachar-skill-eval.md).
8. **Hand off:** render the adapter for an owned skill with the checkout's
   adapter render task, then run
   [`shachar-skill-audit`](./shachar-skill-audit.md) and
   [`shachar-skill-test`](./shachar-skill-test.md) until clean.

</workflow>

<stop-conditions>

- The standards command fails or reports an invalid overlay: report it; do not
  scaffold from remembered rules.
- Placement says the guidance is not a skill: stop and return to
  [`shachar-skill-author`](./shachar-skill-author.md).
- The baseline shows no failure to fix: do not write the skill.

</stop-conditions>
