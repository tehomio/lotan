---
name: shachar-skill-author
description: Load when creating, revising, placing, auditing, testing or evaluating an Agent Skill or a Shachar-owned skill, including deciding whether guidance should be a skill at all. Not for merely using a skill for its own task or for unrelated code changes.
---

# Skill author — route skill lifecycle work

Router for the skill lifecycle suite. Its siblings are hidden from the skill
index; load only the one the current intent needs. Links resolve relative to
this file, wherever it is installed (repository or home).

<when-to-use>

Any request to create, revise, place, review, test or measure a skill. Do not
load it to follow a skill for its own task.

</when-to-use>

<workflow>

1. **Place it first.** Use the cheapest home that fits; every advertised skill
   adds its description to every session and competes for the same request.

   | Guidance | Home |
   | --- | --- |
   | A short rule every agent in the repository needs | root `AGENTS.md` |
   | A rule for one directory tree | nearest nested `AGENTS.md` |
   | Depth inside a capability an existing skill advertises | a reference leaf of that skill |
   | A recurring, distinct cold-start intent worth its description cost | a new skill |
   | A role or procedure a human deliberately selects | a persona or manually invoked skill |
   | An invariant that must hold even when the model forgets prose | a script, lint rule or hook |

2. **Dispatch** on intent and load exactly one sibling:
   - write or restructure a skill: [create](./shachar-skill-create.md);
   - judge a skill against the standards: [audit](./shachar-skill-audit.md);
   - prove it is well formed, offline: [test](./shachar-skill-test.md);
   - measure whether it helps with a model: [eval](./shachar-skill-eval.md).
3. **Edit sources, never wrappers.** A Shachar-owned skill is edited at its
   neutral `.shachar/skills/<name>.md` and companions; the generated
   `.agents/skills/<name>/SKILL.md` is re-rendered with the checkout's adapter
   render task and never patched by hand.
4. **Close the loop** with `shachar skill audit <path>` and
   `shachar skill test <path>`; both must exit 0.

</workflow>

<stop-conditions>

- The guidance is a one-line rule every agent needs: put it in `AGENTS.md` and
  stop; it is not a skill.
- A sibling this file links is missing, or a wrapper and its source disagree on
  the name: the install is damaged. Report it and repair the same scope
  (`shachar verify`, then `shachar update --assets-only`, with `--user` for the
  home install); never borrow a copy from another scope.
- A generated wrapper fails lint: fix the neutral source and re-render.

</stop-conditions>
